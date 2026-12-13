// Copyright 2026 The Go Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package rttype

// Reset clears mutable package-level state between worker compilations.
func Reset() {
	Type = nil
	ArrayType = nil
	ChanType = nil
	FuncType = nil
	InterfaceType = nil
	MapType = nil
	PtrType = nil
	SliceType = nil
	StructType = nil
	IMethod = nil
	Method = nil
	StructField = nil
	UncommonType = nil
	InterfaceSwitch = nil
	TypeAssert = nil
	ITab = nil
}
