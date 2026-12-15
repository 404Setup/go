// Copyright 2026 The Go Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package cache

import (
	"bytes"
	"cmd/go/internal/lockedfile"
	"cmd/internal/goobj"
	"encoding/binary"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"io/fs"
	"math"
	"os"
	"path/filepath"
	"time"
)

const (
	numShards = 4

	idxHeaderSize = 32 // magic(8) + gen(8) + count(4) + cap(4) + reserved(8)
	idxRecSize    = 96 // ActionID(32) + OutputID(32) + Size(8) + Time(8) + Used(8) + Flags(4) + CRC32(4)
	idxInitCap    = 32
	idxMaxCap     = 1 << 24
	idxFlagOcc    = uint32(1 << 0)

	pidxHeaderSize = 32 // magic(8) + gen(8) + count(4) + cap(4) + packEnd(8)
	pidxSlotSize   = 64 // OutputID(32) + PackOff(8) + StoredSize(4) + RawSize(4) + UsedNano(8) + Flags(4) + SlotCRC(4)
	pidxInitCap    = 32
	pidxMaxCap     = 1 << 24
	pidxFlagOcc    = uint32(1 << 31)
	pidxFlagDel    = uint32(1 << 30)
	pidxCodecMask  = uint32(0x3fffffff)

	packFileHeaderSize = 16
	packHeaderSize     = 60 // magic(4) + OutputID(32) + StoredSize(4) + UsedNano(8) + CodecFlags(4) + RawSize(4) + PayloadCRC(4)
	defaultMaxPackSize = 64 << 20
	maxPackPayloadSize = defaultMaxPackSize
	maxPackShardSize   = int64(8) << 30
	packProbeWindow    = 16
)

var (
	idxMagic      string
	pidxMagic     string
	packFileMagic string
	packMagic     string
	hexByte       [256]string
)

func init() {
	for i := range 256 {
		hexByte[i] = fmt.Sprintf("%02x", i)
	}
	d := goobj.PackDictChecksum()
	tag := hexByte[byte(d>>8)] + hexByte[byte(d)]
	idxMagic = "IDX" + tag + "\n"
	pidxMagic = "PID" + tag + "\n"
	packFileMagic = "PK3" + tag + "\n"
	packMagic = "P" + hexByte[byte(d>>16)] + string('0'+byte(d%10))
}

func shardOf(b byte) byte {
	return b >> 6
}

func (c *DiskCache) maxPackSize() int {
	if c.maxPackLimit > 0 {
		return c.maxPackLimit
	}
	return defaultMaxPackSize
}

func (c *DiskCache) idxPath(shard byte) string {
	return filepath.Join(c.dir, hexByte[shard], "idx")
}

func (c *DiskCache) pidxPath(shard byte) string {
	return filepath.Join(c.dir, hexByte[shard], "pidx")
}

func (c *DiskCache) packPath(shard byte) string {
	return filepath.Join(c.dir, hexByte[shard], "pack")
}

func writeAllAt(f *lockedfile.File, p []byte, off int64) error {
	for len(p) > 0 {
		n, err := f.WriteAt(p, off)
		if err != nil {
			return err
		}
		p = p[n:]
		off += int64(n)
	}
	return nil
}

func (c *DiskCache) shouldMarkUsed(used time.Time) (time.Time, bool) {
	interval := mtimeInterval
	if c.trimBuildCache && isYoungGen(used) {
		interval = usedAfter30m
	}
	if now := c.now(); now.Sub(used) >= interval {
		if c.trimBuildCache {
			return now.Truncate(time.Minute).Add(-30 * time.Second), true
		}
		return now, true
	}
	return time.Time{}, false
}

func (c *DiskCache) rewriteUsedTime(prevUsed time.Time) time.Time {
	mark := c.writeTime()
	if !c.trimBuildCache {
		return mark
	}
	tenured := mark.Add(-30 * time.Second)
	switch {
	case isYoungGen(prevUsed):
		if mark.Sub(prevUsed) >= usedAfter30m {
			return tenured
		}
		if !prevUsed.After(mark) {
			return prevUsed
		}
	case !prevUsed.After(tenured):
		return tenured
	}
	return mark
}

func (c *DiskCache) refreshEntryTime(used time.Time) (time.Time, bool) {
	if !c.trimBuildCache || !isYoungGen(used) {
		return c.shouldMarkUsed(used)
	}
	if now := c.now(); now.Sub(used) >= mtimeInterval {
		return now.Truncate(time.Minute), true
	}
	return time.Time{}, false
}

func encodeIdxHeader(dst []byte, gen uint64, count, cap uint32) {
	copy(dst[0:8], idxMagic)
	binary.LittleEndian.PutUint64(dst[8:16], gen)
	binary.LittleEndian.PutUint32(dst[16:20], count)
	binary.LittleEndian.PutUint32(dst[20:24], cap)
	binary.LittleEndian.PutUint64(dst[24:32], 0)
}

func parseIdxHeader(data []byte) (gen uint64, count, cap uint32, ok bool) {
	if len(data) < idxHeaderSize || string(data[0:8]) != idxMagic {
		return 0, 0, 0, false
	}
	gen = binary.LittleEndian.Uint64(data[8:16])
	count = binary.LittleEndian.Uint32(data[16:20])
	cap = binary.LittleEndian.Uint32(data[20:24])
	if cap < idxInitCap || cap > idxMaxCap || (cap&(cap-1)) != 0 || count > cap {
		return 0, 0, 0, false
	}
	return gen, count, cap, true
}

func encodeIdxRecord(dst []byte, id ActionID, out OutputID, size, tm, used int64, flags uint32) {
	copy(dst[0:32], id[:])
	copy(dst[32:64], out[:])
	binary.LittleEndian.PutUint64(dst[64:72], uint64(size))
	binary.LittleEndian.PutUint64(dst[72:80], uint64(tm))
	binary.LittleEndian.PutUint64(dst[80:88], uint64(used))
	binary.LittleEndian.PutUint32(dst[88:92], flags|idxFlagOcc)
	binary.LittleEndian.PutUint32(dst[92:96], crc32.ChecksumIEEE(dst[0:92]))
}

func decodeIdxRecord(src []byte) (id ActionID, out OutputID, size, tm, used int64, flags uint32, ok bool) {
	if len(src) < idxRecSize {
		return ActionID{}, OutputID{}, 0, 0, 0, 0, false
	}
	flags = binary.LittleEndian.Uint32(src[88:92])
	if flags&idxFlagOcc == 0 {
		return ActionID{}, OutputID{}, 0, 0, 0, 0, false
	}
	wantCRC := binary.LittleEndian.Uint32(src[92:96])
	if crc32.ChecksumIEEE(src[0:92]) != wantCRC {
		return ActionID{}, OutputID{}, 0, 0, 0, 0, false
	}
	copy(id[:], src[0:32])
	copy(out[:], src[32:64])
	size = int64(binary.LittleEndian.Uint64(src[64:72]))
	tm = int64(binary.LittleEndian.Uint64(src[72:80]))
	used = int64(binary.LittleEndian.Uint64(src[80:88]))
	if size < 0 || tm < 0 || used < 0 {
		return ActionID{}, OutputID{}, 0, 0, 0, 0, false
	}
	return id, out, size, tm, used, flags, true
}

func idxLookupAt(f io.ReaderAt, cap uint32, id ActionID) (slotOff int64, out OutputID, size, tm, used int64, flags uint32, found bool) {
	mask := uint64(cap - 1)
	start := binary.LittleEndian.Uint64(id[:8]) & mask
	var buf [packProbeWindow * idxRecSize]byte
	for scanned := uint32(0); scanned < cap; {
		idx := uint32((start + uint64(scanned)) & mask)
		nSlots := min(packProbeWindow, cap-idx)
		nSlots = min(nSlots, cap-scanned)
		off := int64(idxHeaderSize) + int64(idx)*idxRecSize
		need := int(nSlots) * idxRecSize
		n, err := f.ReadAt(buf[:need], off)
		if err != nil && !errors.Is(err, io.EOF) {
			return 0, OutputID{}, 0, 0, 0, 0, false
		}
		avail := n / idxRecSize
		if avail == 0 {
			return 0, OutputID{}, 0, 0, 0, 0, false
		}
		for i := 0; i < avail; i++ {
			rec := buf[i*idxRecSize : (i+1)*idxRecSize]
			rf := binary.LittleEndian.Uint32(rec[88:92])
			if rf&idxFlagOcc == 0 {
				// Empty slot terminates open-addressed chain; if CRC on zeroed slot wasn't set, chain ends.
				return 0, OutputID{}, 0, 0, 0, 0, false
			}
			if bytes.Equal(rec[0:32], id[:]) {
				_, o, sz, t, u, fl, ok := decodeIdxRecord(rec)
				if ok {
					return off + int64(i)*idxRecSize, o, sz, t, u, fl, true
				}
			}
		}
		scanned += uint32(avail)
	}
	return 0, OutputID{}, 0, 0, 0, 0, false
}

type idxShardCache struct {
	unsupported bool
	missing     bool
	gen         uint64
	roFile      *os.File
	slots       map[ActionID]int64
}

func (c *DiskCache) invalidateIdxMemLocked(shard int) {
	if m := c.idxMem[shard]; m != nil {
		if m.roFile != nil {
			_ = m.roFile.Close()
		}
		c.idxMem[shard] = nil
	}
}

func (c *DiskCache) loadIdxMemLocked(shard int) *idxShardCache {
	if m := c.idxMem[shard]; m != nil {
		if m.unsupported {
			return m
		}
		if m.missing {
			if _, err := os.Stat(c.idxPath(byte(shard))); os.IsNotExist(err) {
				return m
			}
		} else if m.roFile != nil {
			var hdr [idxHeaderSize]byte
			if n, err := m.roFile.ReadAt(hdr[:], 0); err == nil && n == idxHeaderSize {
				if gen, _, _, ok := parseIdxHeader(hdr[:]); ok && gen == m.gen {
					return m
				}
			}
		}
	}
	c.invalidateIdxMemLocked(shard)

	p := c.idxPath(byte(shard))
	f, err := lockedfile.Open(p)
	if err != nil {
		if errors.Is(err, errors.ErrUnsupported) {
			m := &idxShardCache{unsupported: true}
			c.idxMem[shard] = m
			return m
		}
		if errors.Is(err, fs.ErrNotExist) {
			m := &idxShardCache{missing: true}
			c.idxMem[shard] = m
			return m
		}
		return nil
	}
	data, rerr := io.ReadAll(f)
	f.Close()
	if rerr != nil {
		return nil
	}
	gen, count, cap, ok := parseIdxHeader(data)
	if !ok || len(data) < idxHeaderSize+int(cap)*idxRecSize {
		return nil
	}
	slots := make(map[ActionID]int64, count)
	for i := uint32(0); i < cap; i++ {
		off := idxHeaderSize + int(i)*idxRecSize
		rec := data[off : off+idxRecSize]
		id, _, _, _, _, _, recOK := decodeIdxRecord(rec)
		if recOK {
			slots[id] = int64(off)
		}
	}
	ro, err := os.Open(p)
	if err != nil {
		return nil
	}
	m := &idxShardCache{
		gen:    gen,
		roFile: ro,
		slots:  slots,
	}
	c.idxMem[shard] = m
	return m
}

func (c *DiskCache) finishIdxHit(id ActionID, out OutputID, size, tm, usedNano int64) (Entry, bool, bool) {
	if _, needUpdate := c.shouldMarkUsed(time.Unix(0, usedNano)); needUpdate {
		c.touchIdxTime(id, false)
	}
	c.noteUsed(id, 'a')
	c.noteUsed(out, 'd')
	return Entry{
		OutputID: out,
		Size:     size,
		Time:     time.Unix(0, tm),
	}, true, false
}

func (c *DiskCache) getIdxEntry(id ActionID) (entry Entry, found bool, unsupported bool) {
	shard := shardOf(id[0])
	c.idxMu[shard].RLock()
	if m := c.idxMem[shard]; m != nil {
		if m.unsupported {
			c.idxMu[shard].RUnlock()
			return Entry{}, false, true
		}
		if m.missing {
			if _, err := os.Stat(c.idxPath(shard)); os.IsNotExist(err) {
				c.idxMu[shard].RUnlock()
				return Entry{}, false, false
			}
		} else if m.roFile != nil {
			if slotOff, ok := m.slots[id]; ok {
				var rec [idxRecSize]byte
				if n, err := m.roFile.ReadAt(rec[:], slotOff); err == nil && n == idxRecSize {
					rid, out, size, tm, usedNano, _, recOK := decodeIdxRecord(rec[:])
					if recOK && rid == id {
						c.idxMu[shard].RUnlock()
						return c.finishIdxHit(id, out, size, tm, usedNano)
					}
				}
			} else {
				var hdr [idxHeaderSize]byte
				if n, err := m.roFile.ReadAt(hdr[:], 0); err == nil && n == idxHeaderSize {
					if gen, _, _, ok := parseIdxHeader(hdr[:]); ok && gen == m.gen {
						c.idxMu[shard].RUnlock()
						return Entry{}, false, false
					}
				}
			}
		}
	}
	c.idxMu[shard].RUnlock()

	c.idxMu[shard].Lock()
	c.invalidateIdxMemLocked(int(shard))
	m := c.loadIdxMemLocked(int(shard))
	if m != nil {
		if m.unsupported {
			c.idxMu[shard].Unlock()
			return Entry{}, false, true
		}
		if m.missing {
			c.idxMu[shard].Unlock()
			return Entry{}, false, false
		}
		if slotOff, ok := m.slots[id]; ok && m.roFile != nil {
			var rec [idxRecSize]byte
			if n, err := m.roFile.ReadAt(rec[:], slotOff); err == nil && n == idxRecSize {
				rid, out, size, tm, usedNano, _, recOK := decodeIdxRecord(rec[:])
				if recOK && rid == id {
					c.idxMu[shard].Unlock()
					return c.finishIdxHit(id, out, size, tm, usedNano)
				}
			}
		} else {
			c.idxMu[shard].Unlock()
			return Entry{}, false, false
		}
	}
	c.idxMu[shard].Unlock()

	c.idxMu[shard].RLock()
	f, err := lockedfile.Open(c.idxPath(shard))
	if err != nil {
		c.idxMu[shard].RUnlock()
		if errors.Is(err, errors.ErrUnsupported) {
			return Entry{}, false, true
		}
		return Entry{}, false, false
	}
	var hdr [idxHeaderSize]byte
	if _, err := io.ReadFull(io.NewSectionReader(f, 0, idxHeaderSize), hdr[:]); err != nil {
		f.Close()
		c.idxMu[shard].RUnlock()
		return Entry{}, false, false
	}
	_, _, cap, ok := parseIdxHeader(hdr[:])
	if !ok {
		f.Close()
		c.idxMu[shard].RUnlock()
		return Entry{}, false, false
	}
	_, out, size, tm, usedNano, _, hit := idxLookupAt(f, cap, id)
	f.Close()
	c.idxMu[shard].RUnlock()
	if !hit {
		return Entry{}, false, false
	}
	return c.finishIdxHit(id, out, size, tm, usedNano)
}

func (c *DiskCache) touchIdxTime(id ActionID, keepYoung bool) {
	shard := shardOf(id[0])
	c.idxMu[shard].Lock()
	defer c.idxMu[shard].Unlock()
	c.invalidateIdxMemLocked(int(shard))

	f, err := lockedfile.Edit(c.idxPath(shard))
	if err != nil {
		return
	}
	defer f.Close()

	var hdr [idxHeaderSize]byte
	if _, err := io.ReadFull(io.NewSectionReader(f, 0, idxHeaderSize), hdr[:]); err != nil {
		return
	}
	gen, _, cap, ok := parseIdxHeader(hdr[:])
	if !ok {
		return
	}
	slotOff, out, size, tm, usedNano, flags, hit := idxLookupAt(f, cap, id)
	if !hit {
		return
	}
	used := time.Unix(0, usedNano)
	var newUsed time.Time
	var need bool
	if keepYoung {
		newUsed, need = c.refreshEntryTime(used)
	} else {
		newUsed, need = c.shouldMarkUsed(used)
	}
	if !need {
		return
	}
	var updated [idxRecSize]byte
	encodeIdxRecord(updated[:], id, out, size, tm, newUsed.UnixNano(), flags)
	if err := writeAllAt(f, updated[:], slotOff); err != nil {
		return
	}
	var genBuf [8]byte
	binary.LittleEndian.PutUint64(genBuf[:], gen+1)
	_ = writeAllAt(f, genBuf[:], 8)
}

func idxInsertInMem(buf []byte, cap uint32, rec []byte) bool {
	mask := uint64(cap - 1)
	start := binary.LittleEndian.Uint64(rec[:8]) & mask
	for i := uint32(0); i < cap; i++ {
		slot := uint32((start + uint64(i)) & mask)
		off := idxHeaderSize + int(slot)*idxRecSize
		if binary.LittleEndian.Uint32(buf[off+88:off+92])&idxFlagOcc == 0 {
			copy(buf[off:off+idxRecSize], rec[:idxRecSize])
			return true
		}
	}
	return false
}

func (c *DiskCache) putIdxEntry(id ActionID, out OutputID, size int64) (unsupported bool, err error) {
	shard := shardOf(id[0])
	c.idxMu[shard].Lock()
	defer c.idxMu[shard].Unlock()
	c.invalidateIdxMemLocked(int(shard))

	f, err := lockedfile.Edit(c.idxPath(shard))
	if err != nil {
		if errors.Is(err, errors.ErrUnsupported) {
			return true, nil
		}
		return false, err
	}
	defer f.Close()

	tm := c.now().UnixNano()
	mark := c.writeTime()

	var hdr [idxHeaderSize]byte
	_, herr := io.ReadFull(io.NewSectionReader(f, 0, idxHeaderSize), hdr[:])
	gen, count, cap, ok := parseIdxHeader(hdr[:])
	info, serr := f.Stat()
	wantFileSize := int64(idxHeaderSize) + int64(cap)*idxRecSize
	if herr != nil || !ok || serr != nil || info.Size() < wantFileSize {
		buf := make([]byte, idxHeaderSize+idxInitCap*idxRecSize)
		encodeIdxHeader(buf[:idxHeaderSize], 1, 1, idxInitCap)
		var rec [idxRecSize]byte
		encodeIdxRecord(rec[:], id, out, size, tm, mark.UnixNano(), 0)
		idxInsertInMem(buf, idxInitCap, rec[:])
		if err := writeAllAt(f, buf, 0); err != nil {
			return false, err
		}
		if serr == nil && info.Size() > int64(len(buf)) {
			_ = f.Truncate(int64(len(buf)))
		}
		c.addBytes(idxRecSize)
		c.noteUsed(id, 'a')
		c.noteUsed(out, 'd')
		return false, nil
	}

	// Probe for existing record or first empty slot.
	mask := uint64(cap - 1)
	start := binary.LittleEndian.Uint64(id[:8]) & mask
	var probeBuf [packProbeWindow * idxRecSize]byte
	emptyOff := int64(-1)
	for scanned := uint32(0); scanned < cap; {
		idx := uint32((start + uint64(scanned)) & mask)
		nSlots := min(packProbeWindow, cap-idx)
		nSlots = min(nSlots, cap-scanned)
		off := int64(idxHeaderSize) + int64(idx)*idxRecSize
		need := int(nSlots) * idxRecSize
		n, rerr := f.ReadAt(probeBuf[:need], off)
		if rerr != nil && !errors.Is(rerr, io.EOF) {
			return false, rerr
		}
		avail := n / idxRecSize
		if avail == 0 {
			break
		}
		for i := 0; i < avail; i++ {
			rec := probeBuf[i*idxRecSize : (i+1)*idxRecSize]
			rf := binary.LittleEndian.Uint32(rec[88:92])
			if rf&idxFlagOcc == 0 {
				emptyOff = off + int64(i)*idxRecSize
				goto doneProbe
			}
			if bytes.Equal(rec[0:32], id[:]) {
				_, _, _, _, oldUsedNano, _, recOK := decodeIdxRecord(rec)
				if recOK && c.trimBuildCache {
					mark = c.rewriteUsedTime(time.Unix(0, oldUsedNano))
				}
				var updated [idxRecSize]byte
				encodeIdxRecord(updated[:], id, out, size, tm, mark.UnixNano(), 0)
				if err := writeAllAt(f, updated[:], off+int64(i)*idxRecSize); err != nil {
					return false, err
				}
				var genBuf [8]byte
				binary.LittleEndian.PutUint64(genBuf[:], gen+1)
				_ = writeAllAt(f, genBuf[:], 8)
				c.noteUsed(id, 'a')
				c.noteUsed(out, 'd')
				return false, nil
			}
		}
		scanned += uint32(avail)
	}

doneProbe:
	// Not found: rehash if load factor > 75% or no empty slot found.
	if emptyOff < 0 || uint64(count+1)*4 > uint64(cap)*3 {
		oldData := make([]byte, wantFileSize)
		if _, err := io.ReadFull(io.NewSectionReader(f, 0, wantFileSize), oldData); err != nil {
			return false, err
		}
		newCap := cap
		for uint64(count+1)*4 > uint64(newCap)*3 && newCap < idxMaxCap {
			newCap *= 2
		}
		if uint64(count+1)*4 > uint64(newCap)*3 {
			return true, nil
		}
		newBuf := make([]byte, idxHeaderSize+int(newCap)*idxRecSize)
		newCount := uint32(0)
		for i := uint32(0); i < cap; i++ {
			off := idxHeaderSize + int(i)*idxRecSize
			rec := oldData[off : off+idxRecSize]
			if _, _, _, _, _, _, recOK := decodeIdxRecord(rec); recOK {
				idxInsertInMem(newBuf, newCap, rec)
				newCount++
			}
		}
		var rec [idxRecSize]byte
		encodeIdxRecord(rec[:], id, out, size, tm, mark.UnixNano(), 0)
		idxInsertInMem(newBuf, newCap, rec[:])
		newCount++
		encodeIdxHeader(newBuf[:idxHeaderSize], gen+1, newCount, newCap)
		if err := writeAllAt(f, newBuf, 0); err != nil {
			return false, err
		}
		if info.Size() > int64(len(newBuf)) {
			_ = f.Truncate(int64(len(newBuf)))
		}
		c.addBytes(idxRecSize)
		c.noteUsed(id, 'a')
		c.noteUsed(out, 'd')
		return false, nil
	}

	// Write directly to empty slot.
	var rec [idxRecSize]byte
	encodeIdxRecord(rec[:], id, out, size, tm, mark.UnixNano(), 0)
	if err := writeAllAt(f, rec[:], emptyOff); err != nil {
		return false, err
	}
	var hdrUpd [12]byte
	binary.LittleEndian.PutUint64(hdrUpd[0:8], gen+1)
	binary.LittleEndian.PutUint32(hdrUpd[8:12], count+1)
	if err := writeAllAt(f, hdrUpd[:], 8); err != nil {
		return false, err
	}
	c.addBytes(idxRecSize)
	c.noteUsed(id, 'a')
	c.noteUsed(out, 'd')
	return false, nil
}

func (c *DiskCache) trimIdxBucket(shard byte, remove func(mt time.Time) bool, stats *trimStats) {
	idxFile := c.idxPath(shard)
	if _, err := os.Stat(idxFile); err != nil {
		return
	}
	c.idxMu[shard].Lock()
	defer c.idxMu[shard].Unlock()
	c.invalidateIdxMemLocked(int(shard))

	f, err := lockedfile.Edit(idxFile)
	if err != nil {
		return
	}
	defer f.Close()

	data, err := io.ReadAll(f)
	if err != nil {
		return
	}
	gen, _, cap, ok := parseIdxHeader(data)
	if !ok || len(data) < idxHeaderSize+int(cap)*idxRecSize {
		if len(data) > 0 {
			buf := make([]byte, idxHeaderSize+idxInitCap*idxRecSize)
			encodeIdxHeader(buf[:idxHeaderSize], 1, 0, idxInitCap)
			_ = writeAllAt(f, buf, 0)
			_ = f.Truncate(int64(len(buf)))
		}
		return
	}

	var keptRecs [][]byte
	var dirty bool
	for i := uint32(0); i < cap; i++ {
		off := idxHeaderSize + int(i)*idxRecSize
		rec := data[off : off+idxRecSize]
		rf := binary.LittleEndian.Uint32(rec[88:92])
		if rf&idxFlagOcc == 0 {
			continue
		}
		_, _, _, _, usedNano, _, recOK := decodeIdxRecord(rec)
		if !recOK {
			dirty = true
			continue
		}
		mt := time.Unix(0, usedNano)
		if remove(mt) {
			dirty = true
			if stats != nil {
				stats.removedFiles++
				stats.removedBytes += idxRecSize
			}
			continue
		}
		keptRecs = append(keptRecs, rec)
		if stats != nil {
			stats.keptFiles++
			stats.keptBytes += idxRecSize
			if !isYoungGen(mt) {
				stats.tenuredBytes += idxRecSize
			}
		}
	}
	if !dirty && len(data) == idxHeaderSize+int(cap)*idxRecSize {
		return
	}
	newCap := uint32(idxInitCap)
	for uint64(newCap)*3 < uint64(len(keptRecs))*4 && newCap < idxMaxCap {
		newCap *= 2
	}
	newBuf := make([]byte, idxHeaderSize+int(newCap)*idxRecSize)
	encodeIdxHeader(newBuf[:idxHeaderSize], gen+1, uint32(len(keptRecs)), newCap)
	for _, rec := range keptRecs {
		idxInsertInMem(newBuf, newCap, rec)
	}
	if err := writeAllAt(f, newBuf, 0); err != nil {
		return
	}
	_ = f.Truncate(int64(len(newBuf)))
}

// --- pidx + pack ---

// PackLoc describes a packed entry's location on disk.
type PackLoc struct {
	PackPath   string
	DataOff    int64
	StoredSize uint32
	RawSize    uint32
	CodecFlags uint32
	Used       time.Time
}

func encodePidxHeader(dst []byte, gen uint64, count, cap uint32, packEnd uint64) {
	copy(dst[0:8], pidxMagic)
	binary.LittleEndian.PutUint64(dst[8:16], gen)
	binary.LittleEndian.PutUint32(dst[16:20], count)
	binary.LittleEndian.PutUint32(dst[20:24], cap)
	binary.LittleEndian.PutUint64(dst[24:32], packEnd)
}

func parsePidxHeader(data []byte) (gen uint64, count, cap uint32, packEnd uint64, ok bool) {
	if len(data) < pidxHeaderSize || string(data[0:8]) != pidxMagic {
		return 0, 0, 0, 0, false
	}
	gen = binary.LittleEndian.Uint64(data[8:16])
	count = binary.LittleEndian.Uint32(data[16:20])
	cap = binary.LittleEndian.Uint32(data[20:24])
	packEnd = binary.LittleEndian.Uint64(data[24:32])
	if cap < pidxInitCap || cap > pidxMaxCap || (cap&(cap-1)) != 0 || count > cap || packEnd < packFileHeaderSize {
		return 0, 0, 0, 0, false
	}
	return gen, count, cap, packEnd, true
}

func encodePidxSlot(dst []byte, out OutputID, packOff uint64, storedSize, rawSize uint32, usedNano int64, flags uint32) {
	copy(dst[0:32], out[:])
	binary.LittleEndian.PutUint64(dst[32:40], packOff)
	binary.LittleEndian.PutUint32(dst[40:44], storedSize)
	binary.LittleEndian.PutUint32(dst[44:48], rawSize)
	binary.LittleEndian.PutUint64(dst[48:56], uint64(usedNano))
	binary.LittleEndian.PutUint32(dst[56:60], flags)
	binary.LittleEndian.PutUint32(dst[60:64], crc32.ChecksumIEEE(dst[0:60]))
}

func decodePidxSlot(src []byte) (out OutputID, packOff uint64, storedSize, rawSize uint32, usedNano int64, flags uint32, ok bool) {
	if len(src) < pidxSlotSize {
		return OutputID{}, 0, 0, 0, 0, 0, false
	}
	flags = binary.LittleEndian.Uint32(src[56:60])
	if flags&(pidxFlagOcc|pidxFlagDel) == 0 {
		return OutputID{}, 0, 0, 0, 0, 0, false
	}
	if crc32.ChecksumIEEE(src[0:60]) != binary.LittleEndian.Uint32(src[60:64]) {
		return OutputID{}, 0, 0, 0, 0, 0, false
	}
	copy(out[:], src[0:32])
	packOff = binary.LittleEndian.Uint64(src[32:40])
	storedSize = binary.LittleEndian.Uint32(src[40:44])
	rawSize = binary.LittleEndian.Uint32(src[44:48])
	usedNano = int64(binary.LittleEndian.Uint64(src[48:56]))
	if usedNano < 0 || packOff < packFileHeaderSize ||
		rawSize > maxPackPayloadSize || storedSize > maxPackPayloadSize ||
		packOff > uint64(math.MaxInt64)-packHeaderSize-uint64(storedSize) {
		return OutputID{}, 0, 0, 0, 0, 0, false
	}
	return out, packOff, storedSize, rawSize, usedNano, flags, true
}

func pidxLookupAt(f io.ReaderAt, cap uint32, out OutputID) (slotOff int64, packOff uint64, storedSize, rawSize uint32, usedNano int64, flags uint32, found bool) {
	mask := uint64(cap - 1)
	start := binary.LittleEndian.Uint64(out[:8]) & mask
	var buf [packProbeWindow * pidxSlotSize]byte
	for scanned := uint32(0); scanned < cap; {
		idx := uint32((start + uint64(scanned)) & mask)
		nSlots := min(packProbeWindow, cap-idx)
		nSlots = min(nSlots, cap-scanned)
		off := int64(pidxHeaderSize) + int64(idx)*pidxSlotSize
		need := int(nSlots) * pidxSlotSize
		n, err := f.ReadAt(buf[:need], off)
		if err != nil && !errors.Is(err, io.EOF) {
			return 0, 0, 0, 0, 0, 0, false
		}
		avail := n / pidxSlotSize
		if avail == 0 {
			return 0, 0, 0, 0, 0, 0, false
		}
		for i := 0; i < avail; i++ {
			slot := buf[i*pidxSlotSize : (i+1)*pidxSlotSize]
			fl := binary.LittleEndian.Uint32(slot[56:60])
			if fl&(pidxFlagOcc|pidxFlagDel) == 0 {
				return 0, 0, 0, 0, 0, 0, false
			}
			if fl&pidxFlagOcc != 0 && bytes.Equal(slot[0:32], out[:]) {
				_, po, ss, rs, un, sfl, ok := decodePidxSlot(slot)
				if ok && sfl&pidxFlagOcc != 0 {
					return off + int64(i)*pidxSlotSize, po, ss, rs, un, sfl, true
				}
			}
		}
		scanned += uint32(avail)
	}
	return 0, 0, 0, 0, 0, 0, false
}

func pidxInsertInMem(buf []byte, cap uint32, slot []byte) bool {
	mask := uint64(cap - 1)
	start := binary.LittleEndian.Uint64(slot[:8]) & mask
	for i := uint32(0); i < cap; i++ {
		idx := uint32((start + uint64(i)) & mask)
		off := pidxHeaderSize + int(idx)*pidxSlotSize
		fl := binary.LittleEndian.Uint32(buf[off+56 : off+60])
		if fl&(pidxFlagOcc|pidxFlagDel) == 0 {
			copy(buf[off:off+pidxSlotSize], slot[:pidxSlotSize])
			return true
		}
	}
	return false
}

func encodePackFileHeader(dst []byte, gen uint64) {
	copy(dst[0:8], packFileMagic)
	binary.LittleEndian.PutUint64(dst[8:16], gen)
}

func parsePackFileHeader(data []byte) (gen uint64, ok bool) {
	if len(data) < packFileHeaderSize || string(data[:8]) != packFileMagic {
		return 0, false
	}
	return binary.LittleEndian.Uint64(data[8:16]), true
}

func encodePackEntryHeader(dst []byte, out OutputID, storedSize uint32, usedNano int64, codecFlags, rawSize, payloadCRC uint32) {
	copy(dst[0:4], packMagic)
	copy(dst[4:36], out[:])
	binary.LittleEndian.PutUint32(dst[36:40], storedSize)
	binary.LittleEndian.PutUint64(dst[40:48], uint64(usedNano))
	binary.LittleEndian.PutUint32(dst[48:52], codecFlags)
	binary.LittleEndian.PutUint32(dst[52:56], rawSize)
	binary.LittleEndian.PutUint32(dst[56:60], payloadCRC)
}

func decodePackEntryHeader(src []byte) (out OutputID, storedSize uint32, usedNano int64, codecFlags, rawSize, payloadCRC uint32, ok bool) {
	if len(src) < packHeaderSize || string(src[:4]) != packMagic {
		return OutputID{}, 0, 0, 0, 0, 0, false
	}
	copy(out[:], src[4:36])
	storedSize = binary.LittleEndian.Uint32(src[36:40])
	usedNano = int64(binary.LittleEndian.Uint64(src[40:48]))
	codecFlags = binary.LittleEndian.Uint32(src[48:52])
	rawSize = binary.LittleEndian.Uint32(src[52:56])
	payloadCRC = binary.LittleEndian.Uint32(src[56:60])
	if usedNano < 0 || rawSize > maxPackPayloadSize || storedSize > maxPackPayloadSize {
		return OutputID{}, 0, 0, 0, 0, 0, false
	}
	return out, storedSize, usedNano, codecFlags, rawSize, payloadCRC, true
}

func (c *DiskCache) putPacked(out OutputID, payload []byte) (unsupported bool, err error) {
	if len(payload) > c.maxPackSize() {
		return false, fmt.Errorf("payload size %d exceeds maxPackSize", len(payload))
	}
	// Compress outside bucket lock so parallel builds compress concurrently.
	stored, codecFlags := goobj.PackEncode(payload)
	payloadCRC := crc32.ChecksumIEEE(stored)
	rawSize := uint32(len(payload))
	storedSize := uint32(len(stored))
	mark := c.writeTime()

	shard := shardOf(out[0])
	c.packMu[shard].Lock()
	defer c.packMu[shard].Unlock()
	c.invalidatePidxMemLocked(int(shard))

	pf, err := lockedfile.Edit(c.packPath(shard))
	if err != nil {
		if errors.Is(err, errors.ErrUnsupported) {
			return true, nil
		}
		return false, err
	}
	defer pf.Close()

	pif, err := lockedfile.Edit(c.pidxPath(shard))
	if err != nil {
		if errors.Is(err, errors.ErrUnsupported) {
			return true, nil
		}
		return false, err
	}
	defer pif.Close()

	var pHdr [packFileHeaderSize]byte
	_, pErr := io.ReadFull(io.NewSectionReader(pf, 0, packFileHeaderSize), pHdr[:])
	pGen, pOK := parsePackFileHeader(pHdr[:])
	pInfo, pStatErr := pf.Stat()

	var piHdr [pidxHeaderSize]byte
	_, piErr := io.ReadFull(io.NewSectionReader(pif, 0, pidxHeaderSize), piHdr[:])
	piGen, piCount, piCap, packEnd, piOK := parsePidxHeader(piHdr[:])
	piInfo, piStatErr := pif.Stat()

	needInit := pErr != nil || !pOK || pStatErr != nil ||
		piErr != nil || !piOK || piStatErr != nil ||
		piInfo.Size() < int64(pidxHeaderSize)+int64(piCap)*pidxSlotSize ||
		int64(packEnd) > pInfo.Size()

	if needInit {
		// Initialize fresh pack + pidx with this single entry.
		packBuf := make([]byte, packFileHeaderSize+packHeaderSize+len(stored))
		encodePackFileHeader(packBuf[:packFileHeaderSize], 1)
		encodePackEntryHeader(packBuf[packFileHeaderSize:packFileHeaderSize+packHeaderSize], out, storedSize, mark.UnixNano(), codecFlags, rawSize, payloadCRC)
		copy(packBuf[packFileHeaderSize+packHeaderSize:], stored)
		if err := writeAllAt(pf, packBuf, 0); err != nil {
			return false, err
		}
		if pStatErr == nil && pInfo.Size() > int64(len(packBuf)) {
			_ = pf.Truncate(int64(len(packBuf)))
		}

		pidxBuf := make([]byte, pidxHeaderSize+pidxInitCap*pidxSlotSize)
		encodePidxHeader(pidxBuf[:pidxHeaderSize], 1, 1, pidxInitCap, uint64(len(packBuf)))
		var slot [pidxSlotSize]byte
		encodePidxSlot(slot[:], out, packFileHeaderSize, storedSize, rawSize, mark.UnixNano(), pidxFlagOcc|codecFlags)
		pidxInsertInMem(pidxBuf, pidxInitCap, slot[:])
		if err := writeAllAt(pif, pidxBuf, 0); err != nil {
			return false, err
		}
		if piStatErr == nil && piInfo.Size() > int64(len(pidxBuf)) {
			_ = pif.Truncate(int64(len(pidxBuf)))
		}
		c.addBytes(int64(packHeaderSize + len(stored)))
		c.noteUsed(out, 'd')
		return false, nil
	}

	// Probe pidx for existing OutputID or first free/deleted slot.
	mask := uint64(piCap - 1)
	start := binary.LittleEndian.Uint64(out[:8]) & mask
	var probeBuf [packProbeWindow * pidxSlotSize]byte
	insertOff := int64(-1)
	insertReusesDel := false
	for scanned := uint32(0); scanned < piCap; {
		idx := uint32((start + uint64(scanned)) & mask)
		nSlots := min(packProbeWindow, piCap-idx)
		nSlots = min(nSlots, piCap-scanned)
		off := int64(pidxHeaderSize) + int64(idx)*pidxSlotSize
		need := int(nSlots) * pidxSlotSize
		n, rerr := pif.ReadAt(probeBuf[:need], off)
		if rerr != nil && !errors.Is(rerr, io.EOF) {
			return false, rerr
		}
		avail := n / pidxSlotSize
		if avail == 0 {
			break
		}
		for i := 0; i < avail; i++ {
			slot := probeBuf[i*pidxSlotSize : (i+1)*pidxSlotSize]
			fl := binary.LittleEndian.Uint32(slot[56:60])
			if fl&(pidxFlagOcc|pidxFlagDel) == 0 {
				if insertOff < 0 {
					insertOff = off + int64(i)*pidxSlotSize
				}
				goto doneProbe
			}
			if fl&pidxFlagDel != 0 {
				if insertOff < 0 {
					insertOff = off + int64(i)*pidxSlotSize
					insertReusesDel = true
				}
				continue
			}
			if bytes.Equal(slot[0:32], out[:]) {
				_, exPackOff, exStoredSize, exRawSize, exUsedNano, exFlags, slotOK := decodePidxSlot(slot)
				if slotOK && exRawSize == rawSize && exPackOff+packHeaderSize+uint64(exStoredSize) <= packEnd {
					var eh [packHeaderSize]byte
					if _, err := io.ReadFull(io.NewSectionReader(pf, int64(exPackOff), packHeaderSize), eh[:]); err == nil {
						hdrOut, hStored, _, hCodec, hRaw, hCRC, hOK := decodePackEntryHeader(eh[:])
						if hOK && hdrOut == out && hStored == exStoredSize && hRaw == rawSize {
							// Same payload (even if stored representation differs, rawSize & sha256 OutputID match).
							if c.trimBuildCache {
								newUsed := c.rewriteUsedTime(time.Unix(0, exUsedNano))
								var updSlot [pidxSlotSize]byte
								encodePidxSlot(updSlot[:], out, exPackOff, exStoredSize, exRawSize, newUsed.UnixNano(), exFlags)
								if err := writeAllAt(pif, updSlot[:], off+int64(i)*pidxSlotSize); err != nil {
									return false, err
								}
								var updHdr [packHeaderSize]byte
								encodePackEntryHeader(updHdr[:], hdrOut, hStored, newUsed.UnixNano(), hCodec, hRaw, hCRC)
								_ = writeAllAt(pf, updHdr[:], int64(exPackOff))
								var gBuf [8]byte
								binary.LittleEndian.PutUint64(gBuf[:], pGen+1)
								_ = writeAllAt(pf, gBuf[:], 8)
								binary.LittleEndian.PutUint64(gBuf[:], piGen+1)
								_ = writeAllAt(pif, gBuf[:], 8)
							}
							c.noteUsed(out, 'd')
							return false, nil
						}
					}
				}
			}
		}
		scanned += uint32(avail)
	}

doneProbe:
	// Append new entry to pack at packEnd.
	entry := make([]byte, packHeaderSize+len(stored))
	encodePackEntryHeader(entry[:packHeaderSize], out, storedSize, mark.UnixNano(), codecFlags, rawSize, payloadCRC)
	copy(entry[packHeaderSize:], stored)
	if err := writeAllAt(pf, entry, int64(packEnd)); err != nil {
		return false, err
	}
	var pgBuf [8]byte
	binary.LittleEndian.PutUint64(pgBuf[:], pGen+1)
	if err := writeAllAt(pf, pgBuf[:], 8); err != nil {
		return false, err
	}
	newPackEnd := packEnd + uint64(len(entry))

	newSlotCount := piCount
	if !insertReusesDel {
		newSlotCount++
	}

	if insertOff < 0 || uint64(newSlotCount)*4 > uint64(piCap)*3 {
		// Rehash pidx cleanly (dropping deleted tombstones).
		oldData := make([]byte, pidxHeaderSize+int(piCap)*pidxSlotSize)
		if _, err := io.ReadFull(io.NewSectionReader(pif, 0, int64(len(oldData))), oldData); err != nil {
			return false, err
		}
		var liveSlots [][]byte
		for i := uint32(0); i < piCap; i++ {
			off := pidxHeaderSize + int(i)*pidxSlotSize
			sl := oldData[off : off+pidxSlotSize]
			if _, _, _, _, _, fl, ok := decodePidxSlot(sl); ok && fl&pidxFlagOcc != 0 {
				liveSlots = append(liveSlots, sl)
			}
		}
		newCap := piCap
		for uint64(len(liveSlots)+1)*4 > uint64(newCap)*3 && newCap < pidxMaxCap {
			newCap *= 2
		}
		if uint64(len(liveSlots)+1)*4 > uint64(newCap)*3 {
			return true, nil
		}
		newBuf := make([]byte, pidxHeaderSize+int(newCap)*pidxSlotSize)
		for _, sl := range liveSlots {
			pidxInsertInMem(newBuf, newCap, sl)
		}
		var newSlot [pidxSlotSize]byte
		encodePidxSlot(newSlot[:], out, packEnd, storedSize, rawSize, mark.UnixNano(), pidxFlagOcc|codecFlags)
		pidxInsertInMem(newBuf, newCap, newSlot[:])
		encodePidxHeader(newBuf[:pidxHeaderSize], piGen+1, uint32(len(liveSlots)+1), newCap, newPackEnd)
		if err := writeAllAt(pif, newBuf, 0); err != nil {
			return false, err
		}
		if piInfo.Size() > int64(len(newBuf)) {
			_ = pif.Truncate(int64(len(newBuf)))
		}
	} else {
		var newSlot [pidxSlotSize]byte
		encodePidxSlot(newSlot[:], out, packEnd, storedSize, rawSize, mark.UnixNano(), pidxFlagOcc|codecFlags)
		if err := writeAllAt(pif, newSlot[:], insertOff); err != nil {
			return false, err
		}
		var hdrUpd [24]byte
		binary.LittleEndian.PutUint64(hdrUpd[0:8], piGen+1)
		binary.LittleEndian.PutUint32(hdrUpd[8:12], newSlotCount)
		binary.LittleEndian.PutUint32(hdrUpd[12:16], piCap)
		binary.LittleEndian.PutUint64(hdrUpd[16:24], newPackEnd)
		if err := writeAllAt(pif, hdrUpd[:], 8); err != nil {
			return false, err
		}
	}

	c.addBytes(int64(len(entry)))
	c.noteUsed(out, 'd')
	return false, nil
}

type pidxShardCache struct {
	unsupported bool
	missing     bool
	gen         uint64
	packEnd     uint64
	roFile      *os.File
	slots       map[OutputID]int64
}

func (c *DiskCache) invalidatePidxMemLocked(shard int) {
	if m := c.pidxMem[shard]; m != nil {
		if m.roFile != nil {
			_ = m.roFile.Close()
		}
		c.pidxMem[shard] = nil
	}
}

func (c *DiskCache) loadPidxMemLocked(shard int) *pidxShardCache {
	if m := c.pidxMem[shard]; m != nil {
		if m.unsupported {
			return m
		}
		if m.missing {
			if _, err := os.Stat(c.pidxPath(byte(shard))); os.IsNotExist(err) {
				return m
			}
		} else if m.roFile != nil {
			var hdr [pidxHeaderSize]byte
			if n, err := m.roFile.ReadAt(hdr[:], 0); err == nil && n == pidxHeaderSize {
				if gen, _, _, packEnd, ok := parsePidxHeader(hdr[:]); ok && gen == m.gen && packEnd == m.packEnd {
					return m
				}
			}
		}
	}
	c.invalidatePidxMemLocked(shard)

	p := c.pidxPath(byte(shard))
	f, err := lockedfile.Open(p)
	if err != nil {
		if errors.Is(err, errors.ErrUnsupported) {
			m := &pidxShardCache{unsupported: true}
			c.pidxMem[shard] = m
			return m
		}
		if errors.Is(err, fs.ErrNotExist) {
			m := &pidxShardCache{missing: true}
			c.pidxMem[shard] = m
			return m
		}
		return nil
	}
	data, rerr := io.ReadAll(f)
	f.Close()
	if rerr != nil {
		return nil
	}
	gen, count, cap, packEnd, ok := parsePidxHeader(data)
	if !ok || len(data) < pidxHeaderSize+int(cap)*pidxSlotSize {
		return nil
	}
	slots := make(map[OutputID]int64, count)
	for i := uint32(0); i < cap; i++ {
		off := pidxHeaderSize + int(i)*pidxSlotSize
		sl := data[off : off+pidxSlotSize]
		out, _, _, _, _, flags, slotOK := decodePidxSlot(sl)
		if slotOK && flags&pidxFlagOcc != 0 {
			slots[out] = int64(off)
		}
	}
	ro, err := os.Open(p)
	if err != nil {
		return nil
	}
	m := &pidxShardCache{
		gen:     gen,
		packEnd: packEnd,
		roFile:  ro,
		slots:   slots,
	}
	c.pidxMem[shard] = m
	return m
}

func (c *DiskCache) finishPackHit(shard byte, out OutputID, wantRawSize int64, packOff uint64, storedSize, rawSize uint32, usedNano int64, flags uint32, packEnd uint64) (PackLoc, bool) {
	if wantRawSize >= 0 && int64(rawSize) != wantRawSize {
		return PackLoc{}, false
	}
	if packOff+packHeaderSize+uint64(storedSize) > packEnd {
		return PackLoc{}, false
	}
	used := time.Unix(0, usedNano)
	if _, needUpdate := c.shouldMarkUsed(used); needUpdate {
		c.touchPackTime(out, false)
	}
	c.noteUsed(out, 'd')
	return PackLoc{
		PackPath:   c.packPath(shard),
		DataOff:    int64(packOff) + packHeaderSize,
		StoredSize: storedSize,
		RawSize:    rawSize,
		CodecFlags: flags & pidxCodecMask,
		Used:       used,
	}, true
}

func (c *DiskCache) getPackLoc(out OutputID, wantRawSize int64) (PackLoc, bool, error) {
	shard := shardOf(out[0])
	c.packMu[shard].RLock()
	if m := c.pidxMem[shard]; m != nil {
		if m.unsupported || m.missing {
			if m.missing {
				if _, err := os.Stat(c.pidxPath(shard)); os.IsNotExist(err) {
					c.packMu[shard].RUnlock()
					return PackLoc{}, false, nil
				}
			} else {
				c.packMu[shard].RUnlock()
				return PackLoc{}, false, nil
			}
		} else if m.roFile != nil {
			if slotOff, ok := m.slots[out]; ok {
				var sl [pidxSlotSize]byte
				if n, err := m.roFile.ReadAt(sl[:], slotOff); err == nil && n == pidxSlotSize {
					sout, packOff, storedSize, rawSize, usedNano, flags, slotOK := decodePidxSlot(sl[:])
					if slotOK && flags&pidxFlagOcc != 0 && sout == out {
						packEnd := m.packEnd
						c.packMu[shard].RUnlock()
						loc, ok := c.finishPackHit(shard, out, wantRawSize, packOff, storedSize, rawSize, usedNano, flags, packEnd)
						return loc, ok, nil
					}
				}
			} else {
				var hdr [pidxHeaderSize]byte
				if n, err := m.roFile.ReadAt(hdr[:], 0); err == nil && n == pidxHeaderSize {
					if gen, _, _, packEnd, ok := parsePidxHeader(hdr[:]); ok && gen == m.gen && packEnd == m.packEnd {
						c.packMu[shard].RUnlock()
						return PackLoc{}, false, nil
					}
				}
			}
		}
	}
	c.packMu[shard].RUnlock()

	c.packMu[shard].Lock()
	c.invalidatePidxMemLocked(int(shard))
	m := c.loadPidxMemLocked(int(shard))
	if m != nil {
		if m.unsupported || m.missing {
			c.packMu[shard].Unlock()
			return PackLoc{}, false, nil
		}
		if slotOff, ok := m.slots[out]; ok && m.roFile != nil {
			var sl [pidxSlotSize]byte
			if n, err := m.roFile.ReadAt(sl[:], slotOff); err == nil && n == pidxSlotSize {
				sout, packOff, storedSize, rawSize, usedNano, flags, slotOK := decodePidxSlot(sl[:])
				if slotOK && flags&pidxFlagOcc != 0 && sout == out {
					packEnd := m.packEnd
					c.packMu[shard].Unlock()
					loc, ok := c.finishPackHit(shard, out, wantRawSize, packOff, storedSize, rawSize, usedNano, flags, packEnd)
					return loc, ok, nil
				}
			}
		} else {
			c.packMu[shard].Unlock()
			return PackLoc{}, false, nil
		}
	}
	c.packMu[shard].Unlock()

	c.packMu[shard].RLock()
	f, err := lockedfile.Open(c.pidxPath(shard))
	if err != nil {
		c.packMu[shard].RUnlock()
		if errors.Is(err, fs.ErrNotExist) || errors.Is(err, errors.ErrUnsupported) {
			return PackLoc{}, false, nil
		}
		return PackLoc{}, false, err
	}
	var hdr [pidxHeaderSize]byte
	if _, err := io.ReadFull(io.NewSectionReader(f, 0, pidxHeaderSize), hdr[:]); err != nil {
		f.Close()
		c.packMu[shard].RUnlock()
		return PackLoc{}, false, nil
	}
	_, _, cap, packEnd, ok := parsePidxHeader(hdr[:])
	if !ok {
		f.Close()
		c.packMu[shard].RUnlock()
		return PackLoc{}, false, nil
	}
	_, packOff, storedSize, rawSize, usedNano, flags, found := pidxLookupAt(f, cap, out)
	f.Close()
	c.packMu[shard].RUnlock()
	if !found {
		return PackLoc{}, false, nil
	}
	if wantRawSize >= 0 && int64(rawSize) != wantRawSize {
		return PackLoc{}, false, nil
	}
	if packOff+packHeaderSize+uint64(storedSize) > packEnd {
		return PackLoc{}, false, nil
	}
	used := time.Unix(0, usedNano)
	if _, needUpdate := c.shouldMarkUsed(used); needUpdate {
		c.touchPackTime(out, false)
	}
	c.noteUsed(out, 'd')
	return PackLoc{
		PackPath:   c.packPath(shard),
		DataOff:    int64(packOff) + packHeaderSize,
		StoredSize: storedSize,
		RawSize:    rawSize,
		CodecFlags: flags & pidxCodecMask,
		Used:       used,
	}, true, nil
}

func (c *DiskCache) getPackedBytes(out OutputID, wantSize int64) (payload []byte, found bool, err error) {
	loc, hit, err := c.getPackLoc(out, wantSize)
	if err != nil || !hit {
		return nil, false, err
	}
	shard := shardOf(out[0])
	c.packMu[shard].RLock()
	f, err := lockedfile.Open(loc.PackPath)
	if err != nil {
		c.packMu[shard].RUnlock()
		if errors.Is(err, fs.ErrNotExist) || errors.Is(err, errors.ErrUnsupported) {
			return nil, false, nil
		}
		return nil, false, err
	}
	entryOff := loc.DataOff - packHeaderSize
	buf := make([]byte, packHeaderSize+int(loc.StoredSize))
	_, rerr := io.ReadFull(io.NewSectionReader(f, entryOff, int64(len(buf))), buf)
	f.Close()
	c.packMu[shard].RUnlock()
	if rerr != nil {
		return nil, false, nil
	}
	hdrOut, storedSz, _, codecFlags, rawSz, pcrc, hdrOK := decodePackEntryHeader(buf[:packHeaderSize])
	if !hdrOK || hdrOut != out || storedSz != loc.StoredSize || rawSz != loc.RawSize {
		return nil, false, nil
	}
	stored := buf[packHeaderSize:]
	if crc32.ChecksumIEEE(stored) != pcrc {
		return nil, false, nil
	}
	decoded, err := goobj.PackDecode(stored, rawSz, codecFlags)
	if err != nil {
		return nil, false, nil
	}
	return decoded, true, nil
}

func (c *DiskCache) touchPackTime(out OutputID, keepYoung bool) {
	shard := shardOf(out[0])
	c.packMu[shard].Lock()
	defer c.packMu[shard].Unlock()
	c.invalidatePidxMemLocked(int(shard))

	pf, perr := lockedfile.OpenFile(c.packPath(shard), os.O_RDWR, 0)
	if perr != nil {
		return
	}
	defer pf.Close()

	pif, err := lockedfile.OpenFile(c.pidxPath(shard), os.O_RDWR, 0)
	if err != nil {
		return
	}
	defer pif.Close()

	var hdr [pidxHeaderSize]byte
	if _, err := io.ReadFull(io.NewSectionReader(pif, 0, pidxHeaderSize), hdr[:]); err != nil {
		return
	}
	gen, _, cap, _, ok := parsePidxHeader(hdr[:])
	if !ok {
		return
	}
	slotOff, packOff, storedSize, rawSize, usedNano, flags, found := pidxLookupAt(pif, cap, out)
	if !found {
		return
	}
	used := time.Unix(0, usedNano)
	var newUsed time.Time
	var need bool
	if keepYoung {
		newUsed, need = c.refreshEntryTime(used)
	} else {
		newUsed, need = c.shouldMarkUsed(used)
	}
	if !need {
		return
	}
	var updated [pidxSlotSize]byte
	encodePidxSlot(updated[:], out, packOff, storedSize, rawSize, newUsed.UnixNano(), flags)
	if err := writeAllAt(pif, updated[:], slotOff); err != nil {
		return
	}
	var gBuf [8]byte
	binary.LittleEndian.PutUint64(gBuf[:], gen+1)
	_ = writeAllAt(pif, gBuf[:], 8)

	// Keep pack entry header mtime synchronized for compaction/recovery.
	var eh [packHeaderSize]byte
	if _, herr := io.ReadFull(io.NewSectionReader(pf, int64(packOff), packHeaderSize), eh[:]); herr == nil {
		hdrOut, hStored, _, hCodec, hRaw, hCRC, hOK := decodePackEntryHeader(eh[:])
		if hOK && hdrOut == out {
			encodePackEntryHeader(eh[:], hdrOut, hStored, newUsed.UnixNano(), hCodec, hRaw, hCRC)
			_ = writeAllAt(pf, eh[:], int64(packOff))
		}
	}
}

// materializePacked extracts out from pack into targetPath and marks it deleted in pidx.
func (c *DiskCache) materializePacked(out OutputID, targetPath string) bool {
	shard := shardOf(out[0])
	c.packMu[shard].Lock()
	defer c.packMu[shard].Unlock()
	c.invalidatePidxMemLocked(int(shard))

	pf, err := lockedfile.Open(c.packPath(shard))
	if err != nil {
		return false
	}
	pfClosed := false
	defer func() {
		if !pfClosed {
			pf.Close()
		}
	}()

	pif, err := lockedfile.OpenFile(c.pidxPath(shard), os.O_RDWR, 0)
	if err != nil {
		return false
	}
	defer pif.Close()

	var hdr [pidxHeaderSize]byte
	if _, err := io.ReadFull(io.NewSectionReader(pif, 0, pidxHeaderSize), hdr[:]); err != nil {
		return false
	}
	gen, _, cap, packEnd, ok := parsePidxHeader(hdr[:])
	if !ok {
		return false
	}
	slotOff, packOff, storedSize, rawSize, usedNano, _, found := pidxLookupAt(pif, cap, out)
	if !found || packOff+packHeaderSize+uint64(storedSize) > packEnd {
		return false
	}

	buf := make([]byte, packHeaderSize+int(storedSize))
	_, rerr := io.ReadFull(io.NewSectionReader(pf, int64(packOff), int64(len(buf))), buf)
	pf.Close()
	pfClosed = true
	if rerr != nil {
		return false
	}
	hdrOut, hStored, _, codecFlags, hRaw, pcrc, hdrOK := decodePackEntryHeader(buf[:packHeaderSize])
	if !hdrOK || hdrOut != out || hStored != storedSize || hRaw != rawSize {
		return false
	}
	stored := buf[packHeaderSize:]
	if crc32.ChecksumIEEE(stored) != pcrc {
		return false
	}
	payload, err := goobj.PackDecode(stored, rawSize, codecFlags)
	if err != nil {
		return false
	}

	used := time.Unix(0, usedNano)
	if newUsed, need := c.shouldMarkUsed(used); need {
		used = newUsed
	}

	tmp, tmpName, err := c.createTempFile(0o666)
	if err != nil {
		return false
	}
	if len(payload) > 0 {
		if _, err := tmp.Write(payload); err != nil {
			tmp.Close()
			os.Remove(tmpName)
			return false
		}
	}
	if err := tmp.Close(); err != nil {
		os.Remove(tmpName)
		return false
	}
	if !c.trimBuildCache && used.IsZero() {
		used = c.now()
	}
	os.Chtimes(tmpName, used, used)
	if err := os.Rename(tmpName, targetPath); err != nil {
		os.Remove(tmpName)
		return false
	}

	// Mark tombstone in pidx so trimPackBucket reclaims the pack space and does not double-count.
	var delSlot [pidxSlotSize]byte
	encodePidxSlot(delSlot[:], OutputID{}, packOff, storedSize, rawSize, usedNano, pidxFlagDel)
	if writeAllAt(pif, delSlot[:], slotOff) == nil {
		var gBuf [8]byte
		binary.LittleEndian.PutUint64(gBuf[:], gen+1)
		_ = writeAllAt(pif, gBuf[:], 8)
	}
	c.noteUsed(out, 'd')
	return true
}

func (c *DiskCache) trimPackBucket(shard byte, remove func(mt time.Time) bool, stats *trimStats) {
	packFile := c.packPath(shard)
	pidxFile := c.pidxPath(shard)
	if _, err := os.Stat(packFile); err != nil {
		return
	}
	c.packMu[shard].Lock()
	defer c.packMu[shard].Unlock()
	c.invalidatePidxMemLocked(int(shard))

	pf, err := lockedfile.Edit(packFile)
	if err != nil {
		return
	}
	defer pf.Close()

	pif, err := lockedfile.Edit(pidxFile)
	if err != nil {
		return
	}
	defer pif.Close()

	pInfo, pStatErr := pf.Stat()
	if pStatErr == nil && pInfo.Size() > 128<<20 {
		var pHdr [packFileHeaderSize]byte
		_, herr := io.ReadFull(io.NewSectionReader(pf, 0, packFileHeaderSize), pHdr[:])
		pGen, pOK := parsePackFileHeader(pHdr[:])
		pidxData, piErr := io.ReadAll(pif)
		piGen, _, piCap, packEnd, piOK := parsePidxHeader(pidxData)
		if herr == nil && pOK && piErr == nil && piOK && len(pidxData) >= pidxHeaderSize+int(piCap)*pidxSlotSize {
			type keptRef struct {
				out        OutputID
				usedNano   int64
				codecFlags uint32
				rawSize    uint32
				oldOff     uint64
				newOff     uint64
				storedSize uint32
			}
			var kept []keptRef
			dirty := uint64(pInfo.Size()) != packEnd
			for i := uint32(0); i < piCap; i++ {
				off := pidxHeaderSize + int(i)*pidxSlotSize
				sl := pidxData[off : off+pidxSlotSize]
				fl := binary.LittleEndian.Uint32(sl[56:60])
				if fl&(pidxFlagOcc|pidxFlagDel) == 0 {
					continue
				}
				if fl&pidxFlagDel != 0 {
					dirty = true
					continue
				}
				out, packOff, storedSize, rawSize, usedNano, sFlags, ok := decodePidxSlot(sl)
				if !ok || packOff+packHeaderSize+uint64(storedSize) > uint64(pInfo.Size()) {
					dirty = true
					continue
				}
				entryBytes := int64(packHeaderSize) + int64(storedSize)
				mt := time.Unix(0, usedNano)
				if remove(mt) {
					dirty = true
					if stats != nil {
						stats.removedFiles++
						stats.removedBytes += entryBytes
					}
					continue
				}
				kept = append(kept, keptRef{
					out:        out,
					usedNano:   usedNano,
					codecFlags: sFlags & pidxCodecMask,
					rawSize:    rawSize,
					oldOff:     packOff,
					storedSize: storedSize,
				})
				if stats != nil {
					stats.keptFiles++
					stats.keptBytes += entryBytes
					if !isYoungGen(mt) {
						stats.tenuredBytes += entryBytes
					}
				}
			}
			if !dirty {
				return
			}
			// Stream-compact into a temp file then copy back under lock.
			tmp, terr := os.CreateTemp(filepath.Dir(packFile), ".packtrim.*")
			if terr != nil {
				return
			}
			tmpName := tmp.Name()
			var pFileHdr [packFileHeaderSize]byte
			encodePackFileHeader(pFileHdr[:], pGen+1)
			if _, err := tmp.Write(pFileHdr[:]); err != nil {
				tmp.Close()
				os.Remove(tmpName)
				return
			}
			curOff := uint64(packFileHeaderSize)
			copyBuf := make([]byte, 256<<10)
			for i := range kept {
				k := &kept[i]
				k.newOff = curOff
				nBytes := int64(packHeaderSize) + int64(k.storedSize)
				if _, err := io.CopyBuffer(tmp, io.NewSectionReader(pf, int64(k.oldOff), nBytes), copyBuf); err != nil {
					tmp.Close()
					os.Remove(tmpName)
					return
				}
				curOff += uint64(nBytes)
			}
			if _, err := tmp.Seek(0, io.SeekStart); err != nil {
				tmp.Close()
				os.Remove(tmpName)
				return
			}
			if _, err := pf.Seek(0, io.SeekStart); err != nil {
				tmp.Close()
				os.Remove(tmpName)
				return
			}
			if _, err := io.CopyBuffer(pf, tmp, copyBuf); err != nil {
				tmp.Close()
				os.Remove(tmpName)
				return
			}
			tmp.Close()
			os.Remove(tmpName)
			_ = pf.Truncate(int64(curOff))

			newCap := uint32(pidxInitCap)
			for uint64(newCap)*3 < uint64(len(kept))*4 && newCap < pidxMaxCap {
				newCap *= 2
			}
			newPidx := make([]byte, pidxHeaderSize+int(newCap)*pidxSlotSize)
			encodePidxHeader(newPidx[:pidxHeaderSize], piGen+1, uint32(len(kept)), newCap, curOff)
			var slot [pidxSlotSize]byte
			for _, k := range kept {
				encodePidxSlot(slot[:], k.out, k.newOff, k.storedSize, k.rawSize, k.usedNano, pidxFlagOcc|k.codecFlags)
				pidxInsertInMem(newPidx, newCap, slot[:])
			}
			if err := writeAllAt(pif, newPidx, 0); err == nil {
				_ = pif.Truncate(int64(len(newPidx)))
			}
			return
		}
		_, _ = pif.Seek(0, io.SeekStart)
		// Never ReadAll a huge (>128 MiB) pack file into memory even if pidx is corrupt.
		if !piOK || len(pidxData) < pidxHeaderSize+int(piCap)*pidxSlotSize {
			return
		}
	}

	data, err := io.ReadAll(pf)
	if err != nil {
		return
	}
	pGen, pOK := parsePackFileHeader(data)
	if !pOK {
		if len(data) > 0 {
			var hdr [packFileHeaderSize]byte
			encodePackFileHeader(hdr[:], 1)
			_ = writeAllAt(pf, hdr[:], 0)
			_ = pf.Truncate(packFileHeaderSize)
		}
		var piHdr [pidxHeaderSize]byte
		encodePidxHeader(piHdr[:], 1, 0, pidxInitCap, packFileHeaderSize)
		piBuf := make([]byte, pidxHeaderSize+pidxInitCap*pidxSlotSize)
		copy(piBuf[:pidxHeaderSize], piHdr[:])
		_ = writeAllAt(pif, piBuf, 0)
		_ = pif.Truncate(int64(len(piBuf)))
		return
	}

	pidxData, _ := io.ReadAll(pif)
	piGen, _, piCap, packEnd, piOK := parsePidxHeader(pidxData)

	type keptEntry struct {
		out        OutputID
		usedNano   int64
		codecFlags uint32
		rawSize    uint32
		packOff    uint64
		storedSize uint32
		payloadCRC uint32
		rawSlice   []byte
	}
	var kept []keptEntry
	dirty := false

	if piOK && len(pidxData) >= pidxHeaderSize+int(piCap)*pidxSlotSize {
		for i := uint32(0); i < piCap; i++ {
			off := pidxHeaderSize + int(i)*pidxSlotSize
			sl := pidxData[off : off+pidxSlotSize]
			fl := binary.LittleEndian.Uint32(sl[56:60])
			if fl&(pidxFlagOcc|pidxFlagDel) == 0 {
				continue
			}
			if fl&pidxFlagDel != 0 {
				dirty = true
				continue
			}
			out, packOff, storedSize, rawSize, usedNano, sFlags, ok := decodePidxSlot(sl)
			if !ok || packOff > uint64(len(data)) || packHeaderSize+uint64(storedSize) > uint64(len(data))-packOff {
				dirty = true
				continue
			}
			hdrOut, hStored, _, hCodec, hRaw, pcrc, hOK := decodePackEntryHeader(data[packOff : packOff+packHeaderSize])
			pStart := packOff + packHeaderSize
			pEnd := pStart + uint64(storedSize)
			if !hOK || hdrOut != out || hStored != storedSize || hRaw != rawSize || crc32.ChecksumIEEE(data[pStart:pEnd]) != pcrc {
				dirty = true
				continue
			}
			entryBytes := int64(packHeaderSize) + int64(storedSize)
			mt := time.Unix(0, usedNano)
			if remove(mt) {
				dirty = true
				if stats != nil {
					stats.removedFiles++
					stats.removedBytes += entryBytes
				}
				continue
			}
			kept = append(kept, keptEntry{
				out:        out,
				usedNano:   usedNano,
				codecFlags: sFlags & pidxCodecMask,
				rawSize:    rawSize,
				storedSize: storedSize,
				payloadCRC: pcrc,
				rawSlice:   data[packOff:pEnd],
			})
			_ = hCodec
			if stats != nil {
				stats.keptFiles++
				stats.keptBytes += entryBytes
				if !isYoungGen(mt) {
					stats.tenuredBytes += entryBytes
				}
			}
		}
		if uint64(len(data)) != packEnd {
			dirty = true
		}
	} else {
		// Recovery scan directly over pack data if pidx is missing/corrupt.
		dirty = true
		off := packFileHeaderSize
		for off+packHeaderSize <= len(data) {
			hdrOut, storedSize, usedNano, hCodec, rawSize, pcrc, hdrOK := decodePackEntryHeader(data[off : off+packHeaderSize])
			if !hdrOK || int(storedSize) > len(data)-off-packHeaderSize {
				// Scan forward for next magic header instead of losing trailing valid entries.
				next := bytes.Index(data[off+1:], []byte(packMagic))
				if next < 0 {
					break
				}
				off += 1 + next
				continue
			}
			pStart := off + packHeaderSize
			pEnd := pStart + int(storedSize)
			if crc32.ChecksumIEEE(data[pStart:pEnd]) != pcrc {
				off = pEnd
				continue
			}
			entryBytes := int64(packHeaderSize) + int64(storedSize)
			mt := time.Unix(0, usedNano)
			if remove(mt) {
				if stats != nil {
					stats.removedFiles++
					stats.removedBytes += entryBytes
				}
			} else {
				kept = append(kept, keptEntry{
					out:        hdrOut,
					usedNano:   usedNano,
					codecFlags: hCodec,
					rawSize:    rawSize,
					storedSize: storedSize,
					payloadCRC: pcrc,
					rawSlice:   data[off:pEnd],
				})
				if stats != nil {
					stats.keptFiles++
					stats.keptBytes += entryBytes
					if !isYoungGen(mt) {
						stats.tenuredBytes += entryBytes
					}
				}
			}
			off = pEnd
		}
	}

	if !dirty {
		return
	}

	// Rebuild compact pack and clean pidx.
	var newPack bytes.Buffer
	totalKept := packFileHeaderSize
	for _, k := range kept {
		totalKept += len(k.rawSlice)
	}
	newPack.Grow(totalKept)
	var pFileHdr [packFileHeaderSize]byte
	encodePackFileHeader(pFileHdr[:], pGen+1)
	newPack.Write(pFileHdr[:])
	for i := range kept {
		kept[i].packOff = uint64(newPack.Len())
		newPack.Write(kept[i].rawSlice)
	}
	if err := writeAllAt(pf, newPack.Bytes(), 0); err != nil {
		return
	}
	_ = pf.Truncate(int64(newPack.Len()))

	newCap := uint32(pidxInitCap)
	for uint64(newCap)*3 < uint64(len(kept))*4 && newCap < pidxMaxCap {
		newCap *= 2
	}
	newPidx := make([]byte, pidxHeaderSize+int(newCap)*pidxSlotSize)
	encodePidxHeader(newPidx[:pidxHeaderSize], piGen+1, uint32(len(kept)), newCap, uint64(newPack.Len()))
	var slot [pidxSlotSize]byte
	for _, k := range kept {
		encodePidxSlot(slot[:], k.out, k.packOff, k.storedSize, k.rawSize, k.usedNano, pidxFlagOcc|k.codecFlags)
		pidxInsertInMem(newPidx, newCap, slot[:])
	}
	if err := writeAllAt(pif, newPidx, 0); err == nil {
		_ = pif.Truncate(int64(len(newPidx)))
	}
}

// Test helpers used by cache_test.go and pack_test.go.
func (c *DiskCache) testIdxTime(id ActionID) (time.Time, bool) {
	shard := shardOf(id[0])
	c.idxMu[shard].RLock()
	f, err := os.Open(c.idxPath(shard))
	if err != nil {
		c.idxMu[shard].RUnlock()
		return time.Time{}, false
	}
	var hdr [idxHeaderSize]byte
	_, herr := io.ReadFull(io.NewSectionReader(f, 0, idxHeaderSize), hdr[:])
	_, _, cap, ok := parseIdxHeader(hdr[:])
	var usedNano int64
	var hit bool
	if herr == nil && ok {
		_, _, _, _, usedNano, _, hit = idxLookupAt(f, cap, id)
	}
	f.Close()
	c.idxMu[shard].RUnlock()
	if !hit {
		return time.Time{}, false
	}
	return time.Unix(0, usedNano), true
}

func (c *DiskCache) setTestIdxTime(id ActionID, mt time.Time) bool {
	shard := shardOf(id[0])
	c.idxMu[shard].Lock()
	defer c.idxMu[shard].Unlock()
	c.invalidateIdxMemLocked(int(shard))

	f, err := lockedfile.Edit(c.idxPath(shard))
	if err != nil {
		return false
	}
	defer f.Close()
	var hdr [idxHeaderSize]byte
	if _, err := io.ReadFull(io.NewSectionReader(f, 0, idxHeaderSize), hdr[:]); err != nil {
		return false
	}
	gen, _, cap, ok := parseIdxHeader(hdr[:])
	if !ok {
		return false
	}
	slotOff, out, size, tm, _, flags, hit := idxLookupAt(f, cap, id)
	if !hit {
		return false
	}
	var updated [idxRecSize]byte
	encodeIdxRecord(updated[:], id, out, size, tm, mt.UnixNano(), flags)
	if writeAllAt(f, updated[:], slotOff) != nil {
		return false
	}
	var gBuf [8]byte
	binary.LittleEndian.PutUint64(gBuf[:], gen+1)
	_ = writeAllAt(f, gBuf[:], 8)
	return true
}

func (c *DiskCache) testPackTime(out OutputID) (time.Time, bool) {
	shard := shardOf(out[0])
	c.packMu[shard].RLock()
	f, err := os.Open(c.pidxPath(shard))
	if err != nil {
		c.packMu[shard].RUnlock()
		return time.Time{}, false
	}
	var hdr [pidxHeaderSize]byte
	_, herr := io.ReadFull(io.NewSectionReader(f, 0, pidxHeaderSize), hdr[:])
	_, _, cap, _, ok := parsePidxHeader(hdr[:])
	var usedNano int64
	var hit bool
	if herr == nil && ok {
		_, _, _, _, usedNano, _, hit = pidxLookupAt(f, cap, out)
	}
	f.Close()
	c.packMu[shard].RUnlock()
	if !hit {
		return time.Time{}, false
	}
	return time.Unix(0, usedNano), true
}

func (c *DiskCache) setTestPackTime(out OutputID, mt time.Time) bool {
	shard := shardOf(out[0])
	c.packMu[shard].Lock()
	defer c.packMu[shard].Unlock()
	c.invalidatePidxMemLocked(int(shard))

	pif, err := lockedfile.Edit(c.pidxPath(shard))
	if err != nil {
		return false
	}
	defer pif.Close()
	var hdr [pidxHeaderSize]byte
	if _, err := io.ReadFull(io.NewSectionReader(pif, 0, pidxHeaderSize), hdr[:]); err != nil {
		return false
	}
	gen, _, cap, _, ok := parsePidxHeader(hdr[:])
	if !ok {
		return false
	}
	slotOff, packOff, storedSize, rawSize, _, flags, hit := pidxLookupAt(pif, cap, out)
	if !hit {
		return false
	}
	var updated [pidxSlotSize]byte
	encodePidxSlot(updated[:], out, packOff, storedSize, rawSize, mt.UnixNano(), flags)
	if writeAllAt(pif, updated[:], slotOff) != nil {
		return false
	}
	var gBuf [8]byte
	binary.LittleEndian.PutUint64(gBuf[:], gen+1)
	_ = writeAllAt(pif, gBuf[:], 8)
	return true
}
