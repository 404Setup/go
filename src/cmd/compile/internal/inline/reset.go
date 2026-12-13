// Copyright 2026 The Go Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package inline

import "cmd/compile/internal/ir"

// Reset clears mutable package-level state between worker compilations.
func Reset() {
	clear(candHotCalleeMap)
	clear(hasHotCall)
	clear(candHotEdgeMap)
	inlineHotCallSiteThresholdPercent = 0
	inlineCDFHotCallSiteThresholdPercent = float64(99)
	inlineHotMaxBudget = 2000
	inlgen = 0
	deferredInlSyms = nil
	SSADumpInline = func(*ir.Func) {}
}
