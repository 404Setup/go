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
	"internal/buildcfg"
)

func shouldDeferPartialForVec(f *ssa.Func, iv indVar) bool {
	if !base.Flag.O3 || f.Config.Arch != "amd64" || f.Config.PtrSize != 8 ||
		f.Config.SoftFloat || base.Flag.CompilingRuntime || base.Flag.Cfg.Instrumenting ||
		!buildcfg.Experiment.SIMDStable {
		return false
	}
	if iv.flags&(indVarDownward|indVarMinExc) != 0 || iv.step != 1 {
		return false
	}
	header, cur := iv.ind.Block, iv.entry
	for steps := 0; steps < 8; steps++ {
		for _, v := range cur.Values {
			if v.Op == ssaop.OpLoad || v.Op == ssaop.OpStore {
				ptr := v.Args[0]
				for p := 0; p < 4; p++ {
					if ptr.Op == ssaop.OpNilCheck || ptr.Op == ssaop.OpOffPtr {
						ptr = ptr.Args[0]
						continue
					}
					break
				}
				if ptr.Op == ssaop.OpAddPtr {
					return true
				}
			}
		}
		if cur.Kind != block.BlockPlain || len(cur.Succs) != 1 {
			break
		}
		nxt := cur.Succs[0].B
		if nxt == header {
			break
		}
		cur = nxt
	}
	return false
}

// o2LoopUnroll removes loop control overhead and exposes constant indices to opt.
func o2LoopUnroll(f *ssa.Func) {
	if !base.Flag.O2 {
		return
	}
	changed := false
	for _, iv := range findIndVar(f) {
		allowPartial := !shouldDeferPartialForVec(f, iv)
		if unrollLoopOpt(f, iv, allowPartial) {
			changed = true
			continue
		}
		if !base.Flag.O3 && unrollDynamicLoop(f, iv, 4) {
			changed = true
		}
	}
	if changed {
		deadcode(f)
	}
}

// o3LoopUnroll runs after loop versioning and vectorization under -o3 to unroll
// remaining constant-trip and dynamic scalar loops and split associative reduction accumulators.
func o3LoopUnroll(f *ssa.Func) {
	if !base.Flag.O3 {
		return
	}
	changed := false
	for _, iv := range findIndVar(f) {
		if unrollLoopOpt(f, iv, true) {
			changed = true
			continue
		}
		if unrollDynamicLoop(f, iv, 4) {
			changed = true
		}
	}
	if changed {
		deadcode(f)
		fuseLate(f)
	}
}

func unrollLoop(f *ssa.Func, iv indVar) bool {
	return unrollLoopOpt(f, iv, true)
}

func unrollLoopOpt(f *ssa.Func, iv indVar, allowPartial bool) bool {
	header, body := iv.ind.Block, iv.entry
	if header.Kind != block.BlockIf || len(header.Preds) != 2 ||
		len(body.Preds) != 1 || body.Preds[0].B != header {
		return false
	}
	if header.Controls[0].Uses != 1 {
		return false // The comparison must not also feed a cloned body value.
	}
	var phis []*ssa.Value
	for _, v := range header.Values {
		if v.Op == ssaop.OpPhi {
			phis = append(phis, v)
		} else if v != header.Controls[0] {
			// Header computations would need to run between the cloned bodies.
			return false
		}
	}
	// Nil checks and eliminated bounds checks can leave a chain of plain
	// blocks. Treat that chain as one body, without copying any branches.
	var values []*ssa.Value
	latch := body
	for {
		if latch.Kind != block.BlockPlain || len(latch.Preds) != 1 {
			return false
		}
		values = append(values, latch.Values...)
		if len(values) > 32 {
			return false
		}
		for _, v := range latch.Values {
			if v.Op == ssaop.OpPhi || v.Op.IsCall() || v.Op.HasSideEffects() {
				return false
			}
		}
		if latch.Succs[0].B == header {
			break
		}
		latch = latch.Succs[0].B
	}
	if !iv.min.IsGenericIntConst() || !iv.max.IsGenericIntConst() {
		return false
	}
	lo, hi := iv.min.AuxInt, iv.max.AuxInt
	if iv.flags&indVarMinExc != 0 {
		if lo == maxSignedValue(iv.ind.Type) {
			return false
		}
		lo++
	}
	if iv.flags&indVarMaxInc == 0 {
		if hi == minSignedValue(iv.ind.Type) {
			return false
		}
		hi--
	}
	if lo > hi {
		return false
	}
	// findIndVar already proved that the final increment cannot wrap.
	trips := diff(hi, lo)/uint64(iv.step) + 1
	factor := uint64(4)
	full := trips <= 16
	if full {
		factor = trips
	} else {
		if !allowPartial {
			return false
		}
		for factor > 1 && trips%factor != 0 {
			factor /= 2
		}
	}
	if factor < 2 || uint64(len(values))*factor > 128 {
		return false
	}

	back := latch.Succs[0].I
	entry := 1 - back
	replacements := make(map[*ssa.Value]*ssa.Value, len(values)+len(phis))
	lookup := func(v *ssa.Value) *ssa.Value {
		if w := replacements[v]; w != nil {
			return w
		}
		return v
	}
	target := latch
	first := uint64(1) // Keep the original first iteration for partial unrolling.
	if full {
		target = f.NewBlock(block.BlockPlain)
		target.Pos = body.Pos
		pred := header.Preds[entry]
		pred.B.Succs[pred.I] = ssa.Edge{B: target, I: 0}
		target.Preds = append(target.Preds, pred)
		target.Succs = append(target.Succs, ssa.Edge{B: header, I: entry})
		header.Preds[entry] = ssa.Edge{B: target, I: 0}
		for _, phi := range phis {
			replacements[phi] = phi.Args[entry]
		}
		first = 0
	}
	next := make([]*ssa.Value, len(phis))
	for i := first; i < factor; i++ {
		if i != 0 {
			// Resolve all backedge arguments before advancing any phi, including
			// mutually dependent phis such as a, b = b, a.
			for j, phi := range phis {
				next[j] = lookup(phi.Args[back])
			}
			for j, phi := range phis {
				replacements[phi] = next[j]
			}
		}
		// SSA values are not scheduled yet. Allocate every clone before wiring
		// its arguments, so this also works with randomized value ordering.
		for _, v := range values {
			w := target.NewValue0(v.Pos, v.Op, v.Type)
			w.Aux, w.AuxInt = v.Aux, v.AuxInt
			replacements[v] = w
		}
		for _, v := range values {
			for _, arg := range v.Args {
				replacements[v].AddArg(lookup(arg))
			}
		}
	}
	for j, phi := range phis {
		next[j] = lookup(phi.Args[back])
	}
	for j, phi := range phis {
		if full {
			phi.SetArg(entry, next[j])
		} else {
			phi.SetArg(back, next[j])
		}
	}
	if full {
		// The expanded block computes the final phi inputs. Keep the original
		// exit edge, including any exit phis, and let deadcode remove the loop.
		if header.Succs[0].B == body {
			header.SwapSuccessors()
		}
		header.Reset(block.BlockFirst)
		header.Likely = ssa.BranchUnknown
		f.InvalidateCFG()
	}
	if f.Pass.Debug > 0 {
		f.Warnl(header.Pos, "Unrolled loop %d times (full=%t)", factor, full)
	}
	return true
}

type dynReduction struct {
	phi      *ssa.Value
	initVal  *ssa.Value
	update   *ssa.Value
	otherArg *ssa.Value
	op       ssaop.Op
	ident    *ssa.Value
}

func zeroIdentityConst(f *ssa.Func, t *types.Type) *ssa.Value {
	if t.IsFloat() {
		if t.Size() == 8 {
			return f.ConstFloat64(t, 0)
		}
		if t.Size() == 4 {
			return f.ConstFloat32(t, 0)
		}
		return nil
	}
	switch t.Size() {
	case 8:
		return f.ConstInt64(t, 0)
	case 4:
		return f.ConstInt32(t, 0)
	case 2:
		return f.ConstInt16(t, 0)
	case 1:
		return f.ConstInt8(t, 0)
	}
	return nil
}

func isSplitReductionOp(op ssaop.Op, t *types.Type) bool {
	if t.IsFloat() {
		return base.Flag.Fmth && (op == ssaop.OpAdd64F || op == ssaop.OpAdd32F)
	}
	switch op {
	case ssaop.OpAdd64, ssaop.OpAdd32, ssaop.OpXor64, ssaop.OpXor32, ssaop.OpOr64, ssaop.OpOr32:
		return true
	}
	return false
}

func cameFromVectorLoop(header *ssa.Block, entryIdx int) bool {
	pred := header.Preds[entryIdx].B
	if len(pred.Preds) != 2 {
		return false
	}
	hasSIMD := func(b *ssa.Block) bool {
		for _, v := range b.Values {
			if v.Type.IsSIMD() || (len(v.Args) > 0 && v.Args[0].Type.IsSIMD()) {
				return true
			}
		}
		return false
	}
	for _, pe := range pred.Preds {
		if hasSIMD(pe.B) {
			return true
		}
		for _, ppe := range pe.B.Preds {
			if hasSIMD(ppe.B) {
				return true
			}
		}
	}
	return false
}

func unrollDynamicLoop(f *ssa.Func, iv indVar, factor int64) bool {
	if iv.flags&indVarDownward != 0 || iv.flags&indVarMinExc != 0 || iv.step != 1 {
		return false
	}
	if iv.ind.Type.Size() != 8 && iv.ind.Type.Size() != 4 {
		return false
	}
	indIs64 := iv.ind.Type.Size() == 8
	if indIs64 && f.Config.PtrSize != 8 {
		return false
	}
	maxInc := iv.flags&indVarMaxInc != 0
	if maxInc && iv.max.IsGenericIntConst() && iv.max.AuxInt == maxSignedValue(iv.ind.Type) {
		return false
	}

	header, body := iv.ind.Block, iv.entry
	if header.Kind != block.BlockIf || len(header.Preds) != 2 || len(header.Succs) != 2 ||
		len(body.Preds) != 1 || body.Preds[0].B != header {
		return false
	}
	if header.Controls[0] == nil || header.Controls[0].Uses != 1 {
		return false
	}
	var phis []*ssa.Value
	for _, v := range header.Values {
		if v.Op == ssaop.OpPhi {
			phis = append(phis, v)
		} else if v != header.Controls[0] {
			return false
		}
	}

	var values []*ssa.Value
	inside := map[*ssa.Block]bool{header: true}
	latch := body
	for {
		if latch.Kind != block.BlockPlain || len(latch.Preds) != 1 || inside[latch] {
			return false
		}
		inside[latch] = true
		for _, v := range latch.Values {
			if v.Op == ssaop.OpPhi || v.Op.IsCall() || v.Op.HasSideEffects() || v.Type.IsSIMD() {
				return false
			}
		}
		values = append(values, latch.Values...)
		if len(values) > 24 {
			return false
		}
		if latch.Succs[0].B == header {
			break
		}
		latch = latch.Succs[0].B
	}
	backIdx := latch.Succs[0].I
	entryIdx := 1 - backIdx
	if inside[iv.min.Block] || inside[iv.max.Block] || inside[header.Preds[entryIdx].B] {
		return false
	}
	if cameFromVectorLoop(header, entryIdx) {
		return false
	}

	// Ensure internal values and iv.ind do not escape the loop body.
	internalUses := make(map[*ssa.Value]int32, len(values)+4)
	for _, phi := range phis {
		if a := phi.Args[backIdx]; inside[a.Block] {
			internalUses[a]++
		}
	}
	for _, a := range header.Controls[0].Args {
		if inside[a.Block] {
			internalUses[a]++
		}
	}
	for _, v := range values {
		for _, a := range v.Args {
			if inside[a.Block] {
				internalUses[a]++
			}
		}
	}
	for _, v := range values {
		if internalUses[v] != v.Uses {
			return false
		}
	}
	if internalUses[iv.ind] != iv.ind.Uses {
		return false
	}

	// Identify reduction Phis eligible for 4-way accumulator splitting.
	var splitReds []dynReduction
	splitPhiSet := make(map[*ssa.Value]int)
	splitUpdSet := make(map[*ssa.Value]int)
	for _, phi := range phis {
		if phi == iv.ind || phi.Type.IsMemory() {
			continue
		}
		if internalUses[phi] != 1 {
			continue
		}
		upd := phi.Args[backIdx]
		if !inside[upd.Block] || upd.Block == header || len(upd.Args) != 2 || upd.Uses != 1 {
			continue
		}
		if !isSplitReductionOp(upd.Op, phi.Type) {
			continue
		}
		var other *ssa.Value
		if upd.Args[0] == phi {
			other = upd.Args[1]
		} else if upd.Args[1] == phi {
			other = upd.Args[0]
		} else {
			continue
		}
		ident := zeroIdentityConst(f, phi.Type)
		if ident == nil {
			continue
		}
		idx := len(splitReds)
		splitReds = append(splitReds, dynReduction{
			phi:      phi,
			initVal:  phi.Args[entryIdx],
			update:   upd,
			otherArg: other,
			op:       upd.Op,
			ident:    ident,
		})
		splitPhiSet[phi] = idx + 1
		splitUpdSet[upd] = idx + 1
	}

	// Require either a split reduction or small memory/compute body worth 4x unrolling.
	if len(splitReds) == 0 && len(values) > 16 {
		return false
	}

	pos := header.Pos
	var intT, uintT *types.Type
	var lessOp, addOp, subOp, leqUOp ssaop.Op
	if indIs64 {
		intT = f.Config.Types.Int64
		uintT = f.Config.Types.UInt64
		lessOp = ssaop.OpLess64
		addOp = ssaop.OpAdd64
		subOp = ssaop.OpSub64
		leqUOp = ssaop.OpLeq64U
	} else {
		intT = f.Config.Types.Int32
		uintT = f.Config.Types.UInt32
		lessOp = ssaop.OpLess32
		addOp = ssaop.OpAdd32
		subOp = ssaop.OpSub32
		leqUOp = ssaop.OpLeq32U
	}
	makeWidthConst := func(t *types.Type, c int64) *ssa.Value {
		if indIs64 {
			return f.ConstInt64(t, c)
		}
		return f.ConstInt32(t, int32(c))
	}
	boolT := f.Config.Types.Bool

	entryPred := header.Preds[entryIdx]
	preB, preI := entryPred.B, entryPred.I

	var maxIf *ssa.Block
	if maxInc && !iv.max.IsGenericIntConst() {
		maxIf = f.NewBlock(block.BlockIf)
		maxIf.Pos = pos
		maxIf.Likely = ssa.BranchLikely
	}
	cmpLoHi := f.NewBlock(block.BlockIf)
	cmpLoHi.Pos = pos
	cmpLoHi.Likely = ssa.BranchLikely
	tripIf := f.NewBlock(block.BlockIf)
	tripIf.Pos = pos
	tripIf.Likely = ssa.BranchLikely
	unrollHeader := f.NewBlock(block.BlockIf)
	unrollHeader.Pos = pos
	unrollHeader.Likely = ssa.BranchLikely
	unrollBody := f.NewBlock(block.BlockPlain)
	unrollBody.Pos = pos
	unrollDone := f.NewBlock(block.BlockPlain)
	unrollDone.Pos = pos
	scalarPre := f.NewBlock(block.BlockPlain)
	scalarPre.Pos = pos
	joinPre := f.NewBlock(block.BlockPlain)
	joinPre.Pos = pos

	addFallback := func(from *ssa.Block) int {
		idx := len(scalarPre.Preds)
		scalarPre.Preds = append(scalarPre.Preds, ssa.Edge{B: from, I: 1})
		return idx
	}

	firstBlk := cmpLoHi
	if maxIf != nil {
		firstBlk = maxIf
	}
	preB.Succs[preI] = ssa.Edge{B: firstBlk, I: 0}
	firstBlk.Preds = []ssa.Edge{{B: preB, I: preI}}

	loW := iv.min
	maxRawW := iv.max
	maxExclW := maxRawW
	if maxInc {
		if maxIf != nil {
			ltMax := maxIf.NewValue2(pos, lessOp, boolT, maxRawW, makeWidthConst(intT, maxSignedValue(iv.ind.Type)))
			maxIf.SetControl(ltMax)
			maxIf.Succs = []ssa.Edge{{B: cmpLoHi, I: 0}, {B: scalarPre, I: addFallback(maxIf)}}
			cmpLoHi.Preds = []ssa.Edge{{B: maxIf, I: 0}}
		}
		maxExclW = cmpLoHi.NewValue2(pos, addOp, intT, maxRawW, makeWidthConst(intT, 1))
	}

	cmpLoHi.SetControl(cmpLoHi.NewValue2(pos, lessOp, boolT, loW, maxExclW))
	cmpLoHi.Succs = []ssa.Edge{{B: tripIf, I: 0}, {B: scalarPre, I: addFallback(cmpLoHi)}}
	tripIf.Preds = []ssa.Edge{{B: cmpLoHi, I: 0}}

	trips := tripIf.NewValue2(pos, subOp, uintT, maxExclW, loW)
	factorConst := makeWidthConst(uintT, factor)
	tripIf.SetControl(tripIf.NewValue2(pos, leqUOp, boolT, factorConst, trips))
	tripIf.Succs = []ssa.Edge{{B: unrollHeader, I: 0}, {B: scalarPre, I: addFallback(tripIf)}}

	unrollHeader.Preds = []ssa.Edge{{B: tripIf, I: 0}, {B: unrollBody, I: 0}}
	unrollHeader.Succs = []ssa.Edge{{B: unrollBody, I: 0}, {B: unrollDone, I: 0}}
	unrollBody.Preds = []ssa.Edge{{B: unrollHeader, I: 0}}
	unrollBody.Succs = []ssa.Edge{{B: unrollHeader, I: 1}}
	unrollDone.Preds = []ssa.Edge{{B: unrollHeader, I: 1}}
	unrollDone.Succs = []ssa.Edge{{B: joinPre, I: 1}}
	scalarPre.Succs = []ssa.Edge{{B: joinPre, I: 0}}
	joinPre.Preds = []ssa.Edge{{B: scalarPre, I: 0}, {B: unrollDone, I: 0}}
	joinPre.Succs = []ssa.Edge{{B: header, I: entryIdx}}
	header.Preds[entryIdx] = ssa.Edge{B: joinPre, I: 0}

	// Setup unrollHeader Phis.
	remPhi := unrollHeader.NewValue0(pos, ssaop.OpPhi, uintT)
	remPhi.AddArg(trips)
	viPhi := unrollHeader.NewValue0(pos, ssaop.OpPhi, iv.ind.Type)
	viPhi.AddArg(iv.min)

	otherPhis := make(map[*ssa.Value]*ssa.Value)
	for _, phi := range phis {
		if phi == iv.ind || splitPhiSet[phi] != 0 {
			continue
		}
		np := unrollHeader.NewValue0(phi.Pos, ssaop.OpPhi, phi.Type)
		np.AddArg(phi.Args[entryIdx])
		otherPhis[phi] = np
	}
	splitAccPhis := make([][]*ssa.Value, len(splitReds))
	for rIdx, r := range splitReds {
		splitAccPhis[rIdx] = make([]*ssa.Value, factor)
		for u := int64(0); u < factor; u++ {
			ap := unrollHeader.NewValue0(r.phi.Pos, ssaop.OpPhi, r.phi.Type)
			ap.AddArg(r.ident)
			splitAccPhis[rIdx][u] = ap
		}
	}

	unrollHeader.SetControl(unrollHeader.NewValue2(pos, leqUOp, boolT, factorConst, remPhi))

	// Build 4x unrolled body.
	curOther := make(map[*ssa.Value]*ssa.Value, len(otherPhis))
	for orig, np := range otherPhis {
		curOther[orig] = np
	}
	splitAccCur := make([][]*ssa.Value, len(splitReds))
	for rIdx := range splitReds {
		splitAccCur[rIdx] = make([]*ssa.Value, factor)
		for u := int64(0); u < factor; u++ {
			splitAccCur[rIdx][u] = splitAccPhis[rIdx][u]
		}
	}

	makeIndConst := func(c int64) *ssa.Value {
		return makeWidthConst(iv.ind.Type, c)
	}

	curVi := viPhi
	for u := int64(0); u < factor; u++ {
		if u > 0 {
			curVi = unrollBody.NewValue2(pos, iv.nxt.Op, iv.ind.Type, viPhi, makeIndConst(u))
		}
		replacements := make(map[*ssa.Value]*ssa.Value, len(values)+len(phis))
		replacements[iv.ind] = curVi
		for orig, val := range curOther {
			replacements[orig] = val
		}
		for rIdx, r := range splitReds {
			replacements[r.phi] = splitAccCur[rIdx][u]
		}
		lookup := func(v *ssa.Value) *ssa.Value {
			if w := replacements[v]; w != nil {
				return w
			}
			return v
		}
		for _, v := range values {
			if v == iv.nxt {
				if u+1 == factor {
					replacements[v] = unrollBody.NewValue2(v.Pos, iv.nxt.Op, iv.ind.Type, viPhi, makeIndConst(factor))
				} else {
					replacements[v] = unrollBody.NewValue2(v.Pos, iv.nxt.Op, iv.ind.Type, viPhi, makeIndConst(u+1))
				}
				continue
			}
			if sIdx := splitUpdSet[v]; sIdx != 0 {
				rIdx := sIdx - 1
				r := splitReds[rIdx]
				nextAcc := unrollBody.NewValue0(v.Pos, r.op, r.phi.Type)
				replacements[v] = nextAcc
				continue
			}
			nv := unrollBody.NewValue0(v.Pos, v.Op, v.Type)
			nv.Aux, nv.AuxInt = v.Aux, v.AuxInt
			replacements[v] = nv
		}
		for _, v := range values {
			if v == iv.nxt {
				continue
			}
			nv := replacements[v]
			if sIdx := splitUpdSet[v]; sIdx != 0 {
				rIdx := sIdx - 1
				r := splitReds[rIdx]
				nv.AddArg2(splitAccCur[rIdx][u], lookup(r.otherArg))
				splitAccCur[rIdx][u] = nv
				continue
			}
			for _, a := range v.Args {
				nv.AddArg(lookup(a))
			}
		}
		for orig := range curOther {
			curOther[orig] = lookup(orig.Args[backIdx])
		}
	}

	remNext := unrollBody.NewValue2(pos, subOp, uintT, remPhi, factorConst)
	viNext := unrollBody.NewValue2(pos, iv.nxt.Op, iv.ind.Type, viPhi, makeIndConst(factor))
	remPhi.AddArg(remNext)
	viPhi.AddArg(viNext)
	for orig, np := range otherPhis {
		np.AddArg(curOther[orig])
	}
	for rIdx := range splitReds {
		for u := int64(0); u < factor; u++ {
			splitAccPhis[rIdx][u].AddArg(splitAccCur[rIdx][u])
		}
	}

	// Merge split accumulators pairwise in unrollDone and wire joinPre into header.
	doneSplit := make([]*ssa.Value, len(splitReds))
	for rIdx, r := range splitReds {
		s01 := unrollDone.NewValue2(pos, r.op, r.phi.Type, splitAccPhis[rIdx][0], splitAccPhis[rIdx][1])
		s23 := unrollDone.NewValue2(pos, r.op, r.phi.Type, splitAccPhis[rIdx][2], splitAccPhis[rIdx][3])
		s03 := unrollDone.NewValue2(pos, r.op, r.phi.Type, s01, s23)
		doneSplit[rIdx] = unrollDone.NewValue2(pos, r.op, r.phi.Type, r.initVal, s03)
	}

	iv.ind.SetArg(entryIdx, joinPre.NewValue2(pos, ssaop.OpPhi, iv.ind.Type, iv.min, viPhi))
	for orig, np := range otherPhis {
		orig.SetArg(entryIdx, joinPre.NewValue2(orig.Pos, ssaop.OpPhi, orig.Type, orig.Args[entryIdx], np))
	}
	for rIdx, r := range splitReds {
		r.phi.SetArg(entryIdx, joinPre.NewValue2(r.phi.Pos, ssaop.OpPhi, r.phi.Type, r.initVal, doneSplit[rIdx]))
	}

	f.InvalidateCFG()
	if f.Pass != nil && f.Pass.Debug > 0 {
		f.Warnl(pos, "Dynamically unrolled loop %d times (split=%d)", factor, len(splitReds))
	}
	return true
}
