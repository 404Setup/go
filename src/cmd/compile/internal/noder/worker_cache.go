// Copyright 2026 The Go Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package noder

import (
	"cmd/compile/internal/base"
	"cmd/compile/internal/types2"
	"internal/pkgbits"
	"os"
)

const maxWorkerExportCacheBytes = 32 << 20

type workerExportEntry struct {
	size      int64
	mtimeNano int64
	data      string
	pr        pkgbits.PkgDecoder
	estBytes  int64
}

var (
	workerExportFileCache = map[string]workerExportEntry{}
	workerExportPackCache = map[string]workerExportEntry{}
	workerExportCacheSize int64
)

func addWorkerExportBytes(delta int64) {
	workerExportCacheSize += delta
	if workerExportCacheSize > maxWorkerExportCacheBytes {
		clear(workerExportFileCache)
		clear(workerExportPackCache)
		workerExportCacheSize = 0
	}
}

func workerExportLookupPack(specStr, pkgPath string) (string, pkgbits.PkgDecoder, bool) {
	if !base.WorkerMode || specStr == "" {
		return "", pkgbits.PkgDecoder{}, false
	}
	e, ok := workerExportPackCache[specStr]
	if !ok {
		return "", pkgbits.PkgDecoder{}, false
	}
	pr := e.pr
	pr.ResetScratch(pkgPath)
	return e.data, pr, true
}

func workerExportStorePack(specStr, data string, pr pkgbits.PkgDecoder) {
	if !base.WorkerMode || specStr == "" {
		return
	}
	est := int64(len(data)) + int64(pr.TotalElems()*4) + 256
	if est > maxWorkerExportCacheBytes/4 {
		return
	}
	addWorkerExportBytes(est)
	pr.ResetScratch("")
	workerExportPackCache[specStr] = workerExportEntry{
		data:     data,
		pr:       pr,
		estBytes: est,
	}
}

func workerExportLookupFile(path, pkgPath string) (importName, data string, pr pkgbits.PkgDecoder, size, mtimeNano int64, ok bool) {
	if !base.WorkerMode {
		return "", "", pkgbits.PkgDecoder{}, 0, 0, false
	}
	file := base.Flag.Cfg.PackageFile[path]
	if file == "" {
		return "", "", pkgbits.PkgDecoder{}, 0, 0, false
	}
	e, found := workerExportFileCache[file]
	if !found {
		return "", "", pkgbits.PkgDecoder{}, 0, 0, false
	}
	st, err := os.Stat(file)
	if err != nil {
		return "", "", pkgbits.PkgDecoder{}, 0, 0, false
	}
	sz := st.Size()
	mt := st.ModTime().UnixNano()
	if sz != e.size || mt != e.mtimeNano {
		return "", "", pkgbits.PkgDecoder{}, 0, 0, false
	}
	prCopy := e.pr
	prCopy.ResetScratch(pkgPath)
	return file, e.data, prCopy, sz, mt, true
}

func workerExportStoreFile(importName, data string, pr pkgbits.PkgDecoder, size, mtimeNano int64) {
	if !base.WorkerMode || importName == "" {
		return
	}
	if size == 0 && mtimeNano == 0 {
		if st, err := os.Stat(importName); err == nil {
			size = st.Size()
			mtimeNano = st.ModTime().UnixNano()
		}
	}
	est := int64(len(data)) + int64(pr.TotalElems()*4) + 256
	if est > maxWorkerExportCacheBytes/4 {
		return
	}
	addWorkerExportBytes(est)
	pr.ResetScratch("")
	workerExportFileCache[importName] = workerExportEntry{
		size:      size,
		mtimeNano: mtimeNano,
		data:      data,
		pr:        pr,
		estBytes:  est,
	}
}

const maxWorkerTypes2CacheEntries = 1024

type workerTypes2Entry struct {
	fp   [8]byte
	pkg  *types2.Package
	deps []workerTypes2PkgDep
}

type workerTypes2PkgDep struct {
	path        string
	fp          [8]byte
	fromPack    string
	fromFile    string
	wasComplete bool
	pkg         *types2.Package
}

var (
	workerTypes2Context   *types2.Context
	workerTypes2Cache     = map[string]workerTypes2Entry{}
	workerPkgFingerprints = map[string][8]byte{}
)

func workerContext() *types2.Context {
	if !base.WorkerMode {
		return types2.NewContext()
	}
	if workerTypes2Context == nil {
		workerTypes2Context = types2.NewContext()
	}
	return workerTypes2Context
}

func resetWorkerTypes2Cache() {
	clear(workerTypes2Cache)
	clear(workerPkgFingerprints)
}

func noteWorkerPkgFingerprint(pkgPath string, fp [8]byte) {
	if !base.WorkerMode || pkgPath == "" {
		return
	}
	if prev, ok := workerPkgFingerprints[pkgPath]; ok && prev != fp {
		resetWorkerTypes2Cache()
	}
	workerPkgFingerprints[pkgPath] = fp
}

func workerTypes2Lookup(pr pkgbits.PkgDecoder, packages map[string]*types2.Package) (*types2.Package, bool) {
	if !base.WorkerMode || packages == nil {
		return nil, false
	}
	fp := pr.Fingerprint()
	pkgPath := pr.PkgPath()
	noteWorkerPkgFingerprint(pkgPath, fp)
	e, ok := workerTypes2Cache[pkgPath]
	if !ok || e.fp != fp {
		return nil, false
	}
	if existing := packages[pkgPath]; existing != nil {
		if existing == e.pkg && existing.Complete() {
			return existing, true
		}
		return nil, false
	}
	for _, d := range e.deps {
		cur, exists := packages[d.path]
		if exists {
			if cur != d.pkg {
				return nil, false
			}
			continue
		}
		if !d.wasComplete || !d.pkg.Complete() {
			return nil, false
		}
		if d.fromPack == "" && d.fromFile == "" {
			return nil, false
		}
		if base.Flag.Cfg.PackagePack[d.path] != d.fromPack || base.Flag.Cfg.PackageFile[d.path] != d.fromFile {
			return nil, false
		}
		de, ok := workerTypes2Cache[d.path]
		if !ok || de.pkg != d.pkg || (d.fp != ([8]byte{}) && de.fp != d.fp) {
			return nil, false
		}
	}
	for _, d := range e.deps {
		if d.wasComplete && d.pkg.Complete() && packages[d.path] == nil {
			packages[d.path] = d.pkg
		}
	}
	packages[pkgPath] = e.pkg
	return e.pkg, true
}

func workerTypes2Store(pr pkgbits.PkgDecoder, pkg2 *types2.Package, packages map[string]*types2.Package) {
	if !base.WorkerMode || pkg2 == nil || packages == nil {
		return
	}
	pkgPath := pr.PkgPath()
	n := pr.NumElems(pkgbits.SectionPkg)
	deps := make([]workerTypes2PkgDep, 0, n)
	seen := make(map[string]bool, n)
	var addDep func(p string, dp *types2.Package, fromPack, fromFile string, fp [8]byte) bool
	addDep = func(p string, dp *types2.Package, fromPack, fromFile string, fp [8]byte) bool {
		if p == "" || p == "builtin" || p == "unsafe" || p == pkgPath {
			return true
		}
		if dp == nil || !dp.Complete() || packages[p] != dp {
			return false
		}
		if seen[p] {
			return true
		}
		seen[p] = true
		if de, ok := workerTypes2Cache[p]; ok && de.pkg == dp {
			if fp == ([8]byte{}) {
				fp = de.fp
			}
			for _, td := range de.deps {
				if !td.wasComplete || !addDep(td.path, td.pkg, td.fromPack, td.fromFile, td.fp) {
					return false
				}
			}
		} else {
			for _, imp := range dp.Imports() {
				if imp == nil || imp == types2.Unsafe {
					continue
				}
				ip := imp.Path()
				if !addDep(ip, imp, base.Flag.Cfg.PackagePack[ip], base.Flag.Cfg.PackageFile[ip], [8]byte{}) {
					return false
				}
			}
		}
		deps = append(deps, workerTypes2PkgDep{
			path:        p,
			fp:          fp,
			fromPack:    fromPack,
			fromFile:    fromFile,
			wasComplete: true,
			pkg:         dp,
		})
		return true
	}
	for i := pkgbits.Index(0); i < pkgbits.Index(n); i++ {
		r := pr.TempDecoder(pkgbits.SectionPkg, i, pkgbits.SyncPkgDef)
		p := r.String()
		if p == "" || p == "builtin" || p == "unsafe" || p == pkgPath {
			continue
		}
		dp := packages[p]
		if dp == nil {
			continue
		}
		if !addDep(p, dp, base.Flag.Cfg.PackagePack[p], base.Flag.Cfg.PackageFile[p], [8]byte{}) {
			return
		}
	}
	if len(workerTypes2Cache) >= maxWorkerTypes2CacheEntries {
		resetWorkerTypes2Cache()
	}
	fp := pr.Fingerprint()
	workerPkgFingerprints[pkgPath] = fp
	workerTypes2Cache[pkgPath] = workerTypes2Entry{
		fp:   fp,
		pkg:  pkg2,
		deps: deps,
	}
}
