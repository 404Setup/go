// Copyright 2026 The Go Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package gc_test

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"internal/testenv"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestCompileWorkerCrossPackageScopeAndDeps(t *testing.T) {
	testenv.MustHaveGoBuild(t)

	goBin := testenv.GoToolPath(t)
	tmpDir := t.TempDir()

	compileBin := filepath.Join(tmpDir, "compile")
	if out, err := exec.Command(goBin, "build", "-o", compileBin, "cmd/compile").CombinedOutput(); err != nil {
		t.Fatalf("build cmd/compile: %v\n%s", err, out)
	}

	writePkg := func(name string, files map[string]string) string {
		dir := filepath.Join(tmpDir, "src", name)
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		for fname, content := range files {
			if err := os.WriteFile(filepath.Join(dir, fname), []byte(content), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		return dir
	}

	leafDir := writePkg("leaf", map[string]string{
		"leaf.go": `package leaf
func HasPrefix(s, prefix string) bool { return len(s) >= len(prefix) && s[:len(prefix)] == prefix }
func HasSuffix(s, suffix string) bool { return len(s) >= len(suffix) && s[len(s)-len(suffix):] == suffix }
`,
	})
	midDir := writePkg("mid", map[string]string{
		"mid.go": `package mid
import "example.com/leaf"
func IsAbs(p string) bool { return leaf.HasPrefix(p, "/") }
`,
	})
	wrapDir := writePkg("wrap", map[string]string{
		"wrap.go": `package wrap
import "example.com/mid"
func Check(p string) bool { return mid.IsAbs(p) }
`,
	})
	firstDir := writePkg("first", map[string]string{
		"first.go": `package first
import (
	_ "example.com/mid"
	_ "example.com/leaf"
)
`,
	})
	secondDir := writePkg("second", map[string]string{
		"second.go": `package second
import "example.com/leaf"
func UsePrefix(s, p string) bool { return leaf.HasPrefix(s, p) }
func UseSuffix(s, p string) bool { return leaf.HasSuffix(s, p) }
`,
	})
	thirdDir := writePkg("third", map[string]string{
		"third.go": `package third
import (
	"example.com/wrap"
	"example.com/leaf"
)
func Both(s, p string) bool { return wrap.Check(s) && leaf.HasPrefix(s, p) && leaf.HasSuffix(s, p) }
`,
	})

	writeImportCfg := func(name string, deps map[string]string) string {
		var sb strings.Builder
		for pkgPath, archive := range deps {
			fmt.Fprintf(&sb, "packagefile %s=%s\n", pkgPath, archive)
		}
		p := filepath.Join(tmpDir, name+".importcfg")
		if err := os.WriteFile(p, []byte(sb.String()), 0o644); err != nil {
			t.Fatal(err)
		}
		return p
	}

	compileArgs := func(outFile, pkgPath, importCfg string, srcs []string) []string {
		args := []string{"-o", outFile, "-p", pkgPath, "-lang=go1.28", "-complete", "-nolocalimports"}
		if importCfg != "" {
			args = append(args, "-importcfg", importCfg)
		}
		return append(args, srcs...)
	}

	leafA := filepath.Join(tmpDir, "leaf.a")
	midA := filepath.Join(tmpDir, "mid.a")
	wrapA := filepath.Join(tmpDir, "wrap.a")

	runSingle := func(dir string, args []string) {
		t.Helper()
		cmd := exec.Command(compileBin, args...)
		cmd.Dir = dir
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("standalone compile %v: %v\n%s", args, err, out)
		}
	}

	runSingle(leafDir, compileArgs(leafA, "example.com/leaf", "", []string{"leaf.go"}))
	midCfg := writeImportCfg("mid", map[string]string{"example.com/leaf": leafA})
	runSingle(midDir, compileArgs(midA, "example.com/mid", midCfg, []string{"mid.go"}))
	wrapCfg := writeImportCfg("wrap", map[string]string{"example.com/mid": midA})
	runSingle(wrapDir, compileArgs(wrapA, "example.com/wrap", wrapCfg, []string{"wrap.go"}))

	firstCfg := writeImportCfg("first", map[string]string{
		"example.com/mid":  midA,
		"example.com/leaf": leafA,
	})
	secondCfg := writeImportCfg("second", map[string]string{
		"example.com/leaf": leafA,
	})
	thirdCfg := writeImportCfg("third", map[string]string{
		"example.com/wrap": wrapA,
		"example.com/leaf": leafA,
	})

	secondWantA := filepath.Join(tmpDir, "second.want.a")
	thirdWantA := filepath.Join(tmpDir, "third.want.a")
	runSingle(secondDir, compileArgs(secondWantA, "example.com/second", secondCfg, []string{"second.go"}))
	runSingle(thirdDir, compileArgs(thirdWantA, "example.com/third", thirdCfg, []string{"third.go"}))

	cmd := exec.Command(compileBin, "-worker")
	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}

	type workerReq struct {
		Dir  string   `json:"d"`
		Args []string `json:"a"`
	}
	type workerResp struct {
		ExitCode int    `json:"e"`
		Output   []byte `json:"o,omitempty"`
	}

	br := bufio.NewReader(stdout)
	sendReq := func(dir string, args []string) {
		t.Helper()
		b, err := json.Marshal(workerReq{Dir: dir, Args: args})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := stdin.Write(append(b, '\n')); err != nil {
			t.Fatal(err)
		}
		line, err := br.ReadBytes('\n')
		if err != nil {
			t.Fatalf("read worker response: %v (stderr: %s)", err, stderr.String())
		}
		var resp workerResp
		if err := json.Unmarshal(line, &resp); err != nil {
			t.Fatalf("unmarshal worker response %q: %v", line, err)
		}
		if resp.ExitCode != 0 {
			t.Fatalf("worker compile failed (exit %d): %s", resp.ExitCode, resp.Output)
		}
	}

	firstGotA := filepath.Join(tmpDir, "first.got.a")
	secondGotA := filepath.Join(tmpDir, "second.got.a")
	thirdGotA := filepath.Join(tmpDir, "third.got.a")

	// Compile wrap consumer and mid->leaf consumer before second and third in the same worker.
	sendReq(wrapDir, compileArgs(filepath.Join(tmpDir, "wrap2.a"), "example.com/wrap", wrapCfg, []string{"wrap.go"}))
	sendReq(firstDir, compileArgs(firstGotA, "example.com/first", firstCfg, []string{"first.go"}))
	sendReq(secondDir, compileArgs(secondGotA, "example.com/second", secondCfg, []string{"second.go"}))
	sendReq(thirdDir, compileArgs(thirdGotA, "example.com/third", thirdCfg, []string{"third.go"}))

	_ = stdin.Close()
	if err := cmd.Wait(); err != nil {
		t.Fatalf("worker exit: %v (stderr: %s)", err, stderr.String())
	}

	extractExport := func(path string) []byte {
		t.Helper()
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		start := bytes.Index(data, []byte("\n$$B\n"))
		end := bytes.LastIndex(data, []byte("\n$$\n"))
		if start < 0 || end <= start {
			t.Fatalf("missing export data markers in %s", path)
		}
		return data[start+5 : end]
	}

	if want, got := extractExport(secondWantA), extractExport(secondGotA); !bytes.Equal(want, got) {
		t.Fatalf("second export data differs between standalone and worker (len %d vs %d)", len(want), len(got))
	}
	if want, got := extractExport(thirdWantA), extractExport(thirdGotA); !bytes.Equal(want, got) {
		t.Fatalf("third export data differs between standalone and worker (len %d vs %d)", len(want), len(got))
	}
}
