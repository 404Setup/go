// Copyright 2026 The Go Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package goobj

import (
	"bytes"
	"compress/flate"
	"encoding/binary"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"os"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
)

const (
	PackFlagFlate         uint32 = 1 << 0
	PackFlagArchiveFilter uint32 = 1 << 1
	PackFlagDict          uint32 = 1 << 2
	PackFlagDeltaFields   uint32 = 1 << 3
	PackFlagLZRC          uint32 = 1 << 4
	PackFlagBigLZ         uint32 = 1 << 5
	PackFlagLZ4           uint32 = 1 << 6
	PackFlagChunked       uint32 = 1 << 7
	PackFlagArSplit       uint32 = 1 << 8

	packMinCompressSize  = 128
	packLZ4MaxSize       = 512
	packBigLZMinSize     = 1 << 20
	packFlateHighMinSize = 16 << 10
	packChunkMinSize     = 512 << 10
	packChunkSize        = 256 << 10
	packFastChunkMinSize = 13<<20 + 768<<10 // 13.75 MiB
	packMaxChunks        = 4096
	packLZRCMinSize      = packMaxEntrySize + 1
	packMaxEntrySize     = 256 << 20 // 256 MiB safety bound
)

// packDict primes flate's sliding window with repeating Go archive headers,
// unified export tags, and standard symbol prefixes (most frequent placed last
// for minimal distance codes).
var packDict = []byte(
	"cmd/compile/internal/" + "cmd/internal/" + "go/internal/" + "go/types." + "go/ast." + "go/token." +
		"go/parser." + "go/constant." + "go/build." + "go/doc." + "go/printer." + "go/format." + "go/scanner." + "go/importer." +
		"crypto/internal/fips140/" + "crypto/internal/bigmod." + "crypto/internal/edwards25519." +
		"crypto/internal/nistec." + "crypto/internal/hpke." + "crypto/internal/" + "crypto/x509/pkix." +
		"crypto/x509." + "crypto/tls." + "crypto/ecdh." + "crypto/ecdsa." + "crypto/ed25519." +
		"crypto/rsa." + "crypto/sha256." + "crypto/sha512." + "crypto/sha1." + "crypto/md5." +
		"crypto/hmac." + "crypto/aes." + "crypto/cipher." + "crypto/elliptic." + "crypto/rand." + "crypto/subtle." +
		"vendor/golang.org/x/net/" + "vendor/golang.org/x/crypto/" + "vendor/golang.org/x/sys/" + "vendor/golang.org/x/text/" +
		"compress/flate." + "compress/gzip." + "compress/zlib." + "archive/tar." + "archive/zip." +
		"net/http/httputil." + "net/http/httptrace." + "net/http/internal/http2." + "net/http/server." +
		"net/http.Request" + "net/http.ResponseWriter" + "net/http.Header" + "net/http.Handler" + "net/http.Client" + "net/http." +
		"net/textproto." + "net/url." + "net/mail." + "net/smtp." + "net/netip." + "net.Conn" + "net.Addr" + "net.IP" + "net." +
		"encoding/json." + "encoding/binary." + "encoding/xml." + "encoding/base64." + "encoding/hex." +
		"encoding/gob." + "encoding/asn1." + "encoding/pem." + "encoding/csv." + "encoding/ascii85." +
		"debug/elf." + "debug/dwarf." + "debug/macho." + "debug/pe." + "debug/gosym." +
		"image/color." + "image/png." + "image/jpeg." + "image." + "database/sql/driver." + "database/sql." +
		"html/template." + "text/template/parse." + "text/template." + "regexp/syntax." + "regexp." +
		"math/rand/v2." + "math/rand." + "math/cmplx." + "math/bits." + "math/big.Int" + "math/big." + "math." +
		"unique." + "weak." + "iter." + "structs." + "cmp." + "slices." + "maps." + "sort." + "container/" +
		"internal/runtime/atomic." + "internal/runtime/maps." + "internal/runtime/sys." +
		"internal/runtime/cgroup." + "internal/runtime/math." + "internal/runtime/exithook." +
		"internal/runtime/gc." + "internal/runtime/strconv." + "internal/abi.Type" + "internal/abi.FuncType" +
		"internal/abi.StructField" + "internal/abi.Method" + "internal/abi." +
		"internal/bytealg." + "internal/goarch." + "internal/goos." + "internal/gover." +
		"internal/reflectlite." + "internal/godebug." + "internal/oserror." + "internal/poll." +
		"internal/syscall/unix." + "internal/fmtsort." + "internal/bisect." + "internal/cpu." +
		"internal/filepathlite." + "internal/stringslite." + "internal/itoa." + "internal/chacha8rand." +
		"internal/sync." + "internal/race." + "internal/asan." + "internal/msan." +
		"internal/testlog." + "internal/safefilepath." + "internal/saferio." + "internal/zstd." +
		"internal/byteorder." + "internal/coverage/" + "internal/profilerecord." + "internal/pkgbits." +
		"path/filepath." + "path." + "os/exec." + "os.File" + "os.FileInfo" + "os." +
		"io/fs.FileInfo" + "io/fs.FS" + "io/fs." + "io.Reader" + "io.Writer" + "io.ReadCloser" + "io." +
		"syscall.Errno" + "syscall.RawConn" + "syscall." + "time.Time" + "time.Duration" + "time.Location" + "time." +
		"strconv." + "unicode/utf8." + "unicode/utf16." + "unicode." +
		"reflect.Value" + "reflect.Type" + "reflect.StructField" + "reflect.Method" + "reflect." +
		"fmt.Sprintf" + "fmt.Errorf" + "fmt.Fprintf" + "fmt." +
		"bytes.Buffer" + "bytes." + "strings.Builder" + "strings." + "errors.New" + "errors." +
		"sync/atomic." + "sync.Mutex" + "sync.RWMutex" + "sync.WaitGroup" + "sync.Once" + "sync.Pool" + "sync." +
		"context.Context" + "context." + "bufio.Reader" + "bufio.Writer" + "bufio." +
		"log/slog." + "log." + "flag." + "testing.T" + "testing.B" + "testing." +
		"runtime.gopanic" + "runtime.panicIndex" + "runtime.panicSlice" + "runtime.panicBounds" +
		"runtime.makeslice" + "runtime.newobject" + "runtime.growslice" + "runtime.mapaccess" + "runtime.mapassign" +
		"runtime.mapaccess2_faststr" + "runtime.mapassign_faststr" + "runtime.mapdelete" +
		"runtime.mapaccess1_fast64" + "runtime.mapaccess2_fast64" + "runtime.mapassign_fast64" +
		"runtime.mapaccess1_fast32" + "runtime.mapaccess2_fast32" + "runtime.mapassign_fast32" +
		"runtime.memmove" + "runtime.memclrNoHeapPointers" + "runtime.memclrHasPointers" + "runtime.gcWriteBarrier" +
		"runtime.gcWriteBarrier1" + "runtime.gcWriteBarrier2" + "runtime.gcWriteBarrier3" + "runtime.gcWriteBarrier4" +
		"runtime.morestack_noctxt" + "runtime.morestack" + "runtime.typedmemmove" + "runtime.assertE2I" +
		"runtime.assertI2I" + "runtime.typeAssert" + "runtime.interfaceSwitch" + "runtime.efaceeq" + "runtime.ifaceeq" +
		"runtime.convTstring" + "runtime.convTslice" + "runtime.convT64" + "runtime.convT32" + "runtime.convT" +
		"runtime.deferreturn" + "runtime.deferprocStack" + "runtime.selectgo" + "runtime.chanrecv" + "runtime.chansend" +
		"runtime.concatstrings" + "runtime.concatstring2" + "runtime.concatstring3" +
		"runtime.slicebytetostring" + "runtime.stringtoslicebyte" + "runtime.strequal" + "runtime.memequal" +
		"runtime.throw" + "runtime.systemstack" + "runtime.lock" + "runtime.unlock" + "runtime." +
		"go.shape." + "type:.eq." + "type:.hash." + "type:.importpath." + "$f64." + "$f32." +
		"go:itab." + "go:string." + "go:func." + "go:main." + "go:cuinfo." + "go:info." +
		"go:range." + "go:loc." + "go:debug_lines." + "go:pcvalue." + "go:funcdesc." + "go:file." + "pkg." + "type:." +
		"DW_AT_" + "DW_TAG_" + "DW_FORM_" + "file://" + "/home/" + "src/" + ".go" +
		"struct { " + "interface{}" + "[]byte" + "[]string" + "[]uint8" + "map[" + "chan " + "func(" +
		"string" + "error" + "uintptr" + "unsafe.Pointer" +
		"uint64" + "uint32" + "uint16" + "uint8" + "int64" + "int32" + "bool" + "float64" +
		"ABIInternal" + "ABI0" + "build id \"" +
		"!<arch>\n__.PKGDEF       0           0     0     644     " +
		"_go_.o          0           0     0     644     " +
		"go object " + "\nexports\n$$\nB" + "\n$$\n" + "\n!\n\x00go120ld",
)

// PackDictChecksum returns a checksum of packDict so callers can version pack
// formats against dictionary changes cleanly.
func PackDictChecksum() uint32 {
	return crc32.ChecksumIEEE(packDict)
}

var flateWriterPool = sync.Pool{
	New: func() any {
		w, _ := flate.NewWriterDict(io.Discard, 6, packDict)
		return w
	},
}

var flateFastWriterPool = sync.Pool{
	New: func() any {
		w, _ := flate.NewWriterDict(io.Discard, flate.BestSpeed, packDict)
		return w
	},
}

var flateBestWriterPool = sync.Pool{
	New: func() any {
		w, _ := flate.NewWriterDict(io.Discard, 6, packDict)
		return w
	},
}

var flateHighWriterPool = sync.Pool{
	New: func() any {
		w, _ := flate.NewWriterDict(io.Discard, 7, packDict)
		return w
	},
}

var flateMaxWriterPool = sync.Pool{
	New: func() any {
		w, _ := flate.NewWriterDict(io.Discard, 8, packDict)
		return w
	},
}

// PackSpec describes a slice inside a pack file:
// "<off>:<storedSize>:<rawSize>:<flags>:<path>".
type PackSpec struct {
	Off        int64
	StoredSize uint32
	RawSize    uint32
	Flags      uint32
	Path       string
}

func FormatPackSpec(off int64, storedSize, rawSize, flags uint32, path string) string {
	return fmt.Sprintf("%d:%d:%d:%d:%s", off, storedSize, rawSize, flags, path)
}

func ParsePackSpec(s string) (PackSpec, error) {
	var spec PackSpec
	rest := s
	parts := make([]string, 4)
	for i := 0; i < 4; i++ {
		idx := strings.IndexByte(rest, ':')
		if idx < 0 {
			return PackSpec{}, fmt.Errorf("invalid pack spec %q", s)
		}
		parts[i] = rest[:idx]
		rest = rest[idx+1:]
	}
	if rest == "" {
		return PackSpec{}, fmt.Errorf("invalid pack spec %q: empty path", s)
	}
	off, err := strconv.ParseInt(parts[0], 10, 64)
	if err != nil || off < 0 {
		return PackSpec{}, fmt.Errorf("invalid pack spec offset %q", parts[0])
	}
	stored, err := strconv.ParseUint(parts[1], 10, 32)
	if err != nil {
		return PackSpec{}, fmt.Errorf("invalid pack spec storedSize %q", parts[1])
	}
	raw, err := strconv.ParseUint(parts[2], 10, 32)
	if err != nil || raw > packMaxEntrySize {
		return PackSpec{}, fmt.Errorf("invalid pack spec rawSize %q", parts[2])
	}
	flags, err := strconv.ParseUint(parts[3], 10, 32)
	if err != nil {
		return PackSpec{}, fmt.Errorf("invalid pack spec flags %q", parts[3])
	}
	spec.Off = off
	spec.StoredSize = uint32(stored)
	spec.RawSize = uint32(raw)
	spec.Flags = uint32(flags)
	spec.Path = rest
	return spec, nil
}

var (
	flateReaderPool = sync.Pool{
		New: func() any {
			return flate.NewReader(bytes.NewReader(nil))
		},
	}
	flateDictReaderPool = sync.Pool{
		New: func() any {
			return flate.NewReaderDict(bytes.NewReader(nil), packDict)
		},
	}
)

func splitArchivePkgDef(raw []byte) (p0, p1 []byte, ok bool) {
	if len(raw) <= 68 || !bytes.HasPrefix(raw, []byte("!<arch>\n")) {
		return nil, nil, false
	}
	hdr := raw[8:68]
	if !bytes.HasPrefix(hdr[0:16], []byte("__.PKGDEF")) {
		return nil, nil, false
	}
	sz, err := strconv.ParseInt(strings.TrimSpace(string(hdr[48:58])), 10, 64)
	if err != nil || sz < 0 || sz > int64(len(raw)-68) {
		return nil, nil, false
	}
	tail := 68 + int(sz)
	if sz%2 != 0 && tail < len(raw) {
		tail++
	}
	if tail >= len(raw) || len(raw)-tail < 60 {
		return nil, nil, false
	}
	return raw[:tail], raw[tail:], true
}

// PackEncode optionally filters and compresses raw.
// Returns the bytes to store (which may alias raw if uncompressed) and flags.
func PackEncode(raw []byte) ([]byte, uint32) {
	if len(raw) < packMinCompressSize || len(raw) > packMaxEntrySize {
		return raw, 0
	}
	if len(raw) >= 1024 {
		if p0, p1, ok := splitArchivePkgDef(raw); ok {
			var enc0, enc1 []byte
			var f0, f1 uint32
			if len(raw) >= 64<<10 {
				var wg sync.WaitGroup
				wg.Add(1)
				go func() {
					defer wg.Done()
					enc0, f0 = packEncodePayload(p0, 0)
				}()
				enc1, f1 = packEncodePayload(p1, 2)
				wg.Wait()
			} else {
				enc0, f0 = packEncodePayload(p0, 0)
				enc1, f1 = packEncodePayload(p1, 2)
			}
			total := 16 + len(enc0) + len(enc1)
			if total < len(raw) {
				out := make([]byte, total)
				binary.LittleEndian.PutUint32(out[0:4], uint32(len(p0)))
				binary.LittleEndian.PutUint32(out[4:8], f0)
				binary.LittleEndian.PutUint32(out[8:12], uint32(len(enc0)))
				binary.LittleEndian.PutUint32(out[12:16], f1)
				copy(out[16:], enc0)
				copy(out[16+len(enc0):], enc1)
				return out, PackFlagArSplit
			}
		}
	}
	return packEncodePayload(raw, 1)
}

func packEncodePayload(raw []byte, filterMode int) ([]byte, uint32) {
	if len(raw) < packMinCompressSize || len(raw) > packMaxEntrySize {
		return raw, 0
	}
	if len(raw) <= packLZ4MaxSize {
		if out, ok := LZ4CompressRaw(raw, len(raw)-32); ok {
			return out, PackFlagLZ4
		}
		return raw, 0
	}
	var flags uint32
	src := raw
	switch filterMode {
	case 1:
		if filtered, ok := filterArchiveOrObj(raw); ok {
			src = filtered
			flags |= PackFlagArchiveFilter | PackFlagDeltaFields
		}
	case 2:
		if filtered, ok := filterArchiveTail(raw); ok {
			src = filtered
			flags |= PackFlagArchiveFilter | PackFlagDeltaFields
		}
	}
	if len(src) >= packBigLZMinSize && len(src) < packFastChunkMinSize {
		if lz := bigLZCompress(src); lz != nil {
			src = lz
			flags |= PackFlagBigLZ
		}
	}

	if (filterMode == 0 && len(raw) >= 4<<10 && len(raw) <= 2<<20 && flags&PackFlagBigLZ == 0) || len(raw) >= packLZRCMinSize {
		out := lzCompress(src)
		if len(out) >= len(raw) {
			return raw, 0
		}
		return out, flags | PackFlagLZRC
	}

	if len(src) >= packChunkMinSize {
		if out, ok := encodeChunkedFlate(src, len(raw)); ok {
			return out, flags | PackFlagFlate | PackFlagDict | PackFlagChunked
		}
		return raw, 0
	}

	var buf bytes.Buffer
	buf.Grow(len(raw) / 2)
	pool := &flateWriterPool
	if len(raw) >= packFlateHighMinSize {
		pool = &flateBestWriterPool
	}
	fw := pool.Get().(*flate.Writer)
	fw.Reset(&buf)
	_, werr := fw.Write(src)
	cerr := fw.Close()
	pool.Put(fw)
	if werr != nil || cerr != nil || buf.Len() >= len(raw) {
		return raw, 0
	}
	return buf.Bytes(), flags | PackFlagFlate | PackFlagDict
}

func encodeChunkedFlate(src []byte, rawLimit int) ([]byte, bool) {
	n := (len(src) + packChunkSize - 1) / packChunkSize
	if n < 2 || n > packMaxChunks {
		return nil, false
	}
	pool := &flateBestWriterPool
	if len(src) >= packFastChunkMinSize {
		pool = &flateFastWriterPool
	}
	chunks := make([][]byte, n)
	rawLens := make([]uint32, n)
	workers := min(n, max(1, runtime.GOMAXPROCS(0)))
	var next atomic.Uint32
	var failed atomic.Bool
	var wg sync.WaitGroup
	wg.Add(workers)
	for w := 0; w < workers; w++ {
		go func() {
			defer wg.Done()
			for {
				i := int(next.Add(1) - 1)
				if i >= n || failed.Load() {
					return
				}
				start := i * packChunkSize
				end := min(len(src), start+packChunkSize)
				rawLens[i] = uint32(end - start)
				var buf bytes.Buffer
				buf.Grow((end - start) / 2)
				fw := pool.Get().(*flate.Writer)
				fw.Reset(&buf)
				_, werr := fw.Write(src[start:end])
				cerr := fw.Close()
				pool.Put(fw)
				if werr != nil || cerr != nil {
					failed.Store(true)
					return
				}
				chunks[i] = buf.Bytes()
			}
		}()
	}
	wg.Wait()
	if failed.Load() {
		return nil, false
	}
	hdrLen := 4 + n*8
	total := hdrLen
	for _, c := range chunks {
		total += len(c)
	}
	if total >= rawLimit {
		return nil, false
	}
	out := make([]byte, total)
	binary.LittleEndian.PutUint32(out[0:4], uint32(n))
	off := hdrLen
	for i, c := range chunks {
		t := 4 + i*8
		binary.LittleEndian.PutUint32(out[t:t+4], uint32(len(c)))
		binary.LittleEndian.PutUint32(out[t+4:t+8], rawLens[i])
		copy(out[off:], c)
		off += len(c)
	}
	return out, true
}

func decodeChunkedFlate(stored []byte, rawSize, flags uint32, reservePrefix int) ([]byte, error) {
	if len(stored) < 4 {
		return nil, errors.New("pack chunked header truncated")
	}
	n := int(binary.LittleEndian.Uint32(stored[0:4]))
	if n < 1 || n > packMaxChunks {
		return nil, fmt.Errorf("pack chunk count %d out of range", n)
	}
	hdrLen := 4 + n*8
	if len(stored) < hdrLen {
		return nil, errors.New("pack chunked table truncated")
	}
	type chunkSpan struct {
		compOff uint64
		compLen uint32
		dstOff  uint64
		rawLen  uint32
	}
	spans := make([]chunkSpan, n)
	var compOff = uint64(hdrLen)
	var dstOff uint64
	dstLimit := uint64(rawSize)
	if flags&PackFlagBigLZ != 0 {
		dstLimit = uint64(packMaxEntrySize)
	}
	for i := 0; i < n; i++ {
		t := 4 + i*8
		clen := binary.LittleEndian.Uint32(stored[t : t+4])
		rlen := binary.LittleEndian.Uint32(stored[t+4 : t+8])
		if clen == 0 && rlen > 0 {
			return nil, errors.New("pack empty compressed chunk")
		}
		if rlen > packMaxEntrySize || dstOff+uint64(rlen) > dstLimit {
			return nil, errors.New("pack chunk rawSize overflow")
		}
		if uint64(clen) > uint64(len(stored))-compOff {
			return nil, errors.New("pack chunk storedSize overflow")
		}
		spans[i] = chunkSpan{compOff: compOff, compLen: clen, dstOff: dstOff, rawLen: rlen}
		compOff += uint64(clen)
		dstOff += uint64(rlen)
	}
	if compOff != uint64(len(stored)) || (flags&PackFlagBigLZ == 0 && dstOff != uint64(rawSize)) {
		return nil, errors.New("pack chunked size mismatch")
	}
	pref := reservePrefix
	if flags&PackFlagBigLZ != 0 {
		pref = 0
	}
	out := make([]byte, pref+int(dstOff))
	var dict []byte
	if flags&PackFlagDict != 0 {
		dict = packDict
	}
	workers := min(n, max(1, runtime.GOMAXPROCS(0)))
	var next atomic.Uint32
	var mu sync.Mutex
	var firstErr error
	var wg sync.WaitGroup
	wg.Add(workers)
	for w := 0; w < workers; w++ {
		go func() {
			defer wg.Done()
			for {
				i := int(next.Add(1) - 1)
				if i >= n {
					return
				}
				mu.Lock()
				hadErr := firstErr != nil
				mu.Unlock()
				if hadErr {
					return
				}
				sp := spans[i]
				start := uint64(pref) + sp.dstOff
				end := start + uint64(sp.rawLen)
				dst := out[start:end:end]
				if rerr := fastFlateDecodeInto(dst, stored[sp.compOff:sp.compOff+uint64(sp.compLen)], dict); rerr != nil {
					mu.Lock()
					if firstErr == nil {
						firstErr = fmt.Errorf("pack chunked flate decode failed: %w", rerr)
					}
					mu.Unlock()
					return
				}
			}
		}()
	}
	wg.Wait()
	if firstErr != nil {
		return nil, firstErr
	}
	if flags&PackFlagBigLZ != 0 {
		res := make([]byte, reservePrefix+int(rawSize))
		if lerr := bigLZDecompressInto(res[reservePrefix:], out); lerr != nil {
			return nil, fmt.Errorf("pack biglz decode failed: %w", lerr)
		}
		return res, nil
	}
	return out, nil
}

var (
	packDecodeScratchPool sync.Pool
	packSpecReadPool      sync.Pool
)

func getPooledBytes(pool *sync.Pool, size int) (*[]byte, []byte) {
	if p := pool.Get(); p != nil {
		bp := p.(*[]byte)
		if cap(*bp) >= size {
			return bp, (*bp)[:size]
		}
	}
	b := make([]byte, size)
	return &b, b
}

func putPooledBytes(pool *sync.Pool, bp *[]byte) {
	if bp != nil && cap(*bp) <= 4<<20 {
		pool.Put(bp)
	}
}

// PackDecode decodes a packed payload given its rawSize and flags.
func PackDecode(stored []byte, rawSize, flags uint32) ([]byte, error) {
	return packDecode(stored, rawSize, flags, false)
}

func packDecode(stored []byte, rawSize, flags uint32, ownStored bool) ([]byte, error) {
	if rawSize > packMaxEntrySize {
		return nil, fmt.Errorf("pack rawSize %d exceeds limit", rawSize)
	}
	if flags&PackFlagArSplit != 0 {
		if len(stored) < 16 {
			return nil, errors.New("pack arsplit header truncated")
		}
		rawLen0 := binary.LittleEndian.Uint32(stored[0:4])
		f0 := binary.LittleEndian.Uint32(stored[4:8])
		compLen0 := binary.LittleEndian.Uint32(stored[8:12])
		f1 := binary.LittleEndian.Uint32(stored[12:16])
		if rawLen0 > rawSize || uint64(16)+uint64(compLen0) > uint64(len(stored)) {
			return nil, errors.New("pack arsplit bounds overflow")
		}
		if f0&PackFlagArSplit != 0 || f1&PackFlagArSplit != 0 {
			return nil, errors.New("pack nested arsplit invalid")
		}
		comp0 := stored[16 : 16+compLen0]
		comp1 := stored[16+compLen0:]
		rawLen1 := rawSize - rawLen0
		var out0, out1 []byte
		var err0, err1 error
		if rawSize >= 128<<10 {
			var wg sync.WaitGroup
			wg.Add(1)
			go func() {
				defer wg.Done()
			out0, err0 = packDecodePayload(comp0, rawLen0, f0, false, false, 0)
			}()
			out1, err1 = packDecodePayload(comp1, rawLen1, f1, false, true, 0)
			wg.Wait()
		} else {
			out0, err0 = packDecodePayload(comp0, rawLen0, f0, false, false, 0)
			out1, err1 = packDecodePayload(comp1, rawLen1, f1, false, true, 0)
		}
		if err0 != nil {
			return nil, err0
		}
		if err1 != nil {
			return nil, err1
		}
		out := make([]byte, int(rawSize))
		copy(out, out0)
		copy(out[rawLen0:], out1)
		return out, nil
	}
	return packDecodePayload(stored, rawSize, flags, ownStored, false, 0)
}

func packDecodePayload(stored []byte, rawSize, flags uint32, ownStored, isArTail bool, reservePrefix int) ([]byte, error) {
	if rawSize > packMaxEntrySize {
		return nil, fmt.Errorf("pack rawSize %d exceeds limit", rawSize)
	}
	if flags&PackFlagArSplit != 0 {
		return nil, errors.New("pack unexpected arsplit flag")
	}
	var out []byte
	if flags&PackFlagLZ4 != 0 {
		var err error
		out, err = LZ4Decompress(stored, int(rawSize))
		if err != nil {
			return nil, fmt.Errorf("pack lz4 decode failed: %w", err)
		}
		if reservePrefix > 0 {
			res := make([]byte, reservePrefix+len(out))
			copy(res[reservePrefix:], out)
			out = res
		}
	} else if flags&PackFlagLZRC != 0 {
		var err error
		out, err = lzDecompress(stored, int(rawSize), int(rawSize))
		if err != nil {
			return nil, fmt.Errorf("pack lzrc decode failed: %w", err)
		}
		if reservePrefix > 0 {
			res := make([]byte, reservePrefix+len(out))
			copy(res[reservePrefix:], out)
			out = res
		}
	} else if flags&PackFlagFlate != 0 {
		if flags&PackFlagChunked != 0 {
			var cerr error
			out, cerr = decodeChunkedFlate(stored, rawSize, flags, reservePrefix)
			if cerr != nil {
				return nil, cerr
			}
		} else {
			var dict []byte
			if flags&PackFlagDict != 0 {
				dict = packDict
			}
			if flags&PackFlagBigLZ != 0 {
				hint := int(rawSize) / 2
				if hint < 4096 {
					hint = 4096
				}
				if hint > int(rawSize)+1 {
					hint = int(rawSize) + 1
				}
				var bp *[]byte
				if p := packDecodeScratchPool.Get(); p != nil {
					cand := p.(*[]byte)
					if cap(*cand) >= hint {
						bp = cand
					}
				}
				if bp == nil {
					b := make([]byte, 0, hint)
					bp = &b
				}
				lzData, rerr := fastFlateDecodeAppend((*bp)[:0], stored, dict, packMaxEntrySize)
				*bp = lzData
				if rerr != nil {
					putPooledBytes(&packDecodeScratchPool, bp)
					return nil, fmt.Errorf("pack flate decode failed: %w", rerr)
				}
				out = make([]byte, reservePrefix+int(rawSize))
				lerr := bigLZDecompressInto(out[reservePrefix:], lzData)
				putPooledBytes(&packDecodeScratchPool, bp)
				if lerr != nil {
					return nil, fmt.Errorf("pack biglz decode failed: %w", lerr)
				}
			} else {
				out = make([]byte, reservePrefix+int(rawSize))
				if rerr := fastFlateDecodeInto(out[reservePrefix:], stored, dict); rerr != nil {
					return nil, fmt.Errorf("pack flate decode failed: %w", rerr)
				}
			}
		}
	} else if flags&PackFlagBigLZ != 0 {
		out = make([]byte, reservePrefix+int(rawSize))
		if lerr := bigLZDecompressInto(out[reservePrefix:], stored); lerr != nil {
			return nil, fmt.Errorf("pack biglz decode failed: %w", lerr)
		}
	} else {
		if uint32(len(stored)) != rawSize {
			return nil, fmt.Errorf("pack raw length mismatch: got %d, want %d", len(stored), rawSize)
		}
		if reservePrefix > 0 {
			out = make([]byte, reservePrefix+int(rawSize))
			copy(out[reservePrefix:], stored)
		} else if ownStored {
			out = stored
		} else {
			out = bytes.Clone(stored)
		}
	}
	if flags&PackFlagArchiveFilter != 0 {
		target := out[reservePrefix:]
		if isArTail {
			if err := unfilterArchiveTail(target, flags); err != nil {
				return nil, err
			}
		} else {
			if err := unfilterArchiveOrObj(target, flags); err != nil {
				return nil, err
			}
		}
	}
	return out, nil
}

func readFullAt(f *os.File, buf []byte, off int64) error {
	for len(buf) > 0 {
		n, err := f.ReadAt(buf, off)
		buf = buf[n:]
		off += int64(n)
		if err != nil {
			if err == io.EOF && len(buf) == 0 {
				return nil
			}
			return err
		}
	}
	return nil
}

// ReadPackSpec reads and decodes the entry described by spec.
func ReadPackSpec(spec PackSpec) ([]byte, error) {
	f, err := os.Open(spec.Path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	return ReadPackSpecWithFile(f, spec)
}

// ReadPackSpecWithFile reads and decodes the entry described by spec using an already-open file.
func ReadPackSpecWithFile(f *os.File, spec PackSpec) ([]byte, error) {
	if spec.Off < 0 || spec.StoredSize > packMaxEntrySize || spec.RawSize > packMaxEntrySize {
		return nil, errors.New("pack entry too large")
	}
	if spec.Flags&(PackFlagLZ4|PackFlagLZRC|PackFlagFlate|PackFlagBigLZ|PackFlagArSplit) != 0 {
		bp, stored := getPooledBytes(&packSpecReadPool, int(spec.StoredSize))
		if err := readFullAt(f, stored, spec.Off); err != nil {
			putPooledBytes(&packSpecReadPool, bp)
			return nil, err
		}
		out, derr := packDecode(stored, spec.RawSize, spec.Flags, true)
		putPooledBytes(&packSpecReadPool, bp)
		return out, derr
	}
	stored := make([]byte, int(spec.StoredSize))
	if err := readFullAt(f, stored, spec.Off); err != nil {
		return nil, err
	}
	return packDecode(stored, spec.RawSize, spec.Flags, true)
}

// ReadPackObj reads and decodes only the object payload needed by the linker,
// skipping __.PKGDEF when the entry uses PackFlagArSplit.
func ReadPackObj(spec PackSpec) ([]byte, error) {
	if spec.Flags&PackFlagArSplit == 0 {
		return ReadPackSpec(spec)
	}
	if spec.Off < 0 || spec.StoredSize < 16 || spec.StoredSize > packMaxEntrySize || spec.RawSize > packMaxEntrySize {
		return nil, errors.New("pack arsplit entry bounds invalid")
	}
	f, err := os.Open(spec.Path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	return ReadPackObjWithFile(f, spec)
}

// ReadPackObjWithFile reads and decodes only the object payload needed by the linker
// using an already-open pack file handle.
func ReadPackObjWithFile(f *os.File, spec PackSpec) ([]byte, error) {
	if spec.Flags&PackFlagArSplit == 0 {
		return ReadPackSpecWithFile(f, spec)
	}
	if spec.Off < 0 || spec.StoredSize < 16 || spec.StoredSize > packMaxEntrySize || spec.RawSize > packMaxEntrySize {
		return nil, errors.New("pack arsplit entry bounds invalid")
	}

	var hdr [16]byte
	if err := readFullAt(f, hdr[:], spec.Off); err != nil {
		return nil, err
	}
	rawLen0 := binary.LittleEndian.Uint32(hdr[0:4])
	compLen0 := binary.LittleEndian.Uint32(hdr[8:12])
	f1 := binary.LittleEndian.Uint32(hdr[12:16])
	if rawLen0 > spec.RawSize || uint64(16)+uint64(compLen0) > uint64(spec.StoredSize) || f1&PackFlagArSplit != 0 {
		return nil, errors.New("pack arsplit header invalid")
	}
	rawLen1 := spec.RawSize - rawLen0
	compLen1 := spec.StoredSize - 16 - compLen0
	bp, comp1 := getPooledBytes(&packSpecReadPool, int(compLen1))
	if err := readFullAt(f, comp1, spec.Off+16+int64(compLen0)); err != nil {
		putPooledBytes(&packSpecReadPool, bp)
		return nil, err
	}
	out, derr := packDecodePayload(comp1, rawLen1, f1, true, true, 8)
	putPooledBytes(&packSpecReadPool, bp)
	if derr != nil {
		return nil, derr
	}
	copy(out, "!<arch>\n")
	return out, nil
}

// ReadPackPkgDef reads and decodes the leading archive header + __.PKGDEF
// payload when the entry uses PackFlagArSplit, avoiding truncating and decoding twice.
func ReadPackPkgDef(spec PackSpec) ([]byte, error) {
	if spec.Flags&PackFlagArSplit == 0 {
		return ReadPackSpec(spec)
	}
	if spec.Off < 0 || spec.StoredSize < 16 || spec.StoredSize > packMaxEntrySize || spec.RawSize > packMaxEntrySize {
		return nil, errors.New("pack arsplit entry bounds invalid")
	}
	f, err := os.Open(spec.Path)
	if err != nil {
		return nil, err
	}
	defer f.Close()

	var hdr [16]byte
	if err := readFullAt(f, hdr[:], spec.Off); err != nil {
		return nil, err
	}
	rawLen0 := binary.LittleEndian.Uint32(hdr[0:4])
	f0 := binary.LittleEndian.Uint32(hdr[4:8])
	compLen0 := binary.LittleEndian.Uint32(hdr[8:12])
	if rawLen0 > spec.RawSize || uint64(16)+uint64(compLen0) > uint64(spec.StoredSize) || f0&PackFlagArSplit != 0 {
		return nil, errors.New("pack arsplit header invalid")
	}
	bp, comp0 := getPooledBytes(&packSpecReadPool, int(compLen0))
	if err := readFullAt(f, comp0, spec.Off+16); err != nil {
		putPooledBytes(&packSpecReadPool, bp)
		return nil, err
	}
	out0, derr := packDecodePayload(comp0, rawLen0, f0, false, false, 0)
	putPooledBytes(&packSpecReadPool, bp)
	return out0, derr
}

// ReadPackPrefix reads at most maxBytes of the decoded entry (for fast buildid inspection).
func ReadPackPrefix(path string, off int64, storedSize, rawSize, flags uint32, maxBytes int) ([]byte, error) {
	if off < 0 || storedSize > packMaxEntrySize || rawSize > packMaxEntrySize {
		return nil, errors.New("pack entry bounds invalid")
	}
	want := min(maxBytes, int(rawSize))
	if want == 0 {
		return nil, nil
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()

	if flags&PackFlagArSplit != 0 {
		if storedSize < 16 {
			return nil, errors.New("pack arsplit header truncated")
		}
		var hdr [16]byte
		if _, err := io.ReadFull(io.NewSectionReader(f, off, 16), hdr[:]); err != nil {
			return nil, err
		}
		rawLen0 := binary.LittleEndian.Uint32(hdr[0:4])
		f0 := binary.LittleEndian.Uint32(hdr[4:8])
		compLen0 := binary.LittleEndian.Uint32(hdr[8:12])
		if rawLen0 > rawSize || uint64(16)+uint64(compLen0) > uint64(storedSize) || f0&PackFlagArSplit != 0 {
			return nil, errors.New("pack arsplit header invalid")
		}
		if want <= int(rawLen0) {
			bp, comp0 := getPooledBytes(&packSpecReadPool, int(compLen0))
			if _, err := io.ReadFull(io.NewSectionReader(f, off+16, int64(compLen0)), comp0); err != nil {
				putPooledBytes(&packSpecReadPool, bp)
				return nil, err
			}
			out0, derr := packDecodePayload(comp0, rawLen0, f0, true, false, 0)
			putPooledBytes(&packSpecReadPool, bp)
			if derr != nil {
				return nil, derr
			}
			return out0[:want], nil
		}
		bp, stored := getPooledBytes(&packSpecReadPool, int(storedSize))
		if _, err := io.ReadFull(io.NewSectionReader(f, off, int64(storedSize)), stored); err != nil {
			putPooledBytes(&packSpecReadPool, bp)
			return nil, err
		}
		full, derr := packDecode(stored, rawSize, flags, true)
		putPooledBytes(&packSpecReadPool, bp)
		if derr != nil {
			return nil, derr
		}
		return full[:want], nil
	}

	sr := io.NewSectionReader(f, off, int64(storedSize))
	if flags&PackFlagLZ4 != 0 {
		stored := make([]byte, int(storedSize))
		if _, err := io.ReadFull(sr, stored); err != nil {
			return nil, err
		}
		return LZ4DecompressPrefix(stored, int(rawSize), want)
	}
	if flags&PackFlagLZRC != 0 {
		stored := make([]byte, int(storedSize))
		if _, err := io.ReadFull(sr, stored); err != nil {
			return nil, err
		}
		return lzDecompress(stored, int(rawSize), want)
	}
	if flags&PackFlagFlate != 0 {
		if flags&PackFlagChunked != 0 {
			var hdrHead [12]byte
			if _, err := io.ReadFull(sr, hdrHead[:]); err != nil {
				return nil, err
			}
			n := binary.LittleEndian.Uint32(hdrHead[0:4])
			if n < 1 || n > packMaxChunks {
				return nil, fmt.Errorf("pack chunk count %d out of range", n)
			}
			hdrLen := uint64(4) + uint64(n)*8
			if hdrLen > uint64(storedSize) {
				return nil, errors.New("pack chunked table truncated")
			}
			comp0 := binary.LittleEndian.Uint32(hdrHead[4:8])
			raw0 := binary.LittleEndian.Uint32(hdrHead[8:12])
			if uint64(comp0) > uint64(storedSize)-hdrLen {
				return nil, errors.New("pack chunk 0 out of bounds")
			}
			if want <= int(raw0) {
				sr = io.NewSectionReader(f, off+int64(hdrLen), int64(comp0))
			} else {
				stored := make([]byte, int(storedSize))
				if _, err := io.ReadFull(io.NewSectionReader(f, off, int64(storedSize)), stored); err != nil {
					return nil, err
				}
				full, err := decodeChunkedFlate(stored, rawSize, flags, 0)
				if err != nil {
					return nil, err
				}
				return full[:want], nil
			}
		}
		var fr io.ReadCloser
		var pool *sync.Pool
		if flags&PackFlagDict != 0 {
			pool = &flateDictReaderPool
			fr = pool.Get().(io.ReadCloser)
			_ = fr.(flate.Resetter).Reset(sr, packDict)
		} else {
			pool = &flateReaderPool
			fr = pool.Get().(io.ReadCloser)
			_ = fr.(flate.Resetter).Reset(sr, nil)
		}
		if flags&PackFlagBigLZ != 0 {
			out, perr := bigLZDecompressPrefixReader(fr, int(rawSize), want)
			_ = fr.Close()
			pool.Put(fr)
			return out, perr
		}
		out := make([]byte, want)
		n, err := io.ReadFull(fr, out)
		_ = fr.Close()
		pool.Put(fr)
		if err != nil && !errors.Is(err, io.ErrUnexpectedEOF) && !errors.Is(err, io.EOF) {
			return nil, err
		}
		return out[:n], nil
	}
	if flags&PackFlagBigLZ != 0 {
		return bigLZDecompressPrefixReader(sr, int(rawSize), want)
	}
	out := make([]byte, want)
	n, err := io.ReadFull(sr, out)
	if err != nil && !errors.Is(err, io.ErrUnexpectedEOF) && !errors.Is(err, io.EOF) {
		return nil, err
	}
	return out[:n], nil
}

const (
	goobjHeaderSize = len(Magic) + 8 + 4 + 4*NBlk // 8+8+4+76 = 96
)

var goobjBlockStrides = [NBlk - 1]int{
	BlkSymdef:      SymSize,
	BlkHashed64def: SymSize,
	BlkHasheddef:   SymSize,
	BlkNonpkgdef:   SymSize,
	BlkNonpkgref:   SymSize,
	BlkRefFlags:    RefFlagsSize,
	BlkReloc:       RelocSize,
	BlkAux:         AuxSize,
	BlkRefName:     RefNameSize,
}

func filterArMembers(buf []byte, startOff int) ([]byte, bool) {
	out := bytes.Clone(buf)
	changed := false
	off := startOff
	for off+60 <= len(out) {
		hdr := out[off : off+60]
		sizeStr := strings.TrimSpace(string(hdr[48:58]))
		sz, err := strconv.ParseInt(sizeStr, 10, 64)
		if err != nil || sz < 0 || off+60+int(sz) > len(out) {
			break
		}
		pay := out[off+60 : off+60+int(sz)]
		if idx := findGoobjStart(pay); idx >= 0 {
			if filterGoobjInPlace(pay[idx:]) {
				changed = true
			}
		}
		off += 60 + int(sz)
		if sz%2 != 0 && off < len(out) {
			off++
		}
	}
	if !changed {
		return nil, false
	}
	return out, true
}

func filterArchiveOrObj(raw []byte) ([]byte, bool) {
	if bytes.HasPrefix(raw, []byte("!<arch>\n")) {
		return filterArMembers(raw, 8)
	}
	if idx := findGoobjStart(raw); idx >= 0 {
		out := bytes.Clone(raw)
		if filterGoobjInPlace(out[idx:]) {
			return out, true
		}
	}
	return nil, false
}

func filterArchiveTail(raw []byte) ([]byte, bool) {
	return filterArMembers(raw, 0)
}

func unfilterArMembers(buf []byte, startOff int, flags uint32) error {
	off := startOff
	for off+60 <= len(buf) {
		hdr := buf[off : off+60]
		sizeStr := strings.TrimSpace(string(hdr[48:58]))
		sz, err := strconv.ParseInt(sizeStr, 10, 64)
		if err != nil || sz < 0 || off+60+int(sz) > len(buf) {
			break
		}
		pay := buf[off+60 : off+60+int(sz)]
		if idx := findGoobjStart(pay); idx >= 0 {
			if err := unfilterGoobjInPlace(pay[idx:], flags); err != nil {
				return err
			}
		}
		off += 60 + int(sz)
		if sz%2 != 0 && off < len(buf) {
			off++
		}
	}
	return nil
}

func unfilterArchiveOrObj(buf []byte, flags uint32) error {
	if bytes.HasPrefix(buf, []byte("!<arch>\n")) {
		return unfilterArMembers(buf, 8, flags)
	}
	if idx := findGoobjStart(buf); idx >= 0 {
		return unfilterGoobjInPlace(buf[idx:], flags)
	}
	return nil
}

func unfilterArchiveTail(buf []byte, flags uint32) error {
	return unfilterArMembers(buf, 0, flags)
}

func findGoobjStart(b []byte) int {
	if bytes.HasPrefix(b, []byte(Magic)) {
		return 0
	}
	if bytes.HasPrefix(b, []byte("go object ")) {
		if idx := bytes.Index(b[:min(len(b), 4096)], []byte("\n!\n")); idx >= 0 {
			pos := idx + 3
			if pos+goobjHeaderSize <= len(b) && bytes.HasPrefix(b[pos:], []byte(Magic)) {
				return pos
			}
		}
	}
	return -1
}

func validateGoobjBlocks(g []byte) ([NBlk]int, bool) {
	var offs [NBlk]int
	if len(g) < goobjHeaderSize || string(g[:len(Magic)]) != Magic {
		return offs, false
	}
	baseOff := len(Magic) + 8 + 4
	prev := goobjHeaderSize
	for k := 0; k < NBlk; k++ {
		cur := int(binary.LittleEndian.Uint32(g[baseOff+4*k:]))
		if cur < prev || cur > len(g) {
			return offs, false
		}
		offs[k] = cur
		prev = cur
	}
	return offs, true
}

func blockDeltaFieldOffset(k int) int {
	switch k {
	case BlkSymdef, BlkHashed64def, BlkHasheddef, BlkNonpkgdef, BlkNonpkgref:
		return 4 // Sym.Name.Off
	case BlkReloc:
		return 0 // Reloc.Off
	case BlkRefName:
		return 12 // RefName.Name.Off
	default:
		return -1
	}
}

var packFilterScratchPool sync.Pool

func getFilterScratch() *[]byte {
	if p := packFilterScratchPool.Get(); p != nil {
		return p.(*[]byte)
	}
	var b []byte
	return &b
}

func putFilterScratch(p *[]byte) {
	if cap(*p) <= 2<<20 {
		packFilterScratchPool.Put(p)
	}
}

func filterGoobjInPlace(g []byte) bool {
	offs, ok := validateGoobjBlocks(g)
	if !ok {
		return false
	}
	scratch := getFilterScratch()
	defer putFilterScratch(scratch)
	for k := 0; k < NBlk-1; k++ {
		sec := g[offs[k]:offs[k+1]]
		if len(sec) == 0 {
			continue
		}
		if k == BlkRelocIdx || k == BlkAuxIdx || k == BlkDataIdx {
			deltaU32TransposeInPlace(sec, scratch)
		} else if st := goobjBlockStrides[k]; st > 1 {
			if foff := blockDeltaFieldOffset(k); foff >= 0 {
				transposeWithDeltaU32InPlace(sec, st, foff, scratch)
			} else {
				transposeInPlace(sec, st, scratch)
			}
		}
	}
	return true
}

func unfilterGoobjInPlace(g []byte, flags uint32) error {
	offs, ok := validateGoobjBlocks(g)
	if !ok {
		return errors.New("corrupt goobj header in pack")
	}
	scratch := getFilterScratch()
	defer putFilterScratch(scratch)
	useDelta := flags&PackFlagDeltaFields != 0
	for k := 0; k < NBlk-1; k++ {
		sec := g[offs[k]:offs[k+1]]
		if len(sec) == 0 {
			continue
		}
		if k == BlkRelocIdx || k == BlkAuxIdx || k == BlkDataIdx {
			undeltaU32TransposeInPlace(sec, scratch)
		} else if st := goobjBlockStrides[k]; st > 1 {
			if useDelta {
				if foff := blockDeltaFieldOffset(k); foff >= 0 {
					untransposeWithDeltaU32InPlace(sec, st, foff, scratch)
					continue
				}
			}
			untransposeInPlace(sec, st, scratch)
		}
	}
	return nil
}

func ensureScratch(scratch *[]byte, n int) []byte {
	if cap(*scratch) < n {
		*scratch = make([]byte, n)
	}
	return (*scratch)[:n]
}

func transposeInPlace(b []byte, stride int, scratch *[]byte) {
	n := len(b) / stride
	if n <= 1 {
		return
	}
	total := n * stride
	out := ensureScratch(scratch, total)
	_ = b[total-1]
	_ = out[total-1]
	for s := 0; s < stride; s++ {
		dst := out[s*n : (s+1)*n]
		_ = dst[n-1]
		idx := s
		for i := 0; i < n; i++ {
			dst[i] = b[idx]
			idx += stride
		}
	}
	copy(b, out)
}

func untransposeInPlace(b []byte, stride int, scratch *[]byte) {
	n := len(b) / stride
	if n <= 1 {
		return
	}
	total := n * stride
	out := ensureScratch(scratch, total)
	b = b[:total:total]
	_ = b[total-1]
	_ = out[total-1]
	tile := 256
	if stride > 64 {
		tile = 64
	}
	for i0 := 0; i0 < n; i0 += tile {
		i1 := i0 + tile
		if i1 > n {
			i1 = n
		}
		m := i1 - i0
		tileOut := out[i0*stride : i1*stride]
		_ = tileOut[len(tileOut)-1]
		for s := 0; s < stride; s++ {
			src := b[s*n+i0 : s*n+i1]
			_ = src[m-1]
			dst := s
			for j := 0; j < m; j++ {
				tileOut[dst] = src[j]
				dst += stride
			}
		}
	}
	copy(b, out)
}

func transposeWithDeltaU32InPlace(b []byte, stride, fieldOff int, scratch *[]byte) {
	n := len(b) / stride
	if n <= 1 {
		return
	}
	total := n * stride
	out := ensureScratch(scratch, total)
	_ = b[total-1]
	_ = out[total-1]
	for s := 0; s < stride; s++ {
		if s >= fieldOff && s < fieldOff+4 {
			continue
		}
		dst := out[s*n : (s+1)*n]
		_ = dst[n-1]
		idx := s
		for i := 0; i < n; i++ {
			dst[i] = b[idx]
			idx += stride
		}
	}
	var prev uint32
	p0 := out[fieldOff*n : (fieldOff+1)*n]
	p1 := out[(fieldOff+1)*n : (fieldOff+2)*n]
	p2 := out[(fieldOff+2)*n : (fieldOff+3)*n]
	p3 := out[(fieldOff+3)*n : (fieldOff+4)*n]
	_ = p0[n-1]
	_ = p1[n-1]
	_ = p2[n-1]
	_ = p3[n-1]
	for i, off := 0, fieldOff; i < n; i, off = i+1, off+stride {
		v := binary.LittleEndian.Uint32(b[off:])
		d := v - prev
		prev = v
		p0[i] = byte(d)
		p1[i] = byte(d >> 8)
		p2[i] = byte(d >> 16)
		p3[i] = byte(d >> 24)
	}
	copy(b, out)
}

func untransposeWithDeltaU32InPlace(b []byte, stride, fieldOff int, scratch *[]byte) {
	n := len(b) / stride
	if n <= 1 {
		return
	}
	total := n * stride
	out := ensureScratch(scratch, total)
	b = b[:total:total]
	_ = b[total-1]
	_ = out[total-1]
	if stride == 16 && fieldOff == 0 {
		p0 := b[0:n]
		p1 := b[n : 2*n]
		p2 := b[2*n : 3*n]
		p3 := b[3*n : 4*n]
		p4 := b[4*n : 5*n]
		p5 := b[5*n : 6*n]
		p6 := b[6*n : 7*n]
		p7 := b[7*n : 8*n]
		p8 := b[8*n : 9*n]
		p9 := b[9*n : 10*n]
		p10 := b[10*n : 11*n]
		p11 := b[11*n : 12*n]
		p12 := b[12*n : 13*n]
		p13 := b[13*n : 14*n]
		p14 := b[14*n : 15*n]
		p15 := b[15*n : 16*n]
		_ = p0[n-1]
		_ = p1[n-1]
		_ = p2[n-1]
		_ = p3[n-1]
		_ = p4[n-1]
		_ = p5[n-1]
		_ = p6[n-1]
		_ = p7[n-1]
		_ = p8[n-1]
		_ = p9[n-1]
		_ = p10[n-1]
		_ = p11[n-1]
		_ = p12[n-1]
		_ = p13[n-1]
		_ = p14[n-1]
		_ = p15[n-1]
		var prev uint32
		for i, off := 0, 0; i < n; i, off = i+1, off+16 {
			d := uint32(p0[i]) | uint32(p1[i])<<8 | uint32(p2[i])<<16 | uint32(p3[i])<<24
			prev += d
			lo := uint64(prev) |
				uint64(p4[i])<<32 | uint64(p5[i])<<40 | uint64(p6[i])<<48 | uint64(p7[i])<<56
			hi := uint64(p8[i]) | uint64(p9[i])<<8 | uint64(p10[i])<<16 | uint64(p11[i])<<24 |
				uint64(p12[i])<<32 | uint64(p13[i])<<40 | uint64(p14[i])<<48 | uint64(p15[i])<<56
			dst := out[off : off+16 : off+16]
			binary.LittleEndian.PutUint64(dst[0:8], lo)
			binary.LittleEndian.PutUint64(dst[8:16], hi)
		}
		copy(b, out)
		return
	}
	p0 := b[fieldOff*n : (fieldOff+1)*n]
	p1 := b[(fieldOff+1)*n : (fieldOff+2)*n]
	p2 := b[(fieldOff+2)*n : (fieldOff+3)*n]
	p3 := b[(fieldOff+3)*n : (fieldOff+4)*n]
	_ = p0[n-1]
	_ = p1[n-1]
	_ = p2[n-1]
	_ = p3[n-1]
	tile := 256
	if stride > 64 {
		tile = 64
	}
	var prev uint32
	for i0 := 0; i0 < n; i0 += tile {
		i1 := i0 + tile
		if i1 > n {
			i1 = n
		}
		m := i1 - i0
		tileOut := out[i0*stride : i1*stride]
		_ = tileOut[len(tileOut)-1]
		for s := 0; s < fieldOff; s++ {
			src := b[s*n+i0 : s*n+i1]
			_ = src[m-1]
			dst := s
			for j := 0; j < m; j++ {
				tileOut[dst] = src[j]
				dst += stride
			}
		}
		q0 := p0[i0:i1]
		q1 := p1[i0:i1]
		q2 := p2[i0:i1]
		q3 := p3[i0:i1]
		_ = q0[m-1]
		_ = q1[m-1]
		_ = q2[m-1]
		_ = q3[m-1]
		dst := fieldOff
		for j := 0; j < m; j++ {
			d := uint32(q0[j]) | uint32(q1[j])<<8 | uint32(q2[j])<<16 | uint32(q3[j])<<24
			prev += d
			binary.LittleEndian.PutUint32(tileOut[dst:], prev)
			dst += stride
		}
		for s := fieldOff + 4; s < stride; s++ {
			src := b[s*n+i0 : s*n+i1]
			_ = src[m-1]
			dst := s
			for j := 0; j < m; j++ {
				tileOut[dst] = src[j]
				dst += stride
			}
		}
	}
	copy(b, out)
}

func deltaU32TransposeInPlace(b []byte, scratch *[]byte) {
	n := len(b) / 4
	if n <= 1 {
		return
	}
	out := ensureScratch(scratch, n*4)
	_ = b[n*4-1]
	p0 := out[0:n]
	p1 := out[n : 2*n]
	p2 := out[2*n : 3*n]
	p3 := out[3*n : 4*n]
	_ = p0[n-1]
	_ = p1[n-1]
	_ = p2[n-1]
	_ = p3[n-1]
	var prev uint32
	for i, off := 0, 0; i < n; i, off = i+1, off+4 {
		v := binary.LittleEndian.Uint32(b[off:])
		d := v - prev
		prev = v
		p0[i] = byte(d)
		p1[i] = byte(d >> 8)
		p2[i] = byte(d >> 16)
		p3[i] = byte(d >> 24)
	}
	copy(b, out)
}

func undeltaU32TransposeInPlace(b []byte, scratch *[]byte) {
	n := len(b) / 4
	if n <= 1 {
		return
	}
	out := ensureScratch(scratch, n*4)
	_ = out[n*4-1]
	p0 := b[0:n]
	p1 := b[n : 2*n]
	p2 := b[2*n : 3*n]
	p3 := b[3*n : 4*n]
	_ = p0[n-1]
	_ = p1[n-1]
	_ = p2[n-1]
	_ = p3[n-1]
	var prev uint32
	for i, off := 0, 0; i < n; i, off = i+1, off+4 {
		d := uint32(p0[i]) | uint32(p1[i])<<8 | uint32(p2[i])<<16 | uint32(p3[i])<<24
		prev += d
		binary.LittleEndian.PutUint32(out[off:], prev)
	}
	copy(b, out)
}
