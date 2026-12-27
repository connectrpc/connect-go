// Copyright 2021-2026 The Connect Authors
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//      http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package connecthttp

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"sync"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	"connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/internal/assert"
	"connectrpc.com/connect/v2/internal/bufferpool"
	"connectrpc.com/connect/v2/internal/memhttp/memhttptest"
)

// TestHTTPCallGetBody tests that the client is able to retry requests on
// connection close errors. It will initialize a closing handler and ensure
// http.Request.GetBody is successfully called to replay the request.
func TestHTTPCallGetBody(t *testing.T) {
	t.Parallel()
	handler := http.HandlerFunc(func(responseWriter http.ResponseWriter, request *http.Request) {
		// The "Connection: close" header is turned into a GOAWAY frame by the http2 server.
		responseWriter.Header().Add("Connection", "close")
		_, _ = io.Copy(responseWriter, request.Body)
		_ = request.Body.Close()
	})
	// Must use httptest for this test.
	server := httptest.NewUnstartedServer(handler)
	svrProtos := new(http.Protocols)
	svrProtos.SetHTTP1(true)
	svrProtos.SetUnencryptedHTTP2(true)
	server.Config.Protocols = svrProtos
	server.Start()
	t.Cleanup(server.Close)

	clientProtos := new(http.Protocols)
	clientProtos.SetUnencryptedHTTP2(true)
	client := server.Client()
	transport, ok := client.Transport.(*http.Transport)
	assert.True(t, ok)
	transport.Protocols = clientProtos

	serverURL, _ := url.Parse(server.URL)
	errGetBodyCalled := errors.New("getBodyCalled") // sentinel error
	caller := func(size int) error {
		call := newDuplexHTTPCall(
			t.Context(),
			client,
			serverURL,
			connect.StreamTypeUnary,
			http.Header{},
		)
		getBodyCalled := false
		call.onRequestSend = func(*http.Request) {
			getBody := call.request.GetBody
			call.request.GetBody = func() (io.ReadCloser, error) {
				getBodyCalled = true
				rdcloser, err := getBody()
				assert.Nil(t, err)
				return rdcloser, err
			}
		}
		// SetValidateResponse must be set.
		call.SetValidateResponse(func(*http.Response) *connect.Error {
			return nil
		})
		buf := bufferpool.Get()
		defer bufferpool.Put(buf)
		buf.Write(make([]byte, size))
		err := call.Send(buf.Bytes())
		assert.Nil(t, err)
		assert.Nil(t, call.CloseWrite())
		buf.Reset()
		_, err = io.Copy(buf, call)
		assert.Nil(t, err)
		assert.Equal(t, buf.Len(), size)
		if getBodyCalled {
			return errGetBodyCalled
		}
		return nil
	}
	type work struct {
		size int
		errs chan error
	}
	numWorkers := 2
	workChan := make(chan work)
	wg := sync.WaitGroup{}
	wg.Add(numWorkers)
	for range numWorkers {
		go func() {
			for work := range workChan {
				work.errs <- caller(work.size)
			}
			wg.Done()
		}()
	}
	for i, gotGetBody := 0, false; !gotGetBody; i++ {
		errs := make([]chan error, numWorkers)
		for i := range numWorkers {
			errs[i] = make(chan error, 1)
			workChan <- work{size: 512, errs: errs[i]}
		}
		t.Log("waiting", i)
		for _, errChan := range errs {
			if err := <-errChan; err != nil {
				if errors.Is(err, errGetBodyCalled) {
					gotGetBody = true
				} else {
					t.Fatal(err)
				}
			}
		}
	}
	close(workChan)
	wg.Wait()
}

// TestPayloadCloser tests that a unary request body can be replayed, and that
// Release keeps the unread bytes after the caller reuses its buffer.
func TestPayloadCloser(t *testing.T) {
	t.Parallel()
	const message = "hello world"
	send := func(t *testing.T, data []byte, client payloadTestClient) *http.Request {
		t.Helper()
		call := newDuplexHTTPCall(t.Context(), client, &url.URL{}, connect.StreamTypeUnary, http.Header{})
		call.SetValidateResponse(func(*http.Response) *connect.Error { return nil })
		t.Cleanup(func() { assert.Nil(t, call.CloseRead()) })
		assert.Nil(t, call.Send(data))
		assert.Nil(t, call.CloseWrite())
		return call.request
	}
	getBody := func(t *testing.T, req *http.Request) io.ReadCloser {
		t.Helper()
		body, err := req.GetBody()
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { assert.Nil(t, body.Close()) })
		return body
	}
	read := func(t *testing.T, body io.Reader, want string) {
		t.Helper()
		got, err := io.ReadAll(body)
		assert.Nil(t, err)
		assert.Equal(t, string(got), want)
	}
	t.Run("interleaved", func(t *testing.T) {
		t.Parallel()
		send(t, []byte(message), func(req *http.Request) {
			read(t, io.LimitReader(req.Body, 6), "hello ")
			first := getBody(t, req)
			read(t, io.LimitReader(first, 2), "he")
			second := getBody(t, req)
			read(t, req.Body, "world")
			read(t, second, message)
			read(t, first, "llo world")
		})
	})
	t.Run("concurrent", func(t *testing.T) {
		t.Parallel()
		send(t, []byte(message), func(req *http.Request) {
			bodies := []io.ReadCloser{req.Body, getBody(t, req), getBody(t, req)}
			// Every reader must start before any reader finishes.
			var started, done sync.WaitGroup
			started.Add(len(bodies))
			for _, body := range bodies {
				done.Go(func() {
					read(t, io.LimitReader(body, 2), "he")
					started.Done()
					started.Wait()
					read(t, body, "llo world")
				})
			}
			done.Wait()
		})
	})
	for _, test := range []struct {
		name    string
		offsets []int // original, then each copy
		suffix  string
	}{
		{"original_only", []int{6}, "world"},
		{"unread_copy", []int{6, len(message), 0}, message},
		{"partial_copies", []int{6, 2, 4}, "llo world"},
		{"original_behind", []int{2, 6, len(message)}, "llo world"},
		{"all_read", []int{len(message), len(message), len(message)}, ""},
	} {
		t.Run("release/"+test.name, func(t *testing.T) {
			t.Parallel()
			data := []byte(message)
			var bodies []io.ReadCloser
			req := send(t, data, func(req *http.Request) {
				bodies = append(bodies, req.Body)
				for range test.offsets[1:] {
					bodies = append(bodies, getBody(t, req))
				}
				for i, offset := range test.offsets {
					read(t, io.LimitReader(bodies[i], int64(offset)), message[:offset])
				}
			})
			clear(data) // The caller can reuse the buffer as soon as Send returns.
			payload, ok := req.Body.(*payloadCloser)
			assert.True(t, ok)
			assert.Nil(t, payload.copies)
			assert.Equal(t, string(payload.data), test.suffix)
			if test.suffix == "" {
				assert.Nil(t, payload.data)
				assert.Zero(t, payload.offset)
			}
			body, err := req.GetBody()
			assert.ErrorIs(t, err, errPayloadReleased)
			assert.Nil(t, body)
			for i, offset := range test.offsets {
				read(t, bodies[i], message[offset:])
			}
			payload.Release() // Releasing again must leave the detached data alone.
			assert.Equal(t, string(payload.data), test.suffix)
		})
	}
	t.Run("write_to", func(t *testing.T) {
		t.Parallel()
		send(t, []byte(message), func(req *http.Request) {
			for _, body := range []io.ReadCloser{req.Body, getBody(t, req)} {
				writer, ok := body.(io.WriterTo)
				if !assert.True(t, ok) {
					return
				}
				read(t, io.LimitReader(body, 6), "hello ")
				n, err := writer.WriteTo(shortWriter{})
				assert.ErrorIs(t, err, io.ErrShortWrite)
				assert.Equal(t, n, 1)
				var dst bytes.Buffer
				n, err = writer.WriteTo(&dst)
				assert.Nil(t, err)
				assert.Equal(t, n, 4)
				assert.Equal(t, dst.String(), "orld")
				n, err = writer.WriteTo(errWriter{io.ErrClosedPipe})
				assert.Nil(t, err)
				assert.Zero(t, n)
			}
		})
	})
}

type payloadTestClient func(*http.Request)

func (c payloadTestClient) Do(req *http.Request) (*http.Response, error) {
	c(req)
	return &http.Response{StatusCode: http.StatusOK, Body: http.NoBody}, nil
}

type shortWriter struct{}

func (shortWriter) Write(data []byte) (int, error) {
	return min(1, len(data)), nil
}

// TestUnaryRedirectBeforeBodyRead reproduces #1146. The server redirects
// before reading the body, while the original transport is still sending it.
func TestUnaryRedirectBeforeBodyRead(t *testing.T) {
	t.Parallel()
	want := bytes.Repeat([]byte("0123456789abcdef"), 1<<16) // 1 MiB
	for _, test := range []struct {
		name  string
		path  string
		early bool
	}{
		{name: "temporary", path: "/redirect"},
		{name: "permanent", path: "/permanent"},
		{name: "chain", path: "/chain"},
		{name: "early_response", path: "/redirect", early: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
				assert.Equal(t, req.Proto, "HTTP/1.1")
				assert.Equal(t, req.Method, http.MethodPost)
				switch req.URL.Path {
				case "/chain":
					http.Redirect(w, req, "/redirect", http.StatusTemporaryRedirect)
				case "/redirect":
					http.Redirect(w, req, "/target", http.StatusTemporaryRedirect)
				case "/permanent":
					http.Redirect(w, req, "/target", http.StatusPermanentRedirect)
				case "/target":
					if test.early {
						controller := http.NewResponseController(w)
						assert.Nil(t, controller.EnableFullDuplex())
						assert.Nil(t, controller.Flush())
					}
					got, err := io.ReadAll(req.Body)
					assert.Nil(t, err)
					assert.Equal(t, len(got), len(want))
					assert.True(t, bytes.Equal(got, want))
					_, _ = w.Write([]byte("ok"))
				}
			}))
			t.Cleanup(server.Close)
			serverURL, err := url.Parse(server.URL + test.path)
			assert.Nil(t, err)
			ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
			t.Cleanup(cancel)
			for range 3 {
				// Once GetBody has returned, let the first transport read a
				// chunk before the redirected request starts sending.
				redirected := make(chan struct{})
				read := make(chan struct{})
				reused := make(chan struct{})
				client := server.Client()
				client.CheckRedirect = func(req *http.Request, via []*http.Request) error {
					if len(via) == 1 {
						close(redirected)
						select {
						case <-read:
						case <-ctx.Done():
							return ctx.Err()
						}
					}
					if test.early {
						// Keep the replay unread until Send returns the buffer.
						req.Body = &delayedBody{ReadCloser: req.Body, ready: reused, done: ctx.Done()}
					}
					return nil
				}
				call := newDuplexHTTPCall(ctx, client, serverURL, connect.StreamTypeUnary, http.Header{})
				call.onRequestSend = func(req *http.Request) {
					req.Body = &delayedBody{ReadCloser: req.Body, ready: redirected, read: read, done: ctx.Done()}
				}
				call.SetValidateResponse(func(*http.Response) *connect.Error { return nil })
				t.Cleanup(func() { assert.Nil(t, call.CloseRead()) })
				data := bytes.Clone(want)
				err := call.Send(data)
				clear(data)
				close(reused)
				assert.Nil(t, err)
				assert.Nil(t, call.CloseWrite())
				status, err := call.ResponseStatusCode()
				if !assert.Nil(t, err) {
					return
				}
				assert.Equal(t, status, http.StatusOK)
				body, err := io.ReadAll(call)
				assert.Nil(t, err)
				assert.Equal(t, string(body), "ok")
			}
		})
	}
}

// delayedBody pauses the transport at its first read and optionally signals
// when that read completes.
type delayedBody struct {
	io.ReadCloser

	ready <-chan struct{}
	read  chan struct{}
	done  <-chan struct{}
}

func (b *delayedBody) Read(dst []byte) (int, error) {
	select {
	case <-b.ready:
	case <-b.done:
		return 0, context.Canceled
	}
	n, err := b.ReadCloser.Read(dst)
	if b.read != nil {
		close(b.read)
		b.read = nil
	}
	return n, err
}

// TestUnaryRequestBodyAfterEarlyResponse tests that a unary request body is
// sent in full when the server responds before reading it. Send returns once
// the response headers arrive, while net/http may still be writing the body.
func TestUnaryRequestBodyAfterEarlyResponse(t *testing.T) {
	t.Parallel()
	// Large enough that the body doesn't fit in socket buffers, so the
	// transport is still writing it when the response arrives.
	const size = 32 << 20
	sent := make(chan struct{})
	received := make(chan int64, 1)
	handler := http.HandlerFunc(func(responseWriter http.ResponseWriter, request *http.Request) {
		controller := http.NewResponseController(responseWriter)
		assert.Nil(t, controller.EnableFullDuplex())
		_, _ = responseWriter.Write([]byte("early"))
		assert.Nil(t, controller.Flush())
		<-sent
		n, _ := io.Copy(io.Discard, request.Body)
		received <- n
	})
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	serverURL, err := url.Parse(server.URL)
	assert.Nil(t, err)

	call := newDuplexHTTPCall(
		t.Context(),
		server.Client(),
		serverURL,
		connect.StreamTypeUnary,
		http.Header{},
	)
	call.SetValidateResponse(func(*http.Response) *connect.Error { return nil })
	err = call.Send(make([]byte, size))
	assert.Nil(t, err)
	close(sent)
	assert.Nil(t, call.CloseWrite())
	body, err := io.ReadAll(call)
	assert.Nil(t, err)
	assert.Equal(t, string(body), "early")
	assert.Equal(t, <-received, size)
}

// TestDuplexHTTPCallSendCloseWriteNoNilDeref is a regression test for a nil
// pointer dereference in duplexHTTPCall when Send and CloseWrite are invoked
// concurrently on a client-streaming call.
//
// The failure mode: Send previously initialised requestBodyWriter only in
// the branch that won the CompareAndSwap of requestSent. CloseWrite could
// win the same CAS first and return without ever initialising the pipe; a
// subsequent Send then observed isFirst=false, skipped the setup, and ran
// payload.WriteTo(d.requestBodyWriter) with requestBodyWriter == nil,
// crashing at io.(*PipeWriter).Write.
//
// Concurrent Send and CloseWrite are explicitly expected to be safe (see
// the "This runs concurrently with Write and CloseWrite" comment on
// duplexHTTPCall.makeRequest), so the nil-deref is a bug in duplexHTTPCall.
//
// With the fix, requestBodyWriter is initialised in newDuplexHTTPCall for
// client-streaming and bidi calls and is therefore never observable as nil.
// This test provokes the bad ordering directly by calling Send after
// CloseWrite.
func TestDuplexHTTPCallSendCloseWriteNoNilDeref(t *testing.T) {
	t.Parallel()
	handler := http.HandlerFunc(func(responseWriter http.ResponseWriter, request *http.Request) {
		// Drain the request body so Send on the client side doesn't block.
		_, _ = io.Copy(io.Discard, request.Body)
		_ = request.Body.Close()
		responseWriter.WriteHeader(http.StatusOK)
	})
	server := memhttptest.NewServer(t, handler)
	serverURL, err := url.Parse(server.URL())
	assert.Nil(t, err)
	call := newDuplexHTTPCall(
		t.Context(),
		server.Client(),
		serverURL,
		connect.StreamTypeClient,
		http.Header{},
	)
	call.SetValidateResponse(func(*http.Response) *connect.Error { return nil })

	// CloseWrite wins the CAS on requestSent, so the late Send observes
	// isFirst=false and - in the buggy implementation - reads
	// requestBodyWriter==nil and nil-derefs. With the fix, Send reports the
	// closed request body as io.EOF.
	assert.Nil(t, call.CloseWrite())
	err = call.Send([]byte{1})
	assert.ErrorIs(t, err, io.EOF)
	_ = call.CloseRead()
}

// TestBlockUntilResponseReadyRespectsContext is a regression test for
// BlockUntilResponseReady not selecting on d.ctx.Done(). Go's HTTP/2
// transport has known issues where Do() can block after context
// cancellation (e.g. golang/go#48908, golang/go#43989). When this
// happens, callers such as CloseAndReceive block indefinitely.
func TestBlockUntilResponseReadyRespectsContext(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
		defer cancel()

		serverURL, err := url.Parse("http://localhost:0")
		assert.Nil(t, err)

		call := newDuplexHTTPCall(
			ctx,
			newHangingHTTPClient(t),
			serverURL,
			connect.StreamTypeClient,
			http.Header{},
		)
		call.SetValidateResponse(func(*http.Response) *connect.Error { return nil })

		err = call.Send([]byte("hello"))
		assert.Nil(t, err)
		assert.Nil(t, call.CloseWrite())

		<-ctx.Done()

		done := make(chan error, 1)
		go func() {
			_, err := call.blockUntilResponseReady()
			done <- err
		}()
		synctest.Wait()
		select {
		case err := <-done:
			assert.NotNil(t, err)
			assert.Equal(t, connect.CodeDeadlineExceeded, connect.CodeOf(err))
		default:
			t.Error("BlockUntilResponseReady did not return after context expiry")
		}
	})
}

func TestAwaitResponseRespectsContext(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		serverURL, err := url.Parse("http://localhost:0")
		assert.Nil(t, err)

		call := newDuplexHTTPCall(
			ctx,
			newHangingHTTPClient(t),
			serverURL,
			connect.StreamTypeClient,
			http.Header{},
		)
		call.SetValidateResponse(func(*http.Response) *connect.Error { return nil })

		err = call.Send([]byte("hello"))
		assert.Nil(t, err)
		assert.Nil(t, call.CloseWrite())

		cancel()

		done := make(chan bool, 1)
		go func() {
			done <- call.awaitResponse()
		}()
		synctest.Wait()
		select {
		case ready := <-done:
			assert.False(t, ready)
		default:
			t.Error("awaitResponse did not return after context cancellation")
		}
	})
}

func TestWriteSenderClientDisconnected(t *testing.T) {
	t.Parallel()
	for _, writeErr := range []error{
		os.NewSyscallError("write", syscall.EPIPE),
		os.NewSyscallError("write", syscall.ECONNRESET),
		errors.New(clientDisconnectedMessage),
		errors.New(streamClosedMessage),
	} {
		t.Run(writeErr.Error(), func(t *testing.T) {
			t.Parallel()
			sender := writeSender{writer: errWriter{writeErr}}
			err := sender.Send([]byte("payload"))
			assert.Equal(t, connect.CodeOf(err), connect.CodeCanceled)
			assert.ErrorIs(t, err, writeErr)
		})
	}
	t.Run("other", func(t *testing.T) {
		t.Parallel()
		writeErr := errors.New("other")
		sender := writeSender{writer: errWriter{writeErr}}
		err := sender.Send([]byte("payload"))
		_, ok := asError(err)
		assert.False(t, ok)
		assert.ErrorIs(t, err, writeErr)
	})
}

// hangingHTTPClient simulates Do() not returning promptly after context
// cancellation, as can happen with Go's HTTP/2 transport. Do returns only
// when the test cleans up, so the goroutine doesn't outlive a synctest
// bubble.
type hangingHTTPClient struct {
	release chan struct{}
}

func newHangingHTTPClient(t *testing.T) *hangingHTTPClient {
	t.Helper()
	client := &hangingHTTPClient{release: make(chan struct{})}
	t.Cleanup(func() { close(client.release) })
	return client
}

func (c *hangingHTTPClient) Do(req *http.Request) (*http.Response, error) {
	_, _ = io.Copy(io.Discard, req.Body)
	<-c.release
	return nil, errors.New("hangingHTTPClient released")
}

type errWriter struct {
	err error
}

func (w errWriter) Write([]byte) (int, error) {
	return 0, w.err
}
