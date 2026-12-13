// Copyright 2026 The Go Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package ir

// Reset clears mutable package-level state between worker compilations.
func Reset() {
	MaxStackVarSize = int64(128 * 1024)
	MaxImplicitStackVarSize = int64(64 * 1024)
	MaxSmallArraySize = int64(256)

	clear(astDumpFiles)
	clear(htmlWriters)
	orderedFuncs = nil

	IsIntrinsicCall = nil
	IsIntrinsicSym = nil
	EscFmt = nil

	globClosgen = 0
	BlankNode = nil

	Syms = symsStruct{}
	Pkgs.Go = nil
	Pkgs.Itab = nil
	Pkgs.Runtime = nil
	Pkgs.InternalMaps = nil
	Pkgs.Coverage = nil
	clear(OKForConst[:])
}
