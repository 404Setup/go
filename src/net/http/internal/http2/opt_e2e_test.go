// Copyright 2026 The Go Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package http2_test

import (
	"compress/gzip"
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"
)

func newH2TestServer(t *testing.T, h http.Handler) (*httptest.Server, *http.Client) {
	t.Helper()
	ts := httptest.NewUnstartedServer(h)
	ts.EnableHTTP2 = true
	ts.StartTLS()
	t.Cleanup(ts.Close)
	return ts, ts.Client()
}

func TestHTTP2UndeclaredTrailersHandlerDone(t *testing.T) {
	ts, client := newH2TestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Normal", "ok")
		// Set an undeclared trailer using TrailerPrefix on a small response
		// that completes synchronously when the handler returns (handlerDone=true).
		w.Header().Set(http.TrailerPrefix+"X-Late", "trailer-val")
		io.WriteString(w, "short")
	}))

	resp, err := client.Get(ts.URL)
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if resp.ProtoMajor != 2 {
		t.Fatalf("Proto = %q, want HTTP/2", resp.Proto)
	}
	if got := resp.Header.Get("X-Normal"); got != "ok" {
		t.Errorf("X-Normal = %q, want ok", got)
	}
	if got := resp.Header.Get("X-Late"); got != "" {
		t.Errorf("undeclared trailer leaked into response Header: X-Late=%q", got)
	}
	if got := resp.Header.Get(http.TrailerPrefix + "X-Late"); got != "" {
		t.Errorf("TrailerPrefix key leaked into response Header: %q", got)
	}
	body, err := io.ReadAll(resp.Body)
	resp.Body.Close()
	if err != nil {
		t.Fatalf("ReadAll: %v", err)
	}
	if string(body) != "short" {
		t.Errorf("body = %q, want short", body)
	}
	if got := resp.Trailer.Get("X-Late"); got != "trailer-val" {
		t.Errorf("Trailer X-Late = %q, want trailer-val", got)
	}
}

func TestHTTP2LargeHeadersAsyncAndContinuation(t *testing.T) {
	cases := []struct {
		name      string
		numHdrs   int
		valLength int
	}{
		{"SmallSyncCoalesced", 4, 16},
		{"MediumOverflowBufferedWriter", 20, 300}, // > 4KB bufferedWriter, <= 16KB single HEADERS
		{"LargeContinuation", 40, 600},            // > 16KB requiring CONTINUATION frames
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			val := strings.Repeat("v", tc.valLength)
			ts, client := newH2TestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				for i := 0; i < tc.numHdrs; i++ {
					w.Header().Set(fmt.Sprintf("X-Hdr-%02d", i), fmt.Sprintf("%02d-%s", i, val))
				}
				io.WriteString(w, "payload-"+tc.name)
			}))

			resp, err := client.Get(ts.URL)
			if err != nil {
				t.Fatalf("Get: %v", err)
			}
			body, err := io.ReadAll(resp.Body)
			resp.Body.Close()
			if err != nil {
				t.Fatalf("ReadAll: %v", err)
			}
			if string(body) != "payload-"+tc.name {
				t.Fatalf("body = %q, want %q", body, "payload-"+tc.name)
			}
			for i := 0; i < tc.numHdrs; i++ {
				k := fmt.Sprintf("X-Hdr-%02d", i)
				want := fmt.Sprintf("%02d-%s", i, val)
				if got := resp.Header.Get(k); got != want {
					t.Fatalf("header %s mismatch (len %d vs %d)", k, len(got), len(want))
				}
			}
		})
	}
}

func TestHTTP2InlineEndStreamAndContextCancel(t *testing.T) {
	ts, client := newH2TestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/empty":
			w.WriteHeader(http.StatusNoContent)
		case "/small":
			io.WriteString(w, "hello")
		case "/echo":
			b, _ := io.ReadAll(r.Body)
			w.Write(b)
		}
	}))

	// Repeated requests on the same HTTP/2 connection with both non-cancelable
	// and cancelable contexts exercise frame reuse, inline endStream cleanup,
	// and stopCtxWatch ordering.
	for i := 0; i < 20; i++ {
		var ctx context.Context
		var cancel context.CancelFunc
		if i%2 == 0 {
			ctx = context.Background()
		} else {
			ctx, cancel = context.WithCancel(context.Background())
		}

		path := "/small"
		if i%3 == 0 {
			path = "/empty"
		}
		req, err := http.NewRequestWithContext(ctx, "GET", ts.URL+path, nil)
		if err != nil {
			t.Fatal(err)
		}
		resp, err := client.Do(req)
		if err != nil {
			t.Fatalf("iter %d (%s): %v", i, path, err)
		}
		b, err := io.ReadAll(resp.Body)
		resp.Body.Close()
		if cancel != nil {
			cancel()
		}
		if err != nil {
			t.Fatalf("iter %d ReadAll: %v", i, err)
		}
		if path == "/small" && string(b) != "hello" {
			t.Fatalf("iter %d body = %q, want hello", i, b)
		}
		if path == "/empty" && (resp.StatusCode != http.StatusNoContent || len(b) != 0) {
			t.Fatalf("iter %d status=%d body=%q", i, resp.StatusCode, b)
		}
	}

	// POST with body to exercise server pipeWithDataBuffer and client request body cleanup.
	for i := 0; i < 5; i++ {
		payload := strings.Repeat("data", 1024+i*100)
		resp, err := client.Post(ts.URL+"/echo", "text/plain", strings.NewReader(payload))
		if err != nil {
			t.Fatalf("POST %d: %v", i, err)
		}
		got, err := io.ReadAll(resp.Body)
		resp.Body.Close()
		if err != nil {
			t.Fatalf("POST %d ReadAll: %v", i, err)
		}
		if string(got) != payload {
			t.Fatalf("POST %d echo mismatch: len %d vs %d", i, len(got), len(payload))
		}
	}
}

func TestHTTP2AllInvalidTrailersTerminatesStream(t *testing.T) {
	ts, client := newH2TestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Declare only an invalid trailer header name (contains space) or empty value
		// so encodeHeaderBlock produces a 0-byte trailer header block with endStream=true.
		w.Header().Set("Trailer", "X-Bad")
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, "hello")
		// Set an invalid trailer value (contains newline) so encodeHeaders skips it.
		w.Header()["X-Bad"] = []string{"bad\r\nvalue"}
	}))

	resp, err := client.Get(ts.URL)
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("ReadAll: %v", err)
	}
	if string(body) != "hello" {
		t.Fatalf("body = %q, want hello", body)
	}
}

func TestHTTP2WriteEmptyEndStreamAsyncParkingBalance(t *testing.T) {
	ts, client := newH2TestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, "chunk")
		if f, ok := w.(http.Flusher); ok {
			f.Flush()
		}
		// Returning immediately after Flush triggers writeEmptyEndStreamAsync.
	}))

	// Repeated requests with Flush exercise sc.beginServeSend/writeEmptyEndStreamAsync
	// and ensure clean connection parkState shutdown on ts.Close.
	var wg sync.WaitGroup
	for g := range 4 {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for i := range 25 {
				resp, err := client.Get(fmt.Sprintf("%s/flush/%d/%d", ts.URL, id, i))
				if err != nil {
					t.Errorf("Get(%d,%d): %v", id, i, err)
					return
				}
				b, err := io.ReadAll(resp.Body)
				resp.Body.Close()
				if err != nil || string(b) != "chunk" {
					t.Errorf("Get(%d,%d) body=%q err=%v", id, i, b, err)
					return
				}
			}
		}(g)
	}
	wg.Wait()
}

func TestHTTP2ServerRequestURLCoallocAndResponseHeaders(t *testing.T) {
	var mu sync.Mutex
	var savedURLs []*url.URL
	ts, client := newH2TestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		savedURLs = append(savedURLs, r.URL)
		mu.Unlock()

		w.Header().Add("Content-Length", "invalid-cl")
		w.Header().Set("Content-Encoding", "gzip")
		w.Header().Set("X-Query", r.URL.RawQuery)
		gz := gzip.NewWriter(w)
		_, _ = io.WriteString(gz, "path="+r.URL.Path+"&q="+r.URL.RawQuery)
		_ = gz.Close()
	}))

	paths := []string{"/alpha?a=1", "/beta/two?b=2&c=3", "/gamma"}
	for _, p := range paths {
		resp, err := client.Get(ts.URL + p)
		if err != nil {
			t.Fatalf("Get(%q): %v", p, err)
		}
		b, err := io.ReadAll(resp.Body)
		resp.Body.Close()
		if err != nil {
			t.Fatalf("ReadAll(%q): %v", p, err)
		}
		if !resp.Uncompressed {
			t.Fatalf("Get(%q) expected Uncompressed=true", p)
		}
		if got := resp.Header.Get("Content-Encoding"); got != "" {
			t.Fatalf("Get(%q) expected Content-Encoding stripped, got %q", p, got)
		}
		u, _ := url.Parse(p)
		want := "path=" + u.Path + "&q=" + u.RawQuery
		if string(b) != want {
			t.Fatalf("Get(%q) body = %q, want %q", p, b, want)
		}
	}

	mu.Lock()
	defer mu.Unlock()
	if len(savedURLs) != len(paths) {
		t.Fatalf("savedURLs count = %d, want %d", len(savedURLs), len(paths))
	}
	for i, p := range paths {
		u, _ := url.Parse(p)
		if savedURLs[i].Path != u.Path || savedURLs[i].RawQuery != u.RawQuery {
			t.Fatalf("retained URL[%d] mutated or wrong: got %+v, want %+v", i, savedURLs[i], u)
		}
	}
}

func TestHTTP2ClientLazySignalsEndToEnd(t *testing.T) {
	ts, client := newH2TestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/ok":
			_, _ = io.WriteString(w, "ok-body")
		case "/nobody":
			w.WriteHeader(http.StatusNoContent)
		case "/echo":
			b, err := io.ReadAll(r.Body)
			if err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			_, _ = w.Write(b)
		case "/slow":
			select {
			case <-r.Context().Done():
			case <-time.After(2 * time.Second):
				_, _ = io.WriteString(w, "late")
			}
		}
	}))

	// 1. 204 NoBody (waitDone) and 200 with body (Body.Close after EOF).
	for range 5 {
		resp, err := client.Get(ts.URL + "/nobody")
		if err != nil {
			t.Fatalf("GET /nobody: %v", err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusNoContent {
			t.Fatalf("GET /nobody status = %d, want 204", resp.StatusCode)
		}
	}

	// 2. Context cancellation & deprecated Request.Cancel (non-detached path).
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Millisecond)
	defer cancel()
	reqCtx, _ := http.NewRequestWithContext(ctx, http.MethodGet, ts.URL+"/slow", nil)
	if resp, err := client.Do(reqCtx); err == nil {
		resp.Body.Close()
		t.Fatal("expected context deadline error on /slow")
	}

	cancelCh := make(chan struct{})
	reqCh, _ := http.NewRequest(http.MethodGet, ts.URL+"/slow", nil)
	reqCh.Cancel = cancelCh
	time.AfterFunc(15*time.Millisecond, func() { close(cancelCh) })
	if resp, err := client.Do(reqCh); err == nil {
		resp.Body.Close()
		t.Fatal("expected Request.Cancel error on /slow")
	}

	// 3. ResponseHeaderTimeout on detached stream.
	trTimeout := client.Transport.(*http.Transport).Clone()
	trTimeout.ResponseHeaderTimeout = 20 * time.Millisecond
	defer trTimeout.CloseIdleConnections()
	cTimeout := &http.Client{Transport: trTimeout}
	if resp, err := cTimeout.Get(ts.URL + "/slow"); err == nil {
		resp.Body.Close()
		t.Fatal("expected ResponseHeaderTimeout error on /slow")
	}

	// 4. Concurrent mixed GET/204/POST under -race.
	var wg sync.WaitGroup
	for g := range 6 {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for i := range 20 {
				switch (id + i) % 3 {
				case 0:
					resp, err := client.Get(ts.URL + "/ok")
					if err != nil {
						t.Errorf("GET /ok: %v", err)
						return
					}
					b, _ := io.ReadAll(resp.Body)
					resp.Body.Close()
					if string(b) != "ok-body" {
						t.Errorf("GET /ok body = %q", b)
						return
					}
				case 1:
					resp, err := client.Get(ts.URL + "/nobody")
					if err != nil {
						t.Errorf("GET /nobody: %v", err)
						return
					}
					resp.Body.Close()
				case 2:
					payload := fmt.Sprintf("echo-%d-%d", id, i)
					resp, err := client.Post(ts.URL+"/echo", "text/plain", strings.NewReader(payload))
					if err != nil {
						t.Errorf("POST /echo: %v", err)
						return
					}
					b, _ := io.ReadAll(resp.Body)
					resp.Body.Close()
					if string(b) != payload {
						t.Errorf("POST /echo body = %q, want %q", b, payload)
						return
					}
				}
			}
		}(g)
	}
	wg.Wait()
}

func TestHTTP2ServerResponseHeaderAfterServeHTTPRace(t *testing.T) {
	observed := make(chan string, 1)
	ts, client := newH2TestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("Content-Length", "5")
		h.Set("X-Custom", "v1")
		_, _ = io.WriteString(w, "hello")
		go func(hdr http.Header) {
			observed <- hdr.Get("Content-Length") + ":" + hdr.Get("X-Custom")
		}(h)
	}))

	resp, err := client.Get(ts.URL + "/hdr")
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	b, err := io.ReadAll(resp.Body)
	resp.Body.Close()
	if err != nil || string(b) != "hello" {
		t.Fatalf("body=%q err=%v", b, err)
	}
	if got := <-observed; got != "5:v1" {
		t.Fatalf("handler Header() observed %q after ServeHTTP returned, want 5:v1", got)
	}
}

func TestHTTP2ClientCancelableContext(t *testing.T) {
	unblock := make(chan struct{})
	defer close(unblock)
	ts, client := newH2TestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-unblock:
		case <-r.Context().Done():
		}
	}))

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, ts.URL+"/slow", nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := client.Do(req)
	if err == nil {
		resp.Body.Close()
		t.Fatal("expected deadline exceeded error")
	}
}
