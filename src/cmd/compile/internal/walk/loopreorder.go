// Copyright 2026 The Go Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package walk

import (
	"cmd/compile/internal/base"
	"cmd/compile/internal/ir"
	"cmd/compile/internal/typecheck"
	"cmd/compile/internal/types"
	"cmd/internal/src"
	"go/constant"
)

// reorderLoops runs before order lowers array accesses and loop initializers.
func reorderLoops(fn *ir.Func) {
	var edit func(ir.Node) ir.Node
	edit = func(n ir.Node) ir.Node {
		if loop, ok := n.(*ir.ForStmt); ok {
			if replacement := reorderLoop(fn, loop); replacement != nil {
				return replacement
			}
		}
		ir.EditChildren(n, edit)
		return n
	}
	for i, n := range fn.Body {
		fn.Body[i] = edit(n)
	}
}

// countedLoop recognizes for i := lo; i < hi; i++ with a private int index.
func countedLoop(loop *ir.ForStmt) (index *ir.Name, init *ir.AssignStmt, lo, hi int64) {
	if loop.Label != nil || loop.DistinctVars || len(loop.Init()) != 1 {
		return
	}
	init, ok := loop.Init()[0].(*ir.AssignStmt)
	if !ok || !init.Def || !ir.IsConst(init.Y, constant.Int) || len(init.Y.Init()) != 0 {
		return nil, nil, 0, 0
	}
	index, ok = init.X.(*ir.Name)
	if !ok || index.Class != ir.PAUTO || index.Addrtaken() || index.IsClosureVar() || index.Type().Kind() != types.TINT {
		return nil, nil, 0, 0
	}
	// Only the index declaration may accompany its initialization.
	for _, n := range init.Init() {
		if d, ok := n.(*ir.Decl); !ok || d.Op() != ir.ODCL || d.X != index {
			return nil, nil, 0, 0
		}
	}
	cond, ok := loop.Cond.(*ir.BinaryExpr)
	if !ok || cond.Op() != ir.OLT || cond.X != index || len(cond.Init()) != 0 || !ir.IsConst(cond.Y, constant.Int) || len(cond.Y.Init()) != 0 {
		return nil, nil, 0, 0
	}
	post, ok := loop.Post.(*ir.AssignOpStmt)
	if !ok || len(post.Init()) != 0 || post.AsOp != ir.OADD || post.X != index || !ir.IsConst(post.Y, constant.Int) || len(post.Y.Init()) != 0 || ir.Int64Val(post.Y) != 1 {
		return nil, nil, 0, 0
	}
	lo, hi = ir.Int64Val(init.Y), ir.Int64Val(cond.Y)
	// Leave room for tile increments even on 32-bit targets.
	if lo < 0 || hi <= lo || hi > 1<<30 || hi-lo < 2 {
		return nil, nil, 0, 0
	}
	return index, init, lo, hi
}

type array2DRef struct {
	name    *ir.Name
	arrType *types.Type
	isPtr   bool
	idx1    ir.Node
	idx2    ir.Node
	elem    *types.Type
}

// matchArray2DAccess recognizes a[idx1][idx2] where a is [M][N]T or *[M][N]T
// with scalar integer or float element type T.
func matchArray2DAccess(n ir.Node) (ref array2DRef, ok bool) {
	x, ok := n.(*ir.IndexExpr)
	if !ok || x.Op() != ir.OINDEX || len(x.Init()) != 0 {
		return ref, false
	}
	y, ok := x.X.(*ir.IndexExpr)
	if !ok || y.Op() != ir.OINDEX || len(y.Init()) != 0 {
		return ref, false
	}
	baseExpr := y.X
	var isPtr bool
	if baseExpr.Op() == ir.ODEREF {
		star := baseExpr.(*ir.StarExpr)
		if len(star.Init()) != 0 {
			return ref, false
		}
		baseExpr = star.X
		isPtr = true
	}
	a, ok := baseExpr.(*ir.Name)
	if !ok || a.Addrtaken() || a.IsClosureVar() ||
		(a.Class != ir.PAUTO && a.Class != ir.PPARAM && a.Class != ir.PPARAMOUT) {
		return ref, false
	}
	arrType := a.Type()
	if isPtr {
		if !arrType.IsPtr() {
			return ref, false
		}
		arrType = arrType.Elem()
	} else if arrType.IsPtr() {
		isPtr = true
		arrType = arrType.Elem()
	}
	if !arrType.IsArray() || !arrType.Elem().IsArray() {
		return ref, false
	}
	if !x.Type().IsInteger() && !x.Type().IsFloat() {
		return ref, false
	}
	return array2DRef{
		name:    a,
		arrType: arrType,
		isPtr:   isPtr,
		idx1:    y.Index,
		idx2:    x.Index,
		elem:    x.Type(),
	}, true
}

func appendCond(fn *ir.Func, pos src.XPos, cond, clause ir.Node) ir.Node {
	if cond == nil {
		return clause
	}
	return typecheck.Expr(fn, ir.NewLogicalExpr(pos, ir.OANDAND, cond, clause))
}

func buildArray2DIndex(fn *ir.Func, pos src.XPos, name *ir.Name, isPtr bool, idx1, idx2 ir.Node) ir.Node {
	var base ir.Node = name
	if isPtr {
		base = typecheck.Expr(fn, ir.NewStarExpr(pos, name))
	}
	ix1 := typecheck.Expr(fn, ir.NewIndexExpr(pos, base, idx1))
	return typecheck.Expr(fn, ir.NewIndexExpr(pos, ix1, idx2))
}

func cloneReorderExpr(fn *ir.Func, n ir.Node, iOld, iNew, jOld, jNew *ir.Name) ir.Node {
	if n == nil {
		return nil
	}
	pos := n.Pos()
	switch n.Op() {
	case ir.OLITERAL:
		return ir.NewBasicLit(pos, n.Type(), n.Val())
	case ir.ONAME:
		nm := n.(*ir.Name)
		if nm == iOld {
			return iNew
		}
		if nm == jOld {
			return jNew
		}
		return nm
	case ir.OINDEX:
		ix := n.(*ir.IndexExpr)
		return typecheck.Expr(fn, ir.NewIndexExpr(pos,
			cloneReorderExpr(fn, ix.X, iOld, iNew, jOld, jNew),
			cloneReorderExpr(fn, ix.Index, iOld, iNew, jOld, jNew)))
	case ir.ODEREF:
		st := n.(*ir.StarExpr)
		return typecheck.Expr(fn, ir.NewStarExpr(pos, cloneReorderExpr(fn, st.X, iOld, iNew, jOld, jNew)))
	case ir.OADD, ir.OSUB, ir.OMUL, ir.OAND, ir.OOR, ir.OXOR, ir.OANDNOT:
		bx := n.(*ir.BinaryExpr)
		return typecheck.Expr(fn, ir.NewBinaryExpr(pos, bx.Op(),
			cloneReorderExpr(fn, bx.X, iOld, iNew, jOld, jNew),
			cloneReorderExpr(fn, bx.Y, iOld, iNew, jOld, jNew)))
	case ir.ONEG, ir.OPLUS, ir.OBITNOT:
		ux := n.(*ir.UnaryExpr)
		return typecheck.Expr(fn, ir.NewUnaryExpr(pos, ux.Op(), cloneReorderExpr(fn, ux.X, iOld, iNew, jOld, jNew)))
	case ir.OCONV, ir.OCONVNOP:
		cx := n.(*ir.ConvExpr)
		return typecheck.Expr(fn, ir.NewConvExpr(pos, cx.Op(), cx.Type(), cloneReorderExpr(fn, cx.X, iOld, iNew, jOld, jNew)))
	}
	base.FatalfAt(pos, "cloneReorderExpr: unexpected op %v", n.Op())
	return nil
}

func cloneReorderFor2D(fn *ir.Func, outer, inner *ir.ForStmt, i, j *ir.Name, ilo, ihi, jlo, jhi int64) (cOuter, cInner *ir.ForStmt, iNew *ir.Name, iInitNew *ir.AssignStmt, jNew *ir.Name, jInitNew *ir.AssignStmt) {
	iNew = typecheck.TempAt(outer.Pos(), fn, i.Type())
	jNew = typecheck.TempAt(inner.Pos(), fn, j.Type())
	var body ir.Nodes
	for _, n := range inner.Body {
		pos := n.Pos()
		switch n := n.(type) {
		case *ir.AssignStmt:
			body.Append(typecheck.Stmt(fn, ir.NewAssignStmt(pos,
				cloneReorderExpr(fn, n.X, i, iNew, j, jNew),
				cloneReorderExpr(fn, n.Y, i, iNew, j, jNew))))
		case *ir.AssignOpStmt:
			body.Append(typecheck.Stmt(fn, ir.NewAssignOpStmt(pos, n.AsOp,
				cloneReorderExpr(fn, n.X, i, iNew, j, jNew),
				cloneReorderExpr(fn, n.Y, i, iNew, j, jNew))))
		}
	}
	jInitNew = ir.NewAssignStmt(inner.Pos(), jNew, ir.NewInt(inner.Pos(), jlo))
	cInner = ir.NewForStmt(inner.Pos(),
		jInitNew,
		ir.NewBinaryExpr(inner.Pos(), ir.OLT, jNew, ir.NewInt(inner.Pos(), jhi)),
		ir.NewAssignOpStmt(inner.Pos(), ir.OADD, jNew, ir.NewInt(inner.Pos(), 1)),
		body, false)
	cInner = typecheck.Stmt(fn, cInner).(*ir.ForStmt)
	iInitNew = ir.NewAssignStmt(outer.Pos(), iNew, ir.NewInt(outer.Pos(), ilo))
	cOuter = ir.NewForStmt(outer.Pos(),
		iInitNew,
		ir.NewBinaryExpr(outer.Pos(), ir.OLT, iNew, ir.NewInt(outer.Pos(), ihi)),
		ir.NewAssignOpStmt(outer.Pos(), ir.OADD, iNew, ir.NewInt(outer.Pos(), 1)),
		[]ir.Node{cInner}, false)
	cOuter = typecheck.Stmt(fn, cOuter).(*ir.ForStmt)
	return cOuter, cInner, iNew, iInitNew, jNew, jInitNew
}

func reorderLoop(fn *ir.Func, outer *ir.ForStmt) ir.Node {
	if len(outer.Body) != 1 {
		return nil
	}
	inner, ok := outer.Body[0].(*ir.ForStmt)
	if !ok {
		return nil
	}
	i, iinit, ilo, ihi := countedLoop(outer)
	j, jinit, jlo, jhi := countedLoop(inner)
	if i == nil || j == nil || i == j {
		return nil
	}

	// Try 3-nested matrix-multiply interchange + tiling before 2D interchange.
	if rep := reorderMatmul(fn, outer, inner, i, ilo, ihi, j, jlo, jhi); rep != nil {
		return rep
	}

	orientations := make(map[*ir.Name]int)
	var ptrs []*ir.Name
	seenPtr := make(map[*ir.Name]bool)
	writtenPtr := make(map[*ir.Name]bool)
	row, column := false, false

	recordAccess := func(n ir.Node, isWrite bool) bool {
		ref, ok := matchArray2DAccess(n)
		if !ok {
			return false
		}
		orientation, first, second := 0, int64(0), int64(0)
		switch {
		case ref.idx1 == i && ref.idx2 == j:
			orientation, first, second = 1, ihi, jhi
		case ref.idx1 == j && ref.idx2 == i:
			orientation, first, second = 2, jhi, ihi
		default:
			return false
		}
		if first > ref.arrType.NumElem() || second > ref.arrType.Elem().NumElem() {
			return false // Reordering a bounds panic could change visible results.
		}
		if previous := orientations[ref.name]; previous != 0 && previous != orientation {
			return false
		}
		orientations[ref.name] = orientation
		row = row || orientation == 1
		column = column || orientation == 2
		if ref.isPtr {
			if !seenPtr[ref.name] {
				seenPtr[ref.name] = true
				ptrs = append(ptrs, ref.name)
			}
			if isWrite {
				writtenPtr[ref.name] = true
			}
		}
		return true
	}
	var pure func(ir.Node) bool
	pure = func(n ir.Node) bool {
		if n == nil || len(n.Init()) != 0 {
			return false
		}
		switch n.Op() {
		case ir.OLITERAL:
			return n.Type().IsInteger() || n.Type().IsFloat()
		case ir.ONAME:
			return n == i || n == j
		case ir.OINDEX:
			return recordAccess(n, false)
		case ir.OADD, ir.OSUB, ir.OMUL, ir.OAND, ir.OOR, ir.OXOR, ir.OANDNOT:
			x := n.(*ir.BinaryExpr)
			return pure(x.X) && pure(x.Y)
		case ir.ONEG, ir.OPLUS, ir.OBITNOT:
			return pure(n.(*ir.UnaryExpr).X)
		case ir.OCONV, ir.OCONVNOP:
			x := n.(*ir.ConvExpr)
			return (x.Type().IsInteger() || x.Type().IsFloat()) && pure(x.X)
		}
		return false
	}
	for _, n := range inner.Body {
		if len(n.Init()) != 0 {
			return nil
		}
		switch n := n.(type) {
		case *ir.AssignStmt:
			if !recordAccess(n.X, true) || !pure(n.Y) {
				return nil
			}
		case *ir.AssignOpStmt:
			switch n.AsOp {
			case ir.OADD, ir.OSUB, ir.OMUL, ir.OAND, ir.OOR, ir.OXOR, ir.OANDNOT:
			default:
				return nil
			}
			if !recordAccess(n.X, true) || !pure(n.Y) {
				return nil
			}
		default:
			return nil
		}
	}
	if !column {
		return nil
	}

	const tileSize = 32
	if row && (ihi-ilo < 2*tileSize || jhi-jlo < 2*tileSize) {
		return nil
	}

	// For pointer-to-array accesses, clone the loop for the fast branch so the
	// untouched original loop serves as the fallback on nil or pointer aliasing.
	workOuter, workInner := outer, inner
	wi, wiinit, wj, wjinit := i, iinit, j, jinit
	var guard ir.Node
	if len(ptrs) > 0 {
		pos := outer.Pos()
		for _, p := range ptrs {
			guard = appendCond(fn, pos, guard, typecheck.Expr(fn, ir.NewBinaryExpr(pos, ir.ONE, p, typecheck.NodNil())))
		}
		if len(ptrs) > 1 {
			for aIdx, p := range ptrs {
				if !writtenPtr[p] {
					continue
				}
				for bIdx, q := range ptrs {
					if aIdx == bIdx || (bIdx < aIdx && writtenPtr[q]) {
						continue
					}
					pPtr := typecheck.ConvNop(fn, p, types.Types[types.TUNSAFEPTR])
					qPtr := typecheck.ConvNop(fn, q, types.Types[types.TUNSAFEPTR])
					guard = appendCond(fn, pos, guard, typecheck.Expr(fn, ir.NewBinaryExpr(pos, ir.ONE, pPtr, qPtr)))
				}
			}
		}
		workOuter, workInner, wi, wiinit, wj, wjinit = cloneReorderFor2D(fn, outer, inner, i, j, ilo, ihi, jlo, jhi)
	}

	var transformed ir.Node
	if !row {
		workOuter.Body, workInner.Body = workInner.Body, ir.Nodes{workOuter}
		if base.Debug.LoopReorder != 0 {
			if guard == nil {
				base.WarnfAt(outer.Pos(), "Interchanged loops")
			} else {
				base.WarnfAt(outer.Pos(), "Interchanged guarded loops")
			}
		}
		transformed = workInner
	} else {
		// Keep both original bounds for partial tiles. min is computed once per
		// tile, and tile+tileSize cannot overflow by countedLoop's bound check.
		tile := func(loop *ir.ForStmt, index *ir.Name, init *ir.AssignStmt, lo, hi int64) *ir.ForStmt {
			pos := loop.Pos()
			start := typecheck.TempAt(pos, fn, index.Type())
			end := typecheck.TempAt(pos, fn, index.Type())
			add := ir.NewBinaryExpr(pos, ir.OADD, start, ir.NewInt(pos, tileSize))
			limit := ir.NewCallExpr(pos, ir.OMIN, nil, []ir.Node{add, loop.Cond.(*ir.BinaryExpr).Y})
			endInit := typecheck.Stmt(fn, ir.NewAssignStmt(pos, end, limit))
			init.Y = start
			loop.Cond.(*ir.BinaryExpr).Y = end
			tiled := ir.NewForStmt(pos,
				ir.NewAssignStmt(pos, start, ir.NewInt(pos, lo)),
				ir.NewBinaryExpr(pos, ir.OLT, start, ir.NewInt(pos, hi)),
				ir.NewAssignOpStmt(pos, ir.OADD, start, ir.NewInt(pos, tileSize)),
				[]ir.Node{endInit}, false)
			return tiled
		}
		itile := tile(workOuter, wi, wiinit, ilo, ihi)
		jtile := tile(workInner, wj, wjinit, jlo, jhi)
		itile.Body = append(itile.Body, jtile)
		jtile.Body = append(jtile.Body, workOuter)
		if base.Debug.LoopReorder != 0 {
			if guard == nil {
				base.WarnfAt(outer.Pos(), "Tiled loops (32x32)")
			} else {
				base.WarnfAt(outer.Pos(), "Tiled guarded loops (32x32)")
			}
		}
		transformed = typecheck.Stmt(fn, itile)
	}

	if guard == nil {
		return transformed
	}
	nif := ir.NewIfStmt(outer.Pos(), guard, []ir.Node{transformed}, []ir.Node{outer})
	return typecheck.Stmt(fn, nif)
}

func isScalarZeroConst(n ir.Node) bool {
	if n == nil {
		return false
	}
	if ir.IsConst(n, constant.Int) {
		v, ok := constant.Int64Val(n.Val())
		return ok && v == 0
	}
	if ir.IsConst(n, constant.Float) {
		return constant.Sign(n.Val()) == 0
	}
	return false
}

func matchMatmulProd(n ir.Node, i, j, k *ir.Name, elem *types.Type) (aRef, bRef array2DRef, ok bool) {
	if n == nil || n.Op() != ir.OMUL || len(n.Init()) != 0 {
		return aRef, bRef, false
	}
	mul := n.(*ir.BinaryExpr)
	r1, ok1 := matchArray2DAccess(mul.X)
	r2, ok2 := matchArray2DAccess(mul.Y)
	if !ok1 || !ok2 {
		return aRef, bRef, false
	}
	if !types.Identical(r1.elem, elem) || !types.Identical(r2.elem, elem) {
		return aRef, bRef, false
	}
	if r1.idx1 == i && r1.idx2 == k && r2.idx1 == k && r2.idx2 == j {
		return r1, r2, true
	}
	if r2.idx1 == i && r2.idx2 == k && r1.idx1 == k && r1.idx2 == j {
		return r2, r1, true
	}
	return aRef, bRef, false
}

// reorderMatmul optimizes 3-nested matrix multiplication:
//
//	for i := ilo; i < ihi; i++ {
//	    for j := jlo; j < jhi; j++ {
//	        for k := klo; k < khi; k++ {
//	            c[i][j] += a[i][k] * b[k][j]
//	        }
//	    }
//	}
//
// (and sum-accumulator variants sum := 0; for k { sum += a[i][k]*b[k][j] }; c[i][j] = sum)
// into a cache-tiled (it, jt, kt, ii, kk, jj) loop with a[ii][kk] hoisted out
// of the innermost jj loop. For fixed (ii, jj), updates still happen in strict
// ascending kk order, preserving IEEE-754 floating-point semantics.
func reorderMatmul(fn *ir.Func, outer, mid *ir.ForStmt, i *ir.Name, ilo, ihi int64, j *ir.Name, jlo, jhi int64) ir.Node {
	var inner *ir.ForStmt
	var sumVar *ir.Name
	var zeroC bool
	var cWriteStmt ir.Node

	switch len(mid.Body) {
	case 1:
		var ok bool
		inner, ok = mid.Body[0].(*ir.ForStmt)
		if !ok {
			return nil
		}
	case 3:
		initSum, ok1 := mid.Body[0].(*ir.AssignStmt)
		loopK, ok2 := mid.Body[1].(*ir.ForStmt)
		writeC := mid.Body[2]
		if !ok1 || !ok2 || len(initSum.Init()) != 0 || len(writeC.Init()) != 0 {
			return nil
		}
		sv, ok := initSum.X.(*ir.Name)
		if !ok || sv.Class != ir.PAUTO || sv.Addrtaken() || sv.IsClosureVar() || !isScalarZeroConst(initSum.Y) {
			return nil
		}
		inner = loopK
		sumVar = sv
		cWriteStmt = writeC
	default:
		return nil
	}

	k, _, klo, khi := countedLoop(inner)
	if k == nil || k == i || k == j || len(inner.Body) != 1 || len(inner.Body[0].Init()) != 0 {
		return nil
	}

	var cRef, aRef, bRef array2DRef
	if sumVar == nil {
		switch s := inner.Body[0].(type) {
		case *ir.AssignOpStmt:
			if s.AsOp != ir.OADD {
				return nil
			}
			cr, ok := matchArray2DAccess(s.X)
			if !ok {
				return nil
			}
			ar, br, ok := matchMatmulProd(s.Y, i, j, k, cr.elem)
			if !ok {
				return nil
			}
			cRef, aRef, bRef = cr, ar, br
		case *ir.AssignStmt:
			if s.Y == nil || s.Y.Op() != ir.OADD || len(s.Y.Init()) != 0 {
				return nil
			}
			cr, ok := matchArray2DAccess(s.X)
			if !ok {
				return nil
			}
			add := s.Y.(*ir.BinaryExpr)
			cr2, ok := matchArray2DAccess(add.X)
			if !ok || cr2.name != cr.name || cr2.idx1 != cr.idx1 || cr2.idx2 != cr.idx2 {
				return nil
			}
			ar, br, ok := matchMatmulProd(add.Y, i, j, k, cr.elem)
			if !ok {
				return nil
			}
			cRef, aRef, bRef = cr, ar, br
		default:
			return nil
		}
	} else {
		elem := sumVar.Type()
		if !elem.IsInteger() && !elem.IsFloat() {
			return nil
		}
		var prodNode ir.Node
		switch s := inner.Body[0].(type) {
		case *ir.AssignOpStmt:
			if s.AsOp != ir.OADD || s.X != sumVar {
				return nil
			}
			prodNode = s.Y
		case *ir.AssignStmt:
			if s.X != sumVar || s.Y == nil || s.Y.Op() != ir.OADD || len(s.Y.Init()) != 0 {
				return nil
			}
			add := s.Y.(*ir.BinaryExpr)
			if add.X != sumVar {
				return nil
			}
			prodNode = add.Y
		default:
			return nil
		}
		var ok bool
		aRef, bRef, ok = matchMatmulProd(prodNode, i, j, k, elem)
		if !ok {
			return nil
		}
		switch cw := cWriteStmt.(type) {
		case *ir.AssignStmt:
			if cw.Y != sumVar {
				return nil
			}
			cRef, ok = matchArray2DAccess(cw.X)
			if !ok {
				return nil
			}
			zeroC = true
		case *ir.AssignOpStmt:
			if cw.AsOp != ir.OADD || cw.Y != sumVar {
				return nil
			}
			cRef, ok = matchArray2DAccess(cw.X)
			if !ok {
				return nil
			}
		default:
			return nil
		}
	}

	if cRef.idx1 != i || cRef.idx2 != j || !types.Identical(cRef.elem, aRef.elem) {
		return nil
	}
	if ihi > cRef.arrType.NumElem() || jhi > cRef.arrType.Elem().NumElem() ||
		ihi > aRef.arrType.NumElem() || khi > aRef.arrType.Elem().NumElem() ||
		khi > bRef.arrType.NumElem() || jhi > bRef.arrType.Elem().NumElem() {
		return nil
	}
	// Static distinctness against a and b. Note a == b (e.g. A*A) is valid.
	if cRef.name == aRef.name || cRef.name == bRef.name {
		return nil
	}

	pos := outer.Pos()
	elemType := cRef.elem

	var stmts ir.Nodes
	if zeroC {
		zi := typecheck.TempAt(pos, fn, i.Type())
		zj := typecheck.TempAt(pos, fn, j.Type())
		cZeroLhs := buildArray2DIndex(fn, pos, cRef.name, cRef.isPtr, zi, zj)
		var zeroVal ir.Node
		if elemType.IsFloat() {
			zeroVal = ir.NewBasicLit(pos, elemType, constant.MakeFloat64(0))
		} else {
			zeroVal = ir.NewBasicLit(pos, elemType, constant.MakeInt64(0))
		}
		zAssign := typecheck.Stmt(fn, ir.NewAssignStmt(pos, cZeroLhs, zeroVal))
		zInner := ir.NewForStmt(pos,
			ir.NewAssignStmt(pos, zj, ir.NewInt(pos, jlo)),
			ir.NewBinaryExpr(pos, ir.OLT, zj, ir.NewInt(pos, jhi)),
			ir.NewAssignOpStmt(pos, ir.OADD, zj, ir.NewInt(pos, 1)),
			[]ir.Node{zAssign}, false)
		zOuter := ir.NewForStmt(pos,
			ir.NewAssignStmt(pos, zi, ir.NewInt(pos, ilo)),
			ir.NewBinaryExpr(pos, ir.OLT, zi, ir.NewInt(pos, ihi)),
			ir.NewAssignOpStmt(pos, ir.OADD, zi, ir.NewInt(pos, 1)),
			[]ir.Node{zInner}, false)
		stmts.Append(typecheck.Stmt(fn, zOuter))
	}

	const tileSize = 32
	useTile := ihi-ilo >= tileSize && jhi-jlo >= tileSize && khi-klo >= tileSize

	ii := typecheck.TempAt(pos, fn, i.Type())
	kk := typecheck.TempAt(pos, fn, k.Type())
	jj := typecheck.TempAt(pos, fn, j.Type())
	aik := typecheck.TempAt(pos, fn, elemType)

	var iStart, iLimit ir.Node = ir.NewInt(pos, ilo), ir.NewInt(pos, ihi)
	var jStart, jLimit ir.Node = ir.NewInt(pos, jlo), ir.NewInt(pos, jhi)
	var kStart, kLimit ir.Node = ir.NewInt(pos, klo), ir.NewInt(pos, khi)

	var it, jt, kt *ir.Name
	var iEndInit, jEndInit, kEndInit ir.Node
	if useTile {
		mkTileBounds := func(lo, hi int64) (tVar *ir.Name, endVar *ir.Name, endStmt ir.Node) {
			tVar = typecheck.TempAt(pos, fn, i.Type())
			endVar = typecheck.TempAt(pos, fn, i.Type())
			add := typecheck.Expr(fn, ir.NewBinaryExpr(pos, ir.OADD, tVar, ir.NewInt(pos, tileSize)))
			hiLit := ir.NewBasicLit(pos, i.Type(), constant.MakeInt64(hi))
			lim := ir.NewCallExpr(pos, ir.OMIN, nil, []ir.Node{add, hiLit})
			endStmt = typecheck.Stmt(fn, ir.NewAssignStmt(pos, endVar, lim))
			return tVar, endVar, endStmt
		}
		it, iLimit, iEndInit = mkTileBounds(ilo, ihi)
		jt, jLimit, jEndInit = mkTileBounds(jlo, jhi)
		kt, kLimit, kEndInit = mkTileBounds(klo, khi)
		iStart, jStart, kStart = it, jt, kt
	}

	cRowType := types.NewPtr(cRef.arrType.Elem())
	bRowType := types.NewPtr(bRef.arrType.Elem())
	cRow := typecheck.TempAt(pos, fn, cRowType)
	bRow := typecheck.TempAt(pos, fn, bRowType)

	var cBase ir.Node = cRef.name
	if cRef.isPtr {
		cBase = typecheck.Expr(fn, ir.NewStarExpr(pos, cRef.name))
	}
	cRowElem := typecheck.Expr(fn, ir.NewIndexExpr(pos, cBase, ii))
	cRowAssign := typecheck.Stmt(fn, ir.NewAssignStmt(pos, cRow, typecheck.NodAddr(fn, cRowElem)))

	var bBase ir.Node = bRef.name
	if bRef.isPtr {
		bBase = typecheck.Expr(fn, ir.NewStarExpr(pos, bRef.name))
	}
	bRowElem := typecheck.Expr(fn, ir.NewIndexExpr(pos, bBase, kk))
	bRowAssign := typecheck.Stmt(fn, ir.NewAssignStmt(pos, bRow, typecheck.NodAddr(fn, bRowElem)))

	cRowDeref := typecheck.Expr(fn, ir.NewStarExpr(pos, cRow))
	cIJ := typecheck.Expr(fn, ir.NewIndexExpr(pos, cRowDeref, jj))
	bRowDeref := typecheck.Expr(fn, ir.NewStarExpr(pos, bRow))
	bKJ := typecheck.Expr(fn, ir.NewIndexExpr(pos, bRowDeref, jj))
	prod := typecheck.Expr(fn, ir.NewBinaryExpr(pos, ir.OMUL, aik, bKJ))
	accStmt := typecheck.Stmt(fn, ir.NewAssignOpStmt(pos, ir.OADD, cIJ, prod))

	jjLoop := ir.NewForStmt(pos,
		ir.NewAssignStmt(pos, jj, jStart),
		ir.NewBinaryExpr(pos, ir.OLT, jj, jLimit),
		ir.NewAssignOpStmt(pos, ir.OADD, jj, ir.NewInt(pos, 1)),
		[]ir.Node{accStmt}, false)

	aIK := buildArray2DIndex(fn, pos, aRef.name, aRef.isPtr, ii, kk)
	aikAssign := typecheck.Stmt(fn, ir.NewAssignStmt(pos, aik, aIK))
	kkLoop := ir.NewForStmt(pos,
		ir.NewAssignStmt(pos, kk, kStart),
		ir.NewBinaryExpr(pos, ir.OLT, kk, kLimit),
		ir.NewAssignOpStmt(pos, ir.OADD, kk, ir.NewInt(pos, 1)),
		[]ir.Node{aikAssign, bRowAssign, jjLoop}, false)

	iiLoop := ir.NewForStmt(pos,
		ir.NewAssignStmt(pos, ii, iStart),
		ir.NewBinaryExpr(pos, ir.OLT, ii, iLimit),
		ir.NewAssignOpStmt(pos, ir.OADD, ii, ir.NewInt(pos, 1)),
		[]ir.Node{cRowAssign, kkLoop}, false)

	var kernel ir.Node
	if useTile {
		ktLoop := ir.NewForStmt(pos,
			ir.NewAssignStmt(pos, kt, ir.NewInt(pos, klo)),
			ir.NewBinaryExpr(pos, ir.OLT, kt, ir.NewInt(pos, khi)),
			ir.NewAssignOpStmt(pos, ir.OADD, kt, ir.NewInt(pos, tileSize)),
			[]ir.Node{kEndInit, iiLoop}, false)
		jtLoop := ir.NewForStmt(pos,
			ir.NewAssignStmt(pos, jt, ir.NewInt(pos, jlo)),
			ir.NewBinaryExpr(pos, ir.OLT, jt, ir.NewInt(pos, jhi)),
			ir.NewAssignOpStmt(pos, ir.OADD, jt, ir.NewInt(pos, tileSize)),
			[]ir.Node{jEndInit, ktLoop}, false)
		itLoop := ir.NewForStmt(pos,
			ir.NewAssignStmt(pos, it, ir.NewInt(pos, ilo)),
			ir.NewBinaryExpr(pos, ir.OLT, it, ir.NewInt(pos, ihi)),
			ir.NewAssignOpStmt(pos, ir.OADD, it, ir.NewInt(pos, tileSize)),
			[]ir.Node{iEndInit, jtLoop}, false)
		kernel = typecheck.Stmt(fn, itLoop)
	} else {
		kernel = typecheck.Stmt(fn, iiLoop)
	}
	stmts.Append(kernel)

	var guard ir.Node
	if cRef.isPtr {
		guard = appendCond(fn, pos, guard, typecheck.Expr(fn, ir.NewBinaryExpr(pos, ir.ONE, cRef.name, typecheck.NodNil())))
	}
	if aRef.isPtr {
		guard = appendCond(fn, pos, guard, typecheck.Expr(fn, ir.NewBinaryExpr(pos, ir.ONE, aRef.name, typecheck.NodNil())))
	}
	if bRef.isPtr {
		guard = appendCond(fn, pos, guard, typecheck.Expr(fn, ir.NewBinaryExpr(pos, ir.ONE, bRef.name, typecheck.NodNil())))
	}
	if cRef.isPtr && aRef.isPtr {
		cU := typecheck.ConvNop(fn, cRef.name, types.Types[types.TUNSAFEPTR])
		aU := typecheck.ConvNop(fn, aRef.name, types.Types[types.TUNSAFEPTR])
		guard = appendCond(fn, pos, guard, typecheck.Expr(fn, ir.NewBinaryExpr(pos, ir.ONE, cU, aU)))
	}
	if cRef.isPtr && bRef.isPtr {
		cU := typecheck.ConvNop(fn, cRef.name, types.Types[types.TUNSAFEPTR])
		bU := typecheck.ConvNop(fn, bRef.name, types.Types[types.TUNSAFEPTR])
		guard = appendCond(fn, pos, guard, typecheck.Expr(fn, ir.NewBinaryExpr(pos, ir.ONE, cU, bU)))
	}

	if base.Debug.LoopReorder != 0 {
		base.WarnfAt(outer.Pos(), "Tiled matmul loops")
	}

	if guard == nil {
		if len(stmts) == 1 {
			return stmts[0]
		}
		return typecheck.Stmt(fn, ir.NewBlockStmt(pos, stmts))
	}
	nif := ir.NewIfStmt(pos, guard, stmts, []ir.Node{outer})
	return typecheck.Stmt(fn, nif)
}
