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

package connect_test

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	connect "connectrpc.com/connect"
	"connectrpc.com/connect/internal/assert"
	pingv1 "connectrpc.com/connect/internal/gen/connect/ping/v1"
	"connectrpc.com/connect/internal/gen/generics/connect/ping/v1/pingv1connect"
	"connectrpc.com/connect/internal/memhttp/memhttptest"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/reflect/protoregistry"
	"google.golang.org/protobuf/types/dynamicpb"
)

func TestHandler_ServeHTTP(t *testing.T) {
	t.Parallel()
	path, handler := pingv1connect.NewPingServiceHandler(successPingServer{})
	prefixed := http.NewServeMux()
	prefixed.Handle(path, handler)
	mux := http.NewServeMux()
	mux.Handle(path, handler)
	mux.Handle("/prefixed/", http.StripPrefix("/prefixed", prefixed))
	const pingProcedure = pingv1connect.PingServicePingProcedure
	const sumProcedure = pingv1connect.PingServiceSumProcedure
	server := memhttptest.NewServer(t, mux)
	client := server.Client()

	t.Run("get_method_no_encoding", func(t *testing.T) {
		t.Parallel()
		request, err := http.NewRequestWithContext(
			t.Context(),
			http.MethodGet,
			server.URL()+pingProcedure,
			strings.NewReader(""),
		)
		assert.Nil(t, err)
		resp, err := client.Do(request)
		assert.Nil(t, err)
		defer resp.Body.Close()
		assert.Equal(t, resp.StatusCode, http.StatusUnsupportedMediaType)
	})

	t.Run("get_method_bad_encoding", func(t *testing.T) {
		t.Parallel()
		request, err := http.NewRequestWithContext(
			t.Context(),
			http.MethodGet,
			server.URL()+pingProcedure+`?encoding=unk&message={}`,
			strings.NewReader(""),
		)
		assert.Nil(t, err)
		resp, err := client.Do(request)
		assert.Nil(t, err)
		defer resp.Body.Close()
		assert.Equal(t, resp.StatusCode, http.StatusUnsupportedMediaType)
	})

	t.Run("get_method_body_not_allowed", func(t *testing.T) {
		t.Parallel()
		const queryStringSuffix = `?encoding=json&message={}`
		request, err := http.NewRequestWithContext(
			t.Context(),
			http.MethodGet,
			server.URL()+pingProcedure+queryStringSuffix,
			strings.NewReader("!"), // non-empty body
		)
		assert.Nil(t, err)
		resp, err := client.Do(request)
		assert.Nil(t, err)
		defer resp.Body.Close()
		assert.Equal(t, resp.StatusCode, http.StatusUnsupportedMediaType)

		// Same thing, but this time w/ a content-length header
		request, err = http.NewRequestWithContext(
			t.Context(),
			http.MethodGet,
			server.URL()+pingProcedure+queryStringSuffix,
			strings.NewReader("!"), // non-empty body
		)
		assert.Nil(t, err)
		request.Header.Set("content-length", "1")
		resp, err = client.Do(request)
		assert.Nil(t, err)
		defer resp.Body.Close()
		assert.Equal(t, resp.StatusCode, http.StatusUnsupportedMediaType)
	})

	t.Run("idempotent_get_method", func(t *testing.T) {
		t.Parallel()
		request, err := http.NewRequestWithContext(
			t.Context(),
			http.MethodGet,
			server.URL()+pingProcedure+`?encoding=json&message={}`,
			strings.NewReader(""),
		)
		assert.Nil(t, err)
		resp, err := client.Do(request)
		assert.Nil(t, err)
		defer resp.Body.Close()
		assert.Equal(t, resp.StatusCode, http.StatusOK)
	})

	t.Run("prefixed_get_method", func(t *testing.T) {
		t.Parallel()
		request, err := http.NewRequestWithContext(
			t.Context(),
			http.MethodGet,
			server.URL()+"/prefixed"+pingProcedure+`?encoding=json&message={}`,
			strings.NewReader(""),
		)
		assert.Nil(t, err)
		resp, err := client.Do(request)
		assert.Nil(t, err)
		defer resp.Body.Close()
		assert.Equal(t, resp.StatusCode, http.StatusOK)
	})

	t.Run("method_not_allowed", func(t *testing.T) {
		t.Parallel()
		request, err := http.NewRequestWithContext(
			t.Context(),
			http.MethodGet,
			server.URL()+sumProcedure,
			strings.NewReader(""),
		)
		assert.Nil(t, err)
		resp, err := client.Do(request)
		assert.Nil(t, err)
		defer resp.Body.Close()
		assert.Equal(t, resp.StatusCode, http.StatusMethodNotAllowed)
		assert.Equal(t, resp.Header.Get("Allow"), http.MethodPost)
	})

	t.Run("unsupported_content_type", func(t *testing.T) {
		t.Parallel()
		request, err := http.NewRequestWithContext(
			t.Context(),
			http.MethodPost,
			server.URL()+pingProcedure,
			strings.NewReader("{}"),
		)
		assert.Nil(t, err)
		request.Header.Set("Content-Type", "application/x-custom-json")
		resp, err := client.Do(request)
		assert.Nil(t, err)
		defer resp.Body.Close()
		assert.Equal(t, resp.StatusCode, http.StatusUnsupportedMediaType)
		assert.Equal(t, resp.Header.Get("Accept-Post"), strings.Join([]string{
			"application/grpc",
			"application/grpc+json",
			"application/grpc+json; charset=utf-8",
			"application/grpc+proto",
			"application/grpc-web",
			"application/grpc-web+json",
			"application/grpc-web+json; charset=utf-8",
			"application/grpc-web+proto",
			"application/json",
			"application/json; charset=utf-8",
			"application/proto",
		}, ", "))
	})

	t.Run("charset_in_content_type_header", func(t *testing.T) {
		t.Parallel()
		req, err := http.NewRequestWithContext(
			t.Context(),
			http.MethodPost,
			server.URL()+pingProcedure,
			strings.NewReader("{}"),
		)
		assert.Nil(t, err)
		req.Header.Set("Content-Type", "application/json;Charset=Utf-8")
		resp, err := client.Do(req)
		assert.Nil(t, err)
		defer resp.Body.Close()
		assert.Equal(t, resp.StatusCode, http.StatusOK)
	})

	t.Run("unsupported_charset", func(t *testing.T) {
		t.Parallel()
		req, err := http.NewRequestWithContext(
			t.Context(),
			http.MethodPost,
			server.URL()+pingProcedure,
			strings.NewReader("{}"),
		)
		assert.Nil(t, err)
		req.Header.Set("Content-Type", "application/json; charset=shift-jis")
		resp, err := client.Do(req)
		assert.Nil(t, err)
		defer resp.Body.Close()
		assert.Equal(t, resp.StatusCode, http.StatusUnsupportedMediaType)
	})

	t.Run("unsupported_content_encoding", func(t *testing.T) {
		t.Parallel()
		req, err := http.NewRequestWithContext(
			t.Context(),
			http.MethodPost,
			server.URL()+pingProcedure,
			strings.NewReader("{}"),
		)
		assert.Nil(t, err)
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Content-Encoding", "invalid")
		resp, err := client.Do(req)
		assert.Nil(t, err)
		defer resp.Body.Close()
		assert.Equal(t, resp.StatusCode, http.StatusNotImplemented)

		type errorMessage struct {
			Code    string `json:"code,omitempty"`
			Message string `json:"message,omitempty"`
		}
		var message errorMessage
		err = json.NewDecoder(resp.Body).Decode(&message)
		assert.Nil(t, err)
		assert.Equal(t, message.Message, `unknown compression "invalid": supported encodings are gzip`)
		assert.Equal(t, message.Code, connect.CodeUnimplemented.String())
	})
}

func TestHandlerContentTypeParameters(t *testing.T) {
	t.Parallel()
	mux := http.NewServeMux()
	mux.Handle(pingv1connect.NewPingServiceHandler(successPingServer{}))
	server := memhttptest.NewServer(t, mux)
	testCases := []struct {
		name                string
		procedure           string
		requestContentType  string
		body                string
		expectStatus        int
		expectResponseCType string
	}{
		{
			name:                "unary_extra_parameter",
			procedure:           pingv1connect.PingServicePingProcedure,
			requestContentType:  "application/proto; foo=bar",
			expectStatus:        http.StatusOK,
			expectResponseCType: "application/proto",
		},
		{
			name:                "unary_uppercase_extra_parameter",
			procedure:           pingv1connect.PingServicePingProcedure,
			requestContentType:  "Application/Proto; Foo=Bar",
			expectStatus:        http.StatusOK,
			expectResponseCType: "application/proto",
		},
		{
			name:                "unary_json_extra_parameters",
			procedure:           pingv1connect.PingServicePingProcedure,
			requestContentType:  "application/json; foo=bar; charset=utf-8",
			body:                "{}",
			expectStatus:        http.StatusOK,
			expectResponseCType: "application/json",
		},
		{
			name:                "unary_proto_ignores_charset",
			procedure:           pingv1connect.PingServicePingProcedure,
			requestContentType:  "application/proto; charset=latin1",
			expectStatus:        http.StatusOK,
			expectResponseCType: "application/proto",
		},
		{
			name:               "unary_json_non_utf8_charset",
			procedure:          pingv1connect.PingServicePingProcedure,
			requestContentType: "application/json; foo=bar; charset=latin1",
			body:               "{}",
			expectStatus:       http.StatusUnsupportedMediaType,
		},
		{
			name:               "unary_json_middle_non_utf8_charset",
			procedure:          pingv1connect.PingServicePingProcedure,
			requestContentType: "application/json; a=1; charset=latin1; b=2",
			body:               "{}",
			expectStatus:       http.StatusUnsupportedMediaType,
		},
		{
			name:               "unary_json_empty_charset",
			procedure:          pingv1connect.PingServicePingProcedure,
			requestContentType: `application/json; charset=""`,
			body:               "{}",
			expectStatus:       http.StatusUnsupportedMediaType,
		},
		{
			name:               "unary_malformed_parameter",
			procedure:          pingv1connect.PingServicePingProcedure,
			requestContentType: "application/proto; foo",
			expectStatus:       http.StatusUnsupportedMediaType,
		},
		{
			name:                "stream_extra_parameter",
			procedure:           pingv1connect.PingServiceSumProcedure,
			requestContentType:  "application/connect+proto; foo=bar",
			expectStatus:        http.StatusOK,
			expectResponseCType: "application/connect+proto",
		},
		{
			name:                "stream_proto_ignores_charset",
			procedure:           pingv1connect.PingServiceSumProcedure,
			requestContentType:  "application/connect+proto; charset=latin1",
			expectStatus:        http.StatusOK,
			expectResponseCType: "application/connect+proto",
		},
		{
			name:                "stream_json_utf8_charset",
			procedure:           pingv1connect.PingServiceSumProcedure,
			requestContentType:  "application/connect+json; charset=UTF-8",
			expectStatus:        http.StatusOK,
			expectResponseCType: "application/connect+json",
		},
		{
			name:                "stream_json_last_utf8_charset",
			procedure:           pingv1connect.PingServiceSumProcedure,
			requestContentType:  "application/connect+json; a=1; b=2; charset=utf-8",
			expectStatus:        http.StatusOK,
			expectResponseCType: "application/connect+json",
		},
		{
			name:               "stream_json_last_non_utf8_charset",
			procedure:          pingv1connect.PingServiceSumProcedure,
			requestContentType: "application/connect+json; a=1; b=2; charset=latin1",
			expectStatus:       http.StatusUnsupportedMediaType,
		},
		{
			name:               "stream_json_non_utf8_charset",
			procedure:          pingv1connect.PingServiceSumProcedure,
			requestContentType: "application/connect+json; charset=latin1",
			expectStatus:       http.StatusUnsupportedMediaType,
		},
		{
			name:               "stream_missing_plus",
			procedure:          pingv1connect.PingServiceSumProcedure,
			requestContentType: "application/connectproto",
			expectStatus:       http.StatusUnsupportedMediaType,
		},
		{
			name:                "grpc_extra_parameter",
			procedure:           pingv1connect.PingServicePingProcedure,
			requestContentType:  "application/grpc+proto; foo=bar",
			expectStatus:        http.StatusOK,
			expectResponseCType: "application/grpc+proto",
		},
		{
			name:               "grpc_json_non_utf8_charset",
			procedure:          pingv1connect.PingServicePingProcedure,
			requestContentType: "application/grpc+json; charset=latin1",
			expectStatus:       http.StatusUnsupportedMediaType,
		},
		{
			name:                "grpcweb_extra_parameter",
			procedure:           pingv1connect.PingServicePingProcedure,
			requestContentType:  "application/grpc-web+proto; foo=bar",
			expectStatus:        http.StatusOK,
			expectResponseCType: "application/grpc-web+proto",
		},
		{
			name:               "grpcweb_json_non_utf8_charset",
			procedure:          pingv1connect.PingServicePingProcedure,
			requestContentType: "application/grpc-web+json; charset=latin1",
			expectStatus:       http.StatusUnsupportedMediaType,
		},
	}
	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()
			request, err := http.NewRequestWithContext(
				t.Context(),
				http.MethodPost,
				server.URL()+testCase.procedure,
				strings.NewReader(testCase.body),
			)
			assert.Nil(t, err)
			request.Header.Set("Content-Type", testCase.requestContentType)
			response, err := server.Client().Do(request)
			assert.Nil(t, err)
			defer response.Body.Close()
			assert.Equal(t, response.StatusCode, testCase.expectStatus)
			if testCase.expectResponseCType != "" {
				assert.Equal(t, response.Header.Get("Content-Type"), testCase.expectResponseCType)
			}
		})
	}
}

func TestHandlerExpiredDeadline(t *testing.T) {
	t.Parallel()
	var calls atomic.Int32
	mux := http.NewServeMux()
	mux.Handle(pingv1connect.NewPingServiceHandler(&pluggablePingServer{
		ping: func(context.Context, *connect.Request[pingv1.PingRequest]) (*connect.Response[pingv1.PingResponse], error) {
			calls.Add(1)
			return connect.NewResponse(&pingv1.PingResponse{}), nil
		},
		countUp: func(context.Context, *connect.Request[pingv1.CountUpRequest], *connect.ServerStream[pingv1.CountUpResponse]) error {
			calls.Add(1)
			return nil
		},
	}))
	server := memhttptest.NewServer(t, mux)
	testCases := []struct {
		name         string
		method       string
		procedure    string
		header       http.Header
		body         string
		expectStatus int
		// expectCode is read from the protocol's error encoding; zero means
		// the RPC must succeed and call the implementation.
		expectCode connect.Code
	}{
		{
			name:         "connect_unary_not_expired",
			method:       http.MethodPost,
			procedure:    pingv1connect.PingServicePingProcedure,
			header:       http.Header{"Content-Type": {"application/json"}, "Connect-Timeout-Ms": {"5000"}},
			body:         "{}",
			expectStatus: http.StatusOK,
		},
		{
			name:         "connect_unary",
			method:       http.MethodPost,
			procedure:    pingv1connect.PingServicePingProcedure,
			header:       http.Header{"Content-Type": {"application/json"}, "Connect-Timeout-Ms": {"0"}},
			body:         "{}",
			expectStatus: http.StatusGatewayTimeout,
			expectCode:   connect.CodeDeadlineExceeded,
		},
		{
			name:         "connect_unary_get",
			method:       http.MethodGet,
			procedure:    pingv1connect.PingServicePingProcedure + "?encoding=json&message={}",
			header:       http.Header{"Connect-Timeout-Ms": {"0"}},
			expectStatus: http.StatusGatewayTimeout,
			expectCode:   connect.CodeDeadlineExceeded,
		},
		{
			name:         "connect_server_stream",
			method:       http.MethodPost,
			procedure:    pingv1connect.PingServiceCountUpProcedure,
			header:       http.Header{"Content-Type": {"application/connect+json"}, "Connect-Timeout-Ms": {"0"}},
			body:         string([]byte{0, 0, 0, 0, 2}) + "{}",
			expectStatus: http.StatusOK,
			expectCode:   connect.CodeDeadlineExceeded,
		},
		{
			name:         "grpc_unary",
			method:       http.MethodPost,
			procedure:    pingv1connect.PingServicePingProcedure,
			header:       http.Header{"Content-Type": {"application/grpc"}, "Grpc-Timeout": {"0m"}},
			body:         string([]byte{0, 0, 0, 0, 0}),
			expectStatus: http.StatusOK,
			expectCode:   connect.CodeDeadlineExceeded,
		},
		{
			name:         "grpcweb_unary",
			method:       http.MethodPost,
			procedure:    pingv1connect.PingServicePingProcedure,
			header:       http.Header{"Content-Type": {"application/grpc-web"}, "Grpc-Timeout": {"0m"}},
			body:         string([]byte{0, 0, 0, 0, 0}),
			expectStatus: http.StatusOK,
			expectCode:   connect.CodeDeadlineExceeded,
		},
	}
	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()
			request, err := http.NewRequestWithContext(
				t.Context(),
				testCase.method,
				server.URL()+testCase.procedure,
				strings.NewReader(testCase.body),
			)
			assert.Nil(t, err)
			request.Header = testCase.header
			response, err := server.Client().Do(request)
			assert.Nil(t, err)
			defer response.Body.Close()
			body, err := io.ReadAll(response.Body)
			assert.Nil(t, err)
			assert.Equal(t, response.StatusCode, testCase.expectStatus)
			if testCase.expectCode == 0 {
				return
			}
			assert.Equal(t, readErrorCode(t, response, body), testCase.expectCode)
		})
	}
	// Only the unexpired request may reach the implementation.
	t.Cleanup(func() {
		assert.Equal(t, calls.Load(), 1)
	})
}

// readErrorCode extracts the error code from a raw Connect, gRPC, or gRPC-Web
// response.
func readErrorCode(t *testing.T, response *http.Response, body []byte) connect.Code {
	t.Helper()
	var code connect.Code
	switch contentType := response.Header.Get("Content-Type"); {
	case strings.HasPrefix(contentType, "application/grpc"):
		// A trailers-only response puts the status in the headers.
		status := response.Trailer.Get("Grpc-Status")
		if status == "" {
			status = response.Header.Get("Grpc-Status")
		}
		numeric, err := strconv.Atoi(status)
		assert.Nil(t, err)
		code = connect.Code(numeric)
	case strings.HasPrefix(contentType, "application/connect+"):
		// The end-of-stream message is the last envelope in the body.
		var endStream struct {
			Error struct {
				Code connect.Code `json:"code"`
			} `json:"error"`
		}
		for len(body) >= 5 {
			size := binary.BigEndian.Uint32(body[1:5])
			payload := body[5 : 5+size]
			if body[0]&2 != 0 {
				assert.Nil(t, json.Unmarshal(payload, &endStream))
			}
			body = body[5+size:]
		}
		code = endStream.Error.Code
	default:
		var unaryError struct {
			Code connect.Code `json:"code"`
		}
		assert.Nil(t, json.Unmarshal(body, &unaryError))
		code = unaryError.Code
	}
	return code
}

func TestHandlerMaliciousPrefix(t *testing.T) {
	t.Parallel()
	mux := http.NewServeMux()
	mux.Handle(pingv1connect.NewPingServiceHandler(successPingServer{}))
	server := memhttptest.NewServer(t, mux)

	const (
		concurrency  = 256
		spuriousSize = 1024 * 1024 * 512 // 512 MB
	)
	var wg sync.WaitGroup
	start := make(chan struct{})
	for range concurrency {
		body := make([]byte, 16)
		// Envelope prefix indicates a large payload which we're not actually
		// sending.
		binary.BigEndian.PutUint32(body[1:5], spuriousSize)
		req, err := http.NewRequestWithContext(
			t.Context(),
			http.MethodPost,
			server.URL()+pingv1connect.PingServicePingProcedure,
			bytes.NewReader(body),
		)
		assert.Nil(t, err)
		req.Header.Set("Content-Type", "application/grpc")
		wg.Add(1)
		go func(req *http.Request) {
			defer wg.Done()
			<-start
			response, err := server.Client().Do(req)
			if err == nil {
				_, _ = io.Copy(io.Discard, response.Body)
				response.Body.Close()
			}
		}(req)
	}
	close(start)
	wg.Wait()
}

func TestDynamicHandler(t *testing.T) {
	t.Parallel()
	initializer := func(spec connect.Spec, msg any) error {
		dynamic, ok := msg.(*dynamicpb.Message)
		if !ok {
			return nil
		}
		desc, ok := spec.Schema.(protoreflect.MethodDescriptor)
		if !ok {
			return fmt.Errorf("invalid schema type %T for %T message", spec.Schema, dynamic)
		}
		if spec.IsClient {
			*dynamic = *dynamicpb.NewMessage(desc.Output())
		} else {
			*dynamic = *dynamicpb.NewMessage(desc.Input())
		}
		return nil
	}
	t.Run("unary", func(t *testing.T) {
		t.Parallel()
		desc, err := protoregistry.GlobalFiles.FindDescriptorByName("connect.ping.v1.PingService.Ping")
		assert.Nil(t, err)
		methodDesc, ok := desc.(protoreflect.MethodDescriptor)
		assert.True(t, ok)
		dynamicPing := func(_ context.Context, req *connect.Request[dynamicpb.Message]) (*connect.Response[dynamicpb.Message], error) {
			got := req.Msg.Get(methodDesc.Input().Fields().ByName("number")).Int()
			msg := dynamicpb.NewMessage(methodDesc.Output())
			msg.Set(
				methodDesc.Output().Fields().ByName("number"),
				protoreflect.ValueOfInt64(got),
			)
			return connect.NewResponse(msg), nil
		}
		mux := http.NewServeMux()
		mux.Handle("/connect.ping.v1.PingService/Ping",
			connect.NewUnaryHandler(
				"/connect.ping.v1.PingService/Ping",
				dynamicPing,
				connect.WithSchema(methodDesc),
				connect.WithIdempotency(connect.IdempotencyNoSideEffects),
				connect.WithRequestInitializer(initializer),
			),
		)
		server := memhttptest.NewServer(t, mux)
		client := pingv1connect.NewPingServiceClient(server.Client(), server.URL())
		rsp, err := client.Ping(t.Context(), connect.NewRequest(&pingv1.PingRequest{
			Number: 42,
		}))
		if !assert.Nil(t, err) {
			return
		}
		got := rsp.Msg.Number
		assert.Equal(t, got, 42)
	})
	t.Run("clientStream", func(t *testing.T) {
		t.Parallel()
		desc, err := protoregistry.GlobalFiles.FindDescriptorByName("connect.ping.v1.PingService.Sum")
		assert.Nil(t, err)
		methodDesc, ok := desc.(protoreflect.MethodDescriptor)
		assert.True(t, ok)
		dynamicSum := func(_ context.Context, stream *connect.ClientStream[dynamicpb.Message]) (*connect.Response[dynamicpb.Message], error) {
			var sum int64
			for stream.Receive() {
				got := stream.Msg().Get(
					methodDesc.Input().Fields().ByName("number"),
				).Int()
				sum += got
			}
			msg := dynamicpb.NewMessage(methodDesc.Output())
			msg.Set(
				methodDesc.Output().Fields().ByName("sum"),
				protoreflect.ValueOfInt64(sum),
			)
			return connect.NewResponse(msg), nil
		}
		mux := http.NewServeMux()
		mux.Handle("/connect.ping.v1.PingService/Sum",
			connect.NewClientStreamHandler(
				"/connect.ping.v1.PingService/Sum",
				dynamicSum,
				connect.WithSchema(methodDesc),
				connect.WithRequestInitializer(initializer),
			),
		)
		server := memhttptest.NewServer(t, mux)
		client := pingv1connect.NewPingServiceClient(server.Client(), server.URL())
		stream := client.Sum(t.Context())
		assert.Nil(t, stream.Send(&pingv1.SumRequest{Number: 42}))
		assert.Nil(t, stream.Send(&pingv1.SumRequest{Number: 42}))
		rsp, err := stream.CloseAndReceive()
		if !assert.Nil(t, err) {
			return
		}
		assert.Equal(t, rsp.Msg.Sum, 42*2)
	})
	t.Run("clientStreamSimple", func(t *testing.T) {
		t.Parallel()
		desc, err := protoregistry.GlobalFiles.FindDescriptorByName("connect.ping.v1.PingService.Sum")
		assert.Nil(t, err)
		methodDesc, ok := desc.(protoreflect.MethodDescriptor)
		assert.True(t, ok)
		dynamicSum := func(_ context.Context, stream *connect.ClientStream[dynamicpb.Message]) (*dynamicpb.Message, error) {
			var sum int64
			for stream.Receive() {
				got := stream.Msg().Get(
					methodDesc.Input().Fields().ByName("number"),
				).Int()
				sum += got
			}
			msg := dynamicpb.NewMessage(methodDesc.Output())
			msg.Set(
				methodDesc.Output().Fields().ByName("sum"),
				protoreflect.ValueOfInt64(sum),
			)
			return msg, nil
		}
		mux := http.NewServeMux()
		mux.Handle("/connect.ping.v1.PingService/Sum",
			connect.NewClientStreamHandlerSimple(
				"/connect.ping.v1.PingService/Sum",
				dynamicSum,
				connect.WithSchema(methodDesc),
				connect.WithRequestInitializer(initializer),
			),
		)
		server := memhttptest.NewServer(t, mux)
		client := pingv1connect.NewPingServiceClient(server.Client(), server.URL())
		stream := client.Sum(t.Context())
		assert.Nil(t, stream.Send(&pingv1.SumRequest{Number: 42}))
		assert.Nil(t, stream.Send(&pingv1.SumRequest{Number: 42}))
		rsp, err := stream.CloseAndReceive()
		if !assert.Nil(t, err) {
			return
		}
		assert.Equal(t, rsp.Msg.Sum, 42*2)
	})
	t.Run("serverStream", func(t *testing.T) {
		t.Parallel()
		desc, err := protoregistry.GlobalFiles.FindDescriptorByName("connect.ping.v1.PingService.CountUp")
		assert.Nil(t, err)
		methodDesc, ok := desc.(protoreflect.MethodDescriptor)
		assert.True(t, ok)
		dynamicCountUp := func(_ context.Context, req *connect.Request[dynamicpb.Message], stream *connect.ServerStream[dynamicpb.Message]) error {
			number := req.Msg.Get(methodDesc.Input().Fields().ByName("number")).Int()
			for i := int64(1); i <= number; i++ {
				msg := dynamicpb.NewMessage(methodDesc.Output())
				msg.Set(
					methodDesc.Output().Fields().ByName("number"),
					protoreflect.ValueOfInt64(i),
				)
				if err := stream.Send(msg); err != nil {
					return err
				}
			}
			return nil
		}
		mux := http.NewServeMux()
		mux.Handle("/connect.ping.v1.PingService/CountUp",
			connect.NewServerStreamHandler(
				"/connect.ping.v1.PingService/CountUp",
				dynamicCountUp,
				connect.WithSchema(methodDesc),
				connect.WithRequestInitializer(initializer),
			),
		)
		server := memhttptest.NewServer(t, mux)
		client := pingv1connect.NewPingServiceClient(server.Client(), server.URL())
		stream, err := client.CountUp(t.Context(), connect.NewRequest(&pingv1.CountUpRequest{
			Number: 2,
		}))
		if !assert.Nil(t, err) {
			return
		}
		var sum int64
		for stream.Receive() {
			sum += stream.Msg().Number
		}
		assert.Nil(t, stream.Err())
		assert.Equal(t, sum, 3) // 1 + 2
	})
	t.Run("bidi", func(t *testing.T) {
		t.Parallel()
		desc, err := protoregistry.GlobalFiles.FindDescriptorByName("connect.ping.v1.PingService.CumSum")
		assert.Nil(t, err)
		methodDesc, ok := desc.(protoreflect.MethodDescriptor)
		assert.True(t, ok)
		dynamicCumSum := func(
			_ context.Context,
			stream *connect.BidiStream[dynamicpb.Message, dynamicpb.Message],
		) error {
			var sum int64
			for {
				msg, err := stream.Receive()
				if errors.Is(err, io.EOF) {
					return nil
				} else if err != nil {
					return err
				}
				got := msg.Get(methodDesc.Input().Fields().ByName("number")).Int()
				sum += got
				out := dynamicpb.NewMessage(methodDesc.Output())
				out.Set(
					methodDesc.Output().Fields().ByName("sum"),
					protoreflect.ValueOfInt64(sum),
				)
				if err := stream.Send(out); err != nil {
					return err
				}
			}
		}
		mux := http.NewServeMux()
		mux.Handle("/connect.ping.v1.PingService/CumSum",
			connect.NewBidiStreamHandler(
				"/connect.ping.v1.PingService/CumSum",
				dynamicCumSum,
				connect.WithSchema(methodDesc),
				connect.WithRequestInitializer(initializer),
			),
		)
		server := memhttptest.NewServer(t, mux)
		client := pingv1connect.NewPingServiceClient(server.Client(), server.URL())
		stream := client.CumSum(t.Context())
		assert.Nil(t, stream.Send(&pingv1.CumSumRequest{Number: 1}))
		msg, err := stream.Receive()
		if !assert.Nil(t, err) {
			return
		}
		assert.Equal(t, msg.Sum, int64(1))
		assert.Nil(t, stream.CloseRequest())
		assert.Nil(t, stream.CloseResponse())
	})
	t.Run("option", func(t *testing.T) {
		t.Parallel()
		desc, err := protoregistry.GlobalFiles.FindDescriptorByName("connect.ping.v1.PingService.Ping")
		assert.Nil(t, err)
		methodDesc, ok := desc.(protoreflect.MethodDescriptor)
		assert.True(t, ok)
		dynamicPing := func(_ context.Context, req *connect.Request[dynamicpb.Message]) (*connect.Response[dynamicpb.Message], error) {
			got := req.Msg.Get(methodDesc.Input().Fields().ByName("number")).Int()
			msg := dynamicpb.NewMessage(methodDesc.Output())
			msg.Set(
				methodDesc.Output().Fields().ByName("number"),
				protoreflect.ValueOfInt64(got),
			)
			return connect.NewResponse(msg), nil
		}
		optionCalled := false
		mux := http.NewServeMux()
		mux.Handle("/connect.ping.v1.PingService/Ping",
			connect.NewUnaryHandler(
				"/connect.ping.v1.PingService/Ping",
				dynamicPing,
				connect.WithSchema(methodDesc),
				connect.WithIdempotency(connect.IdempotencyNoSideEffects),
				connect.WithRequestInitializer(
					func(spec connect.Spec, msg any) error {
						assert.NotNil(t, spec)
						assert.NotNil(t, msg)
						dynamic, ok := msg.(*dynamicpb.Message)
						if !assert.True(t, ok) {
							return fmt.Errorf("unexpected message type: %T", msg)
						}
						*dynamic = *dynamicpb.NewMessage(methodDesc.Input())
						optionCalled = true
						return nil
					},
				),
			),
		)
		server := memhttptest.NewServer(t, mux)
		client := pingv1connect.NewPingServiceClient(server.Client(), server.URL())
		rsp, err := client.Ping(t.Context(), connect.NewRequest(&pingv1.PingRequest{
			Number: 42,
		}))
		if !assert.Nil(t, err) {
			return
		}
		got := rsp.Msg.Number
		assert.Equal(t, got, 42)
		assert.True(t, optionCalled)
	})
}

func TestHandlerWithRequestGate(t *testing.T) {
	t.Parallel()
	errRejected := connect.NewError(connect.CodeUnauthenticated, errors.New("no credentials"))
	const tokenHeader = "Test-Token"

	t.Run("rejects_before_decode", func(t *testing.T) {
		t.Parallel()
		var handlerCalls, gateCalls int
		var gateSpec connect.Spec
		var gatePeer connect.Peer
		var gateToken string
		mux := http.NewServeMux()
		mux.Handle(pingv1connect.NewPingServiceHandler(
			&pluggablePingServer{ping: func(context.Context, *connect.Request[pingv1.PingRequest]) (*connect.Response[pingv1.PingResponse], error) {
				handlerCalls++
				return connect.NewResponse(&pingv1.PingResponse{}), nil
			}},
			connect.WithRequestGate(func(ctx context.Context, spec connect.Spec, peer connect.Peer, header http.Header) (context.Context, error) {
				gateCalls++
				gateSpec, gatePeer, gateToken = spec, peer, header.Get(tokenHeader)
				return nil, errRejected
			}),
		))
		server := memhttptest.NewServer(t, mux)

		// A body that cannot be unmarshaled. Without a gate this request gets
		// 400 invalid_argument from the codec, so a 401 proves that the gate ran
		// before the receive.
		request, err := http.NewRequestWithContext(
			t.Context(),
			http.MethodPost,
			server.URL()+pingv1connect.PingServicePingProcedure,
			bytes.NewReader([]byte("invalid message")),
		)
		assert.Nil(t, err)
		request.Header.Set("Content-Type", "application/proto")
		request.Header.Set(tokenHeader, "sesame")
		response, err := server.Client().Do(request)
		assert.Nil(t, err)
		defer response.Body.Close()
		body, err := io.ReadAll(response.Body)
		assert.Nil(t, err)
		assert.Equal(t, response.StatusCode, http.StatusUnauthorized)
		assert.True(t, strings.Contains(string(body), "no credentials"), assert.Sprintf("body: %s", body))
		assert.Equal(t, gateCalls, 1)
		assert.Equal(t, handlerCalls, 0)
		assert.Equal(t, gateSpec.Procedure, pingv1connect.PingServicePingProcedure)
		assert.Equal(t, gateSpec.StreamType, connect.StreamTypeUnary)
		assert.Equal(t, gateToken, "sesame")
		assert.NotZero(t, gatePeer.Addr)
	})

	t.Run("passes_context_to_handler", func(t *testing.T) {
		t.Parallel()
		type gateKey struct{}
		var seen any
		mux := http.NewServeMux()
		mux.Handle(pingv1connect.NewPingServiceHandler(
			&pluggablePingServer{ping: func(ctx context.Context, request *connect.Request[pingv1.PingRequest]) (*connect.Response[pingv1.PingResponse], error) {
				seen = ctx.Value(gateKey{})
				return connect.NewResponse(&pingv1.PingResponse{Number: request.Msg.GetNumber()}), nil
			}},
			connect.WithRequestGate(func(ctx context.Context, _ connect.Spec, _ connect.Peer, _ http.Header) (context.Context, error) {
				return context.WithValue(ctx, gateKey{}, "gated"), nil
			}),
		))
		server := memhttptest.NewServer(t, mux)
		client := pingv1connect.NewPingServiceClient(server.Client(), server.URL())
		response, err := client.Ping(t.Context(), connect.NewRequest(&pingv1.PingRequest{Number: 42}))
		assert.Nil(t, err)
		assert.Equal(t, response.Msg.GetNumber(), int64(42))
		assert.Equal(t, seen, "gated")
	})

	t.Run("runs_in_order", func(t *testing.T) {
		t.Parallel()
		var order []string
		gate := func(name string, err error) connect.HandlerOption {
			return connect.WithRequestGate(func(ctx context.Context, _ connect.Spec, _ connect.Peer, _ http.Header) (context.Context, error) {
				order = append(order, name)
				return ctx, err
			})
		}
		mux := http.NewServeMux()
		mux.Handle(pingv1connect.NewPingServiceHandler(
			successPingServer{},
			gate("first", nil),
			gate("second", errRejected),
			gate("third", nil),
		))
		server := memhttptest.NewServer(t, mux)
		client := pingv1connect.NewPingServiceClient(server.Client(), server.URL())
		_, err := client.Ping(t.Context(), connect.NewRequest(&pingv1.PingRequest{}))
		assert.Equal(t, connect.CodeOf(err), connect.CodeUnauthenticated)
		// The third gate does not run: the second short-circuits the RPC.
		assert.Equal(t, order, []string{"first", "second"})
	})

	t.Run("panics_on_nil_gate", func(t *testing.T) {
		t.Parallel()
		assert.Panics(t, func() { connect.WithRequestGate(nil) })
	})

	t.Run("gates_streaming_procedures", func(t *testing.T) {
		t.Parallel()
		var gateStreamType connect.StreamType
		mux := http.NewServeMux()
		mux.Handle(pingv1connect.NewPingServiceHandler(
			successPingServer{},
			connect.WithRequestGate(func(_ context.Context, spec connect.Spec, _ connect.Peer, _ http.Header) (context.Context, error) {
				gateStreamType = spec.StreamType
				return nil, errRejected
			}),
		))
		server := memhttptest.NewServer(t, mux)
		client := pingv1connect.NewPingServiceClient(server.Client(), server.URL())
		stream := client.CumSum(t.Context())
		assert.Nil(t, stream.Send(&pingv1.CumSumRequest{Number: 1}))
		_, err := stream.Receive()
		assert.Equal(t, connect.CodeOf(err), connect.CodeUnauthenticated)
		assert.Equal(t, gateStreamType, connect.StreamTypeBidi)
		assert.Nil(t, stream.CloseRequest())
		assert.Nil(t, stream.CloseResponse())
	})
}

type successPingServer struct {
	pingv1connect.UnimplementedPingServiceHandler
}

func (successPingServer) Ping(context.Context, *connect.Request[pingv1.PingRequest]) (*connect.Response[pingv1.PingResponse], error) {
	return &connect.Response[pingv1.PingResponse]{}, nil
}
