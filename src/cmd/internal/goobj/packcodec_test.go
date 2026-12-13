// Copyright 2026 The Go Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package goobj

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"os"
	"path/filepath"
	"testing"
)

func TestPackCodecRoundTripArchive(t *testing.T) {
	w, buf := NewBufferWriter()
	var h Header
	h.Magic = Magic
	h.Write(w)
	w.AddString("main.foo")
	for k := 0; k < NBlk; k++ {
		h.Offsets[k] = w.Offset()
		switch k {
		case BlkSymdef:
			for i := 0; i < 40; i++ {
				var s Sym
				s.SetName("main.foo", w)
				s.SetABI(1)
				s.SetType(1)
				s.SetSiz(uint32(i * 16))
				s.Write(w)
			}
		case BlkRelocIdx, BlkAuxIdx, BlkDataIdx:
			for i := 0; i < 41; i++ {
				w.Uint32(uint32(i * 3))
			}
		case BlkReloc:
			for i := 0; i < 120; i++ {
				var r Reloc
				r.Set(int32(i*4), 4, 1, int64(i), SymRef{PkgIdx: 1, SymIdx: uint32(i % 5)})
				r.Write(w)
			}
		}
	}
	h.Offsets[BlkEnd] = w.Offset()
	rawObj := buf.Bytes()
	h.Put(rawObj[:h.Size()])

	// Wrap inside an ar archive with __.PKGDEF and _go_.o
	var ar bytes.Buffer
	ar.WriteString("!<arch>\n")
	pkgdef := []byte("go object linux amd64 devel\nexports\n$$\n")
	if len(pkgdef)%2 != 0 {
		pkgdef = append(pkgdef, '\n')
	}
	ar.WriteString("__.PKGDEF       0           0     0     644     ")
	ar.WriteString(pad10(len(pkgdef)))
	ar.WriteString("`\n")
	ar.Write(pkgdef)

	objHdr := []byte("go object linux amd64 devel\nbuild id \"abc123\"\n\n!\n")
	goMember := append(objHdr, rawObj...)
	ar.WriteString("_go_.o          0           0     0     644     ")
	ar.WriteString(pad10(len(goMember)))
	ar.WriteString("`\n")
	ar.Write(goMember)
	if len(goMember)%2 != 0 {
		ar.WriteByte('\n')
	}

	orig := ar.Bytes()
	if len(orig) < packMinCompressSize {
		t.Fatalf("test archive too small: %d", len(orig))
	}

	enc, flags := PackEncode(orig)
	if flags&PackFlagLZ4 == 0 && flags&PackFlagArSplit == 0 && flags&(PackFlagFlate|PackFlagArchiveFilter) != (PackFlagFlate|PackFlagArchiveFilter) {
		t.Fatalf("expected LZ4, ArSplit, or flate+filter flags, got %#x", flags)
	}
	if len(enc) >= len(orig) {
		t.Fatalf("expected compressed len %d < orig %d", len(enc), len(orig))
	}

	dec, err := PackDecode(enc, uint32(len(orig)), flags)
	if err != nil {
		t.Fatalf("PackDecode: %v", err)
	}
	if !bytes.Equal(dec, orig) {
		t.Fatalf("round-trip mismatch (got %d bytes, want %d)", len(dec), len(orig))
	}

	// Verify ReadPackSpec, ReadPackObj, and ReadPackPrefix
	p := filepath.Join(t.TempDir(), "pack")
	fileData := append([]byte("HEADER64"), enc...)
	if err := os.WriteFile(p, fileData, 0o644); err != nil {
		t.Fatal(err)
	}
	specStr := FormatPackSpec(8, uint32(len(enc)), uint32(len(orig)), flags, p)
	spec, err := ParsePackSpec(specStr)
	if err != nil {
		t.Fatalf("ParsePackSpec: %v", err)
	}
	got, err := ReadPackSpec(spec)
	if err != nil || !bytes.Equal(got, orig) {
		t.Fatalf("ReadPackSpec mismatch: err=%v len=%d/%d", err, len(got), len(orig))
	}
	objGot, err := ReadPackObj(spec)
	if err != nil || !bytes.HasPrefix(objGot, []byte("!<arch>\n")) || !bytes.Contains(objGot, goMember) {
		t.Fatalf("ReadPackObj mismatch: err=%v len=%d", err, len(objGot))
	}
	pref, err := ReadPackPrefix(p, 8, uint32(len(enc)), uint32(len(orig)), flags, 128)
	if err != nil || !bytes.Equal(pref, orig[:128]) {
		t.Fatalf("ReadPackPrefix mismatch: err=%v", err)
	}
}

func pad10(n int) string {
	s := []byte("          ")
	b := []byte{}
	if n == 0 {
		b = []byte{'0'}
	} else {
		var tmp [20]byte
		i := len(tmp)
		for v := n; v > 0; v /= 10 {
			i--
			tmp[i] = byte('0' + v%10)
		}
		b = tmp[i:]
	}
	copy(s, b)
	return string(s)
}

func TestDeltaTransposeRoundTrip(t *testing.T) {
	orig := make([]byte, 4*17)
	for i := 0; i < 17; i++ {
		binary.LittleEndian.PutUint32(orig[i*4:], uint32(i*i))
	}
	buf := bytes.Clone(orig)
	var scratch []byte
	deltaU32TransposeInPlace(buf, &scratch)
	undeltaU32TransposeInPlace(buf, &scratch)
	if !bytes.Equal(buf, orig) {
		t.Fatal("deltaU32Transpose round-trip mismatch")
	}
}

func TestPackCodecLZRC(t *testing.T) {
	// Build a >= 32 KiB archive payload to exercise PackFlagLZRC
	var raw bytes.Buffer
	raw.WriteString("!<arch>\n")
	pkgdef := []byte("go object linux amd64 devel\nbuild id \"xyz789\"\nexports\n$$\n")
	raw.WriteString("__.PKGDEF       0           0     0     644     ")
	raw.WriteString(pad10(len(pkgdef)))
	raw.WriteString("`\n")
	raw.Write(pkgdef)
	if len(pkgdef)%2 != 0 {
		raw.WriteByte('\n')
	}

	w, buf := NewBufferWriter()
	var h Header
	h.Magic = Magic
	h.Write(w)
	w.AddString("pkg.Func")
	for k := 0; k < NBlk; k++ {
		h.Offsets[k] = w.Offset()
		switch k {
		case BlkSymdef:
			for i := 0; i < 3000; i++ {
				var s Sym
				s.SetName("pkg.Func", w)
				s.SetABI(1)
				s.SetType(1)
				s.SetSiz(uint32(i * 16))
				s.Write(w)
			}
		case BlkRelocIdx, BlkAuxIdx, BlkDataIdx:
			for i := 0; i < 3001; i++ {
				w.Uint32(uint32(i * 4))
			}
		case BlkReloc:
			for i := 0; i < 9000; i++ {
				var r Reloc
				r.Set(int32(i*4), 4, 1, int64(i%7), SymRef{PkgIdx: 1, SymIdx: uint32(i % 13)})
				r.Write(w)
			}
		}
	}
	h.Offsets[BlkEnd] = w.Offset()
	rawObj := buf.Bytes()
	h.Put(rawObj[:h.Size()])

	goMember := append([]byte("go object linux amd64 devel\n\n!\n"), rawObj...)
	raw.WriteString("_go_.o          0           0     0     644     ")
	raw.WriteString(pad10(len(goMember)))
	raw.WriteString("`\n")
	raw.Write(goMember)
	if len(goMember)%2 != 0 {
		raw.WriteByte('\n')
	}

	orig := raw.Bytes()
	if len(orig) < 64<<10 {
		t.Fatalf("expected >= 64KB bytes, got %d", len(orig))
	}

	// Default PackEncode for >= 64KB archive should use ArSplit or Flate+Dict
	fenc, fflags := PackEncode(orig)
	if fflags&PackFlagArSplit == 0 && fflags&(PackFlagFlate|PackFlagDict) != PackFlagFlate|PackFlagDict {
		t.Fatalf("expected PackFlagArSplit or PackFlagFlate|PackFlagDict set, got %#x", fflags)
	}
	fdec, err := PackDecode(fenc, uint32(len(orig)), fflags)
	if err != nil || !bytes.Equal(fdec, orig) {
		t.Fatalf("PackDecode Flate>=64KB failed: err=%v", err)
	}

	// Explicit LZRC round-trip & prefix decode check
	enc := lzCompress(orig)
	flags := PackFlagLZRC
	if len(enc) >= len(orig) {
		t.Fatalf("expected compressed len %d < orig %d", len(enc), len(orig))
	}

	dec, err := PackDecode(enc, uint32(len(orig)), flags)
	if err != nil {
		t.Fatalf("PackDecode LZRC: %v", err)
	}
	if !bytes.Equal(dec, orig) {
		t.Fatalf("LZRC round-trip mismatch: got %d want %d", len(dec), len(orig))
	}

	p := filepath.Join(t.TempDir(), "pack")
	if err := os.WriteFile(p, append([]byte("HDR"), enc...), 0o644); err != nil {
		t.Fatal(err)
	}
	pref, err := ReadPackPrefix(p, 3, uint32(len(enc)), uint32(len(orig)), flags, 128)
	if err != nil || !bytes.Equal(pref, orig[:128]) {
		t.Fatalf("ReadPackPrefix LZRC failed: err=%v", err)
	}

	// Corrupt payload should fail cleanly
	bad := bytes.Clone(enc[:min(len(enc), 4)])
	if _, err := PackDecode(bad, uint32(len(orig)), flags); err == nil {
		t.Fatal("expected error for truncated LZRC payload")
	}

	// Explicit BigLZ round-trip & prefix decode check
	if blz := bigLZCompress(orig); blz != nil {
		bdec, err := PackDecode(blz, uint32(len(orig)), PackFlagBigLZ)
		if err != nil || !bytes.Equal(bdec, orig) {
			t.Fatalf("BigLZ decode failed: err=%v", err)
		}
		bp := filepath.Join(t.TempDir(), "bpack")
		if err := os.WriteFile(bp, append([]byte("HDR"), blz...), 0o644); err != nil {
			t.Fatal(err)
		}
		bpref, err := ReadPackPrefix(bp, 3, uint32(len(blz)), uint32(len(orig)), PackFlagBigLZ, 128)
		if err != nil || !bytes.Equal(bpref, orig[:128]) {
			t.Fatalf("ReadPackPrefix BigLZ failed: err=%v", err)
		}
	}

	// Small payload (<=512B) should use PackFlagLZ4 with fast round-trip & prefix decode
	small := orig[:400]
	lenc, lflags := PackEncode(small)
	if lflags&PackFlagLZ4 == 0 {
		t.Fatalf("expected PackFlagLZ4 for 400B payload, got %#x", lflags)
	}
	if _, midFlags := PackEncode(orig[:16<<10]); midFlags&PackFlagLZ4 != 0 || (midFlags&PackFlagFlate == 0 && midFlags&PackFlagArSplit == 0) {
		t.Fatalf("expected flate or arsplit without PackFlagLZ4 for 16KB payload, got %#x", midFlags)
	}
	ldec, err := PackDecode(lenc, uint32(len(small)), lflags)
	if err != nil || !bytes.Equal(ldec, small) {
		t.Fatalf("PackDecode LZ4 failed: err=%v", err)
	}
	lp := filepath.Join(t.TempDir(), "lpack")
	if err := os.WriteFile(lp, append([]byte("HDR"), lenc...), 0o644); err != nil {
		t.Fatal(err)
	}
	lpref, err := ReadPackPrefix(lp, 3, uint32(len(lenc)), uint32(len(small)), lflags, 128)
	if err != nil || !bytes.Equal(lpref, small[:128]) {
		t.Fatalf("ReadPackPrefix LZ4 failed: err=%v", err)
	}

	// Large payload (>= 4 MiB after BigLZ) exercises PackFlagChunked parallel decode.
	var bigRaw bytes.Buffer
	var rng uint64 = 0x9e3779b97f4a7c15
	for i := 0; bigRaw.Len() < (4300 << 10); i++ {
		rng = rng*6364136223846793005 + 1442695040888963407
		fmt.Fprintf(&bigRaw, "sym=pkg.F_%016x_%04d type=func(int,string)error\n", rng, i%97)
	}
	big := bigRaw.Bytes()
	cenc, cflags := PackEncode(big)
	if cflags&(PackFlagFlate|PackFlagDict|PackFlagChunked) != (PackFlagFlate | PackFlagDict | PackFlagChunked) {
		t.Fatalf("expected PackFlagChunked for >=4MiB payload, got %#x", cflags)
	}
	cdec, err := PackDecode(cenc, uint32(len(big)), cflags)
	if err != nil || !bytes.Equal(cdec, big) {
		t.Fatalf("PackDecode chunked failed: err=%v len=%d/%d", err, len(cdec), len(big))
	}
	cp := filepath.Join(t.TempDir(), "cpack")
	if err := os.WriteFile(cp, append([]byte("HDR"), cenc...), 0o644); err != nil {
		t.Fatal(err)
	}
	cpref, err := ReadPackPrefix(cp, 3, uint32(len(cenc)), uint32(len(big)), cflags, 512)
	if err != nil || !bytes.Equal(cpref, big[:512]) {
		t.Fatalf("ReadPackPrefix chunked failed: err=%v", err)
	}
	plainBig := big[:128<<10]

	// Chunked corruption & bounds checks
	if _, err := PackDecode(cenc[:3], uint32(len(big)), cflags); err == nil {
		t.Fatal("expected error for truncated chunked header")
	}
	if _, err := PackDecode(cenc[:len(cenc)-1], uint32(len(big)), cflags); err == nil {
		t.Fatal("expected error for truncated chunked payload")
	}
	badCount := bytes.Clone(cenc)
	badCount[0], badCount[1], badCount[2], badCount[3] = 0xff, 0xff, 0, 0
	if _, err := PackDecode(badCount, uint32(len(big)), cflags); err == nil {
		t.Fatal("expected error for oversized chunk count")
	}

	// Huge repeated payload (> 1MB) exercises BigLZ + Chunked together
	huge := bytes.Repeat(plainBig[:128<<10], 10)
	henc, hflags := PackEncode(huge)
	if hflags&(PackFlagBigLZ|PackFlagChunked) != (PackFlagBigLZ|PackFlagChunked) {
		// Note: if BigLZ shrunk below 512KB, Chunked may be omitted, which is also valid; decode must still match.
		if hflags&PackFlagBigLZ == 0 {
			t.Fatalf("expected PackFlagBigLZ on repeated >1MB payload, got %#x", hflags)
		}
	}
	hdec, err := PackDecode(henc, uint32(len(huge)), hflags)
	if err != nil || !bytes.Equal(hdec, huge) {
		t.Fatalf("PackDecode BigLZ(+Chunked) failed: err=%v len=%d/%d", err, len(hdec), len(huge))
	}
	hp := filepath.Join(t.TempDir(), "hpack")
	if err := os.WriteFile(hp, append([]byte("HDR"), henc...), 0o644); err != nil {
		t.Fatal(err)
	}
	hpref, err := ReadPackPrefix(hp, 3, uint32(len(henc)), uint32(len(huge)), hflags, 512)
	if err != nil || !bytes.Equal(hpref, huge[:512]) {
		t.Fatalf("ReadPackPrefix BigLZ(+Chunked) failed: err=%v", err)
	}
}

func BenchmarkPackCodecs(b *testing.B) {
	w, buf := NewBufferWriter()
	var h Header
	h.Magic = Magic
	h.Write(w)
	for i := 0; i < 6000; i++ {
		w.AddString(fmt.Sprintf("pkg/sub%d.Type%d.Method%d", i%40, i%200, i))
	}
	var offs [NBlk]uint32
	for k := 0; k < NBlk; k++ {
		offs[k] = uint32(buf.Len())
		switch k {
		case BlkSymdef:
			for i := 0; i < 1200; i++ {
				var s Sym
				s.SetName(fmt.Sprintf("pkg/sub%d.Type%d.Method%d", i%40, i%200, i), w)
				s.SetABI(1)
				s.SetType(1)
				s.SetSiz(uint32(32 + (i % 128)))
				s.SetAlign(8)
				s.Write(w)
			}
		case BlkRelocIdx, BlkAuxIdx, BlkDataIdx:
			for i := 0; i < 1201; i++ {
				w.Uint32(uint32(i * 4))
			}
		case BlkReloc:
			for i := 0; i < 4800; i++ {
				var r Reloc
				r.SetOff(int32((i % 12) * 8))
				r.SetSiz(4)
				r.SetType(uint16(1 + (i % 6)))
				r.SetSym(SymRef{PkgIdx: uint32(1 + (i % 10)), SymIdx: uint32(i % 400)})
				r.Write(w)
			}
		case BlkData:
			for i := 0; i < 4096; i++ {
				w.Uint64(0x48895c2408ec8348 ^ uint64(i*1315423911))
			}
		}
	}
	raw := buf.Bytes()
	copy(raw[len(Magic)+8+4:], func() []byte {
		var tmp [4 * NBlk]byte
		for k := 0; k < NBlk; k++ {
			binary.LittleEndian.PutUint32(tmp[4*k:], offs[k])
		}
		return tmp[:]
	}())

	fenc, fflags := PackEncode(raw)
	lenc := lzCompress(raw)
	b.Logf("raw=%d packEncode(flags=%#x)=%d lzrc=%d", len(raw), fflags, len(fenc), len(lenc))

	b.Run("PackEncode", func(b *testing.B) {
		b.SetBytes(int64(len(raw)))
		for b.Loop() {
			PackEncode(raw)
		}
	})
	b.Run("PackDecode", func(b *testing.B) {
		b.SetBytes(int64(len(raw)))
		for b.Loop() {
			if _, err := PackDecode(fenc, uint32(len(raw)), fflags); err != nil {
				b.Fatal(err)
			}
		}
	})
	b.Run("LZRC_Decompress", func(b *testing.B) {
		b.SetBytes(int64(len(raw)))
		for b.Loop() {
			if _, err := PackDecode(lenc, uint32(len(raw)), PackFlagLZRC); err != nil {
				b.Fatal(err)
			}
		}
	})
}

func TestPackCodecArSplitPkgDefAndWithFile(t *testing.T) {
	// Build a realistic Go archive with a >8 KiB __.PKGDEF (triggers ArSplit + LZRC)
	// and a _go_.o with BlkSymdef + BlkReloc (triggers stride-16 delta+transpose fast path).
	var pkgdefBuf bytes.Buffer
	pkgdefBuf.WriteString("go object linux amd64 devel\nbuild id \"split-test-id\"\nexports\n$$\nB\n")
	for i := 0; i < 400; i++ {
		fmt.Fprintf(&pkgdefBuf, "func ExportedFunc%03d(a int, b string) (int, error) // type=pkg/sub%d.Type%d\n", i, i%13, i%29)
	}
	pkgdefBuf.WriteString("\n$$\n")
	pkgdef := pkgdefBuf.Bytes()

	w, objBuf := NewBufferWriter()
	var h Header
	h.Magic = Magic
	h.Write(w)
	w.AddString("example.com/p.Target")
	for k := 0; k < NBlk; k++ {
		h.Offsets[k] = w.Offset()
		switch k {
		case BlkSymdef:
			for i := 0; i < 128; i++ {
				var s Sym
				s.SetName("example.com/p.Target", w)
				s.SetABI(1)
				s.SetType(1)
				s.SetSiz(uint32(16 + i*4))
				s.Write(w)
			}
		case BlkRelocIdx, BlkAuxIdx, BlkDataIdx:
			for i := 0; i < 129; i++ {
				w.Uint32(uint32(i * 4))
			}
		case BlkReloc:
			for i := 0; i < 512; i++ {
				var r Reloc
				r.Set(int32(i*4), 4, uint16(1+i%7), int64(i*3), SymRef{PkgIdx: uint32(1 + i%5), SymIdx: uint32(i % 64)})
				r.Write(w)
			}
		case BlkData:
			for i := 0; i < 256; i++ {
				w.Uint64(0x90909090c3000000 ^ uint64(i*2654435761))
			}
		}
	}
	h.Offsets[BlkEnd] = w.Offset()
	rawObj := objBuf.Bytes()
	h.Put(rawObj[:h.Size()])

	var ar bytes.Buffer
	ar.WriteString("!<arch>\n")
	ar.WriteString("__.PKGDEF       0           0     0     644     ")
	ar.WriteString(pad10(len(pkgdef)))
	ar.WriteString("`\n")
	ar.Write(pkgdef)
	if len(pkgdef)%2 != 0 {
		ar.WriteByte('\n')
	}
	goMember := append([]byte("go object linux amd64 devel\nbuild id \"split-test-id\"\n\n!\n"), rawObj...)
	ar.WriteString("_go_.o          0           0     0     644     ")
	ar.WriteString(pad10(len(goMember)))
	ar.WriteString("`\n")
	ar.Write(goMember)
	if len(goMember)%2 != 0 {
		ar.WriteByte('\n')
	}
	orig := ar.Bytes()

	enc, flags := PackEncode(orig)
	if flags&PackFlagArSplit == 0 {
		t.Fatalf("expected PackFlagArSplit, got %#x", flags)
	}
	f0 := binary.LittleEndian.Uint32(enc[4:8])
	if f0&PackFlagLZRC == 0 {
		t.Fatalf("expected PackFlagLZRC on >=4KiB __.PKGDEF split part, got f0=%#x", f0)
	}

	dec, err := PackDecode(enc, uint32(len(orig)), flags)
	if err != nil || !bytes.Equal(dec, orig) {
		t.Fatalf("PackDecode ArSplit mismatch: err=%v len=%d/%d", err, len(dec), len(orig))
	}

	p := filepath.Join(t.TempDir(), "pack")
	if err := os.WriteFile(p, append([]byte("PACKHDR!"), enc...), 0o644); err != nil {
		t.Fatal(err)
	}
	spec := PackSpec{Off: 8, StoredSize: uint32(len(enc)), RawSize: uint32(len(orig)), Flags: flags, Path: p}

	// Verify ReadPackPkgDef extracts the exact __.PKGDEF prefix in a single pass.
	wantP0, _, ok := splitArchivePkgDef(orig)
	if !ok {
		t.Fatal("splitArchivePkgDef failed on valid archive")
	}
	gotPkgDef, err := ReadPackPkgDef(spec)
	if err != nil || !bytes.Equal(gotPkgDef, wantP0) {
		t.Fatalf("ReadPackPkgDef mismatch: err=%v len=%d/%d", err, len(gotPkgDef), len(wantP0))
	}

	// Verify concurrent ReadPackSpecWithFile and ReadPackObjWithFile on one shared *os.File.
	f, err := os.Open(p)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()

	errCh := make(chan error, 16)
	for g := 0; g < 8; g++ {
		go func() {
			full, err := ReadPackSpecWithFile(f, spec)
			if err != nil || !bytes.Equal(full, orig) {
				errCh <- fmt.Errorf("ReadPackSpecWithFile: err=%v len=%d/%d", err, len(full), len(orig))
				return
			}
			obj, err := ReadPackObjWithFile(f, spec)
			if err != nil || !bytes.HasPrefix(obj, []byte("!<arch>\n")) || !bytes.Contains(obj, goMember) {
				errCh <- fmt.Errorf("ReadPackObjWithFile: err=%v len=%d", err, len(obj))
				return
			}
			errCh <- nil
		}()
	}
	for g := 0; g < 8; g++ {
		if err := <-errCh; err != nil {
			t.Fatal(err)
		}
	}
}

func TestPackCodecAdversarialInputs(t *testing.T) {
	cases := []struct {
		name    string
		stored  []byte
		rawSize uint32
		flags   uint32
	}{
		{"rawSize_overflow", []byte("abc"), packMaxEntrySize + 1, 0},
		{"arsplit_truncated_hdr", []byte{1, 2, 3}, 100, PackFlagArSplit},
		{"arsplit_rawLen0_gt_rawSize", func() []byte {
			b := make([]byte, 20)
			binary.LittleEndian.PutUint32(b[0:4], 200)
			return b
		}(), 100, PackFlagArSplit},
		{"arsplit_compLen0_overflow", func() []byte {
			b := make([]byte, 20)
			binary.LittleEndian.PutUint32(b[0:4], 10)
			binary.LittleEndian.PutUint32(b[8:12], 999)
			return b
		}(), 100, PackFlagArSplit},
		{"arsplit_nested_flag", func() []byte {
			b := make([]byte, 24)
			binary.LittleEndian.PutUint32(b[0:4], 10)
			binary.LittleEndian.PutUint32(b[4:8], PackFlagArSplit)
			binary.LittleEndian.PutUint32(b[8:12], 4)
			return b
		}(), 20, PackFlagArSplit},
		{"flate_invalid_btype3", []byte{0x07, 0x00, 0x00, 0x00}, 16, PackFlagFlate},
		{"flate_truncated_stored", []byte{0x01, 0x05, 0x00, 0xfa, 0xff, 0x41}, 5, PackFlagFlate},
		{"flate_bad_stored_nlen", []byte{0x01, 0x05, 0x00, 0x00, 0x00, 1, 2, 3, 4, 5}, 5, PackFlagFlate},
		{"flate_bad_dynamic_hlit", []byte{0x05, 0xff, 0xff, 0xff, 0xff}, 16, PackFlagFlate},
		{"lz4_corrupt_empty", []byte{}, 64, PackFlagLZ4},
		{"lzrc_corrupt_empty", []byte{}, 64, PackFlagLZRC},
		{"biglz_corrupt_truncated", []byte{0x01, 0x02}, 64, PackFlagBigLZ},
		{"chunked_zero_chunks", []byte{0, 0, 0, 0}, 64, PackFlagFlate | PackFlagChunked},
		{"chunked_raw_overflow", func() []byte {
			b := make([]byte, 12)
			binary.LittleEndian.PutUint32(b[0:4], 1)
			binary.LittleEndian.PutUint32(b[4:8], 0)
			binary.LittleEndian.PutUint32(b[8:12], 64)
			return b
		}(), 64, PackFlagFlate | PackFlagChunked},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := PackDecode(tc.stored, tc.rawSize, tc.flags); err == nil {
				t.Fatalf("expected error for adversarial input %s, got nil", tc.name)
			}
		})
	}
}


