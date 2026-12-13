// Copyright 2026 The Go Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package gc

import (
	"bufio"
	"bytes"
	"cmd/compile/internal/abi"
	"cmd/compile/internal/base"
	"cmd/compile/internal/escape"
	"cmd/compile/internal/inline"
	"cmd/compile/internal/inline/inlheur"
	"cmd/compile/internal/ir"
	"cmd/compile/internal/logopt"
	"cmd/compile/internal/noder"
	"cmd/compile/internal/pkginit"
	"cmd/compile/internal/reflectdata"
	"cmd/compile/internal/rttype"
	"cmd/compile/internal/ssacompile"
	"cmd/compile/internal/ssagen"
	"cmd/compile/internal/staticdata"
	"cmd/compile/internal/staticinit"
	"cmd/compile/internal/typecheck"
	"cmd/compile/internal/types"
	"cmd/compile/internal/walk"
	"cmd/internal/dwarf"
	"cmd/internal/objabi"
	"encoding/json"
	"flag"
	"io"
	"log"
	"os"
	"runtime/debug"
)

type workerReq struct {
	Dir  string   `json:"d"`
	Args []string `json:"a"`
}

type workerResp struct {
	ExitCode int    `json:"e"`
	Output   []byte `json:"o,omitempty"`
}

func resetAll() {
	compilequeue = nil
	abi.Reset()
	rttype.Reset()
	staticdata.Reset()
	staticinit.Reset()
	inline.Reset()
	inlheur.Reset()
	escape.Reset()
	pkginit.Reset()
	noder.Reset()
	reflectdata.Reset()
	ssacompile.Reset()
	ssagen.Reset()
	dwarf.EnableLogging(false)
	logopt.Reset()
	typecheck.Reset()
	ir.Reset()
	types.Reset()
	walk.Reset() // after types.Reset()
	base.Reset()
}

func runCompileOnce(archInit func(*ssagen.ArchInfo)) (exitCode int) {
	defer func() {
		if r := recover(); r != nil {
			if we, ok := r.(base.WorkerExit); ok {
				exitCode = we.Code
				return
			}
			panic(r)
		}
	}()
	Main(archInit)
	base.Exit(0)
	return 0
}

// RunWorker executes compile requests received over stdin as JSON lines and writes
// JSON responses containing the exit code and captured stdout/stderr to stdout.
func RunWorker(archInit func(*ssagen.ArchInfo)) {
	if os.Getenv("GOGC") == "" && os.Getenv("GOMEMLIMIT") == "" {
		debug.SetGCPercent(800)
		debug.SetMemoryLimit(1536 << 20)
	}

	base.WorkerMode = true
	objabi.ExitHook = base.Exit
	origArg0 := os.Args[0]
	ipcIn := os.Stdin
	ipcOut := os.Stdout

	br := bufio.NewReader(ipcIn)
	bw := bufio.NewWriter(ipcOut)

	for {
		line, err := br.ReadBytes('\n')
		if err != nil && len(line) == 0 {
			if err == io.EOF {
				return
			}
			os.Exit(1)
		}

		var req workerReq
		if uerr := json.Unmarshal(line, &req); uerr != nil {
			resp, _ := json.Marshal(workerResp{ExitCode: 2, Output: []byte(uerr.Error() + "\n")})
			bw.Write(resp)
			bw.WriteByte('\n')
			bw.Flush()
			continue
		}

		pr, pw, perr := os.Pipe()
		if perr != nil {
			os.Exit(1)
		}
		var outBuf bytes.Buffer
		doneCh := make(chan struct{})
		go func() {
			_, _ = io.Copy(&outBuf, pr)
			_ = pr.Close()
			close(doneCh)
		}()

		os.Stdout = pw
		os.Stderr = pw
		log.SetOutput(pw)

		flag.CommandLine = flag.NewFlagSet(origArg0, flag.ContinueOnError)
		flag.CommandLine.SetOutput(pw)

		if req.Dir != "" {
			_ = os.Chdir(req.Dir)
		}
		os.Args = make([]string, 1+len(req.Args))
		os.Args[0] = origArg0
		copy(os.Args[1:], req.Args)

		code := runCompileOnce(archInit)
		resetAll()

		os.Stdout = ipcOut
		os.Stderr = ipcOut
		log.SetOutput(ipcOut)
		_ = pw.Close()
		<-doneCh

		resp, merr := json.Marshal(workerResp{
			ExitCode: code,
			Output:   outBuf.Bytes(),
		})
		if merr != nil {
			os.Exit(1)
		}
		bw.Write(resp)
		bw.WriteByte('\n')
		if ferr := bw.Flush(); ferr != nil {
			return
		}
	}
}
