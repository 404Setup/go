// Copyright 2026 The Go Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package cache

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"hash/crc32"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"time"

	"cmd/go/internal/lockedfile"
	"cmd/internal/goobj"
)

const (
	asyncMaxPendingBytes = 48 << 20
	bidsMagic            = "BIDS1\n"
	bidsMagicV2          = "BIDS2\n"
	bidsMaxEntryLen      = 512
	bidsMaxFileSize      = 8 << 20
)

type bidEntry struct {
	out OutputID
	bid string
}

type asyncJob struct {
	id   ActionID
	out  OutputID
	data []byte
}

type asyncPackedItem struct {
	out        OutputID
	stored     []byte
	codecFlags uint32
	rawSize    uint32
	payloadCRC uint32
	mark       time.Time
}

type asyncIdxItem struct {
	id   ActionID
	out  OutputID
	size int64
	tm   int64
	mark time.Time
}

func (c *DiskCache) bidsPath() string {
	return filepath.Join(c.dir, "bids")
}

func decodeBidsData(data []byte, m map[OutputID]string) {
	if bytes.HasPrefix(data, []byte(bidsMagicV2)) {
		if len(data) < len(bidsMagicV2)+8 {
			return
		}
		rawSize := binary.LittleEndian.Uint32(data[len(bidsMagicV2) : len(bidsMagicV2)+4])
		flags := binary.LittleEndian.Uint32(data[len(bidsMagicV2)+4 : len(bidsMagicV2)+8])
		raw, err := goobj.PackDecode(data[len(bidsMagicV2)+8:], rawSize, flags)
		if err != nil {
			return
		}
		data = raw
	} else if bytes.HasPrefix(data, []byte(bidsMagic)) {
		data = data[len(bidsMagic):]
	} else {
		return
	}
	off := 0
	for off+32+2+4 <= len(data) {
		var out OutputID
		copy(out[:], data[off:off+32])
		n := int(binary.LittleEndian.Uint16(data[off+32 : off+34]))
		if n == 0 || n > bidsMaxEntryLen || off+34+n+4 > len(data) {
			break
		}
		wantCRC := binary.LittleEndian.Uint32(data[off+34+n : off+38+n])
		if crc32.ChecksumIEEE(data[off:off+34+n]) != wantCRC {
			break
		}
		m[out] = string(data[off+34 : off+34+n])
		off += 34 + n + 4
	}
}

func (c *DiskCache) loadBidsLocked() {
	if c.bidsLoaded {
		return
	}
	c.bidsLoaded = true
	data, err := os.ReadFile(c.bidsPath())
	if err != nil || len(data) < len(bidsMagic) {
		return
	}
	m := make(map[OutputID]string, max(32, len(data)/128))
	decodeBidsData(data, m)
	c.bidsMap = m
}

// GetBuildID returns a cached build ID for out if known.
func (c *DiskCache) GetBuildID(out OutputID) (string, bool) {
	c.bidsMu.RLock()
	if c.bidsLoaded {
		bid, ok := c.bidsMap[out]
		c.bidsMu.RUnlock()
		return bid, ok
	}
	c.bidsMu.RUnlock()

	c.bidsMu.Lock()
	c.loadBidsLocked()
	bid, ok := c.bidsMap[out]
	c.bidsMu.Unlock()
	return bid, ok
}

// SetBuildID caches the OutputID -> buildID mapping for future incremental builds.
func (c *DiskCache) SetBuildID(out OutputID, buildID string) {
	if len(buildID) == 0 || len(buildID) > bidsMaxEntryLen {
		return
	}
	c.bidsMu.Lock()
	c.loadBidsLocked()
	if c.bidsMap == nil {
		c.bidsMap = make(map[OutputID]string)
	}
	if c.bidsMap[out] == buildID {
		c.bidsMu.Unlock()
		return
	}
	c.bidsMap[out] = buildID
	c.bidsPending = append(c.bidsPending, bidEntry{out: out, bid: buildID})
	c.bidsMu.Unlock()
}

func appendBidRecord(buf *bytes.Buffer, out OutputID, bid string) {
	if len(bid) == 0 || len(bid) > bidsMaxEntryLen {
		return
	}
	var rec [34]byte
	var crcBuf [4]byte
	copy(rec[0:32], out[:])
	binary.LittleEndian.PutUint16(rec[32:34], uint16(len(bid)))
	h := crc32.NewIEEE()
	_, _ = h.Write(rec[:])
	_, _ = h.Write([]byte(bid))
	binary.LittleEndian.PutUint32(crcBuf[:], h.Sum32())
	buf.Write(rec[:])
	buf.WriteString(bid)
	buf.Write(crcBuf[:])
}

func (c *DiskCache) flushBids() {
	c.bidsMu.Lock()
	if len(c.bidsPending) == 0 {
		c.bidsMu.Unlock()
		return
	}
	pending := c.bidsPending
	c.bidsPending = nil
	c.bidsMu.Unlock()

	f, err := lockedfile.Edit(c.bidsPath())
	if err != nil {
		return
	}
	defer f.Close()

	info, serr := f.Stat()
	var buf bytes.Buffer
	writeOff := int64(0)
	isV1Small := false
	if serr == nil && info.Size() >= int64(len(bidsMagic)) && info.Size() <= 4096 && len(pending) < 24 {
		var hdr [len(bidsMagic)]byte
		if _, rerr := io.ReadFull(io.NewSectionReader(f, 0, int64(len(bidsMagic))), hdr[:]); rerr == nil && string(hdr[:]) == bidsMagic {
			isV1Small = true
			writeOff = info.Size()
		}
	}
	if isV1Small {
		buf.Grow(len(pending) * 128)
		for _, e := range pending {
			appendBidRecord(&buf, e.out, e.bid)
		}
		if buf.Len() > 0 {
			_ = writeAllAt(f, buf.Bytes(), writeOff)
		}
		return
	}

	merged := make(map[OutputID]string, len(pending)+32)
	if serr == nil && info.Size() >= int64(len(bidsMagic)) && info.Size() <= bidsMaxFileSize {
		existing := make([]byte, int(info.Size()))
		if _, rerr := io.ReadFull(io.NewSectionReader(f, 0, info.Size()), existing); rerr == nil {
			decodeBidsData(existing, merged)
		}
	}
	c.bidsMu.RLock()
	for k, v := range c.bidsMap {
		merged[k] = v
	}
	c.bidsMu.RUnlock()
	for _, e := range pending {
		merged[e.out] = e.bid
	}
	if len(merged) == 0 {
		return
	}
	var rawBuf bytes.Buffer
	rawBuf.Grow(len(merged) * 128)
	for k, v := range merged {
		appendBidRecord(&rawBuf, k, v)
	}
	raw := rawBuf.Bytes()
	if len(raw) >= 2048 {
		stored, flags := goobj.PackEncode(raw)
		if len(stored)+8 < len(raw) {
			buf.Grow(len(bidsMagicV2) + 8 + len(stored))
			buf.WriteString(bidsMagicV2)
			var hdr [8]byte
			binary.LittleEndian.PutUint32(hdr[0:4], uint32(len(raw)))
			binary.LittleEndian.PutUint32(hdr[4:8], flags)
			buf.Write(hdr[:])
			buf.Write(stored)
			if err := writeAllAt(f, buf.Bytes(), 0); err == nil && serr == nil && info.Size() > int64(buf.Len()) {
				_ = f.Truncate(int64(buf.Len()))
			}
			return
		}
	}
	buf.Grow(len(bidsMagic) + len(raw))
	buf.WriteString(bidsMagic)
	buf.Write(raw)
	if err := writeAllAt(f, buf.Bytes(), 0); err == nil && serr == nil && info.Size() > int64(buf.Len()) {
		_ = f.Truncate(int64(buf.Len()))
	}
}

func (c *DiskCache) startAsyncWorkers() {
	c.asyncWorkerOnce.Do(func() {
		n := min(4, max(2, runtime.GOMAXPROCS(0)))
		c.asyncCh = make(chan asyncJob, 64)
		c.asyncWorkerWG.Add(n)
		for range n {
			go func() {
				defer c.asyncWorkerWG.Done()
				for job := range c.asyncCh {
					stored, codecFlags := goobj.PackEncode(job.data)
					payloadCRC := crc32.ChecksumIEEE(stored)
					now := c.now()
					mark := c.writeTime()
					outShard := shardOf(job.out[0])
					idShard := shardOf(job.id[0])

					pItem := asyncPackedItem{
						out:        job.out,
						stored:     stored,
						codecFlags: codecFlags,
						rawSize:    uint32(len(job.data)),
						payloadCRC: payloadCRC,
						mark:       mark,
					}
					iItem := asyncIdxItem{
						id:   job.id,
						out:  job.out,
						size: int64(len(job.data)),
						tm:   now.UnixNano(),
						mark: mark,
					}

					delta := int64(len(stored)) - int64(len(job.data))
					c.asyncPendingBytes.Add(delta)

					c.asyncMu.Lock()
					c.encodedPack[outShard] = append(c.encodedPack[outShard], pItem)
					c.encodedIdx[idShard] = append(c.encodedIdx[idShard], iItem)
					c.asyncInflight--
					if c.asyncInflight == 0 && c.asyncDrainedCh != nil {
						close(c.asyncDrainedCh)
						c.asyncDrainedCh = nil
					}
					c.asyncMu.Unlock()
				}
			}()
		}
	})
}

// PutBytesAsync queues data to be packed and written to the cache asynchronously.
// Callers transferring raw bytes should not mutate data after calling PutBytesAsync.
func PutBytesAsync(c Cache, id ActionID, data []byte, optional bool, buildID string) (OutputID, int64, error) {
	if dc, ok := c.(*DiskCache); ok {
		return dc.putBytesAsync(id, data, optional, buildID)
	}
	if optional {
		return PutOptional(c, id, bytes.NewReader(data))
	}
	return c.Put(id, bytes.NewReader(data))
}

func (c *DiskCache) putBytesAsync(id ActionID, data []byte, optional bool, buildID string) (OutputID, int64, error) {
	if verify || c.packUnsupported.Load() || len(data) > c.maxPackSize() {
		out, sz, err := c.put(id, "", bytes.NewReader(data), true, optional)
		if err == nil && buildID != "" {
			c.SetBuildID(out, buildID)
		}
		return out, sz, err
	}
	if optional && c.trimBuildCache {
		c.lowDiskOnce.Do(func() { _, c.lowDisk = c.lowDiskFree() })
		if c.lowDisk {
			var out OutputID
			if len(data) == 0 {
				out = emptyOutputID
			} else {
				out = sha256.Sum256(data)
			}
			return out, int64(len(data)), nil
		}
	}

	var out OutputID
	if len(data) == 0 {
		out = emptyOutputID
	} else {
		out = sha256.Sum256(data)
	}
	if buildID != "" {
		c.SetBuildID(out, buildID)
	}

	if c.asyncPendingBytes.Load() >= asyncMaxPendingBytes {
		if err := c.Flush(); err != nil {
			return OutputID{}, 0, err
		}
	}

	c.asyncMu.Lock()
	if c.asyncClosed {
		c.asyncMu.Unlock()
		return c.put(id, "", bytes.NewReader(data), true, optional)
	}
	c.startAsyncWorkers()
	if c.pendingActions == nil {
		c.pendingActions = make(map[ActionID]int)
		c.pendingOutputs = make(map[OutputID]int)
	}
	c.pendingActions[id]++
	c.pendingOutputs[out]++
	c.asyncHasPending.Store(true)
	c.asyncInflight++
	c.asyncPendingBytes.Add(int64(len(data)))
	c.asyncMu.Unlock()

	c.asyncCh <- asyncJob{id: id, out: out, data: data}
	return out, int64(len(data)), nil
}

func (c *DiskCache) isActionPending(id ActionID) bool {
	if !c.asyncHasPending.Load() {
		return false
	}
	c.asyncMu.Lock()
	ok := c.pendingActions[id] > 0
	c.asyncMu.Unlock()
	return ok
}

func (c *DiskCache) isOutputPending(out OutputID) bool {
	if !c.asyncHasPending.Load() {
		return false
	}
	c.asyncMu.Lock()
	ok := c.pendingOutputs[out] > 0
	c.asyncMu.Unlock()
	return ok
}

// Flush drains all pending asynchronous cache writes, build IDs, and stat entries.
func (c *DiskCache) Flush() error {
	c.asyncFlushMu.Lock()
	defer c.asyncFlushMu.Unlock()

	var firstErr error
	for {
		c.asyncMu.Lock()
		for c.asyncInflight > 0 {
			ch := c.asyncDrainedCh
			if ch == nil {
				ch = make(chan struct{})
				c.asyncDrainedCh = ch
			}
			c.asyncMu.Unlock()
			<-ch
			c.asyncMu.Lock()
		}

		var packSnap [numShards][]asyncPackedItem
		var idxSnap [numShards][]asyncIdxItem
		hasWork := false
		for s := 0; s < numShards; s++ {
			if len(c.encodedPack[s]) > 0 {
				packSnap[s] = c.encodedPack[s]
				c.encodedPack[s] = nil
				hasWork = true
			}
			if len(c.encodedIdx[s]) > 0 {
				idxSnap[s] = c.encodedIdx[s]
				c.encodedIdx[s] = nil
				hasWork = true
			}
		}
		c.asyncMu.Unlock()

		if !hasWork {
			break
		}

		for s := 0; s < numShards; s++ {
			if len(packSnap[s]) == 0 {
				continue
			}
			var flushedBytes int64
			for _, it := range packSnap[s] {
				flushedBytes += int64(len(it.stored))
			}
			unsupported, perr := c.putPackedBatch(s, packSnap[s])
			if unsupported {
				c.packUnsupported.Store(true)
				for _, it := range packSnap[s] {
					raw, derr := goobj.PackDecode(it.stored, it.rawSize, it.codecFlags)
					if derr != nil {
						if firstErr == nil {
							firstErr = derr
						}
						continue
					}
					if ierr := c.installData(it.out, int64(it.rawSize), "", 0o666, "", nil, func(w io.Writer) error {
						if len(raw) == 0 {
							return nil
						}
						_, werr := w.Write(raw)
						return werr
					}); ierr != nil && firstErr == nil {
						firstErr = ierr
					}
				}
			} else if perr != nil && firstErr == nil {
				firstErr = perr
			}
			c.asyncPendingBytes.Add(-flushedBytes)
		}

		for s := 0; s < numShards; s++ {
			if len(idxSnap[s]) == 0 {
				continue
			}
			unsupported, ierr := c.putIdxBatch(s, idxSnap[s])
			if unsupported {
				for _, it := range idxSnap[s] {
					if err := c.putIndexEntry(it.id, it.out, it.size, false); err != nil && firstErr == nil {
						firstErr = err
					}
				}
			} else if ierr != nil && firstErr == nil {
				firstErr = ierr
			}
		}

		c.asyncMu.Lock()
		for s := 0; s < numShards; s++ {
			for _, it := range packSnap[s] {
				if c.pendingOutputs[it.out] <= 1 {
					delete(c.pendingOutputs, it.out)
				} else {
					c.pendingOutputs[it.out]--
				}
			}
			for _, it := range idxSnap[s] {
				if c.pendingActions[it.id] <= 1 {
					delete(c.pendingActions, it.id)
				} else {
					c.pendingActions[it.id]--
				}
			}
		}
		c.asyncHasPending.Store(len(c.pendingActions) > 0 || len(c.pendingOutputs) > 0)
		c.asyncMu.Unlock()
	}

	c.flushBids()
	FlushFstatCache(c.dir)
	return firstErr
}

func (c *DiskCache) closeAsync() error {
	c.asyncMu.Lock()
	c.asyncClosed = true
	c.asyncMu.Unlock()

	err := c.Flush()
	c.asyncCloseOnce.Do(func() {
		if c.asyncCh != nil {
			close(c.asyncCh)
			c.asyncWorkerWG.Wait()
		}
	})
	return err
}

func (c *DiskCache) putPackedBatch(shard int, items []asyncPackedItem) (unsupported bool, err error) {
	// Deduplicate within batch keeping latest mark.
	uniq := make([]asyncPackedItem, 0, len(items))
	seen := make(map[OutputID]int, len(items))
	for _, it := range items {
		if idx, ok := seen[it.out]; ok {
			if it.mark.After(uniq[idx].mark) {
				uniq[idx].mark = it.mark
			}
			continue
		}
		seen[it.out] = len(uniq)
		uniq = append(uniq, it)
	}

	c.packMu[shard].Lock()
	defer c.packMu[shard].Unlock()
	c.invalidatePidxMemLocked(shard)

	pf, err := lockedfile.Edit(c.packPath(byte(shard)))
	if err != nil {
		if errors.Is(err, errors.ErrUnsupported) {
			return true, nil
		}
		return false, err
	}
	defer pf.Close()

	pif, err := lockedfile.Edit(c.pidxPath(byte(shard)))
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
		totalPack := packFileHeaderSize
		for _, it := range uniq {
			totalPack += packHeaderSize + len(it.stored)
		}
		packBuf := make([]byte, totalPack)
		encodePackFileHeader(packBuf[:packFileHeaderSize], 1)

		newCap := uint32(pidxInitCap)
		for uint64(newCap)*3 < uint64(len(uniq))*4 && newCap < pidxMaxCap {
			newCap *= 2
		}
		pidxBuf := make([]byte, pidxHeaderSize+int(newCap)*pidxSlotSize)

		off := packFileHeaderSize
		var slot [pidxSlotSize]byte
		var addedBytes int64
		for _, it := range uniq {
			storedSize := uint32(len(it.stored))
			encodePackEntryHeader(packBuf[off:off+packHeaderSize], it.out, storedSize, it.mark.UnixNano(), it.codecFlags, it.rawSize, it.payloadCRC)
			copy(packBuf[off+packHeaderSize:], it.stored)
			encodePidxSlot(slot[:], it.out, uint64(off), storedSize, it.rawSize, it.mark.UnixNano(), pidxFlagOcc|it.codecFlags)
			pidxInsertInMem(pidxBuf, newCap, slot[:])
			off += packHeaderSize + len(it.stored)
			addedBytes += int64(packHeaderSize) + int64(len(it.stored))
			c.noteUsed(it.out, 'd')
		}
		encodePidxHeader(pidxBuf[:pidxHeaderSize], 1, uint32(len(uniq)), newCap, uint64(off))

		if err := writeAllAt(pf, packBuf, 0); err != nil {
			return false, err
		}
		if pStatErr == nil && pInfo.Size() > int64(len(packBuf)) {
			_ = pf.Truncate(int64(len(packBuf)))
		}
		if err := writeAllAt(pif, pidxBuf, 0); err != nil {
			return false, err
		}
		if piStatErr == nil && piInfo.Size() > int64(len(pidxBuf)) {
			_ = pif.Truncate(int64(len(pidxBuf)))
		}
		c.addBytes(addedBytes)
		return false, nil
	}

	// Read full pidx into memory once for fast batch lookup/update/rehash.
	pidxData := make([]byte, pidxHeaderSize+int(piCap)*pidxSlotSize)
	if _, err := io.ReadFull(io.NewSectionReader(pif, 0, int64(len(pidxData))), pidxData); err != nil {
		return false, err
	}

	mask := uint64(piCap - 1)
	var appendBuf bytes.Buffer
	var newSlots [][pidxSlotSize]byte
	var addedBytes int64
	updatedExisting := false

	for _, it := range uniq {
		start := binary.LittleEndian.Uint64(it.out[:8]) & mask
		foundSlotOff := -1
		emptySlotOff := -1
		emptyIsDel := false
		for scanned := uint32(0); scanned < piCap; scanned++ {
			idx := uint32((start + uint64(scanned)) & mask)
			off := pidxHeaderSize + int(idx)*pidxSlotSize
			sl := pidxData[off : off+pidxSlotSize]
			fl := binary.LittleEndian.Uint32(sl[56:60])
			if fl&(pidxFlagOcc|pidxFlagDel) == 0 {
				if emptySlotOff < 0 {
					emptySlotOff = off
				}
				break
			}
			if fl&pidxFlagDel != 0 {
				if emptySlotOff < 0 {
					emptySlotOff = off
					emptyIsDel = true
				}
				continue
			}
			if bytes.Equal(sl[0:32], it.out[:]) {
				_, _, _, _, _, _, ok := decodePidxSlot(sl)
				if ok {
					foundSlotOff = off
					break
				}
			}
		}

		if foundSlotOff >= 0 {
			if c.trimBuildCache {
				_, packOff, storedSize, rawSize, oldUsedNano, sFlags, _ := decodePidxSlot(pidxData[foundSlotOff : foundSlotOff+pidxSlotSize])
				mark := c.rewriteUsedTime(time.Unix(0, oldUsedNano))
				encodePidxSlot(pidxData[foundSlotOff:foundSlotOff+pidxSlotSize], it.out, packOff, storedSize, rawSize, mark.UnixNano(), sFlags)
				if packOff+packHeaderSize <= packEnd {
					var usedBuf [8]byte
					binary.LittleEndian.PutUint64(usedBuf[:], uint64(mark.UnixNano()))
					_ = writeAllAt(pf, usedBuf[:], int64(packOff)+40)
				}
				updatedExisting = true
			}
			c.noteUsed(it.out, 'd')
			continue
		}

		entryOff := int64(packEnd) + int64(appendBuf.Len())
		if entryOff+packHeaderSize+int64(len(it.stored)) > maxPackShardSize {
			// Fallback to single put if shard exceeds max pack shard size.
			raw, derr := goobj.PackDecode(it.stored, it.rawSize, it.codecFlags)
			if derr != nil {
				return false, derr
			}
			if ierr := c.installData(it.out, int64(it.rawSize), "", 0o666, "", nil, func(w io.Writer) error {
				if len(raw) == 0 {
					return nil
				}
				_, werr := w.Write(raw)
				return werr
			}); ierr != nil {
				return false, ierr
			}
			continue
		}

		var hdr [packHeaderSize]byte
		storedSize := uint32(len(it.stored))
		encodePackEntryHeader(hdr[:], it.out, storedSize, it.mark.UnixNano(), it.codecFlags, it.rawSize, it.payloadCRC)
		appendBuf.Write(hdr[:])
		appendBuf.Write(it.stored)

		var sl [pidxSlotSize]byte
		encodePidxSlot(sl[:], it.out, uint64(entryOff), storedSize, it.rawSize, it.mark.UnixNano(), pidxFlagOcc|it.codecFlags)
		newCount := piCount + uint32(len(newSlots))
		if !emptyIsDel {
			newCount++
		}
		if emptySlotOff >= 0 && uint64(newCount)*4 <= uint64(piCap)*3 {
			copy(pidxData[emptySlotOff:emptySlotOff+pidxSlotSize], sl[:])
			if !emptyIsDel {
				piCount++
			}
		} else {
			newSlots = append(newSlots, sl)
		}
		addedBytes += int64(packHeaderSize) + int64(storedSize)
		c.noteUsed(it.out, 'd')
	}

	var liveSlots [][]byte
	var newCap uint32
	if len(newSlots) > 0 {
		for i := uint32(0); i < piCap; i++ {
			off := pidxHeaderSize + int(i)*pidxSlotSize
			sl := pidxData[off : off+pidxSlotSize]
			if _, _, _, _, _, fl, ok := decodePidxSlot(sl); ok && fl&pidxFlagOcc != 0 {
				liveSlots = append(liveSlots, sl)
			}
		}
		totalLive := len(liveSlots) + len(newSlots)
		newCap = piCap
		for uint64(totalLive)*4 > uint64(newCap)*3 && newCap < pidxMaxCap {
			newCap *= 2
		}
		if uint64(totalLive)*4 > uint64(newCap)*3 {
			return true, nil
		}
	}

	if appendBuf.Len() > 0 {
		if err := writeAllAt(pf, appendBuf.Bytes(), int64(packEnd)); err != nil {
			return false, err
		}
		var gBuf [8]byte
		binary.LittleEndian.PutUint64(gBuf[:], pGen+1)
		_ = writeAllAt(pf, gBuf[:], 8)
		packEnd += uint64(appendBuf.Len())
	} else if updatedExisting {
		var gBuf [8]byte
		binary.LittleEndian.PutUint64(gBuf[:], pGen+1)
		_ = writeAllAt(pf, gBuf[:], 8)
	}

	if len(newSlots) > 0 {
		totalLive := len(liveSlots) + len(newSlots)
		newBuf := make([]byte, pidxHeaderSize+int(newCap)*pidxSlotSize)
		for _, sl := range liveSlots {
			pidxInsertInMem(newBuf, newCap, sl)
		}
		for i := range newSlots {
			pidxInsertInMem(newBuf, newCap, newSlots[i][:])
		}
		encodePidxHeader(newBuf[:pidxHeaderSize], piGen+1, uint32(totalLive), newCap, packEnd)
		if err := writeAllAt(pif, newBuf, 0); err != nil {
			return false, err
		}
	} else if appendBuf.Len() > 0 || updatedExisting {
		encodePidxHeader(pidxData[:pidxHeaderSize], piGen+1, piCount, piCap, packEnd)
		if err := writeAllAt(pif, pidxData, 0); err != nil {
			return false, err
		}
	}
	if addedBytes > 0 {
		c.addBytes(addedBytes)
	}
	return false, nil
}

func (c *DiskCache) putIdxBatch(shard int, items []asyncIdxItem) (unsupported bool, err error) {
	uniq := make([]asyncIdxItem, 0, len(items))
	seen := make(map[ActionID]int, len(items))
	for _, it := range items {
		if idx, ok := seen[it.id]; ok {
			uniq[idx] = it
			continue
		}
		seen[it.id] = len(uniq)
		uniq = append(uniq, it)
	}

	c.idxMu[shard].Lock()
	defer c.idxMu[shard].Unlock()
	c.invalidateIdxMemLocked(shard)

	f, err := lockedfile.Edit(c.idxPath(byte(shard)))
	if err != nil {
		if errors.Is(err, errors.ErrUnsupported) {
			return true, nil
		}
		return false, err
	}
	defer f.Close()

	var hdr [idxHeaderSize]byte
	_, herr := io.ReadFull(io.NewSectionReader(f, 0, idxHeaderSize), hdr[:])
	gen, count, cap, ok := parseIdxHeader(hdr[:])
	info, serr := f.Stat()
	wantFileSize := int64(idxHeaderSize) + int64(cap)*idxRecSize
	if herr != nil || !ok || serr != nil || info.Size() < wantFileSize {
		newCap := uint32(idxInitCap)
		for uint64(newCap)*3 < uint64(len(uniq))*4 && newCap < idxMaxCap {
			newCap *= 2
		}
		buf := make([]byte, idxHeaderSize+int(newCap)*idxRecSize)
		var rec [idxRecSize]byte
		for _, it := range uniq {
			encodeIdxRecord(rec[:], it.id, it.out, it.size, it.tm, it.mark.UnixNano(), 0)
			idxInsertInMem(buf, newCap, rec[:])
			c.noteUsed(it.id, 'a')
			c.noteUsed(it.out, 'd')
		}
		encodeIdxHeader(buf[:idxHeaderSize], 1, uint32(len(uniq)), newCap)
		if err := writeAllAt(f, buf, 0); err != nil {
			return false, err
		}
		if serr == nil && info.Size() > int64(len(buf)) {
			_ = f.Truncate(int64(len(buf)))
		}
		c.addBytes(int64(len(uniq)) * idxRecSize)
		return false, nil
	}

	data := make([]byte, wantFileSize)
	if _, err := io.ReadFull(io.NewSectionReader(f, 0, wantFileSize), data); err != nil {
		return false, err
	}

	mask := uint64(cap - 1)
	var newRecs [][idxRecSize]byte
	var addedBytes int64

	for _, it := range uniq {
		start := binary.LittleEndian.Uint64(it.id[:8]) & mask
		foundOff := -1
		emptyOff := -1
		for scanned := uint32(0); scanned < cap; scanned++ {
			idx := uint32((start + uint64(scanned)) & mask)
			off := idxHeaderSize + int(idx)*idxRecSize
			rec := data[off : off+idxRecSize]
			rf := binary.LittleEndian.Uint32(rec[88:92])
			if rf&idxFlagOcc == 0 {
				emptyOff = off
				break
			}
			if bytes.Equal(rec[0:32], it.id[:]) {
				foundOff = off
				break
			}
		}

		if foundOff >= 0 {
			mark := it.mark
			if _, _, _, _, oldUsedNano, _, recOK := decodeIdxRecord(data[foundOff : foundOff+idxRecSize]); recOK && c.trimBuildCache {
				mark = c.rewriteUsedTime(time.Unix(0, oldUsedNano))
			}
			encodeIdxRecord(data[foundOff:foundOff+idxRecSize], it.id, it.out, it.size, it.tm, mark.UnixNano(), 0)
			c.noteUsed(it.id, 'a')
			c.noteUsed(it.out, 'd')
			continue
		}

		var rec [idxRecSize]byte
		encodeIdxRecord(rec[:], it.id, it.out, it.size, it.tm, it.mark.UnixNano(), 0)
		if emptyOff >= 0 && uint64(count+1)*4 <= uint64(cap)*3 {
			copy(data[emptyOff:emptyOff+idxRecSize], rec[:])
			count++
		} else {
			newRecs = append(newRecs, rec)
		}
		addedBytes += idxRecSize
		c.noteUsed(it.id, 'a')
		c.noteUsed(it.out, 'd')
	}

	if len(newRecs) > 0 {
		var live [][]byte
		for i := uint32(0); i < cap; i++ {
			off := idxHeaderSize + int(i)*idxRecSize
			rec := data[off : off+idxRecSize]
			if _, _, _, _, _, _, recOK := decodeIdxRecord(rec); recOK {
				live = append(live, rec)
			}
		}
		total := len(live) + len(newRecs)
		newCap := cap
		for uint64(total)*4 > uint64(newCap)*3 && newCap < idxMaxCap {
			newCap *= 2
		}
		if uint64(total)*4 > uint64(newCap)*3 {
			return true, nil
		}
		newBuf := make([]byte, idxHeaderSize+int(newCap)*idxRecSize)
		for _, rec := range live {
			idxInsertInMem(newBuf, newCap, rec)
		}
		for i := range newRecs {
			idxInsertInMem(newBuf, newCap, newRecs[i][:])
		}
		encodeIdxHeader(newBuf[:idxHeaderSize], gen+1, uint32(total), newCap)
		if err := writeAllAt(f, newBuf, 0); err != nil {
			return false, err
		}
	} else {
		encodeIdxHeader(data[:idxHeaderSize], gen+1, count, cap)
		if err := writeAllAt(f, data, 0); err != nil {
			return false, err
		}
	}
	if addedBytes > 0 {
		c.addBytes(addedBytes)
	}
	return false, nil
}
