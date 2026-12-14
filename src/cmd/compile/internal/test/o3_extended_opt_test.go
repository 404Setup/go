// Copyright 2026 The Go Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package test

import (
	"internal/buildcfg"
	"internal/cpu"
	"internal/testenv"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
)

func buildAndRunModule(t *testing.T, mainSrc string, gcflags string, env ...string) string {
	t.Helper()
	testenv.MustHaveGoBuild(t)

	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "go.mod"), []byte("module o3exttest\n\ngo 1.26\n"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "main.go"), []byte(mainSrc), 0644); err != nil {
		t.Fatal(err)
	}

	gotool := testenv.GoToolPath(t)
	bin := filepath.Join(dir, "app.exe")
	buildArgs := []string{"build", "-o", bin}
	if gcflags != "" {
		buildArgs = append(buildArgs, "-gcflags=all="+gcflags)
	}
	buildArgs = append(buildArgs, ".")

	cmd := exec.Command(gotool, buildArgs...)
	cmd.Dir = dir
	if len(env) > 0 {
		cmd.Env = append(os.Environ(), env...)
	}
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("go build (%s) failed: %v\n%s", gcflags, err, out)
	}

	runCmd := exec.Command(bin)
	runCmd.Dir = dir
	if len(env) > 0 {
		runCmd.Env = append(os.Environ(), env...)
	}
	runOut, err := runCmd.CombinedOutput()
	if err != nil {
		t.Fatalf("run (%s) failed: %v\n%s", gcflags, err, runOut)
	}
	return string(out) + "\n" + string(runOut)
}

const extendedOptTestProg = `package main

import (
	"fmt"
	"math"
	"runtime"
	"unsafe"
)

//go:noinline
func dotF64Opt(a, b []float64) float64 {
	var sum float64
	n := len(a)
	if len(b) < n {
		n = len(b)
	}
	for i := 0; i < n; i++ {
		sum += a[i] * b[i]
	}
	return sum
}

//go:noinline
func dotF32Opt(a, b []float32) float32 {
	var sum float32
	n := len(a)
	if len(b) < n {
		n = len(b)
	}
	for i := 0; i < n; i++ {
		sum += a[i] * b[i]
	}
	return sum
}

//go:noinline
func fmaLaneTest(a, b, c []float64) float64 {
	var sum float64
	n := len(a)
	if len(b) < n {
		n = len(b)
	}
	if len(c) < n {
		n = len(c)
	}
	for i := 0; i < n; i++ {
		sum += a[i]*b[i] + c[i]
	}
	return sum
}

//go:noinline
func sumArrayF64Opt(a *[1024]float64) float64 {
	var s float64
	for i := 0; i < len(a); i++ {
		s += a[i]
	}
	return s
}

//go:noinline
func mulInt32Opt(a []int32) int32 {
	prod := int32(1)
	for i := 0; i < len(a); i++ {
		prod *= a[i]
	}
	return prod
}

//go:noinline
func andUint64Opt(a []uint64) uint64 {
	mask := ^uint64(0)
	for i := 0; i < len(a); i++ {
		mask &= a[i]
	}
	return mask
}

//go:noinline
func andUint32Opt(a []uint32) uint32 {
	mask := ^uint32(0)
	for i := 0; i < len(a); i++ {
		mask &= a[i]
	}
	return mask
}

//go:noinline
func vecSqrt64Opt(dst, src []float64) {
	n := len(dst)
	if len(src) < n {
		n = len(src)
	}
	for i := 0; i < n; i++ {
		dst[i] = math.Sqrt(src[i])
	}
}

//go:noinline
func vecSqrt32Opt(dst, src []float32) {
	n := len(dst)
	if len(src) < n {
		n = len(src)
	}
	for i := 0; i < n; i++ {
		dst[i] = float32(math.Sqrt(float64(src[i])))
	}
}

//go:noinline
func shiftUint64Left3(dst, src []uint64) {
	n := len(dst)
	if len(src) < n {
		n = len(src)
	}
	for i := 0; i < n; i++ {
		dst[i] = src[i] << 3
	}
}

//go:noinline
func shiftInt32Right2(dst, src []int32) {
	n := len(dst)
	if len(src) < n {
		n = len(src)
	}
	for i := 0; i < n; i++ {
		dst[i] = src[i] >> 2
	}
}

//go:noinline
func shiftInt16Right1(dst, src []int16) {
	n := len(dst)
	if len(src) < n {
		n = len(src)
	}
	for i := 0; i < n; i++ {
		dst[i] = src[i] >> 1
	}
}

//go:noinline
func clampF64Opt(dst, src []float64, lo, hi float64) {
	n := len(dst)
	if len(src) < n {
		n = len(src)
	}
	for i := 0; i < n; i++ {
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
func clampI16Opt(dst, src []int16, lo, hi int16) {
	n := len(dst)
	if len(src) < n {
		n = len(src)
	}
	for i := 0; i < n; i++ {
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
func clampI8Opt(dst, src []int8, lo, hi int8) {
	n := len(dst)
	if len(src) < n {
		n = len(src)
	}
	for i := 0; i < n; i++ {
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
func nilCheckInLoop(a []int64, p *int64) int64 {
	var s int64
	for i := 0; i < len(a); i++ {
		s += a[i] + *p
	}
	return s
}

//go:noinline
func int32NegOffsetSum(a []int64, start, end int32) int64 {
	var s int64
	for i := start; i < end; i++ {
		s += a[i-2] + a[i]*3
	}
	return s
}

//go:noinline
func matmulIdiom2(n int, a, b, c [][]float64) {
	for i := 0; i < n; i++ {
		for j := 0; j < n; j++ {
			var sum float64
			for k := 0; k < n; k++ {
				sum += a[i][k] * b[k][j]
			}
			c[i][j] = sum
		}
	}
}

//go:noinline
func matmulAccumIdiom2(n int, a, b, c [][]float64) {
	for i := 0; i < n; i++ {
		for j := 0; j < n; j++ {
			var sum float64
			for k := 0; k < n; k++ {
				sum += a[i][k] * b[k][j]
			}
			c[i][j] += sum
		}
	}
}

//go:noinline
func matmul64Idiom2(a, b, c [][]float64) {
	for i := 0; i < 64; i++ {
		for j := 0; j < 64; j++ {
			var sum float64
			for k := 0; k < 64; k++ {
				sum += a[i][k] * b[k][j]
			}
			c[i][j] = sum
		}
	}
}

//go:noinline
func matmul64AccumIdiom2(a, b, c [][]float64) {
	for i := 0; i < 64; i++ {
		for j := 0; j < 64; j++ {
			var sum float64
			for k := 0; k < 64; k++ {
				sum += a[i][k] * b[k][j]
			}
			c[i][j] += sum
		}
	}
}

//go:noinline
func matmul40Idiom2(a, b, c [][]float64) {
	for i := 0; i < 40; i++ {
		for j := 0; j < 40; j++ {
			var sum float64
			for k := 0; k < 40; k++ {
				sum += a[i][k] * b[k][j]
			}
			c[i][j] = sum
		}
	}
}

//go:noinline
func matmul64ArrIdiom2(a, b, c *[64][64]float64) {
	for i := 0; i < 64; i++ {
		for j := 0; j < 64; j++ {
			var sum float64
			for k := 0; k < 64; k++ {
				sum += a[i][k] * b[k][j]
			}
			c[i][j] = sum
		}
	}
}

//go:noinline
func matmul64ArrAccumIdiom2(a, b, c *[64][64]float64) {
	for i := 0; i < 64; i++ {
		for j := 0; j < 64; j++ {
			var sum float64
			for k := 0; k < 64; k++ {
				sum += a[i][k] * b[k][j]
			}
			c[i][j] += sum
		}
	}
}

//go:noinline
func matmul40ArrIdiom2(a, b, c *[40][40]float64) {
	for i := 0; i < 40; i++ {
		for j := 0; j < 40; j++ {
			var sum float64
			for k := 0; k < 40; k++ {
				sum += a[i][k] * b[k][j]
			}
			c[i][j] = sum
		}
	}
}

type tcoNode struct {
	val  int
	next *tcoNode
}

//go:noinline
func recordCallersDepth(maxDepth *int) {
	var pcs [64]uintptr
	d := runtime.Callers(1, pcs[:])
	if d > *maxDepth {
		*maxDepth = d
	}
}

//go:noinline
func (n *tcoNode) walkSwap(acc1, acc2 int64, maxDepth *int) int64 {
	if n == nil {
		if maxDepth != nil {
			recordCallersDepth(maxDepth)
		}
		return acc1 - acc2
	}
	return n.next.walkSwap(acc2+int64(n.val), acc1+1, maxDepth)
}

//go:noinline
func (n tcoNode) checkDepth(rem int, maxDepth *int) int {
	if rem == 0 {
		recordCallersDepth(maxDepth)
		return 1
	}
	return n.checkDepth(rem-1, maxDepth)
}

//go:noinline
func fastMathIdentities(a, b, x float64) (float64, float64, float64, float64) {
	r1 := (a * b) / b
	r2 := x * (-1.0)
	r3 := x / (-1.0)
	r4 := x + (-x)
	return r1, r2, r3, r4
}

//go:noinline
func matmulShortPreInit(a, b, c *[64][64]int) int {
	i := 0
	for ; i < 64; i++ {
		for j := 0; j < 64; j++ {
			for k := 0; k < 64; k++ {
				c[i][j] += a[i][k] * b[k][j]
			}
		}
	}
	return i
}

//go:noinline
func aliasForwardByteLoop(buf []byte) {
	a := buf[1:65]
	b := buf[0:64]
	for i := 0; i < 64; i++ {
		a[i] = b[i] + 1
	}
}

func approxEqual(a, b, tol float64) bool {
	if math.IsNaN(a) && math.IsNaN(b) {
		return true
	}
	if a == b {
		return true
	}
	return math.Abs(a-b) <= tol*(1+math.Abs(b))
}

func makeMat(n int, seed float64) [][]float64 {
	m := make([][]float64, n)
	for i := 0; i < n; i++ {
		m[i] = make([]float64, n)
		for j := 0; j < n; j++ {
			m[i][j] = math.Sin(float64(i*7+j*13)+seed) * 0.25
		}
	}
	return m
}

func matmulRef(n int, a, b, c [][]float64, accum bool) {
	for i := 0; i < n; i++ {
		for j := 0; j < n; j++ {
			var sum float64
			for k := 0; k < n; k++ {
				sum += a[i][k] * b[k][j]
			}
			if accum {
				c[i][j] += sum
			} else {
				c[i][j] = sum
			}
		}
	}
}

func main() {
	// 1. Various lengths across SIMD and tail paths.
	lengths := []int{0, 1, 2, 3, 4, 7, 8, 15, 16, 17, 31, 32, 33, 63, 64, 65, 257}
	for _, n := range lengths {
		af := make([]float64, n)
		bf := make([]float64, n)
		af32 := make([]float32, n)
		bf32 := make([]float32, n)
		i32 := make([]int32, n)
		u64 := make([]uint64, n)
		u32 := make([]uint32, n)
		var wantDot64 float64
		var wantDot32 float32
		wantMul32 := int32(1)
		wantAnd64 := ^uint64(0)
		wantAnd32 := ^uint32(0)
		for i := 0; i < n; i++ {
			af[i] = float64(i%11+1) * 0.5
			bf[i] = float64(i%7+1) * 0.25
			wantDot64 += af[i] * bf[i]

			af32[i] = float32(i%9+1) * 0.5
			bf32[i] = float32(i%5+1) * 0.25
			wantDot32 += af32[i] * bf32[i]

			i32[i] = int32((i%5)+1) * func() int32 {
				if i%3 == 0 {
					return -1
				}
				return 1
			}()
			wantMul32 *= i32[i]

			u64[i] = ^uint64(1 << (uint(i) % 64))
			wantAnd64 &= u64[i]

			u32[i] = ^uint32(1 << (uint(i) % 32))
			wantAnd32 &= u32[i]
		}
		if got := dotF64Opt(af, bf); !approxEqual(got, wantDot64, 1e-12) {
			panic(fmt.Sprintf("dotF64 n=%d got=%v want=%v", n, got, wantDot64))
		}
		if got := dotF32Opt(af32, bf32); !approxEqual(float64(got), float64(wantDot32), 1e-5) {
			panic(fmt.Sprintf("dotF32 n=%d got=%v want=%v", n, got, wantDot32))
		}
		if got := mulInt32Opt(i32); got != wantMul32 {
			panic(fmt.Sprintf("mulInt32 n=%d got=%d want=%d", n, got, wantMul32))
		}
		if got := andUint64Opt(u64); got != wantAnd64 {
			panic(fmt.Sprintf("andUint64 n=%d got=%#x want=%#x", n, got, wantAnd64))
		}
		if got := andUint32Opt(u32); got != wantAnd32 {
			panic(fmt.Sprintf("andUint32 n=%d got=%#x want=%#x", n, got, wantAnd32))
		}

		// Overlapping slices for alias guard safety.
		if n >= 8 {
			overlap := make([]float64, n)
			ref := make([]float64, n)
			for i := range overlap {
				overlap[i] = float64(i + 1)
				ref[i] = float64(i + 1)
			}
			// dst[1:] vs src[:n-1]
			shiftCopy := func(dst, src []float64) {
				m := len(dst)
				if len(src) < m {
					m = len(src)
				}
				for i := 0; i < m; i++ {
					dst[i] = src[i] + 1.0
				}
			}
			shiftCopy(overlap[1:], overlap[:n-1])
			for i := 0; i < n-1; i++ {
				ref[i+1] = ref[i] + 1.0
			}
			for i := range overlap {
				if overlap[i] != ref[i] {
					panic(fmt.Sprintf("overlap alias n=%d i=%d got=%v want=%v", n, i, overlap[i], ref[i]))
				}
			}
		}
	}

	// 2. Fixed array sum ([1024]float64).
	var arr [1024]float64
	var arrWant float64
	for i := range arr {
		arr[i] = float64(i+1) * 0.125
		arrWant += arr[i]
	}
	if got := sumArrayF64Opt(&arr); !approxEqual(got, arrWant, 1e-11) {
		panic(fmt.Sprintf("sumArrayF64 got=%v want=%v", got, arrWant))
	}

	// 3. Sqrt, ShiftAll, CondSelect clamp across float64, int16, int8.
	const vecN = 67
	src64 := make([]float64, vecN)
	dst64 := make([]float64, vecN)
	src32 := make([]float32, vecN)
	dst32 := make([]float32, vecN)
	for i := 0; i < vecN; i++ {
		src64[i] = float64(i) * 1.5
		src32[i] = float32(i) * 1.5
	}
	vecSqrt64Opt(dst64, src64)
	vecSqrt32Opt(dst32, src32)
	for i := 0; i < vecN; i++ {
		if !approxEqual(dst64[i], math.Sqrt(src64[i]), 1e-14) {
			panic(fmt.Sprintf("sqrt64 i=%d got=%v", i, dst64[i]))
		}
		if !approxEqual(float64(dst32[i]), math.Sqrt(float64(src32[i])), 1e-6) {
			panic(fmt.Sprintf("sqrt32 i=%d got=%v", i, dst32[i]))
		}
	}

	su64 := make([]uint64, vecN)
	du64 := make([]uint64, vecN)
	si32 := make([]int32, vecN)
	di32 := make([]int32, vecN)
	si16 := make([]int16, vecN)
	di16 := make([]int16, vecN)
	si8 := make([]int8, vecN)
	di8 := make([]int8, vecN)
	for i := 0; i < vecN; i++ {
		su64[i] = uint64(i)*0x1000000000000001 + 7
		si32[i] = int32(-2000 + i*61)
		si16[i] = int16(-3000 + i*101)
		si8[i] = int8(-120 + (i*5)%240)
	}
	shiftUint64Left3(du64, su64)
	shiftInt32Right2(di32, si32)
	shiftInt16Right1(di16, si16)
	for i := 0; i < vecN; i++ {
		if du64[i] != su64[i]<<3 {
			panic(fmt.Sprintf("shl64 i=%d", i))
		}
		if di32[i] != si32[i]>>2 {
			panic(fmt.Sprintf("sar32 i=%d got=%d want=%d", i, di32[i], si32[i]>>2))
		}
		if di16[i] != si16[i]>>1 {
			panic(fmt.Sprintf("sar16 i=%d got=%d want=%d", i, di16[i], si16[i]>>1))
		}
	}

	for i := 0; i < vecN; i++ {
		src64[i] = float64(i - 30)
	}
	clampF64Opt(dst64, src64, -10.5, 12.25)
	clampI16Opt(di16, si16, -500, 700)
	clampI8Opt(di8, si8, -50, 50)
	for i := 0; i < vecN; i++ {
		wf := src64[i]
		if wf < -10.5 {
			wf = -10.5
		}
		if wf > 12.25 {
			wf = 12.25
		}
		if dst64[i] != wf {
			panic(fmt.Sprintf("clampF64 i=%d", i))
		}
		w16 := si16[i]
		if w16 < -500 {
			w16 = -500
		}
		if w16 > 700 {
			w16 = 700
		}
		if di16[i] != w16 {
			panic(fmt.Sprintf("clampI16 i=%d", i))
		}
		w8 := si8[i]
		if w8 < -50 {
			w8 = -50
		}
		if w8 > 50 {
			w8 = 50
		}
		if di8[i] != w8 {
			panic(fmt.Sprintf("clampI8 i=%d", i))
		}
	}

	// 4. Inside-loop nil check must still panic when p == nil and len(a) > 0.
	x := int64(7)
	if got := nilCheckInLoop([]int64{1, 2, 3, 4, 5, 6, 7, 8}, &x); got != 36+56 {
		panic(fmt.Sprintf("nilCheckInLoop non-nil got=%d", got))
	}
	didPanic := false
	func() {
		defer func() {
			if recover() != nil {
				didPanic = true
			}
		}()
		_ = nilCheckInLoop([]int64{1, 2, 3, 4, 5, 6, 7, 8}, nil)
	}()
	if !didPanic {
		panic("nilCheckInLoop did not panic on nil ptr")
	}

	// 5. loopversion int32 + negative offset & panic safety.
	ints := []int64{10, 20, 30, 40, 50, 60, 70, 80, 90, 100}
	if got, want := int32NegOffsetSum(ints, 2, 10), int64(10+3*30+20+3*40+30+3*50+40+3*60+50+3*70+60+3*80+70+3*90+80+3*100); got != want {
		panic(fmt.Sprintf("int32NegOffsetSum got=%d want=%d", got, want))
	}
	if got := int32NegOffsetSum(ints, 10, 5); got != 0 {
		panic(fmt.Sprintf("empty int32NegOffsetSum got=%d", got))
	}
	oobPanic := false
	func() {
		defer func() {
			if recover() != nil {
				oobPanic = true
			}
		}()
		_ = int32NegOffsetSum(ints, 1, 5)
	}()
	if !oobPanic {
		panic("int32NegOffsetSum did not panic on start=1")
	}

	// 6. Matmul Idiom 2 + partial dims + aliasing overlap safety.
	for _, dim := range []int{0, 1, 31, 35, 64} {
		a := makeMat(dim, 1.0)
		b := makeMat(dim, 2.0)
		cGot := makeMat(dim, 0.5)
		cWant := makeMat(dim, 0.5)
		matmulIdiom2(dim, a, b, cGot)
		matmulRef(dim, a, b, cWant, false)
		for i := 0; i < dim; i++ {
			for j := 0; j < dim; j++ {
				if !approxEqual(cGot[i][j], cWant[i][j], 1e-11) {
					panic(fmt.Sprintf("matmulIdiom2 dim=%d (%d,%d) got=%v want=%v", dim, i, j, cGot[i][j], cWant[i][j]))
				}
			}
		}
		matmulAccumIdiom2(dim, a, b, cGot)
		matmulRef(dim, a, b, cWant, true)
		for i := 0; i < dim; i++ {
			for j := 0; j < dim; j++ {
				if !approxEqual(cGot[i][j], cWant[i][j], 1e-11) {
					panic(fmt.Sprintf("matmulAccum dim=%d (%d,%d) got=%v want=%v", dim, i, j, cGot[i][j], cWant[i][j]))
				}
			}
		}
	}
	// Constant-bound Idiom 2 matmul (directly exercises loopreorder tiling + FMA vectorization).
	a64 := makeMat(64, 1.2)
	b64 := makeMat(64, 2.3)
	c64Got := makeMat(64, 0.7)
	c64Want := makeMat(64, 0.7)
	matmul64Idiom2(a64, b64, c64Got)
	matmulRef(64, a64, b64, c64Want, false)
	for i := 0; i < 64; i++ {
		for j := 0; j < 64; j++ {
			if !approxEqual(c64Got[i][j], c64Want[i][j], 1e-11) {
				panic(fmt.Sprintf("matmul64Idiom2 (%d,%d) got=%v want=%v", i, j, c64Got[i][j], c64Want[i][j]))
			}
		}
	}
	matmul64AccumIdiom2(a64, b64, c64Got)
	matmulRef(64, a64, b64, c64Want, true)
	for i := 0; i < 64; i++ {
		for j := 0; j < 64; j++ {
			if !approxEqual(c64Got[i][j], c64Want[i][j], 1e-11) {
				panic(fmt.Sprintf("matmul64AccumIdiom2 (%d,%d) got=%v want=%v", i, j, c64Got[i][j], c64Want[i][j]))
			}
		}
	}
	a40 := makeMat(40, 1.4)
	b40 := makeMat(40, 2.1)
	c40Got := makeMat(40, 0.3)
	c40Want := makeMat(40, 0.3)
	matmul40Idiom2(a40, b40, c40Got)
	matmulRef(40, a40, b40, c40Want, false)
	for i := 0; i < 40; i++ {
		for j := 0; j < 40; j++ {
			if !approxEqual(c40Got[i][j], c40Want[i][j], 1e-11) {
				panic(fmt.Sprintf("matmul40Idiom2 (%d,%d) got=%v want=%v", i, j, c40Got[i][j], c40Want[i][j]))
			}
		}
	}

	// 2D fixed-array Idiom 2 matmul (directly exercises loopreorder reorderMatmul + L1 cBuf + 4x2 AVX2 FMA).
	var arrA64, arrB64, arrC64 [64][64]float64
	for i := 0; i < 64; i++ {
		for j := 0; j < 64; j++ {
			arrA64[i][j] = a64[i][j]
			arrB64[i][j] = b64[i][j]
			arrC64[i][j] = 0.7
		}
	}
	matmul64ArrIdiom2(&arrA64, &arrB64, &arrC64)
	matmulRef(64, a64, b64, c64Want, false)
	for i := 0; i < 64; i++ {
		for j := 0; j < 64; j++ {
			if !approxEqual(arrC64[i][j], c64Want[i][j], 1e-11) {
				panic(fmt.Sprintf("matmul64ArrIdiom2 (%d,%d) got=%v want=%v", i, j, arrC64[i][j], c64Want[i][j]))
			}
		}
	}
	matmul64ArrAccumIdiom2(&arrA64, &arrB64, &arrC64)
	matmulRef(64, a64, b64, c64Want, true)
	for i := 0; i < 64; i++ {
		for j := 0; j < 64; j++ {
			if !approxEqual(arrC64[i][j], c64Want[i][j], 1e-11) {
				panic(fmt.Sprintf("matmul64ArrAccumIdiom2 (%d,%d) got=%v want=%v", i, j, arrC64[i][j], c64Want[i][j]))
			}
		}
	}
	var arrA40, arrB40, arrC40 [40][40]float64
	for i := 0; i < 40; i++ {
		for j := 0; j < 40; j++ {
			arrA40[i][j] = a40[i][j]
			arrB40[i][j] = b40[i][j]
			arrC40[i][j] = 0.3
		}
	}
	matmul40ArrIdiom2(&arrA40, &arrB40, &arrC40)
	for i := 0; i < 40; i++ {
		for j := 0; j < 40; j++ {
			if !approxEqual(arrC40[i][j], c40Want[i][j], 1e-11) {
				panic(fmt.Sprintf("matmul40ArrIdiom2 (%d,%d) got=%v want=%v", i, j, arrC40[i][j], c40Want[i][j]))
			}
		}
	}

	// Shared backing slice where c[i] overlaps a[i] (offset by 1 element) -> must fall back safely.
	backingA := make([]float64, 64*64+64)
	for i := range backingA {
		backingA[i] = float64(i%17+1) * 0.125
	}
	backingRef := append([]float64(nil), backingA...)
	matA := make([][]float64, 64)
	matB := makeMat(64, 3.0)
	matC := make([][]float64, 64)
	refA := make([][]float64, 64)
	refC := make([][]float64, 64)
	for i := 0; i < 64; i++ {
		matA[i] = backingA[i*64 : (i+1)*64]
		matC[i] = backingA[i*64+1 : (i+1)*64+1]
		refA[i] = backingRef[i*64 : (i+1)*64]
		refC[i] = backingRef[i*64+1 : (i+1)*64+1]
	}
	if unsafe.SliceData(matA[0]) == unsafe.SliceData(matC[0]) {
		panic("unexpected equal base ptr")
	}
	matmul64Idiom2(matA, matB, matC)
	matmulRef(64, refA, matB, refC, false)
	for i := range backingA {
		if !approxEqual(backingA[i], backingRef[i], 1e-11) {
			panic(fmt.Sprintf("aliased matmul mismatch at %d: got=%v want=%v", i, backingA[i], backingRef[i]))
		}
	}
	// Overlapping *[64][64]float64 pointers shifted by 1 float64 -> appendNonOverlapGuard must detect overlap.
	backingArr := make([]float64, 64*64+64)
	for i := range backingArr {
		backingArr[i] = float64(i%13+1) * 0.125
	}
	backingArrRef := append([]float64(nil), backingArr...)
	ptrA := (*[64][64]float64)(unsafe.Pointer(&backingArr[0]))
	ptrC := (*[64][64]float64)(unsafe.Pointer(&backingArr[1]))
	refArrA := (*[64][64]float64)(unsafe.Pointer(&backingArrRef[0]))
	refArrC := (*[64][64]float64)(unsafe.Pointer(&backingArrRef[1]))
	matmul64ArrIdiom2(ptrA, &arrB64, ptrC)
	for i := 0; i < 64; i++ {
		for j := 0; j < 64; j++ {
			var sum float64
			for k := 0; k < 64; k++ {
				sum += refArrA[i][k] * arrB64[k][j]
			}
			refArrC[i][j] = sum
		}
	}
	for i := range backingArr {
		if !approxEqual(backingArr[i], backingArrRef[i], 1e-11) {
			panic(fmt.Sprintf("aliased 2D array matmul mismatch at %d: got=%v want=%v", i, backingArr[i], backingArrRef[i]))
		}
	}

	// 7. Method self-TCO O(1) stack frames & swap arguments.
	var head *tcoNode
	for i := 0; i < 2000; i++ {
		head = &tcoNode{val: i + 1, next: head}
	}
	ptrDepth := 0
	if got := head.walkSwap(0, 0, &ptrDepth); got != -1000 {
		panic(fmt.Sprintf("walkSwap got=%d want=-1000", got))
	}
	valDepth := 0
	var v tcoNode
	v.checkDepth(50000, &valDepth)

	// 8. IEEE strict vs FMA lane test (len=32 to exercise 4x4 AVX2 loop).
	fa := make([]float64, 32)
	fb := make([]float64, 32)
	fc := make([]float64, 32)
	fa[0] = 1.0 + math.Ldexp(1.0, -27)
	fb[0] = 1.0 - math.Ldexp(1.0, -27)
	fc[0] = -1.0
	fmaOut := fmaLaneTest(fa, fb, fc)

	// 9. Fast-math algebraic identities.
	r1, r2, r3, r4 := fastMathIdentities(7.5, 3.0, 19.25)

	// 10. Pre-init matmul post-loop index preservation and elemSize==1 overlapping alias guard.
	var pa, pb, pc [64][64]int
	for ii := 0; ii < 64; ii++ {
		pa[ii][ii] = 2
		pb[ii][ii] = 3
	}
	if endI := matmulShortPreInit(&pa, &pb, &pc); endI != 64 || pc[0][0] != 6 || pc[63][63] != 6 {
		panic(fmt.Sprintf("matmulShortPreInit failed: endI=%d c[0][0]=%d c[63][63]=%d", endI, pc[0][0], pc[63][63]))
	}
	abuf := make([]byte, 65)
	aref := make([]byte, 65)
	for ii := range abuf {
		abuf[ii] = byte(ii)
		aref[ii] = byte(ii)
	}
	aliasForwardByteLoop(abuf)
	for ii := 0; ii < 64; ii++ {
		aref[ii+1] = aref[ii] + 1
	}
	for ii := range abuf {
		if abuf[ii] != aref[ii] {
			panic(fmt.Sprintf("aliasForwardByteLoop mismatch at %d: got=%d want=%d", ii, abuf[ii], aref[ii]))
		}
	}

	maxDepth := ptrDepth
	if valDepth > maxDepth {
		maxDepth = valDepth
	}
	fmt.Printf("OK depth=%d ptrDepth=%d valDepth=%d fmaOut=%g fm=(%g,%g,%g,%g)\n", maxDepth, ptrDepth, valDepth, fmaOut, r1, r2, r3, r4)
}
`

func TestO3ExtendedCorrectnessAndModes(t *testing.T) {
	t.Parallel()

	// Default build: baseline sanity.
	defOut := buildAndRunModule(t, extendedOptTestProg, "")
	if !strings.Contains(defOut, "fmaOut=0 ") {
		t.Fatalf("default build broke IEEE-754 non-FMA precision: %s", defOut)
	}

	// -o3 without -fmth: must vectorize/reorder/TCO AND preserve strict IEEE-754 non-FMA result.
	o3Out := buildAndRunModule(t, extendedOptTestProg, "-o3")
	if !strings.Contains(o3Out, "fmaOut=0 ") {
		t.Fatalf("-o3 without -fmth contracted FMA improperly: %s", o3Out)
	}
	if !strings.Contains(o3Out, "OK ") {
		t.Fatalf("-o3 run failed: %s", o3Out)
	}
	// Verify O(1) stack depth from method self-TCO (depth 50,000 must stay well below 20 frames).
	foundDepth := false
	for _, tok := range strings.Fields(o3Out) {
		if after, ok := strings.CutPrefix(tok, "depth="); ok {
			d, err := strconv.Atoi(after)
			if err != nil {
				t.Fatalf("bad depth token %q: %v", tok, err)
			}
			if d <= 0 || d > 16 {
				t.Fatalf("expected O(1) TCO stack depth <= 16 for 50000 recursive calls, got %d (%s)", d, o3Out)
			}
			foundDepth = true
		}
	}
	if !foundDepth {
		t.Fatalf("missing depth output in: %s", o3Out)
	}

	// -o3 -fmth: verify fast-math identities & FMA acceleration.
	fmthOut := buildAndRunModule(t, extendedOptTestProg, "-o3 -fmth")
	if !strings.Contains(fmthOut, "fm=(7.5,-19.25,-19.25,0)") {
		t.Fatalf("-o3 -fmth identities mismatch: %s", fmthOut)
	}
	if runtime.GOARCH == "amd64" && cpu.X86HasAVX2FMA && buildcfg.Experiment.SIMDStable {
		if !strings.Contains(fmthOut, "fmaOut=-5.551115123125783e-17") {
			t.Fatalf("expected FMA-contracted result under -o3 -fmth on AVX2+FMA host, got: %s", fmthOut)
		}
	}
}
