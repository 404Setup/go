// Copyright 2009 The Go Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package http

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"internal/godebug"
	"io"
	"maps"
	"math"
	"net/http/httptrace"
	"net/http/internal"
	"net/http/internal/ascii"
	"net/textproto"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/net/http/httpguts"
)

// ErrLineTooLong is returned when reading request or response bodies
// with malformed chunked encoding.
var ErrLineTooLong = internal.ErrLineTooLong

type errorReader struct {
	err error
}

func (r errorReader) Read(p []byte) (n int, err error) {
	return 0, r.err
}

type byteReader struct {
	b    byte
	done bool
}

func (br *byteReader) Read(p []byte) (n int, err error) {
	if br.done {
		return 0, io.EOF
	}
	if len(p) == 0 {
		return 0, nil
	}
	br.done = true
	p[0] = br.b
	return 1, io.EOF
}

// transferWriter inspects the fields of a user-supplied Request or Response,
// sanitizes them without changing the user object and provides methods for
// writing the respective header, body and trailer in wire format.
type transferWriter struct {
	Method           string
	Body             io.Reader
	BodyCloser       io.Closer
	ResponseToHEAD   bool
	ContentLength    int64 // -1 means unknown, 0 means exactly none
	Close            bool
	TransferEncoding []string
	Header           Header
	Trailer          Header
	IsResponse       bool
	bodyReadError    error // any non-EOF error from reading Body

	FlushHeaders bool            // flush headers to network before body
	ByteReadCh   chan readResult // non-nil if probeRequestBody called
}

func newTransferWriter(r any) (t transferWriter, err error) {
	// Extract relevant fields
	atLeastHTTP11 := false
	switch rr := r.(type) {
	case *Request:
		if rr.ContentLength != 0 && rr.Body == nil {
			return t, fmt.Errorf("http: Request.ContentLength=%d with nil Body", rr.ContentLength)
		}
		t.Method = valueOrDefault(rr.Method, "GET")
		t.Close = rr.Close
		t.TransferEncoding = rr.TransferEncoding
		t.Header = rr.Header
		t.Trailer = rr.Trailer
		t.Body = rr.Body
		t.BodyCloser = rr.Body
		t.ContentLength = rr.outgoingLength()
		if t.ContentLength < 0 && len(t.TransferEncoding) == 0 && t.shouldSendChunkedRequestBody() {
			t.TransferEncoding = []string{"chunked"}
		}
		// If there's a body, conservatively flush the headers
		// to any bufio.Writer we're writing to, just in case
		// the server needs the headers early, before we copy
		// the body and possibly block. We make an exception
		// for the common standard library in-memory types,
		// though, to avoid unnecessary TCP packets on the
		// wire. (Issue 22088.)
		if t.ContentLength != 0 && !isKnownInMemoryReader(t.Body) {
			t.FlushHeaders = true
		}

		atLeastHTTP11 = true // Transport requests are always 1.1 or 2.0
	case *Response:
		t.IsResponse = true
		if rr.Request != nil {
			t.Method = rr.Request.Method
		}
		t.Body = rr.Body
		t.BodyCloser = rr.Body
		t.ContentLength = rr.ContentLength
		t.Close = rr.Close
		t.TransferEncoding = rr.TransferEncoding
		t.Header = rr.Header
		t.Trailer = rr.Trailer
		atLeastHTTP11 = rr.ProtoAtLeast(1, 1)
		t.ResponseToHEAD = noResponseBodyExpected(t.Method)
	}

	// Sanitize Body,ContentLength,TransferEncoding
	if t.ResponseToHEAD {
		t.Body = nil
		if chunked(t.TransferEncoding) {
			t.ContentLength = -1
		}
	} else {
		if !atLeastHTTP11 || t.Body == nil {
			t.TransferEncoding = nil
		}
		if chunked(t.TransferEncoding) {
			t.ContentLength = -1
		} else if t.Body == nil { // no chunking, no body
			t.ContentLength = 0
		}
	}

	// Sanitize Trailer
	if !chunked(t.TransferEncoding) {
		t.Trailer = nil
	}

	// Validate Trailer names and values. The names are later written
	// unmodified on the "Trailer:" line of the header, so invalid bytes
	// (in particular CR and LF) would permit header injection. (Issue 78775.)
	if len(t.Trailer) > 0 {
		if err := validateTrailers(t.Trailer); err != "" {
			return t, fmt.Errorf("net/http: invalid trailer %s", err)
		}
	}

	return t, nil
}

// shouldSendChunkedRequestBody reports whether we should try to send a
// chunked request body to the server. In particular, the case we really
// want to prevent is sending a GET or other typically-bodyless request to a
// server with a chunked body when the body has zero bytes, since GETs with
// bodies (while acceptable according to specs), even zero-byte chunked
// bodies, are approximately never seen in the wild and confuse most
// servers. See Issue 18257, as one example.
//
// The only reason we'd send such a request is if the user set the Body to a
// non-nil value (say, io.NopCloser(bytes.NewReader(nil))) and didn't
// set ContentLength, or NewRequest set it to -1 (unknown), so then we assume
// there's bytes to send.
//
// This code tries to read a byte from the Request.Body in such cases to see
// whether the body actually has content (super rare) or is actually just
// a non-nil content-less ReadCloser (the more common case). In that more
// common case, we act as if their Body were nil instead, and don't send
// a body.
func (t *transferWriter) shouldSendChunkedRequestBody() bool {
	// Note that t.ContentLength is the corrected content length
	// from rr.outgoingLength, so 0 actually means zero, not unknown.
	if t.ContentLength >= 0 || t.Body == nil { // redundant checks; caller did them
		return false
	}
	if t.Method == "CONNECT" {
		return false
	}
	if requestMethodUsuallyLacksBody(t.Method) {
		// Only probe the Request.Body for GET/HEAD/DELETE/etc
		// requests, because it's only those types of requests
		// that confuse servers.
		t.probeRequestBody() // adjusts t.Body, t.ContentLength
		return t.Body != nil
	}
	// For all other request types (PUT, POST, PATCH, or anything
	// made-up we've never heard of), assume it's normal and the server
	// can deal with a chunked request body. Maybe we'll adjust this
	// later.
	return true
}

// probeRequestBody reads a byte from t.Body to see whether it's empty
// (returns io.EOF right away).
//
// But because we've had problems with this blocking users in the past
// (issue 17480) when the body is a pipe (perhaps waiting on the response
// headers before the pipe is fed data), we need to be careful and bound how
// long we wait for it. This delay will only affect users if all the following
// are true:
//   - the request body blocks
//   - the content length is not set (or set to -1)
//   - the method doesn't usually have a body (GET, HEAD, DELETE, ...)
//   - there is no transfer-encoding=chunked already set.
//
// In other words, this delay will not normally affect anybody, and there
// are workarounds if it does.
func (t *transferWriter) probeRequestBody() {
	ch := make(chan readResult, 1)
	t.ByteReadCh = ch
	go func(body io.Reader, ch chan<- readResult) {
		var buf [1]byte
		var rres readResult
		rres.n, rres.err = body.Read(buf[:])
		if rres.n == 1 {
			rres.b = buf[0]
		}
		ch <- rres
		close(ch)
	}(t.Body, ch)
	timer := time.NewTimer(200 * time.Millisecond)
	select {
	case rres := <-t.ByteReadCh:
		timer.Stop()
		if rres.n == 0 && rres.err == io.EOF {
			// It was empty.
			t.Body = nil
			t.ContentLength = 0
		} else if rres.n == 1 {
			if rres.err != nil {
				t.Body = io.MultiReader(&byteReader{b: rres.b}, errorReader{rres.err})
			} else {
				t.Body = io.MultiReader(&byteReader{b: rres.b}, t.Body)
			}
		} else if rres.err != nil {
			t.Body = errorReader{rres.err}
		}
	case <-timer.C:
		// Too slow. Don't wait. Read it later, and keep
		// assuming that this is ContentLength == -1
		// (unknown), which means we'll send a
		// "Transfer-Encoding: chunked" header.
		t.Body = io.MultiReader(finishAsyncByteRead{ch}, t.Body)
		// Request that Request.Write flush the headers to the
		// network before writing the body, since our body may not
		// become readable until it's seen the response headers.
		t.FlushHeaders = true
	}
}

func noResponseBodyExpected(requestMethod string) bool {
	return requestMethod == "HEAD"
}

func (t *transferWriter) shouldSendContentLength() bool {
	if chunked(t.TransferEncoding) {
		return false
	}
	if t.ContentLength > 0 {
		return true
	}
	if t.ContentLength < 0 {
		return false
	}
	// Many servers expect a Content-Length for these methods
	if t.Method == "POST" || t.Method == "PUT" || t.Method == "PATCH" {
		return true
	}
	if t.ContentLength == 0 && isIdentity(t.TransferEncoding) {
		if t.Method == "GET" || t.Method == "HEAD" {
			return false
		}
		return true
	}

	return false
}

func (t *transferWriter) writeHeader(w io.Writer, trace *httptrace.ClientTrace) error {
	if t.Close && !httpguts.HeaderValuesContainsToken(t.Header["Connection"], "close") {
		if _, err := io.WriteString(w, "Connection: close\r\n"); err != nil {
			return err
		}
		if trace != nil && trace.WroteHeaderField != nil {
			trace.WroteHeaderField("Connection", []string{"close"})
		}
	}

	// Write Content-Length and/or Transfer-Encoding whose values are a
	// function of the sanitized field triple (Body, ContentLength,
	// TransferEncoding)
	if t.shouldSendContentLength() {
		var buf [len("Content-Length: ") + 20 + len("\r\n")]byte
		b := append(buf[:0], "Content-Length: "...)
		b = strconv.AppendInt(b, t.ContentLength, 10)
		b = append(b, "\r\n"...)
		if _, err := w.Write(b); err != nil {
			return err
		}
		if trace != nil && trace.WroteHeaderField != nil {
			trace.WroteHeaderField("Content-Length", []string{string(b[len("Content-Length: ") : len(b)-2])})
		}
	} else if chunked(t.TransferEncoding) {
		if _, err := io.WriteString(w, "Transfer-Encoding: chunked\r\n"); err != nil {
			return err
		}
		if trace != nil && trace.WroteHeaderField != nil {
			trace.WroteHeaderField("Transfer-Encoding", []string{"chunked"})
		}
	}

	// Write Trailer header
	if len(t.Trailer) > 0 {
		var stackKeys [8]string
		var keys []string
		if len(t.Trailer) <= len(stackKeys) {
			keys = stackKeys[:0]
		} else {
			keys = make([]string, 0, len(t.Trailer))
		}
		for k := range t.Trailer {
			k = CanonicalHeaderKey(k)
			switch k {
			case "Transfer-Encoding", "Trailer", "Content-Length":
				return badStringError("invalid Trailer key", k)
			}
			keys = append(keys, k)
		}
		if len(keys) <= len(stackKeys) {
			for i := 1; i < len(keys); i++ {
				cur := keys[i]
				j := i - 1
				for j >= 0 && keys[j] > cur {
					keys[j+1] = keys[j]
					j--
				}
				keys[j+1] = cur
			}
		} else {
			slices.Sort(keys)
		}
		if err := writeTrailerHeader(w, keys); err != nil {
			return err
		}
		if trace != nil && trace.WroteHeaderField != nil {
			trace.WroteHeaderField("Trailer", slices.Clone(keys))
		}
	}

	return nil
}

func writeTrailerHeader(w io.Writer, keys []string) error {
	var buf [128]byte
	total := len("Trailer: ") + len("\r\n") + len(keys) - 1
	for _, k := range keys {
		total += len(k)
	}
	if total <= len(buf) {
		b := append(buf[:0], "Trailer: "...)
		for i, k := range keys {
			if i > 0 {
				b = append(b, ',')
			}
			b = append(b, k...)
		}
		b = append(b, "\r\n"...)
		_, err := w.Write(b)
		return err
	}
	if _, err := io.WriteString(w, "Trailer: "); err != nil {
		return err
	}
	for i, k := range keys {
		if i > 0 {
			if _, err := io.WriteString(w, ","); err != nil {
				return err
			}
		}
		if _, err := io.WriteString(w, k); err != nil {
			return err
		}
	}
	_, err := io.WriteString(w, "\r\n")
	return err
}

// always closes t.BodyCloser
func (t *transferWriter) writeBody(w io.Writer) (err error) {
	var ncopy int64
	closed := false
	defer func() {
		if closed || t.BodyCloser == nil {
			return
		}
		if closeErr := t.BodyCloser.Close(); closeErr != nil && err == nil {
			err = closeErr
		}
	}()

	// Write body. We "unwrap" the body first if it was wrapped in a
	// nopCloser or readTrackingBody. This is to ensure that we can take advantage of
	// OS-level optimizations in the event that the body is an
	// *os.File.
	if !t.ResponseToHEAD && t.Body != nil {
		if t.Body == NoBody && !chunked(t.TransferEncoding) && t.ContentLength == 0 {
			closed = true
			if t.BodyCloser != nil && t.BodyCloser != NoBody {
				if err := t.BodyCloser.Close(); err != nil {
					return err
				}
			}
			return nil
		}
		var body = t.unwrapBody()
		if chunked(t.TransferEncoding) {
			if bw, ok := w.(*bufio.Writer); ok && !t.IsResponse {
				w = &internal.FlushAfterChunkWriter{Writer: bw}
			}
			cw := internal.NewChunkedWriter(w)
			_, err = t.doBodyCopy(cw, body)
			if err == nil {
				err = cw.Close()
			}
		} else if t.ContentLength == -1 {
			dst := w
			if t.Method == "CONNECT" {
				dst = bufioFlushWriter{dst}
			}
			ncopy, err = t.doBodyCopy(dst, body)
		} else if t.ContentLength == 0 {
			if body != NoBody {
				ncopy, err = t.doBodyCopy(io.Discard, body)
			}
		} else {
			if bw, ok := w.(*bufio.Writer); ok {
				switch b := body.(type) {
				case *bytes.Reader:
					if int64(b.Len()) == t.ContentLength {
						ncopy, err = b.WriteTo(bw)
						if err != nil && err != io.EOF {
							t.bodyReadError = err
							return err
						}
						goto bodyWritten
					}
				case *bytes.Buffer:
					if int64(b.Len()) == t.ContentLength {
						ncopy, err = b.WriteTo(bw)
						if err != nil && err != io.EOF {
							t.bodyReadError = err
							return err
						}
						goto bodyWritten
					}
				case *strings.Reader:
					if int64(b.Len()) == t.ContentLength {
						ncopy, err = b.WriteTo(bw)
						if err != nil && err != io.EOF {
							t.bodyReadError = err
							return err
						}
						goto bodyWritten
					}
				}
			}
			ncopy, err = t.copyBodyWithLength(w, body)
			if err != nil {
				return err
			}
		}
	bodyWritten:
		if err != nil {
			return err
		}
	}
	if t.BodyCloser != nil {
		closed = true
		if err := t.BodyCloser.Close(); err != nil {
			return err
		}
	}

	if !t.ResponseToHEAD && t.ContentLength != -1 && t.ContentLength != ncopy {
		return fmt.Errorf("http: ContentLength=%d with Body length %d",
			t.ContentLength, ncopy)
	}

	if !t.ResponseToHEAD && chunked(t.TransferEncoding) {
		// Write Trailer header
		if t.Trailer != nil {
			if err := t.Trailer.Write(w); err != nil {
				return err
			}
		}
		// Last chunk, empty trailer
		_, err = io.WriteString(w, "\r\n")
	}
	return err
}

// copyBodyWithLength copies up to t.ContentLength bytes from body to w and
// checks for any trailing extra bytes using a single pooled copy buffer.
func (t *transferWriter) copyBodyWithLength(w io.Writer, body io.Reader) (ncopy int64, err error) {
	buf := getCopyBuf()
	defer putCopyBuf(buf)

	ncopy, err = io.CopyBuffer(w, io.LimitReader(body, t.ContentLength), buf)
	if err != nil {
		if err != io.EOF {
			t.bodyReadError = err
		}
		return ncopy, err
	}
	if ncopy < t.ContentLength {
		return ncopy, nil
	}
	// Fast-path EOF check using the already-held buffer before falling back
	// to io.CopyBuffer(io.Discard, ...).
	n0, rerr := body.Read(buf[:1])
	if n0 == 0 && rerr == io.EOF {
		return ncopy, nil
	}
	ncopy += int64(n0)
	if rerr != nil {
		if rerr == io.EOF {
			return ncopy, nil
		}
		t.bodyReadError = rerr
		return ncopy, rerr
	}
	nextra, err := io.CopyBuffer(io.Discard, body, buf)
	ncopy += nextra
	if err != nil && err != io.EOF {
		t.bodyReadError = err
	}
	return ncopy, err
}

// doBodyCopy wraps a copy operation, with any resulting error also
// being saved in bodyReadError.
//
// This function is only intended for use in writeBody.
func (t *transferWriter) doBodyCopy(dst io.Writer, src io.Reader) (n int64, err error) {
	buf := getCopyBuf()
	defer putCopyBuf(buf)

	n, err = io.CopyBuffer(dst, src, buf)
	if err != nil && err != io.EOF {
		t.bodyReadError = err
	}
	return
}

// unwrapBody unwraps the body's inner reader if it's a
// readTrackingBody and/or nopCloser. This is to ensure that body writes
// sourced from local files (*os.File) or in-memory readers are properly optimized.
//
// This function is only intended for use in writeBody.
func (t *transferWriter) unwrapBody() io.Reader {
	body := t.Body
	if r, ok := body.(*readTrackingBody); ok {
		r.didRead = true
		body = r.ReadCloser
	}
	if r, ok := unwrapNopCloser(body); ok {
		return r
	}
	return body
}

type transferReader struct {
	// Input
	Header        Header
	StatusCode    int
	RequestMethod string
	ProtoMajor    int
	ProtoMinor    int
	// Output
	Body           io.ReadCloser
	RealBodyLength int64 // actual size of body (0 for HEAD requests and the like)
	ContentLength  int64 // content-length (may be non-0 for HEAD requests)
	Chunked        bool
	Close          bool
	Trailer        Header
}

func (t *transferReader) protoAtLeast(m, n int) bool {
	return t.ProtoMajor > m || (t.ProtoMajor == m && t.ProtoMinor >= n)
}

// bodyAllowedForStatus reports whether a given response status code
// permits a body. See RFC 7230, section 3.3.
func bodyAllowedForStatus(status int) bool {
	return internal.BodyAllowedForStatus(status)
}

var (
	suppressedHeaders304    = []string{"Content-Type", "Content-Length", "Transfer-Encoding"}
	suppressedHeadersNoBody = []string{"Content-Length", "Transfer-Encoding"}
	excludedHeadersNoBody   = map[string]bool{"Content-Length": true, "Transfer-Encoding": true}
)

func suppressedHeaders(status int) []string {
	switch {
	case status == 304:
		// RFC 7232 section 4.1
		return suppressedHeaders304
	case !bodyAllowedForStatus(status):
		return suppressedHeadersNoBody
	}
	return nil
}

// msg is *Request or *Response.
func readTransfer(msg any, r *bufio.Reader, maxTrailerHeaders int64) (err error) {
	return readTransferWithBody(msg, r, maxTrailerHeaders, nil)
}

func readTransferWithBody(msg any, r *bufio.Reader, maxTrailerHeaders int64, bodyBuf *body) (err error) {
	t := transferReader{RequestMethod: "GET"}

	// Unify input
	isResponse := false
	switch rr := msg.(type) {
	case *Response:
		t.Header = rr.Header
		t.StatusCode = rr.StatusCode
		t.ProtoMajor = rr.ProtoMajor
		t.ProtoMinor = rr.ProtoMinor
		t.Close = shouldClose(t.ProtoMajor, t.ProtoMinor, t.Header, true)
		isResponse = true
		if rr.Request != nil {
			t.RequestMethod = rr.Request.Method
		}
	case *Request:
		t.Header = rr.Header
		t.RequestMethod = rr.Method
		t.ProtoMajor = rr.ProtoMajor
		t.ProtoMinor = rr.ProtoMinor
		// Transfer semantics for Requests are exactly like those for
		// Responses with status code 200, responding to a GET method
		t.StatusCode = 200
		t.Close = rr.Close
	default:
		panic("unexpected type")
	}

	// Default to HTTP/1.1
	if t.ProtoMajor == 0 && t.ProtoMinor == 0 {
		t.ProtoMajor, t.ProtoMinor = 1, 1
	}

	// Content-Length and Transfer-Encoding.
	if err := t.determineBodyLength(isResponse); err != nil {
		return err
	}

	// Trailer
	t.Trailer, err = fixTrailer(t.Header, t.Chunked, maxTrailerHeaders)
	if err != nil {
		return err
	}

	// Prepare body reader. Body length < 0 means chunked encoding
	// or close connection when finished, since multipart is not supported yet.
	switch {
	case t.Chunked:
		if isResponse && (noResponseBodyExpected(t.RequestMethod) || !bodyAllowedForStatus(t.StatusCode)) {
			t.Body = NoBody
		} else {
			b := bodyBuf
			if b == nil {
				b = &body{}
			}
			*b = body{src: internal.NewChunkedReader(r), hdr: msg, r: r, closing: t.Close, maxTrailerHeaders: maxTrailerHeaders}
			t.Body = b
		}
	case t.RealBodyLength == 0:
		t.Body = NoBody
	case t.RealBodyLength > 0:
		b := bodyBuf
		if b == nil {
			b = &body{}
		}
		*b = body{lr: io.LimitedReader{R: r, N: t.RealBodyLength}, closing: t.Close}
		b.src = &b.lr
		t.Body = b
	case t.Close:
		// Close semantics (no Transfer-Encoding or Content-Length).
		b := bodyBuf
		if b == nil {
			b = &body{}
		}
		*b = body{src: r, closing: t.Close}
		t.Body = b
	default:
		// This shouldn't be possible.
		return errors.New("http: unexpected body length (bug)")
	}

	// Unify output
	switch rr := msg.(type) {
	case *Request:
		rr.Body = t.Body
		rr.ContentLength = t.ContentLength
		if t.Chunked {
			rr.TransferEncoding = []string{"chunked"}
		}
		rr.Close = t.Close
		rr.Trailer = t.Trailer
	case *Response:
		rr.Body = t.Body
		rr.ContentLength = t.ContentLength
		if t.Chunked {
			rr.TransferEncoding = []string{"chunked"}
		}
		rr.Close = t.Close
		rr.Trailer = t.Trailer
	}

	return nil
}

// Checks whether chunked is part of the encodings stack.
func chunked(te []string) bool { return len(te) > 0 && te[0] == "chunked" }

// Checks whether the encoding is explicitly "identity".
func isIdentity(te []string) bool { return len(te) == 1 && te[0] == "identity" }

// unsupportedTEError reports unsupported transfer-encodings.
type unsupportedTEError struct {
	err string
}

var (
	errTooManyTransferEncodings    = &unsupportedTEError{"too many transfer encodings"}
	errUnsupportedTransferEncoding = &unsupportedTEError{"unsupported transfer encoding"}

	errTooManyContentLengths = errors.New("message cannot contain multiple Content-Length headers")
)

func (uste *unsupportedTEError) Error() string {
	return uste.err
}

// isUnsupportedTEError checks if the error is of type
// unsupportedTEError. It is usually invoked with a non-nil err.
func isUnsupportedTEError(err error) bool {
	_, ok := err.(*unsupportedTEError)
	return ok
}

// Determine the expected body length, using RFC 9112 Section 6.3.
//
// Sets t.RealBodyLength, t.ContentLength, t.Chunked, and (sometimes) t.Close.
func (t *transferReader) determineBodyLength(isResponse bool) error {
	isRequest := !isResponse
	contentLength, hasContentLength := t.Header["Content-Length"]
	transferEncoding, hasTransferEncoding := t.Header["Transfer-Encoding"]
	if hasContentLength {
		delete(t.Header, "Content-Length")
	}
	if hasTransferEncoding {
		delete(t.Header, "Transfer-Encoding")
	}

	// Early checks of Transfer-Encoding and Content-Length:
	// If these headers are present, we require them to be correct,
	// even if we aren't going to use them.
	// (This is stricter than RFC 9110 requires.)
	if hasTransferEncoding && !t.protoAtLeast(1, 1) {
		// "A server or client that receives an HTTP/1.0 message containing a
		// Transfer-Encoding header field MUST treat the message as if the framing
		// is faulty, even if a Content-Length is present, and close
		// the connection after processing the message."
		// https://datatracker.ietf.org/doc/html/rfc9112#section-6.1-16
		t.Close = true
		transferEncoding = nil
		hasTransferEncoding = false
	}
	if hasTransferEncoding {
		// Like nginx, we only support a single Transfer-Encoding header field, and
		// only if set to "chunked". This is one of the most security sensitive
		// surfaces in HTTP/1.1 due to the risk of request smuggling, so we keep it
		// strict and simple.
		if len(transferEncoding) != 1 {
			return errTooManyTransferEncodings
		}
		if !ascii.EqualFold(transferEncoding[0], "chunked") {
			return errUnsupportedTransferEncoding
		}
	}
	// parsedContentLength >= 0 indicates a valid Content-Length header,
	// parsedContentLength < 0 is either no Content-Length or an empty one we're ignoring.
	contentLengthStr, parsedContentLength, err := parseContentLength(contentLength)
	if err != nil {
		return err
	}
	if parsedContentLength >= 0 {
		contentLength = contentLength[:1]   // Handle duplicate Content-Length headers.
		contentLength[0] = contentLengthStr // Reuse existing slice to avoid extra alloc.
	}

	// 1. "Any response to a HEAD request and any response with a
	//    1xx (Informational), 204 (No Content), or 304 (Not Modified)
	//    status code is always terminated by the first empty line
	//    after the header fields, regardless of the header fields
	//    present in the message, and thus cannot contain a message
	//    body or trailer section."
	if isResponse && t.RequestMethod == "HEAD" {
		t.RealBodyLength = 0
		if hasTransferEncoding {
			t.Chunked = true
			t.ContentLength = -1
		} else if parsedContentLength >= 0 {
			t.Header["Content-Length"] = contentLength
			t.ContentLength = parsedContentLength
		} else {
			t.ContentLength = -1
		}
		return nil
	}
	bodyless := isResponse &&
		((t.StatusCode >= 100 && t.StatusCode < 200) ||
			t.StatusCode == 204 ||
			t.StatusCode == 304)
	if bodyless {
		// We preserve the Transfer-Encoding and Content-Length headers on
		// these responses, but we don't set the ContentLength field of
		// the Request/Response.
		t.RealBodyLength = 0
		t.ContentLength = 0
		if hasTransferEncoding {
			t.Chunked = true // sets Transfer-Encoding header
		} else if parsedContentLength >= 0 {
			t.Header["Content-Length"] = contentLength
		}
		return nil
	}

	// 2. "Any 2xx (Successful) response to a CONNECT request
	//    implies that the connection will become a tunnel immediately
	//    after the empty line that concludes the header fields. A
	//    client MUST ignore any Content-Length or Transfer-Encoding
	//    header fields received in such a message."
	if isResponse && t.StatusCode >= 200 && t.StatusCode < 300 && t.RequestMethod == "CONNECT" {
		t.RealBodyLength = -1
		t.ContentLength = -1
		t.Close = true
		if hasContentLength && parsedContentLength == 0 {
			// This is not particularly principled, but avoids breaking some
			// users depending on past behavior. If a 2xx CONNECT response contains
			// a "Content-Length: 0" header, we leave the header in place and
			// set the content length to 0 (so Response.Body is NoBody).
			// We still set t.Close to close the connection.
			t.RealBodyLength = 0
			t.ContentLength = 0
			t.Header["Content-Length"] = contentLength
		}
		return nil
	}

	// 3. "If a message is received with both a Transfer-Encoding
	//    and a Content-Length header field, the Transfer-Encoding
	//    overrides the Content-Length."
	if hasContentLength && hasTransferEncoding {
		// "A server MAY reject a request that contains
		// both Content-Length and Transfer-Encoding or process
		// such a request in accordance with the Transfer-Encoding
		// alone. Regardless, the server MUST close the
		// connection after responding to such a request to
		// avoid the potential attacks."
		// https://www.rfc-editor.org/rfc/rfc9112.html#section-6.1-15
		contentLength = nil
		hasContentLength = false
		parsedContentLength = -1
		t.Close = true
	}

	// 4. "If a Transfer-Encoding header field is present and
	//     the chunked transfer coding (Section 7.1) is the final
	//     encoding, the message body length is determined by reading
	//     and decoding the chunked data until the transfer coding
	//     indicates the data is complete."
	if hasTransferEncoding {
		// We verified above that the header contains a single value, "chunked".
		t.Chunked = true
		t.RealBodyLength = -1
		t.ContentLength = -1
		return nil
	}

	// 5. "If a message is received without Transfer-Encoding
	//     and with an invalid Content-Length header field, then the
	//     message framing is invalid and the recipient MUST treat it
	//     as an unrecoverable error, unless the field value can be
	//     successfully parsed as a comma-separated list (Section 5.6.1
	//     of [HTTP]), all values in the list are valid, and all values
	//     in the list are the same (in which case, the message is
	//     processed with that single value used as the Content-Length
	//     field value)."
	//
	// 6. "If a valid Content-Length header field is present
	//    without Transfer-Encoding, its decimal value defines the
	//    expected message body length in octets."
	if parsedContentLength >= 0 {
		t.Header["Content-Length"] = contentLength
		t.RealBodyLength = parsedContentLength
		t.ContentLength = parsedContentLength
		return nil
	}

	// 7. "If this is a request message and none of the above
	//    are true, then the message body length is zero (no message
	//    body is present)."
	if isRequest {
		t.RealBodyLength = 0
		t.ContentLength = 0
		return nil
	}

	// 8. "Otherwise, this is a response message without a
	//    declared message body length, so the message body length
	//    is determined by the number of octets received prior to the
	//    server closing the connection."
	t.RealBodyLength = -1
	t.ContentLength = -1
	t.Close = true
	return nil
}

// Determine whether to hang up after sending a request and body, or
// receiving a response and body
// 'header' is the request headers.
func shouldClose(major, minor int, header Header, removeCloseHeader bool) bool {
	if major < 1 {
		return true
	}

	conv := header["Connection"]
	if len(conv) == 0 {
		return major == 1 && minor == 0
	}
	hasClose := false
	if len(conv) == 1 {
		c := conv[0]
		if strings.IndexByte(c, ',') < 0 {
			c = textproto.TrimString(c)
			if ascii.EqualFold(c, "close") {
				hasClose = true
			} else if ascii.EqualFold(c, "keep-alive") {
				return false
			}
		} else {
			hasClose = httpguts.HeaderValuesContainsToken(conv, "close")
		}
	} else {
		hasClose = httpguts.HeaderValuesContainsToken(conv, "close")
	}

	if major == 1 && minor == 0 {
		return hasClose || !httpguts.HeaderValuesContainsToken(conv, "keep-alive")
	}

	if hasClose && removeCloseHeader {
		header.Del("Connection")
	}

	return hasClose
}

// Parse the trailer header.
func fixTrailer(header Header, chunked bool, maxHeaders int64) (Header, error) {
	vv, ok := header["Trailer"]
	if !ok {
		return nil, nil
	}
	if !chunked {
		// Trailer and no chunking:
		// this is an invalid use case for trailer header.
		// Nevertheless, no error will be returned and we
		// let users decide if this is a valid HTTP message.
		// The Trailer header will be kept in Response.Header
		// but not populate Response.Trailer.
		// See issue #27197.
		return nil, nil
	}
	delete(header, "Trailer")
	totalKeys := 0
	for _, v := range vv {
		c := strings.Count(v, ",") + 1
		maxHeaders -= int64(c)
		if maxHeaders < 0 {
			return nil, errTooLarge
		}
		totalKeys += c
	}

	var trailer Header
	for _, v := range vv {
		v = textproto.TrimString(v)
		if v == "" {
			continue
		}
		for {
			elem, rest, hasComma := strings.Cut(v, ",")
			key := textproto.TrimString(elem)
			if key != "" {
				key = CanonicalHeaderKey(key)
				switch key {
				case "Transfer-Encoding", "Trailer", "Content-Length":
					return nil, badStringError("bad trailer key", key)
				}
				if trailer == nil {
					trailer = make(Header, totalKeys)
				}
				trailer[key] = nil
			}
			if !hasComma {
				break
			}
			v = rest
		}
	}
	return trailer, nil
}

type eofListener interface {
	onBodyHitEOF()
}

// body turns a Reader into a ReadCloser.
// Close ensures that the body has been fully read
// and then reads the trailer if necessary.
type body struct {
	src               io.Reader
	hdr               any           // non-nil (Response or Request) value means read trailer
	r                 *bufio.Reader // underlying wire-format reader for the trailer
	closing           bool          // is the connection to be closed after reading body?
	doEarlyClose      bool          // whether Close should stop early
	maxTrailerHeaders int64         // how many trailer header values are allowed
	lr                io.LimitedReader

	mu          sync.Mutex // guards following, and calls to Read and Close
	sawEOF      bool
	closed      bool
	dropTrailer bool        // if true, do not populate hdr.Trailer
	onHitEOF    eofListener // if non-nil, listener to notify when EOF is Read

	// Optional EOF/close signaling state when attached by HTTP/1 persistConn.readLoop.
	// Lock ordering: holders of sigMu MUST NOT acquire mu except in closeInner
	// after EOF; Read always releases mu before acquiring sigMu.
	sigAttached        bool
	sigMu              sync.Mutex
	sigClosed          bool
	sigDone            bool
	sigDirect          bool
	sigDirectAlive     bool
	sigRerr            error
	sigPC              *persistConn
	sigWaitForBodyRead chan bodyReadStatus
	sigEOFC            chan struct{}
	sigTrace           *httptrace.ClientTrace
	sigCancel          func(error)
	sigStopCtx         func() bool
}

func (b *body) attachEOFSignal(pc *persistConn, waitForBodyRead chan bodyReadStatus, eofc chan struct{}) {
	b.sigAttached = true
	b.sigPC = pc
	b.sigWaitForBodyRead = waitForBodyRead
	b.sigEOFC = eofc
}

func (b *body) attachEOFSignalDirect(pc *persistConn, waitForBodyRead chan bodyReadStatus, eofc chan struct{}, trace *httptrace.ClientTrace, cancel func(error), alive bool) {
	b.sigAttached = true
	b.sigDirect = true
	b.sigDirectAlive = alive
	b.sigPC = pc
	b.sigWaitForBodyRead = waitForBodyRead
	b.sigEOFC = eofc
	b.sigTrace = trace
	b.sigCancel = cancel
}

// caller must hold b.sigMu.
func (b *body) sigCondfnLocked(err error) error {
	if b.sigDone {
		return err
	}
	b.sigDone = true
	if b.sigWaitForBodyRead == nil && !b.sigDirect {
		return err
	}
	if err == io.EOF {
		if b.sigDirect {
			if b.sigStopCtx != nil {
				b.sigStopCtx()
			}
			if b.sigCancel != nil {
				b.sigCancel(errRequestDone)
			}
			if b.sigDirectAlive {
				idleErr, alive := b.sigPC.finishIdleConn(b.sigTrace)
				if alive && idleErr == nil {
					if b.sigWaitForBodyRead != nil {
						b.sigWaitForBodyRead <- bodyReadEOFDirectAlive
					} else {
						b.sigPC.t.poolArmPromoteTimer()
					}
					return err
				}
			}
			if b.sigWaitForBodyRead != nil {
				b.sigWaitForBodyRead <- bodyReadEOFDirectDead
			} else {
				b.sigPC.CloseWithError(errDirectConnClosed)
			}
			return err
		}
		b.sigWaitForBodyRead <- bodyReadEOF
		<-b.sigEOFC // see comment above eofc declaration in transport.go
	} else {
		if b.sigStopCtx != nil {
			b.sigStopCtx()
		}
		if b.sigWaitForBodyRead != nil {
			b.sigWaitForBodyRead <- bodyReadError
		} else if b.sigDirect && b.sigPC != nil {
			closeErr := err
			if closeErr == nil {
				closeErr = errDirectBodyClosedEarly
			}
			b.sigPC.CloseWithError(closeErr)
		}
		if err != nil && b.sigPC != nil {
			if cerr := b.sigPC.canceled(); cerr != nil {
				return cerr
			}
		}
	}
	return err
}

// ErrBodyReadAfterClose is returned when reading a [Request] or [Response]
// Body after the body has been closed. This typically happens when the body is
// read after an HTTP [Handler] calls WriteHeader or Write on its
// [ResponseWriter].
var ErrBodyReadAfterClose = errors.New("http: invalid Read on closed Body")

func (b *body) Read(p []byte) (n int, err error) {
	if b == nil {
		return 0, io.EOF
	}
	if b.sigAttached {
		b.sigMu.Lock()
		closed, rerr := b.sigClosed, b.sigRerr
		b.sigMu.Unlock()
		if closed {
			return 0, errReadOnClosedResBody
		}
		if rerr != nil {
			return 0, rerr
		}
		b.mu.Lock()
		var sawErr error
		if b.closed {
			err = ErrBodyReadAfterClose
		} else {
			n, err = b.readLocked(p)
			sawErr = err
		}
		b.mu.Unlock()
		if sawErr != nil {
			b.sigMu.Lock()
			if b.sigRerr == nil {
				b.sigRerr = sawErr
			}
			err = b.sigCondfnLocked(sawErr)
			b.sigMu.Unlock()
		}
		return n, err
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.closed {
		return 0, ErrBodyReadAfterClose
	}
	return b.readLocked(p)
}

// Must hold b.mu.
func (b *body) readLocked(p []byte) (n int, err error) {
	if b.sawEOF {
		return 0, io.EOF
	}
	n, err = b.src.Read(p)

	if err == io.EOF {
		b.sawEOF = true
		// Chunked case. Read the trailer.
		if b.hdr != nil {
			if e := b.readTrailer(); e != nil {
				err = e
				// Something went wrong in the trailer, we must not allow any
				// further reads of any kind to succeed from body, nor any
				// subsequent requests on the server connection. See
				// golang.org/issue/12027
				b.sawEOF = false
				b.closed = true
			}
			b.hdr = nil
		} else {
			// If the server declared the Content-Length, our body is a LimitedReader
			// and we need to check whether this EOF arrived early.
			if lr, ok := b.src.(*io.LimitedReader); ok && lr.N > 0 {
				err = io.ErrUnexpectedEOF
			}
		}
	}

	// If we can return an EOF here along with the read data, do
	// so. This is optional per the io.Reader contract, but doing
	// so helps the HTTP transport code recycle its connection
	// earlier (since it will see this EOF itself), even if the
	// client doesn't do future reads or Close.
	if err == nil && n > 0 {
		if lr, ok := b.src.(*io.LimitedReader); ok && lr.N == 0 {
			err = io.EOF
			b.sawEOF = true
		}
	}

	if b.sawEOF && b.onHitEOF != nil {
		b.onHitEOF.onBodyHitEOF()
	}

	return n, err
}

var singleCRLF = []byte("\r\n")

func seeUpcomingDoubleCRLF(r *bufio.Reader) error {
	scanned := 0
	cr := false
	invalid := false
	for peekSize := max(4, r.Buffered()); ; {
		// This loop stops when Peek returns an error,
		// which it does when r's buffer has been filled.
		buf, err := r.Peek(peekSize)
		for i := scanned; i < len(buf); i++ {
			c := buf[i]
			if !invalid {
				if cr {
					if c == '\n' {
						cr = false
					} else {
						invalid = true
					}
				} else {
					if c == '\r' {
						cr = true
					} else if c == '\n' {
						invalid = true
					}
				}
			}
			if i >= 3 && c == '\n' && buf[i-1] == '\r' && buf[i-2] == '\n' && buf[i-3] == '\r' {
				if invalid || cr {
					return errors.New("http: invalid trailer")
				}
				return nil
			}
		}
		scanned = len(buf)
		if err != nil {
			break
		}
		peekSize = max(scanned+1, r.Buffered())
	}
	return errors.New("http: suspiciously long trailer after chunked body")
}

var errTrailerEOF = errors.New("http: unexpected EOF reading trailer")

func (b *body) readTrailer() error {
	// The common case, since nobody uses trailers.
	buf, err := b.r.Peek(2)
	if bytes.Equal(buf, singleCRLF) {
		b.r.Discard(2)
		return nil
	}
	if len(buf) < 2 {
		return errTrailerEOF
	}
	if err != nil {
		return err
	}

	// Make sure there's a header terminator coming up, to prevent
	// a DoS with an unbounded size Trailer. It's not easy to
	// slip in a LimitReader here, as textproto.NewReader requires
	// a concrete *bufio.Reader. Also, we can't get all the way
	// back up to our conn's LimitedReader that *might* be backing
	// this bufio.Reader. Instead, a hack: we iteratively Peek up
	// to the bufio.Reader's max size, looking for a double CRLF.
	// This limits the trailer to the underlying buffer size, typically 4kB.
	if err := seeUpcomingDoubleCRLF(b.r); err != nil {
		return err
	}

	hdr, err := readMIMEHeader(textproto.NewReader(b.r), math.MaxInt64, b.maxTrailerHeaders)
	if err != nil {
		if err == io.EOF {
			return errTrailerEOF
		}
		return err
	}
	// When we are automatically draining a response body, let the trailer
	// still be parsed above (so connection can be reused). However, do not
	// actually populate b.hdr.Trailer. Doing so is racy as we do not own b.hdr
	// anymore when automatic draining occurs.
	if b.dropTrailer {
		return nil
	}
	switch rr := b.hdr.(type) {
	case *Request:
		mergeSetHeader(&rr.Trailer, Header(hdr))
	case *Response:
		mergeSetHeader(&rr.Trailer, Header(hdr))
	}
	return nil
}

func mergeSetHeader(dst *Header, src Header) {
	if *dst == nil {
		*dst = src
		return
	}
	maps.Copy(*dst, src)
}

func (b *body) discardTrailer() {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.dropTrailer = true
}

// unreadDataSizeLocked returns the number of bytes of unread input.
// It returns -1 if unknown.
// b.mu must be held.
func (b *body) unreadDataSizeLocked() int64 {
	if lr, ok := b.src.(*io.LimitedReader); ok {
		return lr.N
	}
	return -1
}

var (
	errDirectConnClosed      = errors.New("http: close after reply")
	errDirectBodyClosedEarly = errors.New("http: body closed before EOF")
)

func (b *body) Close() error {
	if b == nil {
		return nil
	}
	if b.sigAttached {
		b.sigMu.Lock()
		if b.sigClosed {
			b.sigMu.Unlock()
			return nil
		}
		b.sigClosed = true
		if !b.sigDone && b.sigRerr == nil {
			b.sigDone = true
			waitCh, eofc := b.sigWaitForBodyRead, b.sigEOFC
			b.sigMu.Unlock()
			if waitCh != nil {
				waitCh <- bodyReadClosedEarly
				<-eofc // will be closed by deferred call at the end of readLoop
			} else if b.sigDirect && b.sigPC != nil {
				if b.sigStopCtx != nil {
					b.sigStopCtx()
				}
				pc := b.sigPC
				trace := b.sigTrace
				tryDrain := b.sigDirectAlive && (pc.isClientConn || !pc.t.closeConnsOnIdle())
				if tryDrain {
					if resp, ok := b.hdr.(*Response); ok && resp.ContentLength > maxPostCloseReadBytes {
						tryDrain = false
					} else {
						b.mu.Lock()
						unread := b.unreadDataSizeLocked()
						b.mu.Unlock()
						if unread > maxPostCloseReadBytes {
							tryDrain = false
						}
					}
				}
				if tryDrain {
					b.discardTrailer()
					go pc.drainDirectAndFinish(b, trace)
				} else {
					pc.CloseWithError(errDirectBodyClosedEarly)
				}
			}
			return nil
		}
		if b.sigRerr != nil && b.sigRerr != io.EOF {
			// Read already returned this error and readLoop gave up the
			// connection. Draining would only read the same error again.
			b.sigMu.Unlock()
			return nil
		}
		err := b.closeInner()
		err = b.sigCondfnLocked(err)
		b.sigMu.Unlock()
		return err
	}
	return b.closeInner()
}

func (b *body) closeInner() error {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.closed {
		return nil
	}
	var err error
	switch {
	case b.sawEOF:
		// Already saw EOF, so no need going to look for it.
	case b.hdr == nil && b.closing:
		// no trailer and closing the connection next.
		// no point in reading to EOF.
	case b.doEarlyClose:
		// Read up to maxPostHandlerReadBytes bytes of the body, looking
		// for EOF (and trailers), so we can re-use this connection.
		if lr, ok := b.src.(*io.LimitedReader); ok && lr.N > maxPostHandlerReadBytes {
			// There was a declared Content-Length, and we have more bytes remaining
			// than our maxPostHandlerReadBytes tolerance. So, give up.
		} else {
			var n int64
			// Consume the body, or, which will also lead to us reading
			// the trailer headers after the body, if present.
			n, err = io.CopyN(io.Discard, bodyLocked{b}, maxPostHandlerReadBytes+1)
			if err == io.EOF && n <= maxPostHandlerReadBytes {
				b.sawEOF = true
				// Reaching the end of the body is the expected
				// outcome here, not an error to report to the caller.
				err = nil
			}
		}
	default:
		// Fully consume the body, which will also lead to us reading
		// the trailer headers after the body, if present.
		_, err = io.Copy(io.Discard, bodyLocked{b})
	}
	b.closed = true
	return err
}

func (b *body) consumedEntireBody() bool {
	if b == nil {
		return true
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.sawEOF
}

// bodyRemains reports whether future Read calls might
// yield data.
func (b *body) bodyRemains() bool {
	if b == nil {
		return false
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	return !b.sawEOF
}

func (b *body) registerOnHitEOF(fn eofListener) {
	if b == nil {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	b.onHitEOF = fn
}

// bodyDrainReader reads from the underlying *body during transport body draining,
// bypassing HTTP/1 transport close/EOF signaling.
type bodyDrainReader struct {
	b *body
}

func (bd bodyDrainReader) Read(p []byte) (int, error) {
	b := bd.b
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.closed {
		return 0, ErrBodyReadAfterClose
	}
	return b.readLocked(p)
}

// bodyLocked is an io.Reader reading from a *body when its mutex is
// already held.
type bodyLocked struct {
	b *body
}

func (bl bodyLocked) Read(p []byte) (n int, err error) {
	if bl.b.closed {
		return 0, ErrBodyReadAfterClose
	}
	return bl.b.readLocked(p)
}

var httplaxcontentlength = godebug.New("httplaxcontentlength")

// parseContentLength checks that the header is valid and then trims whitespace.
// It returns the parsed header value or an error.
//
// When GODEBUG=httplaxcontentlength=1, it returns -1 for an empty Content-Length value.
func parseContentLength(contentLength []string) (string, int64, error) {
	if len(contentLength) == 0 {
		return "", -1, nil
	}

	// RFC 9112 6.3 item 5: Accept multiple Content-Length header values
	// if they are all identical.
	//
	// To be fully RFC-compliant, we should accept identical,
	// comma-separated Content-Length values here.
	//
	// Not doing so doesn't seem to have been a problem in the ~decade
	// since the deduplication being added (see #16490) and this comment
	// being written, so we would need a very good reason to change this now.
	cl := textproto.TrimString(contentLength[0])
	for _, ct := range contentLength[1:] {
		if cl != textproto.TrimString(ct) {
			return "", 0, errTooManyContentLengths
		}
	}

	// The Content-Length must be a valid numeric value.
	// See: https://www.rfc-editor.org/info/rfc9110/#section-8.6
	if cl == "" {
		if httplaxcontentlength.Value() == "1" {
			httplaxcontentlength.IncNonDefault()
			return "", -1, nil
		}
		return "", 0, badStringError("invalid empty Content-Length", cl)
	}
	n, err := strconv.ParseUint(cl, 10, 63)
	if err != nil {
		return "", 0, badStringError("bad Content-Length", cl)
	}
	return cl, int64(n), nil
}

// finishAsyncByteRead finishes reading the 1-byte sniff
// from the ContentLength==0, Body!=nil case.
type finishAsyncByteRead struct {
	ch <-chan readResult
}

func (fr finishAsyncByteRead) Read(p []byte) (n int, err error) {
	if len(p) == 0 {
		return
	}
	rres := <-fr.ch
	n, err = rres.n, rres.err
	if n == 1 {
		p[0] = rres.b
	}
	if err == nil {
		err = io.EOF
	}
	return
}

var nopCloserType = reflect.TypeOf(io.NopCloser(nil))
var nopCloserWriterToType = reflect.TypeOf(io.NopCloser(struct {
	io.Reader
	io.WriterTo
}{}))

// unwrapNopCloser return the underlying reader and true if r is a NopCloser
// else it return false.
func unwrapNopCloser(r io.Reader) (underlyingReader io.Reader, isNopCloser bool) {
	switch reflect.TypeOf(r) {
	case nopCloserType, nopCloserWriterToType:
		return reflect.ValueOf(r).Field(0).Interface().(io.Reader), true
	default:
		return nil, false
	}
}

// isKnownInMemoryReader reports whether r is a type known to not
// block on Read. Its caller uses this as an optional optimization to
// send fewer TCP packets.
func isKnownInMemoryReader(r io.Reader) bool {
	if rtb, ok := r.(*readTrackingBody); ok {
		r = rtb.ReadCloser
	}
	switch r.(type) {
	case *bytes.Reader, *bytes.Buffer, *strings.Reader:
		return true
	}
	if u, ok := unwrapNopCloser(r); ok {
		switch u.(type) {
		case *bytes.Reader, *bytes.Buffer, *strings.Reader:
			return true
		}
		return isKnownInMemoryReader(u)
	}
	return false
}

// bufioFlushWriter is an io.Writer wrapper that flushes all writes
// on its wrapped writer if it's a *bufio.Writer.
type bufioFlushWriter struct{ w io.Writer }

func (fw bufioFlushWriter) Write(p []byte) (n int, err error) {
	n, err = fw.w.Write(p)
	if bw, ok := fw.w.(*bufio.Writer); n > 0 && ok {
		ferr := bw.Flush()
		if ferr != nil && err == nil {
			err = ferr
		}
	}
	return
}
