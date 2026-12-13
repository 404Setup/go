// Copyright 2026 The Go Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package gc_test

import (
	"bytes"
	"fmt"
	"internal/testenv"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// TestCompileWorkerEquivalenceAndInvalidation verifies that persistent compiler
// worker mode produces byte-for-byte identical binaries and identical runtime
// behavior compared to single-shot compile invocations, keeps GOCACHE packed
// without loose -d files, and properly invalidates cached types/outputs when an
// upstream package changes.
func TestCompileWorkerEquivalenceAndInvalidation(t *testing.T) {
	testenv.MustHaveGoBuild(t)

	root := t.TempDir()
	writeFile := func(rel, content string) {
		t.Helper()
		p := filepath.Join(root, rel)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	writeFile("go.mod", "module example.com/workereq\n\ngo 1.26\n")

	// Base package with generics, interfaces, closures, defer/recover, and SSA-heavy loops.
	writeFile("p0/p0.go", `package p0

type Adder[T ~int | ~int64] interface {
	Add(T) T
}

type Box[T ~int | ~int64] struct {
	V T
}

func (b Box[T]) Add(x T) T { return b.V + x }

func Compute(n int) (res int) {
	defer func() {
		if r := recover(); r != nil {
			res += 1000
		}
	}()
	var a Adder[int] = Box[int]{V: 7}
	acc := 0
	fn := func(k int) int {
		if k&1 == 0 {
			return a.Add(k * 3)
		}
		return a.Add(k*5 - 1)
	}
	for i := 0; i < n; i++ {
		acc ^= fn(i) * (i + 1)
	}
	if n == 99 {
		panic("boom")
	}
	return acc
}
`)

	for i := 1; i <= 5; i++ {
		prev := fmt.Sprintf("p%d", i-1)
		cur := fmt.Sprintf("p%d", i)
		writeFile(cur+"/"+cur+".go", fmt.Sprintf(`package %s

import (
	"fmt"
	"example.com/workereq/%s"
)

func Step(n int) int {
	v := %s.Step(n)
	s := make([]int, 0, 16)
	for k := 0; k < 16; k++ {
		s = append(s, (v+k*%d)^(k*17))
	}
	sum := 0
	for idx, x := range s {
		if idx%%2 == 0 {
			sum += x
		} else {
			sum -= x >> 1
		}
	}
	return sum + len(fmt.Sprintf("%%d", sum))
}
`, cur, prev, prev, i+3))
	}
	// Provide Step on p0 as well.
	writeFile("p0/step.go", `package p0

func Step(n int) int { return Compute(n) + Compute(99) }
`)

	writeFile("cmd/main.go", `package main

import (
	"fmt"
	"example.com/workereq/p5"
)

func main() {
	fmt.Printf("out=%d,%d\n", p5.Step(12), p5.Step(25))
}
`)

	goBin := testenv.GoToolPath(t)

	runBuild := func(cacheDir, outBin string, extraEnv ...string) {
		t.Helper()
		cmd := exec.Command(goBin, "build", "-trimpath", "-o", outBin, "./cmd")
		cmd.Dir = root
		cmd.Env = append(os.Environ(), "GOCACHE="+cacheDir)
		cmd.Env = append(cmd.Env, extraEnv...)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("go build (%v) failed: %v\n%s", extraEnv, err, out)
		}
	}

	cacheSingle := filepath.Join(root, "cache_single")
	cacheWorker := filepath.Join(root, "cache_worker")
	binSingle := filepath.Join(root, "bin_single")
	binWorker := filepath.Join(root, "bin_worker")

	runBuild(cacheSingle, binSingle, "GO_DISABLE_COMPILE_WORKER=1")
	runBuild(cacheWorker, binWorker)

	bSingle, err := os.ReadFile(binSingle)
	if err != nil {
		t.Fatal(err)
	}
	bWorker, err := os.ReadFile(binWorker)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(bSingle, bWorker) {
		t.Fatalf("worker-mode binary differs from single-shot binary (len %d vs %d)", len(bWorker), len(bSingle))
	}

	outSingle, err := exec.Command(binSingle).CombinedOutput()
	if err != nil {
		t.Fatalf("running binSingle: %v\n%s", err, outSingle)
	}
	outWorker, err := exec.Command(binWorker).CombinedOutput()
	if err != nil {
		t.Fatalf("running binWorker: %v\n%s", err, outWorker)
	}
	if !bytes.Equal(outSingle, outWorker) {
		t.Fatalf("stdout mismatch: single=%q worker=%q", outSingle, outWorker)
	}

	// Verify packed cache produced zero loose -d files.
	var loose int
	_ = filepath.WalkDir(cacheWorker, func(path string, d os.DirEntry, err error) error {
		if err == nil && !d.IsDir() && strings.HasSuffix(d.Name(), "-d") {
			loose++
		}
		return nil
	})
	if loose != 0 {
		t.Fatalf("worker-mode GOCACHE materialized %d loose -d files, want 0", loose)
	}

	// Mutate upstream p0 and verify incremental rebuild propagates through p1..p5.
	writeFile("p0/step.go", `package p0

func Step(n int) int { return Compute(n) + Compute(99) + 42 }
`)
	runBuild(cacheWorker, binWorker)
	outUpdated, err := exec.Command(binWorker).CombinedOutput()
	if err != nil {
		t.Fatalf("running updated binWorker: %v\n%s", err, outUpdated)
	}
	if bytes.Equal(outUpdated, outWorker) {
		t.Fatalf("incremental rebuild did not reflect upstream p0 change: still %q", outUpdated)
	}
}
