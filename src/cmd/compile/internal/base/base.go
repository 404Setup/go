// Copyright 2009 The Go Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package base

import (
	"log"
	"os"
)

var atExitFuncs []func()

func AtExit(f func()) {
	atExitFuncs = append(atExitFuncs, f)
}

var WorkerMode bool

type WorkerExit struct {
	Code int
}

func Exit(code int) {
	for i := len(atExitFuncs) - 1; i >= 0; i-- {
		f := atExitFuncs[i]
		atExitFuncs = atExitFuncs[:i]
		f()
	}
	if WorkerMode {
		panic(WorkerExit{Code: code})
	}
	os.Exit(code)
}

// FatalLog logs an error message via the standard logger and exits cleanly.
func FatalLog(v ...any) {
	log.Print(v...)
	Exit(1)
}

// FatalLogf logs a formatted error message via the standard logger and exits cleanly.
func FatalLogf(format string, a ...any) {
	log.Printf(format, a...)
	Exit(1)
}

// To enable tracing support (-t flag), set EnableTrace to true.
const EnableTrace = false
