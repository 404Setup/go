// Copyright 2026 The Go Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package staticinit

// Reset clears mutable package-level state between worker compilations.
func Reset() {
	varToMapInit = nil
	MapInitToVar = nil
	statuniqgen = 0
	mapinitgen = 0
	varInitGen = 0
}
