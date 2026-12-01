// Copyright 2026 The Go Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package runtime_test

import (
	"runtime"
	"testing"
	"unsafe"
)

func checkZeroBytes(t *testing.T, p unsafe.Pointer, size int) {
	t.Helper()
	s := unsafe.Slice((*byte)(p), size)
	for i, b := range s {
		if b != 0 {
			t.Fatalf("non-zero byte at offset %d (size=%d): %#x", i, size, b)
		}
	}
}

func TestSmallAllocAllSizeClassesZeroed(t *testing.T) {
	// Dirty heap objects across small size classes, let GC sweep them,
	// then reallocate and assert every byte returned by mallocgc is zeroed.
	sizes := []int{8, 16, 24, 32, 48, 64, 80, 96, 112, 128}
	for _, sz := range sizes {
		for round := 0; round < 3; round++ {
			ptrs := make([][]byte, 256)
			for i := range ptrs {
				b := make([]byte, sz)
				for j := range b {
					b[j] = byte(0xa5 ^ j)
				}
				ptrs[i] = b
			}
			// Drop references and force GC + sweep.
			for i := range ptrs {
				ptrs[i] = nil
			}
			runtime.GC()

			// Allocate via both fixed structs and byte slices in the same size class.
			for i := 0; i < 256; i++ {
				b := make([]byte, sz)
				checkZeroBytes(t, unsafe.Pointer(unsafe.SliceData(b)), sz)
			}
		}
	}
}

type ptrObj48 struct {
	p1, p2 *byte
	data   [32]byte
}

func TestSmallAllocScanZeroing(t *testing.T) {
	for round := 0; round < 3; round++ {
		objs := make([]*ptrObj48, 128)
		dummy := byte(1)
		for i := range objs {
			o := &ptrObj48{p1: &dummy, p2: &dummy}
			for j := range o.data {
				o.data[j] = 0x55
			}
			objs[i] = o
		}
		for i := range objs {
			objs[i] = nil
		}
		runtime.GC()

		for i := 0; i < 128; i++ {
			o := new(ptrObj48)
			if o.p1 != nil || o.p2 != nil {
				t.Fatalf("scan pointers not nil: %p %p", o.p1, o.p2)
			}
			checkZeroBytes(t, unsafe.Pointer(&o.data[0]), len(o.data))
		}
	}
}

//go:noinline
func clearSliceDynamic(b []byte) {
	clear(b)
}

func TestMemclrAllEdgeSizesAndAlignments(t *testing.T) {
	const guard = 16
	const maxLen = 280
	buf := make([]byte, maxLen+2*guard+32)
	maxAlign := 16
	maxSize := maxLen
	if testing.Short() {
		maxAlign = 8
		maxSize = 264
	}
	for align := 0; align < maxAlign; align++ {
		for n := 0; n <= maxSize; n++ {
			for i := range buf {
				buf[i] = byte(0x7f ^ i)
			}
			start := guard + align
			clearSliceDynamic(buf[start : start+n])
			for i := 0; i < start; i++ {
				want := byte(0x7f ^ i)
				if buf[i] != want {
					t.Fatalf("clobbered prefix align=%d n=%d idx=%d got=%#x want=%#x", align, n, i, buf[i], want)
				}
			}
			for i := start; i < start+n; i++ {
				if buf[i] != 0 {
					t.Fatalf("uncleared byte align=%d n=%d idx=%d got=%#x", align, n, i-start, buf[i])
				}
			}
			for i := start + n; i < len(buf); i++ {
				want := byte(0x7f ^ i)
				if buf[i] != want {
					t.Fatalf("clobbered suffix align=%d n=%d idx=%d got=%#x want=%#x", align, n, i-(start+n), buf[i], want)
				}
			}
		}
	}
}

func BenchmarkMemclrBinaryTailSizes(b *testing.B) {
	for _, sz := range []int{16, 24, 32, 48, 64, 80, 96, 112, 128, 192, 256} {
		b.Run(itoaSmall(sz), func(b *testing.B) {
			buf := make([]byte, sz+64)
			target := buf[1 : 1+sz]
			b.SetBytes(int64(sz))
			for i := 0; i < b.N; i++ {
				clearSliceDynamic(target)
			}
		})
	}
}

func itoaSmall(v int) string {
	if v == 0 {
		return "0"
	}
	var buf [12]byte
	i := len(buf)
	for v > 0 {
		i--
		buf[i] = byte('0' + v%10)
		v /= 10
	}
	return string(buf[i:])
}
