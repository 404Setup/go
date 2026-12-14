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
	var editStmts func([]ir.Node)
	editStmts = func(stmts []ir.Node) {
		var lastAssign *ir.AssignStmt
		for idx, st := range stmts {
			if _, isDecl := st.(*ir.Decl); isDecl {
				continue
			}
			if loop, ok := st.(*ir.ForStmt); ok {
				var preInit *ir.AssignStmt
				if len(loop.Init()) == 0 {
					preInit = lastAssign
				}
				if rep := reorderLoopWithInit(fn, loop, preInit); rep != nil {
					stmts[idx] = rep
					lastAssign = nil
					continue
				}
			}
			stmts[idx] = edit(st)
			if as, ok := stmts[idx].(*ir.AssignStmt); ok {
				lastAssign = as
			} else {
				lastAssign = nil
			}
		}
	}
	edit = func(n ir.Node) ir.Node {
		if n == nil {
			return nil
		}
		if loop, ok := n.(*ir.ForStmt); ok {
			if replacement := reorderLoopWithInit(fn, loop, nil); replacement != nil {
				return replacement
			}
			editStmts(loop.Body)
			return n
		}
		switch s := n.(type) {
		case *ir.BlockStmt:
			editStmts(s.List)
			return n
		case *ir.IfStmt:
			editStmts(s.Body)
			editStmts(s.Else)
			return n
		case *ir.CaseClause:
			editStmts(s.Body)
			return n
		}
		ir.EditChildren(n, edit)
		return n
	}
	editStmts(fn.Body)
}

func extractLoopFromStmts(stmts []ir.Node) (loop *ir.ForStmt, preInit *ir.AssignStmt, ok bool) {
	var rem []ir.Node
	for _, s := range stmts {
		if _, isDecl := s.(*ir.Decl); isDecl {
			continue
		}
		rem = append(rem, s)
	}
	if len(rem) == 1 {
		f, ok := rem[0].(*ir.ForStmt)
		return f, nil, ok
	}
	if len(rem) == 2 {
		as, ok1 := rem[0].(*ir.AssignStmt)
		f, ok2 := rem[1].(*ir.ForStmt)
		if ok1 && ok2 && len(f.Init()) == 0 {
			for _, n := range as.Init() {
				if d, ok := n.(*ir.Decl); !ok || d.Op() != ir.ODCL || d.X != as.X {
					return nil, nil, false
				}
			}
			return f, as, true
		}
	}
	return nil, nil, false
}

// countedLoop recognizes for i := lo; i < hi; i++ with a private int index.
func countedLoop(loop *ir.ForStmt) (index *ir.Name, init *ir.AssignStmt, lo, hi int64) {
	return countedLoopWithInit(loop, nil)
}

func countedLoopWithInit(loop *ir.ForStmt, preInit *ir.AssignStmt) (index *ir.Name, init *ir.AssignStmt, lo, hi int64) {
	if loop.Label != nil || loop.DistinctVars {
		return
	}
	if len(loop.Init()) == 1 {
		var ok bool
		init, ok = loop.Init()[0].(*ir.AssignStmt)
		if !ok {
			return nil, nil, 0, 0
		}
	} else if len(loop.Init()) == 0 && preInit != nil {
		init = preInit
	} else {
		return
	}
	if !init.Def || init.Y == nil || !ir.IsConst(init.Y, constant.Int) || len(init.Y.Init()) != 0 {
		return nil, nil, 0, 0
	}
	index, ok := init.X.(*ir.Name)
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
	postNode := loop.Post
	if blk, ok := postNode.(*ir.BlockStmt); ok && len(blk.List) == 1 && len(blk.Init()) == 0 {
		postNode = blk.List[0]
	}
	post, ok := postNode.(*ir.AssignOpStmt)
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
	return reorderLoopWithInit(fn, outer, nil)
}

func reorderLoopWithInit(fn *ir.Func, outer *ir.ForStmt, outerPreInit *ir.AssignStmt) ir.Node {
	inner, innerPreInit, ok := extractLoopFromStmts(outer.Body)
	if !ok {
		return nil
	}
	i, iinit, ilo, ihi := countedLoopWithInit(outer, outerPreInit)
	j, jinit, jlo, jhi := countedLoopWithInit(inner, innerPreInit)
	if i == nil || j == nil || i == j {
		return nil
	}

	// Try 3-nested matrix-multiply interchange + tiling before 2D interchange.
	if rep := reorderMatmul(fn, outer, inner, i, ilo, ihi, j, jlo, jhi); rep != nil {
		if outerPreInit != nil {
			pos := outer.Pos()
			endAssign := typecheck.Stmt(fn, ir.NewAssignStmt(pos, i, ir.NewInt(pos, ihi)))
			return typecheck.Stmt(fn, ir.NewBlockStmt(pos, []ir.Node{rep, endAssign}))
		}
		return rep
	}
	if outerPreInit != nil || innerPreInit != nil || len(outer.Body) != 1 {
		return nil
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
				pSize := p.Type().Elem().Size()
				for bIdx, q := range ptrs {
					if aIdx == bIdx || (bIdx < aIdx && writtenPtr[q]) {
						continue
					}
					qSize := q.Type().Elem().Size()
					guard = appendNonOverlapGuard(fn, pos, guard, p, pSize, q, qSize)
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
func appendNonOverlapGuard(fn *ir.Func, pos src.XPos, guard, p ir.Node, pSize int64, q ir.Node, qSize int64) ir.Node {
	if pSize <= 0 || qSize <= 0 {
		return guard
	}
	pU := typecheck.ConvNop(fn, p, types.Types[types.TUNSAFEPTR])
	qU := typecheck.ConvNop(fn, q, types.Types[types.TUNSAFEPTR])
	pI := typecheck.ConvNop(fn, pU, types.Types[types.TUINTPTR])
	qI := typecheck.ConvNop(fn, qU, types.Types[types.TUINTPTR])
	dPQ := typecheck.Expr(fn, ir.NewBinaryExpr(pos, ir.OSUB, pI, qI))
	dQP := typecheck.Expr(fn, ir.NewBinaryExpr(pos, ir.OSUB, qI, pI))
	ok1 := typecheck.Expr(fn, ir.NewBinaryExpr(pos, ir.OGE, dPQ, ir.NewInt(pos, qSize)))
	ok2 := typecheck.Expr(fn, ir.NewBinaryExpr(pos, ir.OGE, dQP, ir.NewInt(pos, pSize)))
	disj := typecheck.Expr(fn, ir.NewLogicalExpr(pos, ir.OANDAND, ok1, ok2))
	return appendCond(fn, pos, guard, disj)
}

func reorderMatmul(fn *ir.Func, outer, mid *ir.ForStmt, i *ir.Name, ilo, ihi int64, j *ir.Name, jlo, jhi int64) ir.Node {
	var inner *ir.ForStmt
	var sumVar *ir.Name
	var zeroC bool
	var cWriteStmt ir.Node

	onlyDeclInit := func(s ir.Node, nm *ir.Name) bool {
		for _, n := range s.Init() {
			d, ok := n.(*ir.Decl)
			if !ok || d.Op() != ir.ODCL || (nm != nil && d.X != nm) {
				return false
			}
		}
		return true
	}

	var nonDecls []ir.Node
	declaredInMid := make(map[*ir.Name]bool)
	for _, stmt := range mid.Body {
		if d, ok := stmt.(*ir.Decl); ok {
			if d.X == nil || d.X.Class != ir.PAUTO || d.X.Addrtaken() || d.X.IsClosureVar() {
				return nil
			}
			declaredInMid[d.X] = true
			continue
		}
		nonDecls = append(nonDecls, stmt)
	}

	var kPreInit *ir.AssignStmt
	switch len(nonDecls) {
	case 1:
		var ok bool
		inner, ok = nonDecls[0].(*ir.ForStmt)
		if !ok {
			return nil
		}
	case 2:
		if kInit, ok1 := nonDecls[0].(*ir.AssignStmt); ok1 {
			loopK, ok2 := nonDecls[1].(*ir.ForStmt)
			if !ok2 || !onlyDeclInit(kInit, nil) || len(loopK.Init()) != 0 {
				return nil
			}
			kPreInit = kInit
			inner = loopK
		} else if loopK, ok1 := nonDecls[0].(*ir.ForStmt); ok1 {
			writeC := nonDecls[1]
			if len(writeC.Init()) != 0 {
				return nil
			}
			var sv *ir.Name
			switch cw := writeC.(type) {
			case *ir.AssignStmt:
				sv, _ = cw.Y.(*ir.Name)
			case *ir.AssignOpStmt:
				sv, _ = cw.Y.(*ir.Name)
			}
			if sv == nil || !declaredInMid[sv] {
				return nil
			}
			inner = loopK
			sumVar = sv
			cWriteStmt = writeC
		} else {
			return nil
		}
	case 3, 4:
		initSum, ok1 := nonDecls[0].(*ir.AssignStmt)
		var loopK *ir.ForStmt
		var ok2 bool
		var writeC ir.Node
		if len(nonDecls) == 3 {
			loopK, ok2 = nonDecls[1].(*ir.ForStmt)
			writeC = nonDecls[2]
		} else {
			kInit, okK := nonDecls[1].(*ir.AssignStmt)
			loopK, ok2 = nonDecls[2].(*ir.ForStmt)
			writeC = nonDecls[3]
			if !okK || !onlyDeclInit(kInit, nil) || len(loopK.Init()) != 0 {
				return nil
			}
			kPreInit = kInit
		}
		if !ok1 || !ok2 || len(writeC.Init()) != 0 {
			return nil
		}
		sv, ok := initSum.X.(*ir.Name)
		if !ok || sv.Class != ir.PAUTO || sv.Addrtaken() || sv.IsClosureVar() || !onlyDeclInit(initSum, sv) {
			return nil
		}
		if len(initSum.Init()) > 0 {
			declaredInMid[sv] = true
		}
		if initSum.Y != nil && !isScalarZeroConst(initSum.Y) {
			return nil
		}
		if !declaredInMid[sv] && !initSum.Def {
			var usedOutside bool
			var checkOutside func(n ir.Node) bool
			checkOutside = func(n ir.Node) bool {
				if n == mid {
					return false
				}
				if nm, ok := n.(*ir.Name); ok && nm == sv {
					usedOutside = true
					return true
				}
				return false
			}
			for _, st := range fn.Body {
				if ir.Any(st, checkOutside) {
					break
				}
			}
			if usedOutside {
				return nil
			}
		}
		inner = loopK
		sumVar = sv
		cWriteStmt = writeC
	default:
		return nil
	}

	k, _, klo, khi := countedLoopWithInit(inner, kPreInit)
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
	if cRef.arrType.Size() <= 0 || aRef.arrType.Size() <= 0 || bRef.arrType.Size() <= 0 {
		return nil
	}
	// Static distinctness against a and b. Note a == b (e.g. A*A) is valid.
	if cRef.name == aRef.name || cRef.name == bRef.name {
		return nil
	}

	pos := outer.Pos()
	elemType := cRef.elem
	const tileSize = 32
	useTile := ihi-ilo >= tileSize && jhi-jlo >= tileSize && khi-klo >= tileSize

	var stmts ir.Nodes
	if useTile {
		sliceType := types.NewSlice(elemType)
		tileArrType := types.NewArray(elemType, tileSize)
		cRowType := types.NewPtr(cRef.arrType.Elem())
		aRowType := types.NewPtr(aRef.arrType.Elem())
		bRowType := types.NewPtr(bRef.arrType.Elem())

		mkTileBounds := func(lo, hi int64) (tVar *ir.Name, endVar *ir.Name, endStmt ir.Node) {
			tVar = typecheck.TempAt(pos, fn, i.Type())
			endVar = typecheck.TempAt(pos, fn, i.Type())
			add := typecheck.Expr(fn, ir.NewBinaryExpr(pos, ir.OADD, tVar, ir.NewInt(pos, tileSize)))
			if (hi-lo)%tileSize == 0 {
				endStmt = typecheck.Stmt(fn, ir.NewAssignStmt(pos, endVar, add))
				return tVar, endVar, endStmt
			}
			hiLit := ir.NewBasicLit(pos, i.Type(), constant.MakeInt64(hi))
			lim := ir.NewCallExpr(pos, ir.OMIN, nil, []ir.Node{add, hiLit})
			endStmt = typecheck.Stmt(fn, ir.NewAssignStmt(pos, endVar, lim))
			return tVar, endVar, endStmt
		}
		it, iLimit, iEndInit := mkTileBounds(ilo, ihi)
		jt, jLimit, jEndInit := mkTileBounds(jlo, jhi)

		jLenVar := typecheck.TempAt(pos, fn, j.Type())
		var jLenExpr ir.Node
		if (jhi-jlo)%tileSize == 0 {
			jLenExpr = ir.NewInt(pos, tileSize)
		} else {
			jLenExpr = typecheck.Expr(fn, ir.NewBinaryExpr(pos, ir.OSUB, jLimit, jt))
		}
		jLenInit := typecheck.Stmt(fn, ir.NewAssignStmt(pos, jLenVar, jLenExpr))

		ii := typecheck.TempAt(pos, fn, i.Type())
		kk := typecheck.TempAt(pos, fn, k.Type())
		cRow := typecheck.TempAt(pos, fn, cRowType)
		aRow := typecheck.TempAt(pos, fn, aRowType)
		cSlice := typecheck.TempAt(pos, fn, sliceType)
		cBuf := typecheck.TempAt(pos, fn, tileArrType)

		var cBase ir.Node = cRef.name
		if cRef.isPtr {
			cBase = typecheck.Expr(fn, ir.NewStarExpr(pos, cRef.name))
		}
		cRowElem := typecheck.Expr(fn, ir.NewIndexExpr(pos, cBase, ii))
		cRowAssign := typecheck.Stmt(fn, ir.NewAssignStmt(pos, cRow, typecheck.NodAddr(fn, cRowElem)))

		var aBase ir.Node = aRef.name
		if aRef.isPtr {
			aBase = typecheck.Expr(fn, ir.NewStarExpr(pos, aRef.name))
		}
		aRowElem := typecheck.Expr(fn, ir.NewIndexExpr(pos, aBase, ii))
		aRowAssign := typecheck.Stmt(fn, ir.NewAssignStmt(pos, aRow, typecheck.NodAddr(fn, aRowElem)))

		cRowDeref := typecheck.Expr(fn, ir.NewStarExpr(pos, cRow))
		cSliceAssign := typecheck.Stmt(fn, ir.NewAssignStmt(pos, cSlice,
			typecheck.Expr(fn, ir.NewSliceExpr(pos, ir.OSLICE, cRowDeref, jt, jLimit, nil))))

		var cBufInit ir.Node
		if zeroC {
			cBufInit = typecheck.Stmt(fn, ir.NewAssignStmt(pos, cBuf, nil))
		} else {
			lj := typecheck.TempAt(pos, fn, j.Type())
			cBufInit = typecheck.Stmt(fn, ir.NewForStmt(pos,
				ir.NewAssignStmt(pos, lj, ir.NewInt(pos, 0)),
				ir.NewBinaryExpr(pos, ir.OLT, lj, jLenVar),
				ir.NewAssignOpStmt(pos, ir.OADD, lj, ir.NewInt(pos, 1)),
				[]ir.Node{typecheck.Stmt(fn, ir.NewAssignStmt(pos,
					typecheck.Expr(fn, ir.NewIndexExpr(pos, cBuf, lj)),
					typecheck.Expr(fn, ir.NewIndexExpr(pos, cSlice, lj))))}, false))
		}

		// 4x k unrolled accumulation into cBuf[0:jLen].
		var kkStmts []ir.Node
		kkStmts = append(kkStmts, typecheck.Stmt(fn, ir.NewAssignStmt(pos, kk, ir.NewInt(pos, klo))))

		aVars := make([]*ir.Name, 4)
		bSlices := make([]*ir.Name, 4)
		var bBase ir.Node = bRef.name
		if bRef.isPtr {
			bBase = typecheck.Expr(fn, ir.NewStarExpr(pos, bRef.name))
		}
		aRowDeref := typecheck.Expr(fn, ir.NewStarExpr(pos, aRow))
		var unroll4Body []ir.Node
		for u := 0; u < 4; u++ {
			aVars[u] = typecheck.TempAt(pos, fn, elemType)
			bSlices[u] = typecheck.TempAt(pos, fn, sliceType)
			var kIdx ir.Node = kk
			if u > 0 {
				kIdx = typecheck.Expr(fn, ir.NewBinaryExpr(pos, ir.OADD, kk, ir.NewInt(pos, int64(u))))
			}
			aExpr := typecheck.Expr(fn, ir.NewIndexExpr(pos, aRowDeref, kIdx))
			unroll4Body = append(unroll4Body, typecheck.Stmt(fn, ir.NewAssignStmt(pos, aVars[u], aExpr)))

			bRowPtr := typecheck.NodAddr(fn, typecheck.Expr(fn, ir.NewIndexExpr(pos, bBase, kIdx)))
			bRowVar := typecheck.TempAt(pos, fn, bRowType)
			unroll4Body = append(unroll4Body, typecheck.Stmt(fn, ir.NewAssignStmt(pos, bRowVar, bRowPtr)))
			bRowDeref := typecheck.Expr(fn, ir.NewStarExpr(pos, bRowVar))
			unroll4Body = append(unroll4Body, typecheck.Stmt(fn, ir.NewAssignStmt(pos, bSlices[u],
				typecheck.Expr(fn, ir.NewSliceExpr(pos, ir.OSLICE, bRowDeref, jt, jLimit, nil)))))
		}
		uj := typecheck.TempAt(pos, fn, j.Type())
		var accExpr ir.Node = typecheck.Expr(fn, ir.NewIndexExpr(pos, cBuf, uj))
		for u := 0; u < 4; u++ {
			bVal := typecheck.Expr(fn, ir.NewIndexExpr(pos, bSlices[u], uj))
			term := typecheck.Expr(fn, ir.NewBinaryExpr(pos, ir.OMUL, aVars[u], bVal))
			accExpr = typecheck.Expr(fn, ir.NewBinaryExpr(pos, ir.OADD, accExpr, term))
		}
		unroll4Assign := typecheck.Stmt(fn, ir.NewAssignStmt(pos,
			typecheck.Expr(fn, ir.NewIndexExpr(pos, cBuf, uj)), accExpr))
		unroll4JLoop := typecheck.Stmt(fn, ir.NewForStmt(pos,
			ir.NewAssignStmt(pos, uj, ir.NewInt(pos, 0)),
			ir.NewBinaryExpr(pos, ir.OLT, uj, jLenVar),
			ir.NewAssignOpStmt(pos, ir.OADD, uj, ir.NewInt(pos, 1)),
			[]ir.Node{unroll4Assign}, false))
		unroll4Body = append(unroll4Body, unroll4JLoop)

		kk4Cond := typecheck.Expr(fn, ir.NewBinaryExpr(pos, ir.OLT,
			typecheck.Expr(fn, ir.NewBinaryExpr(pos, ir.OADD, kk, ir.NewInt(pos, 3))),
			ir.NewInt(pos, khi)))
		kk4Loop := typecheck.Stmt(fn, ir.NewForStmt(pos, nil, kk4Cond,
			ir.NewAssignOpStmt(pos, ir.OADD, kk, ir.NewInt(pos, 4)), unroll4Body, false))
		kkStmts = append(kkStmts, kk4Loop)

		if (khi-klo)%4 != 0 {
			aik := typecheck.TempAt(pos, fn, elemType)
			bRowVar := typecheck.TempAt(pos, fn, bRowType)
			bTailSlice := typecheck.TempAt(pos, fn, sliceType)
			aTailExpr := typecheck.Expr(fn, ir.NewIndexExpr(pos, aRowDeref, kk))
			bTailRowPtr := typecheck.NodAddr(fn, typecheck.Expr(fn, ir.NewIndexExpr(pos, bBase, kk)))
			bTailDeref := typecheck.Expr(fn, ir.NewStarExpr(pos, bRowVar))

			tj := typecheck.TempAt(pos, fn, j.Type())
			tailProd := typecheck.Expr(fn, ir.NewBinaryExpr(pos, ir.OMUL, aik,
				typecheck.Expr(fn, ir.NewIndexExpr(pos, bTailSlice, tj))))
			tailAcc := typecheck.Stmt(fn, ir.NewAssignOpStmt(pos, ir.OADD,
				typecheck.Expr(fn, ir.NewIndexExpr(pos, cBuf, tj)), tailProd))
			tailJLoop := typecheck.Stmt(fn, ir.NewForStmt(pos,
				ir.NewAssignStmt(pos, tj, ir.NewInt(pos, 0)),
				ir.NewBinaryExpr(pos, ir.OLT, tj, jLenVar),
				ir.NewAssignOpStmt(pos, ir.OADD, tj, ir.NewInt(pos, 1)),
				[]ir.Node{tailAcc}, false))
			kkTailLoop := typecheck.Stmt(fn, ir.NewForStmt(pos, nil,
				ir.NewBinaryExpr(pos, ir.OLT, kk, ir.NewInt(pos, khi)),
				ir.NewAssignOpStmt(pos, ir.OADD, kk, ir.NewInt(pos, 1)),
				[]ir.Node{
					typecheck.Stmt(fn, ir.NewAssignStmt(pos, aik, aTailExpr)),
					typecheck.Stmt(fn, ir.NewAssignStmt(pos, bRowVar, bTailRowPtr)),
					typecheck.Stmt(fn, ir.NewAssignStmt(pos, bTailSlice,
						typecheck.Expr(fn, ir.NewSliceExpr(pos, ir.OSLICE, bTailDeref, jt, jLimit, nil)))),
					tailJLoop,
				}, false))
			kkStmts = append(kkStmts, kkTailLoop)
		}

		sj := typecheck.TempAt(pos, fn, j.Type())
		cStoreLoop := typecheck.Stmt(fn, ir.NewForStmt(pos,
			ir.NewAssignStmt(pos, sj, ir.NewInt(pos, 0)),
			ir.NewBinaryExpr(pos, ir.OLT, sj, jLenVar),
			ir.NewAssignOpStmt(pos, ir.OADD, sj, ir.NewInt(pos, 1)),
			[]ir.Node{typecheck.Stmt(fn, ir.NewAssignStmt(pos,
				typecheck.Expr(fn, ir.NewIndexExpr(pos, cSlice, sj)),
				typecheck.Expr(fn, ir.NewIndexExpr(pos, cBuf, sj))))}, false))

		var iiBody []ir.Node
		iiBody = append(iiBody, cRowAssign, aRowAssign, cSliceAssign, cBufInit)
		iiBody = append(iiBody, kkStmts...)
		iiBody = append(iiBody, cStoreLoop)

		iiLoop := ir.NewForStmt(pos,
			ir.NewAssignStmt(pos, ii, it),
			ir.NewBinaryExpr(pos, ir.OLT, ii, iLimit),
			ir.NewAssignOpStmt(pos, ir.OADD, ii, ir.NewInt(pos, 1)),
			iiBody, false)
		jtLoop := ir.NewForStmt(pos,
			ir.NewAssignStmt(pos, jt, ir.NewInt(pos, jlo)),
			ir.NewBinaryExpr(pos, ir.OLT, jt, ir.NewInt(pos, jhi)),
			ir.NewAssignOpStmt(pos, ir.OADD, jt, ir.NewInt(pos, tileSize)),
			[]ir.Node{jEndInit, jLenInit, iiLoop}, false)
		itLoop := ir.NewForStmt(pos,
			ir.NewAssignStmt(pos, it, ir.NewInt(pos, ilo)),
			ir.NewBinaryExpr(pos, ir.OLT, it, ir.NewInt(pos, ihi)),
			ir.NewAssignOpStmt(pos, ir.OADD, it, ir.NewInt(pos, tileSize)),
			[]ir.Node{iEndInit, jtLoop}, false)
		stmts.Append(typecheck.Stmt(fn, itLoop))
	} else {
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

		ii := typecheck.TempAt(pos, fn, i.Type())
		kk := typecheck.TempAt(pos, fn, k.Type())
		jj := typecheck.TempAt(pos, fn, j.Type())
		aik := typecheck.TempAt(pos, fn, elemType)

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
			ir.NewAssignStmt(pos, jj, ir.NewInt(pos, jlo)),
			ir.NewBinaryExpr(pos, ir.OLT, jj, ir.NewInt(pos, jhi)),
			ir.NewAssignOpStmt(pos, ir.OADD, jj, ir.NewInt(pos, 1)),
			[]ir.Node{accStmt}, false)

		aIK := buildArray2DIndex(fn, pos, aRef.name, aRef.isPtr, ii, kk)
		aikAssign := typecheck.Stmt(fn, ir.NewAssignStmt(pos, aik, aIK))
		kkLoop := ir.NewForStmt(pos,
			ir.NewAssignStmt(pos, kk, ir.NewInt(pos, klo)),
			ir.NewBinaryExpr(pos, ir.OLT, kk, ir.NewInt(pos, khi)),
			ir.NewAssignOpStmt(pos, ir.OADD, kk, ir.NewInt(pos, 1)),
			[]ir.Node{aikAssign, bRowAssign, jjLoop}, false)

		iiLoop := ir.NewForStmt(pos,
			ir.NewAssignStmt(pos, ii, ir.NewInt(pos, ilo)),
			ir.NewBinaryExpr(pos, ir.OLT, ii, ir.NewInt(pos, ihi)),
			ir.NewAssignOpStmt(pos, ir.OADD, ii, ir.NewInt(pos, 1)),
			[]ir.Node{cRowAssign, kkLoop}, false)
		stmts.Append(typecheck.Stmt(fn, iiLoop))
	}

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
		guard = appendNonOverlapGuard(fn, pos, guard, cRef.name, cRef.arrType.Size(), aRef.name, aRef.arrType.Size())
	}
	if cRef.isPtr && bRef.isPtr {
		guard = appendNonOverlapGuard(fn, pos, guard, cRef.name, cRef.arrType.Size(), bRef.name, bRef.arrType.Size())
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
