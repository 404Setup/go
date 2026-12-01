// Copyright 2026 The Go Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package test

import (
	"internal/testenv"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestO3DeepOpt(t *testing.T) {
	testenv.MustHaveGoBuild(t)
	dir := t.TempDir()
	src := filepath.Join(dir, "main.go")
	if err := os.WriteFile(src, []byte(o3DeepOptSource), 0o666); err != nil {
		t.Fatal(err)
	}

	configs := []struct {
		name    string
		gcflags string
		deepTCO bool
		godebug string
	}{
		{"default", "", false, ""},
		{"o2", "-o2 -d=ssa/check/on", true, ""},
		{"o3", "-o3 -d=ssa/check/on", true, ""},
		{"o3-fmth", "-o3 -fmth -d=ssa/check/on", true, ""},
	}
	if runtime.GOARCH == "amd64" {
		configs = append(configs, struct {
			name    string
			gcflags string
			deepTCO bool
			godebug string
		}{"o3-fmth-noavx2", "-o3 -fmth -d=ssa/check/on", true, "cpu.avx2=off"})
	}

	built := make(map[string]string)
	for _, cfg := range configs {
		t.Run(cfg.name, func(t *testing.T) {
			binPath, ok := built[cfg.gcflags]
			if !ok {
				binPath = filepath.Join(dir, cfg.name+".exe")
				args := []string{"build"}
				if cfg.gcflags != "" {
					args = append(args, "-gcflags="+cfg.gcflags)
				}
				args = append(args, "-o", binPath, src)
				out, err := testenv.Command(t, testenv.GoToolPath(t), args...).CombinedOutput()
				if err != nil {
					t.Fatalf("build (%s) failed: %v\n%s", cfg.gcflags, err, out)
				}
				built[cfg.gcflags] = binPath
			}

			cmd := testenv.Command(t, binPath)
			var env []string
			if cfg.deepTCO {
				env = append(env, "DEEP_TCO=1")
			}
			if strings.Contains(cfg.gcflags, "-fmth") {
				env = append(env, "FMTH_MODE=1")
			}
			if len(env) > 0 || cfg.godebug != "" {
				baseEnv := cmd.Environ()
				if cfg.godebug != "" {
					baseEnv = append(baseEnv, "GODEBUG="+cfg.godebug)
				}
				baseEnv = append(baseEnv, env...)
				cmd.Env = baseEnv
			}
			out, err := cmd.CombinedOutput()
			if err != nil || string(out) != "ok\n" {
				t.Fatalf("execution failed (%s): %v\n%s", cfg.name, err, out)
			}
		})
	}

	crossSrc := filepath.Join(dir, "cross.go")
	if err := os.WriteFile(crossSrc, []byte(o3DeepOptCrossSource), 0o666); err != nil {
		t.Fatal(err)
	}
	for _, arch := range []string{"386", "arm64"} {
		for _, flag := range []string{"-o3", "-fmth"} {
			name := "cross/" + arch + "/" + flag
			t.Run(name, func(t *testing.T) {
				args := []string{"tool", "compile", "-o3", "-d=ssa/check/on", "-o", filepath.Join(dir, arch+".o")}
				if flag == "-fmth" {
					args = append(args[:3], "-fmth", args[3], args[4], args[5], crossSrc)
				} else {
					args = append(args, crossSrc)
				}
				cmd := testenv.Command(t, testenv.GoToolPath(t), args...)
				cmd.Env = append(cmd.Environ(), "GOARCH="+arch)
				if out, err := cmd.CombinedOutput(); err != nil {
					t.Fatalf("cross compile (%s) failed: %v\n%s", name, err, out)
				}
			})
		}
	}
}

const o3DeepOptSource = `package main

import (
	"fmt"
	"math"
	"os"
	"runtime/debug"
)

// ==================== 1. Self Tail-Call Optimization ====================

//go:noinline
func tailSum(n int, acc int64) int64 {
	if n <= 0 {
		return acc
	}
	return tailSum(n-1, acc+int64(n))
}

//go:noinline
func tailSwap(n int, a, b int) (int, int) {
	if n <= 0 {
		return a, b
	}
	return tailSwap(n-1, b+1, a+2)
}

//go:noinline
func tailNamedZeroing(n, x int) (res int) {
	if n == 1 {
		return
	}
	res = 12345
	if n <= 0 {
		return x + 7
	}
	res = 77777
	return tailNamedZeroing(n-1, x+3)
}

//go:noinline
func tailVoid(n int, cnt *int) {
	if n <= 0 {
		return
	}
	*cnt++
	tailVoid(n-1, cnt)
}

//go:noinline
func tailBlank(_ int, side *int, n int) int {
	if n <= 0 {
		return *side
	}
	*side += n
	return tailBlank(func() int { *side += 100; return n }(), side, n-1)
}

// TCO safety rejections: must NOT rewrite into loop jumps.

//go:noinline
func nonTailDefer(n int, log *[]int) int {
	defer func() {
		*log = append(*log, n)
	}()
	if n <= 0 {
		return 1
	}
	return nonTailDefer(n-1, log)
}

//go:noinline
func nonTailAddrTaken(n int, prev *int) bool {
	local := n
	if prev != nil && &local == prev {
		return false
	}
	if n <= 0 {
		return true
	}
	return nonTailAddrTaken(n-1, &local)
}

//go:noinline
func nonTailHeapEscape(n int, out []*int) {
	x := n
	out[n] = &x
	if n <= 0 {
		return
	}
	nonTailHeapEscape(n-1, out)
}

//go:noinline
func nonTailClosure(n int, fns []func() int) int {
	v := n * 10
	fns[n] = func() int { return v }
	if n <= 0 {
		return fns[0]()
	}
	return nonTailClosure(n-1, fns)
}

func testSelfTCO(deep bool) {
	if got, want := tailSum(100, 0), int64(5050); got != want {
		panic(fmt.Sprintf("tailSum(100) = %d, want %d", got, want))
	}
	a, b := tailSwap(7, 10, 20)
	// Verify against iterative reference:
	ra, rb := 10, 20
	for i := 7; i > 0; i-- {
		ra, rb = rb+1, ra+2
	}
	if a != ra || b != rb {
		panic(fmt.Sprintf("tailSwap = (%d,%d), want (%d,%d)", a, b, ra, rb))
	}
	if got := tailNamedZeroing(0, 10); got != 17 {
		panic(fmt.Sprintf("tailNamedZeroing(0,10) = %d, want 17", got))
	}
	if got := tailNamedZeroing(5, 10); got != 0 {
		panic(fmt.Sprintf("tailNamedZeroing(5,10) = %d, want 0 (stale PPARAMOUT leak)", got))
	}
	cnt := 0
	tailVoid(25, &cnt)
	if cnt != 25 {
		panic(fmt.Sprintf("tailVoid = %d, want 25", cnt))
	}
	side := 0
	if got := tailBlank(0, &side, 3); got != 306 {
		// n=3: side+=3 -> blank runs side+=100 (103), n=2: side+=2 (105) -> +100 (205), n=1: +1 (206) -> +100 (306), n=0: returns 306
		panic(fmt.Sprintf("tailBlank = %d, want 306", got))
	}

	// Defer ordering must remain LIFO (0, 1, 2, 3)
	var dlog []int
	nonTailDefer(3, &dlog)
	if len(dlog) != 4 || dlog[0] != 0 || dlog[1] != 1 || dlog[2] != 2 || dlog[3] != 3 {
		panic(fmt.Sprintf("nonTailDefer order corrupted: %v", dlog))
	}
	if !nonTailAddrTaken(5, nil) {
		panic("nonTailAddrTaken shared frame address across recursion")
	}
	ptrs := make([]*int, 6)
	nonTailHeapEscape(5, ptrs)
	for i := 0; i <= 5; i++ {
		if *ptrs[i] != i {
			panic(fmt.Sprintf("nonTailHeapEscape[%d] = %d", i, *ptrs[i]))
		}
	}
	fns := make([]func() int, 6)
	nonTailClosure(5, fns)
	for i := 0; i <= 5; i++ {
		if fns[i]() != i*10 {
			panic(fmt.Sprintf("nonTailClosure[%d] = %d", i, fns[i]()))
		}
	}

	if deep {
		old := debug.SetMaxStack(512 << 10)
		defer debug.SetMaxStack(old)
		const N = 2_000_000
		got := tailSum(N, 0)
		want := int64(N) * int64(N+1) / 2
		if got != want {
			panic(fmt.Sprintf("deep tailSum = %d, want %d", got, want))
		}
		vc := 0
		tailVoid(N, &vc)
		if vc != N {
			panic(fmt.Sprintf("deep tailVoid = %d, want %d", vc, N))
		}
	}
}

// ==================== 2. Loop Bounds Versioning ====================

//go:noinline
func sumRangeLog(a []int, log []int, n int) int {
	acc := 0
	for i := 0; i < n; i++ {
		log[i] = i*3 + 1
		acc += a[i]
	}
	return acc
}

//go:noinline
func sumShifted(a []int, n int) int {
	acc := 0
	for i := 0; i < n; i++ {
		acc += a[i+1]
	}
	return acc
}

//go:noinline
func sliceWindowSum(buf []byte, n int) int {
	acc := 0
	for i := 0; i < n; i++ {
		sub := buf[i : i+4]
		acc += int(sub[0]) + int(sub[3])
	}
	return acc
}

//go:noinline
func sumMultiExit(a []int, n, stopAt int) int {
	acc := 0
	for i := 0; i < n; i++ {
		if a[i] == stopAt {
			return acc + 1000
		}
		acc += a[i]
	}
	return acc
}

func recoverPanic(fn func()) (panicked bool, val any) {
	defer func() {
		if r := recover(); r != nil {
			panicked = true
			val = r
		}
	}()
	fn()
	return false, nil
}

func testLoopBoundsVersioning() {
	a := []int{10, 20, 30, 40, 50}
	log := make([]int, 10)
	if got := sumRangeLog(a, log, 5); got != 150 {
		panic(fmt.Sprintf("sumRangeLog(5) = %d", got))
	}
	for i := 0; i < 5; i++ {
		if log[i] != i*3+1 {
			panic("log mismatch")
		}
	}

	// Edge trip counts: n < 0, n == 0, n == math.MinInt must return 0 cleanly without overflow.
	if sumRangeLog(a, log, 0) != 0 || sumRangeLog(a, log, -5) != 0 || sumRangeLog(a, log, math.MinInt) != 0 {
		panic("negative/zero n modified result")
	}

	// Partial OOB: a has len 5, n = 8, log has len 10 -> must write log[0..4], NOT log[5..9], and panic at i=5.
	for i := range log {
		log[i] = -1
	}
	okPanic, _ := recoverPanic(func() {
		sumRangeLog(a, log, 8)
	})
	if !okPanic {
		panic("expected OOB panic on sumRangeLog(len=5, n=8)")
	}
	for i := 0; i < 5; i++ {
		if log[i] != i*3+1 {
			panic(fmt.Sprintf("pre-panic log[%d] = %d, want %d", i, log[i], i*3+1))
		}
	}
	if log[5] != 16 {
		// Wait: log[5] is assigned BEFORE a[5] is indexed!
		panic(fmt.Sprintf("side-effect before panic missing at log[5]: got %d", log[5]))
	}
	for i := 6; i < 10; i++ {
		if log[i] != -1 {
			panic(fmt.Sprintf("post-panic write at log[%d] = %d", i, log[i]))
		}
	}

	// Shifted i+1: valid when len(a) == n+1, panics when len(a) == n.
	if got := sumShifted([]int{1, 2, 3, 4}, 3); got != 9 {
		panic(fmt.Sprintf("sumShifted valid = %d", got))
	}
	okPanic, _ = recoverPanic(func() {
		sumShifted([]int{1, 2, 3}, 3)
	})
	if !okPanic {
		panic("expected panic on sumShifted(len=3, n=3)")
	}

	// Slice bounds: valid vs OOB.
	wbuf := []byte{1, 2, 3, 4, 5, 6}
	if got := sliceWindowSum(wbuf, 3); got != (1+4)+(2+5)+(3+6) {
		panic(fmt.Sprintf("sliceWindowSum = %d", got))
	}
	okPanic, _ = recoverPanic(func() {
		sliceWindowSum(wbuf, 4)
	})
	if !okPanic {
		panic("expected panic on sliceWindowSum OOB")
	}

	// Multi-exit early break vs OOB.
	if got := sumMultiExit([]int{1, 2, 99, 4}, 10, 99); got != 1003 {
		panic(fmt.Sprintf("sumMultiExit early return = %d", got))
	}
	okPanic, _ = recoverPanic(func() {
		sumMultiExit([]int{1, 2, 3}, 5, 99)
	})
	if !okPanic {
		panic("expected panic on sumMultiExit OOB")
	}
}

// ==================== 3. AVX2 Vectorization & Dynamic Unrolling ====================

//go:noinline
func dotFloat64(a, b []float64) float64 {
	var sum float64
	for i := 0; i < len(a); i++ {
		sum += a[i] * b[i]
	}
	return sum
}

//go:noinline
func dotFloat32(a, b []float32) float32 {
	var sum float32
	for i := 0; i < len(a); i++ {
		sum += a[i] * b[i]
	}
	return sum
}

//go:noinline
func dotInt32(a, b []int32) int32 {
	var sum int32
	for i := 0; i < len(a); i++ {
		sum += a[i] * b[i]
	}
	return sum
}

//go:noinline
func sumInt64(a []int64) int64 {
	var sum int64
	for i := 0; i < len(a); i++ {
		sum += a[i]
	}
	return sum
}

//go:noinline
func vecAddFloat64(dst, a, b []float64) {
	for i := 0; i < len(dst); i++ {
		dst[i] = a[i] + b[i]
	}
}

//go:noinline
func vecCopyAddFloat64(dst, src []float64, k float64) {
	for i := 0; i < len(dst); i++ {
		dst[i] = src[i] + k
	}
}

//go:noinline
func vecAxpyFloat64(y, x []float64, alpha float64) {
	for i := 0; i < len(y); i++ {
		y[i] += alpha * x[i]
	}
}

//go:noinline
func vecXorBytes(dst, a, b []byte) {
	for i := 0; i < len(dst); i++ {
		dst[i] = a[i] ^ b[i]
	}
}

//go:noinline
func fillBytes(dst []byte, v byte) {
	for i := 0; i < len(dst); i++ {
		dst[i] = v
	}
}

//go:noinline
func clampInt64(dst, src []int64, lo, hi int64) {
	for i := 0; i < len(dst); i++ {
		v := src[i]
		if v < lo {
			v = lo
		}
		if v > hi {
			v = hi
		}
		dst[i] = v
	}
}

//go:noinline
func sumFloat64StrictCheck(a []float64) float64 {
	var sum float64
	for i := 0; i < len(a); i++ {
		sum += a[i]
	}
	return sum
}

func testVecAndUnroll(fmthMode bool) {
	lengths := []int{0, 1, 2, 3, 4, 7, 8, 15, 16, 17, 31, 32, 33, 64, 65, 129, 1025}
	for _, n := range lengths {
		af64 := make([]float64, n)
		bf64 := make([]float64, n)
		df64 := make([]float64, n)
		yf64 := make([]float64, n)
		af32 := make([]float32, n)
		bf32 := make([]float32, n)
		ai32 := make([]int32, n)
		bi32 := make([]int32, n)
		ai64 := make([]int64, n)
		clamped := make([]int64, n)
		ab := make([]byte, n)
		bb := make([]byte, n)
		db := make([]byte, n)

		var wantDot64 float64
		var wantDot32 float32
		var wantDotI32 int32
		var wantSumI64 int64
		for i := 0; i < n; i++ {
			af64[i] = float64((i%13)-6) * 0.5
			bf64[i] = float64((i%7)+1) * 0.25
			yf64[i] = float64(i % 5)
			wantDot64 += af64[i] * bf64[i]

			af32[i] = float32((i%11)-5) * 0.5
			bf32[i] = float32((i%5)+1) * 0.5
			wantDot32 += af32[i] * bf32[i]

			ai32[i] = int32(i*3 - 17)
			bi32[i] = int32((i % 9) - 4)
			wantDotI32 += ai32[i] * bi32[i]

			ai64[i] = int64((i%21)-10) * 10
			wantSumI64 += ai64[i]

			ab[i] = byte(i * 37)
			bb[i] = byte(i*13 + 7)
		}

		gotDot64 := dotFloat64(af64, bf64)
		if math.Abs(gotDot64-wantDot64) > 1e-9 {
			panic(fmt.Sprintf("n=%d dotFloat64=%v want %v", n, gotDot64, wantDot64))
		}
		gotDot32 := dotFloat32(af32, bf32)
		if math.Abs(float64(gotDot32-wantDot32)) > 1e-3 {
			panic(fmt.Sprintf("n=%d dotFloat32=%v want %v", n, gotDot32, wantDot32))
		}
		if got := dotInt32(ai32, bi32); got != wantDotI32 {
			panic(fmt.Sprintf("n=%d dotInt32=%d want %d", n, got, wantDotI32))
		}
		if got := sumInt64(ai64); got != wantSumI64 {
			panic(fmt.Sprintf("n=%d sumInt64=%d want %d", n, got, wantSumI64))
		}

		vecAddFloat64(df64, af64, bf64)
		for i := 0; i < n; i++ {
			if df64[i] != af64[i]+bf64[i] {
				panic(fmt.Sprintf("n=%d vecAddFloat64[%d]=%v want %v", n, i, df64[i], af64[i]+bf64[i]))
			}
		}

		origY := append([]float64(nil), yf64...)
		vecAxpyFloat64(yf64, af64, 2.5)
		for i := 0; i < n; i++ {
			want := origY[i] + 2.5*af64[i]
			if yf64[i] != want {
				panic(fmt.Sprintf("n=%d vecAxpy[%d]=%v want %v", n, i, yf64[i], want))
			}
		}

		vecXorBytes(db, ab, bb)
		for i := 0; i < n; i++ {
			if db[i] != (ab[i] ^ bb[i]) {
				panic(fmt.Sprintf("n=%d vecXorBytes[%d]", n, i))
			}
		}

		fillBytes(db, 0x5A)
		for i := 0; i < n; i++ {
			if db[i] != 0x5A {
				panic(fmt.Sprintf("n=%d fillBytes[%d]", n, i))
			}
		}

		clampInt64(clamped, ai64, -30, 40)
		for i := 0; i < n; i++ {
			w := ai64[i]
			if w < -30 {
				w = -30
			} else if w > 40 {
				w = 40
			}
			if clamped[i] != w {
				panic(fmt.Sprintf("n=%d clampInt64[%d]=%d want %d", n, i, clamped[i], w))
			}
		}
	}

	// Aliasing / overlap tests (must behave identically to sequential loop)
	for _, n := range []int{17, 65, 130} {
		// Forward overlap: dst = buf[1:n+1], src = buf[0:n]
		buf := make([]float64, n+1)
		ref := make([]float64, n+1)
		for i := range buf {
			buf[i] = float64(i + 1)
			ref[i] = float64(i + 1)
		}
		vecCopyAddFloat64(buf[1:n+1], buf[0:n], 10.0)
		for i := 0; i < n; i++ {
			ref[i+1] = ref[i] + 10.0
		}
		for i := range buf {
			if buf[i] != ref[i] {
				panic(fmt.Sprintf("forward overlap n=%d mismatch at %d: %v vs %v", n, i, buf[i], ref[i]))
			}
		}

		// Backward overlap: dst = buf[0:n], src = buf[1:n+1]
		for i := range buf {
			buf[i] = float64(i + 1)
			ref[i] = float64(i + 1)
		}
		vecCopyAddFloat64(buf[0:n], buf[1:n+1], 10.0)
		for i := 0; i < n; i++ {
			ref[i] = ref[i+1] + 10.0
		}
		for i := range buf {
			if buf[i] != ref[i] {
				panic(fmt.Sprintf("backward overlap n=%d mismatch at %d: %v vs %v", n, i, buf[i], ref[i]))
			}
		}

		// Exact overlap: dst == src
		for i := range buf {
			buf[i] = float64(i + 1)
			ref[i] = float64(i + 1)
		}
		vecCopyAddFloat64(buf[:n], buf[:n], 3.5)
		for i := 0; i < n; i++ {
			ref[i] = ref[i] + 3.5
		}
		for i := range buf {
			if buf[i] != ref[i] {
				panic(fmt.Sprintf("exact overlap n=%d mismatch at %d", n, i))
			}
		}
	}

	// Strict IEEE-754 left-to-right summation check when -fmth is disabled
	const M = float64(uint64(1) << 54)
	fpOrder := []float64{M, 1, 1, 1, 1, 1, 1, 1, 1, -M, 2, 3, 4, 5}
	gotFP := sumFloat64StrictCheck(fpOrder)
	// Strictly left-to-right: (((M+1)...)-M)+2+3+4+5 == 14
	if !fmthMode && math.Float64bits(gotFP) != math.Float64bits(14.0) {
		panic(fmt.Sprintf("strict IEEE-754 FP reduction violated without -fmth: got %v (bits %#x), want 14", gotFP, math.Float64bits(gotFP)))
	}
}

// ==================== 4. 2D/3D Matmul Loop Reordering & Tiling ====================

//go:noinline
func matmulIdiom1Val(a, b, c [64][64]float64) [64][64]float64 {
	for i := 0; i < 64; i++ {
		for j := 0; j < 64; j++ {
			for k := 0; k < 64; k++ {
				c[i][j] += a[i][k] * b[k][j]
			}
		}
	}
	return c
}

//go:noinline
func matmulIdiom1Ptr(c, a, b *[64][64]float64) {
	for i := 0; i < 64; i++ {
		for j := 0; j < 64; j++ {
			for k := 0; k < 64; k++ {
				c[i][j] += a[i][k] * b[k][j]
			}
		}
	}
}

//go:noinline
func matmulIdiom2PtrF32(c, a, b *[64][64]float32) {
	for i := 0; i < 64; i++ {
		for j := 0; j < 64; j++ {
			var sum float32
			for k := 0; k < 64; k++ {
				sum += a[i][k] * b[k][j]
			}
			c[i][j] = sum
		}
	}
}

//go:noinline
func matmulNonTileMultipleI32(c, a, b *[40][40]int32) {
	for i := 0; i < 40; i++ {
		for j := 0; j < 40; j++ {
			var sum int32
			for k := 0; k < 40; k++ {
				sum += a[i][k] * b[k][j]
			}
			c[i][j] = sum
		}
	}
}

func naiveMatmul64(c, a, b *[64][64]float64) {
	// Deliberately opaque outer condition / side var so reorderMatmul leaves it untouched as reference.
	limit := 64
	for i := 0; i < limit; i++ {
		for j := 0; j < limit; j++ {
			for k := 0; k < limit; k++ {
				c[i][j] += a[i][k] * b[k][j]
			}
		}
	}
}

func testMatmul() {
	var a, b, c0, cGot, cRef [64][64]float64
	for i := 0; i < 64; i++ {
		for j := 0; j < 64; j++ {
			a[i][j] = float64((i*7+j)%19-9) * 0.25
			b[i][j] = float64((i+j*5)%17-8) * 0.5
			c0[i][j] = float64(i^j) * 0.125
		}
	}

	cGot = matmulIdiom1Val(a, b, c0)
	cRef = c0
	naiveMatmul64(&cRef, &a, &b)
	if cGot != cRef {
		panic("matmulIdiom1Val differs from strict k-order reference")
	}

	cGot = c0
	matmulIdiom1Ptr(&cGot, &a, &b)
	if cGot != cRef {
		panic("matmulIdiom1Ptr differs from reference")
	}

	// Alias tests: c == a, c == b, a == b, all equal
	aCopy := a
	matmulIdiom1Ptr(&aCopy, &aCopy, &b)
	aNaive := a
	naiveMatmul64(&aNaive, &aNaive, &b)
	if aCopy != aNaive {
		panic("matmulIdiom1Ptr alias c==a mismatch")
	}

	bCopy := b
	matmulIdiom1Ptr(&bCopy, &a, &bCopy)
	bNaive := b
	naiveMatmul64(&bNaive, &a, &bNaive)
	if bCopy != bNaive {
		panic("matmulIdiom1Ptr alias c==b mismatch")
	}

	c1, c2 := c0, c0
	matmulIdiom1Ptr(&c1, &a, &a)
	naiveMatmul64(&c2, &a, &a)
	if c1 != c2 {
		panic("matmulIdiom1Ptr alias a==b mismatch")
	}

	// nil pointer check
	okPanic, _ := recoverPanic(func() {
		matmulIdiom1Ptr(nil, &a, &b)
	})
	if !okPanic {
		panic("expected nil pointer panic on matmulIdiom1Ptr")
	}

	// Idiom 2 float32 + non-tile-multiple 40x40 int32
	var a32, b32, c32 [64][64]float32
	for i := 0; i < 64; i++ {
		for j := 0; j < 64; j++ {
			a32[i][j] = float32((i+j)%13 - 6)
			b32[i][j] = float32((i*3+j)%11 - 5)
		}
	}
	matmulIdiom2PtrF32(&c32, &a32, &b32)
	for i := 0; i < 64; i++ {
		for j := 0; j < 64; j++ {
			var ref float32
			for k := 0; k < 64; k++ {
				ref += a32[i][k] * b32[k][j]
			}
			if c32[i][j] != ref {
				panic(fmt.Sprintf("matmulIdiom2PtrF32[%d][%d] = %v, want %v", i, j, c32[i][j], ref))
			}
		}
	}

	var ai40, bi40, ci40 [40][40]int32
	for i := 0; i < 40; i++ {
		for j := 0; j < 40; j++ {
			ai40[i][j] = int32(i*3 - j)
			bi40[i][j] = int32(j*2 - i + 1)
		}
	}
	matmulNonTileMultipleI32(&ci40, &ai40, &bi40)
	for i := 0; i < 40; i++ {
		for j := 0; j < 40; j++ {
			var ref int32
			for k := 0; k < 40; k++ {
				ref += ai40[i][k] * bi40[k][j]
			}
			if ci40[i][j] != ref {
				panic(fmt.Sprintf("matmul40[%d][%d] = %d, want %d", i, j, ci40[i][j], ref))
			}
		}
	}
}

func main() {
	deep := os.Getenv("DEEP_TCO") == "1"
	fmthMode := os.Getenv("FMTH_MODE") == "1"
	testSelfTCO(deep)
	testLoopBoundsVersioning()
	testVecAndUnroll(fmthMode)
	testMatmul()
	fmt.Println("ok")
}
`

const o3DeepOptCrossSource = `package p

func TailSum(n int, acc int64) int64 {
	if n <= 0 {
		return acc
	}
	return TailSum(n-1, acc+int64(n))
}

func TailSwap(n int, a, b int) (int, int) {
	if n <= 0 {
		return a, b
	}
	return TailSwap(n-1, b+1, a+2)
}

func SumRangeLog(a, log []int, n int) int {
	acc := 0
	for i := 0; i < n; i++ {
		log[i] = i*3 + 1
		acc += a[i]
	}
	return acc
}

func SumShifted(a []int, n int) int {
	acc := 0
	for i := 0; i < n; i++ {
		acc += a[i+1]
	}
	return acc
}

func DotFloat64(a, b []float64) float64 {
	var sum float64
	for i := 0; i < len(a); i++ {
		sum += a[i] * b[i]
	}
	return sum
}

func VecAddFloat64(dst, a, b []float64) {
	for i := 0; i < len(dst); i++ {
		dst[i] = a[i] + b[i]
	}
}

func ClampInt64(dst, src []int64, lo, hi int64) {
	for i := 0; i < len(dst); i++ {
		v := src[i]
		if v < lo {
			v = lo
		}
		if v > hi {
			v = hi
		}
		dst[i] = v
	}
}

func Matmul64(c, a, b *[64][64]float64) {
	for i := 0; i < 64; i++ {
		for j := 0; j < 64; j++ {
			for k := 0; k < 64; k++ {
				c[i][j] += a[i][k] * b[k][j]
			}
		}
	}
}
`

