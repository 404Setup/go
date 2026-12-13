// Copyright 2026 The Go Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package ssacompile

import (
	"cmd/compile/internal/ssa"
	"cmd/compile/internal/ssa/ssaconfig"
)

var defaultPasses = passes

// Reset clears mutable package-level state between worker compilations.
func Reset() {
	passes = defaultPasses
	checkEnabled = false
	checkRandSeed = 0
	ssa.DebugPoset = false

	ssaconfig.IntrinsicsDebug = 0
	ssaconfig.IntrinsicsDisable = false
	ssaconfig.BuildDebug = 0
	ssaconfig.BuildTest = 0
	ssaconfig.BuildStats = 0
	clear(ssaconfig.BuildDump)
	clear(ssaconfig.GenssaDump)
}
