// Copyright 2014 The Go Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"flag"
	"fmt"
	"internal/buildcfg"
	"io"
	"log"
	"os"
	"runtime/debug"

	"cmd/asm/internal/arch"
	"cmd/asm/internal/asm"
	"cmd/asm/internal/flags"
	"cmd/asm/internal/lex"

	"cmd/internal/bio"
	"cmd/internal/obj"
	"cmd/internal/objabi"
	"cmd/internal/telemetry/counter"
)

type workerReq struct {
	Dir  string   `json:"d"`
	Args []string `json:"a"`
}

type workerResp struct {
	ExitCode int    `json:"e"`
	Output   []byte `json:"o,omitempty"`
}

func main() {
	if os.Getenv("GOGC") == "" && os.Getenv("GOMEMLIMIT") == "" {
		debug.SetGCPercent(200)
		debug.SetMemoryLimit(128 << 20)
	}
	log.SetFlags(0)
	log.SetPrefix("asm: ")
	counter.Open()

	buildcfg.Check()
	if len(os.Args) == 2 && os.Args[1] == "-worker" {
		runWorker()
		return
	}
	assemble()
}

func runWorker() {
	flags.WorkerMode = true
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
		flags.Reset()

		if req.Dir != "" {
			_ = os.Chdir(req.Dir)
		}
		os.Args = make([]string, 1+len(req.Args))
		os.Args[0] = origArg0
		copy(os.Args[1:], req.Args)

		code := runAssembleOnce()

		os.Stdout = ipcOut
		os.Stderr = ipcOut
		log.SetOutput(ipcOut)
		_ = pw.Close()
		<-doneCh

		respBytes, merr := json.Marshal(workerResp{ExitCode: code, Output: outBuf.Bytes()})
		if merr != nil {
			os.Exit(1)
		}
		bw.Write(respBytes)
		bw.WriteByte('\n')
		if ferr := bw.Flush(); ferr != nil {
			os.Exit(1)
		}
	}
}

func runAssembleOnce() (exitCode int) {
	defer func() {
		if r := recover(); r != nil {
			if we, ok := r.(flags.WorkerExit); ok {
				exitCode = we.Code
				return
			}
			panic(r)
		}
	}()
	assemble()
	return 0
}

func assemble() {
	GOARCH := buildcfg.GOARCH

	flags.Parse()
	counter.Inc("asm/invocations")
	counter.CountFlags("asm/flag:", *flag.CommandLine)

	architecture := arch.Set(GOARCH, *flags.Shared || *flags.Dynlink)
	if architecture == nil {
		log.Printf("unrecognized architecture %s", GOARCH)
		flags.Exit(1)
	}
	ctxt := obj.Linknew(architecture.LinkArch)
	ctxt.CompressInstructions = flags.DebugFlags.CompressInstructions != 0
	ctxt.Debugasm = flags.PrintOut
	ctxt.Debugvlog = flags.DebugV
	ctxt.Flag_dynlink = *flags.Dynlink
	ctxt.Flag_linkshared = *flags.Linkshared
	ctxt.Flag_shared = *flags.Shared || *flags.Dynlink
	ctxt.Flag_maymorestack = flags.DebugFlags.MayMoreStack
	ctxt.Debugpcln = flags.DebugFlags.PCTab
	ctxt.IsAsm = true
	ctxt.Pkgpath = *flags.Importpath
	ctxt.Std = *flags.Std
	ctxt.DwTextCount = objabi.DummyDwarfFunctionCountForAssembler()
	switch *flags.Spectre {
	default:
		log.Printf("unknown setting -spectre=%s", *flags.Spectre)
		flags.Exit(2)
	case "":
		// nothing
	case "index":
		// known to compiler; ignore here so people can use
		// the same list with -gcflags=-spectre=LIST and -asmflags=-spectre=LIST
	case "all", "ret":
		ctxt.Retpoline = true
	}

	ctxt.Bso = bufio.NewWriter(os.Stdout)
	defer ctxt.Bso.Flush()

	architecture.Init(ctxt)

	// Create object file, write header.
	buf, err := bio.Create(*flags.OutputFile)
	if err != nil {
		log.Print(err)
		flags.Exit(1)
	}
	outClosed := false
	keepOut := false
	defer func() {
		if !outClosed {
			buf.Close()
		}
		if !keepOut {
			os.Remove(*flags.OutputFile)
		}
	}()

	if !*flags.SymABIs {
		buf.WriteString(objabi.HeaderString())
		fmt.Fprintf(buf, "!\n")
	}

	// Set macros for GOEXPERIMENTs so we can easily switch
	// runtime assembly code based on them.
	if objabi.LookupPkgSpecial(ctxt.Pkgpath).AllowAsmABI {
		for _, exp := range buildcfg.Experiment.Enabled() {
			flags.D = append(flags.D, "GOEXPERIMENT_"+exp)
		}
	}

	var ok, diag bool
	var failedFile string
	ctxt.DiagFunc = func(format string, args ...any) {
		diag = true
		log.Printf(format, args...)
	}
	for _, f := range flag.Args() {
		ok = assembleFile(ctxt, architecture, buf, f)
		if !ok {
			failedFile = f
			break
		}
	}
	if ok && !*flags.SymABIs {
		ctxt.NumberSyms()
		obj.WriteObjFile(ctxt, buf)
	}
	if !ok || diag {
		if failedFile != "" {
			log.Printf("assembly of %s failed", failedFile)
		} else {
			log.Print("assembly failed")
		}
		buf.Close()
		outClosed = true
		flags.Exit(1)
		return
	}
	keepOut = true
}

func assembleFile(ctxt *obj.Link, architecture *arch.Arch, buf *bio.Writer, f string) bool {
	lexer := lex.NewLexer(f)
	defer lexer.Close()
	parser := asm.NewParser(ctxt, architecture, lexer)
	if *flags.SymABIs {
		return parser.ParseSymABIs(buf)
	}
	pList := new(obj.Plist)
	var ok bool
	pList.Firstpc, ok = parser.Parse()
	// reports errors to parser.Errorf
	if ok {
		obj.Flushplist(ctxt, pList, nil)
	}
	return ok
}
