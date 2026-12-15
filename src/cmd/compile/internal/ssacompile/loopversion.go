// Copyright 2026 The Go Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package ssacompile

import (
	"cmd/compile/internal/base"
	"cmd/compile/internal/ssa"
	"cmd/compile/internal/ssa/block"
	"cmd/compile/internal/ssa/ssaop"
	"cmd/compile/internal/types"
)

// o3LoopVersion duplicates counted upward loops that contain loop-invariant
// bounds checks (OpIsInBounds / OpIsSliceInBounds on iv+c vs invariant bound)
// under a dominating preheader guard. The fast version eliminates all proven
// bounds checks so subsequent passes (vectorization, unrolling, fusion) see a
// clean straight-line loop body, while the slow fallback preserves exact
// side effects and panic indices.
func o3LoopVersion(f *ssa.Func) {
	if !base.Flag.O3 {
		return
	}
	budget := 512
	versionedHeaders := make(map[*ssa.Block]bool)
	for _, iv := range findIndVar(f) {
		if versionedHeaders[iv.ind.Block] {
			continue
		}
		if versionLoop(f, iv, &budget, versionedHeaders) {
			versionedHeaders[iv.ind.Block] = true
		}
		if budget <= 0 {
			break
		}
	}
	if len(versionedHeaders) > 0 {
		deadcode(f)
		fuseLate(f)
	}
}

type versionedBoundCheck struct {
	block     *ssa.Block
	ctrl      *ssa.Value
	bound     *ssa.Value
	need      int64 // require uint(max) + need <= uint(bound) (when need >= 0), else need == -1
	needHoist bool
}

func decomposeIndOffset(v *ssa.Value, iv indVar) (off int64, ok bool) {
	unwrapExt := func(x *ssa.Value) *ssa.Value {
		if x.Op == ssaop.OpSignExt32to64 || x.Op == ssaop.OpZeroExt32to64 {
			return x.Args[0]
		}
		return x
	}
	u := unwrapExt(v)
	if u == iv.ind {
		return 0, true
	}
	if u == iv.nxt {
		switch u.Op {
		case ssaop.OpAdd64, ssaop.OpAdd32:
			if iv.step >= 0 && iv.step <= 64 {
				return iv.step, true
			}
		}
	}
	switch u.Op {
	case ssaop.OpAdd64, ssaop.OpAdd32:
		a, b := unwrapExt(u.Args[0]), unwrapExt(u.Args[1])
		if a == iv.ind && b.IsGenericIntConst() && b.AuxInt >= -64 && b.AuxInt <= 64 {
			return b.AuxInt, true
		}
		if b == iv.ind && a.IsGenericIntConst() && a.AuxInt >= -64 && a.AuxInt <= 64 {
			return a.AuxInt, true
		}
	case ssaop.OpSub64, ssaop.OpSub32:
		a, b := unwrapExt(u.Args[0]), u.Args[1]
		if a == iv.ind && b.IsGenericIntConst() && b.AuxInt >= -64 && b.AuxInt <= 64 {
			return -b.AuxInt, true
		}
	}
	return 0, false
}

func isKnownNonNegBound(v *ssa.Value) bool {
	switch v.Op {
	case ssaop.OpSliceLen, ssaop.OpSliceCap, ssaop.OpStringLen:
		return true
	case ssaop.OpConst64, ssaop.OpConst32, ssaop.OpConst16, ssaop.OpConst8:
		return v.AuxInt >= 0
	}
	return false
}

func isPanicExitSubgraph(start *ssa.Block, inside, exitBlock *ssa.Block, loopBlocks map[*ssa.Block]bool) ([]*ssa.Block, bool) {
	if start == exitBlock || loopBlocks[start] {
		return nil, false
	}
	seen := map[*ssa.Block]bool{start: true}
	q := []*ssa.Block{start}
	for i := 0; i < len(q); i++ {
		b := q[i]
		if len(q) > 8 || b == exitBlock || b == inside || loopBlocks[b] {
			return nil, false
		}
		switch b.Kind {
		case block.BlockExit:
			if len(b.Succs) != 0 {
				return nil, false
			}
		case block.BlockPlain:
			if len(b.Succs) != 1 {
				return nil, false
			}
			s := b.Succs[0].B
			if !seen[s] {
				seen[s] = true
				q = append(q, s)
			}
		default:
			return nil, false
		}
	}
	return q, true
}

func versionLoop(f *ssa.Func, iv indVar, budget *int, done map[*ssa.Block]bool) bool {
	if iv.flags&indVarDownward != 0 || iv.step <= 0 {
		return false
	}
	if iv.ind.Type.Size() != 8 && iv.ind.Type.Size() != 4 {
		return false
	}
	is64 := iv.ind.Type.Size() == 8
	if is64 && f.Config.PtrSize != 8 {
		return false
	}

	header := iv.ind.Block
	if header.Kind != block.BlockIf || len(header.Preds) != 2 || len(header.Succs) != 2 {
		return false
	}
	bodyEdge := 0
	if header.Succs[0].B != iv.entry {
		bodyEdge = 1
		if header.Succs[1].B != iv.entry {
			return false
		}
	}
	exitEdge := 1 - bodyEdge
	exitBlock := header.Succs[exitEdge].B
	exitPredIdx := header.Succs[exitEdge].I
	if exitBlock == header {
		return false
	}

	// Collect single-entry loop body blocks; panic branches of bounds checks are tracked separately.
	inside := map[*ssa.Block]bool{header: true}
	panicSet := map[*ssa.Block]bool{}
	blocks := []*ssa.Block{header}
	matched := make(map[*ssa.Block]versionedBoundCheck)
	var orderedChecks []versionedBoundCheck
	totalVals := 0
	var boundSize int64
	var minReqLo int64
	var maxNeed int64

	order := make([]int32, f.NumBlocks())
	ssa.PostorderWithNumbering(f, order)
	maxInc := iv.flags&indVarMaxInc != 0

	for i := 0; i < len(blocks); i++ {
		b := blocks[i]
		totalVals += len(b.Values)
		if len(blocks) > 16 || totalVals > 128 || totalVals > *budget {
			return false
		}
		if b != header {
			if b.Kind != block.BlockPlain && b.Kind != block.BlockIf {
				return false
			}
		}

		// Inspect bounds checks on non-header BlockIfs.
		if b != header && b.Kind == block.BlockIf && b.NumControls() == 1 && b.Controls[0] != nil {
			ctrl := b.Controls[0]
			if ctrl.Op == ssaop.OpIsInBounds || ctrl.Op == ssaop.OpIsSliceInBounds {
				if ctrl.Uses != 1 || len(ctrl.Args) != 2 {
					return false
				}
				idxSize := ctrl.Args[0].Type.Size()
				bSize := ctrl.Args[1].Type.Size()
				if idxSize != bSize || (idxSize != iv.ind.Type.Size() && !(iv.ind.Type.Size() == 4 && idxSize == 8 && f.Config.PtrSize == 8)) {
					return false
				}
				if boundSize == 0 {
					boundSize = bSize
				} else if boundSize != bSize {
					return false
				}
				off, ok := decomposeIndOffset(ctrl.Args[0], iv)
				if !ok {
					return false
				}
				if -off > minReqLo {
					minReqLo = -off
				}
				bound := ctrl.Args[1]
				pBlocks, ok := isPanicExitSubgraph(b.Succs[1].B, header, exitBlock, inside)
				if !ok {
					return false
				}
				for _, pb := range pBlocks {
					panicSet[pb] = true
				}
				isSlice := ctrl.Op == ssaop.OpIsSliceInBounds
				delta := off
				if !maxInc {
					delta--
				}
				need := delta
				if !isSlice {
					need++
				}
				if need > maxNeed {
					maxNeed = need
				}
				vc := versionedBoundCheck{
					block: b,
					ctrl:  ctrl,
					bound: bound,
					need:  need,
				}
				matched[b] = vc
				orderedChecks = append(orderedChecks, vc)

				s0 := b.Succs[0].B
				if s0 == exitBlock || panicSet[s0] {
					return false
				}
				if s0 != header {
					// Reject nested internal cycles inside the loop body.
					if order[s0.ID] >= order[b.ID] {
						return false
					}
					if !inside[s0] {
						inside[s0] = true
						blocks = append(blocks, s0)
					}
				}
				continue
			}
		}

		succs := b.Succs
		if b == header {
			succs = succs[bodyEdge : bodyEdge+1]
		}
		for _, e := range succs {
			s := e.B
			if s == exitBlock || panicSet[s] {
				return false
			}
			if s == header {
				continue
			}
			// Reject nested internal cycles inside the loop body.
			if b != header && order[s.ID] >= order[b.ID] {
				return false
			}
			if !inside[s] {
				inside[s] = true
				blocks = append(blocks, s)
			}
		}
	}

	if len(orderedChecks) == 0 || len(orderedChecks) > 8 {
		return false
	}

	// Verify initial lower bound can be proven >= minReqLo (0 when all offsets >= 0).
	needMinNonNegCheck := false
	if iv.min.IsGenericIntConst() {
		lo := iv.min.AuxInt
		if iv.flags&indVarMinExc != 0 {
			if lo >= maxSignedValue(iv.ind.Type) || lo+1 < minReqLo {
				return false
			}
		} else if lo < minReqLo {
			return false
		}
	} else {
		if iv.flags&indVarMinExc != 0 {
			return false
		}
		needMinNonNegCheck = true
	}

	// Verify header predecessors (one external entry, one internal backedge).
	backIdx := -1
	for k, e := range header.Preds {
		if inside[e.B] {
			if backIdx != -1 {
				return false
			}
			backIdx = k
		}
	}
	if backIdx == -1 {
		return false
	}
	entryIdx := 1 - backIdx
	if inside[header.Preds[entryIdx].B] || panicSet[header.Preds[entryIdx].B] {
		return false
	}

	// Verify all non-header loop blocks only have predecessors inside the loop.
	for _, b := range blocks {
		if b == header {
			continue
		}
		for _, e := range b.Preds {
			if !inside[e.B] {
				return false
			}
		}
	}

	// Verify iv.max and every check bound are invariant (defined outside inside/panicSet)
	// or hoistable SliceLen/SliceCap/StringLen.
	if inside[iv.max.Block] || panicSet[iv.max.Block] {
		return false
	}
	if needMinNonNegCheck && (inside[iv.min.Block] || panicSet[iv.min.Block]) {
		return false
	}
	for idx := range orderedChecks {
		b := orderedChecks[idx].bound
		if inside[b.Block] {
			if (b.Op == ssaop.OpSliceLen || b.Op == ssaop.OpSliceCap || b.Op == ssaop.OpStringLen) &&
				len(b.Args) == 1 && !inside[b.Args[0].Block] && !panicSet[b.Args[0].Block] {
				orderedChecks[idx].needHoist = true
				continue
			}
			return false
		}
		if panicSet[b.Block] {
			return false
		}
	}

	// When exitBlock has multiple predecessors, ensure loop-defined values are only used
	// by exitBlock's OpPhi on the edge coming from header.
	multiExitPred := len(exitBlock.Preds) > 1
	for _, b := range f.Blocks {
		if inside[b] || panicSet[b] {
			continue
		}
		for _, v := range b.Values {
			if b == exitBlock && v.Op == ssaop.OpPhi {
				for k, arg := range v.Args {
					if k != exitPredIdx && inside[arg.Block] {
						return false
					}
				}
				continue
			}
			for _, arg := range v.Args {
				if inside[arg.Block] {
					if multiExitPred {
						return false
					}
				}
			}
		}
		for _, cv := range b.ControlValues() {
			if inside[cv.Block] && multiExitPred {
				return false
			}
		}
	}

	// Select comparison ops for the bound width (64-bit if either iv.ind or bound is 64-bit).
	cmp64 := boundSize == 8
	var leqSInd, leqS, leqU, subOp ssaop.Op
	var indIntType, intType, uintType *types.Type
	if is64 {
		leqSInd = ssaop.OpLeq64
		indIntType = f.Config.Types.Int64
	} else {
		leqSInd = ssaop.OpLeq32
		indIntType = f.Config.Types.Int32
	}
	if cmp64 {
		leqS = ssaop.OpLeq64
		leqU = ssaop.OpLeq64U
		subOp = ssaop.OpSub64
		intType = f.Config.Types.Int64
		uintType = f.Config.Types.UInt64
	} else {
		leqS = ssaop.OpLeq32
		leqU = ssaop.OpLeq32U
		subOp = ssaop.OpSub32
		intType = f.Config.Types.Int32
		uintType = f.Config.Types.UInt32
	}
	makeIntConst := func(t *types.Type, c int64) *ssa.Value {
		if cmp64 {
			return f.ConstInt64(t, c)
		}
		return f.ConstInt32(t, int32(c))
	}
	makeIndConst := func(t *types.Type, c int64) *ssa.Value {
		if is64 {
			return f.ConstInt64(t, c)
		}
		return f.ConstInt32(t, int32(c))
	}
	boolType := f.Config.Types.Bool

	// Build entry gate block and guard check blocks.
	entryPred := header.Preds[entryIdx]
	preB, preI := entryPred.B, entryPred.I

	entryGate := f.NewBlock(block.BlockPlain)
	entryGate.Pos = header.Pos
	slowPre := f.NewBlock(block.BlockPlain)
	slowPre.Pos = header.Pos

	maxVal := iv.max
	if !is64 && cmp64 {
		maxVal = entryGate.NewValue1(header.Pos, ssaop.OpSignExt32to64, intType, iv.max)
	}

	// Deduplicate identical (bound, need) checks and hoist any inside-loop SliceLen.
	hoistedBounds := make(map[*ssa.Value]*ssa.Value)
	resolveBound := func(vc versionedBoundCheck) *ssa.Value {
		if !vc.needHoist {
			return vc.bound
		}
		if hb := hoistedBounds[vc.bound]; hb != nil {
			return hb
		}
		hb := entryGate.NewValue1(vc.bound.Pos, vc.bound.Op, vc.bound.Type, vc.bound.Args[0])
		hoistedBounds[vc.bound] = hb
		return hb
	}

	var condBlocks []*ssa.Block
	makeCheckBlock := func(condFn func(cb *ssa.Block) *ssa.Value) {
		cb := f.NewBlock(block.BlockIf)
		cb.Pos = header.Pos
		cb.Likely = ssa.BranchLikely
		cb.SetControl(condFn(cb))
		condBlocks = append(condBlocks, cb)
	}

	if needMinNonNegCheck {
		reqLo := minReqLo
		makeCheckBlock(func(cb *ssa.Block) *ssa.Value {
			minReq := makeIndConst(indIntType, reqLo)
			return cb.NewValue2(header.Pos, leqSInd, boolType, minReq, iv.min)
		})
	}
	if !is64 && maxNeed > 0 {
		maxSafe := maxSignedValue(iv.ind.Type) - maxNeed
		makeCheckBlock(func(cb *ssa.Block) *ssa.Value {
			lim := makeIndConst(indIntType, maxSafe)
			return cb.NewValue2(header.Pos, leqSInd, boolType, iv.max, lim)
		})
	}

	type checkKey struct {
		bound *ssa.Value
		need  int64
	}
	seenCheck := make(map[checkKey]bool)
	seenNonNegBound := make(map[*ssa.Value]bool)

	for _, vc := range orderedChecks {
		b := resolveBound(vc)
		effNeed := vc.need
		if effNeed < 0 {
			// Be conservatively sound for SliceInBounds / negative offsets:
			// checking max <= bound avoids MaxInt64+1 overflow corner cases.
			effNeed = 0
		}
		if !isKnownNonNegBound(vc.bound) && !seenNonNegBound[b] {
			seenNonNegBound[b] = true
			bnd := b
			makeCheckBlock(func(cb *ssa.Block) *ssa.Value {
				zero := makeIntConst(intType, 0)
				return cb.NewValue2(header.Pos, leqS, boolType, zero, bnd)
			})
		}
		key := checkKey{bound: b, need: effNeed}
		if seenCheck[key] {
			continue
		}
		seenCheck[key] = true

		if effNeed == 0 {
			bnd := b
			makeCheckBlock(func(cb *ssa.Block) *ssa.Value {
				return cb.NewValue2(header.Pos, leqU, boolType, maxVal, bnd)
			})
		} else {
			// Guard uint(bound) >= uint(effNeed) before uint(max) <= uint(bound) - uint(effNeed).
			bnd := b
			req := effNeed
			makeCheckBlock(func(cb *ssa.Block) *ssa.Value {
				c := makeIntConst(uintType, req)
				return cb.NewValue2(header.Pos, leqU, boolType, c, bnd)
			})
			makeCheckBlock(func(cb *ssa.Block) *ssa.Value {
				c := makeIntConst(uintType, req)
				lim := cb.NewValue2(header.Pos, subOp, intType, bnd, c)
				return cb.NewValue2(header.Pos, leqU, boolType, maxVal, lim)
			})
		}
	}

	if len(condBlocks) == 0 {
		// Safety guard: should not happen because len(orderedChecks) > 0.
		return false
	}

	// Allocate cloned fast blocks and exit merge blocks.
	clonedBlock := make(map[*ssa.Block]*ssa.Block, len(blocks))
	for _, b := range blocks {
		kind := b.Kind
		likely := b.Likely
		if _, isChk := matched[b]; isChk {
			kind = block.BlockPlain
			likely = ssa.BranchUnknown
		}
		nb := f.NewBlock(kind)
		nb.Pos = b.Pos
		nb.Likely = likely
		nb.Preds = make([]ssa.Edge, len(b.Preds))
		clonedBlock[b] = nb
	}
	fastHeader := clonedBlock[header]
	fastExit := f.NewBlock(block.BlockPlain)
	fastExit.Pos = header.Pos
	slowExit := f.NewBlock(block.BlockPlain)
	slowExit.Pos = header.Pos
	mergeBlock := f.NewBlock(block.BlockPlain)
	mergeBlock.Pos = exitBlock.Pos

	// Wire entryGate -> condBlocks -> (fastHeader | slowPre -> header).
	preB.Succs[preI] = ssa.Edge{B: entryGate, I: 0}
	entryGate.Preds = []ssa.Edge{{B: preB, I: preI}}
	entryGate.Succs = []ssa.Edge{{B: condBlocks[0], I: 0}}
	condBlocks[0].Preds = []ssa.Edge{{B: entryGate, I: 0}}

	for k, cb := range condBlocks {
		var trueTarget ssa.Edge
		if k+1 < len(condBlocks) {
			nextCB := condBlocks[k+1]
			nextCB.Preds = []ssa.Edge{{B: cb, I: 0}}
			trueTarget = ssa.Edge{B: nextCB, I: 0}
		} else {
			fastHeader.Preds[entryIdx] = ssa.Edge{B: cb, I: 0}
			trueTarget = ssa.Edge{B: fastHeader, I: entryIdx}
		}
		slowIdx := len(slowPre.Preds)
		slowPre.Preds = append(slowPre.Preds, ssa.Edge{B: cb, I: 1})
		cb.Succs = []ssa.Edge{trueTarget, {B: slowPre, I: slowIdx}}
	}

	slowPre.Succs = []ssa.Edge{{B: header, I: entryIdx}}
	header.Preds[entryIdx] = ssa.Edge{B: slowPre, I: 0}

	// Wire fast loop internal edges and fastExit.
	for _, b := range blocks {
		nb := clonedBlock[b]
		if b == header {
			nb.Succs = make([]ssa.Edge, 2)
			bodyTarget := clonedBlock[iv.entry]
			bodySlot := header.Succs[bodyEdge].I
			nb.Succs[bodyEdge] = ssa.Edge{B: bodyTarget, I: bodySlot}
			bodyTarget.Preds[bodySlot] = ssa.Edge{B: nb, I: bodyEdge}

			nb.Succs[exitEdge] = ssa.Edge{B: fastExit, I: 0}
			fastExit.Preds = []ssa.Edge{{B: nb, I: exitEdge}}
			continue
		}
		if _, isChk := matched[b]; isChk {
			e := b.Succs[0]
			target := clonedBlock[e.B]
			nb.Succs = []ssa.Edge{{B: target, I: e.I}}
			target.Preds[e.I] = ssa.Edge{B: nb, I: 0}
			continue
		}
		nb.Succs = make([]ssa.Edge, len(b.Succs))
		for sIdx, e := range b.Succs {
			target := clonedBlock[e.B]
			nb.Succs[sIdx] = ssa.Edge{B: target, I: e.I}
			target.Preds[e.I] = ssa.Edge{B: nb, I: sIdx}
		}
	}

	// Wire original header exit -> slowExit -> mergeBlock <- fastExit, then mergeBlock -> exitBlock.
	header.Succs[exitEdge] = ssa.Edge{B: slowExit, I: 0}
	slowExit.Preds = []ssa.Edge{{B: header, I: exitEdge}}
	fastExit.Succs = []ssa.Edge{{B: mergeBlock, I: 0}}
	slowExit.Succs = []ssa.Edge{{B: mergeBlock, I: 1}}
	mergeBlock.Preds = []ssa.Edge{{B: fastExit, I: 0}, {B: slowExit, I: 0}}
	mergeBlock.Succs = []ssa.Edge{{B: exitBlock, I: exitPredIdx}}
	exitBlock.Preds[exitPredIdx] = ssa.Edge{B: mergeBlock, I: 0}

	// Clone values (two passes so cycle/phi references resolve cleanly).
	clonedVal := make(map[*ssa.Value]*ssa.Value, totalVals)
	for _, b := range blocks {
		nb := clonedBlock[b]
		mc, isChk := matched[b]
		for _, v := range b.Values {
			if isChk && v == mc.ctrl {
				clonedVal[v] = f.ConstBool(boolType, true)
				continue
			}
			nv := nb.NewValue0(v.Pos, v.Op, v.Type)
			nv.Aux = v.Aux
			nv.AuxInt = v.AuxInt
			clonedVal[v] = nv
		}
	}
	lookup := func(v *ssa.Value) *ssa.Value {
		if w := clonedVal[v]; w != nil {
			return w
		}
		return v
	}
	for _, b := range blocks {
		mc, isChk := matched[b]
		for _, v := range b.Values {
			if isChk && v == mc.ctrl {
				continue
			}
			nv := clonedVal[v]
			for _, arg := range v.Args {
				nv.AddArg(lookup(arg))
			}
		}
		if !isChk {
			nb := clonedBlock[b]
			for _, cv := range b.ControlValues() {
				nb.AddControl(lookup(cv))
			}
		}
	}

	// Build skip set for external use rewriting.
	skipRewrite := make(map[*ssa.Block]bool, len(blocks)*2+len(panicSet)+len(condBlocks)+4)
	for b := range inside {
		skipRewrite[b] = true
	}
	for _, nb := range clonedBlock {
		skipRewrite[nb] = true
	}
	for pb := range panicSet {
		skipRewrite[pb] = true
	}
	skipRewrite[entryGate] = true
	skipRewrite[slowPre] = true
	skipRewrite[fastExit] = true
	skipRewrite[slowExit] = true
	skipRewrite[mergeBlock] = true
	for _, cb := range condBlocks {
		skipRewrite[cb] = true
	}

	mergePhis := make(map[*ssa.Value]*ssa.Value)
	getMergePhi := func(orig *ssa.Value) *ssa.Value {
		if p := mergePhis[orig]; p != nil {
			return p
		}
		p := mergeBlock.NewValue2(orig.Pos, ssaop.OpPhi, orig.Type, lookup(orig), orig)
		mergePhis[orig] = p
		return p
	}

	for _, b := range f.Blocks {
		if skipRewrite[b] {
			continue
		}
		for _, v := range b.Values {
			if b == exitBlock && v.Op == ssaop.OpPhi {
				if arg := v.Args[exitPredIdx]; inside[arg.Block] {
					v.SetArg(exitPredIdx, getMergePhi(arg))
				}
				continue
			}
			for k, arg := range v.Args {
				if inside[arg.Block] {
					v.SetArg(k, getMergePhi(arg))
				}
			}
		}
		for k, cv := range b.ControlValues() {
			if inside[cv.Block] {
				b.ReplaceControl(k, getMergePhi(cv))
			}
		}
	}

	*budget -= totalVals + len(condBlocks)*4 + 8
	f.InvalidateCFG()
	if f.Pass != nil && f.Pass.Debug > 0 {
		f.Warnl(header.Pos, "Versioned loop eliminating %d bounds check(s)", len(orderedChecks))
	}
	return true
}
