// Copyright 2026 The Go Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package cache

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"fmt"
	"hash/crc32"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestPutExecutablePathTraversal(t *testing.T) {
	dir := t.TempDir()
	c, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	payload := bytes.NewReader([]byte("#!/bin/sh\necho ok\n"))
	badNames := []string{".", "..", "../escape", "sub/bin", `sub\bin`, "bad\x00name"}
	for _, name := range badNames {
		if _, _, err := c.PutExecutable(dummyID(1), name, payload); err == nil {
			t.Fatalf("PutExecutable(%q) unexpectedly succeeded", name)
		}
		if _, err := payload.Seek(0, 0); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := os.Stat(filepath.Join(filepath.Dir(dir), "escape")); !os.IsNotExist(err) {
		t.Fatalf("traversal created file outside cache: %v", err)
	}
}

func TestGetBytesMissingZeroByte(t *testing.T) {
	dir := t.TempDir()
	c, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	id := ActionID(dummyID(42))
	if err := PutBytes(c, id, nil); err != nil {
		t.Fatal(err)
	}
	if data, _, err := GetBytes(c, id); err != nil || len(data) != 0 {
		t.Fatalf("initial GetBytes(empty) = %v, %v", len(data), err)
	}

	// Remove the pack file holding the 0-byte payload; GetBytes must miss, not falsely hit.
	out := sha256.Sum256(nil)
	if err := os.Remove(c.packPath(shardOf(out[0]))); err != nil {
		t.Fatal(err)
	}
	if _, _, err := GetBytes(c, id); err == nil {
		t.Fatal("GetBytes succeeded after deleting backing 0-byte payload")
	}
}

func TestPackRoutingAndMaterialization(t *testing.T) {
	skipIfLockUnsupported(t)

	dir := t.TempDir()
	c, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	c.maxPackLimit = 32 << 10

	// 1. Small non-archive blob goes into pack; GetBytes/GetMmap/GetFileOrPack read without materializing -d.
	idSmall := ActionID(dummyID(10))
	small := bytes.Repeat([]byte("hello-pack-"), 100)
	if err := PutBytes(c, idSmall, small); err != nil {
		t.Fatal(err)
	}
	eSmall, err := c.Get(idSmall)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(c.fileName(idSmall, "a")); !os.IsNotExist(err) {
		t.Fatalf("unexpected -a file created: %v", err)
	}
	if _, err := os.Stat(c.fileName(eSmall.OutputID, "d")); !os.IsNotExist(err) {
		t.Fatalf("unexpected -d file created for packed entry: %v", err)
	}
	if file, loc, hasPack, _, err := GetFileOrPack(c, idSmall); err != nil || !hasPack || file != "" || loc.RawSize != uint32(len(small)) {
		t.Fatalf("GetFileOrPack = file:%q hasPack:%v loc:%+v err:%v", file, hasPack, loc, err)
	}
	if got, _, err := GetBytes(c, idSmall); err != nil || !bytes.Equal(got, small) {
		t.Fatalf("GetBytes mismatch: err=%v len=%d", err, len(got))
	}
	if got, _, opened, err := GetMmap(c, idSmall); err != nil || opened || !bytes.Equal(got, small) {
		t.Fatalf("GetMmap = err:%v opened:%v len:%d", err, opened, len(got))
	}

	// OutputFile lazily materializes -d and marks tombstone in pidx.
	outPath := c.OutputFile(eSmall.OutputID)
	if got, err := os.ReadFile(outPath); err != nil || !bytes.Equal(got, small) {
		t.Fatalf("materialized file mismatch: err=%v", err)
	}
	if _, found, err := c.getPackedBytes(eSmall.OutputID, eSmall.Size); err != nil || found {
		t.Fatalf("expected materialized entry to be removed from pack, found=%v err=%v", found, err)
	}

	// 2. Archives (starts with !<arch>\n) are also packed and compressed without creating standalone -d.
	idAr := ActionID(dummyID(11))
	arData := append([]byte("!<arch>\n"), bytes.Repeat([]byte("archive-payload-"), 256)...)
	if err := PutBytes(c, idAr, arData); err != nil {
		t.Fatal(err)
	}
	eAr, err := c.Get(idAr)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(c.fileName(eAr.OutputID, "d")); !os.IsNotExist(err) {
		t.Fatalf("archive should be packed instead of standalone -d: %v", err)
	}
	if got, _, err := GetBytes(c, idAr); err != nil || !bytes.Equal(got, arData) {
		t.Fatalf("packed archive GetBytes mismatch: err=%v len=%d", err, len(got))
	}

	// 3. Blob > maxPackSize stays standalone -d.
	idBig := ActionID(dummyID(12))
	bigData := bytes.Repeat([]byte("Z"), c.maxPackSize()+1)
	if err := PutBytes(c, idBig, bigData); err != nil {
		t.Fatal(err)
	}
	eBig, err := c.Get(idBig)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(c.fileName(eBig.OutputID, "d")); err != nil {
		t.Fatalf("large blob should be stored as standalone -d: %v", err)
	}

	// 4. Streaming *os.File (> 64KB) works in single pass (raise limit so it packs too).
	c.maxPackLimit = 256 << 10
	bigStreamPath := filepath.Join(t.TempDir(), "stream.bin")
	streamData := bytes.Repeat([]byte("stream-data-block-"), 6000) // ~108 KB
	if err := os.WriteFile(bigStreamPath, streamData, 0o644); err != nil {
		t.Fatal(err)
	}
	sf, err := os.Open(bigStreamPath)
	if err != nil {
		t.Fatal(err)
	}
	defer sf.Close()
	idStream := ActionID(dummyID(13))
	if _, _, err := c.Put(idStream, sf); err != nil {
		t.Fatal(err)
	}
	if got, _, err := GetBytes(c, idStream); err != nil || !bytes.Equal(got, streamData) {
		t.Fatalf("streamed Put/GetBytes mismatch: err=%v len=%d", err, len(got))
	}

	// 5. Rehash growth: insert 90 entries into shard 0 (beyond idxInitCap/2 = 32) and verify all resolve.
	for i := 0; i < 90; i++ {
		var rid ActionID
		rid[0] = 1
		rid[1] = byte(i + 20)
		rid[2] = byte(i * 7)
		payload := fmt.Appendf(nil, "rehash-entry-%03d-%s", i, bytes.Repeat([]byte("abc"), 30))
		if err := PutBytes(c, rid, payload); err != nil {
			t.Fatalf("PutBytes(%d): %v", i, err)
		}
	}
	for i := 0; i < 90; i++ {
		var rid ActionID
		rid[0] = 1
		rid[1] = byte(i + 20)
		rid[2] = byte(i * 7)
		want := fmt.Appendf(nil, "rehash-entry-%03d-%s", i, bytes.Repeat([]byte("abc"), 30))
		if got, _, err := GetBytes(c, rid); err != nil || !bytes.Equal(got, want) {
			t.Fatalf("GetBytes after rehash (%d): err=%v len=%d", i, err, len(got))
		}
	}
}

func TestLegacyEntryFallback(t *testing.T) {
	skipIfLockUnsupported(t)

	dir := t.TempDir()
	c, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	id := ActionID(dummyID(99))
	payload := []byte("legacy-payload-bytes")
	out := sha256.Sum256(payload)
	entry := fmt.Sprintf("v1 %x %x %20d %20d\n", id, out, len(payload), time.Now().UnixNano())
	if err := os.WriteFile(c.fileName(id, "a"), []byte(entry), 0o666); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(c.fileName(out, "d"), payload, 0o666); err != nil {
		t.Fatal(err)
	}
	got, _, err := GetBytes(c, id)
	if err != nil || !bytes.Equal(got, payload) {
		t.Fatalf("legacy GetBytes = %q, %v; want %q", got, err, payload)
	}
}

func TestIdxAndPackCorruptionRecovery(t *testing.T) {
	skipIfLockUnsupported(t)

	dir := t.TempDir()
	c, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	id1 := ActionID(dummyID(1))
	data1 := []byte("valid-entry-one")
	if err := PutBytes(c, id1, data1); err != nil {
		t.Fatal(err)
	}
	e1, err := c.Get(id1)
	if err != nil {
		t.Fatal(err)
	}

	// Append torn partial garbage to idx and pack; valid entry 1 must still read,
	// and writing entry 2 must ignore/overwrite safely.
	idxPath := c.idxPath(shardOf(id1[0]))
	idxData, err := os.ReadFile(idxPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(idxPath, append(idxData, []byte("torn-tail-bytes")...), 0o666); err != nil {
		t.Fatal(err)
	}

	packPath := c.packPath(shardOf(e1.OutputID[0]))
	packData, err := os.ReadFile(packPath)
	if err != nil {
		t.Fatal(err)
	}
	var badHdr [packHeaderSize]byte
	copy(badHdr[0:4], packMagic)
	binary.LittleEndian.PutUint32(badHdr[36:40], defaultMaxPackSize+999)
	if err := os.WriteFile(packPath, append(packData, badHdr[:]...), 0o666); err != nil {
		t.Fatal(err)
	}

	if got, _, err := GetBytes(c, id1); err != nil || !bytes.Equal(got, data1) {
		t.Fatalf("GetBytes after torn tail = %q, %v", got, err)
	}

	// Write a second entry sharing the same bucket bytes (id2[0] == id1[0]).
	var id2 ActionID
	id2[0] = id1[0]
	id2[1] = 2
	data2 := []byte("valid-entry-two")
	if err := PutBytes(c, id2, data2); err != nil {
		t.Fatal(err)
	}
	if got, _, err := GetBytes(c, id2); err != nil || !bytes.Equal(got, data2) {
		t.Fatalf("GetBytes(id2) after recovery = %q, %v", got, err)
	}

	// Corrupt CRC in idx record for id1; Get must return miss, while id2 still hits.
	idxData, err = os.ReadFile(idxPath)
	if err != nil {
		t.Fatal(err)
	}
	pos := bytes.Index(idxData[idxHeaderSize:], id1[:])
	if pos < 0 {
		t.Fatal("could not locate id1 slot in idx")
	}
	slotStart := idxHeaderSize + (pos/idxRecSize)*idxRecSize
	idxData[slotStart+idxRecSize-1] ^= 0xff
	if err := os.WriteFile(idxPath, idxData, 0o666); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Get(id1); err == nil {
		t.Fatal("Get succeeded on CRC-corrupted idx record")
	}
	if _, err := c.Get(id2); err != nil {
		t.Fatalf("Get(id2) failed after id1 corruption: %v", err)
	}
}

func TestPackConcurrency(t *testing.T) {
	skipIfLockUnsupported(t)

	dir := t.TempDir()
	c, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}

	const workers = 12
	const iters = 30
	var wg sync.WaitGroup
	errs := make(chan error, workers*iters)

	for w := range workers {
		wg.Add(1)
		go func(worker int) {
			defer wg.Done()
			for i := range iters {
				var id ActionID
				id[0] = byte((worker + i) % 4) // force heavy bucket contention
				binary.LittleEndian.PutUint32(id[4:], uint32(worker*1000+i))
				val := bytes.Repeat([]byte{byte('a' + (worker+i)%26)}, 100+(i*13)%500)
				if err := PutBytes(c, id, val); err != nil {
					errs <- fmt.Errorf("PutBytes: %w", err)
					return
				}
				got, _, err := GetBytes(c, id)
				if err != nil || !bytes.Equal(got, val) {
					errs <- fmt.Errorf("GetBytes mismatch: err=%v", err)
					return
				}
				if i%7 == 0 {
					e, err := c.Get(id)
					if err != nil {
						errs <- err
						return
					}
					if _, err := os.ReadFile(c.OutputFile(e.OutputID)); err != nil {
						errs <- fmt.Errorf("OutputFile read: %w", err)
						return
					}
				}
				if i == iters/2 && worker == 0 {
					_ = c.Trim()
				}
			}
		}(w)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}
}

func TestPutBytesAsyncAndBids(t *testing.T) {
	skipIfLockUnsupported(t)

	dir := t.TempDir()
	c, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}

	const n = 40
	ids := make([]ActionID, n)
	outs := make([]OutputID, n)
	payloads := make([][]byte, n)
	for i := range n {
		ids[i][0] = byte(i * 17)
		ids[i][1] = byte(i)
		payloads[i] = bytes.Repeat([]byte(fmt.Sprintf("pkg%d-sym-", i)), 120+i*10)
		out, sz, err := PutBytesAsync(c, ids[i], payloads[i], true, fmt.Sprintf("bid-%d/x/y", i))
		if err != nil {
			t.Fatalf("PutBytesAsync(%d): %v", i, err)
		}
		if sz != int64(len(payloads[i])) {
			t.Fatalf("PutBytesAsync(%d) size = %d, want %d", i, sz, len(payloads[i]))
		}
		outs[i] = out
	}

	// Reading an async entry before Close must flush and return exact bytes.
	got0, _, err := GetBytes(c, ids[0])
	if err != nil || !bytes.Equal(got0, payloads[0]) {
		t.Fatalf("GetBytes(ids[0]) before Close = err=%v len=%d/%d", err, len(got0), len(payloads[0]))
	}
	if err := c.Close(); err != nil {
		t.Fatal(err)
	}

	// Reopen cache in a fresh DiskCache and verify all entries and bids persisted.
	c2, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer c2.Close()

	for i := range n {
		got, _, err := GetBytes(c2, ids[i])
		if err != nil || !bytes.Equal(got, payloads[i]) {
			t.Fatalf("GetBytes(%d) after reopen failed: err=%v", i, err)
		}
		bid, ok := c2.GetBuildID(outs[i])
		wantBid := fmt.Sprintf("bid-%d/x/y", i)
		if !ok || bid != wantBid {
			t.Fatalf("GetBuildID(%d) = (%q, %v), want (%q, true)", i, bid, ok, wantBid)
		}
	}
}

func TestPackShardExceedsPerEntryMaxPackSize(t *testing.T) {
	skipIfLockUnsupported(t)

	dir := t.TempDir()
	c, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()

	// Set a small per-entry pack limit (16 KiB) and write 64 entries of 8 KiB each
	// (~512 KiB uncompressed, >> 16 KiB per-entry limit). Every entry must stay
	// packed in shard pack files rather than spilling loose -d files.
	c.maxPackLimit = 16 << 10

	const n = 64
	ids := make([]ActionID, n)
	payloads := make([][]byte, n)
	for i := range n {
		ids[i][0] = byte(i % 4)
		ids[i][1] = byte(i)
		var buf bytes.Buffer
		for j := 0; buf.Len() < 8<<10; j++ {
			fmt.Fprintf(&buf, "entry-%02d-item-%04d-%x\n", i, j, (i+1)*(j+17)*2654435761)
		}
		payloads[i] = buf.Bytes()[:8<<10]
		if _, _, err := PutBytesAsync(c, ids[i], payloads[i], true, ""); err != nil {
			t.Fatalf("PutBytesAsync(%d): %v", i, err)
		}
	}
	if err := c.Flush(); err != nil {
		t.Fatal(err)
	}

	// Verify zero loose -d files exist in the cache directory.
	var looseCount int
	for shard := range numShards {
		entries, err := os.ReadDir(filepath.Join(dir, fmt.Sprintf("%02x", shard)))
		if err != nil {
			continue
		}
		for _, de := range entries {
			if strings.HasSuffix(de.Name(), "-d") {
				looseCount++
			}
		}
	}
	if looseCount != 0 {
		t.Fatalf("found %d loose -d files; expected 0 when entries are below per-entry maxPackSize", looseCount)
	}

	// Verify all entries hit via GetFileOrPack (packed) and GetBytes.
	for i := range n {
		_, _, hasPack, _, err := GetFileOrPack(c, ids[i])
		if err != nil || !hasPack {
			t.Fatalf("GetFileOrPack(%d) = hasPack=%v err=%v, want true, nil", i, hasPack, err)
		}
		got, _, err := GetBytes(c, ids[i])
		if err != nil || !bytes.Equal(got, payloads[i]) {
			t.Fatalf("GetBytes(%d) mismatch: err=%v len=%d/%d", i, err, len(got), len(payloads[i]))
		}
	}
}

func TestPackTrimCompactionPreservesLiveEntries(t *testing.T) {
	skipIfLockUnsupported(t)

	dir := t.TempDir()
	c, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()

	baseTime := time.Unix(1700000000, 0)
	now := baseTime
	c.now = func() time.Time { return now }

	const nOld = 16
	const nNew = 16
	oldIDs := make([]ActionID, nOld)
	newIDs := make([]ActionID, nNew)
	newPayloads := make([][]byte, nNew)

	for i := range nOld {
		oldIDs[i][0] = byte(i % 4)
		oldIDs[i][1] = 1
		oldIDs[i][2] = byte(i)
		p := bytes.Repeat([]byte(fmt.Sprintf("old-payload-%02d-", i)), 200)
		if err := PutBytes(c, oldIDs[i], p); err != nil {
			t.Fatal(err)
		}
	}

	// Advance clock past trimLimit so old entries expire, then write new entries.
	now = baseTime.Add(trimLimit + 48*time.Hour)
	for i := range nNew {
		newIDs[i][0] = byte(i % 4)
		newIDs[i][1] = 2
		newIDs[i][2] = byte(i)
		newPayloads[i] = bytes.Repeat([]byte(fmt.Sprintf("new-payload-%02d-", i)), 200)
		if err := PutBytes(c, newIDs[i], newPayloads[i]); err != nil {
			t.Fatal(err)
		}
	}

	// Ensure Trim runs immediately by removing trim.txt if present.
	_ = os.Remove(filepath.Join(dir, "trim.txt"))
	if err := c.Trim(); err != nil {
		t.Fatalf("Trim: %v", err)
	}

	for i := range nOld {
		if _, err := c.Get(oldIDs[i]); err == nil {
			t.Fatalf("expired entry %d still present after Trim", i)
		}
	}
	for i := range nNew {
		got, _, err := GetBytes(c, newIDs[i])
		if err != nil || !bytes.Equal(got, newPayloads[i]) {
			t.Fatalf("live entry %d corrupted/lost after Trim: err=%v", i, err)
		}
	}
}

func TestBidsCorruptRecovery(t *testing.T) {
	skipIfLockUnsupported(t)

	dir := t.TempDir()
	c, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	id := ActionID(dummyID(77))
	out, _, err := PutBytesAsync(c, id, []byte("hello-bids-recovery"), true, "bid-77/a/b")
	if err != nil {
		t.Fatal(err)
	}
	if err := c.Close(); err != nil {
		t.Fatal(err)
	}

	// Corrupt bids file with truncated/invalid data.
	bidsPath := filepath.Join(dir, "bids")
	if err := os.WriteFile(bidsPath, []byte("BIDS2\n\xff\xff\xff\xfftruncated"), 0o666); err != nil {
		t.Fatal(err)
	}

	c2, err := Open(dir)
	if err != nil {
		t.Fatalf("Open with corrupt bids failed: %v", err)
	}
	defer c2.Close()

	// Cache entry itself must remain readable, and GetBuildID should cleanly miss.
	if _, ok := c2.GetBuildID(out); ok {
		t.Fatal("expected GetBuildID miss after bids corruption")
	}
	got, _, err := GetBytes(c2, id)
	if err != nil || string(got) != "hello-bids-recovery" {
		t.Fatalf("GetBytes after bids corruption = %q, %v", got, err)
	}
}

func TestPackCrossInstanceLockOrder(t *testing.T) {
	skipIfLockUnsupported(t)

	dir := t.TempDir()
	const instances = 6
	const iters = 40

	caches := make([]*DiskCache, instances)
	for i := range caches {
		c, err := Open(dir)
		if err != nil {
			t.Fatal(err)
		}
		caches[i] = c
		defer c.Close()
	}

	// Seed an initial entry in shard 0 and advance half of the instances' clocks
	// past mtimeInterval so GetBytes/GetFileOrPack triggers touchPackTime.
	seedID := ActionID(dummyID(0))
	seedPayload := bytes.Repeat([]byte("seed-pack-entry-"), 32)
	if err := PutBytes(caches[0], seedID, seedPayload); err != nil {
		t.Fatal(err)
	}
	for i := range caches {
		if i%2 == 1 {
			now := time.Now().Add(2 * time.Hour)
			caches[i].now = func() time.Time { return now }
		}
	}

	var wg sync.WaitGroup
	errs := make(chan error, instances*iters)
	for w := range instances {
		wg.Add(1)
		go func(worker int) {
			defer wg.Done()
			c := caches[worker]
			for i := range iters {
				var id ActionID
				id[0] = 0 // force all operations onto shard 0 pack/pidx
				binary.LittleEndian.PutUint32(id[4:], uint32(worker*1000+i))
				val := bytes.Repeat([]byte{byte('a' + (worker+i)%26)}, 128+(i*17)%512)
				if i%3 == 0 {
					if _, _, err := PutBytesAsync(c, id, val, false, ""); err != nil {
						errs <- fmt.Errorf("PutBytesAsync: %w", err)
						return
					}
					if err := c.Flush(); err != nil {
						errs <- fmt.Errorf("Flush: %w", err)
						return
					}
				} else {
					if err := PutBytes(c, id, val); err != nil {
						errs <- fmt.Errorf("PutBytes: %w", err)
						return
					}
				}
				if _, _, err := GetBytes(c, seedID); err != nil {
					errs <- fmt.Errorf("GetBytes(seedID): %w", err)
					return
				}
				if i%4 == 0 {
					if e, err := c.Get(id); err == nil {
						if _, err := os.ReadFile(c.OutputFile(e.OutputID)); err != nil {
							errs <- fmt.Errorf("OutputFile: %w", err)
							return
						}
					}
				}
				if i%10 == 0 && worker == 0 {
					_ = c.Trim()
				}
			}
		}(w)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}
}

func TestPutBytesAsyncConcurrentFlush(t *testing.T) {
	skipIfLockUnsupported(t)

	dir := t.TempDir()
	c, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()

	const workers = 8
	const iters = 30
	payload := bytes.Repeat([]byte("concurrent-async-flush-payload-"), 16)

	var wg sync.WaitGroup
	errs := make(chan error, workers*iters)
	for w := range workers {
		wg.Add(1)
		go func(worker int) {
			defer wg.Done()
			for i := range iters {
				var id ActionID
				id[0] = byte((worker*iters + i) % 8)
				id[1] = byte(worker)
				id[2] = byte(i)
				data := append(bytes.Clone(payload), byte(worker), byte(i))
				if _, _, err := PutBytesAsync(c, id, data, true, fmt.Sprintf("bid-%d-%d", worker, i)); err != nil {
					errs <- fmt.Errorf("PutBytesAsync: %w", err)
					return
				}
				if i%2 == 0 {
					if err := c.Flush(); err != nil {
						errs <- fmt.Errorf("Flush: %w", err)
						return
					}
				}
				if i%5 == 0 {
					if got, _, err := GetBytes(c, id); err != nil || !bytes.Equal(got, data) {
						errs <- fmt.Errorf("GetBytes(%d,%d): err=%v len=%d/%d", worker, i, err, len(got), len(data))
						return
					}
				}
			}
		}(w)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}
}

func TestPutBytesAsyncThresholdFlush(t *testing.T) {
	skipIfLockUnsupported(t)

	dir := t.TempDir()
	c, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()

	// Exceed asyncMaxPendingBytes (48 MiB) across concurrent writers to force
	// threshold-triggered Flush calls inside putBytesAsync.
	const workers = 6
	const perWorker = 10
	chunk := bytes.Repeat([]byte("threshold-flush-block-0123456789"), 32<<10) // 1 MiB

	var wg sync.WaitGroup
	errs := make(chan error, workers*perWorker)
	for w := range workers {
		wg.Add(1)
		go func(worker int) {
			defer wg.Done()
			for i := range perWorker {
				var id ActionID
				id[0] = byte((worker*perWorker + i) % 8)
				id[1] = byte(worker)
				id[2] = byte(i)
				data := make([]byte, len(chunk))
				copy(data, chunk)
				data[0] = byte(worker)
				data[1] = byte(i)
				if _, _, err := PutBytesAsync(c, id, data, true, ""); err != nil {
					errs <- fmt.Errorf("PutBytesAsync: %w", err)
					return
				}
			}
		}(w)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}
	if err := c.Flush(); err != nil {
		t.Fatal(err)
	}
}

func TestOutputFileFlushesPendingAsync(t *testing.T) {
	skipIfLockUnsupported(t)

	dir := t.TempDir()
	c, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()

	id := ActionID{1, 2, 3, 4}
	payload := bytes.Repeat([]byte("pending-output-file-check-"), 128)
	out, size, err := PutBytesAsync(c, id, payload, false, "")
	if err != nil {
		t.Fatalf("PutBytesAsync: %v", err)
	}
	if size != int64(len(payload)) {
		t.Fatalf("size = %d, want %d", size, len(payload))
	}

	path := c.OutputFile(out)
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("ReadFile(%q) after OutputFile: %v", path, err)
	}
	if !bytes.Equal(got, payload) {
		t.Fatalf("OutputFile payload mismatch: len=%d, want %d", len(got), len(payload))
	}
}

func TestDecodePackOverflowBounds(t *testing.T) {
	// 1. pidx slot whose packOff wraps uint64 when adding packHeaderSize + storedSize.
	var sl [pidxSlotSize]byte
	binary.LittleEndian.PutUint64(sl[32:40], ^uint64(0)-packHeaderSize+1)
	binary.LittleEndian.PutUint32(sl[40:44], 0)
	binary.LittleEndian.PutUint32(sl[44:48], 0)
	binary.LittleEndian.PutUint64(sl[48:56], 1)
	binary.LittleEndian.PutUint32(sl[56:60], pidxFlagOcc)
	binary.LittleEndian.PutUint32(sl[60:64], crc32.ChecksumIEEE(sl[0:60]))
	if _, _, _, _, _, _, ok := decodePidxSlot(sl[:]); ok {
		t.Fatal("decodePidxSlot unexpectedly accepted wrapping packOff")
	}

	// 2. pidx slot with oversized high-bit storedSize/rawSize.
	binary.LittleEndian.PutUint64(sl[32:40], packFileHeaderSize)
	binary.LittleEndian.PutUint32(sl[40:44], 0x80000001)
	binary.LittleEndian.PutUint32(sl[44:48], 0x80000001)
	binary.LittleEndian.PutUint32(sl[60:64], crc32.ChecksumIEEE(sl[0:60]))
	if _, _, _, _, _, _, ok := decodePidxSlot(sl[:]); ok {
		t.Fatal("decodePidxSlot unexpectedly accepted oversized storedSize/rawSize")
	}

	// 3. pack entry header with high-bit storedSize/rawSize.
	var eh [packHeaderSize]byte
	copy(eh[0:4], packMagic)
	binary.LittleEndian.PutUint32(eh[36:40], 0x80000001)
	binary.LittleEndian.PutUint64(eh[40:48], 1)
	binary.LittleEndian.PutUint32(eh[52:56], 0x80000001)
	if _, _, _, _, _, _, ok := decodePackEntryHeader(eh[:]); ok {
		t.Fatal("decodePackEntryHeader unexpectedly accepted high-bit storedSize/rawSize")
	}
}
