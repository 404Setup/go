// Copyright 2026 The Go Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package inlheur

import "cmd/compile/internal/ir"

var savedAdjValues map[scoreAdjustTyp]int

func init() {
	savedAdjValues = make(map[scoreAdjustTyp]int, len(adjValues))
	for k, v := range adjValues {
		savedAdjValues[k] = v
	}
}

// Reset clears mutable package-level state between worker compilations.
func Reset() {
	fpmap = map[*ir.Func]fnInlHeur{}
	dumpBuffer = nil
	callSiteTab = nil
	scoreCallsCache = scoreCallsCacheType{}
	allCallSites = nil
	clear(adjValues)
	for k, v := range savedAdjValues {
		adjValues[k] = v
	}
}
