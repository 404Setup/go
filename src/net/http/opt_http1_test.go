// Copyright 2026 The Go Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package http

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"io"
	"net"
	"net/url"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestParseSimpleHTTPURLParity(t *testing.T) {
	urls := []string{
		"http://example.com",
		"https://example.com",
		"http://example.com/",
		"http://127.0.0.1:8080/api/v1/items",
		"https://sub.domain-1.example.org:8443/path/to/res?a=1&b=two",
		"http://example.com/path?",
		"http://example.com?q=1",
		"http://example.com:/path",
		"http://example.com:80",
		"http://example.com:abc/path",
		"http://example.com:80:90/path",
		"http://user:pass@example.com/path",
		"http://[::1]:8080/path",
		"http://[fe80::1%25eth0]:8080/path",
		"http://example.com/a%20b?x=1%262",
		"http://example.com/path#frag",
		"http://example.com/a;b",
		"http://example.com/a!b",
		"http://example.com/a(1)",
		"http://example.com/a[1]",
		`http://example.com/a"b?x=1`,
		"http://example.com/a\\b",
		"http://example.com/a b",
		"HTTP://EXAMPLE.COM/Path",
		"http://",
		"http:///onlypath",
		"ftp://example.com/file",
		"/relative/path?x=1",
		"",
	}

	for _, raw := range urls {
		wantURL, wantErr := url.Parse(raw)
		if wantErr == nil {
			wantURL.Host = strings.TrimSuffix(wantURL.Host, ":")
		}

		req, gotErr := NewRequestWithContext(context.Background(), "GET", raw, nil)
		if (gotErr != nil) != (wantErr != nil) {
			t.Fatalf("NewRequest(%q) err=%v, wantErr=%v", raw, gotErr, wantErr)
		}
		if gotErr != nil {
			continue
		}
		if !reflect.DeepEqual(req.URL, wantURL) {
			t.Fatalf("NewRequest(%q).URL = %#v, want %#v", raw, req.URL, wantURL)
		}
		if req.Host != wantURL.Host {
			t.Fatalf("NewRequest(%q).Host = %q, want %q", raw, req.Host, wantURL.Host)
		}
		if req.Header == nil {
			t.Fatalf("NewRequest(%q).Header is nil", raw)
		}
	}
}

func TestCanonicalHostPortEdgeCases(t *testing.T) {
	tests := []string{
		"http://example.com",
		"https://example.com",
		"http://example.com:8080",
		"http://[::1]:8080",
		"http://[::1]]:8080",
		"http://[a[b]:c]:8080",
		"http://[notipv6]:8080",
		"http://[fe80::1%25eth0]:8080",
		"http://example.com:",
		"http://example.com:abc",
		"http://[::1]",
		"https://EXAMPLE.COM:8443",
		"http://münchen.de:8080",
	}

	for _, raw := range tests {
		u, err := url.Parse(raw)
		if err != nil {
			u = &url.URL{Scheme: "http", Host: strings.TrimPrefix(raw, "http://")}
		}
		port := u.Port()
		if port == "" {
			port = schemePort(u.Scheme)
		}
		wantJoined := net.JoinHostPort(idnaASCIIFromURL(u), port)
		wantHost, wantPort := wantJoined, ""
		if colon := strings.LastIndexByte(wantJoined, ':'); colon >= 0 {
			wantHost, wantPort = wantJoined[:colon], wantJoined[colon+1:]
		}

		gotHost, gotPort, _ := canonicalHostPort(u)
		gotAddr := canonicalAddr(u)
		if gotHost != wantHost || gotPort != wantPort || gotAddr != wantJoined {
			t.Fatalf("canonicalHostPort(%q) = (%q, %q, addr=%q), want (%q, %q, addr=%q)",
				raw, gotHost, gotPort, gotAddr, wantHost, wantPort, wantJoined)
		}
	}
}

func TestReadResponseBodyCoallocModes(t *testing.T) {
	cases := []struct {
		name       string
		method     string
		raw        string
		wantStatus int
		wantBody   string
		wantCL     int64
		wantNoBody bool
	}{
		{
			name:       "content_length_positive",
			method:     "GET",
			raw:        "HTTP/1.1 200 OK\r\nContent-Length: 11\r\nContent-Type: text/plain\r\n\r\nhello world",
			wantStatus: 200,
			wantBody:   "hello world",
			wantCL:     11,
		},
		{
			name:       "content_length_zero",
			method:     "GET",
			raw:        "HTTP/1.1 200 OK\r\nContent-Length: 0\r\n\r\n",
			wantStatus: 200,
			wantBody:   "",
			wantCL:     0,
			wantNoBody: true,
		},
		{
			name:       "chunked_with_trailer",
			method:     "GET",
			raw:        "HTTP/1.1 200 OK\r\nTransfer-Encoding: chunked\r\nTrailer: X-Checksum\r\n\r\n5\r\nhello\r\n0\r\nX-Checksum: ok\r\n\r\n",
			wantStatus: 200,
			wantBody:   "hello",
			wantCL:     -1,
		},
		{
			name:       "http10_close_delimited",
			method:     "GET",
			raw:        "HTTP/1.0 200 OK\r\n\r\nlegacy-body",
			wantStatus: 200,
			wantBody:   "legacy-body",
			wantCL:     -1,
		},
		{
			name:       "head_with_content_length",
			method:     "HEAD",
			raw:        "HTTP/1.1 200 OK\r\nContent-Length: 42\r\n\r\n",
			wantStatus: 200,
			wantBody:   "",
			wantCL:     42,
			wantNoBody: true,
		},
		{
			name:       "no_content_204",
			method:     "GET",
			raw:        "HTTP/1.1 204 No Content\r\n\r\n",
			wantStatus: 204,
			wantBody:   "",
			wantCL:     0,
			wantNoBody: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req, _ := NewRequest(tc.method, "http://example.com/", nil)
			resp, err := ReadResponse(bufio.NewReader(strings.NewReader(tc.raw)), req)
			if err != nil {
				t.Fatalf("ReadResponse: %v", err)
			}
			if resp.StatusCode != tc.wantStatus {
				t.Fatalf("StatusCode = %d, want %d", resp.StatusCode, tc.wantStatus)
			}
			if resp.ContentLength != tc.wantCL {
				t.Fatalf("ContentLength = %d, want %d", resp.ContentLength, tc.wantCL)
			}
			if tc.wantNoBody && resp.Body != NoBody {
				t.Fatalf("expected NoBody, got %T", resp.Body)
			}
			gotBytes, err := io.ReadAll(resp.Body)
			if err != nil {
				t.Fatalf("ReadAll: %v", err)
			}
			if string(gotBytes) != tc.wantBody {
				t.Fatalf("Body = %q, want %q", gotBytes, tc.wantBody)
			}
			if err := resp.Body.Close(); err != nil {
				t.Fatalf("Close: %v", err)
			}
		})
	}
}

func TestNewRequestAndReadResponseConcurrent(t *testing.T) {
	const raw = "HTTP/1.1 200 OK\r\nContent-Length: 5\r\nContent-Type: text/plain; charset=utf-8\r\n\r\nhello"
	var wg sync.WaitGroup
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range 200 {
				req, err := NewRequestWithContext(context.Background(), "GET", "https://example.com:8443/v1/test?x=1", nil)
				if err != nil {
					t.Errorf("NewRequestWithContext: %v", err)
					return
				}
				resp, err := ReadResponse(bufio.NewReader(strings.NewReader(raw)), req)
				if err != nil {
					t.Errorf("ReadResponse: %v", err)
					return
				}
				b, err := io.ReadAll(resp.Body)
				resp.Body.Close()
				if err != nil || string(b) != "hello" {
					t.Errorf("body = %q, err = %v", b, err)
					return
				}
			}
		}()
	}
	wg.Wait()
}

func BenchmarkNewRequestSimpleURL(b *testing.B) {
	ctx := context.Background()
	b.ReportAllocs()
	for b.Loop() {
		req, err := NewRequestWithContext(ctx, "GET", "http://127.0.0.1:8080/api/items?limit=20", nil)
		if err != nil {
			b.Fatal(err)
		}
		_ = req
	}
}

func BenchmarkReadResponseBodyCoalloc(b *testing.B) {
	raw := []byte("HTTP/1.1 200 OK\r\nDate: Thu, 26 Nov 2026 12:00:00 GMT\r\nContent-Type: text/plain; charset=utf-8\r\nContent-Length: 12\r\n\r\nHello world!")
	req, _ := NewRequest("GET", "http://example.com/", nil)
	var sr bytes.Reader
	br := bufio.NewReader(&sr)
	var sink [12]byte
	b.ReportAllocs()
	for b.Loop() {
		sr.Reset(raw)
		br.Reset(&sr)
		resp, err := ReadResponse(br, req)
		if err != nil {
			b.Fatal(err)
		}
		_, err = io.ReadFull(resp.Body, sink[:])
		if err != nil {
			b.Fatal(err)
		}
		resp.Body.Close()
	}
}

func TestPersistConnTreqReuseConcurrentAndCancel(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()

	srv := &Server{
		Handler: HandlerFunc(func(w ResponseWriter, r *Request) {
			switch r.URL.Path {
			case "/nobody":
				w.Header().Set("X-Id", r.Header.Get("X-Id"))
				w.WriteHeader(StatusNoContent)
			case "/slow":
				select {
				case <-r.Context().Done():
				case <-time.After(2 * time.Second):
				}
			default:
				w.Header().Set("Content-Type", "text/plain; charset=utf-8")
				_, _ = io.WriteString(w, r.URL.Path+":"+r.Header.Get("X-Id"))
			}
		}),
	}
	go srv.Serve(ln)
	defer srv.Close()

	tr := &Transport{
		MaxIdleConnsPerHost: 2,
		DisableKeepAlives:   false,
	}
	defer tr.CloseIdleConnections()
	client := &Client{Transport: tr}
	base := "http://" + ln.Addr().String()

	// Reuse keep-alive persistConn with no-body (204) and normal body responses sequentially.
	for i := range 20 {
		path := "/ok"
		if i%2 == 0 {
			path = "/nobody"
		}
		req, err := NewRequest("GET", base+path, nil)
		if err != nil {
			t.Fatal(err)
		}
		id := string(rune('a' + (i % 26)))
		req.Header.Set("X-Id", id)
		resp, err := client.Do(req)
		if err != nil {
			t.Fatalf("seq iter %d: %v", i, err)
		}
		b, err := io.ReadAll(resp.Body)
		resp.Body.Close()
		if err != nil {
			t.Fatalf("seq iter %d ReadAll: %v", i, err)
		}
		if path == "/nobody" {
			if got := resp.Header.Get("X-Id"); got != id {
				t.Fatalf("seq iter %d X-Id=%q, want %q", i, got, id)
			}
		} else if string(b) != "/ok:"+id {
			t.Fatalf("seq iter %d body=%q, want %q", i, b, "/ok:"+id)
		}
	}

	// Concurrent reuse including canceled Request.Cancel and context cancellation.
	var wg sync.WaitGroup
	for g := range 6 {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for i := range 20 {
				if id == 0 && i%5 == 0 {
					ctx, cancel := context.WithTimeout(context.Background(), 5*time.Millisecond)
					req, _ := NewRequestWithContext(ctx, "GET", base+"/slow", nil)
					resp, err := client.Do(req)
					cancel()
					if err == nil {
						resp.Body.Close()
					}
					continue
				}
				if id == 1 && i%5 == 0 {
					ch := make(chan struct{})
					req, _ := NewRequest("GET", base+"/slow", nil)
					req.Cancel = ch
					time.AfterFunc(5*time.Millisecond, func() { close(ch) })
					resp, err := client.Do(req)
					if err == nil {
						resp.Body.Close()
					}
					continue
				}
				path := "/ok"
				if (id+i)%2 == 0 {
					path = "/nobody"
				}
				resp, err := client.Get(base + path)
				if err != nil {
					t.Errorf("conc(%d,%d): %v", id, i, err)
					return
				}
				_, _ = io.Copy(io.Discard, resp.Body)
				resp.Body.Close()
			}
		}(g)
	}
	wg.Wait()
}

func TestSnapshotHeaderSinglePassAndOverflow(t *testing.T) {
	// Exercise empty, small inline cwStrBuf, and multi-stage overflow into cwSnapStrs.
	srv := &Server{}
	mkResp := func() (*response, *bytes.Buffer) {
		var out bytes.Buffer
		c := &conn{server: srv}
		w := &response{
			conn:          c,
			req:           &Request{Method: "GET", ProtoMajor: 1, ProtoMinor: 1},
			handlerHeader: make(Header),
			contentLength: -1,
		}
		w.cw.res = w
		c.bufw = bufio.NewWriter(&out)
		return w, &out
	}

	// 1. Empty header snapshot.
	w0, _ := mkResp()
	w0.snapshotHeader()
	if !w0.cw.hasSnap || len(w0.cw.snap) != 0 {
		t.Fatalf("empty snapshotHeader: hasSnap=%v len=%d", w0.cw.hasSnap, len(w0.cw.snap))
	}

	// 2. Overflow both cwSnapBuf (>16 keys) and cwStrBuf (>32 values), twice.
	w1, _ := mkResp()
	for i := range 24 {
		k := CanonicalHeaderKey("X-Test-" + string(rune('A'+i)))
		w1.handlerHeader[k] = []string{"v1", "v2", "v3"}
	}
	w1.snapshotHeader()
	if len(w1.cw.snap) != 24 {
		t.Fatalf("snap len = %d, want 24", len(w1.cw.snap))
	}
	// Mutating handlerHeader after snapshot must not corrupt snapshot.
	w1.handlerHeader.Set("X-Test-A", "mutated")
	for _, kv := range w1.cw.snap {
		if kv.key == "X-Test-A" && kv.values[0] != "v1" {
			t.Fatalf("snapshot aliased handlerHeader after mutation: %v", kv.values)
		}
		if len(kv.values) != 3 || kv.values[0] != "v1" || kv.values[1] != "v2" || kv.values[2] != "v3" {
			t.Fatalf("unexpected snap values for %s: %v", kv.key, kv.values)
		}
	}

	// Verify clearSnap clears references and reset does not leak across putResponse/re-use.
	w1.w = bufio.NewWriter(io.Discard)
	putResponse(w1)
	if w1.handlerHeader != nil || w1.cw.hasSnap {
		t.Fatalf("putResponse failed to reset response state")
	}
}

func TestIsCleanEscapedMuxPathParity(t *testing.T) {
	paths := []string{
		"/",
		"/a",
		"/a/",
		"/a/b/c",
		"/a/b.",
		"/a/b..",
		"//",
		"/a//b",
		"/.",
		"/..",
		"/a/.",
		"/a/..",
		"/a/./b",
		"/a/../b",
		"/a%20b",
		"/a b",
		"/a?b",
		"",
		"relative",
	}
	for _, p := range paths {
		u := &url.URL{Path: p}
		escaped := u.EscapedPath()
		cleaned := cleanPath(escaped)
		want := len(p) > 0 && p[0] == '/' && escaped == p && cleaned == p
		if got := isCleanEscapedMuxPath(p); got != want {
			t.Fatalf("isCleanEscapedMuxPath(%q) = %v, want %v (escaped=%q cleaned=%q)", p, got, want, escaped, cleaned)
		}
	}
}

func TestRoundTripDirectUnexpected101NotReused(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()

	var conns atomic.Int32
	done := make(chan struct{})
	defer close(done)
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			n := conns.Add(1)
			go func(c net.Conn, id int32) {
				defer c.Close()
				br := bufio.NewReader(c)
				for {
					line, err := br.ReadString('\n')
					if err != nil {
						return
					}
					if line == "\r\n" {
						break
					}
				}
				if id == 1 {
					_, _ = io.WriteString(c, "HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\n\r\n")
					<-done
					return
				}
				_, _ = io.WriteString(c, "HTTP/1.1 200 OK\r\nContent-Length: 2\r\n\r\nok")
			}(c, n)
		}
	}()

	tr := &Transport{}
	defer tr.CloseIdleConnections()
	c := &Client{Transport: tr, Timeout: 5 * time.Second}

	resp1, err := c.Get("http://" + ln.Addr().String() + "/first")
	if err != nil {
		t.Fatalf("first Get: %v", err)
	}
	resp1.Body.Close()
	if resp1.StatusCode != StatusSwitchingProtocols {
		t.Fatalf("first status = %d, want 101", resp1.StatusCode)
	}

	resp2, err := c.Get("http://" + ln.Addr().String() + "/second")
	if err != nil {
		t.Fatalf("second Get: %v", err)
	}
	body, err := io.ReadAll(resp2.Body)
	resp2.Body.Close()
	if err != nil || string(body) != "ok" {
		t.Fatalf("second Get body=%q err=%v", body, err)
	}
	if got := conns.Load(); got != 2 {
		t.Fatalf("accepted %d connections, want 2 (101 response must not keep connection alive)", got)
	}
}

func TestRoundTripDirectCancelAtEOFDoesNotPoisonIdleConn(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()

	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) {
				defer c.Close()
				br := bufio.NewReader(c)
				for {
					for {
						line, err := br.ReadString('\n')
						if err != nil {
							return
						}
						if line == "\r\n" {
							break
						}
					}
					if _, err := io.WriteString(c, "HTTP/1.1 200 OK\r\nContent-Length: 5\r\n\r\nhello"); err != nil {
						return
					}
				}
			}(c)
		}
	}()

	tr := &Transport{}
	defer tr.CloseIdleConnections()
	c := &Client{Transport: tr}
	urlStr := "http://" + ln.Addr().String() + "/item"

	for i := range 200 {
		ctx, cancel := context.WithCancel(context.Background())
		req, err := NewRequestWithContext(ctx, MethodGet, urlStr, nil)
		if err != nil {
			cancel()
			t.Fatal(err)
		}
		resp, err := c.Do(req)
		if err != nil {
			cancel()
			t.Fatalf("iter %d Do: %v", i, err)
		}
		go cancel()
		b, err := io.ReadAll(resp.Body)
		resp.Body.Close()
		if err == nil && string(b) != "hello" {
			t.Fatalf("iter %d body = %q, want hello", i, b)
		}
		// Immediately send a fresh request on the pool to ensure any late AfterFunc
		// from iter i never cancels a newly leased request on a reused conn.
		resp2, err := c.Get(urlStr)
		if err != nil {
			t.Fatalf("iter %d follow-up Get failed: %v", i, err)
		}
		b2, err := io.ReadAll(resp2.Body)
		resp2.Body.Close()
		if err != nil || string(b2) != "hello" {
			t.Fatalf("iter %d follow-up body=%q err=%v", i, b2, err)
		}
	}
}

func TestRoundTripDirectEarlyCloseOversizedFixedBody(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()

	var conns atomic.Int32
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			id := conns.Add(1)
			go func(c net.Conn, id int32) {
				defer c.Close()
				br := bufio.NewReader(c)
				for {
					line, err := br.ReadString('\n')
					if err != nil {
						return
					}
					if line == "\r\n" {
						break
					}
				}
				if id == 1 {
					const size = maxPostCloseReadBytes + 65536
					_, _ = fmt.Fprintf(c, "HTTP/1.1 200 OK\r\nContent-Length: %d\r\n\r\n", size)
					buf := bytes.Repeat([]byte("a"), 32*1024)
					for rem := size; rem > 0; {
						n := min(rem, len(buf))
						if _, err := c.Write(buf[:n]); err != nil {
							return
						}
						rem -= n
					}
					// Keep reading next request if client ever wrongly reused conn.
					_, _ = br.ReadByte()
					return
				}
				_, _ = io.WriteString(c, "HTTP/1.1 200 OK\r\nContent-Length: 2\r\n\r\nok")
			}(c, id)
		}
	}()

	tr := &Transport{}
	defer tr.CloseIdleConnections()
	c := &Client{Transport: tr, Timeout: 5 * time.Second}
	urlStr := "http://" + ln.Addr().String() + "/big"

	resp1, err := c.Get(urlStr)
	if err != nil {
		t.Fatalf("first Get: %v", err)
	}
	var head [16]byte
	if _, err := io.ReadFull(resp1.Body, head[:]); err != nil {
		t.Fatalf("ReadFull: %v", err)
	}
	resp1.Body.Close()

	resp2, err := c.Get(urlStr)
	if err != nil {
		t.Fatalf("second Get: %v", err)
	}
	b2, err := io.ReadAll(resp2.Body)
	resp2.Body.Close()
	if err != nil || string(b2) != "ok" {
		t.Fatalf("second Get body=%q err=%v", b2, err)
	}
	if got := conns.Load(); got != 2 {
		t.Fatalf("accepted %d connections, want 2 (oversized body early close must not reuse conn)", got)
	}
}
