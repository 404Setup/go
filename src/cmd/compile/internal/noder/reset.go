// Copyright 2026 The Go Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package noder

import (
	"cmd/compile/internal/base"
	"cmd/compile/internal/ir"
	"cmd/compile/internal/syntax"
	"cmd/compile/internal/types"
)

// Reset clears mutable package-level state between worker compilations.
func Reset() {
	htmlWriters = make(map[*syntax.FuncDecl]*HTMLWriter)
	orderedFuncs = nil
	renameinitgen = 0
	objReader = map[*types.Sym]pkgReaderIndex{}
	bodyReader = map[*ir.Func]pkgReaderIndex{}
	importBodyReader = map[*types.Sym]pkgReaderIndex{}
	todoDicts = nil
	todoBodies = nil
	midwayOriginals = nil
	inlgen = 0
	needWrapperTypes = nil
	haveWrapperTypes = nil
	needMethodValueWrappers = nil
	haveMethodValueWrappers = nil
	localPkgReader = nil
	bridgePkgReader = nil
	importedShapeInsts = nil
	importedExactInsts = nil
	exactDedupNotes = nil
	simdPkgReader = nil
	if base.Errors() > 0 {
		resetWorkerTypes2Cache()
	}
	if len(workerTypes2Cache) == 0 {
		workerTypes2Context = nil
	}
}
