// Copyright 2025 The Go Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

//go:build amd64

package scan_test

import (
	"internal/runtime/gc"
	"internal/runtime/gc/scan"
	"testing"
	"unsafe"
)

func TestScanSpanPackedAVX512(t *testing.T) {
	if !scan.CanAVX512() {
		t.Skip("no AVX512")
	}
	testScanSpanPacked(t, scan.ScanSpanPackedAVX512)
}

func TestScanSpanPackedAVX2(t *testing.T) {
	if !scan.CanAVX2() {
		t.Skip("no AVX2")
	}
	testScanSpanPacked(t, scan.ScanSpanPackedAVX2)
}

// TestScanSpanPackedAVX2FullTail verifies that ScanSpanPackedAVX2 matches
// ScanSpanPackedGo when the entire 8 KiB page is dense with non-nil pointers
// (triggering the DX > 1020 tail store path) and never writes past buf[1023].
func TestScanSpanPackedAVX2FullTail(t *testing.T) {
	if !scan.CanAVX2() {
		t.Skip("no AVX2")
	}
	var mem [gc.PageWords]uintptr
	for i := range mem {
		mem[i] = uintptr(0x100000 + i*8)
	}
	var allOnesPtr gc.PtrMask
	for i := range allOnesPtr {
		allOnesPtr[i] = ^uintptr(0)
	}
	var allOnesObj gc.ObjMask
	for i := range allOnesObj {
		allOnesObj[i] = ^uintptr(0)
	}
	const canary = uintptr(0xdeadbeefcafebabe)
	// Verify parity with ScanSpanPackedGo at 1023 non-nil words (triggers DX > 1020 tail store)
	// and verify exact 1024-word non-overrunning tail store directly on ScanSpanPackedAVX2.
	for _, sc := range []uintptr{1, 2, 3, 4, 5, 6, 10, 18, 26} {
		var gotBuf, wantBuf [gc.PageWords + 4]uintptr
		for i := gc.PageWords; i < len(gotBuf); i++ {
			gotBuf[i] = canary
			wantBuf[i] = canary
		}
		size := uintptr(gc.SizeClassToSize[sc])
		maxObjs := gc.PageSize / size
		var objMask gc.ObjMask
		for idx := uintptr(0); idx < maxObjs; idx++ {
			objMask[idx/(8*unsafe.Sizeof(uintptr(0)))] |= 1 << (idx % (8 * unsafe.Sizeof(uintptr(0))))
		}
		// Leave the last word clear so ScanSpanPackedGo's speculative addIf check (b.n < PageWords) passes,
		// while still exercising DX = 1021, 1022, 1023 in the AVX2 tail_store path.
		ptrMask1023 := allOnesPtr
		ptrMask1023[len(ptrMask1023)-1] &^= 1 << (8*unsafe.Sizeof(uintptr(0)) - 1)

		gotN := scan.ScanSpanPackedAVX2(unsafe.Pointer(&mem[0]), &gotBuf[0], &objMask, sc, &ptrMask1023)
		wantN := scan.ScanSpanPackedGo(unsafe.Pointer(&mem[0]), &wantBuf[0], &objMask, sc, &ptrMask1023)
		if gotN != wantN {
			t.Fatalf("sc=%d (size=%d): got count %d, want %d", sc, size, gotN, wantN)
		}
		for i := int32(0); i < gotN; i++ {
			if gotBuf[i] != wantBuf[i] {
				t.Fatalf("sc=%d (size=%d): buf[%d] = %#x, want %#x", sc, size, i, gotBuf[i], wantBuf[i])
			}
		}
		for i := gc.PageWords; i < len(gotBuf); i++ {
			if gotBuf[i] != canary {
				t.Fatalf("sc=%d (size=%d): buffer overrun at buf[%d] = %#x", sc, size, i, gotBuf[i])
			}
		}

		// Also verify full 1024-word output on ScanSpanPackedAVX2 never overruns buf[1024..].
		if maxObjs*size == gc.PageSize {
			gotFull := scan.ScanSpanPackedAVX2(unsafe.Pointer(&mem[0]), &gotBuf[0], &objMask, sc, &allOnesPtr)
			if gotFull != gc.PageWords {
				t.Fatalf("sc=%d full: got count %d, want %d", sc, gotFull, gc.PageWords)
			}
			for i := 0; i < gc.PageWords; i++ {
				if gotBuf[i] != mem[i] {
					t.Fatalf("sc=%d full: buf[%d] = %#x, want %#x", sc, i, gotBuf[i], mem[i])
				}
			}
			for i := gc.PageWords; i < len(gotBuf); i++ {
				if gotBuf[i] != canary {
					t.Fatalf("sc=%d full: buffer overrun at buf[%d] = %#x", sc, i, gotBuf[i])
				}
			}
		}
	}
}
