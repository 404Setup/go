// Copyright 2026 The Go Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package ssacompile

import (
	"testing"

	"cmd/compile/internal/ssa"
	"cmd/compile/internal/ssa/ssaop"
	"cmd/compile/internal/types"
)

func TestLoopVersionRejectsNestedCycleFromBoundsCheck(t *testing.T) {
	c := testConfig(t)
	fun := c.Fun("b0",
		Bloc("b0",
			Valu("mem", ssaop.OpInitMem, types.TypeMem, 0, nil),
			Valu("zero", ssaop.OpConst64, c.config.Types.Int64, 0, nil),
			Valu("one", ssaop.OpConst64, c.config.Types.Int64, 1, nil),
			Valu("max", ssaop.OpConst64, c.config.Types.Int64, 100, nil),
			Valu("bound", ssaop.OpConst64, c.config.Types.Int64, 50, nil),
			Valu("cond", ssaop.OpConstBool, c.config.Types.Bool, 1, nil),
			Goto("header")),
		Bloc("header",
			Valu("ind", ssaop.OpPhi, c.config.Types.Int64, 0, nil, "zero", "nxt"),
			Valu("nxt", ssaop.OpAdd64, c.config.Types.Int64, 0, nil, "ind", "one"),
			Valu("cmp", ssaop.OpLess64, c.config.Types.Bool, 0, nil, "ind", "max"),
			If("cmp", "innerHead", "exit")),
		Bloc("innerHead",
			If("cond", "innerLatch", "header")),
		Bloc("innerLatch",
			Valu("chk", ssaop.OpIsInBounds, c.config.Types.Bool, 0, nil, "ind", "bound"),
			If("chk", "innerHead", "panicBlk")),
		Bloc("panicBlk",
			Exit("mem")),
		Bloc("exit",
			Exit("mem")))

	CheckFunc(fun.f)
	iv := indVar{
		ind:   fun.values["ind"],
		nxt:   fun.values["nxt"],
		min:   fun.values["zero"],
		max:   fun.values["max"],
		entry: fun.blocks["innerHead"],
		step:  1,
	}
	budget := 1024
	done := make(map[*ssa.Block]bool)
	if versionLoop(fun.f, iv, &budget, done) {
		t.Fatal("versionLoop unexpectedly versioned loop with nested cycle leaving bounds-check block")
	}
}
