// Copyright 2026 The Go Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

//go:build linux

package cache

import (
	"io/fs"
	"syscall"
)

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
	if info == nil || !info.Mode().IsRegular() {
		return fstatMeta{}, false
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return fstatMeta{}, false
	}
	return fstatMeta{
		dev:       uint64(st.Dev),
		ino:       uint64(st.Ino),
		size:      int64(st.Size),
		mtimeSec:  int64(st.Mtim.Sec),
		mtimeNsec: int32(st.Mtim.Nsec),
		ctimeSec:  int64(st.Ctim.Sec),
		ctimeNsec: int32(st.Ctim.Nsec),
	}, true
}
