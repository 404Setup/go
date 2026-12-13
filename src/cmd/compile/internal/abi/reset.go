// Copyright 2026 The Go Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package abi

import "sync"

// Reset clears mutable package-level state between worker compilations.
func Reset() {
	synthOnce = sync.Once{}
	synthSlice = nil
	synthString = nil
	synthIface = nil
}
