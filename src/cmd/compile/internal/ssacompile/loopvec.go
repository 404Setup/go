// Copyright 2026 The Go Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package ssacompile

import (
	"cmd/compile/internal/base"
	"cmd/compile/internal/ir"
	"cmd/compile/internal/ssa"
	"cmd/compile/internal/ssa/block"
	"cmd/compile/internal/ssa/ssaop"
	"cmd/compile/internal/types"
	"cmd/internal/obj"
	"cmd/internal/src"
	"internal/buildcfg"
)

// o3LoopVec auto-vectorizes clean counted upward loops with contiguous slice/array
// accesses into 256-bit AVX2 loops on amd64 under -o3, guarded by a runtime
// internal/cpu.X86HasAVX2 (or X86HasAVX2FMA) check (constant-folded away when GOAMD64>=v3),
// trip-count check, and buffer non-overlap check when stores are present.
// Floating-point reductions are vectorized only under -fmth to preserve strict
// IEEE-754 left-to-right addition order by default.
func o3LoopVec(f *ssa.Func) {
	if !base.Flag.O3 || f.Config.Arch != "amd64" || f.Config.PtrSize != 8 ||
		f.Config.SoftFloat || base.Flag.CompilingRuntime || base.Flag.Cfg.Instrumenting ||
		!buildcfg.Experiment.SIMDStable {
		return
	}
	doneHeaders := make(map[*ssa.Block]bool)
	changed := false
	for _, iv := range findIndVar(f) {
		if doneHeaders[iv.ind.Block] {
			continue
		}
		if vectorizeLoop(f, iv) {
			doneHeaders[iv.ind.Block] = true
			changed = true
		}
	}
	if changed {
		deadcode(f)
		fuseLate(f)
	}
}

type vecLinearAddr struct {
	basePtr *ssa.Value
	byteOff int64
	nilPtrs []*ssa.Value
}

type vecReduction struct {
	phi       *ssa.Value
	initVal   *ssa.Value
	update    *ssa.Value
	otherArg  *ssa.Value // arg of update that is NOT phi
	fmaMul    *ssa.Value // optional OpMul* arg folded via fmaOp
	scalarOp  ssaop.Op
	vecOp256  ssaop.Op
	vecOp128  ssaop.Op
	elemOp    ssaop.Op
	fmaOp     ssaop.Op
	initConst int64
	isFloat   bool
	elemSize  int64
}

func vecRootPtr(p *ssa.Value) *ssa.Value {
	for i := 0; i < 8; i++ {
		if p.Op == ssaop.OpOffPtr || p.Op == ssaop.OpAddPtr || p.Op == ssaop.OpNilCheck {
			p = p.Args[0]
			continue
		}
		break
	}
	return p
}

func knownDisjointPtrs(pa, pb *ssa.Value) bool {
	ra := vecRootPtr(pa)
	rb := vecRootPtr(pb)
	if ra == rb {
		return false
	}
	if ra.Op == ssaop.OpLocalAddr {
		if rb.Op == ssaop.OpLocalAddr {
			return ra.Aux != nil && rb.Aux != nil && ra.Aux != rb.Aux
		}
		if rb.Op == ssaop.OpAddr {
			return true
		}
		if n, ok := ra.Aux.(*ir.Name); ok && !n.Addrtaken() {
			return true
		}
	}
	if rb.Op == ssaop.OpLocalAddr {
		if ra.Op == ssaop.OpAddr {
			return true
		}
		if n, ok := rb.Aux.(*ir.Name); ok && !n.Addrtaken() {
			return true
		}
	}
	if ra.Op == ssaop.OpAddr && rb.Op == ssaop.OpAddr {
		return ra.Aux != nil && rb.Aux != nil && ra.Aux != rb.Aux
	}
	return false
}

func matchVecLinearAddr(ptr, ind *ssa.Value, elemSize int64, inside map[*ssa.Block]bool) (res vecLinearAddr, ok bool) {
	cur := ptr
	hadNilCheck := false
	for i := 0; i < 4; i++ {
		if cur.Op == ssaop.OpNilCheck && inside[cur.Block] {
			if !inside[cur.Args[0].Block] {
				res.nilPtrs = append(res.nilPtrs, cur.Args[0])
			} else {
				hadNilCheck = true
			}
			cur = cur.Args[0]
			continue
		}
		if cur.Op == ssaop.OpOffPtr && inside[cur.Block] {
			res.byteOff += cur.AuxInt
			cur = cur.Args[0]
			continue
		}
		break
	}
	if cur.Op != ssaop.OpAddPtr {
		return res, false
	}
	basePtr := cur.Args[0]
	for basePtr.Op == ssaop.OpNilCheck && inside[basePtr.Block] {
		if !inside[basePtr.Args[0].Block] {
			res.nilPtrs = append(res.nilPtrs, basePtr.Args[0])
		} else {
			hadNilCheck = true
		}
		basePtr = basePtr.Args[0]
	}
	for basePtr.Op == ssaop.OpOffPtr && inside[basePtr.Block] {
		res.byteOff += basePtr.AuxInt
		basePtr = basePtr.Args[0]
	}
	if inside[basePtr.Block] {
		if basePtr.Op != ssaop.OpLocalAddr || inside[basePtr.Args[0].Block] {
			return res, false
		}
	}
	if res.byteOff < -(1<<30) || res.byteOff > (1<<30) {
		return res, false
	}
	idxExpr := cur.Args[1]
	if !matchScaledIndex(idxExpr, ind, elemSize) {
		return res, false
	}
	if hadNilCheck {
		res.nilPtrs = append(res.nilPtrs, basePtr)
	}
	res.basePtr = basePtr
	return res, true
}

func unwrapIndexExt(v, ind *ssa.Value) bool {
	if v == ind {
		return true
	}
	if (v.Op == ssaop.OpSignExt32to64 || v.Op == ssaop.OpZeroExt32to64) && v.Args[0] == ind {
		return true
	}
	return false
}

func matchScaledIndex(v, ind *ssa.Value, elemSize int64) bool {
	if elemSize == 1 {
		return unwrapIndexExt(v, ind)
	}
	switch v.Op {
	case ssaop.OpLsh64x64:
		if v.Args[1].IsGenericIntConst() && (int64(1)<<uint(v.Args[1].AuxInt)) == elemSize {
			return unwrapIndexExt(v.Args[0], ind)
		}
	case ssaop.OpMul64:
		if v.Args[1].IsGenericIntConst() && v.Args[1].AuxInt == elemSize {
			return unwrapIndexExt(v.Args[0], ind)
		}
		if v.Args[0].IsGenericIntConst() && v.Args[0].AuxInt == elemSize {
			return unwrapIndexExt(v.Args[1], ind)
		}
	}
	return false
}

func scalarToVec256Op(op ssaop.Op, elemSize int64, isFloat bool) (vec256 ssaop.Op, ok bool) {
	if isFloat {
		if elemSize == 8 {
			switch op {
			case ssaop.OpAdd64F:
				return ssaop.OpAddFloat64x4, true
			case ssaop.OpSub64F:
				return ssaop.OpSubFloat64x4, true
			case ssaop.OpMul64F:
				return ssaop.OpMulFloat64x4, true
			case ssaop.OpDiv64F:
				return ssaop.OpDivFloat64x4, true
			}
		} else if elemSize == 4 {
			switch op {
			case ssaop.OpAdd32F:
				return ssaop.OpAddFloat32x8, true
			case ssaop.OpSub32F:
				return ssaop.OpSubFloat32x8, true
			case ssaop.OpMul32F:
				return ssaop.OpMulFloat32x8, true
			case ssaop.OpDiv32F:
				return ssaop.OpDivFloat32x8, true
			}
		}
		return 0, false
	}

	switch elemSize {
	case 8:
		switch op {
		case ssaop.OpAdd64:
			return ssaop.OpAddInt64x4, true
		case ssaop.OpSub64:
			return ssaop.OpSubInt64x4, true
		case ssaop.OpXor64:
			return ssaop.OpXorInt64x4, true
		case ssaop.OpOr64:
			return ssaop.OpOrInt64x4, true
		case ssaop.OpAnd64:
			return ssaop.OpAndInt64x4, true
		}
	case 4:
		switch op {
		case ssaop.OpAdd32:
			return ssaop.OpAddInt32x8, true
		case ssaop.OpSub32:
			return ssaop.OpSubInt32x8, true
		case ssaop.OpMul32:
			return ssaop.OpMulInt32x8, true
		case ssaop.OpXor32:
			return ssaop.OpXorInt32x8, true
		case ssaop.OpOr32:
			return ssaop.OpOrInt32x8, true
		case ssaop.OpAnd32:
			return ssaop.OpAndInt32x8, true
		}
	case 2:
		switch op {
		case ssaop.OpAdd16:
			return ssaop.OpAddInt16x16, true
		case ssaop.OpSub16:
			return ssaop.OpSubInt16x16, true
		case ssaop.OpMul16:
			return ssaop.OpMulInt16x16, true
		case ssaop.OpXor16:
			return ssaop.OpXorInt16x16, true
		case ssaop.OpOr16:
			return ssaop.OpOrInt16x16, true
		case ssaop.OpAnd16:
			return ssaop.OpAndInt16x16, true
		}
	case 1:
		switch op {
		case ssaop.OpAdd8:
			return ssaop.OpAddInt8x32, true
		case ssaop.OpSub8:
			return ssaop.OpSubInt8x32, true
		case ssaop.OpXor8:
			return ssaop.OpXorInt8x32, true
		case ssaop.OpOr8:
			return ssaop.OpOrInt8x32, true
		case ssaop.OpAnd8:
			return ssaop.OpAndInt8x32, true
		}
	}
	return 0, false
}

func scalarToVec256UnaryOp(op ssaop.Op, elemSize int64, isFloat bool) (vec256 ssaop.Op, ok bool) {
	if isFloat {
		if elemSize == 8 && op == ssaop.OpSqrt {
			return ssaop.OpSqrtFloat64x4, true
		}
		if elemSize == 4 && op == ssaop.OpSqrt32 {
			return ssaop.OpSqrtFloat32x8, true
		}
	}
	return 0, false
}

func scalarToVec256ConstShiftOp(op ssaop.Op, elemSize int64, isFloat bool) (vec256 ssaop.Op, ok bool) {
	if isFloat {
		return 0, false
	}
	switch elemSize {
	case 8:
		switch op {
		case ssaop.OpLsh64x64, ssaop.OpLsh64x32, ssaop.OpLsh64x16, ssaop.OpLsh64x8:
			return ssaop.OpShiftAllLeftInt64x4, true
		case ssaop.OpRsh64Ux64, ssaop.OpRsh64Ux32, ssaop.OpRsh64Ux16, ssaop.OpRsh64Ux8:
			return ssaop.OpShiftAllRightUint64x4, true
		}
	case 4:
		switch op {
		case ssaop.OpLsh32x64, ssaop.OpLsh32x32, ssaop.OpLsh32x16, ssaop.OpLsh32x8:
			return ssaop.OpShiftAllLeftInt32x8, true
		case ssaop.OpRsh32x64, ssaop.OpRsh32x32, ssaop.OpRsh32x16, ssaop.OpRsh32x8:
			return ssaop.OpShiftAllRightInt32x8, true
		case ssaop.OpRsh32Ux64, ssaop.OpRsh32Ux32, ssaop.OpRsh32Ux16, ssaop.OpRsh32Ux8:
			return ssaop.OpShiftAllRightUint32x8, true
		}
	case 2:
		switch op {
		case ssaop.OpLsh16x64, ssaop.OpLsh16x32, ssaop.OpLsh16x16, ssaop.OpLsh16x8:
			return ssaop.OpShiftAllLeftInt16x16, true
		case ssaop.OpRsh16x64, ssaop.OpRsh16x32, ssaop.OpRsh16x16, ssaop.OpRsh16x8:
			return ssaop.OpShiftAllRightInt16x16, true
		case ssaop.OpRsh16Ux64, ssaop.OpRsh16Ux32, ssaop.OpRsh16Ux16, ssaop.OpRsh16Ux8:
			return ssaop.OpShiftAllRightUint16x16, true
		}
	}
	return 0, false
}

func reductionOpsFor(op ssaop.Op, elemSize int64, isFloat bool) (vec256, vec128, elemOp ssaop.Op, initConst int64, ok bool) {
	if isFloat {
		if elemSize == 8 && op == ssaop.OpAdd64F {
			return ssaop.OpAddFloat64x4, ssaop.OpAddFloat64x2, ssaop.OpElemFloat64x2, 0, true
		}
		if elemSize == 4 && op == ssaop.OpAdd32F {
			return ssaop.OpAddFloat32x8, ssaop.OpAddFloat32x4, ssaop.OpElemFloat32x4, 0, true
		}
		return 0, 0, 0, 0, false
	}
	if elemSize == 8 {
		switch op {
		case ssaop.OpAdd64:
			return ssaop.OpAddInt64x4, ssaop.OpAddInt64x2, ssaop.OpElemInt64x2, 0, true
		case ssaop.OpXor64:
			return ssaop.OpXorInt64x4, ssaop.OpXorInt64x2, ssaop.OpElemInt64x2, 0, true
		case ssaop.OpOr64:
			return ssaop.OpOrInt64x4, ssaop.OpOrInt64x2, ssaop.OpElemInt64x2, 0, true
		case ssaop.OpAnd64:
			return ssaop.OpAndInt64x4, ssaop.OpAndInt64x2, ssaop.OpElemInt64x2, -1, true
		}
	} else if elemSize == 4 {
		switch op {
		case ssaop.OpAdd32:
			return ssaop.OpAddInt32x8, ssaop.OpAddInt32x4, ssaop.OpElemInt32x4, 0, true
		case ssaop.OpMul32:
			return ssaop.OpMulInt32x8, ssaop.OpMulInt32x4, ssaop.OpElemInt32x4, 1, true
		case ssaop.OpXor32:
			return ssaop.OpXorInt32x8, ssaop.OpXorInt32x4, ssaop.OpElemInt32x4, 0, true
		case ssaop.OpOr32:
			return ssaop.OpOrInt32x8, ssaop.OpOrInt32x4, ssaop.OpElemInt32x4, 0, true
		case ssaop.OpAnd32:
			return ssaop.OpAndInt32x8, ssaop.OpAndInt32x4, ssaop.OpElemInt32x4, -1, true
		}
	}
	return 0, 0, 0, 0, false
}

func emitBroadcast256(b *ssa.Block, f *ssa.Func, pos src.XPos, scalar *ssa.Value, elemSize int64, isFloat bool) *ssa.Value {
	var setOp, bcastOp ssaop.Op
	if isFloat {
		if elemSize == 8 {
			setOp = ssaop.OpSetElemFloat64x2
			bcastOp = ssaop.Opbroadcast1To4Float64x2
		} else {
			setOp = ssaop.OpSetElemFloat32x4
			bcastOp = ssaop.Opbroadcast1To8Float32x4
		}
	} else {
		switch elemSize {
		case 8:
			setOp = ssaop.OpSetElemInt64x2
			bcastOp = ssaop.Opbroadcast1To4Int64x2
		case 4:
			setOp = ssaop.OpSetElemInt32x4
			bcastOp = ssaop.Opbroadcast1To8Int32x4
		case 2:
			setOp = ssaop.OpSetElemInt16x8
			bcastOp = ssaop.Opbroadcast1To16Int16x8
		case 1:
			setOp = ssaop.OpSetElemInt8x16
			bcastOp = ssaop.Opbroadcast1To32Int8x16
		}
	}
	zero := f.ConstSIMD(types.TypeVec128)
	v128 := b.NewValue2I(pos, setOp, types.TypeVec128, 0, zero, scalar)
	return b.NewValue1(pos, bcastOp, types.TypeVec256, v128)
}

func vecSplitLoHiOps(elemSize int64, isFloat bool) (loOp, hiOp ssaop.Op) {
	if isFloat {
		if elemSize == 8 {
			return ssaop.OpLoFloat64x4, ssaop.OpHiFloat64x4
		}
		return ssaop.OpLoFloat32x8, ssaop.OpHiFloat32x8
	}
	if elemSize == 8 {
		return ssaop.OpLoInt64x4, ssaop.OpHiInt64x4
	}
	return ssaop.OpLoInt32x8, ssaop.OpHiInt32x8
}

func vectorizeLoop(f *ssa.Func, iv indVar) bool {
	if iv.flags&indVarDownward != 0 || iv.flags&indVarMinExc != 0 || iv.step != 1 {
		return false
	}
	if iv.ind.Type.Size() != 8 && iv.ind.Type.Size() != 4 {
		return false
	}
	indIs64 := iv.ind.Type.Size() == 8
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
	for _, v := range header.Values {
		if v.Op != ssaop.OpPhi && v != header.Controls[0] {
			return false
		}
	}

	// Collect straight-line BlockPlain loop body chain.
	var bodyBlocks []*ssa.Block
	var bodyVals []*ssa.Value
	inside := map[*ssa.Block]bool{header: true}
	latch := body
	for {
		if latch.Kind != block.BlockPlain || len(latch.Preds) != 1 {
			return false
		}
		if inside[latch] {
			return false
		}
		inside[latch] = true
		bodyBlocks = append(bodyBlocks, latch)
		for _, v := range latch.Values {
			if v.Op == ssaop.OpPhi || v.Op.IsCall() || v.Op.HasSideEffects() {
				return false
			}
		}
		bodyVals = append(bodyVals, latch.Values...)
		if len(bodyVals) > 48 {
			return false
		}
		if latch.Succs[0].B == header {
			break
		}
		latch = latch.Succs[0].B
	}
	backIdx := latch.Succs[0].I
	entryIdx := 1 - backIdx
	if inside[iv.min.Block] || inside[iv.max.Block] {
		return false
	}
	if inside[header.Preds[entryIdx].B] {
		return false
	}

	// Classify header OpPhis: iv.ind, optional memPhi, reduction Phis.
	var memPhi *ssa.Value
	var redPhis []*ssa.Value
	phiSet := map[*ssa.Value]bool{}
	for _, v := range header.Values {
		if v.Op != ssaop.OpPhi {
			continue
		}
		phiSet[v] = true
		if v == iv.ind {
			continue
		}
		if v.Type.IsMemory() {
			if memPhi != nil {
				return false
			}
			memPhi = v
			continue
		}
		if !v.Type.IsInteger() && !v.Type.IsFloat() {
			return false
		}
		redPhis = append(redPhis, v)
	}

	// Verify no internal value is used outside inside (except header Phis).
	internalUses := make(map[*ssa.Value]int32, len(bodyVals)+4)
	for _, v := range header.Values {
		if v.Op == ssaop.OpPhi {
			if a := v.Args[backIdx]; inside[a.Block] {
				internalUses[a]++
			}
		} else {
			for _, a := range v.Args {
				if inside[a.Block] {
					internalUses[a]++
				}
			}
		}
	}
	if inside[header.Controls[0].Block] {
		internalUses[header.Controls[0]]++
	}
	for _, v := range bodyVals {
		for _, a := range v.Args {
			if inside[a.Block] {
				internalUses[a]++
			}
		}
	}
	for _, v := range bodyVals {
		if internalUses[v] != v.Uses {
			return false
		}
	}
	if internalUses[iv.ind] != iv.ind.Uses {
		return false
	}

	// Validate reductions.
	reds := make([]vecReduction, 0, len(redPhis))
	redUpdateSet := make(map[*ssa.Value]bool, len(redPhis))
	var elemSize int64
	var isFloat bool
	haveKind := false
	setKind := func(sz int64, fl bool) bool {
		if sz != 1 && sz != 2 && sz != 4 && sz != 8 {
			return false
		}
		if !haveKind {
			elemSize, isFloat, haveKind = sz, fl, true
			return true
		}
		return elemSize == sz && isFloat == fl
	}

	for _, rp := range redPhis {
		upd := rp.Args[backIdx]
		if !inside[upd.Block] || upd.Block == header || len(upd.Args) != 2 {
			return false
		}
		if internalUses[rp] != 1 {
			return false
		}
		var other *ssa.Value
		if upd.Args[0] == rp {
			other = upd.Args[1]
		} else if upd.Args[1] == rp {
			other = upd.Args[0]
		} else {
			return false
		}
		sz := rp.Type.Size()
		fl := rp.Type.IsFloat()
		if sz != 4 && sz != 8 {
			return false
		}
		if fl && !base.Flag.Fmth {
			return false
		}
		v256, v128, eOp, initC, ok := reductionOpsFor(upd.Op, sz, fl)
		if !ok || !setKind(sz, fl) {
			return false
		}
		reds = append(reds, vecReduction{
			phi:       rp,
			initVal:   rp.Args[entryIdx],
			update:    upd,
			otherArg:  other,
			scalarOp:  upd.Op,
			vecOp256:  v256,
			vecOp128:  v128,
			elemOp:    eOp,
			initConst: initC,
			isFloat:   fl,
			elemSize:  sz,
		})
		redUpdateSet[upd] = true
	}

	fusedMul := make(map[*ssa.Value]bool)
	usesFMA := false
	for i := range reds {
		r := &reds[i]
		if r.isFloat && (r.scalarOp == ssaop.OpAdd64F || r.scalarOp == ssaop.OpAdd32F) &&
			(base.Flag.Fmth || f.UseFMA(r.update)) {
			mul := r.otherArg
			if inside[mul.Block] && mul.Uses == 1 && !redUpdateSet[mul] &&
				((r.elemSize == 8 && mul.Op == ssaop.OpMul64F) || (r.elemSize == 4 && mul.Op == ssaop.OpMul32F)) &&
				mul.Type.IsFloat() && mul.Type.Size() == r.elemSize {
				if r.elemSize == 8 {
					r.fmaOp = ssaop.OpMulAddFloat64x4
				} else {
					r.fmaOp = ssaop.OpMulAddFloat32x8
				}
				r.fmaMul = mul
				fusedMul[mul] = true
				usesFMA = true
			}
		}
	}

	// Classify body operations and verify every value is either address/index plumbing
	// or a vectorizable load/store/arith/reduction step.
	type bodyOpKind uint8
	const (
		opIgnore bodyOpKind = iota
		opLoad
		opStore
		opUnaryArith
		opArith
		opConstShift
		opFMA
		opCmp
		opSelect
		opRedUpd
	)
	type bodyAction struct {
		val  *ssa.Value
		kind bodyOpKind
		addr vecLinearAddr
		vOp  ssaop.Op
	}
	type vecFMA struct {
		mul, other *ssa.Value
		op         ssaop.Op
	}
	fmaInfo := make(map[*ssa.Value]vecFMA)
	constShiftOp := make(map[*ssa.Value]ssaop.Op)
	unaryOp := make(map[*ssa.Value]ssaop.Op)

	var actions []bodyAction
	var loads []vecLinearAddr
	var stores []vecLinearAddr
	var allNilPtrs []*ssa.Value
	seenNilPtr := map[*ssa.Value]bool{}
	var entryMem *ssa.Value
	if memPhi != nil {
		entryMem = memPhi.Args[entryIdx]
	}

	// Pre-scan stores/loads for element size consistency before classifying arithmetic.
	for _, v := range bodyVals {
		switch v.Op {
		case ssaop.OpLoad:
			if v.Type.IsFloat() || v.Type.IsInteger() {
				if !setKind(v.Type.Size(), v.Type.IsFloat()) {
					return false
				}
			}
		case ssaop.OpStore:
			st, ok := v.Aux.(*types.Type)
			if !ok || (!st.IsFloat() && !st.IsInteger()) {
				return false
			}
			if !setKind(st.Size(), st.IsFloat()) {
				return false
			}
		}
	}
	if !haveKind {
		return false
	}

	isScalarConst := func(v *ssa.Value) bool {
		switch v.Op {
		case ssaop.OpConst64, ssaop.OpConst32, ssaop.OpConst16, ssaop.OpConst8,
			ssaop.OpConst64F, ssaop.OpConst32F, ssaop.OpConstBool:
			return true
		}
		return false
	}
	isVecCondCmp := func(v *ssa.Value) bool {
		if isFloat {
			if elemSize == 8 {
				return v.Op == ssaop.OpLess64F || v.Op == ssaop.OpLeq64F
			}
			if elemSize == 4 {
				return v.Op == ssaop.OpLess32F || v.Op == ssaop.OpLeq32F
			}
			return false
		}
		switch elemSize {
		case 8:
			return v.Op == ssaop.OpLess64 || v.Op == ssaop.OpLeq64
		case 4:
			return v.Op == ssaop.OpLess32 || v.Op == ssaop.OpLeq32
		case 2:
			return v.Op == ssaop.OpLess16 || v.Op == ssaop.OpLeq16
		case 1:
			return v.Op == ssaop.OpLess8 || v.Op == ssaop.OpLeq8
		}
		return false
	}

	// Mark values referenced by arith/store/red as compute values; check every body value.
	vectorizedVal := make(map[*ssa.Value]bool)
	var markCompute func(*ssa.Value) bool
	markCompute = func(v *ssa.Value) bool {
		if !inside[v.Block] || isScalarConst(v) {
			return (v.Type.IsFloat() == isFloat && v.Type.Size() == elemSize)
		}
		if vectorizedVal[v] {
			return true
		}
		if v.Op == ssaop.OpLoad {
			if v.Type.IsFloat() != isFloat || v.Type.Size() != elemSize {
				return false
			}
			vectorizedVal[v] = true
			return true
		}
		if v.Op == ssaop.OpCondSelect &&
			((isFloat && (elemSize == 8 || elemSize == 4)) || (!isFloat && (elemSize == 8 || elemSize == 4 || elemSize == 2 || elemSize == 1))) &&
			v.Type.IsFloat() == isFloat && v.Type.Size() == elemSize && len(v.Args) == 3 {
			cond := v.Args[2]
			if inside[cond.Block] && isVecCondCmp(cond) && len(cond.Args) == 2 &&
				cond.Args[0].Type.Size() == elemSize && cond.Args[0].Type.IsFloat() == isFloat &&
				cond.Args[1].Type.Size() == elemSize && cond.Args[1].Type.IsFloat() == isFloat {
				if markCompute(cond.Args[0]) && markCompute(cond.Args[1]) &&
					markCompute(v.Args[0]) && markCompute(v.Args[1]) {
					vectorizedVal[cond] = true
					vectorizedVal[v] = true
					return true
				}
			}
		}
		if isFloat && (elemSize == 8 || elemSize == 4) &&
			((elemSize == 8 && v.Op == ssaop.OpAdd64F) || (elemSize == 4 && v.Op == ssaop.OpAdd32F)) &&
			len(v.Args) == 2 && (base.Flag.Fmth || f.UseFMA(v)) {
			mulOp := ssaop.OpMul64F
			fmaOp := ssaop.OpMulAddFloat64x4
			if elemSize == 4 {
				mulOp = ssaop.OpMul32F
				fmaOp = ssaop.OpMulAddFloat32x8
			}
			var mul, other *ssa.Value
			if v.Args[0].Op == mulOp && inside[v.Args[0].Block] && v.Args[0].Uses == 1 && !redUpdateSet[v.Args[0]] {
				mul, other = v.Args[0], v.Args[1]
			} else if v.Args[1].Op == mulOp && inside[v.Args[1].Block] && v.Args[1].Uses == 1 && !redUpdateSet[v.Args[1]] {
				mul, other = v.Args[1], v.Args[0]
			}
			if mul != nil && mul.Type.IsFloat() && mul.Type.Size() == elemSize &&
				markCompute(mul.Args[0]) && markCompute(mul.Args[1]) && markCompute(other) {
				vectorizedVal[mul] = true
				vectorizedVal[v] = true
				fusedMul[mul] = true
				fmaInfo[v] = vecFMA{mul: mul, other: other, op: fmaOp}
				usesFMA = true
				return true
			}
		}
		if len(v.Args) == 1 {
			if vecOp, ok := scalarToVec256UnaryOp(v.Op, elemSize, isFloat); ok &&
				v.Type.IsFloat() == isFloat && v.Type.Size() == elemSize {
				if markCompute(v.Args[0]) {
					vectorizedVal[v] = true
					unaryOp[v] = vecOp
					return true
				}
			}
		}
		if len(v.Args) == 2 && v.Args[1].IsGenericIntConst() {
			if vecOp, ok := scalarToVec256ConstShiftOp(v.Op, elemSize, isFloat); ok &&
				v.Type.IsFloat() == isFloat && v.Type.Size() == elemSize &&
				v.Args[1].AuxInt >= 0 && v.Args[1].AuxInt < elemSize*8 {
				if markCompute(v.Args[0]) {
					vectorizedVal[v] = true
					constShiftOp[v] = vecOp
					return true
				}
			}
		}
		if len(v.Args) == 2 {
			if _, ok := scalarToVec256Op(v.Op, elemSize, isFloat); ok &&
				v.Type.IsFloat() == isFloat && v.Type.Size() == elemSize {
				if markCompute(v.Args[0]) && markCompute(v.Args[1]) {
					vectorizedVal[v] = true
					return true
				}
			}
		}
		return false
	}

	for _, r := range reds {
		if r.fmaOp != 0 {
			if !markCompute(r.fmaMul.Args[0]) || !markCompute(r.fmaMul.Args[1]) {
				return false
			}
			vectorizedVal[r.fmaMul] = true
		} else if !markCompute(r.otherArg) {
			return false
		}
	}
	for _, v := range bodyVals {
		if v.Op == ssaop.OpStore {
			if !markCompute(v.Args[1]) {
				return false
			}
		}
	}

	hasMemOp := false
	for _, v := range bodyVals {
		if redUpdateSet[v] {
			actions = append(actions, bodyAction{val: v, kind: opRedUpd})
			continue
		}
		if v.Op == ssaop.OpLoad {
			if !vectorizedVal[v] {
				return false // dead or non-compute load
			}
			addr, ok := matchVecLinearAddr(v.Args[0], iv.ind, elemSize, inside)
			if !ok {
				return false
			}
			memArg := v.Args[1]
			if memPhi == nil {
				if inside[memArg.Block] {
					return false
				}
				if entryMem == nil {
					entryMem = memArg
				} else if entryMem != memArg {
					return false
				}
			} else if !inside[memArg.Block] && memArg != entryMem {
				return false
			}
			for _, np := range addr.nilPtrs {
				if !seenNilPtr[np] {
					seenNilPtr[np] = true
					allNilPtrs = append(allNilPtrs, np)
				}
			}
			loads = append(loads, addr)
			actions = append(actions, bodyAction{val: v, kind: opLoad, addr: addr})
			hasMemOp = true
			continue
		}
		if v.Op == ssaop.OpStore {
			addr, ok := matchVecLinearAddr(v.Args[0], iv.ind, elemSize, inside)
			if !ok {
				return false
			}
			if memPhi == nil {
				return false
			}
			for _, np := range addr.nilPtrs {
				if !seenNilPtr[np] {
					seenNilPtr[np] = true
					allNilPtrs = append(allNilPtrs, np)
				}
			}
			stores = append(stores, addr)
			actions = append(actions, bodyAction{val: v, kind: opStore, addr: addr})
			hasMemOp = true
			continue
		}
		if vectorizedVal[v] {
			if fusedMul[v] {
				continue
			}
			if fi, ok := fmaInfo[v]; ok {
				actions = append(actions, bodyAction{val: v, kind: opFMA, vOp: fi.op})
				continue
			}
			if vecOp, ok := constShiftOp[v]; ok {
				actions = append(actions, bodyAction{val: v, kind: opConstShift, vOp: vecOp})
				continue
			}
			if vecOp, ok := unaryOp[v]; ok {
				actions = append(actions, bodyAction{val: v, kind: opUnaryArith, vOp: vecOp})
				continue
			}
			if isVecCondCmp(v) {
				actions = append(actions, bodyAction{val: v, kind: opCmp})
				continue
			}
			if v.Op == ssaop.OpCondSelect {
				actions = append(actions, bodyAction{val: v, kind: opSelect})
				continue
			}
			vecOp, ok := scalarToVec256Op(v.Op, elemSize, isFloat)
			if !ok {
				return false
			}
			actions = append(actions, bodyAction{val: v, kind: opArith, vOp: vecOp})
			continue
		}
		// Must be pure address/index/nilcheck/const plumbing.
		switch v.Op {
		case ssaop.OpAddPtr, ssaop.OpOffPtr, ssaop.OpLocalAddr, ssaop.OpLsh64x64, ssaop.OpMul64,
			ssaop.OpSignExt32to64, ssaop.OpZeroExt32to64, ssaop.OpNilCheck,
			ssaop.OpConst64, ssaop.OpConst32, ssaop.OpConst16, ssaop.OpConst8,
			ssaop.OpConst64F, ssaop.OpConst32F, ssaop.OpConstBool:
			continue
		default:
			if v == iv.nxt {
				continue
			}
			return false
		}
	}

	if !hasMemOp || (len(stores) == 0 && len(reds) == 0) {
		return false
	}
	if entryMem == nil {
		return false
	}

	// Build aliasing check pairs for stores vs all other accesses.
	type aliasPair struct {
		a, b vecLinearAddr
	}
	var aliasPairs []aliasPair
	addAliasPair := func(a, b vecLinearAddr) {
		if a.basePtr == b.basePtr || knownDisjointPtrs(a.basePtr, b.basePtr) {
			return
		}
		// If identical base + off, already safe.
		for _, p := range aliasPairs {
			if (p.a.basePtr == a.basePtr && p.a.byteOff == a.byteOff && p.b.basePtr == b.basePtr && p.b.byteOff == b.byteOff) ||
				(p.a.basePtr == b.basePtr && p.a.byteOff == b.byteOff && p.b.basePtr == a.basePtr && p.b.byteOff == a.byteOff) {
				return
			}
		}
		aliasPairs = append(aliasPairs, aliasPair{a: a, b: b})
	}

	for _, w := range stores {
		for _, other := range stores {
			if w.basePtr == other.basePtr && w.byteOff != other.byteOff {
				return false // same-base shifted write-write
			}
			addAliasPair(w, other)
		}
		for _, r := range loads {
			if w.basePtr == r.basePtr && w.byteOff != r.byteOff {
				return false // same-base shifted read-write (e.g. a[i] = a[i+1])
			}
			addAliasPair(w, r)
		}
	}

	// Choose vector lane count W and unroll factor.
	W := int64(32) / elemSize
	unroll := int64(1)
	if len(reds) == 1 && elemSize >= 4 && len(bodyVals) <= 24 {
		unroll = 4
	} else if elemSize >= 2 && len(bodyVals) <= 24 {
		unroll = 2
	}
	vecStep := W * unroll

	pos := header.Pos
	int64T := f.Config.Types.Int64
	uint64T := f.Config.Types.UInt64
	boolT := f.Config.Types.Bool
	bytePtrT := f.Config.Types.BytePtr

	// Find or create OpSB in f.Entry.
	var sb *ssa.Value
	for _, v := range f.Entry.Values {
		if v.Op == ssaop.OpSB {
			sb = v
			break
		}
	}
	if sb == nil {
		sb = f.Entry.NewValue0(f.Entry.Pos, ssaop.OpSB, f.Config.Types.Uintptr)
	}

	entryPred := header.Preds[entryIdx]
	preB, preI := entryPred.B, entryPred.I

	// Allocate structural blocks.
	vecGate := f.NewBlock(block.BlockPlain)
	vecGate.Pos = pos
	vecCPUIf := f.NewBlock(block.BlockIf)
	vecCPUIf.Pos = pos
	vecCPUIf.Likely = ssa.BranchLikely

	var vecMaxIf *ssa.Block
	if maxInc && !iv.max.IsGenericIntConst() {
		vecMaxIf = f.NewBlock(block.BlockIf)
		vecMaxIf.Pos = pos
		vecMaxIf.Likely = ssa.BranchLikely
	}
	vecCmpLoHi := f.NewBlock(block.BlockIf)
	vecCmpLoHi.Pos = pos
	vecCmpLoHi.Likely = ssa.BranchLikely

	vecTripIf := f.NewBlock(block.BlockIf)
	vecTripIf.Pos = pos
	vecTripIf.Likely = ssa.BranchLikely

	var vecAliasIfs []*ssa.Block
	vecPre := f.NewBlock(block.BlockPlain)
	vecPre.Pos = pos
	vecHeader := f.NewBlock(block.BlockIf)
	vecHeader.Pos = pos
	vecHeader.Likely = ssa.BranchLikely
	vecBody := f.NewBlock(block.BlockPlain)
	vecBody.Pos = pos
	vecDone := f.NewBlock(block.BlockPlain)
	vecDone.Pos = pos
	scalarPre := f.NewBlock(block.BlockPlain)
	scalarPre.Pos = pos
	joinPre := f.NewBlock(block.BlockPlain)
	joinPre.Pos = pos

	// Wire entry -> vecGate -> vecCPUIf.
	preB.Succs[preI] = ssa.Edge{B: vecGate, I: 0}
	vecGate.Preds = []ssa.Edge{{B: preB, I: preI}}

	cpuSymName := "X86HasAVX2"
	if usesFMA {
		cpuSymName = "X86HasAVX2FMA"
	}
	avx2Sym := base.PkgLinksym("internal/cpu", cpuSymName, obj.ABI0)
	avx2Addr := vecGate.NewValue1A(pos, ssaop.OpAddr, types.NewPtr(boolT), avx2Sym, sb)
	avx2Val := vecGate.NewValue2(pos, ssaop.OpLoad, boolT, avx2Addr, entryMem)
	vecCPUIf.SetControl(avx2Val)

	vecGate.Succs = []ssa.Edge{{B: vecCPUIf, I: 0}}
	vecCPUIf.Preds = []ssa.Edge{{B: vecGate, I: 0}}

	addScalarFallback := func(from *ssa.Block) int {
		idx := len(scalarPre.Preds)
		scalarPre.Preds = append(scalarPre.Preds, ssa.Edge{B: from, I: 1})
		return idx
	}

	nextAfterCPU := vecCmpLoHi
	if vecMaxIf != nil {
		nextAfterCPU = vecMaxIf
	}
	vecCPUIf.Succs = []ssa.Edge{{B: nextAfterCPU, I: 0}, {B: scalarPre, I: addScalarFallback(vecCPUIf)}}
	nextAfterCPU.Preds = []ssa.Edge{{B: vecCPUIf, I: 0}}

	// Compute 64-bit lo64 and maxExcl64 safely.
	lo64 := iv.min
	maxRaw64 := iv.max
	if !indIs64 {
		lo64 = vecGate.NewValue1(pos, ssaop.OpSignExt32to64, int64T, iv.min)
		maxRaw64 = vecGate.NewValue1(pos, ssaop.OpSignExt32to64, int64T, iv.max)
	}
	maxExcl64 := maxRaw64
	if maxInc {
		if vecMaxIf != nil {
			maxConst := f.ConstInt64(int64T, maxSignedValue(iv.ind.Type))
			ltMax := vecMaxIf.NewValue2(pos, ssaop.OpLess64, boolT, maxRaw64, maxConst)
			vecMaxIf.SetControl(ltMax)
			vecMaxIf.Succs = []ssa.Edge{{B: vecCmpLoHi, I: 0}, {B: scalarPre, I: addScalarFallback(vecMaxIf)}}
			vecCmpLoHi.Preds = []ssa.Edge{{B: vecMaxIf, I: 0}}
		}
		one64 := f.ConstInt64(int64T, 1)
		maxExcl64 = vecCmpLoHi.NewValue2(pos, ssaop.OpAdd64, int64T, maxRaw64, one64)
	}

	// Check lo64 < maxExcl64, then compute trips = uint64(maxExcl64 - lo64) and check >= vecStep.
	loLtHi := vecCmpLoHi.NewValue2(pos, ssaop.OpLess64, boolT, lo64, maxExcl64)
	vecCmpLoHi.SetControl(loLtHi)
	vecCmpLoHi.Succs = []ssa.Edge{{B: vecTripIf, I: 0}, {B: scalarPre, I: addScalarFallback(vecCmpLoHi)}}
	vecTripIf.Preds = []ssa.Edge{{B: vecCmpLoHi, I: 0}}

	trips := vecTripIf.NewValue2(pos, ssaop.OpSub64, uint64T, maxExcl64, lo64)
	stepConst := f.ConstInt64(uint64T, vecStep)
	hasVecTrips := vecTripIf.NewValue2(pos, ssaop.OpLeq64U, boolT, stepConst, trips)
	if len(aliasPairs) > 0 && elemSize > 1 {
		maxSafeTrips := f.ConstInt64(uint64T, int64(1)<<60)
		safeTrips := vecTripIf.NewValue2(pos, ssaop.OpLeq64U, boolT, trips, maxSafeTrips)
		hasVecTrips = vecTripIf.NewValue2(pos, ssaop.OpAndB, boolT, hasVecTrips, safeTrips)
	}
	vecTripIf.SetControl(hasVecTrips)

	hoistedLocalPtrs := make(map[*ssa.Value]*ssa.Value)
	resolveBasePtr := func(bp *ssa.Value) *ssa.Value {
		if bp.Op == ssaop.OpLocalAddr && inside[bp.Block] {
			if h := hoistedLocalPtrs[bp]; h != nil {
				return h
			}
			h := vecGate.NewValue2A(pos, ssaop.OpLocalAddr, bp.Type, bp.Aux, bp.Args[0], entryMem)
			hoistedLocalPtrs[bp] = h
			return h
		}
		return bp
	}

	// Emit alias check blocks if any stores exist.
	emitAddrStart := func(blk *ssa.Block, a vecLinearAddr) *ssa.Value {
		ptr := resolveBasePtr(a.basePtr)
		if a.byteOff != 0 {
			ptr = blk.NewValue1I(pos, ssaop.OpOffPtr, bytePtrT, a.byteOff, ptr)
		}
		if iv.min.IsGenericIntConst() && iv.min.AuxInt == 0 {
			return ptr
		}
		var off *ssa.Value
		if elemSize == 1 {
			off = lo64
		} else {
			var shift int64
			switch elemSize {
			case 2:
				shift = 1
			case 4:
				shift = 2
			case 8:
				shift = 3
			}
			off = blk.NewValue2(pos, ssaop.OpLsh64x64, int64T, lo64, f.ConstInt64(int64T, shift))
		}
		return blk.NewValue2(pos, ssaop.OpAddPtr, bytePtrT, ptr, off)
	}

	if len(aliasPairs) > 0 {
		for _, pair := range aliasPairs {
			ab := f.NewBlock(block.BlockIf)
			ab.Pos = pos
			ab.Likely = ssa.BranchLikely
			var byteLen *ssa.Value
			if elemSize == 1 {
				byteLen = trips
			} else {
				var shift int64
				switch elemSize {
				case 2:
					shift = 1
				case 4:
					shift = 2
				case 8:
					shift = 3
				}
				byteLen = ab.NewValue2(pos, ssaop.OpLsh64x64, uint64T, trips, f.ConstInt64(int64T, shift))
			}
			sA := emitAddrStart(ab, pair.a)
			sB := emitAddrStart(ab, pair.b)
			eq := ab.NewValue2(pos, ssaop.OpEqPtr, boolT, sA, sB)
			d1 := ab.NewValue2(pos, ssaop.OpSubPtr, uint64T, sA, sB)
			d2 := ab.NewValue2(pos, ssaop.OpSubPtr, uint64T, sB, sA)
			ok1 := ab.NewValue2(pos, ssaop.OpLeq64U, boolT, byteLen, d1)
			ok2 := ab.NewValue2(pos, ssaop.OpLeq64U, boolT, byteLen, d2)
			disj := ab.NewValue2(pos, ssaop.OpAndB, boolT, ok1, ok2)
			safe := ab.NewValue2(pos, ssaop.OpOrB, boolT, eq, disj)
			ab.SetControl(safe)
			vecAliasIfs = append(vecAliasIfs, ab)
		}
		vecTripIf.Succs = []ssa.Edge{{B: vecAliasIfs[0], I: 0}, {B: scalarPre, I: addScalarFallback(vecTripIf)}}
		vecAliasIfs[0].Preds = []ssa.Edge{{B: vecTripIf, I: 0}}
		for k, ab := range vecAliasIfs {
			var trueSucc ssa.Edge
			if k+1 < len(vecAliasIfs) {
				next := vecAliasIfs[k+1]
				next.Preds = []ssa.Edge{{B: ab, I: 0}}
				trueSucc = ssa.Edge{B: next, I: 0}
			} else {
				vecPre.Preds = []ssa.Edge{{B: ab, I: 0}}
				trueSucc = ssa.Edge{B: vecPre, I: 0}
			}
			ab.Succs = []ssa.Edge{trueSucc, {B: scalarPre, I: addScalarFallback(ab)}}
		}
	} else {
		vecTripIf.Succs = []ssa.Edge{{B: vecPre, I: 0}, {B: scalarPre, I: addScalarFallback(vecTripIf)}}
		vecPre.Preds = []ssa.Edge{{B: vecTripIf, I: 0}}
	}

	// vecPre -> vecHeader <-> vecBody, vecHeader -> vecDone -> joinPre <- scalarPre -> header.
	vecPre.Succs = []ssa.Edge{{B: vecHeader, I: 0}}
	vecHeader.Preds = []ssa.Edge{{B: vecPre, I: 0}, {B: vecBody, I: 0}}
	vecHeader.Succs = []ssa.Edge{{B: vecBody, I: 0}, {B: vecDone, I: 0}}
	vecBody.Preds = []ssa.Edge{{B: vecHeader, I: 0}}
	vecBody.Succs = []ssa.Edge{{B: vecHeader, I: 1}}
	vecDone.Preds = []ssa.Edge{{B: vecHeader, I: 1}}
	vecDone.Succs = []ssa.Edge{{B: joinPre, I: 1}}
	scalarPre.Succs = []ssa.Edge{{B: joinPre, I: 0}}
	joinPre.Preds = []ssa.Edge{{B: scalarPre, I: 0}, {B: vecDone, I: 0}}
	joinPre.Succs = []ssa.Edge{{B: header, I: entryIdx}}
	header.Preds[entryIdx] = ssa.Edge{B: joinPre, I: 0}

	// Emit invariant nil checks and invariant scalar->vector broadcasts in vecPre.
	vecMemInit := entryMem
	for _, np := range allNilPtrs {
		vecPre.NewValue2(pos, ssaop.OpNilCheck, np.Type, np, vecMemInit)
	}
	bcastCache := make(map[*ssa.Value]*ssa.Value)
	getBroadcast := func(scalar *ssa.Value) *ssa.Value {
		if bv := bcastCache[scalar]; bv != nil {
			return bv
		}
		bv := emitBroadcast256(vecPre, f, pos, scalar, elemSize, isFloat)
		bcastCache[scalar] = bv
		return bv
	}
	zeroVec256 := f.ConstSIMD(types.TypeVec256)

	// Build vecHeader phis.
	remPhi := vecHeader.NewValue0(pos, ssaop.OpPhi, uint64T)
	remPhi.AddArg(trips)
	viPhi := vecHeader.NewValue0(pos, ssaop.OpPhi, iv.ind.Type)
	viPhi.AddArg(iv.min)
	var memVecPhi *ssa.Value
	if memPhi != nil {
		memVecPhi = vecHeader.NewValue0(pos, ssaop.OpPhi, types.TypeMem)
		memVecPhi.AddArg(vecMemInit)
	}

	accVecPhis := make([][]*ssa.Value, len(reds))
	for rIdx, r := range reds {
		initVec := zeroVec256
		if r.initConst == 1 {
			var c *ssa.Value
			if elemSize == 8 {
				c = f.ConstInt64(r.phi.Type, 1)
			} else {
				c = f.ConstInt32(r.phi.Type, 1)
			}
			initVec = emitBroadcast256(vecPre, f, pos, c, elemSize, false)
		} else if r.initConst == -1 {
			var c *ssa.Value
			if elemSize == 8 {
				c = f.ConstInt64(r.phi.Type, -1)
			} else {
				c = f.ConstInt32(r.phi.Type, -1)
			}
			initVec = emitBroadcast256(vecPre, f, pos, c, elemSize, false)
		}
		accVecPhis[rIdx] = make([]*ssa.Value, unroll)
		for u := int64(0); u < unroll; u++ {
			ap := vecHeader.NewValue0(pos, ssaop.OpPhi, types.TypeVec256)
			ap.AddArg(initVec)
			accVecPhis[rIdx][u] = ap
		}
	}

	condVec := vecHeader.NewValue2(pos, ssaop.OpLeq64U, boolT, stepConst, remPhi)
	vecHeader.SetControl(condVec)

	// Build vecBody for chunks u = 0 .. unroll-1.
	curMem := vecMemInit
	if memVecPhi != nil {
		curMem = memVecPhi
	}
	vi64 := viPhi
	if !indIs64 {
		vi64 = vecBody.NewValue1(pos, ssaop.OpSignExt32to64, int64T, viPhi)
	}
	var scaledVi64 *ssa.Value
	if elemSize == 1 {
		scaledVi64 = vi64
	} else {
		var shift int64
		switch elemSize {
		case 2:
			shift = 1
		case 4:
			shift = 2
		case 8:
			shift = 3
		}
		scaledVi64 = vecBody.NewValue2(pos, ssaop.OpLsh64x64, int64T, vi64, f.ConstInt64(int64T, shift))
	}

	accNext := make([][]*ssa.Value, len(reds))
	for rIdx := range reds {
		accNext[rIdx] = make([]*ssa.Value, unroll)
	}
	redIndexByUpd := make(map[*ssa.Value]int, len(reds))
	for rIdx, r := range reds {
		redIndexByUpd[r.update] = rIdx
	}

	actByVal := make(map[*ssa.Value]bodyAction, len(actions))
	for _, act := range actions {
		actByVal[act.val] = act
	}

	for u := int64(0); u < unroll; u++ {
		chunkStartMem := curMem
		valMap := make(map[*ssa.Value]*ssa.Value, len(actions))
		emitChunkPtr := func(a vecLinearAddr) *ssa.Value {
			p := vecBody.NewValue2(pos, ssaop.OpAddPtr, bytePtrT, resolveBasePtr(a.basePtr), scaledVi64)
			off := a.byteOff + u*32
			if off != 0 {
				p = vecBody.NewValue1I(pos, ssaop.OpOffPtr, bytePtrT, off, p)
			}
			return p
		}

		var visit func(v *ssa.Value) *ssa.Value
		visit = func(v *ssa.Value) *ssa.Value {
			if isScalarConst(v) {
				cv := v
				if inside[v.Block] {
					cv = f.ConstVal(v.Op, v.Type, v.AuxInt, true)
				}
				return getBroadcast(cv)
			}
			if !inside[v.Block] {
				return getBroadcast(v)
			}
			if w := valMap[v]; w != nil {
				return w
			}
			act := actByVal[v]
			switch act.kind {
			case opLoad:
				m := chunkStartMem
				if memArg := v.Args[1]; memArg != memPhi && inside[memArg.Block] {
					m = visit(memArg)
				}
				p := emitChunkPtr(act.addr)
				w := vecBody.NewValue2(v.Pos, ssaop.OpLoad, types.TypeVec256, p, m)
				valMap[v] = w
				return w
			case opUnaryArith:
				a0 := visit(v.Args[0])
				w := vecBody.NewValue1(v.Pos, act.vOp, types.TypeVec256, a0)
				valMap[v] = w
				return w
			case opArith:
				a0 := visit(v.Args[0])
				a1 := visit(v.Args[1])
				w := vecBody.NewValue2(v.Pos, act.vOp, types.TypeVec256, a0, a1)
				valMap[v] = w
				return w
			case opConstShift:
				a0 := visit(v.Args[0])
				sc := f.ConstInt64(uint64T, v.Args[1].AuxInt)
				w := vecBody.NewValue2(v.Pos, act.vOp, types.TypeVec256, a0, sc)
				valMap[v] = w
				return w
			case opFMA:
				fi := fmaInfo[v]
				a0 := visit(fi.mul.Args[0])
				a1 := visit(fi.mul.Args[1])
				a2 := visit(fi.other)
				w := vecBody.NewValue3(v.Pos, act.vOp, types.TypeVec256, a0, a1, a2)
				valMap[v] = w
				return w
			case opCmp:
				if isFloat {
					var cmpOp ssaop.Op
					switch v.Op {
					case ssaop.OpLess64F:
						cmpOp = ssaop.OpLessFloat64x4
					case ssaop.OpLeq64F:
						cmpOp = ssaop.OpLessEqualFloat64x4
					case ssaop.OpLess32F:
						cmpOp = ssaop.OpLessFloat32x8
					case ssaop.OpLeq32F:
						cmpOp = ssaop.OpLessEqualFloat32x8
					}
					a0 := visit(v.Args[0])
					a1 := visit(v.Args[1])
					w := vecBody.NewValue2(v.Pos, cmpOp, types.TypeVec256, a0, a1)
					valMap[v] = w
					return w
				}
				var gtOp ssaop.Op
				switch elemSize {
				case 8:
					gtOp = ssaop.OpGreaterInt64x4
				case 4:
					gtOp = ssaop.OpGreaterInt32x8
				case 2:
					gtOp = ssaop.OpGreaterInt16x16
				case 1:
					gtOp = ssaop.OpGreaterInt8x32
				}
				var a0, a1 *ssa.Value
				if v.Op == ssaop.OpLess64 || v.Op == ssaop.OpLess32 || v.Op == ssaop.OpLess16 || v.Op == ssaop.OpLess8 {
					a0 = visit(v.Args[1])
					a1 = visit(v.Args[0])
				} else {
					a0 = visit(v.Args[0])
					a1 = visit(v.Args[1])
				}
				w := vecBody.NewValue2(v.Pos, gtOp, types.TypeVec256, a0, a1)
				valMap[v] = w
				return w
			case opSelect:
				tVal := visit(v.Args[0])
				fVal := visit(v.Args[1])
				mask := visit(v.Args[2])
				if !isFloat {
					switch v.Args[2].Op {
					case ssaop.OpLeq64, ssaop.OpLeq32, ssaop.OpLeq16, ssaop.OpLeq8:
						tVal, fVal = fVal, tVal
					}
				}
				var andOp, andNotOp, orOp ssaop.Op
				switch elemSize {
				case 8:
					andOp, andNotOp, orOp = ssaop.OpAndInt64x4, ssaop.OpAndNotInt64x4, ssaop.OpOrInt64x4
				case 4:
					andOp, andNotOp, orOp = ssaop.OpAndInt32x8, ssaop.OpAndNotInt32x8, ssaop.OpOrInt32x8
				case 2:
					andOp, andNotOp, orOp = ssaop.OpAndInt16x16, ssaop.OpAndNotInt16x16, ssaop.OpOrInt16x16
				case 1:
					andOp, andNotOp, orOp = ssaop.OpAndInt8x32, ssaop.OpAndNotInt8x32, ssaop.OpOrInt8x32
				}
				tPart := vecBody.NewValue2(v.Pos, andOp, types.TypeVec256, tVal, mask)
				fPart := vecBody.NewValue2(v.Pos, andNotOp, types.TypeVec256, fVal, mask)
				w := vecBody.NewValue2(v.Pos, orOp, types.TypeVec256, tPart, fPart)
				valMap[v] = w
				return w
			case opStore:
				m := chunkStartMem
				if memArg := v.Args[2]; memArg != memPhi && inside[memArg.Block] {
					m = visit(memArg)
				}
				val := visit(v.Args[1])
				p := emitChunkPtr(act.addr)
				w := vecBody.NewValue3A(v.Pos, ssaop.OpStore, types.TypeMem, types.TypeVec256, p, val, m)
				valMap[v] = w
				curMem = w
				return w
			default:
				base.FatalfAt(v.Pos, "loopvec: unexpected action kind %d for %v", act.kind, v)
				return nil
			}
		}

		if memPhi != nil && inside[memPhi.Args[backIdx].Block] {
			curMem = visit(memPhi.Args[backIdx])
		}
		for _, act := range actions {
			if act.kind == opStore && valMap[act.val] == nil {
				visit(act.val)
			}
		}
		for _, act := range actions {
			if act.kind == opRedUpd {
				v := act.val
				rIdx := redIndexByUpd[v]
				r := reds[rIdx]
				if r.fmaOp != 0 {
					a := visit(r.fmaMul.Args[0])
					b := visit(r.fmaMul.Args[1])
					accNext[rIdx][u] = vecBody.NewValue3(v.Pos, r.fmaOp, types.TypeVec256, a, b, accVecPhis[rIdx][u])
				} else {
					term := visit(r.otherArg)
					accNext[rIdx][u] = vecBody.NewValue2(v.Pos, r.vecOp256, types.TypeVec256, accVecPhis[rIdx][u], term)
				}
			}
		}
	}

	remNext := vecBody.NewValue2(pos, ssaop.OpSub64, uint64T, remPhi, stepConst)
	var stepIndConst *ssa.Value
	if indIs64 {
		stepIndConst = f.ConstInt64(iv.ind.Type, vecStep)
	} else {
		stepIndConst = f.ConstInt32(iv.ind.Type, int32(vecStep))
	}
	viNext := vecBody.NewValue2(pos, iv.nxt.Op, iv.ind.Type, viPhi, stepIndConst)

	remPhi.AddArg(remNext)
	viPhi.AddArg(viNext)
	if memVecPhi != nil {
		memVecPhi.AddArg(curMem)
	}
	for rIdx := range reds {
		for u := int64(0); u < unroll; u++ {
			accVecPhis[rIdx][u].AddArg(accNext[rIdx][u])
		}
	}

	// In vecDone, reduce vector accumulators to scalars and merge in joinPre.
	loOp, hiOp := vecSplitLoHiOps(elemSize, isFloat)
	v128Type := types.TypeVec128
	lanes128 := int64(16) / elemSize
	doneAccs := make([]*ssa.Value, len(reds))
	for rIdx, r := range reds {
		accs := make([]*ssa.Value, len(accVecPhis[rIdx]))
		copy(accs, accVecPhis[rIdx])
		for len(accs) > 1 {
			nextAccs := make([]*ssa.Value, 0, (len(accs)+1)/2)
			for i := 0; i+1 < len(accs); i += 2 {
				nextAccs = append(nextAccs, vecDone.NewValue2(pos, r.vecOp256, types.TypeVec256, accs[i], accs[i+1]))
			}
			if len(accs)%2 == 1 {
				nextAccs = append(nextAccs, accs[len(accs)-1])
			}
			accs = nextAccs
		}
		comb := accs[0]
		lo128 := vecDone.NewValue1(pos, loOp, v128Type, comb)
		hi128 := vecDone.NewValue1(pos, hiOp, v128Type, comb)
		v128 := vecDone.NewValue2(pos, r.vecOp128, v128Type, lo128, hi128)
		var redScalar *ssa.Value
		for lane := int64(0); lane < lanes128; lane++ {
			e := vecDone.NewValue1I(pos, r.elemOp, r.phi.Type, lane, v128)
			if redScalar == nil {
				redScalar = e
			} else {
				redScalar = vecDone.NewValue2(pos, r.scalarOp, r.phi.Type, redScalar, e)
			}
		}
		doneAccs[rIdx] = vecDone.NewValue2(pos, r.scalarOp, r.phi.Type, r.initVal, redScalar)
	}

	// Rewire scalar loop header OpPhis through joinPre.
	iv.ind.SetArg(entryIdx, joinPre.NewValue2(pos, ssaop.OpPhi, iv.ind.Type, iv.min, viPhi))
	if memPhi != nil {
		memPhi.SetArg(entryIdx, joinPre.NewValue2(pos, ssaop.OpPhi, types.TypeMem, vecMemInit, memVecPhi))
	}
	for rIdx, r := range reds {
		r.phi.SetArg(entryIdx, joinPre.NewValue2(pos, ssaop.OpPhi, r.phi.Type, r.initVal, doneAccs[rIdx]))
	}

	f.InvalidateCFG()
	if f.Pass != nil && f.Pass.Debug > 0 {
		f.Warnl(pos, "Vectorized loop (%dx%d AVX2)", W, unroll)
	}
	return true
}
