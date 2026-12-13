// Copyright 2026 The Go Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package escape

// Reset clears mutable package-level state between worker compilations.
func Reset() {
	if len(leakTagCache) > 8192 {
		clear(leakTagCache)
	}
}
