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

package connecthttp_test

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	"connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connecthttp"
	"connectrpc.com/connect/v2/internal/assert"
	pingv1 "connectrpc.com/connect/v2/internal/gen/connect/ping/v1"
	"connectrpc.com/connect/v2/internal/gen/connect/ping/v1/pingv1connect"
	"connectrpc.com/connect/v2/internal/memhttp/memhttptest"
	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/reflect/protoregistry"
	"google.golang.org/protobuf/types/dynamicpb"
)

func TestNewClient_InitFailure(t *testing.T) {
	t.Parallel()
	client := pingv1connect.NewPingServiceClient(connect.NewClient(connecthttp.NewTransport(http.DefaultClient,
		"http://127.0.0.1:8080",
		// This triggers an error during initialization, so each call will short circuit returning an error.
		connecthttp.WithSendCompression("invalid"))),
	)
	validateExpectedError := func(t *testing.T, err error) {
		t.Helper()
		assert.NotNil(t, err)
		var connectErr *connect.Error
		assert.True(t, errors.As(err, &connectErr))
		assert.Equal(t, connectErr.Message(), `unknown compression "invalid"`)
	}

	t.Run("unary", func(t *testing.T) {
		t.Parallel()
		_, err := client.Ping(t.Context(), &pingv1.PingRequest{})
		validateExpectedError(t, err)
	})
	t.Run("bidi", func(t *testing.T) {
		t.Parallel()
		_, err := client.CumSum(t.Context())
		validateExpectedError(t, err)
	})
	t.Run("client_stream", func(t *testing.T) {
		t.Parallel()
		_, err := client.Sum(t.Context())
		validateExpectedError(t, err)
	})
	t.Run("server_stream", func(t *testing.T) {
		t.Parallel()
		_, err := client.CountUp(t.Context(), &pingv1.CountUpRequest{Number: 3})
		validateExpectedError(t, err)
	})
}

func TestNewClient_UnknownSendCodec(t *testing.T) {
	t.Parallel()
	client := pingv1connect.NewPingServiceClient(connect.NewClient(connecthttp.NewTransport(http.DefaultClient,
		"http://127.0.0.1:8080",
		// The codec is never registered with WithCodecs, so each call fails.
		connecthttp.WithSendCodec("invalid"))),
	)
	_, err := client.Ping(t.Context(), &pingv1.PingRequest{})
	assert.NotNil(t, err)
	var connectErr *connect.Error
	assert.True(t, errors.As(err, &connectErr))
	assert.Equal(t, connectErr.Code(), connect.CodeUnknown)
	assert.Equal(t, connectErr.Message(), `unknown codec "invalid"`)
}

func TestClientPeer(t *testing.T) {
	t.Parallel()
	mux := http.NewServeMux()
	srv := connect.NewServer()
	pingv1connect.RegisterPingServiceHandler(srv, pingServer{})
	connecthttp.Mount(mux, srv)
	server := memhttptest.NewServer(t, mux)

	run := func(t *testing.T, unaryHTTPMethod string, opts ...connecthttp.Option) {
		t.Helper()
		client := pingv1connect.NewPingServiceClient(connect.NewClient(
			connecthttp.NewTransport(server.Client(), server.URL(), opts...),
			assertPeerInterceptor(t),
		))
		t.Run("unary", func(t *testing.T) {
			ctx, _ := connect.NewClientContext(t.Context())
			_, err := client.Ping(ctx, &pingv1.PingRequest{})
			assert.Nil(t, err)
			clientInfo, _ := connecthttp.ClientInfoForContext(ctx)
			assert.Equal(t, unaryHTTPMethod, clientInfo.HTTPMethod())
			text := strings.Repeat(".", 256)
			r, err := client.Ping(t.Context(), &pingv1.PingRequest{Text: text})
			assert.Nil(t, err)
			assert.Equal(t, r.GetText(), text)
		})
		t.Run("client_stream", func(t *testing.T) {
			ctx := context.Background()
			clientStream, err := client.Sum(ctx)
			assert.Nil(t, err)
			t.Cleanup(func() {
				_, closeErr := clientStream.CloseAndReceive()
				assert.Nil(t, closeErr)
			})
			assert.Nil(t, clientStream.Send(&pingv1.SumRequest{}))
		})
		t.Run("server_stream", func(t *testing.T) {
			ctx := context.Background()
			serverStream, err := client.CountUp(ctx, &pingv1.CountUpRequest{Number: 1})
			assert.Nil(t, err)
			t.Cleanup(func() {
				assert.Nil(t, serverStream.Close())
			})
		})
		t.Run("bidi_stream", func(t *testing.T) {
			ctx := context.Background()
			bidiStream, err := client.CumSum(ctx)
			assert.Nil(t, err)
			t.Cleanup(func() {
				assert.Nil(t, bidiStream.CloseSend())
				assert.Nil(t, bidiStream.Close())
			})
			assert.Nil(t, bidiStream.Send(&pingv1.CumSumRequest{}))
		})
	}

	t.Run("connect", func(t *testing.T) {
		t.Parallel()
		run(t, http.MethodPost)
	})
	t.Run("connect+get", func(t *testing.T) {
		t.Parallel()
		run(t, http.MethodGet,
			connecthttp.WithHTTPGet(),
			connecthttp.WithSendCompression("gzip"),
		)
	})
	t.Run("grpc", func(t *testing.T) {
		t.Parallel()
		run(t, http.MethodPost, connecthttp.WithGRPC())
	})
	t.Run("grpcweb", func(t *testing.T) {
		t.Parallel()
		run(t, http.MethodPost, connecthttp.WithGRPCWeb())
	})
}

func TestClientInfoAfterCancel(t *testing.T) {
	t.Parallel()
	// The request is dispatched on a background goroutine. Receive returns as
	// soon as the context is done, so ClientInfo must be safe to read while
	// that goroutine is still running.
	release := make(chan struct{})
	t.Cleanup(func() { close(release) })
	httpClient := httpClientFunc(func(*http.Request) (*http.Response, error) {
		<-release
		return nil, errors.New("released")
	})
	client := connect.NewClient(connecthttp.NewTransport(httpClient, "http://localhost"))
	ctx, cancel := context.WithCancel(t.Context())
	ctx, _ = connect.NewClientContext(ctx)
	stream, err := client.CallClientStream(ctx, connect.Spec{
		StreamType: connect.StreamTypeClient,
		Procedure:  pingv1connect.PingServiceSumProcedure,
	})
	assert.Nil(t, err)
	assert.Nil(t, stream.SendHeaders())
	cancel()
	err = stream.Receive(&pingv1.SumResponse{})
	assert.Equal(t, connect.CodeOf(err), connect.CodeCanceled)
	clientInfo, ok := connecthttp.ClientInfoForContext(ctx)
	assert.True(t, ok)
	_ = clientInfo.HTTPMethod()
	_ = clientInfo.RequestURL()
	_ = clientInfo.ResponseStatus()
	_ = clientInfo.ResponseProto()
	_ = clientInfo.TLS()
}

func TestClientStreamCloseBeforeResponseHeaders(t *testing.T) {
	t.Parallel()
	// The handler never sends response headers. Close must abort the call
	// rather than wait for them, and unblock a pending Receive.
	specs := []connect.Spec{
		{StreamType: connect.StreamTypeClient, Procedure: pingv1connect.PingServiceSumProcedure},
		{StreamType: connect.StreamTypeBidi, Procedure: pingv1connect.PingServiceCumSumProcedure},
	}
	protocols := map[string][]connecthttp.Option{
		connect.ProtocolNameConnect: nil,
		connect.ProtocolNameGRPC:    {connecthttp.WithGRPC()},
		connect.ProtocolNameGRPCWeb: {connecthttp.WithGRPCWeb()},
	}
	for name, opts := range protocols {
		for _, spec := range specs {
			t.Run(name+"/"+spec.StreamType.String(), func(t *testing.T) {
				t.Parallel()
				synctest.Test(t, func(t *testing.T) {
					srv := connect.NewServer()
					srv.Register(connect.Method{
						Spec: spec,
						Handler: func(ctx context.Context, _ connect.Spec, _ connect.ServerStream) error {
							<-ctx.Done()
							return ctx.Err()
						},
					})
					mux := http.NewServeMux()
					connecthttp.Mount(mux, srv)
					server := memhttptest.NewServer(t, mux)
					client := connect.NewClient(connecthttp.NewTransport(server.Client(), server.URL(), opts...))
					stream, err := client.CallClientStream(t.Context(), spec)
					assert.Nil(t, err)
					assert.Nil(t, stream.SendHeaders())
					receiveDone := make(chan error, 1)
					go func() {
						receiveDone <- stream.Receive(&pingv1.SumResponse{})
					}()
					// The handler and Receive are both waiting on each other.
					synctest.Wait()
					closeDone := make(chan error, 1)
					go func() {
						closeDone <- stream.Close()
					}()
					synctest.Wait()
					select {
					case <-closeDone:
					default:
						t.Error("Close blocked waiting for response headers")
					}
					select {
					case err := <-receiveDone:
						assert.Equal(t, connect.CodeOf(err), connect.CodeCanceled)
					default:
						t.Error("Close didn't unblock a pending Receive")
					}
				})
			})
		}
	}
}

func clientCancelProtocols() map[string][]connecthttp.Option {
	return map[string][]connecthttp.Option{
		connect.ProtocolNameConnect: nil,
		connect.ProtocolNameGRPC:    {connecthttp.WithGRPC()},
		connect.ProtocolNameGRPCWeb: {connecthttp.WithGRPCWeb()},
	}
}

func TestClientStreamCancelUnblocksReceive(t *testing.T) {
	t.Parallel()
	// The handler answers one message and then waits for the next one, so the
	// client's send side stays open. Canceling the call's context must unblock
	// the client's pending Receive and end the RPC on the handler's side too.
	spec := connect.Spec{StreamType: connect.StreamTypeBidi, Procedure: pingv1connect.PingServiceCumSumProcedure}
	for name, opts := range clientCancelProtocols() {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				handlerDone := make(chan error, 1)
				srv := connect.NewServer()
				srv.Register(connect.Method{
					Spec: spec,
					Handler: func(_ context.Context, _ connect.Spec, stream connect.ServerStream) error {
						err := func() error {
							var req pingv1.CumSumRequest
							if err := stream.Receive(&req); err != nil {
								return err
							}
							if err := stream.Send(&pingv1.CumSumResponse{Sum: req.GetNumber()}); err != nil {
								return err
							}
							return stream.Receive(&req)
						}()
						handlerDone <- err
						return err
					},
				})
				mux := http.NewServeMux()
				connecthttp.Mount(mux, srv)
				server := memhttptest.NewServer(t, mux)
				client := connect.NewClient(connecthttp.NewTransport(server.Client(), server.URL(), opts...))
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				stream, err := client.CallClientStream(ctx, spec)
				assert.Nil(t, err)
				// Closing the stream releases the call if the assertions below fail.
				defer stream.Close()
				assert.Nil(t, stream.Send(&pingv1.CumSumRequest{Number: 1}))
				assert.Nil(t, stream.Receive(&pingv1.CumSumResponse{}))

				receiveDone := make(chan error, 1)
				go func() {
					receiveDone <- stream.Receive(&pingv1.CumSumResponse{})
				}()
				// The client's Receive and the handler's Receive now wait on each other.
				synctest.Wait()
				cancel()
				synctest.Wait()
				select {
				case err := <-receiveDone:
					assert.Equal(t, connect.CodeOf(err), connect.CodeCanceled)
				default:
					t.Fatal("canceling the context didn't unblock Receive")
				}
				select {
				case err := <-handlerDone:
					assert.NotNil(t, err)
				default:
					t.Error("the handler wasn't told that the client canceled")
				}
			})
		})
	}
}

func TestClientStreamCancelReleasesHTTP1RequestBody(t *testing.T) {
	t.Parallel()
	// HTTP/1.1 supports client streaming. The handler has sent its response
	// headers but is still reading the request, so the transport waits on the
	// idle request body. Canceling the call's context must end the request body
	// without a pending Receive or a later Close.
	spec := connect.Spec{StreamType: connect.StreamTypeClient, Procedure: pingv1connect.PingServiceSumProcedure}
	for name, opts := range map[string][]connecthttp.Option{
		connect.ProtocolNameConnect: nil,
		connect.ProtocolNameGRPCWeb: {connecthttp.WithGRPCWeb()},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				// An HTTP/1.1 handler isn't told when the client goes away while
				// it's reading, so the test ends it.
				release := make(chan struct{})
				defer close(release)
				srv := connect.NewServer()
				srv.Register(connect.Method{
					Spec: spec,
					Handler: func(_ context.Context, _ connect.Spec, stream connect.ServerStream) error {
						var req pingv1.SumRequest
						if err := stream.Receive(&req); err != nil {
							return err
						}
						if err := stream.SendHeaders(); err != nil {
							return err
						}
						<-release
						return nil
					},
				})
				mux := http.NewServeMux()
				connecthttp.Mount(mux, srv)
				server := memhttptest.NewServer(t, mux)
				httpClient := &http.Client{Transport: server.TransportHTTP1()}
				defer httpClient.CloseIdleConnections()
				requestBodyClosed := make(chan struct{})
				gotResponse := make(chan struct{})
				client := connect.NewClient(connecthttp.NewTransport(httpClientFunc(func(req *http.Request) (*http.Response, error) {
					req.Body = &closeSignalBody{ReadCloser: req.Body, closed: requestBodyClosed}
					res, err := httpClient.Do(req)
					if err == nil {
						close(gotResponse)
					}
					return res, err
				}), server.URL(), opts...))
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				stream, err := client.CallClientStream(ctx, spec)
				assert.Nil(t, err)
				// Closing the stream releases the call if the assertion below fails.
				defer stream.Close()
				assert.Nil(t, stream.Send(&pingv1.SumRequest{Number: 1}))
				<-gotResponse
				synctest.Wait()
				cancel()
				synctest.Wait()
				select {
				case <-requestBodyClosed:
				default:
					t.Error("canceling the context didn't end the request body")
				}
			})
		})
	}
}

func TestClientStreamCancelUnblocksFlowControl(t *testing.T) {
	t.Parallel()
	// The handler stops reading the request after it sends its first response,
	// so the client's sends fill the HTTP/2 flow control window and the
	// transport waits for window updates that never come. Canceling the call's
	// context must still unblock the client's blocked Send and pending Receive.
	spec := connect.Spec{StreamType: connect.StreamTypeBidi, Procedure: pingv1connect.PingServicePingProcedure}
	for name, opts := range clientCancelProtocols() {
		for _, receive := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/pending_receive=%t", name, receive), func(t *testing.T) {
				t.Parallel()
				synctest.Test(t, func(t *testing.T) {
					handlerDone := make(chan error, 1)
					srv := connect.NewServer()
					srv.Register(connect.Method{
						Spec: spec,
						Handler: func(ctx context.Context, _ connect.Spec, stream connect.ServerStream) error {
							if err := stream.Send(&pingv1.PingResponse{}); err != nil {
								return err
							}
							<-ctx.Done()
							handlerDone <- ctx.Err()
							return ctx.Err()
						},
					})
					mux := http.NewServeMux()
					connecthttp.Mount(mux, srv)
					server := memhttptest.NewServer(t, mux)
					client := connect.NewClient(connecthttp.NewTransport(server.Client(), server.URL(), opts...))
					ctx, cancel := context.WithCancel(t.Context())
					defer cancel()
					stream, err := client.CallClientStream(ctx, spec)
					assert.Nil(t, err)
					// Closing the stream releases the call if the assertions below fail.
					defer stream.Close()
					assert.Nil(t, stream.SendHeaders())
					assert.Nil(t, stream.Receive(&pingv1.PingResponse{}))

					var sent atomic.Int64
					sendDone := make(chan error, 1)
					go func() {
						msg := &pingv1.PingRequest{Text: strings.Repeat("x", 64*1024)}
						for {
							if err := stream.Send(msg); err != nil {
								sendDone <- err
								return
							}
							sent.Add(1)
						}
					}()
					receiveDone := make(chan error, 1)
					if receive {
						go func() {
							receiveDone <- stream.Receive(&pingv1.PingResponse{})
						}()
					}
					// The sends stop once they fill the flow control window.
					synctest.Wait()
					select {
					case err := <-sendDone:
						t.Fatalf("Send returned before the call was canceled: %v", err)
					default:
					}
					assert.True(t, sent.Load() > 0)
					cancel()
					synctest.Wait()
					select {
					case err := <-sendDone:
						assert.Equal(t, connect.CodeOf(err), connect.CodeCanceled)
					default:
						t.Error("canceling the context didn't unblock Send")
					}
					if receive {
						select {
						case err := <-receiveDone:
							assert.Equal(t, connect.CodeOf(err), connect.CodeCanceled)
						default:
							t.Error("canceling the context didn't unblock Receive")
						}
					}
					select {
					case err := <-handlerDone:
						assert.NotNil(t, err)
					default:
						t.Error("the handler wasn't told that the client canceled")
					}
				})
			})
		}
	}
}

func TestClientStreamEndedCallErrors(t *testing.T) {
	t.Parallel()
	// A call that ends while the client waits on the server, with the client's
	// send side open, fails with the code for why it ended, not with the
	// HTTP/2 error for the aborted stream.
	spec := connect.Spec{StreamType: connect.StreamTypeBidi, Procedure: pingv1connect.PingServiceCumSumProcedure}
	for name, opts := range clientCancelProtocols() {
		for _, testCase := range []struct {
			name string
			end  func(cancel context.CancelFunc, stream connect.ClientStream)
			code connect.Code
		}{
			{name: "cancel", end: func(cancel context.CancelFunc, _ connect.ClientStream) { cancel() }, code: connect.CodeCanceled},
			{name: "deadline", end: func(context.CancelFunc, connect.ClientStream) {}, code: connect.CodeDeadlineExceeded},
			{name: "close", end: func(_ context.CancelFunc, stream connect.ClientStream) { _ = stream.Close() }, code: connect.CodeCanceled},
		} {
			t.Run(name+"/"+testCase.name, func(t *testing.T) {
				t.Parallel()
				synctest.Test(t, func(t *testing.T) {
					srv := connect.NewServer()
					srv.Register(connect.Method{
						Spec: spec,
						Handler: func(ctx context.Context, _ connect.Spec, stream connect.ServerStream) error {
							var req pingv1.CumSumRequest
							if err := stream.Receive(&req); err != nil {
								return err
							}
							if err := stream.Send(&pingv1.CumSumResponse{Sum: req.GetNumber()}); err != nil {
								return err
							}
							<-ctx.Done()
							return ctx.Err()
						},
					})
					mux := http.NewServeMux()
					connecthttp.Mount(mux, srv)
					server := memhttptest.NewServer(t, mux)
					client := connect.NewClient(connecthttp.NewTransport(server.Client(), server.URL(), opts...))
					ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
					defer cancel()
					stream, err := client.CallClientStream(ctx, spec)
					assert.Nil(t, err)
					defer stream.Close()
					assert.Nil(t, stream.Send(&pingv1.CumSumRequest{Number: 1}))
					assert.Nil(t, stream.Receive(&pingv1.CumSumResponse{}))

					receiveDone := make(chan error, 1)
					go func() {
						receiveDone <- stream.Receive(&pingv1.CumSumResponse{})
					}()
					synctest.Wait()
					testCase.end(cancel, stream)
					// With no other way to end the call, fake time reaches the deadline.
					err = <-receiveDone
					assert.Equal(t, connect.CodeOf(err), testCase.code)
					assert.False(t, strings.Contains(err.Error(), "http2"))
					if testCase.name != "close" {
						err = stream.Send(&pingv1.CumSumRequest{Number: 2})
						assert.Equal(t, connect.CodeOf(err), testCase.code)
					}
				})
			})
		}
	}
}

func TestClientResponseBodyClosedOnce(t *testing.T) {
	t.Parallel()
	// Calls end the response body from several places: reading to the end, the
	// caller's Close, and the context ending. The body must be closed once
	// however they overlap, including when the context ends before the
	// response arrives and when nothing but the context ends the call.
	pingServer := &pluggablePingServer{
		ping: func(context.Context, *pingv1.PingRequest) (*pingv1.PingResponse, error) {
			return &pingv1.PingResponse{}, nil
		},
		countUp: func(_ context.Context, request *pingv1.CountUpRequest, stream pingv1connect.PingServiceCountUpServerStream) error {
			for number := range request.GetNumber() {
				if err := stream.Send(&pingv1.CountUpResponse{Number: number}); err != nil {
					return err
				}
			}
			return nil
		},
	}
	for name, opts := range clientCancelProtocols() {
		for _, testCase := range []struct {
			name string
			// cancelAfterDo cancels the call's context once the transport has
			// the response, before the call sees it.
			cancelAfterDo bool
			call          func(ctx context.Context, t *testing.T, client pingv1connect.PingServiceClient, cancel context.CancelFunc)
		}{
			{call: func(ctx context.Context, t *testing.T, client pingv1connect.PingServiceClient, _ context.CancelFunc) {
				t.Helper()
				_, err := client.Ping(ctx, &pingv1.PingRequest{})
				assert.Nil(t, err)
			}, name: "unary"},
			{call: func(ctx context.Context, t *testing.T, client pingv1connect.PingServiceClient, _ context.CancelFunc) {
				t.Helper()
				stream, err := client.CountUp(ctx, &pingv1.CountUpRequest{Number: 2})
				assert.Nil(t, err)
				for err == nil {
					_, err = stream.Receive()
				}
				assert.Nil(t, stream.Close())
				assert.Nil(t, stream.Close())
			}, name: "read_to_end"},
			{call: func(ctx context.Context, t *testing.T, client pingv1connect.PingServiceClient, _ context.CancelFunc) {
				t.Helper()
				stream, err := client.CountUp(ctx, &pingv1.CountUpRequest{Number: 1000})
				assert.Nil(t, err)
				_, err = stream.Receive()
				assert.Nil(t, err)
				assert.Nil(t, stream.Close())
				assert.Nil(t, stream.Close())
			}, name: "close_early"},
			{call: func(ctx context.Context, t *testing.T, client pingv1connect.PingServiceClient, cancel context.CancelFunc) {
				t.Helper()
				stream, err := client.CountUp(ctx, &pingv1.CountUpRequest{Number: 1000})
				assert.Nil(t, err)
				_, err = stream.Receive()
				assert.Nil(t, err)
				var wg sync.WaitGroup
				wg.Go(cancel)
				wg.Go(func() { _ = stream.Close() })
				wg.Wait()
				_ = stream.Close()
			}, name: "cancel_then_close"},
			{call: func(ctx context.Context, t *testing.T, client pingv1connect.PingServiceClient, cancel context.CancelFunc) {
				t.Helper()
				stream, err := client.CountUp(ctx, &pingv1.CountUpRequest{Number: 1000})
				assert.Nil(t, err)
				_, err = stream.Receive()
				assert.Nil(t, err)
				cancel()
			}, name: "cancel_only"},
			{cancelAfterDo: true, call: func(ctx context.Context, t *testing.T, client pingv1connect.PingServiceClient, _ context.CancelFunc) {
				t.Helper()
				stream, err := client.CountUp(ctx, &pingv1.CountUpRequest{Number: 1000})
				if err == nil {
					_, err = stream.Receive()
					assert.Equal(t, connect.CodeOf(err), connect.CodeCanceled)
					_ = stream.Close()
				}
			}, name: "response_after_cancel"},
		} {
			t.Run(name+"/"+testCase.name, func(t *testing.T) {
				t.Parallel()
				synctest.Test(t, func(t *testing.T) {
					srv := connect.NewServer()
					pingv1connect.RegisterPingServiceHandler(srv, pingServer)
					mux := http.NewServeMux()
					connecthttp.Mount(mux, srv)
					server := memhttptest.NewServer(t, mux)
					ctx, cancel := context.WithCancel(t.Context())
					defer cancel()
					var closes atomic.Int32
					httpClient := httpClientFunc(func(req *http.Request) (*http.Response, error) {
						res, err := server.Client().Do(req)
						if err != nil {
							return nil, err
						}
						res.Body = &countingBody{ReadCloser: res.Body, closes: &closes}
						if testCase.cancelAfterDo {
							cancel()
						}
						return res, nil
					})
					client := pingv1connect.NewPingServiceClient(connect.NewClient(
						connecthttp.NewTransport(httpClient, server.URL(), opts...),
					))
					testCase.call(ctx, t, client, cancel)
					// Wait for the callback that closes the body when the context ends.
					cancel()
					synctest.Wait()
					assert.Equal(t, closes.Load(), 1)
				})
			})
		}
	}
}

func TestClientStreamCloseUnusedDoesNotDispatch(t *testing.T) {
	t.Parallel()
	var calls atomic.Int32
	httpClient := httpClientFunc(func(*http.Request) (*http.Response, error) {
		calls.Add(1)
		return nil, errors.New("unexpected request")
	})
	client := connect.NewClient(connecthttp.NewTransport(httpClient, "http://localhost"))
	for _, spec := range []connect.Spec{
		{StreamType: connect.StreamTypeUnary, Procedure: pingv1connect.PingServicePingProcedure},
		{StreamType: connect.StreamTypeServer, Procedure: pingv1connect.PingServiceCountUpProcedure},
		{StreamType: connect.StreamTypeClient, Procedure: pingv1connect.PingServiceSumProcedure},
		{StreamType: connect.StreamTypeBidi, Procedure: pingv1connect.PingServiceCumSumProcedure},
	} {
		stream, err := client.CallClientStream(t.Context(), spec)
		assert.Nil(t, err)
		assert.Nil(t, stream.Close())
	}
	assert.Equal(t, calls.Load(), 0)
}

func TestClientServerStreamSendErrorCloses(t *testing.T) {
	t.Parallel()
	httpClient := httpClientFunc(func(*http.Request) (*http.Response, error) {
		return nil, errors.New("unexpected request")
	})
	for name, opts := range map[string][]connecthttp.Option{
		connect.ProtocolNameConnect: nil,
		connect.ProtocolNameGRPC:    {connecthttp.WithGRPC()},
		connect.ProtocolNameGRPCWeb: {connecthttp.WithGRPCWeb()},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			var closes atomic.Int32
			client := connect.NewClient(
				connecthttp.NewTransport(httpClient, "http://localhost", append(opts, connecthttp.WithSendMaxBytes(1))...),
				func(next connect.ClientFunc) connect.ClientFunc {
					return func(ctx context.Context, spec connect.Spec) (connect.ClientStream, error) {
						stream, err := next(ctx, spec)
						return &closeCountingClientStream{ClientStream: stream, closes: &closes}, err
					}
				},
			)
			spec := connect.Spec{StreamType: connect.StreamTypeServer, Procedure: pingv1connect.PingServiceCountUpProcedure}
			_, err := client.CallServerStream(t.Context(), spec, &pingv1.CountUpRequest{Number: 3})
			assert.Equal(t, connect.CodeOf(err), connect.CodeResourceExhausted)
			assert.Equal(t, closes.Load(), 1)
		})
	}
}

func TestGetNotModified(t *testing.T) {
	t.Parallel()

	const etag = "some-etag"
	// Handlers should automatically set Vary to include request headers that are
	// part of the RPC protocol.
	expectVary := []string{"Accept-Encoding"}

	mux := http.NewServeMux()
	srv := connect.NewServer()
	pingv1connect.RegisterPingServiceHandler(srv, &notModifiedPingServer{etag: etag})
	connecthttp.Mount(mux, srv)
	server := memhttptest.NewServer(t, mux)
	client := pingv1connect.NewPingServiceClient(connect.NewClient(connecthttp.NewTransport(server.Client(),
		server.URL(),
		connecthttp.WithHTTPGet())),
	)
	// unconditional request
	ctx, info := connect.NewClientContext(t.Context())
	_, err := client.Ping(ctx, &pingv1.PingRequest{})
	assert.Nil(t, err)
	etagValue := info.ResponseHeader().Get("Etag")
	assert.Equal(t, etagValue, etag)
	assert.Equal(t, info.ResponseHeader().Values("Vary"), expectVary)
	httpInfo, _ := info.TransportInfo.(*connecthttp.ClientInfo)
	assert.Equal(t, http.MethodGet, httpInfo.HTTPMethod())

	condCtx, condInfo := connect.NewClientContext(t.Context())
	condInfo.RequestHeader().Set("If-None-Match", etag)
	_, err = client.Ping(condCtx, &pingv1.PingRequest{})
	assert.NotNil(t, err)
	assert.Equal(t, connect.CodeOf(err), connect.CodeUnknown)
	assert.True(t, connecthttp.IsNotModifiedError(err))
	var connectErr *connect.Error
	assert.True(t, errors.As(err, &connectErr))
	assert.True(t, connectErr.IsRemote())
	condHTTPInfo, _ := condInfo.TransportInfo.(*connecthttp.ClientInfo)
	assert.Equal(t, http.MethodGet, condHTTPInfo.HTTPMethod())
}

func TestNotModifiedOnlyForGet(t *testing.T) {
	t.Parallel()

	mux := http.NewServeMux()
	srv := connect.NewServer()
	pingv1connect.RegisterPingServiceHandler(srv, &alwaysNotModifiedPingServer{})
	connecthttp.Mount(mux, srv)
	// Clients never put a query string on a POST, so add one here: the handler
	// must key the 304 off the HTTP method, not off the query.
	server := memhttptest.NewServer(t, http.HandlerFunc(func(respWriter http.ResponseWriter, req *http.Request) {
		req.URL.RawQuery = "cache-buster=1"
		mux.ServeHTTP(respWriter, req)
	}))
	client := pingv1connect.NewPingServiceClient(connect.NewClient(connecthttp.NewTransport(
		server.Client(),
		server.URL(),
	)))

	_, err := client.Ping(t.Context(), &pingv1.PingRequest{})
	assert.NotNil(t, err)
	assert.Equal(t, connect.CodeOf(err), connect.CodeUnknown)
	var connectErr *connect.Error
	assert.True(t, errors.As(err, &connectErr))
	assert.Equal(t, connectErr.Message(), "not modified")
}

func TestGetNoContentHeaders(t *testing.T) {
	t.Parallel()

	mux := http.NewServeMux()
	srv := connect.NewServer()
	pingv1connect.RegisterPingServiceHandler(srv, &pingServer{})
	connecthttp.Mount(mux, srv)
	server := memhttptest.NewServer(t, http.HandlerFunc(func(respWriter http.ResponseWriter, req *http.Request) {
		if len(req.Header.Values("content-type")) > 0 ||
			len(req.Header.Values("content-encoding")) > 0 ||
			len(req.Header.Values("content-length")) > 0 {
			http.Error(respWriter, "GET request should not include content headers", http.StatusBadRequest)
		}
		mux.ServeHTTP(respWriter, req)
	}))
	client := pingv1connect.NewPingServiceClient(connect.NewClient(connecthttp.NewTransport(server.Client(),
		server.URL(),
		connecthttp.WithHTTPGet())),
	)
	ctx, _ := connect.NewClientContext(t.Context())
	_, err := client.Ping(ctx, &pingv1.PingRequest{})
	assert.Nil(t, err)
	clientInfo, _ := connecthttp.ClientInfoForContext(ctx)
	assert.Equal(t, http.MethodGet, clientInfo.HTTPMethod())
}

func TestGetURLSizeBoundary(t *testing.T) {
	t.Parallel()

	mux := http.NewServeMux()
	srv := connect.NewServer()
	pingv1connect.RegisterPingServiceHandler(srv, &pingServer{})
	connecthttp.Mount(mux, srv)
	server := memhttptest.NewServer(t, mux)
	call := func(options ...connecthttp.Option) (*connecthttp.ClientInfo, error) {
		client := pingv1connect.NewPingServiceClient(connect.NewClient(connecthttp.NewTransport(
			server.Client(),
			server.URL(),
			append([]connecthttp.Option{connecthttp.WithHTTPGet()}, options...)...,
		)))
		ctx, _ := connect.NewClientContext(t.Context())
		_, err := client.Ping(ctx, &pingv1.PingRequest{Text: "boundary"})
		clientInfo, _ := connecthttp.ClientInfoForContext(ctx)
		return clientInfo, err
	}

	unlimited, err := call()
	assert.Nil(t, err)
	assert.Equal(t, unlimited.HTTPMethod(), http.MethodGet)
	unlimitedURL := unlimited.RequestURL()
	urlSize := len(unlimitedURL.String())

	atLimit, err := call(connecthttp.WithHTTPGetMaxURLSize(urlSize, false))
	assert.Nil(t, err)
	assert.Equal(t, atLimit.HTTPMethod(), http.MethodGet)

	atLimitWithFallback, err := call(connecthttp.WithHTTPGetMaxURLSize(urlSize, true))
	assert.Nil(t, err)
	assert.Equal(t, atLimitWithFallback.HTTPMethod(), http.MethodGet)

	overLimit, err := call(connecthttp.WithHTTPGetMaxURLSize(urlSize-1, true))
	assert.Nil(t, err)
	assert.Equal(t, overLimit.HTTPMethod(), http.MethodPost)
}

func TestConnectionDropped(t *testing.T) {
	t.Parallel()
	// The server drops the TCP connection before it responds, or after the
	// first byte of the response body. Either way the client sees a lost
	// connection, which is CodeUnavailable. With goAway the server first sends
	// an HTTP/2 GOAWAY as it does on shutdown. This uses a real network
	// connection because the errors net/http reports depend on it.
	pingServer := &pluggablePingServer{
		ping: func(_ context.Context, request *pingv1.PingRequest) (*pingv1.PingResponse, error) {
			return &pingv1.PingResponse{Number: request.GetNumber()}, nil
		},
		countUp: func(_ context.Context, request *pingv1.CountUpRequest, stream pingv1connect.PingServiceCountUpServerStream) error {
			for number := range request.GetNumber() {
				if err := stream.Send(&pingv1.CountUpResponse{Number: number + 1}); err != nil {
					return err
				}
			}
			return nil
		},
	}
	srv := connect.NewServer()
	pingv1connect.RegisterPingServiceHandler(srv, pingServer)
	mux := http.NewServeMux()
	connecthttp.Mount(mux, srv)
	for _, protocol := range []string{connect.ProtocolNameConnect, connect.ProtocolNameGRPC, connect.ProtocolNameGRPCWeb} {
		var opts []connecthttp.Option
		switch protocol {
		case connect.ProtocolNameGRPC:
			opts = []connecthttp.Option{connecthttp.WithGRPC()}
		case connect.ProtocolNameGRPCWeb:
			opts = []connecthttp.Option{connecthttp.WithGRPCWeb()}
		}
		for _, httpVersion := range []string{"http1", "http2"} {
			if protocol == connect.ProtocolNameGRPC && httpVersion == "http1" {
				continue // gRPC requires HTTP/2.
			}
			for _, testCase := range []struct {
				name   string
				limit  int
				goAway bool
			}{
				{name: "before_response"},
				{name: "mid_body", limit: 1},
				{name: "goaway", limit: 1, goAway: true},
			} {
				if testCase.goAway && httpVersion == "http1" {
					continue // GOAWAY is an HTTP/2 frame.
				}
				t.Run(protocol+"/"+httpVersion+"/"+testCase.name, func(t *testing.T) {
					t.Parallel()
					// Each subtest has its own server, so dropping its
					// connections doesn't affect other subtests.
					var server *httptest.Server
					server = httptest.NewUnstartedServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
						mux.ServeHTTP(&dropResponseWriter{
							ResponseWriter: writer,
							limit:          testCase.limit,
							goAway:         testCase.goAway,
							drop:           server.CloseClientConnections,
						}, request)
					}))
					server.Config.ErrorLog = log.New(io.Discard, "", 0) //nolint:forbidigo
					serverProtocols := new(http.Protocols)
					serverProtocols.SetHTTP1(true)
					serverProtocols.SetUnencryptedHTTP2(true)
					server.Config.Protocols = serverProtocols
					server.Start()
					t.Cleanup(server.Close)
					httpClient := server.Client()
					if httpVersion == "http2" {
						transport, ok := httpClient.Transport.(*http.Transport)
						assert.True(t, ok)
						clientProtocols := new(http.Protocols)
						clientProtocols.SetUnencryptedHTTP2(true)
						transport.Protocols = clientProtocols
					}
					client := pingv1connect.NewPingServiceClient(connect.NewClient(
						connecthttp.NewTransport(httpClient, server.URL, opts...),
					))
					_, err := client.Ping(t.Context(), &pingv1.PingRequest{Number: 42})
					if !assert.Equal(t, connect.CodeOf(err), connect.CodeUnavailable) {
						t.Logf("unary err = %v", err)
					}
					stream, err := client.CountUp(t.Context(), &pingv1.CountUpRequest{Number: 2})
					if err == nil {
						_, err = stream.Receive()
						assert.Nil(t, stream.Close())
					}
					if !assert.Equal(t, connect.CodeOf(err), connect.CodeUnavailable) {
						t.Logf("stream err = %v", err)
					}
				})
			}
		}
	}
}

func TestConnectionReset(t *testing.T) {
	t.Parallel()
	// A reset observed by the client is a transport failure, not the caller
	// canceling, so it must be CodeUnavailable. Retries remain the caller's
	// responsibility and are safe only for idempotent RPCs. net/http reports
	// a connection lost before the response body ended as io.ErrUnexpectedEOF,
	// which is the same failure.
	resetErrs := map[string]error{
		"ECONNRESET":       &net.OpError{Op: "read", Net: "tcp", Err: os.NewSyscallError("read", syscall.ECONNRESET)},
		"EPIPE":            &net.OpError{Op: "write", Net: "tcp", Err: os.NewSyscallError("write", syscall.EPIPE)},
		"ErrUnexpectedEOF": io.ErrUnexpectedEOF,
	}
	pingServer := &pluggablePingServer{
		ping: func(context.Context, *pingv1.PingRequest) (*pingv1.PingResponse, error) {
			return &pingv1.PingResponse{}, nil
		},
		countUp: func(_ context.Context, _ *pingv1.CountUpRequest, stream pingv1connect.PingServiceCountUpServerStream) error {
			if err := stream.Send(&pingv1.CountUpResponse{}); err != nil {
				return err
			}
			return connect.NewError(connect.CodeResourceExhausted, "server error")
		},
	}
	srv := connect.NewServer()
	pingv1connect.RegisterPingServiceHandler(srv, pingServer)
	mux := http.NewServeMux()
	connecthttp.Mount(mux, srv)
	server := memhttptest.NewServer(t, mux)
	// withBody wraps each response body in a resetBody.
	withBody := func(newBody func(io.ReadCloser) io.ReadCloser) httpClientFunc {
		return func(req *http.Request) (*http.Response, error) {
			res, err := server.Client().Do(req)
			if err != nil {
				return nil, err
			}
			res.Body = newBody(res.Body)
			return res, nil
		}
	}
	for _, protocol := range []string{connect.ProtocolNameConnect, connect.ProtocolNameGRPC, connect.ProtocolNameGRPCWeb} {
		var opts []connecthttp.Option
		switch protocol {
		case connect.ProtocolNameGRPC:
			opts = []connecthttp.Option{connecthttp.WithGRPC()}
		case connect.ProtocolNameGRPCWeb:
			opts = []connecthttp.Option{connecthttp.WithGRPCWeb()}
		}
		newClient := func(httpClient connecthttp.HTTPClient) pingv1connect.PingServiceClient {
			return pingv1connect.NewPingServiceClient(connect.NewClient(
				connecthttp.NewTransport(httpClient, server.URL(), opts...),
			))
		}
		for name, resetErr := range resetErrs {
			t.Run(protocol+"/"+name, func(t *testing.T) {
				t.Parallel()
				t.Run("do", func(t *testing.T) {
					t.Parallel()
					client := newClient(httpClientFunc(func(*http.Request) (*http.Response, error) {
						return nil, resetErr
					}))
					_, err := client.Ping(t.Context(), &pingv1.PingRequest{})
					assert.Equal(t, connect.CodeOf(err), connect.CodeUnavailable)
					stream, err := client.CountUp(t.Context(), &pingv1.CountUpRequest{})
					if err == nil {
						_, err = stream.Receive()
						assert.Nil(t, stream.Close())
					}
					assert.Equal(t, connect.CodeOf(err), connect.CodeUnavailable)
				})
				t.Run("read", func(t *testing.T) {
					t.Parallel()
					client := newClient(withBody(func(body io.ReadCloser) io.ReadCloser {
						return &resetBody{ReadCloser: body, readErr: resetErr}
					}))
					_, err := client.Ping(t.Context(), &pingv1.PingRequest{})
					assert.Equal(t, connect.CodeOf(err), connect.CodeUnavailable)
					stream, err := client.CountUp(t.Context(), &pingv1.CountUpRequest{})
					if !assert.Nil(t, err) {
						return
					}
					_, err = stream.Receive()
					assert.Equal(t, connect.CodeOf(err), connect.CodeUnavailable)
					assert.Nil(t, stream.Close())
				})
				t.Run("close", func(t *testing.T) {
					t.Parallel()
					client := newClient(withBody(func(body io.ReadCloser) io.ReadCloser {
						return &resetBody{ReadCloser: body, closeErr: resetErr}
					}))
					stream, err := client.CountUp(t.Context(), &pingv1.CountUpRequest{})
					if !assert.Nil(t, err) {
						return
					}
					for err == nil {
						_, err = stream.Receive()
					}
					assert.Equal(t, connect.CodeOf(err), connect.CodeResourceExhausted)
					assert.Nil(t, stream.Close())
				})
				t.Run("close_early", func(t *testing.T) {
					t.Parallel()
					client := newClient(withBody(func(body io.ReadCloser) io.ReadCloser {
						return &resetBody{ReadCloser: body, closeErr: resetErr}
					}))
					stream, err := client.CountUp(t.Context(), &pingv1.CountUpRequest{})
					if !assert.Nil(t, err) {
						return
					}
					if _, err := stream.Receive(); !assert.Nil(t, err) {
						return
					}
					assert.Equal(t, connect.CodeOf(stream.Close()), connect.CodeUnavailable)
					assert.Nil(t, stream.Close())
				})
				t.Run("unary_close", func(t *testing.T) {
					t.Parallel()
					client := newClient(withBody(func(body io.ReadCloser) io.ReadCloser {
						return &resetBody{ReadCloser: body, closeErr: resetErr}
					}))
					_, err := client.Ping(t.Context(), &pingv1.PingRequest{})
					assert.Nil(t, err)
				})
				t.Run("read_canceled", func(t *testing.T) {
					t.Parallel()
					var body *blockingResetBody
					client := newClient(withBody(func(reader io.ReadCloser) io.ReadCloser {
						body = &blockingResetBody{
							ReadCloser: reader,
							started:    make(chan struct{}),
							release:    make(chan struct{}),
							err:        resetErr,
						}
						return body
					}))
					ctx, cancel := context.WithCancel(t.Context())
					defer cancel()
					stream, err := client.CountUp(ctx, &pingv1.CountUpRequest{})
					if !assert.Nil(t, err) {
						return
					}
					if body == nil {
						t.Fatal("response body was not wrapped")
					}
					errCh := make(chan error, 1)
					go func() {
						_, err := stream.Receive()
						errCh <- err
					}()
					<-body.started
					cancel()
					close(body.release)
					assert.Equal(t, connect.CodeOf(<-errCh), connect.CodeCanceled)
				})
				t.Run("read_deadline", func(t *testing.T) {
					t.Parallel()
					var body *blockingResetBody
					client := newClient(withBody(func(reader io.ReadCloser) io.ReadCloser {
						body = &blockingResetBody{
							ReadCloser: reader,
							started:    make(chan struct{}),
							release:    make(chan struct{}),
							err:        resetErr,
						}
						return body
					}))
					ctx := newDeadlineContext()
					stream, err := client.CountUp(ctx, &pingv1.CountUpRequest{})
					if !assert.Nil(t, err) {
						return
					}
					if body == nil {
						t.Fatal("response body was not wrapped")
					}
					errCh := make(chan error, 1)
					go func() {
						_, err := stream.Receive()
						errCh <- err
					}()
					<-body.started
					ctx.expire()
					close(body.release)
					assert.Equal(t, connect.CodeOf(<-errCh), connect.CodeDeadlineExceeded)
				})
				t.Run("close_canceled", func(t *testing.T) {
					t.Parallel()
					client := newClient(withBody(func(body io.ReadCloser) io.ReadCloser {
						return &resetBody{ReadCloser: body, closeErr: resetErr}
					}))
					ctx, cancel := context.WithCancel(t.Context())
					defer cancel()
					stream, err := client.CountUp(ctx, &pingv1.CountUpRequest{})
					if !assert.Nil(t, err) {
						return
					}
					if _, err := stream.Receive(); !assert.Nil(t, err) {
						return
					}
					cancel()
					assert.Equal(t, connect.CodeOf(stream.Close()), connect.CodeCanceled)
				})
				if protocol == connect.ProtocolNameGRPC {
					return // gRPC ends the stream with trailers, not an end-stream message.
				}
				t.Run("drain", func(t *testing.T) {
					t.Parallel()
					client := newClient(withBody(func(body io.ReadCloser) io.ReadCloser {
						return &resetBody{ReadCloser: body, eofErr: resetErr, closeErr: resetErr}
					}))
					stream, err := client.CountUp(t.Context(), &pingv1.CountUpRequest{})
					if !assert.Nil(t, err) {
						return
					}
					for err == nil {
						_, err = stream.Receive()
					}
					// The end-stream message arrived in full, so the server's
					// error wins over the reset.
					assert.Equal(t, connect.CodeOf(err), connect.CodeResourceExhausted)
					assert.Nil(t, stream.Close())
				})
			})
		}
	}
}

func TestSpecSchema(t *testing.T) {
	t.Parallel()
	asserter := &assertSchemaInterceptor{t}
	mux := http.NewServeMux()
	srv := connect.NewServer(asserter.ServerInterceptor)
	pingv1connect.RegisterPingServiceHandler(srv, pingServer{})
	connecthttp.Mount(mux, srv)

	server := memhttptest.NewServer(t, mux)
	ctx := t.Context()
	client := pingv1connect.NewPingServiceClient(connect.NewClient(connecthttp.NewTransport(server.Client(),
		server.URL()), asserter.ClientInterceptor),
	)
	t.Run("unary", func(t *testing.T) {
		t.Parallel()
		_, err := client.Ping(ctx, &pingv1.PingRequest{})
		assert.Nil(t, err)
		text := strings.Repeat(".", 256)
		r, err := client.Ping(ctx, &pingv1.PingRequest{Text: text})
		assert.Nil(t, err)
		assert.Equal(t, r.GetText(), text)
	})
	t.Run("bidi_stream", func(t *testing.T) {
		t.Parallel()
		bidiStream, err := client.CumSum(ctx)
		assert.Nil(t, err)
		t.Cleanup(func() {
			assert.Nil(t, bidiStream.CloseSend())
			assert.Nil(t, bidiStream.Close())
		})
		assert.Nil(t, bidiStream.Send(&pingv1.CumSumRequest{}))
	})
}

func TestDynamicClient(t *testing.T) {
	t.Parallel()
	mux := http.NewServeMux()
	srv := connect.NewServer()
	pingv1connect.RegisterPingServiceHandler(srv, pingServer{})
	connecthttp.Mount(mux, srv)
	server := memhttptest.NewServer(t, mux)
	client := connect.NewClient(connecthttp.NewTransport(server.Client(), server.URL()))

	t.Run("unary", func(t *testing.T) {
		t.Parallel()
		desc, err := protoregistry.GlobalFiles.FindDescriptorByName("connect.ping.v1.PingService.Ping")
		assert.Nil(t, err)
		methodDesc, ok := desc.(protoreflect.MethodDescriptor)
		assert.True(t, ok)

		req := dynamicpb.NewMessage(methodDesc.Input())
		req.Set(
			methodDesc.Input().Fields().ByName("number"),
			protoreflect.ValueOfInt64(42),
		)
		rsp := dynamicpb.NewMessage(methodDesc.Output())

		err = client.CallUnary(t.Context(), connect.Spec{
			StreamType:       connect.StreamTypeUnary,
			IdempotencyLevel: connect.IdempotencyNoSideEffects,
			Schema:           methodDesc,
			Procedure:        "/connect.ping.v1.PingService/Ping",
		}, req, rsp)
		assert.Nil(t, err)
		got := rsp.Get(methodDesc.Output().Fields().ByName("number")).Int()
		assert.Equal(t, got, 42)
	})
	t.Run("clientStream", func(t *testing.T) {
		t.Parallel()
		desc, err := protoregistry.GlobalFiles.FindDescriptorByName("connect.ping.v1.PingService.Sum")
		assert.Nil(t, err)
		methodDesc, ok := desc.(protoreflect.MethodDescriptor)
		assert.True(t, ok)

		req := dynamicpb.NewMessage(methodDesc.Input())
		req.Set(
			methodDesc.Input().Fields().ByName("number"),
			protoreflect.ValueOfInt64(42),
		)
		rsp := dynamicpb.NewMessage(methodDesc.Output())

		stream, err := client.CallClientStream(t.Context(), connect.Spec{
			StreamType: connect.StreamTypeClient,
			Schema:     methodDesc,
			Procedure:  "/connect.ping.v1.PingService/Sum",
		})
		assert.Nil(t, err)

		assert.Nil(t, stream.Send(req))
		assert.Nil(t, stream.Send(req))
		assert.Nil(t, stream.CloseSend())
		assert.Nil(t, stream.Receive(rsp))

		got := rsp.Get(methodDesc.Output().Fields().ByName("sum")).Int()
		assert.Equal(t, got, 42*2)
	})
	t.Run("serverStream", func(t *testing.T) {
		t.Parallel()
		desc, err := protoregistry.GlobalFiles.FindDescriptorByName("connect.ping.v1.PingService.CountUp")
		assert.Nil(t, err)
		methodDesc, ok := desc.(protoreflect.MethodDescriptor)
		assert.True(t, ok)

		req := dynamicpb.NewMessage(methodDesc.Input())
		req.Set(
			methodDesc.Input().Fields().ByName("number"),
			protoreflect.ValueOfInt64(2),
		)
		rsp := dynamicpb.NewMessage(methodDesc.Output())

		stream, err := client.CallServerStream(t.Context(), connect.Spec{
			StreamType: connect.StreamTypeServer,
			Schema:     methodDesc,
			Procedure:  "/connect.ping.v1.PingService/CountUp",
		}, req)
		if !assert.Nil(t, err) {
			return
		}

		for i := 1; true; i++ {
			if err := stream.Receive(rsp); err != nil {
				if errors.Is(err, io.EOF) {
					break
				}
				t.Error(err)
				break
			}
			got := rsp.Get(methodDesc.Output().Fields().ByName("number")).Int()
			assert.Equal(t, got, int64(i))
		}
		assert.Nil(t, stream.Close())
	})
	t.Run("bidi", func(t *testing.T) {
		t.Parallel()
		desc, err := protoregistry.GlobalFiles.FindDescriptorByName("connect.ping.v1.PingService.CumSum")
		assert.Nil(t, err)
		methodDesc, ok := desc.(protoreflect.MethodDescriptor)
		assert.True(t, ok)

		stream, err := client.CallClientStream(t.Context(), connect.Spec{
			StreamType: connect.StreamTypeBidi,
			Schema:     methodDesc,
			Procedure:  "/connect.ping.v1.PingService/CumSum",
		})
		if !assert.Nil(t, err) {
			return
		}

		req := dynamicpb.NewMessage(methodDesc.Input())
		req.Set(
			methodDesc.Input().Fields().ByName("number"),
			protoreflect.ValueOfInt64(42),
		)
		rsp := dynamicpb.NewMessage(methodDesc.Output())

		assert.Nil(t, stream.Send(req))
		assert.Nil(t, stream.CloseSend())
		assert.Nil(t, stream.Receive(rsp))
		assert.Nil(t, stream.Close())
		got := rsp.Get(methodDesc.Output().Fields().ByName("sum")).Int()
		assert.Equal(t, got, 42)
	})
}

func TestClientDeadlineHandling(t *testing.T) {
	t.Parallel()
	if testing.Short() {
		t.Skip("skipping slow test")
	}

	// Note that these tests are not able to reproduce issues with the race
	// detector enabled. That's partly why the makefile only runs "slow"
	// tests with the race detector disabled.

	mux := http.NewServeMux()
	srv := connect.NewServer()
	pingv1connect.RegisterPingServiceHandler(srv, pingServer{})
	connecthttp.Mount(mux, srv)
	svr := httptest.NewUnstartedServer(http.HandlerFunc(func(respWriter http.ResponseWriter, req *http.Request) {
		if req.Context().Err() != nil {
			return
		}
		mux.ServeHTTP(respWriter, req)
	}))
	svr.Config.ErrorLog = log.New(io.Discard, "", 0) //nolint:forbidigo
	p := new(http.Protocols)
	p.SetHTTP1(true)
	p.SetUnencryptedHTTP2(true)
	svr.Config.Protocols = p
	svr.Start()
	t.Cleanup(svr.Close)

	clientProtos := new(http.Protocols)
	clientProtos.SetUnencryptedHTTP2(true)
	client := svr.Client()
	transport, ok := client.Transport.(*http.Transport)
	assert.True(t, ok)
	transport.Protocols = clientProtos
	// Wait for a free stream slot rather than failing over to another
	// connection. Cancelled streams hold a slot until the server acks the
	// PING sent with their RST_STREAM, so this test can fill the server's
	// stream limit. When that happens, net/http retries the request after
	// closing its body, and the client-streaming request fails with
	// "io: read/write on closed pipe" instead of a deadline error.
	transport.HTTP2 = &http.HTTP2Config{StrictMaxConcurrentRequests: true}

	// This case creates a new connection for each RPC to verify that timeouts during dialing
	// won't cause issues. This is historically easier to reproduce, so it uses a smaller
	// duration, no concurrency, and fewer iterations. This is important because if we used
	// a new connection for each RPC in the bigger test scenario below, we'd encounter other
	// issues related to overwhelming the loopback interface and exhausting ephemeral ports.
	t.Run("dial", func(t *testing.T) {
		t.Parallel()
		transport, ok := client.Transport.(*http.Transport)
		if !assert.True(t, ok) {
			t.FailNow()
		}
		testClientDeadlineBruteForceLoop(t,
			5*time.Second, 5, 1,
			func(ctx context.Context) (string, rpcErrors) {
				httpClient := &http.Client{
					Transport: transport.Clone(),
				}
				client := pingv1connect.NewPingServiceClient(connect.NewClient(connecthttp.NewTransport(httpClient, svr.URL)))
				_, err := client.Ping(ctx, &pingv1.PingRequest{Text: "foo"})
				// Close all connections and make sure to give a little time for the OS to
				// release socket resources to prevent resource exhaustion (such as running
				// out of ephemeral ports).
				httpClient.CloseIdleConnections()
				time.Sleep(time.Millisecond / 2)
				return pingv1connect.PingServicePingProcedure, rpcErrors{recvErr: err}
			},
		)
	})

	// This case creates significantly more load than the above one, but uses a normal
	// client so pools and re-uses connections. It also uses all stream types to send
	// messages, to make sure that all stream implementations handle deadlines correctly.
	// The I/O errors related to deadlines are historically harder to reproduce, so it
	// throws a lot more effort into reproducing, particularly a longer duration for
	// which it will run. It also uses larger messages (by packing requests with
	// unrecognized fields) and compression, to make it more likely to encounter the
	// deadline in the middle of read and write operations.
	t.Run("read-write", func(t *testing.T) {
		t.Parallel()

		var extraField []byte
		extraField = protowire.AppendTag(extraField, 999, protowire.BytesType)
		extraData := make([]byte, 16*1024)
		// use good random data so it's not very compressible
		if _, err := rand.Read(extraData); err != nil {
			t.Fatalf("failed to generate extra payload: %v", err)
			return
		}
		extraField = protowire.AppendBytes(extraField, extraData)

		clientConnect := pingv1connect.NewPingServiceClient(connect.NewClient(connecthttp.NewTransport(client, svr.URL, connecthttp.WithSendCompression("gzip"))))
		clientGRPC := pingv1connect.NewPingServiceClient(connect.NewClient(connecthttp.NewTransport(client, svr.URL, connecthttp.WithSendCompression("gzip"), connecthttp.WithGRPCWeb())))
		var count atomic.Int32
		testClientDeadlineBruteForceLoop(t,
			20*time.Second, 200, runtime.GOMAXPROCS(0),
			func(ctx context.Context) (string, rpcErrors) {
				var procedure string
				var errs rpcErrors
				rpcNum := count.Add(1)
				var client pingv1connect.PingServiceClient
				if rpcNum&4 == 0 {
					client = clientConnect
				} else {
					client = clientGRPC
				}
				switch rpcNum & 3 {
				case 0:
					procedure = pingv1connect.PingServicePingProcedure
					_, errs.recvErr = client.Ping(ctx, addUnrecognizedBytes(&pingv1.PingRequest{Text: "foo"}, extraField))
				case 1:
					procedure = pingv1connect.PingServiceSumProcedure
					stream, err := client.Sum(ctx)
					if err != nil {
						errs.recvErr = err
						break
					}
					for range 3 {
						errs.sendErr = stream.Send(addUnrecognizedBytes(&pingv1.SumRequest{Number: 1}, extraField))
						if errs.sendErr != nil {
							break
						}
					}
					_, errs.recvErr = stream.CloseAndReceive()
				case 2:
					procedure = pingv1connect.PingServiceCountUpProcedure
					stream, err := client.CountUp(ctx, addUnrecognizedBytes(&pingv1.CountUpRequest{Number: 3}, extraField))
					errs.recvErr = err
					if err == nil {
						for {
							if _, err := stream.Receive(); err != nil {
								if !errors.Is(err, io.EOF) {
									errs.recvErr = err
								}
								break
							}
						}
						errs.closeRecvErr = stream.Close()
					}
				case 3:
					procedure = pingv1connect.PingServiceCumSumProcedure
					stream, err := client.CumSum(ctx)
					if err != nil {
						errs.recvErr = err
						break
					}
					for range 3 {
						errs.sendErr = stream.Send(addUnrecognizedBytes(&pingv1.CumSumRequest{Number: 1}, extraField))
						if _, errs.recvErr = stream.Receive(); errs.recvErr != nil {
							break
						}
					}
					errs.closeSendErr = stream.CloseSend()
					errs.closeRecvErr = stream.Close()
				}
				return procedure, errs
			},
		)
	})
}

func TestClientConditionalOptions(t *testing.T) {
	t.Parallel()
	mux := http.NewServeMux()
	srv := connect.NewServer()
	pingv1connect.RegisterPingServiceHandler(srv, pingServer{})
	connecthttp.Mount(mux, srv)
	server := memhttptest.NewServer(t, mux)
	client := pingv1connect.NewPingServiceClient(connect.NewClient(connecthttp.NewTransport(
		server.Client(),
		server.URL(),
		connecthttp.WithConditionalOptions(func(spec connect.Spec) []connecthttp.Option {
			if spec.Procedure == pingv1connect.PingServicePingProcedure {
				return []connecthttp.Option{connecthttp.WithReadMaxBytes(1)}
			}
			return nil
		}),
	)))
	text := strings.Repeat(".", 32)
	// Options resolve per procedure, so repeated calls keep their own limits.
	for range 2 {
		_, err := client.Ping(t.Context(), &pingv1.PingRequest{Text: text})
		assert.Equal(t, connect.CodeOf(err), connect.CodeResourceExhausted)
		stream, err := client.CountUp(t.Context(), &pingv1.CountUpRequest{Number: 1})
		assert.Nil(t, err)
		_, err = stream.Receive()
		assert.Nil(t, err)
		assert.Nil(t, stream.Close())
	}
}

func TestClientResponseContentTypeParameters(t *testing.T) {
	t.Parallel()
	pingServer := &pluggablePingServer{
		ping: func(_ context.Context, request *pingv1.PingRequest) (*pingv1.PingResponse, error) {
			if request.GetNumber() < 0 {
				return nil, connect.NewError(connect.CodeFailedPrecondition, "negative")
			}
			return &pingv1.PingResponse{Number: request.GetNumber()}, nil
		},
		countUp: func(_ context.Context, request *pingv1.CountUpRequest, stream pingv1connect.PingServiceCountUpServerStream) error {
			for i := range request.GetNumber() {
				if err := stream.Send(&pingv1.CountUpResponse{Number: i + 1}); err != nil {
					return err
				}
			}
			return nil
		},
	}
	srv := connect.NewServer()
	pingv1connect.RegisterPingServiceHandler(srv, pingServer)
	mux := http.NewServeMux()
	connecthttp.Mount(mux, srv)
	testCases := []struct {
		name string
		json bool
		// rewrite maps the Content-Type the server chose to the one sent.
		rewrite   func(string) string
		expectErr connect.Code
		// expectErrorBodyCode is the code for an RPC that fails with
		// failed_precondition: it falls back to the HTTP status's code when
		// the client must discard the JSON error body.
		expectErrorBodyCode connect.Code
	}{
		{
			name:                "proto_extra_parameter",
			rewrite:             func(contentType string) string { return contentType + "; foo=bar" },
			expectErrorBodyCode: connect.CodeFailedPrecondition,
		},
		{
			name:                "proto_uppercase",
			rewrite:             strings.ToUpper,
			expectErrorBodyCode: connect.CodeFailedPrecondition,
		},
		{
			name:                "proto_ignores_charset",
			rewrite:             func(contentType string) string { return contentType + "; charset=latin1" },
			expectErrorBodyCode: connect.CodeInternal,
		},
		{
			name:                "json_utf8_charset_no_space",
			json:                true,
			rewrite:             func(contentType string) string { return contentType + ";charset=utf-8" },
			expectErrorBodyCode: connect.CodeFailedPrecondition,
		},
		{
			name:                "json_uppercase_charset_and_extra_parameter",
			json:                true,
			rewrite:             func(contentType string) string { return strings.ToUpper(contentType) + "; Charset=UTF-8; foo=bar" },
			expectErrorBodyCode: connect.CodeFailedPrecondition,
		},
		{
			name:                "json_last_utf8_charset",
			json:                true,
			rewrite:             func(contentType string) string { return contentType + "; a=1; b=2; charset=utf-8" },
			expectErrorBodyCode: connect.CodeFailedPrecondition,
		},
		{
			name:                "json_middle_non_utf8_charset",
			json:                true,
			rewrite:             func(contentType string) string { return contentType + "; a=1; charset=latin1; b=2" },
			expectErr:           connect.CodeInternal,
			expectErrorBodyCode: connect.CodeInternal,
		},
		{
			name:                "json_non_utf8_charset",
			json:                true,
			rewrite:             func(contentType string) string { return contentType + "; charset=latin1" },
			expectErr:           connect.CodeInternal,
			expectErrorBodyCode: connect.CodeInternal,
		},
	}
	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()
			server := memhttptest.NewServer(t, http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
				mux.ServeHTTP(&contentTypeRewriter{ResponseWriter: writer, rewrite: testCase.rewrite}, request)
			}))
			var options []connecthttp.Option
			if testCase.json {
				options = append(options, connecthttp.WithProtoJSON())
			}
			client := pingv1connect.NewPingServiceClient(connect.NewClient(
				connecthttp.NewTransport(server.Client(), server.URL(), options...),
			))
			t.Run("unary", func(t *testing.T) {
				t.Parallel()
				response, err := client.Ping(t.Context(), &pingv1.PingRequest{Number: 42})
				if testCase.expectErr != 0 {
					assert.Equal(t, connect.CodeOf(err), testCase.expectErr)
					return
				}
				assert.Nil(t, err)
				assert.Equal(t, response.GetNumber(), 42)
			})
			t.Run("unary_error", func(t *testing.T) {
				t.Parallel()
				_, err := client.Ping(t.Context(), &pingv1.PingRequest{Number: -1})
				assert.Equal(t, connect.CodeOf(err), testCase.expectErrorBodyCode)
			})
			t.Run("server_stream", func(t *testing.T) {
				t.Parallel()
				stream, err := client.CountUp(t.Context(), &pingv1.CountUpRequest{Number: 3})
				if err == nil {
					var received []int64
					var msg *pingv1.CountUpResponse
					for msg, err = stream.Receive(); err == nil; msg, err = stream.Receive() {
						received = append(received, msg.GetNumber())
					}
					if errors.Is(err, io.EOF) {
						err = nil
						assert.Equal(t, received, []int64{1, 2, 3})
					}
				}
				if testCase.expectErr != 0 {
					assert.Equal(t, connect.CodeOf(err), testCase.expectErr)
					return
				}
				assert.Nil(t, err)
			})
		})
	}
}

func testClientDeadlineBruteForceLoop(
	t *testing.T,
	duration time.Duration,
	iterationsPerDeadline int,
	parallelism int,
	loopBody func(ctx context.Context) (string, rpcErrors),
) {
	t.Helper()
	testContext, testCancel := context.WithTimeout(t.Context(), duration)
	defer testCancel()
	var rpcCount atomic.Int64

	var wg sync.WaitGroup
	for goroutine := range parallelism {
		wg.Go(func() {
			// We try a range of timeouts since the timing issue is sensitive
			// to execution environment (e.g. CPU, memory, and network speeds).
			// So the lower timeout values may be more likely to trigger an issue
			// in faster environments; higher timeouts for slower environments.
			const minTimeout = 10 * time.Microsecond
			const maxTimeout = 2 * time.Millisecond
			for {
				for timeout := minTimeout; timeout <= maxTimeout; timeout += 10 * time.Microsecond {
					for range iterationsPerDeadline {
						if testContext.Err() != nil {
							return
						}
						ctx, cancel := context.WithTimeout(t.Context(), timeout)
						// We are intentionally not inheriting from testContext, which signals when the
						// test loop should stop and return but need not influence the RPC deadline.
						proc, errs := loopBody(ctx) //nolint:contextcheck
						rpcCount.Add(1)
						cancel()
						type errCase struct {
							err      error
							name     string
							allowEOF bool
						}
						errCases := []errCase{
							{
								err:      errs.sendErr,
								name:     "send error",
								allowEOF: true,
							},
							{
								err:  errs.recvErr,
								name: "receive error",
							},
							{
								err:  errs.closeSendErr,
								name: "close-send error",
							},
							{
								err:  errs.closeRecvErr,
								name: "close-receive error",
							},
						}
						for _, errCase := range errCases {
							err := errCase.err
							if err == nil {
								// operation completed before timeout, try again
								continue
							}
							if errCase.allowEOF && errors.Is(err, io.EOF) {
								continue
							}

							if !assert.Equal(t, connect.CodeOf(err), connect.CodeDeadlineExceeded) {
								var buf bytes.Buffer
								_, _ = fmt.Fprintf(&buf, "actual %v from %s: %v\n%#v", errCase.name, proc, err, err)
								for {
									err = errors.Unwrap(err)
									if err == nil {
										break
									}
									_, _ = fmt.Fprintf(&buf, "\n  caused by: %#v", err)
								}
								t.Log(buf.String())
								testCancel()
							}
						}
					}
				}
				t.Logf("goroutine %d: repeating duration loop", goroutine)
			}
		})
	}
	wg.Wait()
	t.Logf("Issued %d RPCs.", rpcCount.Load())
}

type rpcErrors struct {
	sendErr      error
	recvErr      error
	closeSendErr error
	closeRecvErr error
}

func addUnrecognizedBytes[M protoreflect.ProtoMessage](msg M, data []byte) M {
	msg.ProtoReflect().SetUnknown(data)
	return msg
}

type notModifiedPingServer struct {
	pingv1connect.UnimplementedPingServiceHandler

	etag string
}

func (s *notModifiedPingServer) Ping(
	ctx context.Context,
	_ *pingv1.PingRequest,
) (*pingv1.PingResponse, error) {
	info, _ := connect.CallInfoForServerContext(ctx)
	ifNoneMatch := info.RequestHeader().Get("If-None-Match")
	serverInfo, _ := connecthttp.ServerInfoForContext(ctx)
	if serverInfo.HTTPMethod() == http.MethodGet && ifNoneMatch == s.etag {
		info.ResponseHeader().Set("Etag", s.etag)
		return nil, connecthttp.NewNotModifiedError()
	}
	info.ResponseHeader().Set("Etag", s.etag)
	return &pingv1.PingResponse{}, nil
}

type alwaysNotModifiedPingServer struct {
	pingv1connect.UnimplementedPingServiceHandler
}

func (*alwaysNotModifiedPingServer) Ping(
	_ context.Context,
	_ *pingv1.PingRequest,
) (*pingv1.PingResponse, error) {
	return nil, connecthttp.NewNotModifiedError()
}

func assertPeerInterceptor(tb testing.TB) connect.ClientInterceptor {
	tb.Helper()
	return func(next connect.ClientFunc) connect.ClientFunc {
		return func(ctx context.Context, spec connect.Spec) (connect.ClientStream, error) {
			// The transport populates peer info on the CallInfo when it opens
			// the stream inside next, so observe it once next returns.
			stream, err := next(ctx, spec)
			info, _ := connect.CallInfoForClientContext(ctx)
			assert.NotZero(tb, info.PeerAddr)
			assert.NotZero(tb, info.Protocol)
			assert.NotZero(tb, spec)
			return stream, err
		}
	}
}

type assertSchemaInterceptor struct {
	tb testing.TB
}

func (a *assertSchemaInterceptor) ClientInterceptor(next connect.ClientFunc) connect.ClientFunc {
	return func(ctx context.Context, spec connect.Spec) (connect.ClientStream, error) {
		a.assertSchema(spec)
		return next(ctx, spec)
	}
}

func (a *assertSchemaInterceptor) ServerInterceptor(next connect.ServerFunc) connect.ServerFunc {
	return func(ctx context.Context, spec connect.Spec, stream connect.ServerStream) error {
		a.assertSchema(spec)
		return next(ctx, spec, stream)
	}
}

func (a *assertSchemaInterceptor) assertSchema(spec connect.Spec) {
	if !assert.NotNil(a.tb, spec.Schema) {
		return
	}
	methodDesc, ok := spec.Schema.(protoreflect.MethodDescriptor)
	if assert.True(a.tb, ok) {
		procedure := fmt.Sprintf("/%s/%s", methodDesc.Parent().FullName(), methodDesc.Name())
		assert.Equal(a.tb, procedure, spec.Procedure)
	}
}

type httpClientFunc func(*http.Request) (*http.Response, error)

func (fn httpClientFunc) Do(req *http.Request) (*http.Response, error) {
	return fn(req)
}

// dropResponseWriter writes up to limit bytes of the response body, then
// flushes them and calls drop to close the connection. A limit of zero drops
// the connection before the response headers are sent. With goAway an HTTP/2
// server sends GOAWAY with the response headers.
type dropResponseWriter struct {
	http.ResponseWriter

	limit  int
	goAway bool
	drop   func()
}

func (w *dropResponseWriter) Write(data []byte) (int, error) {
	if w.goAway {
		// The HTTP/2 server turns this header into a GOAWAY frame.
		w.Header().Set("Connection", "close")
		w.goAway = false
	}
	if len(data) <= w.limit {
		n, err := w.ResponseWriter.Write(data)
		w.limit -= n
		return n, err
	}
	if w.limit > 0 {
		_, _ = w.ResponseWriter.Write(data[:w.limit])
		_ = http.NewResponseController(w.ResponseWriter).Flush()
		w.limit = 0
	}
	w.drop()
	return 0, net.ErrClosed
}

func (w *dropResponseWriter) Flush() {
	// Hold back the response headers until the first write, so a limit of
	// zero drops the connection before the client sees a response.
	if w.limit > 0 {
		_ = http.NewResponseController(w.ResponseWriter).Flush()
	}
}

func (w *dropResponseWriter) Unwrap() http.ResponseWriter {
	return w.ResponseWriter
}

// countingBody counts Close calls.
type countingBody struct {
	io.ReadCloser

	closes *atomic.Int32
}

func (b *countingBody) Close() error {
	b.closes.Add(1)
	return b.ReadCloser.Close()
}

// closeSignalBody closes closed the first time Close is called.
type closeSignalBody struct {
	io.ReadCloser

	closed chan struct{}
	once   sync.Once
}

func (b *closeSignalBody) Close() error {
	err := b.ReadCloser.Close()
	b.once.Do(func() { close(b.closed) })
	return err
}

// resetBody simulates a connection reset on a response body. readErr fails
// the first Read, eofErr replaces io.EOF, and closeErr fails the first Close.
type resetBody struct {
	io.ReadCloser

	readErr  error
	eofErr   error
	closeErr error
	closed   atomic.Bool
}

func (b *resetBody) Read(data []byte) (int, error) {
	if b.readErr != nil {
		return 0, b.readErr
	}
	n, err := b.ReadCloser.Read(data)
	if b.eofErr != nil && errors.Is(err, io.EOF) {
		err = b.eofErr
	}
	return n, err
}

func (b *resetBody) Close() error {
	if b.closed.Swap(true) {
		return nil
	}
	if err := b.ReadCloser.Close(); err != nil {
		return err
	}
	return b.closeErr
}

type closeCountingClientStream struct {
	connect.ClientStream

	closes *atomic.Int32
}

func (s *closeCountingClientStream) Close() error {
	s.closes.Add(1)
	return s.ClientStream.Close()
}

// deadlineContext expires only when expire is called, so a test can make a
// deadline race deterministic without a wall-clock timeout.
type deadlineContext struct {
	done chan struct{}
	once sync.Once
}

func newDeadlineContext() *deadlineContext {
	return &deadlineContext{done: make(chan struct{})}
}

func (c *deadlineContext) Deadline() (time.Time, bool) {
	return time.Time{}, false
}

func (c *deadlineContext) Done() <-chan struct{} {
	return c.done
}

func (c *deadlineContext) Err() error {
	select {
	case <-c.done:
		return context.DeadlineExceeded
	default:
		return nil
	}
}

func (c *deadlineContext) Value(any) any {
	return nil
}

func (c *deadlineContext) expire() {
	c.once.Do(func() { close(c.done) })
}

// blockingResetBody blocks its first Read until release is closed, then
// returns err. It lets a test cancel or expire the context mid-read.
type blockingResetBody struct {
	io.ReadCloser

	started chan struct{}
	release chan struct{}
	err     error
	once    sync.Once
}

func (b *blockingResetBody) Read([]byte) (int, error) {
	b.once.Do(func() { close(b.started) })
	<-b.release
	return 0, b.err
}

// contentTypeRewriter rewrites the response Content-Type just before the
// headers are sent.
type contentTypeRewriter struct {
	http.ResponseWriter

	rewrite     func(string) string
	wroteHeader bool
}

func (w *contentTypeRewriter) WriteHeader(statusCode int) {
	if !w.wroteHeader {
		w.wroteHeader = true
		header := w.Header()
		header.Set("Content-Type", w.rewrite(header.Get("Content-Type")))
	}
	w.ResponseWriter.WriteHeader(statusCode)
}

func (w *contentTypeRewriter) Write(data []byte) (int, error) {
	if !w.wroteHeader {
		w.WriteHeader(http.StatusOK)
	}
	return w.ResponseWriter.Write(data)
}

func (w *contentTypeRewriter) Flush() {
	if !w.wroteHeader {
		w.WriteHeader(http.StatusOK)
	}
	if flusher, ok := w.ResponseWriter.(http.Flusher); ok {
		flusher.Flush()
	}
}
