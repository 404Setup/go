// Copyright 2026 The Go Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package typecheck

import (
	"cmd/compile/internal/base"
	"cmd/compile/internal/ir"
)

// Reset clears mutable package-level state between worker compilations.
func Reset() {
	clear(autotmpnames)
	clear(typeSymIdx)
	dotlist = nil
	slist = nil
	Target = nil
	traceIndent = traceIndent[:0]
	clear(okforeq[:])
	clear(okforadd[:])
	clear(okforand[:])
	clear(okfornone[:])
	clear(okforbool[:])
	clear(okforcap[:])
	clear(okforlen[:])
	clear(okforarith[:])
	for i := range okfor {
		okfor[i] = nil
	}
	HaveInlineBody = func(fn *ir.Func) bool {
		base.Fatalf("HaveInlineBody not overridden")
		panic("unreachable")
	}
}
