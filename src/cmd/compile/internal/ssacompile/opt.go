// Copyright 2015 The Go Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package ssacompile

import (
	"cmd/compile/internal/ssa"
	"cmd/compile/internal/ssa/rewrite/divisible"
	"cmd/compile/internal/ssa/rewrite/divmod"
	"cmd/compile/internal/ssa/rewrite/generic"
)

// machine-independent optimization.
func opt(f *ssa.Func) {
	applyRewrite(f, generic.RewriteBlock, generic.RewriteValue, ssa.RemoveDeadValues)
}

func optChanged(f *ssa.Func) bool {
	return applyRewriteChanged(f, generic.RewriteBlock, generic.RewriteValue, ssa.RemoveDeadValues)
}

func divisiblePass(f *ssa.Func) {
	if !f.MayHaveIntDiv {
		return
	}
	applyRewrite(f, divisible.RewriteBlock, divisible.RewriteValue, ssa.RemoveDeadValues)
}

func divisiblePassChanged(f *ssa.Func) bool {
	if !f.MayHaveIntDiv {
		return false
	}
	return applyRewriteChanged(f, divisible.RewriteBlock, divisible.RewriteValue, ssa.RemoveDeadValues)
}

func divmodPass(f *ssa.Func) {
	if !f.MayHaveIntDiv {
		return
	}
	applyRewrite(f, divmod.RewriteBlock, divmod.RewriteValue, ssa.RemoveDeadValues)
}

func divmodPassChanged(f *ssa.Func) bool {
	if !f.MayHaveIntDiv {
		return false
	}
	return applyRewriteChanged(f, divmod.RewriteBlock, divmod.RewriteValue, ssa.RemoveDeadValues)
}
