// Copyright 2015 The Go Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

// Package flags implements top-level flags and the usage message for the assembler.
package flags

import (
	"cmd/internal/obj"
	"cmd/internal/objabi"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

var (
	Debug      = new(bool)
	OutputFile = new(string)
	TrimPath   = new(string)
	Shared     = new(bool)
	Dynlink    = new(bool)
	Linkshared = new(bool)
	AllErrors  = new(bool)
	SymABIs    = new(bool)
	Importpath = new(string)
	Spectre    = new(string)
	Std        = new(bool)
)

var DebugFlags struct {
	CompressInstructions int    `help:"use compressed instructions when possible (if supported by architecture)"`
	MayMoreStack         string `help:"call named function before all stack growth checks"`
	PCTab                string `help:"print named pc-value table\nOne of: pctospadj, pctofile, pctoline, pctoinline, pctopcdata"`
}

var (
	D        MultiFlag
	I        MultiFlag
	PrintOut int
	DebugV   bool

	WorkerMode bool
)

// WorkerExit is panicked by Exit when WorkerMode is true so the worker loop
// can capture the exit code without terminating the process.
type WorkerExit struct {
	Code int
}

// Exit terminates the current assembly run with status code.
func Exit(code int) {
	if WorkerMode {
		panic(WorkerExit{Code: code})
	}
	os.Exit(code)
}

func init() {
	Reset()
}

// Reset restores all flag variables to their default values and registers them
// on flag.CommandLine.
func Reset() {
	*Debug = false
	*OutputFile = ""
	*TrimPath = ""
	*Shared = false
	*Dynlink = false
	*Linkshared = false
	*AllErrors = false
	*SymABIs = false
	*Importpath = obj.UnlinkablePkg
	*Spectre = ""
	*Std = false

	DebugFlags = struct {
		CompressInstructions int    `help:"use compressed instructions when possible (if supported by architecture)"`
		MayMoreStack         string `help:"call named function before all stack growth checks"`
		PCTab                string `help:"print named pc-value table\nOne of: pctospadj, pctofile, pctoline, pctoinline, pctopcdata"`
	}{
		CompressInstructions: 1,
	}

	D = nil
	I = nil
	PrintOut = 0
	DebugV = false

	flag.BoolVar(Debug, "debug", false, "dump instructions as they are parsed")
	flag.StringVar(OutputFile, "o", "", "output file; default foo.o for /a/b/c/foo.s as first argument")
	flag.StringVar(TrimPath, "trimpath", "", "remove prefix from recorded source file paths")
	flag.BoolVar(Shared, "shared", false, "generate code that can be linked into a shared library")
	flag.BoolVar(Dynlink, "dynlink", false, "support references to Go symbols defined in other shared libraries")
	flag.BoolVar(Linkshared, "linkshared", false, "generate code that will be linked against Go shared libraries")
	flag.BoolVar(AllErrors, "e", false, "no limit on number of errors reported")
	flag.BoolVar(SymABIs, "gensymabis", false, "write symbol ABI information to output file, don't assemble")
	flag.StringVar(Importpath, "p", obj.UnlinkablePkg, "set expected package import to path")
	flag.StringVar(Spectre, "spectre", "", "enable spectre mitigations in `list` (all, ret)")
	flag.BoolVar(Std, "std", false, "building standard library")

	flag.Var(&D, "D", "predefined symbol with optional simple value -D=identifier=value; can be set multiple times")
	flag.Var(&I, "I", "include directory; can be set multiple times")
	flag.BoolVar(&DebugV, "v", false, "print debug output")
	flag.Var(objabi.NewDebugFlag(&DebugFlags, nil), "d", "enable debugging settings; try -d help")
	objabi.AddVersionFlag() // -V
	objabi.Flagcount("S", "print assembly and machine code", &PrintOut)
}

// MultiFlag allows setting a value multiple times to collect a list, as in -I=dir1 -I=dir2.
type MultiFlag []string

func (m *MultiFlag) String() string {
	if len(*m) == 0 {
		return ""
	}
	return fmt.Sprint(*m)
}

func (m *MultiFlag) Set(val string) error {
	(*m) = append(*m, val)
	return nil
}

func Usage() {
	fmt.Fprintf(os.Stderr, "usage: asm [options] file.s ...\n")
	fmt.Fprintf(os.Stderr, "Flags:\n")
	flag.PrintDefaults()
	Exit(2)
}

func Parse() {
	if err := objabi.FlagparseErr(Usage); err != nil {
		Exit(2)
	}
	if flag.NArg() == 0 {
		flag.Usage()
	}

	// Flag refinement.
	if *OutputFile == "" {
		if flag.NArg() != 1 {
			flag.Usage()
		}
		input := filepath.Base(flag.Arg(0))
		input = strings.TrimSuffix(input, ".s")
		*OutputFile = fmt.Sprintf("%s.o", input)
	}
}
