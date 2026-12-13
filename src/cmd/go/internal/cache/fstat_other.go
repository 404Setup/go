// Copyright 2026 The Go Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

//go:build !linux

package cache

import "io/fs"

type fstatMeta struct {
	dev       uint64
	ino       uint64
	size      int64
	mtimeSec  int64
	mtimeNsec int32
	ctimeSec  int64
	ctimeNsec int32
}

func statFileMeta(info fs.FileInfo) (fstatMeta, bool) {
	return fstatMeta{}, false
}
