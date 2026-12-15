// Copyright 2026 The Go Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package http

import (
	"bufio"
	"context"
	"errors"
	"io"
	"net"
	"net/http/httptrace"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestFirstDirectPathResetsNumExpectedResponses(t *testing.T) {
	for _, tc := range []struct {
		name string
		resp string
	}{
		{
			name: "no_body",
			resp: "HTTP/1.1 204 No Content\r\n\r\n",
		},
		{
			name: "with_body",
			resp: "HTTP/1.1 200 OK\r\nContent-Length: 2\r\n\r\nok",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ln, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			defer ln.Close()

			closeConn1 := make(chan struct{})
			var connNum atomic.Int32
			srvDone := make(chan struct{})
			go func() {
				defer close(srvDone)
				for {
					c, err := ln.Accept()
					if err != nil {
						return
					}
					n := connNum.Add(1)
					go func(c net.Conn, n int32) {
						defer c.Close()
						br := bufio.NewReader(c)
						req, err := ReadRequest(br)
						if err != nil {
							return
						}
						_, _ = io.Copy(io.Discard, req.Body)
						req.Body.Close()
						if n == 1 {
							_, _ = io.WriteString(c, tc.resp)
							<-closeConn1
							return
						}
						_, _ = io.WriteString(c, "HTTP/1.1 200 OK\r\nContent-Length: 4\r\n\r\npost")
					}(c, n)
				}
			}()

			tr := &Transport{
				MaxIdleConnsPerHost: 1,
				DisableKeepAlives:   false,
			}
			defer tr.CloseIdleConnections()

			base := "http://" + ln.Addr().String()
			req1, err := NewRequest("GET", base+"/first", nil)
			if err != nil {
				close(closeConn1)
				t.Fatal(err)
			}
			resp1, err := tr.RoundTrip(req1)
			if err != nil {
				close(closeConn1)
				t.Fatal(err)
			}
			_, err = io.ReadAll(resp1.Body)
			resp1.Body.Close()
			if err != nil {
				close(closeConn1)
				t.Fatal(err)
			}

			var pc *persistConn
			tr.pool.mu.Lock()
			for pconn := range tr.pool.lru.all() {
				if pconn.state == poolConnIdle {
					if candidate, ok := pconn.cc.(*persistConn); ok {
						pc = candidate
						break
					}
				}
			}
			tr.pool.mu.Unlock()
			if pc == nil {
				close(closeConn1)
				t.Fatal("expected idle persistConn after First Direct Path")
			}

			pc.mu.Lock()
			gotExpected := pc.numExpectedResponses
			pc.mu.Unlock()
			if gotExpected != 0 {
				close(closeConn1)
				t.Fatalf("numExpectedResponses = %d after First Direct Path, want 0", gotExpected)
			}

			// Wait for poolPromoteIdleReadLoops to start readLoop on the idle conn.
			deadline := time.Now().Add(time.Second)
			for !pc.readLoopStarted.Load() {
				if time.Now().After(deadline) {
					close(closeConn1)
					t.Fatal("timed out waiting for idle conn readLoop promotion")
				}
				time.Sleep(5 * time.Millisecond)
			}

			// Server closes the idle connection; readLoop must observe EOF cleanly
			// and close/evict pc rather than leaving a dead conn in the pool.
			close(closeConn1)
			select {
			case <-pc.closech:
			case <-time.After(time.Second):
				t.Fatal("promoted readLoop did not close idle persistConn after server EOF")
			}

			// Wait briefly for CloseWithError's pool removal hook, then send a
			// non-replayable POST; it must dial a fresh connection and succeed.
			postReq, err := NewRequest("POST", base+"/second", io.NopCloser(strings.NewReader("payload")))
			if err != nil {
				t.Fatal(err)
			}
			resp2, err := tr.RoundTrip(postReq)
			if err != nil {
				t.Fatalf("non-replayable POST failed: %v", err)
			}
			body2, err := io.ReadAll(resp2.Body)
			resp2.Body.Close()
			if err != nil || string(body2) != "post" {
				t.Fatalf("POST body = %q, err = %v", body2, err)
			}
			if got := connNum.Load(); got != 2 {
				t.Fatalf("connNum = %d, want 2", got)
			}
			ln.Close()
			<-srvDone
		})
	}
}

func TestSecondDirectPathCanceledCtxDoesNotWrite(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()

	var gotBytes atomic.Bool
	srvRead := make(chan struct{})
	go func() {
		defer close(srvRead)
		c, err := ln.Accept()
		if err != nil {
			return
		}
		defer c.Close()
		var buf [64]byte
		_ = c.SetReadDeadline(time.Now().Add(200 * time.Millisecond))
		n, _ := c.Read(buf[:])
		if n > 0 {
			gotBytes.Store(true)
		}
	}()

	tr := &Transport{
		ResponseHeaderTimeout: time.Second,
	}
	defer tr.CloseIdleConnections()

	sentinel := errors.New("canceled in GotConn")
	ctx, cancel := context.WithCancelCause(context.Background())
	trace := &httptrace.ClientTrace{
		GotConn: func(httptrace.GotConnInfo) {
			cancel(sentinel)
		},
	}
	req, err := NewRequestWithContext(httptrace.WithClientTrace(ctx, trace), "GET", "http://"+ln.Addr().String()+"/", nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := tr.RoundTrip(req)
	if err == nil {
		resp.Body.Close()
		t.Fatal("RoundTrip unexpectedly succeeded with canceled context")
	}
	if !errors.Is(err, sentinel) {
		t.Fatalf("RoundTrip error = %v, want %v", err, sentinel)
	}
	<-srvRead
	if gotBytes.Load() {
		t.Fatal("Second Direct Path wrote request bytes on already-canceled context")
	}
}

func TestSecondDirectPathMidFlightCancelNoSpin(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()

	reqArrived := make(chan chan struct{}, 32)
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) {
				defer c.Close()
				br := bufio.NewReader(c)
				if _, err := ReadRequest(br); err != nil {
					return
				}
				release := make(chan struct{})
				reqArrived <- release
				<-release
			}(c)
		}
	}()

	prevHook := testHookWaitResLoop
	var loopCount atomic.Int32
	testHookWaitResLoop = func() {
		loopCount.Add(1)
	}
	defer func() { testHookWaitResLoop = prevHook }()

	tr := &Transport{
		ResponseHeaderTimeout: 5 * time.Second,
	}
	defer tr.CloseIdleConnections()

	sentinel := errors.New("midflight cancel")
	for i := range 25 {
		loopCount.Store(0)
		ctx, cancel := context.WithCancelCause(context.Background())
		req, err := NewRequestWithContext(ctx, "GET", "http://"+ln.Addr().String()+"/", nil)
		if err != nil {
			t.Fatal(err)
		}

		type rtRes struct {
			resp *Response
			err  error
		}
		done := make(chan rtRes, 1)
		go func() {
			r, e := tr.RoundTrip(req)
			done <- rtRes{r, e}
		}()

		release := <-reqArrived
		cancel(sentinel)
		res := <-done
		close(release)
		if res.err == nil {
			res.resp.Body.Close()
			t.Fatalf("iter %d: unexpected nil error", i)
		}
		if !errors.Is(res.err, sentinel) {
			t.Fatalf("iter %d: RoundTrip err = %v, want %v", i, res.err, sentinel)
		}
		if got := loopCount.Load(); got > 2 {
			t.Fatalf("iter %d: select spun %d times on canceled ctxDoneChan (> 2)", i, got)
		}
	}
}
