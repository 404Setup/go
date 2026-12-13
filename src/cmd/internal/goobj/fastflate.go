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
	ffMaxCodeLen = 15
	ffLutBits    = 11
	ffLutSize    = 1 << ffLutBits
	ffLutMask    = ffLutSize - 1
	ffMaxLitSyms = 286
	ffMaxDistSym = 30
)

var (
	errFastFlateCorrupt = errors.New("pack flate decode: corrupt deflate stream")
	errFastFlateSize    = errors.New("pack flate decode: size mismatch")
)

type ffHuffTable struct {
	lut     [ffLutSize]uint32 // 0 = invalid, bit 31 set => >ffLutBits, else (len<<16)|sym
	counts  [ffMaxCodeLen + 1]uint16
	offsets [ffMaxCodeLen + 1]uint16
	syms    [288]uint16
	maxLen  int
}

var (
	ffFixedLitTable  ffHuffTable
	ffFixedDistTable ffHuffTable

	ffLenBase  = [29]uint16{3, 4, 5, 6, 7, 8, 9, 10, 11, 13, 15, 17, 19, 23, 27, 31, 35, 43, 51, 59, 67, 83, 99, 115, 131, 163, 195, 227, 258}
	ffLenExtra = [29]uint8{0, 0, 0, 0, 0, 0, 0, 0, 1, 1, 1, 1, 2, 2, 2, 2, 3, 3, 3, 3, 4, 4, 4, 4, 5, 5, 5, 5, 0}

	ffDistBase  = [30]uint16{1, 2, 3, 4, 5, 7, 9, 13, 17, 25, 33, 49, 65, 97, 129, 193, 257, 385, 513, 769, 1025, 1537, 2049, 3073, 4097, 6145, 8193, 12289, 16385, 24577}
	ffDistExtra = [30]uint8{0, 0, 0, 0, 1, 1, 2, 2, 3, 3, 4, 4, 5, 5, 6, 6, 7, 7, 8, 8, 9, 9, 10, 10, 11, 11, 12, 12, 13, 13}

	ffCodeOrder = [19]uint8{16, 17, 18, 0, 8, 7, 9, 6, 10, 5, 11, 4, 12, 3, 13, 2, 14, 1, 15}
)

func init() {
	var litLens [288]uint8
	for i := 0; i <= 143; i++ {
		litLens[i] = 8
	}
	for i := 144; i <= 255; i++ {
		litLens[i] = 9
	}
	for i := 256; i <= 279; i++ {
		litLens[i] = 7
	}
	for i := 280; i <= 287; i++ {
		litLens[i] = 8
	}
	if !ffFixedLitTable.build(litLens[:]) {
		panic("fixed lit table")
	}
	var distLens [32]uint8
	for i := range distLens {
		distLens[i] = 5
	}
	if !ffFixedDistTable.build(distLens[:]) {
		panic("fixed dist table")
	}
}

func (t *ffHuffTable) build(lens []uint8) bool {
	clear(t.counts[:])
	clear(t.lut[:])
	maxLen := 0
	for _, l := range lens {
		if int(l) > ffMaxCodeLen {
			return false
		}
		if l > 0 {
			t.counts[l]++
			if int(l) > maxLen {
				maxLen = int(l)
			}
		}
	}
	t.maxLen = maxLen
	if maxLen == 0 {
		// Degenerate empty table (valid e.g. for unused dist alphabet with 1 zero-length entry).
		return true
	}

	left := 1
	for l := 1; l <= ffMaxCodeLen; l++ {
		left <<= 1
		left -= int(t.counts[l])
		if left < 0 {
			return false
		}
	}

	var offs [ffMaxCodeLen + 1]uint16
	for l := 1; l < ffMaxCodeLen; l++ {
		offs[l+1] = offs[l] + t.counts[l]
	}
	copy(t.offsets[:], offs[:])

	for sym, l := range lens {
		if l != 0 {
			t.syms[offs[l]] = uint16(sym)
			offs[l]++
		}
	}

	// Build bit-reversed canonical codes and populate ffLutSize table.
	code := 0
	idx := 0
	for l := 1; l <= maxLen; l++ {
		cnt := int(t.counts[l])
		if cnt == 0 {
			code <<= 1
			continue
		}
		if l <= ffLutBits {
			step := 1 << l
			valBase := uint32(l) << 16
			for k := 0; k < cnt; k++ {
				sym := t.syms[idx]
				idx++
				rev := int(bits.Reverse16(uint16(code)) >> (16 - l))
				entry := valBase | uint32(sym)
				for pos := rev; pos < ffLutSize; pos += step {
					t.lut[pos] = entry
				}
				code++
			}
		} else {
			for k := 0; k < cnt; k++ {
				idx++
				revPrefix := int(bits.Reverse16(uint16(code))>>(16-l)) & ffLutMask
				if t.lut[revPrefix] == 0 {
					t.lut[revPrefix] = 0x80000000 | uint32(l)
				}
				code++
			}
		}
		code <<= 1
	}
	return true
}

type ffBitReader struct {
	src   []byte
	pos   int
	bits  uint64
	nbits uint
}

func (br *ffBitReader) refill() {
	if br.nbits <= 55 {
		if br.pos+8 <= len(br.src) {
			br.bits |= binary.LittleEndian.Uint64(br.src[br.pos:]) << br.nbits
			consumed := (63 - br.nbits) >> 3
			br.pos += int(consumed)
			br.nbits += consumed << 3
			return
		}
		br.refillTail()
	}
}

func (br *ffBitReader) refillTail() {
	for br.nbits <= 55 && br.pos < len(br.src) {
		br.bits |= uint64(br.src[br.pos]) << br.nbits
		br.pos++
		br.nbits += 8
	}
}

func (br *ffBitReader) readBits(n uint) (uint32, bool) {
	if br.nbits < n {
		br.refill()
		if br.nbits < n {
			return 0, false
		}
	}
	v := uint32(br.bits) & ((1 << n) - 1)
	br.bits >>= n
	br.nbits -= n
	return v, true
}

func (br *ffBitReader) decodeSym(t *ffHuffTable) (int, bool) {
	if br.nbits < uint(t.maxLen) {
		br.refill()
	}
	if br.nbits == 0 {
		return 0, false
	}
	entry := t.lut[uint(br.bits)&ffLutMask]
	if entry != 0 && (entry&0x80000000) == 0 {
		l := uint(entry >> 16)
		if br.nbits < l {
			return 0, false
		}
		br.bits >>= l
		br.nbits -= l
		return int(entry & 0xffff), true
	}
	return br.decodeSymSlow(t)
}

func (br *ffBitReader) decodeSymSlow(t *ffHuffTable) (int, bool) {
	if t.maxLen == 0 {
		return 0, false
	}
	code := 0
	first := 0
	index := 0
	for l := 1; l <= t.maxLen; l++ {
		if br.nbits == 0 {
			br.refill()
			if br.nbits == 0 {
				return 0, false
			}
		}
		code |= int(br.bits & 1)
		br.bits >>= 1
		br.nbits--
		cnt := int(t.counts[l])
		if code-cnt < first {
			return int(t.syms[index+(code-first)]), true
		}
		index += cnt
		first += cnt
		first <<= 1
		code <<= 1
	}
	return 0, false
}

func fastFlateDecodeInto(dst, src, dict []byte) error {
	out, err := fastFlateDecode(dst[:0], src, dict, len(dst), true)
	if err != nil {
		return err
	}
	if len(out) != len(dst) {
		return errFastFlateSize
	}
	return nil
}

func fastFlateDecodeAppend(dst, src, dict []byte, maxLen int) ([]byte, error) {
	return fastFlateDecode(dst, src, dict, maxLen, false)
}

type ffDecodeTables struct {
	litTbl   ffHuffTable
	distTbl  ffHuffTable
	clTbl    ffHuffTable
	clLens   [19]uint8
	codeLens [288 + 32]uint8
}

var ffDecodeTablesPool = sync.Pool{
	New: func() any {
		return new(ffDecodeTables)
	},
}

func fastFlateDecode(out, src, dict []byte, maxOut int, exact bool) ([]byte, error) {
	br := ffBitReader{src: src}
	tbls := ffDecodeTablesPool.Get().(*ffDecodeTables)
	defer ffDecodeTablesPool.Put(tbls)
	litTbl := &tbls.litTbl
	distTbl := &tbls.distTbl
	clTbl := &tbls.clTbl
	clLens := &tbls.clLens
	codeLens := &tbls.codeLens

	for {
		hdr, ok := br.readBits(3)
		if !ok {
			return nil, errFastFlateCorrupt
		}
		bfinal := (hdr & 1) != 0
		btype := hdr >> 1

		if btype == 0 {
			// Stored block: discard partial byte bits and rewind unused buffered whole bytes.
			remBits := br.nbits & 7
			br.bits >>= remBits
			br.nbits -= remBits
			br.pos -= int(br.nbits >> 3)
			br.bits = 0
			br.nbits = 0
			if br.pos+4 > len(br.src) {
				return nil, errFastFlateCorrupt
			}
			blen := binary.LittleEndian.Uint16(br.src[br.pos:])
			nlen := binary.LittleEndian.Uint16(br.src[br.pos+2:])
			br.pos += 4
			if blen != ^nlen {
				return nil, errFastFlateCorrupt
			}
			if br.pos+int(blen) > len(br.src) {
				return nil, errFastFlateCorrupt
			}
			if len(out)+int(blen) > maxOut {
				return nil, errFastFlateSize
			}
			out = append(out, br.src[br.pos:br.pos+int(blen)]...)
			br.pos += int(blen)
			if bfinal {
				break
			}
			continue
		}

		var lt, dt *ffHuffTable
		if btype == 1 {
			lt = &ffFixedLitTable
			dt = &ffFixedDistTable
		} else if btype == 2 {
			hlitBits, ok1 := br.readBits(5)
			hdistBits, ok2 := br.readBits(5)
			hclenBits, ok3 := br.readBits(4)
			if !ok1 || !ok2 || !ok3 {
				return nil, errFastFlateCorrupt
			}
			hlit := int(hlitBits) + 257
			hdist := int(hdistBits) + 1
			hclen := int(hclenBits) + 4
			if hlit > 286 || hdist > 30 {
				return nil, errFastFlateCorrupt
			}
			clear(clLens[:])
			for i := 0; i < hclen; i++ {
				v, ok := br.readBits(3)
				if !ok {
					return nil, errFastFlateCorrupt
				}
				clLens[ffCodeOrder[i]] = uint8(v)
			}
			if !clTbl.build(clLens[:]) {
				return nil, errFastFlateCorrupt
			}
			total := hlit + hdist
			i := 0
			for i < total {
				sym, ok := br.decodeSym(clTbl)
				if !ok {
					return nil, errFastFlateCorrupt
				}
				if sym < 16 {
					codeLens[i] = uint8(sym)
					i++
				} else if sym == 16 {
					if i == 0 {
						return nil, errFastFlateCorrupt
					}
					rep, ok := br.readBits(2)
					if !ok {
						return nil, errFastFlateCorrupt
					}
					cnt := int(rep) + 3
					if i+cnt > total {
						return nil, errFastFlateCorrupt
					}
					prev := codeLens[i-1]
					for k := 0; k < cnt; k++ {
						codeLens[i+k] = prev
					}
					i += cnt
				} else if sym == 17 {
					rep, ok := br.readBits(3)
					if !ok {
						return nil, errFastFlateCorrupt
					}
					cnt := int(rep) + 3
					if i+cnt > total {
						return nil, errFastFlateCorrupt
					}
					clear(codeLens[i : i+cnt])
					i += cnt
				} else if sym == 18 {
					rep, ok := br.readBits(7)
					if !ok {
						return nil, errFastFlateCorrupt
					}
					cnt := int(rep) + 11
					if i+cnt > total {
						return nil, errFastFlateCorrupt
					}
					clear(codeLens[i : i+cnt])
					i += cnt
				} else {
					return nil, errFastFlateCorrupt
				}
			}
			if codeLens[256] == 0 {
				return nil, errFastFlateCorrupt
			}
			if !litTbl.build(codeLens[:hlit]) || !distTbl.build(codeLens[hlit:total]) {
				return nil, errFastFlateCorrupt
			}
			lt = litTbl
			dt = distTbl
		} else {
			return nil, errFastFlateCorrupt
		}

		// Decode compressed symbols for this block with bit reader state in local variables.
		bitBuf := br.bits
		nbits := br.nbits
		pos := br.pos
		srcLen := len(src)
		llut := &lt.lut
		dlut := &dt.lut

		for {
			if nbits < 40 {
				if pos+8 <= srcLen {
					bitBuf |= binary.LittleEndian.Uint64(src[pos:]) << nbits
					consumed := (63 - nbits) >> 3
					pos += int(consumed)
					nbits += consumed << 3
				} else {
					for nbits <= 55 && pos < srcLen {
						bitBuf |= uint64(src[pos]) << nbits
						pos++
						nbits += 8
					}
				}
			}

			var sym int
			if nbits >= 22 {
				entry1 := llut[uint(bitBuf)&ffLutMask]
				if entry1 != 0 && (entry1&0x80000000) == 0 {
					l1 := uint(entry1 >> 16)
					sym1 := int(entry1 & 0xffff)
					bitBuf >>= l1
					nbits -= l1
					if sym1 < 256 {
						entry2 := llut[uint(bitBuf)&ffLutMask]
						if entry2 != 0 && (entry2&0x80000000) == 0 && int(entry2&0xffff) < 256 {
							l2 := uint(entry2 >> 16)
							bitBuf >>= l2
							nbits -= l2
							n := len(out)
							if n+2 <= cap(out) && n+2 <= maxOut {
								out = out[:n+2]
								out[n] = byte(sym1)
								out[n+1] = byte(entry2 & 0xff)
								continue
							}
							if n+2 > maxOut {
								return nil, errFastFlateSize
							}
							out = append(out, byte(sym1), byte(entry2&0xff))
							continue
						}
						if len(out) >= maxOut {
							return nil, errFastFlateSize
						}
						out = append(out, byte(sym1))
						continue
					}
					sym = sym1
					goto haveSym
				}
			}
			{
				br.bits = bitBuf
				br.nbits = nbits
				br.pos = pos
				var ok bool
				sym, ok = br.decodeSym(lt)
				bitBuf = br.bits
				nbits = br.nbits
				pos = br.pos
				if !ok {
					return nil, errFastFlateCorrupt
				}
				if sym < 256 {
					if len(out) >= maxOut {
						return nil, errFastFlateSize
					}
					out = append(out, byte(sym))
					continue
				}
			}

		haveSym:
			if sym == 256 {
				break
			}
			if sym >= 286 {
				return nil, errFastFlateCorrupt
			}
			lenIdx := sym - 257
			length := int(ffLenBase[lenIdx])
			if ex := uint(ffLenExtra[lenIdx]); ex > 0 {
				if nbits < ex {
					for nbits <= 55 && pos < srcLen {
						bitBuf |= uint64(src[pos]) << nbits
						pos++
						nbits += 8
					}
					if nbits < ex {
						return nil, errFastFlateCorrupt
					}
				}
				length += int(uint32(bitBuf) & ((1 << ex) - 1))
				bitBuf >>= ex
				nbits -= ex
			}

			var dsym int
			if nbits >= ffLutBits {
				de := dlut[uint(bitBuf)&ffLutMask]
				if de != 0 && (de&0x80000000) == 0 {
					dl := uint(de >> 16)
					bitBuf >>= dl
					nbits -= dl
					dsym = int(de & 0xffff)
					goto haveDistSym
				}
			} else if nbits > 0 {
				de := dlut[uint(bitBuf)&ffLutMask]
				if de != 0 && (de&0x80000000) == 0 {
					dl := uint(de >> 16)
					if nbits >= dl {
						bitBuf >>= dl
						nbits -= dl
						dsym = int(de & 0xffff)
						goto haveDistSym
					}
				}
			}
			{
				br.bits = bitBuf
				br.nbits = nbits
				br.pos = pos
				var ok bool
				dsym, ok = br.decodeSym(dt)
				bitBuf = br.bits
				nbits = br.nbits
				pos = br.pos
				if !ok {
					return nil, errFastFlateCorrupt
				}
			}
		haveDistSym:
			if dsym >= 30 {
				return nil, errFastFlateCorrupt
			}
			dist := int(ffDistBase[dsym])
			if dex := uint(ffDistExtra[dsym]); dex > 0 {
				if nbits < dex {
					if pos+8 <= srcLen {
						bitBuf |= binary.LittleEndian.Uint64(src[pos:]) << nbits
						consumed := (63 - nbits) >> 3
						pos += int(consumed)
						nbits += consumed << 3
					} else {
						for nbits <= 55 && pos < srcLen {
							bitBuf |= uint64(src[pos]) << nbits
							pos++
							nbits += 8
						}
					}
					if nbits < dex {
						return nil, errFastFlateCorrupt
					}
				}
				dist += int(uint32(bitBuf) & ((1 << dex) - 1))
				bitBuf >>= dex
				nbits -= dex
			}

			cur := len(out)
			if cur+length > maxOut {
				return nil, errFastFlateSize
			}
			if dist <= cur {
				// Fast extend out and copy.
				if cur+length <= cap(out) {
					out = out[:cur+length]
				} else {
					need := cur + length
					newCap := cap(out) * 2
					if newCap < need {
						newCap = need
					}
					if newCap > maxOut {
						newCap = maxOut
					}
					nb := make([]byte, need, newCap)
					copy(nb, out)
					out = nb
				}
				if dist >= length {
					srcOff := cur - dist
					if length <= 8 && dist >= 8 && cur+8 <= maxOut && cur+8 <= cap(out) {
						out8 := out[:cur+8]
						binary.LittleEndian.PutUint64(out8[cur:], binary.LittleEndian.Uint64(out8[srcOff:]))
					} else if length <= 16 && dist >= 16 && cur+16 <= maxOut && cur+16 <= cap(out) {
						out16 := out[:cur+16]
						binary.LittleEndian.PutUint64(out16[cur:], binary.LittleEndian.Uint64(out16[srcOff:]))
						binary.LittleEndian.PutUint64(out16[cur+8:], binary.LittleEndian.Uint64(out16[srcOff+8:]))
					} else {
						copy(out[cur:cur+length], out[srcOff:srcOff+length])
					}
				} else if dist == 1 {
					b := out[cur-1]
					dstSlice := out[cur : cur+length]
					for k := range dstSlice {
						dstSlice[k] = b
					}
				} else {
					for k := 0; k < length; k++ {
						out[cur+k] = out[cur-dist+k]
					}
				}
			} else {
				back := dist - cur
				if back > len(dict) {
					return nil, errFastFlateCorrupt
				}
				dictOff := len(dict) - back
				fromDict := min(back, length)
				out = append(out, dict[dictOff:dictOff+fromDict]...)
				rem := length - fromDict
				if rem > 0 {
					start := len(out)
					if start+rem <= cap(out) {
						out = out[:start+rem]
					} else {
						out = append(out, make([]byte, rem)...)
					}
					if dist >= rem {
						copy(out[start:start+rem], out[start-dist:start-dist+rem])
					} else {
						for k := 0; k < rem; k++ {
							out[start+k] = out[start-dist+k]
						}
					}
				}
			}
		}

		br.bits = bitBuf
		br.nbits = nbits
		br.pos = pos

		if bfinal {
			break
		}
	}

	if exact && len(out) != maxOut {
		return nil, errFastFlateSize
	}
	return out, nil
}
