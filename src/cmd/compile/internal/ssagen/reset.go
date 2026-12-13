// Copyright 2026 The Go Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package ssagen

import (
	"cmd/compile/internal/ssa"
	"cmd/internal/obj"
)

// Reset clears mutable package-level state between worker compilations.
func Reset() {
	Arch = ArchInfo{}
	globalMapInitLsyms = nil
	largeStackFrames = nil
	nowritebarrierrecCheck = nil
	ssaDump = ""
	ssaDir = ""
	ssaDumpStdout = false
	ssaDumpCFG = ""
	ssaDumpInlined = nil
	softFloatOps = nil
	deferType = nil
	BoundsCheckFunc = [ssa.BoundsKindCount]*obj.LSym{}
	ssaConfig = nil
	ssaCaches = nil
}
