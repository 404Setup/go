// Copyright 2026 The Go Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package goobj

import (
	"encoding/binary"
	"errors"
	"math/bits"
	"sync"
)

const (
	rcTopValue  = 1 << 24
	rcProbBits  = 11
	rcProbTotal = 1 << rcProbBits
	rcProbInit  = rcProbTotal / 2
	rcMoveBits  = 5

	lzMinMatch  = 3
	lzMaxMatch  = 274 // 3 + 271
	lzMaxWindow = 2 << 20

	lzHash4Bits = 18
	lzHash4Size = 1 << lzHash4Bits
	lzMaxChain  = 1
)

type lzLenModel struct {
	choice  [2]uint16
	low     [4][8]uint16
	mid     [4][8]uint16
	high    [256]uint16
}

func (m *lzLenModel) reset() {
	for i := range m.choice {
		m.choice[i] = rcProbInit
	}
	for i := range m.low {
		for j := range m.low[i] {
			m.low[i][j] = rcProbInit
			m.mid[i][j] = rcProbInit
		}
	}
	for i := range m.high {
		m.high[i] = rcProbInit
	}
}

type lzModel struct {
	isMatch    [12][4]uint16
	isRep      [12]uint16
	isRepG0    [12]uint16
	isRepG1    [12]uint16
	isRepG2    [12]uint16
	isRep0Long [12][4]uint16

	lit      [8][256]uint16
	posSlot  [4][64]uint16
	posDec   [128]uint16
	posAlign [16]uint16
	lenModel lzLenModel
	repLen   lzLenModel
}

func (m *lzModel) reset() {
	for i := range m.isMatch {
		for j := range m.isMatch[i] {
			m.isMatch[i][j] = rcProbInit
			m.isRep0Long[i][j] = rcProbInit
		}
		m.isRep[i] = rcProbInit
		m.isRepG0[i] = rcProbInit
		m.isRepG1[i] = rcProbInit
		m.isRepG2[i] = rcProbInit
	}
	for i := range m.lit {
		for j := range m.lit[i] {
			m.lit[i][j] = rcProbInit
		}
	}
	for i := range m.posSlot {
		for j := range m.posSlot[i] {
			m.posSlot[i][j] = rcProbInit
		}
	}
	for i := range m.posDec {
		m.posDec[i] = rcProbInit
	}
	for i := range m.posAlign {
		m.posAlign[i] = rcProbInit
	}
	m.lenModel.reset()
	m.repLen.reset()
}

type rcEncoder struct {
	out       []byte
	low       uint64
	rng       uint32
	cacheSize uint32
	cache     byte
}

func (e *rcEncoder) init(buf []byte) {
	e.out = buf[:0]
	e.low = 0
	e.rng = 0xffffffff
	e.cacheSize = 1
	e.cache = 0
}

func (e *rcEncoder) shiftLow() {
	lowHi := uint32(e.low >> 32)
	if lowHi != 0 || uint32(e.low) < 0xff000000 {
		temp := e.cache
		for {
			e.out = append(e.out, temp+byte(lowHi))
			temp = 0xff
			e.cacheSize--
			if e.cacheSize == 0 {
				break
			}
		}
		e.cache = byte(e.low >> 24)
	}
	e.cacheSize++
	e.low = uint64(uint32(e.low) << 8)
}

func (e *rcEncoder) encodeBit(prob *uint16, bit uint32) {
	p := uint32(*prob)
	bound := (e.rng >> rcProbBits) * p
	if bit == 0 {
		e.rng = bound
		*prob = uint16(p + ((rcProbTotal - p) >> rcMoveBits))
	} else {
		e.low += uint64(bound)
		e.rng -= bound
		*prob = uint16(p - (p >> rcMoveBits))
	}
	if e.rng < rcTopValue {
		e.rng <<= 8
		e.shiftLow()
	}
}

func (e *rcEncoder) encodeDirectBits(v uint32, numBits int) {
	for i := numBits - 1; i >= 0; i-- {
		e.rng >>= 1
		if (v>>i)&1 != 0 {
			e.low += uint64(e.rng)
		}
		if e.rng < rcTopValue {
			e.rng <<= 8
			e.shiftLow()
		}
	}
}

func (e *rcEncoder) encodeTree(probs []uint16, numBits int, sym uint32) {
	m := uint32(1)
	for i := numBits - 1; i >= 0; i-- {
		bit := (sym >> i) & 1
		e.encodeBit(&probs[m], bit)
		m = (m << 1) | bit
	}
}

func (e *rcEncoder) encodeReverseTree(probs []uint16, numBits int, sym uint32) {
	m := uint32(1)
	for i := 0; i < numBits; i++ {
		bit := sym & 1
		e.encodeBit(&probs[m], bit)
		m = (m << 1) | bit
		sym >>= 1
	}
}

func (e *rcEncoder) encodeLen(m *lzLenModel, length int, posState int) {
	sym := uint32(length - lzMinMatch)
	if sym < 8 {
		e.encodeBit(&m.choice[0], 0)
		e.encodeTree(m.low[posState][:], 3, sym)
	} else if sym < 16 {
		e.encodeBit(&m.choice[0], 1)
		e.encodeBit(&m.choice[1], 0)
		e.encodeTree(m.mid[posState][:], 3, sym-8)
	} else {
		e.encodeBit(&m.choice[0], 1)
		e.encodeBit(&m.choice[1], 1)
		e.encodeTree(m.high[:], 8, sym-16)
	}
}

func (e *rcEncoder) flush() {
	for i := 0; i < 5; i++ {
		e.shiftLow()
	}
}

type rcDecoder struct {
	src      []byte
	pos      int
	rng      uint32
	code     uint32
	overread int
}

func (d *rcDecoder) nextByte() byte {
	if d.pos < len(d.src) {
		b := d.src[d.pos]
		d.pos++
		return b
	}
	d.overread++
	return 0
}

func (d *rcDecoder) init(src []byte) bool {
	if len(src) < 5 {
		return false
	}
	d.src = src
	d.pos = 0
	d.rng = 0xffffffff
	d.code = 0
	d.overread = 0
	// Skip leading 0 byte emitted by initial cache
	if d.nextByte() != 0 {
		return false
	}
	for i := 0; i < 4; i++ {
		d.code = (d.code << 8) | uint32(d.nextByte())
	}
	return true
}

func (d *rcDecoder) decodeBit(prob *uint16) uint32 {
	p := uint32(*prob)
	bound := (d.rng >> rcProbBits) * p
	var bit uint32
	if d.code < bound {
		d.rng = bound
		*prob = uint16(p + ((rcProbTotal - p) >> rcMoveBits))
	} else {
		d.rng -= bound
		d.code -= bound
		*prob = uint16(p - (p >> rcMoveBits))
		bit = 1
	}
	if d.rng < rcTopValue {
		d.rng <<= 8
		d.code = (d.code << 8) | uint32(d.nextByte())
	}
	return bit
}

func (d *rcDecoder) decodeDirectBits(numBits int) uint32 {
	var res uint32
	for i := 0; i < numBits; i++ {
		d.rng >>= 1
		d.code -= d.rng
		t := uint32(0) - (d.code >> 31)
		d.code += d.rng & t
		res = (res << 1) + (1 - (t & 1))
		if d.rng < rcTopValue {
			d.rng <<= 8
			d.code = (d.code << 8) | uint32(d.nextByte())
		}
	}
	return res
}

func (d *rcDecoder) decodeTree(probs []uint16, numBits int) uint32 {
	m := uint32(1)
	for i := 0; i < numBits; i++ {
		m = (m << 1) | d.decodeBit(&probs[m])
	}
	return m - (1 << numBits)
}

func (d *rcDecoder) decodeReverseTree(probs []uint16, numBits int) uint32 {
	m := uint32(1)
	var sym uint32
	for i := 0; i < numBits; i++ {
		bit := d.decodeBit(&probs[m])
		m = (m << 1) | bit
		sym |= bit << i
	}
	return sym
}

func (d *rcDecoder) decodeLen(m *lzLenModel, posState int) int {
	if d.decodeBit(&m.choice[0]) == 0 {
		return lzMinMatch + int(d.decodeTree(m.low[posState][:], 3))
	}
	if d.decodeBit(&m.choice[1]) == 0 {
		return lzMinMatch + 8 + int(d.decodeTree(m.mid[posState][:], 3))
	}
	return lzMinMatch + 16 + int(d.decodeTree(m.high[:], 8))
}

func lzPosSlot(dist uint32) uint32 {
	if dist < 4 {
		return dist
	}
	k := bits.Len32(dist) - 1
	return uint32(k*2) + ((dist >> (k - 1)) & 1)
}

func lzMatchLen(src []byte, a, b, limit int) int {
	n := 0
	for n+8 <= limit && binary.LittleEndian.Uint64(src[a+n:]) == binary.LittleEndian.Uint64(src[b+n:]) {
		n += 8
	}
	for n < limit && src[a+n] == src[b+n] {
		n++
	}
	return n
}

func lzHash4(b []byte) uint32 {
	v := binary.LittleEndian.Uint32(b)
	return (v * 2654435761) >> (32 - lzHash4Bits)
}

type lzEncoderState struct {
	model   lzModel
	rc      rcEncoder
	hash4   [lzHash4Size]int32
	chain   []int32
	buf     []byte
	basePos int
}

var lzEncPool = sync.Pool{
	New: func() any {
		return &lzEncoderState{
			chain: make([]int32, lzMaxWindow),
		}
	},
}

var lzDecPool = sync.Pool{
	New: func() any {
		return &lzDecoderState{}
	},
}

type lzDecoderState struct {
	model lzModel
	rc    rcDecoder
}

func (s *lzEncoderState) findBestMatch(src []byte, pos int, reps [3]int, insert bool) (bestLen, bestDist, repIdx int) {
	n := len(src)
	limit := n - pos
	if limit > lzMaxMatch {
		limit = lzMaxMatch
	}
	if limit < lzMinMatch {
		return 0, 0, -1
	}

	// Check repeat offsets first
	for idx, r := range reps {
		if r > 0 && r <= pos {
			ml := lzMatchLen(src, pos-r, pos, limit)
			if ml >= lzMinMatch && ml > bestLen {
				bestLen = ml
				bestDist = r
				repIdx = idx
				if bestLen >= 24 {
					if insert && pos+4 <= n {
						h4 := lzHash4(src[pos:])
						prev := s.hash4[h4]
						s.hash4[h4] = int32(s.basePos + pos)
						s.chain[pos&(lzMaxWindow-1)] = prev
					}
					return bestLen, bestDist, repIdx
				}
			}
		}
	}

	base := s.basePos
	// 4-byte hash chain up to lzMaxWindow
	if pos+4 <= n {
		h4 := lzHash4(src[pos:])
		cur := int(s.hash4[h4]) - base
		if insert {
			s.hash4[h4] = int32(base + pos)
			s.chain[pos&(lzMaxWindow-1)] = int32(cur + base)
		}

		minPos := pos - lzMaxWindow
		if minPos < 0 {
			minPos = 0
		}
		for steps := 0; steps < lzMaxChain && cur >= minPos && cur < pos; steps++ {
			if bestLen >= limit {
				break
			}
			if bestLen == 0 || src[cur+bestLen] == src[pos+bestLen] {
				ml := lzMatchLen(src, cur, pos, limit)
				if ml >= 4 && (ml > bestLen || (ml == bestLen && pos-cur < bestDist)) {
					bestLen = ml
					bestDist = pos - cur
					repIdx = -1
					if bestLen >= 24 || bestLen >= limit {
						break
					}
				}
			}
			cur = int(s.chain[cur&(lzMaxWindow-1)]) - base
		}
	}
	return bestLen, bestDist, repIdx
}

func (s *lzEncoderState) insertHashes(src []byte, start, end int) {
	n := len(src)
	if end > n-3 {
		end = n - 3
	}
	if start >= end {
		return
	}
	base := s.basePos
	step := 1
	if end-start > 8 {
		step = 2
	}
	for p := start; p < end; p += step {
		h4 := lzHash4(src[p:])
		prev := s.hash4[h4]
		s.hash4[h4] = int32(base + p)
		s.chain[p&(lzMaxWindow-1)] = prev
	}
}

func lzNextLitState(state int) int {
	if state < 4 {
		return 0
	}
	if state < 10 {
		return state - 3
	}
	return state - 6
}

func lzNextMatchState(state int) int {
	if state < 7 {
		return 7
	}
	return 10
}

func lzNextRepState(state int) int {
	if state < 7 {
		return 8
	}
	return 11
}

func lzNextShortRepState(state int) int {
	if state < 7 {
		return 9
	}
	return 11
}

// lzCompress encodes src using an LZ77+RangeCoder stream (2 MiB window).
func lzCompress(src []byte) []byte {
	s := lzEncPool.Get().(*lzEncoderState)
	s.model.reset()
	if cap(s.buf) < len(src)/2+256 {
		s.buf = make([]byte, 0, len(src)/2+256)
	}
	s.rc.init(s.buf)
	if s.basePos == 0 || s.basePos+len(src)+16 >= 1<<30 {
		clear(s.hash4[:])
		s.basePos = 1
	}

	var reps = [3]int{1, 1, 1}
	state := 0
	var prevByte byte
	n := len(src)
	pos := 0

	for pos < n {
		posState := pos & 3
		// Check 1-byte rep0 first
		if reps[0] <= pos && src[pos-reps[0]] == src[pos] {
			mLen, mDist, mRep := s.findBestMatch(src, pos, reps, true)
			if mLen < lzMinMatch {
				s.rc.encodeBit(&s.model.isMatch[state][posState], 1)
				s.rc.encodeBit(&s.model.isRep[state], 1)
				s.rc.encodeBit(&s.model.isRepG0[state], 0)
				s.rc.encodeBit(&s.model.isRep0Long[state][posState], 0)
				state = lzNextShortRepState(state)
				prevByte = src[pos]
				pos++
				continue
			}
			s.emitMatchOrLit(src, &pos, &state, &prevByte, &reps, mLen, mDist, mRep)
			continue
		}

		mLen, mDist, mRep := s.findBestMatch(src, pos, reps, true)
		if mLen < lzMinMatch {
			s.rc.encodeBit(&s.model.isMatch[state][posState], 0)
			ctx := prevByte >> 5
			s.rc.encodeTree(s.model.lit[ctx][:], 8, uint32(src[pos]))
			state = lzNextLitState(state)
			prevByte = src[pos]
			pos++
			continue
		}

		s.emitMatchOrLit(src, &pos, &state, &prevByte, &reps, mLen, mDist, mRep)
	}

	s.rc.flush()
	s.basePos += len(src) + 1
	out := append([]byte(nil), s.rc.out...)
	s.buf = s.rc.out[:0]
	lzEncPool.Put(s)
	return out
}

func (s *lzEncoderState) emitMatchOrLit(src []byte, pos *int, state *int, prevByte *byte, reps *[3]int, mLen, mDist, mRep int) {
	p := *pos
	posState := p & 3
	s.rc.encodeBit(&s.model.isMatch[*state][posState], 1)
	if mRep >= 0 {
		s.rc.encodeBit(&s.model.isRep[*state], 1)
		switch mRep {
		case 0:
			s.rc.encodeBit(&s.model.isRepG0[*state], 0)
			s.rc.encodeBit(&s.model.isRep0Long[*state][posState], 1)
		case 1:
			s.rc.encodeBit(&s.model.isRepG0[*state], 1)
			s.rc.encodeBit(&s.model.isRepG1[*state], 0)
			reps[1], reps[0] = reps[0], reps[1]
		case 2:
			s.rc.encodeBit(&s.model.isRepG0[*state], 1)
			s.rc.encodeBit(&s.model.isRepG1[*state], 1)
			reps[2], reps[1], reps[0] = reps[1], reps[0], reps[2]
		}
		s.rc.encodeLen(&s.model.repLen, mLen, posState)
		*state = lzNextRepState(*state)
	} else {
		s.rc.encodeBit(&s.model.isRep[*state], 0)
		s.rc.encodeLen(&s.model.lenModel, mLen, posState)
		d := uint32(mDist - 1)
		slot := lzPosSlot(d)
		lenSlot := mLen - lzMinMatch
		if lenSlot > 3 {
			lenSlot = 3
		}
		s.rc.encodeTree(s.model.posSlot[lenSlot][:], 6, slot)
		if slot >= 4 {
			footerBits := int((slot >> 1) - 1)
			base := uint32(2|(slot&1)) << footerBits
			distLow := d - base
			if slot < 14 {
				s.rc.encodeReverseTree(s.model.posDec[base-slot:], footerBits, distLow)
			} else {
				s.rc.encodeDirectBits(distLow>>4, footerBits-4)
				s.rc.encodeReverseTree(s.model.posAlign[:], 4, distLow&15)
			}
		}
		reps[2] = reps[1]
		reps[1] = reps[0]
		reps[0] = mDist
		*state = lzNextMatchState(*state)
	}
	s.insertHashes(src, p+1, p+mLen)
	p += mLen
	*pos = p
	*prevByte = src[p-1]
}

// lzDecompress decodes up to want bytes (or all rawSize if want == rawSize) from src.
func lzDecompress(src []byte, rawSize, want int) ([]byte, error) {
	if want > rawSize {
		want = rawSize
	}
	if want == 0 {
		return nil, nil
	}
	if len(src) < 5 || src[0] != 0 {
		return nil, errors.New("lzrc: truncated stream")
	}

	s := lzDecPool.Get().(*lzDecoderState)
	defer lzDecPool.Put(s)

	s.model.reset()

	srcPos := 5
	srcLen := len(src)
	rng := uint32(0xffffffff)
	code := (uint32(src[1]) << 24) | (uint32(src[2]) << 16) | (uint32(src[3]) << 8) | uint32(src[4])
	overread := 0

	out := make([]byte, want)
	var reps = [3]int{1, 1, 1}
	state := 0
	var prevByte byte
	pos := 0

	for pos < want {
		posState := pos & 3
		// isMatch
		isMatchProb := &s.model.isMatch[state][posState]
		p := uint32(*isMatchProb)
		bound := (rng >> rcProbBits) * p
		if code < bound {
			rng = bound
			*isMatchProb = uint16(p + ((rcProbTotal - p) >> rcMoveBits))
			if rng < rcTopValue {
				rng <<= 8
				if srcPos < srcLen {
					code = (code << 8) | uint32(src[srcPos])
					srcPos++
				} else {
					code <<= 8
					overread++
				}
			}

			litProbs := &s.model.lit[prevByte>>5]
			m := uint32(1)
			for i := 0; i < 8; i++ {
				lp := uint32(litProbs[m])
				lb := (rng >> rcProbBits) * lp
				if code < lb {
					rng = lb
					litProbs[m] = uint16(lp + ((rcProbTotal - lp) >> rcMoveBits))
					m <<= 1
				} else {
					rng -= lb
					code -= lb
					litProbs[m] = uint16(lp - (lp >> rcMoveBits))
					m = (m << 1) | 1
				}
				if rng < rcTopValue {
					rng <<= 8
					if srcPos < srcLen {
						code = (code << 8) | uint32(src[srcPos])
						srcPos++
					} else {
						code <<= 8
						overread++
					}
				}
			}
			b := byte(m)
			out[pos] = b
			prevByte = b
			pos++
			state = lzNextLitState(state)
		} else {
			rng -= bound
			code -= bound
			*isMatchProb = uint16(p - (p >> rcMoveBits))
			if rng < rcTopValue {
				rng <<= 8
				if srcPos < srcLen {
					code = (code << 8) | uint32(src[srcPos])
					srcPos++
				} else {
					code <<= 8
					overread++
				}
			}

			var mLen int
			// isRep
			isRepProb := &s.model.isRep[state]
			p = uint32(*isRepProb)
			bound = (rng >> rcProbBits) * p
			if code >= bound {
				rng -= bound
				code -= bound
				*isRepProb = uint16(p - (p >> rcMoveBits))
				if rng < rcTopValue {
					rng <<= 8
					if srcPos < srcLen {
						code = (code << 8) | uint32(src[srcPos])
						srcPos++
					} else {
						code <<= 8
						overread++
					}
				}

				// isRepG0
				isRepG0Prob := &s.model.isRepG0[state]
				p = uint32(*isRepG0Prob)
				bound = (rng >> rcProbBits) * p
				if code < bound {
					rng = bound
					*isRepG0Prob = uint16(p + ((rcProbTotal - p) >> rcMoveBits))
					if rng < rcTopValue {
						rng <<= 8
						if srcPos < srcLen {
							code = (code << 8) | uint32(src[srcPos])
							srcPos++
						} else {
							code <<= 8
							overread++
						}
					}
					// isRep0Long
					isRep0LongProb := &s.model.isRep0Long[state][posState]
					p = uint32(*isRep0LongProb)
					bound = (rng >> rcProbBits) * p
					if code < bound {
						rng = bound
						*isRep0LongProb = uint16(p + ((rcProbTotal - p) >> rcMoveBits))
						if rng < rcTopValue {
							rng <<= 8
							if srcPos < srcLen {
								code = (code << 8) | uint32(src[srcPos])
								srcPos++
							} else {
								code <<= 8
								overread++
							}
						}
						if reps[0] <= 0 || reps[0] > pos {
							return nil, errors.New("lzrc: invalid short rep offset")
						}
						b := out[pos-reps[0]]
						out[pos] = b
						prevByte = b
						pos++
						state = lzNextShortRepState(state)
						continue
					}
					rng -= bound
					code -= bound
					*isRep0LongProb = uint16(p - (p >> rcMoveBits))
					if rng < rcTopValue {
						rng <<= 8
						if srcPos < srcLen {
							code = (code << 8) | uint32(src[srcPos])
							srcPos++
						} else {
							code <<= 8
							overread++
						}
					}
				} else {
					rng -= bound
					code -= bound
					*isRepG0Prob = uint16(p - (p >> rcMoveBits))
					if rng < rcTopValue {
						rng <<= 8
						if srcPos < srcLen {
							code = (code << 8) | uint32(src[srcPos])
							srcPos++
						} else {
							code <<= 8
							overread++
						}
					}
					var dist int
					isRepG1Prob := &s.model.isRepG1[state]
					p = uint32(*isRepG1Prob)
					bound = (rng >> rcProbBits) * p
					if code < bound {
						rng = bound
						*isRepG1Prob = uint16(p + ((rcProbTotal - p) >> rcMoveBits))
						if rng < rcTopValue {
							rng <<= 8
							if srcPos < srcLen {
								code = (code << 8) | uint32(src[srcPos])
								srcPos++
							} else {
								code <<= 8
								overread++
							}
						}
						dist = reps[1]
					} else {
						rng -= bound
						code -= bound
						*isRepG1Prob = uint16(p - (p >> rcMoveBits))
						if rng < rcTopValue {
							rng <<= 8
							if srcPos < srcLen {
								code = (code << 8) | uint32(src[srcPos])
								srcPos++
							} else {
								code <<= 8
								overread++
							}
						}
						dist = reps[2]
						reps[2] = reps[1]
					}
					reps[1] = reps[0]
					reps[0] = dist
				}
				// decode rep length
				lm := &s.model.repLen
				s.rc.rng, s.rc.code, s.rc.src, s.rc.pos, s.rc.overread = rng, code, src, srcPos, overread
				mLen = s.rc.decodeLen(lm, posState)
				rng, code, srcPos, overread = s.rc.rng, s.rc.code, s.rc.pos, s.rc.overread
				state = lzNextRepState(state)
			} else {
				rng = bound
				*isRepProb = uint16(p + ((rcProbTotal - p) >> rcMoveBits))
				if rng < rcTopValue {
					rng <<= 8
					if srcPos < srcLen {
						code = (code << 8) | uint32(src[srcPos])
						srcPos++
					} else {
						code <<= 8
						overread++
					}
				}

				s.rc.rng, s.rc.code, s.rc.src, s.rc.pos, s.rc.overread = rng, code, src, srcPos, overread
				mLen = s.rc.decodeLen(&s.model.lenModel, posState)
				lenSlot := mLen - lzMinMatch
				if lenSlot > 3 {
					lenSlot = 3
				}
				slot := s.rc.decodeTree(s.model.posSlot[lenSlot][:], 6)
				var dist uint32
				if slot < 4 {
					dist = slot
				} else {
					footerBits := int((slot >> 1) - 1)
					base := uint32(2|(slot&1)) << footerBits
					if slot < 14 {
						dist = base + s.rc.decodeReverseTree(s.model.posDec[base-slot:], footerBits)
					} else {
						dist = base + (s.rc.decodeDirectBits(footerBits-4) << 4)
						dist += s.rc.decodeReverseTree(s.model.posAlign[:], 4)
					}
				}
				rng, code, srcPos, overread = s.rc.rng, s.rc.code, s.rc.pos, s.rc.overread

				mDist := int(dist) + 1
				if mDist <= 0 || mDist > lzMaxWindow {
					return nil, errors.New("lzrc: distance out of range")
				}
				reps[2] = reps[1]
				reps[1] = reps[0]
				reps[0] = mDist
				state = lzNextMatchState(state)
			}

			dist := reps[0]
			if dist <= 0 || dist > pos {
				return nil, errors.New("lzrc: match offset exceeds output position")
			}
			copyLen := mLen
			if pos+copyLen > rawSize {
				return nil, errors.New("lzrc: match exceeds rawSize")
			}
			if pos+copyLen > want {
				copyLen = want - pos
			}
			if dist >= copyLen {
				copy(out[pos:pos+copyLen], out[pos-dist:pos-dist+copyLen])
			} else {
				for i := 0; i < copyLen; i++ {
					out[pos+i] = out[pos-dist+i]
				}
			}
			pos += copyLen
			prevByte = out[pos-1]
		}
		if overread > 5 {
			return nil, errors.New("lzrc: unexpected EOF")
		}
	}
	if overread > 5 {
		return nil, errors.New("lzrc: stream truncated")
	}
	return out, nil
}

const (
	bigLZWindow   = 8 << 20  // 8 MiB cross-section/object dedup window
	bigLZMinDist  = 24 << 10 // let flate handle <24 KiB local matches
	bigLZMinMatch = 16       // only emit long matches that beat flate Huffman coding
	bigLZHashBits = 17
	bigLZHashSize = 1 << bigLZHashBits
)

type bigLZHashState struct {
	tab     []uint32
	baseOff uint32
}

var bigLZHashPool = sync.Pool{
	New: func() any {
		return &bigLZHashState{
			tab:     make([]uint32, bigLZHashSize),
			baseOff: 1,
		}
	},
}

// bigLZCompress deduplicates long-distance (>= 24 KiB, <= 8 MiB) matches using
// a fast byte-aligned format so a subsequent fast flate pass gets large-window
// compression ratios at high throughput. Returns nil if no worthwhile savings.
func bigLZCompress(src []byte) []byte {
	n := len(src)
	if n < bigLZMinDist+bigLZMinMatch {
		return nil
	}
	st := bigLZHashPool.Get().(*bigLZHashState)
	if uint64(st.baseOff)+uint64(n) >= 1<<32 {
		clear(st.tab)
		st.baseOff = 1
	}
	tab := st.tab
	baseOff := st.baseOff
	st.baseOff += uint32(n)
	defer bigLZHashPool.Put(st)

	const hashMul = uint32(2654435761)
	out := make([]byte, 0, n)
	litStart := 0
	p := 0
	limit := n - 16
	saved := 0
	miss := 0

	flushLits := func(end int) {
		for litStart < end {
			chunk := end - litStart
			if chunk <= 127 {
				out = append(out, byte(chunk-1))
				out = append(out, src[litStart:litStart+chunk]...)
				litStart += chunk
			} else {
				if chunk > 65535+128 {
					chunk = 65535 + 128
				}
				rem := uint16(chunk - 128)
				out = append(out, 0x7f, byte(rem), byte(rem>>8))
				out = append(out, src[litStart:litStart+chunk]...)
				litStart += chunk
			}
		}
	}

	for p < limit {
		v := binary.LittleEndian.Uint32(src[p:])
		h := (v * hashMul) >> (32 - bigLZHashBits)
		rawPrev := tab[h]
		tab[h] = baseOff + uint32(p)

		if rawPrev >= baseOff {
			prev := int(rawPrev - baseOff)
			dist := p - prev
			if dist >= bigLZMinDist && dist <= bigLZWindow && binary.LittleEndian.Uint64(src[prev:]) == binary.LittleEndian.Uint64(src[p:]) {
				mLen := 8
				for p+mLen+8 <= n && binary.LittleEndian.Uint64(src[prev+mLen:]) == binary.LittleEndian.Uint64(src[p+mLen:]) {
					mLen += 8
				}
				for p+mLen < n && src[prev+mLen] == src[p+mLen] {
					mLen++
				}
				if mLen >= bigLZMinMatch {
					flushLits(p)
					lc := mLen - 4
					tag := byte(0x80)
					if dist-1 >= 65536 {
						tag |= 0x40
					}
					if lc < 63 {
						tag |= byte(lc)
						out = append(out, tag)
					} else {
						tag |= 63
						out = append(out, tag)
						rem := lc - 63
						for rem >= 255 {
							out = append(out, 255)
							rem -= 255
						}
						out = append(out, byte(rem))
					}
					d := uint32(dist - 1)
					out = append(out, byte(d), byte(d>>8))
					if d >= 65536 {
						out = append(out, byte(d>>16))
					}
					saved += mLen - 5
					p += mLen
					litStart = p
					miss = 0
					continue
				}
			}
		}
		miss++
		step := 1 + (miss >> 6)
		if step > 3 {
			step = 3
		}
		p += step
	}
	if saved < 1024 {
		return nil
	}
	flushLits(n)
	if len(out) >= n-1024 {
		return nil
	}
	return out
}

func bigLZDecompress(src []byte, rawSize int) ([]byte, error) {
	if rawSize < 0 || rawSize > packMaxEntrySize {
		return nil, errors.New("biglz: invalid rawSize")
	}
	if rawSize == 0 {
		if len(src) != 0 {
			return nil, errors.New("biglz: trailing bytes")
		}
		return nil, nil
	}
	out := make([]byte, rawSize)
	if err := bigLZDecompressInto(out, src); err != nil {
		return nil, err
	}
	return out, nil
}

func bigLZDecompressInto(out, src []byte) error {
	rawSize := len(out)
	if rawSize > packMaxEntrySize {
		return errors.New("biglz: invalid rawSize")
	}
	if rawSize == 0 {
		if len(src) != 0 {
			return errors.New("biglz: trailing bytes")
		}
		return nil
	}
	pos := 0
	i := 0
	for i < len(src) {
		tag := src[i]
		i++
		if tag < 0x80 {
			var litLen int
			if tag < 0x7f {
				litLen = int(tag) + 1
			} else {
				if i+2 > len(src) {
					return errors.New("biglz: truncated extended literal len")
				}
				litLen = 128 + (int(src[i]) | (int(src[i+1]) << 8))
				i += 2
			}
			if i+litLen > len(src) || pos+litLen > rawSize {
				return errors.New("biglz: literal out of bounds")
			}
			if litLen <= 8 && i+8 <= len(src) && pos+8 <= rawSize {
				binary.LittleEndian.PutUint64(out[pos:], binary.LittleEndian.Uint64(src[i:]))
			} else {
				copy(out[pos:pos+litLen], src[i:i+litLen])
			}
			i += litLen
			pos += litLen
			continue
		}
		is3 := (tag & 0x40) != 0
		mLen := int(tag & 0x3f)
		if mLen == 63 {
			for {
				if i >= len(src) {
					return errors.New("biglz: truncated match length")
				}
				b := int(src[i])
				i++
				mLen += b
				if pos+4+mLen > rawSize {
					return errors.New("biglz: match length exceeds rawSize")
				}
				if b < 255 {
					break
				}
			}
		}
		mLen += 4
		needDist := 2
		if is3 {
			needDist = 3
		}
		if i+needDist > len(src) {
			return errors.New("biglz: truncated match distance")
		}
		dist := int(src[i]) | (int(src[i+1]) << 8)
		if is3 {
			dist |= int(src[i+2]) << 16
		}
		i += needDist
		dist++
		if dist <= 0 || dist > pos || pos+mLen > rawSize {
			return errors.New("biglz: invalid match bounds")
		}
		if dist >= mLen {
			srcOff := pos - dist
			if mLen <= 16 && dist >= 16 && pos+16 <= rawSize {
				binary.LittleEndian.PutUint64(out[pos:], binary.LittleEndian.Uint64(out[srcOff:]))
				binary.LittleEndian.PutUint64(out[pos+8:], binary.LittleEndian.Uint64(out[srcOff+8:]))
			} else if mLen <= 32 && dist >= 32 && pos+32 <= rawSize {
				binary.LittleEndian.PutUint64(out[pos:], binary.LittleEndian.Uint64(out[srcOff:]))
				binary.LittleEndian.PutUint64(out[pos+8:], binary.LittleEndian.Uint64(out[srcOff+8:]))
				binary.LittleEndian.PutUint64(out[pos+16:], binary.LittleEndian.Uint64(out[srcOff+16:]))
				binary.LittleEndian.PutUint64(out[pos+24:], binary.LittleEndian.Uint64(out[srcOff+24:]))
			} else {
				copy(out[pos:pos+mLen], out[srcOff:srcOff+mLen])
			}
		} else {
			for k := 0; k < mLen; k++ {
				out[pos+k] = out[pos-dist+k]
			}
		}
		pos += mLen
	}
	if pos != rawSize {
		return errors.New("biglz: truncated output")
	}
	return nil
}

type byteReader struct {
	r   interface{ Read([]byte) (int, error) }
	buf [4096]byte
	off int
	n   int
}

func (br *byteReader) readByte() (byte, error) {
	if br.off >= br.n {
		n, err := br.r.Read(br.buf[:])
		if n == 0 {
			if err == nil {
				err = errors.New("biglz: empty read")
			}
			return 0, err
		}
		br.off = 0
		br.n = n
	}
	b := br.buf[br.off]
	br.off++
	return b, nil
}

func (br *byteReader) readFull(dst []byte) error {
	for len(dst) > 0 {
		if br.off < br.n {
			k := copy(dst, br.buf[br.off:br.n])
			br.off += k
			dst = dst[k:]
			continue
		}
		n, err := br.r.Read(br.buf[:])
		if n > 0 {
			br.off = 0
			br.n = n
			continue
		}
		if err == nil {
			err = errors.New("biglz: empty read")
		}
		return err
	}
	return nil
}

func bigLZDecompressPrefixReader(r interface{ Read([]byte) (int, error) }, rawSize, want int) ([]byte, error) {
	if want > rawSize {
		want = rawSize
	}
	if want <= 0 {
		return nil, nil
	}
	br := &byteReader{r: r}
	out := make([]byte, want)
	pos := 0
	for pos < want {
		tag, err := br.readByte()
		if err != nil {
			return nil, err
		}
		if tag < 0x80 {
			var litLen int
			if tag < 0x7f {
				litLen = int(tag) + 1
			} else {
				var lb [2]byte
				if err := br.readFull(lb[:]); err != nil {
					return nil, err
				}
				litLen = 128 + (int(lb[0]) | (int(lb[1]) << 8))
			}
			if pos+litLen > rawSize {
				return nil, errors.New("biglz: prefix literal out of bounds")
			}
			take := litLen
			if pos+take > want {
				take = want - pos
			}
			if err := br.readFull(out[pos : pos+take]); err != nil {
				return nil, err
			}
			pos += take
			continue
		}
		is3 := (tag & 0x40) != 0
		mLen := int(tag & 0x3f)
		if mLen == 63 {
			for {
				b, err := br.readByte()
				if err != nil {
					return nil, err
				}
				mLen += int(b)
				if pos+4+mLen > rawSize {
					return nil, errors.New("biglz: prefix match exceeds rawSize")
				}
				if b < 255 {
					break
				}
			}
		}
		mLen += 4
		var db [3]byte
		need := 2
		if is3 {
			need = 3
		}
		if err := br.readFull(db[:need]); err != nil {
			return nil, err
		}
		dist := int(db[0]) | (int(db[1]) << 8)
		if is3 {
			dist |= int(db[2]) << 16
		}
		dist++
		if dist <= 0 || dist > pos || pos+mLen > rawSize {
			return nil, errors.New("biglz: prefix invalid match bounds")
		}
		copyLen := mLen
		if pos+copyLen > want {
			copyLen = want - pos
		}
		for k := 0; k < copyLen; k++ {
			out[pos+k] = out[pos-dist+k]
		}
		pos += copyLen
	}
	return out, nil
}

