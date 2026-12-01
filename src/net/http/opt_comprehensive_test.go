// Copyright 2026 The Go Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package http_test

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httptrace"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestComprehensiveHTTP1DirectKeepAliveReuseAndReset(t *testing.T) {
	var accepts atomic.Int32
	var reqNum atomic.Int32

	mux := http.NewServeMux()
	mux.HandleFunc("GET /empty", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	})
	mux.HandleFunc("GET /fixed", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("X-Req", fmt.Sprintf("%d", reqNum.Add(1)))
		_, _ = io.WriteString(w, `{"status":"ok"}`)
	})
	mux.HandleFunc("GET /chunked", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Trailer", "X-Digest")
		w.Header().Set("Content-Type", "text/plain")
		fl, _ := w.(http.Flusher)
		_, _ = io.WriteString(w, "part1-")
		if fl != nil {
			fl.Flush()
		}
		_, _ = io.WriteString(w, "part2")
		w.Header().Set("X-Digest", "abc123")
	})
	mux.HandleFunc("POST /echo", func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/octet-stream")
		_, _ = w.Write(body)
	})

	srv := &http.Server{
		Handler: mux,
		ConnState: func(_ net.Conn, st http.ConnState) {
			if st == http.StateNew {
				accepts.Add(1)
			}
		},
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close()
	go func() { _ = srv.Serve(ln) }()

	tr := &http.Transport{MaxIdleConnsPerHost: 1}
	defer tr.CloseIdleConnections()
	client := &http.Client{Transport: tr}
	baseURL := "http://" + ln.Addr().String()

	doReq := func(method, path, body string) (status int, gotBody string, trailer http.Header, reused bool) {
		t.Helper()
		var r atomic.Bool
		ctx := httptrace.WithClientTrace(context.Background(), &httptrace.ClientTrace{
			GotConn: func(info httptrace.GotConnInfo) { r.Store(info.Reused) },
		})
		var bodyReader io.Reader
		if body != "" {
			bodyReader = strings.NewReader(body)
		}
		req, err := http.NewRequestWithContext(ctx, method, baseURL+path, bodyReader)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer test-token-123")
		req.Header.Set("X-Trace-Id", "trace-xyz")
		res, err := client.Do(req)
		if err != nil {
			t.Fatalf("%s %s: %v", method, path, err)
		}
		all, err := io.ReadAll(res.Body)
		res.Body.Close()
		if err != nil {
			t.Fatalf("%s %s read: %v", method, path, err)
		}
		return res.StatusCode, string(all), res.Trailer, r.Load()
	}

	if st, b, _, r := doReq("GET", "/empty", ""); st != 204 || b != "" || r {
		t.Fatalf("req1 /empty = (%d, %q, reused=%v), want (204, \"\", false)", st, b, r)
	}
	// Give idle promotion / pool handoff a moment if async, though sequential roundTripDirect finishes inline.
	if st, b, _, r := doReq("GET", "/fixed", ""); st != 200 || b != `{"status":"ok"}` || !r {
		t.Fatalf("req2 /fixed = (%d, %q, reused=%v), want (200, json, true)", st, b, r)
	}
	if st, b, trHdr, r := doReq("GET", "/chunked", ""); st != 200 || b != "part1-part2" || trHdr.Get("X-Digest") != "abc123" || !r {
		t.Fatalf("req3 /chunked = (%d, %q, trailer=%q, reused=%v)", st, b, trHdr.Get("X-Digest"), r)
	}
	if st, b, _, r := doReq("HEAD", "/fixed", ""); st != 200 || b != "" || !r {
		t.Fatalf("req4 HEAD /fixed = (%d, %q, reused=%v)", st, b, r)
	}
	if st, b, _, r := doReq("POST", "/echo", "payload-999"); st != 200 || b != "payload-999" || !r {
		t.Fatalf("req5 POST /echo = (%d, %q, reused=%v)", st, b, r)
	}
	if st, b, _, r := doReq("GET", "/fixed", ""); st != 200 || b != `{"status":"ok"}` || !r {
		t.Fatalf("req6 /fixed after POST = (%d, %q, reused=%v)", st, b, r)
	}

	if got := accepts.Load(); got != 1 {
		t.Fatalf("accepts = %d, want 1", got)
	}
}

func TestComprehensiveHTTP1EarlyCloseDrainVsDiscard(t *testing.T) {
	var accepts atomic.Int32
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/small":
			w.Header().Set("Content-Length", "16")
			_, _ = io.WriteString(w, "01234567")
			if fl, ok := w.(http.Flusher); ok {
				fl.Flush()
			}
			time.Sleep(5 * time.Millisecond)
			_, _ = io.WriteString(w, "89abcdef")
		case "/large":
			w.Header().Set("Content-Length", "524288")
			buf := bytes.Repeat([]byte("A"), 64<<10)
			for i := 0; i < 8; i++ {
				if _, err := w.Write(buf); err != nil {
					return
				}
			}
		case "/ok":
			_, _ = io.WriteString(w, "ok")
		}
	}))
	srv.Config.ConnState = func(_ net.Conn, st http.ConnState) {
		if st == http.StateNew {
			accepts.Add(1)
		}
	}
	srv.Start()
	defer srv.Close()

	tr := &http.Transport{MaxIdleConnsPerHost: 1}
	defer tr.CloseIdleConnections()
	client := &http.Client{Transport: tr}

	// 1. Small unread body: closing early should drain asynchronously and allow conn reuse.
	res1, err := client.Get(srv.URL + "/small")
	if err != nil {
		t.Fatal(err)
	}
	var head [4]byte
	if _, err := io.ReadFull(res1.Body, head[:]); err != nil {
		t.Fatal(err)
	}
	res1.Body.Close()

	// Wait briefly for the 5ms trickle drain to finish and return conn to pool.
	deadline := time.Now().Add(2 * time.Second)
	var reused atomic.Bool
	for time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
		ctx := httptrace.WithClientTrace(context.Background(), &httptrace.ClientTrace{
			GotConn: func(info httptrace.GotConnInfo) { reused.Store(info.Reused) },
		})
		req, _ := http.NewRequestWithContext(ctx, http.MethodGet, srv.URL+"/ok", nil)
		res2, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = io.Copy(io.Discard, res2.Body)
		res2.Body.Close()
		if reused.Load() {
			break
		}
	}
	if !reused.Load() {
		t.Fatalf("expected small drained connection to be reused")
	}

	// 2. Large unread body (> 256 KiB): closing early must discard connection without hanging.
	beforeAccepts := accepts.Load()
	res3, err := client.Get(srv.URL + "/large")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := io.ReadFull(res3.Body, head[:]); err != nil {
		t.Fatal(err)
	}
	res3.Body.Close()

	reused.Store(true)
	ctx := httptrace.WithClientTrace(context.Background(), &httptrace.ClientTrace{
		GotConn: func(info httptrace.GotConnInfo) { reused.Store(info.Reused) },
	})
	req4, _ := http.NewRequestWithContext(ctx, http.MethodGet, srv.URL+"/ok", nil)
	res4, err := client.Do(req4)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.Copy(io.Discard, res4.Body)
	res4.Body.Close()
	if reused.Load() || accepts.Load() <= beforeAccepts {
		t.Fatalf("expected large unread body connection to be discarded (reused=%v, accepts=%d->%d)",
			reused.Load(), beforeAccepts, accepts.Load())
	}
}

func TestComprehensiveHTTP1CancelAndUpgrade101(t *testing.T) {
	// 1. Context cancel while blocked waiting for headers on direct path.
	release := make(chan struct{})
	defer close(release)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/slow":
			select {
			case <-release:
			case <-r.Context().Done():
			}
		case "/upgrade":
			c, _, err := w.(http.Hijacker).Hijack()
			if err != nil {
				return
			}
			defer c.Close()
			_, _ = io.WriteString(c, "HTTP/1.1 101 Switching Protocols\r\nConnection: Upgrade\r\nUpgrade: echo\r\n\r\n")
			sc := bufio.NewScanner(c)
			for sc.Scan() {
				_, _ = fmt.Fprintf(c, "echo:%s\n", sc.Text())
			}
			_ = sc.Err()
		}
	}))
	defer srv.Close()

	client := srv.Client()
	ctx, cancel := context.WithTimeout(context.Background(), 40*time.Millisecond)
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, srv.URL+"/slow", nil)
	if _, err := client.Do(req); err == nil {
		t.Fatal("expected context deadline exceeded error")
	}

	// 2. 101 Switching Protocols bidirectional stream.
	upReq, _ := http.NewRequest(http.MethodGet, srv.URL+"/upgrade", nil)
	upReq.Header.Set("Connection", "Upgrade")
	upReq.Header.Set("Upgrade", "echo")
	res, err := client.Do(upReq)
	if err != nil {
		t.Fatalf("upgrade Do: %v", err)
	}
	if res.StatusCode != http.StatusSwitchingProtocols {
		t.Fatalf("status = %d, want 101", res.StatusCode)
	}
	rwc, ok := res.Body.(io.ReadWriteCloser)
	if !ok {
		res.Body.Close()
		t.Fatalf("expected io.ReadWriteCloser body for 101, got %T", res.Body)
	}
	defer rwc.Close()
	if _, err := io.WriteString(rwc, "ping-hello\n"); err != nil {
		t.Fatal(err)
	}
	line, err := bufio.NewReader(rwc).ReadString('\n')
	if err != nil || line != "echo:ping-hello\n" {
		t.Fatalf("upgraded stream = (%q, %v), want %q", line, err, "echo:ping-hello\n")
	}
}

func TestComprehensiveHTTP2MultiplexCancelAndTrailers(t *testing.T) {
	http.CondSkipHTTP2(t)
	mux := http.NewServeMux()
	mux.HandleFunc("GET /items/{id}", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/plain")
		w.Header().Set("Trailer", "X-Item")
		w.WriteHeader(http.StatusOK)
		_, _ = fmt.Fprintf(w, "item=%s", r.PathValue("id"))
		w.Header().Set("X-Item", r.PathValue("id"))
	})
	mux.HandleFunc("POST /echo", func(w http.ResponseWriter, r *http.Request) {
		data, _ := io.ReadAll(r.Body)
		w.Header().Set("Content-Type", "application/octet-stream")
		_, _ = w.Write(data)
	})
	mux.HandleFunc("GET /hang", func(w http.ResponseWriter, r *http.Request) {
		<-r.Context().Done()
	})

	ts := httptest.NewUnstartedServer(mux)
	ts.EnableHTTP2 = true
	ts.StartTLS()
	defer ts.Close()

	client := ts.Client()

	// Concurrent multiplexed requests over shared HTTP/2 connection.
	var wg sync.WaitGroup
	const workers = 12
	errs := make(chan error, workers*5)
	for g := 0; g < workers; g++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for i := 0; i < 5; i++ {
				if i%2 == 0 {
					res, err := client.Get(fmt.Sprintf("%s/items/%d-%d", ts.URL, id, i))
					if err != nil {
						errs <- err
						return
					}
					b, rerr := io.ReadAll(res.Body)
					res.Body.Close()
					if rerr != nil {
						errs <- rerr
						return
					}
					want := fmt.Sprintf("item=%d-%d", id, i)
					if string(b) != want {
						errs <- fmt.Errorf("body = %q, want %q", b, want)
						return
					}
					if res.Trailer.Get("X-Item") != fmt.Sprintf("%d-%d", id, i) {
						errs <- fmt.Errorf("trailer = %q, want %d-%d", res.Trailer.Get("X-Item"), id, i)
						return
					}
				} else {
					payload := fmt.Sprintf("post-body-%d-%d", id, i)
					res, err := client.Post(ts.URL+"/echo", "application/octet-stream", strings.NewReader(payload))
					if err != nil {
						errs <- err
						return
					}
					b, rerr := io.ReadAll(res.Body)
					res.Body.Close()
					if rerr != nil || string(b) != payload {
						errs <- fmt.Errorf("post = (%q, %v), want %q", b, rerr, payload)
						return
					}
				}
			}
		}(g)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}

	// Cancel one stream mid-flight and verify connection remains healthy afterward.
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	hangReq, _ := http.NewRequestWithContext(ctx, http.MethodGet, ts.URL+"/hang", nil)
	if _, err := client.Do(hangReq); err == nil {
		t.Fatal("expected /hang timeout error")
	}
	res, err := client.Get(ts.URL + "/items/after-cancel")
	if err != nil {
		t.Fatalf("post-cancel GET failed: %v", err)
	}
	b, _ := io.ReadAll(res.Body)
	res.Body.Close()
	if string(b) != "item=after-cancel" {
		t.Fatalf("post-cancel body = %q, want item=after-cancel", b)
	}
}

func TestComprehensiveServeMuxRoutingAndCloning(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /health", func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, "healthy")
	})
	mux.HandleFunc("GET /orgs/{org}/users/{user}/items/{item}", func(w http.ResponseWriter, r *http.Request) {
		r2 := r.Clone(r.Context())
		r2.SetPathValue("item", "mutated")
		if r.PathValue("item") == "mutated" {
			http.Error(w, "clone aliased matches", http.StatusInternalServerError)
			return
		}
		_, _ = fmt.Fprintf(w, "%s/%s/%s:%s", r.PathValue("org"), r.PathValue("user"), r.PathValue("item"), r2.PathValue("item"))
	})
	mux.HandleFunc("GET /files/{path...}", func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, "file="+r.PathValue("path"))
	})

	// Warm snapshot (>= 4 reads).
	for i := 0; i < 6; i++ {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, "/health", nil)
		mux.ServeHTTP(rec, req)
		if rec.Code != 200 || rec.Body.String() != "healthy" {
			t.Fatalf("warmup %d: %d %q", i, rec.Code, rec.Body.String())
		}
	}

	// Concurrent verification of static, 3-param + Clone isolation, multi-wildcard, HEAD fallback, and 405.
	var wg sync.WaitGroup
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for i := 0; i < 20; i++ {
				rec := httptest.NewRecorder()
				req := httptest.NewRequest(http.MethodGet, fmt.Sprintf("/orgs/o%d/users/u%d/items/it%d", id, i, id+i), nil)
				mux.ServeHTTP(rec, req)
				want := fmt.Sprintf("o%d/u%d/it%d:mutated", id, i, id+i)
				if rec.Code != 200 || rec.Body.String() != want {
					t.Errorf("param route = (%d, %q), want (200, %q)", rec.Code, rec.Body.String(), want)
				}

				recH := httptest.NewRecorder()
				reqH := httptest.NewRequest(http.MethodHead, "/health", nil)
				mux.ServeHTTP(recH, reqH)
				if recH.Code != 200 {
					t.Errorf("HEAD /health = %d, want 200", recH.Code)
				}

				recP := httptest.NewRecorder()
				reqP := httptest.NewRequest(http.MethodPost, "/health", nil)
				mux.ServeHTTP(recP, reqP)
				if recP.Code != http.StatusMethodNotAllowed || !strings.Contains(recP.Header().Get("Allow"), "GET") {
					t.Errorf("POST /health = (%d, Allow=%q), want 405 with GET", recP.Code, recP.Header().Get("Allow"))
				}

				recW := httptest.NewRecorder()
				reqW := httptest.NewRequest(http.MethodGet, "/files/a/b/c.txt", nil)
				mux.ServeHTTP(recW, reqW)
				if recW.Code != 200 || recW.Body.String() != "file=a/b/c.txt" {
					t.Errorf("wildcard = (%d, %q), want file=a/b/c.txt", recW.Code, recW.Body.String())
				}
			}
		}(g)
	}
	wg.Wait()
}

func TestComprehensiveSecuritySmugglingAndValidation(t *testing.T) {
	var smuggled atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/smuggled" {
			smuggled.Store(true)
		}
		_, _ = io.ReadAll(r.Body)
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	addr := strings.TrimPrefix(srv.URL, "http://")
	cases := []struct {
		name       string
		raw        string
		wantStatus int
	}{
		{
			name:       "conflicting_content_length",
			raw:        "POST / HTTP/1.1\r\nHost: example.com\r\nContent-Length: 5\r\nContent-Length: 10\r\n\r\n12345",
			wantStatus: http.StatusBadRequest,
		},
		{
			name:       "space_before_colon",
			raw:        "GET / HTTP/1.1\r\nHost: example.com\r\nX-Smuggle : evil\r\n\r\n",
			wantStatus: http.StatusBadRequest,
		},
		{
			name:       "duplicate_host",
			raw:        "GET / HTTP/1.1\r\nHost: a.com\r\nHost: b.com\r\n\r\n",
			wantStatus: http.StatusBadRequest,
		},
		{
			name:       "invalid_host_chars",
			raw:        "GET / HTTP/1.1\r\nHost: bad host\r\n\r\n",
			wantStatus: http.StatusBadRequest,
		},
		{
			name:       "bare_cr_in_value",
			raw:        "GET / HTTP/1.1\r\nHost: example.com\r\nX-Test: a\rb\r\n\r\n",
			wantStatus: http.StatusBadRequest,
		},
		{
			name:       "nul_in_header_value",
			raw:        "GET / HTTP/1.1\r\nHost: example.com\r\nX-Test: a\x00b\r\n\r\n",
			wantStatus: http.StatusBadRequest,
		},
		{
			name:       "invalid_transfer_encoding",
			raw:        "POST / HTTP/1.1\r\nHost: example.com\r\nTransfer-Encoding: gzip\r\n\r\n0\r\n\r\n",
			wantStatus: http.StatusNotImplemented,
		},
		{
			name:       "duplicate_chunked_transfer_encoding",
			raw:        "POST / HTTP/1.1\r\nHost: example.com\r\nTransfer-Encoding: chunked, chunked\r\n\r\n0\r\n\r\n",
			wantStatus: http.StatusNotImplemented,
		},
		{
			name:       "negative_content_length",
			raw:        "POST / HTTP/1.1\r\nHost: example.com\r\nContent-Length: -1\r\n\r\n",
			wantStatus: http.StatusBadRequest,
		},
		{
			name:       "bad_request_target_ctl",
			raw:        "GET /\x00bad HTTP/1.1\r\nHost: example.com\r\n\r\n",
			wantStatus: http.StatusBadRequest,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			conn, err := net.DialTimeout("tcp", addr, 2*time.Second)
			if err != nil {
				t.Fatal(err)
			}
			defer conn.Close()
			_ = conn.SetDeadline(time.Now().Add(2 * time.Second))
			if _, err := io.WriteString(conn, tc.raw); err != nil {
				t.Fatal(err)
			}
			br := bufio.NewReader(conn)
			resp, err := http.ReadResponse(br, nil)
			if err != nil {
				t.Fatalf("ReadResponse: %v", err)
			}
			resp.Body.Close()
			if resp.StatusCode != tc.wantStatus {
				t.Fatalf("%s: status = %d, want %d", tc.name, resp.StatusCode, tc.wantStatus)
			}
		})
	}
	// Verify TE: chunked takes precedence over CL and does not leak /smuggled inside body.
	t.Run("chunked_precedes_content_length", func(t *testing.T) {
		conn, err := net.DialTimeout("tcp", addr, 2*time.Second)
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close()
		_ = conn.SetDeadline(time.Now().Add(2 * time.Second))
		// Content-Length says 10, but chunked body is 20 bytes containing "GET /smuggled ..." as data!
		raw := "POST / HTTP/1.1\r\nHost: example.com\r\nContent-Length: 10\r\nTransfer-Encoding: chunked\r\n\r\n1d\r\nGET /smuggled HTTP/1.1\r\n\r\n\r\n0\r\n\r\n"
		if _, err := io.WriteString(conn, raw); err != nil {
			t.Fatal(err)
		}
		br := bufio.NewReader(conn)
		resp, err := http.ReadResponse(br, nil)
		if err != nil {
			t.Fatalf("ReadResponse: %v", err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("status = %d, want 200 OK", resp.StatusCode)
		}
	})
	if smuggled.Load() {
		t.Fatal("smuggled second request reached handler!")
	}
}

func BenchmarkComprehensiveHTTP1RealTCPJSONAPI(b *testing.B) {
	mux := http.NewServeMux()
	payload := []byte(`{"id":"42","name":"alice","role":"admin","active":true,"tags":["go","http","perf"],"balance":1024}`)
	mux.HandleFunc("GET /api/v1/users/{id}", func(w http.ResponseWriter, r *http.Request) {
		_ = r.PathValue("id")
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "no-store")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(payload)
	})
	ts := httptest.NewServer(mux)
	defer ts.Close()
	client := ts.Client()

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		req, err := http.NewRequest(http.MethodGet, ts.URL+"/api/v1/users/42", nil)
		if err != nil {
			b.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer tok_1234567890")
		req.Header.Set("Accept", "application/json")
		req.Header.Set("X-Request-Id", "req-998877")
		res, err := client.Do(req)
		if err != nil {
			b.Fatal(err)
		}
		if _, err := io.Copy(io.Discard, res.Body); err != nil {
			b.Fatal(err)
		}
		res.Body.Close()
	}
}

func BenchmarkComprehensiveHTTP2MultiplexedJSONAPI(b *testing.B) {
	http.CondSkipHTTP2(b)
	mux := http.NewServeMux()
	payload := []byte(`{"id":"42","name":"alice","role":"admin","active":true,"tags":["go","http","perf"],"balance":1024}`)
	mux.HandleFunc("GET /api/v1/users/{id}", func(w http.ResponseWriter, r *http.Request) {
		_ = r.PathValue("id")
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "no-store")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(payload)
	})
	ts := httptest.NewUnstartedServer(mux)
	ts.EnableHTTP2 = true
	ts.StartTLS()
	defer ts.Close()
	client := ts.Client()

	b.Run("Sequential", func(b *testing.B) {
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			req, err := http.NewRequest(http.MethodGet, ts.URL+"/api/v1/users/42", nil)
			if err != nil {
				b.Fatal(err)
			}
			req.Header.Set("Authorization", "Bearer tok_1234567890")
			req.Header.Set("Accept", "application/json")
			res, err := client.Do(req)
			if err != nil {
				b.Fatal(err)
			}
			_, _ = io.Copy(io.Discard, res.Body)
			res.Body.Close()
		}
	})

	b.Run("Parallel", func(b *testing.B) {
		b.ReportAllocs()
		b.SetParallelism(16)
		b.RunParallel(func(pb *testing.PB) {
			for pb.Next() {
				req, err := http.NewRequest(http.MethodGet, ts.URL+"/api/v1/users/42", nil)
				if err != nil {
					b.Fatal(err)
				}
				req.Header.Set("Authorization", "Bearer tok_1234567890")
				req.Header.Set("Accept", "application/json")
				res, err := client.Do(req)
				if err != nil {
					b.Fatal(err)
				}
				_, _ = io.Copy(io.Discard, res.Body)
				res.Body.Close()
			}
		})
	})
}

func BenchmarkComprehensiveServeMuxMixedTraffic(b *testing.B) {
	mux := http.NewServeMux()
	noop := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {})
	for _, pat := range []string{
		"GET /",
		"GET /healthz",
		"GET /readyz",
		"GET /metrics",
		"GET /api/v1/users",
		"POST /api/v1/users",
		"GET /api/v1/users/{id}",
		"PUT /api/v1/users/{id}",
		"DELETE /api/v1/users/{id}",
		"GET /api/v1/orgs/{org}/members/{member}",
		"GET /static/{path...}",
	} {
		mux.Handle(pat, noop)
	}
	reqs := []*http.Request{
		httptest.NewRequest(http.MethodGet, "/healthz", nil),
		httptest.NewRequest(http.MethodGet, "/api/v1/users", nil),
		httptest.NewRequest(http.MethodGet, "/api/v1/users/9876", nil),
		httptest.NewRequest(http.MethodGet, "/api/v1/orgs/acme/members/alice", nil),
		httptest.NewRequest(http.MethodGet, "/static/js/app.bundle.js", nil),
		httptest.NewRequest(http.MethodPost, "/api/v1/users", nil),
	}
	// Warm snapshot.
	for _, r := range reqs {
		mux.Handler(r)
	}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		r := reqs[i%len(reqs)]
		if h, _ := mux.Handler(r); h == nil {
			b.Fatal("nil handler")
		}
	}
}
