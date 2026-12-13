// Copyright 2017 The Go Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package cache

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"fmt"
	"hash"
	"hash/crc32"
	"io"
	"os"
	"path/filepath"
	"sync"
	"time"

	"cmd/go/internal/cfg"
	"cmd/go/internal/gover"
	"cmd/go/internal/lockedfile"
	"cmd/internal/goobj"
)

var debugHash = false // set when GODEBUG=gocachehash=1

// HashSize is the number of bytes in a hash.
const HashSize = 32

// A Hash provides access to the canonical hash function used to index the cache.
// The current implementation uses salted SHA256, but clients must not assume this.
type Hash struct {
	h    hash.Hash
	name string        // for debugging
	buf  *bytes.Buffer // for verify
}

// hashSalt is a salt string added to the beginning of every hash
// created by NewHash. Using the Go version makes sure that different
// versions of the go command (or even different Git commits during
// work on the development branch) do not address the same cache
// entries, so that a bug in one version does not affect the execution
// of other versions. This salt will result in additional ActionID files
// in the cache, but not additional copies of the large output files,
// which are still addressed by unsalted SHA256.
//
// We use a version string of the go tool that doesn't include any non-default
// GOEXPERIMENTs on the assumption that they shouldn't affect go tool execution.
// This allows bootstrapping to converge faster: dist builds
// go_bootstrap without any experiments, so by stripping experiments
// go_bootstrap and the final go binary will use the same salt.
var hashSalt = []byte(gover.LocalToolchain())

// Subkey returns an action ID corresponding to mixing a parent
// action ID with a string description of the subkey.
func Subkey(parent ActionID, desc string) ActionID {
	h := sha256.New()
	h.Write([]byte("subkey:"))
	h.Write(parent[:])
	h.Write([]byte(desc))
	var out ActionID
	h.Sum(out[:0])
	if debugHash {
		fmt.Fprintf(os.Stderr, "HASH subkey %x %q = %x\n", parent, desc, out)
	}
	if verify {
		hashDebug.Lock()
		hashDebug.m[out] = fmt.Sprintf("subkey %x %q", parent, desc)
		hashDebug.Unlock()
	}
	return out
}

// NewHash returns a new Hash.
// The caller is expected to Write data to it and then call Sum.
func NewHash(name string) *Hash {
	h := &Hash{h: sha256.New(), name: name}
	if debugHash {
		fmt.Fprintf(os.Stderr, "HASH[%s]\n", h.name)
	}
	h.Write(hashSalt)
	if verify {
		h.buf = new(bytes.Buffer)
	}
	return h
}

// Write writes data to the running hash.
func (h *Hash) Write(b []byte) (int, error) {
	if debugHash {
		fmt.Fprintf(os.Stderr, "HASH[%s]: %q\n", h.name, b)
	}
	if h.buf != nil {
		h.buf.Write(b)
	}
	return h.h.Write(b)
}

// Sum returns the hash of the data written previously.
func (h *Hash) Sum() [HashSize]byte {
	var out [HashSize]byte
	h.h.Sum(out[:0])
	if debugHash {
		fmt.Fprintf(os.Stderr, "HASH[%s]: %x\n", h.name, out)
	}
	if h.buf != nil {
		hashDebug.Lock()
		if hashDebug.m == nil {
			hashDebug.m = make(map[[HashSize]byte]string)
		}
		hashDebug.m[out] = h.buf.String()
		hashDebug.Unlock()
	}
	return out
}

// In GODEBUG=gocacheverify=1 mode,
// hashDebug holds the input to every computed hash ID,
// so that we can work backward from the ID involved in a
// cache entry mismatch to a description of what should be there.
var hashDebug struct {
	sync.Mutex
	m map[[HashSize]byte]string
}

// reverseHash returns the input used to compute the hash id.
func reverseHash(id [HashSize]byte) string {
	hashDebug.Lock()
	s := hashDebug.m[id]
	hashDebug.Unlock()
	return s
}

var hashFileCache struct {
	sync.Mutex
	m map[string][HashSize]byte
}

var fileHashBufPool = sync.Pool{
	New: func() any {
		b := make([]byte, 64<<10)
		return &b
	},
}

const (
	fstatMagic       = "FSTAT1\n"
	fstatMagicV2     = "FSTAT2\n"
	fstatHeaderSize  = 15 // magic(7) + count(4) + payloadCRC(4)
	fstatV2HdrSize   = 23 // magic(7) + count(4) + payloadCRC(4) + rawLen(4) + flags(4)
	fstatFixedSize   = 2 + 8 + 8 + 8 + 8 + 4 + 8 + 4 + HashSize
	fstatMaxEntries  = 65536
	fstatModCutoff   = 2 * time.Second
)

type fstatRecord struct {
	meta fstatMeta
	hash [HashSize]byte
}

var fstatState struct {
	sync.RWMutex
	initOnce sync.Once
	dir      string
	dirty    bool
	m        map[string]fstatRecord
}

func initFstatCache() {
	fstatState.initOnce.Do(func() {
		if verify || debugHash || DebugTest || cfg.GOCACHEPROG != "" {
			return
		}
		dir, _, err := DefaultDir()
		if err != nil || dir == "" || dir == "off" {
			return
		}
		if fi, serr := os.Stat(dir); serr != nil || !fi.IsDir() {
			return
		}
		fstatState.dir = dir
		data, rerr := os.ReadFile(filepath.Join(dir, "fstat"))
		if rerr != nil || len(data) < fstatHeaderSize {
			return
		}
		var count, wantCRC uint32
		var payload []byte
		switch string(data[:len(fstatMagic)]) {
		case fstatMagic:
			count = binary.LittleEndian.Uint32(data[7:11])
			wantCRC = binary.LittleEndian.Uint32(data[11:15])
			payload = data[fstatHeaderSize:]
		case fstatMagicV2:
			if len(data) < fstatV2HdrSize {
				return
			}
			count = binary.LittleEndian.Uint32(data[7:11])
			wantCRC = binary.LittleEndian.Uint32(data[11:15])
			rawLen := binary.LittleEndian.Uint32(data[15:19])
			flags := binary.LittleEndian.Uint32(data[19:23])
			if rawLen > 64<<20 {
				return
			}
			dec, derr := goobj.PackDecode(data[fstatV2HdrSize:], rawLen, flags)
			if derr != nil {
				return
			}
			payload = dec
		default:
			return
		}
		if count > fstatMaxEntries || crc32.ChecksumIEEE(payload) != wantCRC {
			return
		}
		m := make(map[string]fstatRecord, count)
		off := 0
		for i := uint32(0); i < count; i++ {
			if off+fstatFixedSize > len(payload) {
				return
			}
			plen := int(binary.LittleEndian.Uint16(payload[off : off+2]))
			if plen == 0 || off+fstatFixedSize+plen > len(payload) {
				return
			}
			var rec fstatRecord
			rec.meta.dev = binary.LittleEndian.Uint64(payload[off+2 : off+10])
			rec.meta.ino = binary.LittleEndian.Uint64(payload[off+10 : off+18])
			rec.meta.size = int64(binary.LittleEndian.Uint64(payload[off+18 : off+26]))
			rec.meta.mtimeSec = int64(binary.LittleEndian.Uint64(payload[off+26 : off+34]))
			rec.meta.mtimeNsec = int32(binary.LittleEndian.Uint32(payload[off+34 : off+38]))
			rec.meta.ctimeSec = int64(binary.LittleEndian.Uint64(payload[off+38 : off+46]))
			rec.meta.ctimeNsec = int32(binary.LittleEndian.Uint32(payload[off+46 : off+50]))
			copy(rec.hash[:], payload[off+50:off+50+HashSize])
			p := string(payload[off+fstatFixedSize : off+fstatFixedSize+plen])
			m[p] = rec
			off += fstatFixedSize + plen
		}
		if off != len(payload) {
			return
		}
		fstatState.Lock()
		fstatState.m = m
		fstatState.Unlock()
	})
}

// FlushFstatCache persists updated file stat hashes to dir/fstat if dirty and matching DefaultDir.
func FlushFstatCache(dir string) {
	fstatState.Lock()
	if !fstatState.dirty || fstatState.dir == "" || fstatState.dir != dir || len(fstatState.m) == 0 {
		fstatState.Unlock()
		return
	}
	snapshot := make(map[string]fstatRecord, len(fstatState.m))
	for k, v := range fstatState.m {
		snapshot[k] = v
	}
	fstatState.dirty = false
	fstatState.Unlock()

	var payload bytes.Buffer
	payload.Grow(len(snapshot) * (fstatFixedSize + 64))
	var recBuf [fstatFixedSize]byte
	var written uint32
	for p, rec := range snapshot {
		if written >= fstatMaxEntries {
			break
		}
		if len(p) == 0 || len(p) > 65535 {
			continue
		}
		binary.LittleEndian.PutUint16(recBuf[0:2], uint16(len(p)))
		binary.LittleEndian.PutUint64(recBuf[2:10], rec.meta.dev)
		binary.LittleEndian.PutUint64(recBuf[10:18], rec.meta.ino)
		binary.LittleEndian.PutUint64(recBuf[18:26], uint64(rec.meta.size))
		binary.LittleEndian.PutUint64(recBuf[26:34], uint64(rec.meta.mtimeSec))
		binary.LittleEndian.PutUint32(recBuf[34:38], uint32(rec.meta.mtimeNsec))
		binary.LittleEndian.PutUint64(recBuf[38:46], uint64(rec.meta.ctimeSec))
		binary.LittleEndian.PutUint32(recBuf[46:50], uint32(rec.meta.ctimeNsec))
		copy(recBuf[50:50+HashSize], rec.hash[:])
		payload.Write(recBuf[:])
		payload.WriteString(p)
		written++
	}
	rawBytes := payload.Bytes()
	stored, flags := goobj.PackEncode(rawBytes)
	out := make([]byte, fstatV2HdrSize+len(stored))
	copy(out[0:7], fstatMagicV2)
	binary.LittleEndian.PutUint32(out[7:11], written)
	binary.LittleEndian.PutUint32(out[11:15], crc32.ChecksumIEEE(rawBytes))
	binary.LittleEndian.PutUint32(out[15:19], uint32(len(rawBytes)))
	binary.LittleEndian.PutUint32(out[19:23], flags)
	copy(out[fstatV2HdrSize:], stored)

	lf, err := lockedfile.Edit(filepath.Join(dir, "fstat"))
	if err != nil {
		return
	}
	if _, werr := lf.Write(out); werr == nil {
		_ = lf.Truncate(int64(len(out)))
	}
	_ = lf.Close()
}

// FileHash returns the hash of the named file.
// It caches repeated lookups for a given file,
// and the cache entry for a file can be initialized
// using SetFileHash.
// The hash used by FileHash is not the same as
// the hash used by NewHash.
func FileHash(file string) ([HashSize]byte, error) {
	hashFileCache.Lock()
	out, ok := hashFileCache.m[file]
	hashFileCache.Unlock()

	if ok {
		return out, nil
	}

	initFstatCache()
	now := time.Now()
	var statMeta fstatMeta
	var hasMeta bool
	if fstatState.dir != "" {
		if info, serr := os.Stat(file); serr == nil {
			if m, mok := statFileMeta(info); mok {
				statMeta = m
				hasMeta = true
				mtime := time.Unix(m.mtimeSec, int64(m.mtimeNsec))
				if now.Sub(mtime) >= fstatModCutoff {
					fstatState.RLock()
					rec, hit := fstatState.m[file]
					fstatState.RUnlock()
					if hit && rec.meta == m {
						if debugHash {
							fmt.Fprintf(os.Stderr, "HASH %s: %x (fstat)\n", file, rec.hash)
						}
						SetFileHash(file, rec.hash)
						return rec.hash, nil
					}
				}
			}
		}
	}

	h := sha256.New()
	f, err := os.Open(file)
	if err != nil {
		if debugHash {
			fmt.Fprintf(os.Stderr, "HASH %s: %v\n", file, err)
		}
		return [HashSize]byte{}, err
	}
	bufp := fileHashBufPool.Get().(*[]byte)
	_, err = io.CopyBuffer(h, f, *bufp)
	fileHashBufPool.Put(bufp)
	if err == nil && fstatState.dir != "" {
		if info, serr := f.Stat(); serr == nil {
			if m, mok := statFileMeta(info); mok {
				statMeta = m
				hasMeta = true
			}
		} else {
			hasMeta = false
		}
	}
	f.Close()
	if err != nil {
		if debugHash {
			fmt.Fprintf(os.Stderr, "HASH %s: %v\n", file, err)
		}
		return [HashSize]byte{}, err
	}
	h.Sum(out[:0])
	if debugHash {
		fmt.Fprintf(os.Stderr, "HASH %s: %x\n", file, out)
	}

	if hasMeta && fstatState.dir != "" {
		mtime := time.Unix(statMeta.mtimeSec, int64(statMeta.mtimeNsec))
		if now.Sub(mtime) >= fstatModCutoff {
			fstatState.Lock()
			if fstatState.m == nil {
				fstatState.m = make(map[string]fstatRecord)
			}
			fstatState.m[file] = fstatRecord{meta: statMeta, hash: out}
			fstatState.dirty = true
			fstatState.Unlock()
		}
	}

	SetFileHash(file, out)
	return out, nil
}

// SetFileHash sets the hash returned by FileHash for file.
func SetFileHash(file string, sum [HashSize]byte) {
	hashFileCache.Lock()
	if hashFileCache.m == nil {
		hashFileCache.m = make(map[string][HashSize]byte)
	}
	hashFileCache.m[file] = sum
	hashFileCache.Unlock()
}
