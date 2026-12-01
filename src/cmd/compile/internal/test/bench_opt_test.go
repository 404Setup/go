// Copyright 2026 The Go Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package test

import "testing"

var optBenchSinkF64 float64
var optBenchSinkF32 float32
var optBenchSinkI64 int64
var optBenchSinkU8 byte

//go:noinline
func benchDotF64(a, b []float64) float64 {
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
func benchDotF32(a, b []float32) float32 {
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
func benchMatmul64(a, b, c [][]float64) {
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

type benchListNode struct {
	v    int64
	next *benchListNode
}

//go:noinline
func (n *benchListNode) tailSum(acc int64) int64 {
	if n == nil {
		return acc
	}
	return n.next.tailSum(acc + n.v)
}

func BenchmarkOptDotFloat64_4096(b *testing.B) {
	a := make([]float64, 4096)
	x := make([]float64, 4096)
	for i := range a {
		a[i] = float64(i%13+1) * 0.5
		x[i] = float64(i%7+1) * 0.25
	}
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		optBenchSinkF64 = benchDotF64(a, x)
	}
}

func BenchmarkOptDotFloat32_4096(b *testing.B) {
	a := make([]float32, 4096)
	x := make([]float32, 4096)
	for i := range a {
		a[i] = float32(i%13+1) * 0.5
		x[i] = float32(i%7+1) * 0.25
	}
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		optBenchSinkF32 = benchDotF32(a, x)
	}
}

//go:noinline
func benchMatmul64Array(a, b, c *[64][64]float64) {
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

func BenchmarkOptMatmul64Array(b *testing.B) {
	var a, x, c [64][64]float64
	for i := 0; i < 64; i++ {
		for j := 0; j < 64; j++ {
			a[i][j] = float64((i+j)%7+1) * 0.25
			x[i][j] = float64((i*3+j)%5+1) * 0.5
		}
	}
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		benchMatmul64Array(&a, &x, &c)
	}
	optBenchSinkF64 = c[63][63]
}

func BenchmarkOptMatmul64(b *testing.B) {
	const n = 64
	a := make([][]float64, n)
	x := make([][]float64, n)
	c := make([][]float64, n)
	for i := 0; i < n; i++ {
		a[i] = make([]float64, n)
		x[i] = make([]float64, n)
		c[i] = make([]float64, n)
		for j := 0; j < n; j++ {
			a[i][j] = float64((i+j)%7+1) * 0.25
			x[i][j] = float64((i*3+j)%5+1) * 0.5
		}
	}
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		benchMatmul64(a, x, c)
	}
	optBenchSinkF64 = c[n-1][n-1]
}

func BenchmarkOptMethodTailSum1000(b *testing.B) {
	var head *benchListNode
	for i := 0; i < 1000; i++ {
		head = &benchListNode{v: int64(i), next: head}
	}
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		optBenchSinkI64 = head.tailSum(0)
	}
}

func BenchmarkOptVecXorBytes_4096(b *testing.B) {
	dst := make([]byte, 4096)
	src := make([]byte, 4096)
	for i := range dst {
		dst[i] = byte(i)
		src[i] = byte(i ^ 0x5a)
	}
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		for j := 0; j < len(dst); j++ {
			dst[j] ^= src[j]
		}
	}
	optBenchSinkU8 = dst[4095]
}
