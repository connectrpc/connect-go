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
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/internal/assert"
	pingv1 "connectrpc.com/connect/v2/internal/gen/connect/ping/v1"
)

func TestServerStreamUnaryTrailersAfterSend(t *testing.T) {
	t.Parallel()
	// Trailers set after a unary Send, for example by an interceptor, reach
	// gRPC and gRPC-Web clients. Connect unary sends trailers as headers with
	// the response, so it can't send them.
	spec := connect.Spec{StreamType: connect.StreamTypeUnary, Procedure: "/test.Service/Method"}
	handler := newTestProcedureHandler(spec, func(ctx context.Context, _ connect.Spec, stream connect.ServerStream) error {
		info, _ := connect.CallInfoForServerContext(ctx)
		if err := stream.Receive(&pingv1.PingRequest{}); err != nil {
			return err
		}
		info.ResponseTrailer().Set("X-Before", "before")
		if err := stream.Send(&pingv1.PingResponse{}); err != nil {
			return err
		}
		info.ResponseTrailer().Set("X-After", "after")
		return nil
	})
	serve := func(t *testing.T, contentType string, body []byte) *httptest.ResponseRecorder {
		t.Helper()
		request := httptest.NewRequestWithContext(t.Context(), http.MethodPost, spec.Procedure, bytes.NewReader(body))
		request.Header.Set(headerContentType, contentType)
		responseWriter := httptest.NewRecorder()
		handler.ServeHTTP(responseWriter, request)
		return responseWriter
	}
	t.Run("grpc", func(t *testing.T) {
		t.Parallel()
		trailer := serve(t, grpcContentTypeDefault, make([]byte, 5)).Result().Trailer
		assert.Equal(t, trailer.Get(grpcHeaderStatus), "0")
		assert.Equal(t, trailer.Get("X-Before"), "before")
		assert.Equal(t, trailer.Get("X-After"), "after")
	})
	t.Run("grpcweb", func(t *testing.T) {
		t.Parallel()
		body := serve(t, grpcWebContentTypeDefault, make([]byte, 5)).Body.String()
		assert.True(t, strings.Contains(body, "x-before: before\r\n"))
		assert.True(t, strings.Contains(body, "x-after: after\r\n"))
	})
	t.Run("connect", func(t *testing.T) {
		t.Parallel()
		header := serve(t, connectUnaryContentTypePrefix+connect.CodecNameProto, nil).Header()
		assert.Equal(t, header.Get(connectUnaryTrailerPrefix+"X-Before"), "before")
		assert.Equal(t, header.Get(connectUnaryTrailerPrefix+"X-After"), "")
	})
}

func TestServerStreamCloseDoesNotDrainBody(t *testing.T) {
	t.Parallel()
	spec := connect.Spec{StreamType: connect.StreamTypeBidi, Procedure: "/test.Service/Method"}
	handler := newTestProcedureHandler(spec, func(context.Context, connect.Spec, connect.ServerStream) error {
		return connect.NewError(connect.CodeAborted, "done early")
	})
	body := &endlessBody{}
	request := httptest.NewRequestWithContext(t.Context(), http.MethodPost, spec.Procedure, nil)
	request.Body = body
	request.Header.Set(headerContentType, connectStreamingContentTypePrefix+connect.CodecNameProto)
	responseWriter := httptest.NewRecorder()
	handler.ServeHTTP(responseWriter, request)
	assert.True(t, body.closed)
	assert.Zero(t, body.reads)
	assert.True(t, strings.Contains(responseWriter.Body.String(), "done early"))
}

// endlessBody is a request body that never ends. It records reads and
// whether it was closed.
type endlessBody struct {
	reads  int
	closed bool
}

func (b *endlessBody) Read(data []byte) (int, error) {
	b.reads++
	return len(data), nil
}

func (b *endlessBody) Close() error {
	b.closed = true
	return nil
}

func newTestProcedureHandler(spec connect.Spec, serverFunc connect.ServerFunc) http.Handler {
	server := connect.NewServer()
	server.Register(connect.Method{Spec: spec, Handler: serverFunc})
	opts := defaultOptions()
	return newProcedureHandler(server, spec, &opts)
}
