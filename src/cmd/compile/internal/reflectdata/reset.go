// Copyright 2026 The Go Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package reflectdata

// Reset clears mutable package-level state between worker compilations.
func Reset() {
	cachedMapTableType = nil
	cachedMapType = nil
	cachedMapIterType = nil
	clear(signatset)
	signatslice = nil
	clear(gcsymset)
	dnameCount = 0
	memhashvarlen = nil
	memequalvarlen = nil
	ZeroSize = 0
}
