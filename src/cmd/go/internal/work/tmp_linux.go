// Copyright 2026 The Go Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

//go:build linux

package work

import (
	"cmd/go/internal/cfg"
	"os"
	"syscall"
)

func defaultWorkTempDir() string {
	if dir := cfg.Getenv("GOTMPDIR"); dir != "" {
		return dir
	}
	if os.Getenv("TMPDIR") == "" && !cfg.BuildWork {
		var st syscall.Statfs_t
		if syscall.Statfs("/dev/shm", &st) == nil && st.Bsize > 0 {
			avail := st.Bavail * uint64(st.Bsize)
			total := st.Blocks * uint64(st.Bsize)
			if avail >= 8<<30 && avail >= total/2 {
				return "/dev/shm"
			}
		}
	}
	return ""
}
