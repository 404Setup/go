// Copyright 2026 The Go Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package walk

import "cmd/compile/internal/types"

// Reset clears mutable package-level state between worker compilations.
// Must be called after types.Reset().
func Reset() {
	math_MulUintptr = &types.Sym{Pkg: types.NewPkg("internal/runtime/math", "math"), Name: "MulUintptr"}
	itabTypeField = nil
	interfaceSwitchGen = 0
	rtypeHashField = nil
	itabHashField = nil
	scase = nil
	typeAssertGen = 0
}
