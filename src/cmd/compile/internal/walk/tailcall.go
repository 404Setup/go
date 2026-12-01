// Copyright 2026 The Go Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package walk

import (
	"cmd/compile/internal/ir"
	"cmd/compile/internal/typecheck"
	"cmd/compile/internal/types"
	"cmd/internal/src"
)

// tailcallOptimize transforms direct self-tail calls inside w.curfunc into a
// loop back to the function prologue, eliminating stack frame allocation and
// call/return overhead for tail-recursive functions under -o2/-o3.
func (w *walkState) tailcallOptimize() {
	fn := w.curfunc
	if fn == nil || fn.Nname == nil || len(fn.Body) == 0 {
		return
	}
	if fn.HasDefer() || fn.NumDefers > 0 || fn.OClosure != nil || len(fn.ClosureVars) > 0 {
		return
	}
	if fn.Wrapper() || fn.Dupok() {
		return
	}
	ft := fn.Type()
	if ft == nil || ft.IsVariadic() {
		return
	}

	var resultVars []*ir.Name
	for _, n := range fn.Dcl {
		if n.Addrtaken() || n.IsClosureVar() || n.Esc() == ir.EscHeap {
			return
		}
		if n.Class == ir.PPARAMOUT && !ir.IsBlank(n) {
			resultVars = append(resultVars, n)
		}
	}

	if hasUnsafeTailCallAST(fn.Body) {
		return
	}

	label := w.autoLabel(".tailentry")
	voidFunc := ft.NumResults() == 0
	var params []*types.Field
	if recv := ft.Recv(); recv != nil {
		params = make([]*types.Field, 0, 1+len(ft.Params()))
		params = append(params, recv)
		params = append(params, ft.Params()...)
	} else {
		params = ft.Params()
	}

	tc := &tailCallRewriter{
		w:          w,
		fn:         fn,
		params:     params,
		resultVars: resultVars,
		label:      label,
		voidFunc:   voidFunc,
	}
	tc.rewriteList(&fn.Body, true)
	if !tc.changed {
		return
	}

	lblStmt := typecheck.Stmt(fn, ir.NewLabelStmt(fn.Pos(), label))
	newBody := make([]ir.Node, 0, len(fn.Body)+1)
	newBody = append(newBody, lblStmt)
	newBody = append(newBody, fn.Body...)
	fn.Body = newBody
}

func hasUnsafeTailCallAST(nodes ir.Nodes) bool {
	for _, n := range nodes {
		if n == nil {
			continue
		}
		unsafe := ir.Any(n, func(sub ir.Node) bool {
			for _, init := range sub.Init() {
				if hasUnsafeTailCallAST(ir.Nodes{init}) {
					return true
				}
			}
			switch sub.Op() {
			case ir.ODEFER, ir.ORECOVER, ir.OCLOSURE, ir.OTAILCALL:
				return true
			}
			return false
		})
		if unsafe {
			return true
		}
	}
	return false
}

type tailCallRewriter struct {
	w          *walkState
	fn         *ir.Func
	params     []*types.Field
	resultVars []*ir.Name
	label      *types.Sym
	voidFunc   bool
	changed    bool
}

func (tc *tailCallRewriter) rewriteList(stmts *ir.Nodes, atFuncEnd bool) {
	s := *stmts
	for i := 0; i < len(s); i++ {
		n := s[i]
		if n == nil {
			continue
		}
		isLast := atFuncEnd && i == len(s)-1

		switch n.Op() {
		case ir.ORETURN:
			ret := n.(*ir.ReturnStmt)
			if len(ret.Results) == 1 {
				if call, ok := ret.Results[0].(*ir.CallExpr); ok {
					if blk := tc.tryRewrite(ret.Pos(), call, ir.TakeInit(ret)); blk != nil {
						s[i] = blk
						tc.changed = true
						continue
					}
				}
			}

		case ir.OCALLFUNC:
			if tc.voidFunc {
				call := n.(*ir.CallExpr)
				followedByReturn := i+1 < len(s) && isEmptyReturn(s[i+1])
				if isLast || followedByReturn {
					if blk := tc.tryRewrite(call.Pos(), call, nil); blk != nil {
						s[i] = blk
						if followedByReturn {
							// Keep s[i+1] unreachable or drop redundant return.
							s[i+1] = typecheck.Stmt(tc.fn, ir.NewBlockStmt(s[i+1].Pos(), nil))
						}
						tc.changed = true
						continue
					}
				}
			}

		case ir.OBLOCK:
			blk := n.(*ir.BlockStmt)
			tc.rewriteList(&blk.List, isLast)

		case ir.OIF:
			nif := n.(*ir.IfStmt)
			tc.rewriteList(&nif.Body, isLast)
			tc.rewriteList(&nif.Else, isLast)

		case ir.OFOR:
			nfor := n.(*ir.ForStmt)
			tc.rewriteList(&nfor.Body, false)

		case ir.ORANGE:
			nrng := n.(*ir.RangeStmt)
			tc.rewriteList(&nrng.Body, false)

		case ir.OSWITCH:
			sw := n.(*ir.SwitchStmt)
			for _, c := range sw.Cases {
				fall, _ := endsInFallthrough(c.Body)
				caseTail := isLast && !fall
				tc.rewriteList(&c.Body, caseTail)
			}

		case ir.OSELECT:
			sel := n.(*ir.SelectStmt)
			for _, c := range sel.Cases {
				tc.rewriteList(&c.Body, isLast)
			}
		}
	}
	*stmts = s
}

func isEmptyReturn(n ir.Node) bool {
	if n == nil || n.Op() != ir.ORETURN {
		return false
	}
	ret := n.(*ir.ReturnStmt)
	return len(ret.Init()) == 0 && len(ret.Results) == 0
}

func (tc *tailCallRewriter) isDirectSelfCall(call *ir.CallExpr) bool {
	if call == nil || call.Op() != ir.OCALLFUNC || call.IsDDD || len(call.KeepAlive) != 0 || call.Fun == nil {
		return false
	}
	var callee *ir.Name
	switch call.Fun.Op() {
	case ir.ONAME:
		callee = call.Fun.(*ir.Name)
	case ir.OMETHEXPR:
		sel := call.Fun.(*ir.SelectorExpr)
		if len(sel.Init()) == 0 {
			callee = ir.MethodExprName(sel)
		}
	}
	if callee == nil || callee != tc.fn.Nname {
		return false
	}
	if len(call.Args) != len(tc.params) {
		return false
	}
	for i, arg := range call.Args {
		if arg == nil || !types.Identical(arg.Type(), tc.params[i].Type) {
			return false
		}
	}
	return true
}

func (tc *tailCallRewriter) tryRewrite(pos src.XPos, call *ir.CallExpr, extraInit ir.Nodes) *ir.BlockStmt {
	if !tc.isDirectSelfCall(call) {
		return nil
	}

	var stmts ir.Nodes
	stmts.Append(extraInit...)
	stmts.Append(ir.TakeInit(call)...)

	// Evaluate all call arguments into fresh temporaries first so
	// swapped/interdependent arguments preserve call-by-value semantics.
	tmps := make([]*ir.Name, len(call.Args))
	for i, arg := range call.Args {
		tmp := typecheck.TempAt(pos, tc.fn, tc.params[i].Type)
		stmts.Append(typecheck.Stmt(tc.fn, ir.NewDecl(pos, ir.ODCL, tmp)))
		stmts.Append(typecheck.Stmt(tc.fn, ir.NewAssignStmt(pos, tmp, arg)))
		tmps[i] = tmp
	}

	// Reassign non-blank formal parameters.
	for i, p := range tc.params {
		if p.Nname == nil {
			continue
		}
		pname := p.Nname.(*ir.Name)
		if ir.IsBlank(pname) {
			continue
		}
		stmts.Append(typecheck.Stmt(tc.fn, ir.NewAssignStmt(pos, pname, tmps[i])))
	}

	// Re-zero named result parameters so base-case naked returns on
	// subsequent iterations do not observe stale values from earlier iterations.
	for _, r := range tc.resultVars {
		stmts.Append(typecheck.Stmt(tc.fn, ir.NewAssignStmt(pos, r, nil)))
	}

	stmts.Append(typecheck.Stmt(tc.fn, ir.NewBranchStmt(pos, ir.OGOTO, tc.label)))
	return typecheck.Stmt(tc.fn, ir.NewBlockStmt(pos, stmts)).(*ir.BlockStmt)
}
