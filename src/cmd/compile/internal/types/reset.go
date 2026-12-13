// Copyright 2026 The Go Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package types

// Reset clears mutable package-level state between worker compilations.
func Reset() {
	BuiltinPkg = nil
	LocalPkg = nil
	UnsafePkg = nil
	BlankSym = nil
	clear(NumImport)
	clear(pkgMap)
	clear(nopkg.Syms)
	*nopkg = Pkg{Syms: nopkg.Syms}

	clear(linkStrings)
	clear(nameStrings)
	if len(internedStrings) > 65536 {
		clear(internedStrings)
	}

	langWant = lang{}
	SkipSizeForTracing = false
	CalcSizeDisabled = false
	NewPtrCacheEnabled = true
	defercalc = 0
	deferredTypeStack = nil

	clear(Types[:])
	AnyType = nil
	ByteType = nil
	RuneType = nil
	ErrorType = nil
	ComparableType = nil
	recvType = nil

	clear(IsSimple[:])
	clear(IsOrdered[:])
	clear(SimType[:])

	typepkg = NewPkg("type", "type")
	ShapePkg = NewPkg("go.shape", "go.shape")
}
