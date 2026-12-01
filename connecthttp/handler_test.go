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
	"testing"

	"connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/internal/assert"
	pingv1 "connectrpc.com/connect/v2/internal/gen/connect/ping/v1"
)

func TestHandlerConnectGet(t *testing.T) {
	t.Parallel()
	spec := connect.Spec{
		StreamType:       connect.StreamTypeUnary,
		IdempotencyLevel: connect.IdempotencyNoSideEffects,
		Procedure:        "/test.Service/Method",
	}
	handler := newTestProcedureHandler(spec, func(context.Context, connect.Spec, connect.ServerStream) error {
		return nil
	})
	t.Run("method_not_allowed", func(t *testing.T) {
		t.Parallel()
		request := httptest.NewRequestWithContext(t.Context(), http.MethodPut, spec.Procedure, nil)
		responseWriter := httptest.NewRecorder()
		handler.ServeHTTP(responseWriter, request)
		assert.Equal(t, responseWriter.Code, http.StatusMethodNotAllowed)
		assert.Equal(t, responseWriter.Header().Get("Allow"), "GET, POST")
	})
	t.Run("grpc_encoding", func(t *testing.T) {
		t.Parallel()
		// GET is only for Connect, even if the content type the encoding
		// names belongs to another protocol.
		request := httptest.NewRequestWithContext(t.Context(), http.MethodGet, spec.Procedure+"?encoding=grpc&message=", nil)
		responseWriter := httptest.NewRecorder()
		handler.ServeHTTP(responseWriter, request)
		assert.Equal(t, responseWriter.Code, http.StatusUnsupportedMediaType)
	})
}

func TestHandlerResponseHeadersNotShared(t *testing.T) {
	t.Parallel()
	// Middleware may edit response header values in place. That must not
	// leak into later responses.
	spec := connect.Spec{StreamType: connect.StreamTypeUnary, Procedure: "/test.Service/Method"}
	handler := newTestProcedureHandler(spec, func(_ context.Context, _ connect.Spec, stream connect.ServerStream) error {
		if err := stream.Receive(&pingv1.PingRequest{}); err != nil {
			return err
		}
		return stream.Send(&pingv1.PingResponse{})
	})
	testCases := []struct {
		name        string
		contentType string
		body        []byte
	}{
		{name: "connect", contentType: connectUnaryContentTypePrefix + connect.CodecNameProto},
		{name: "grpc", contentType: grpcContentTypeDefault, body: make([]byte, 5)},
	}
	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()
			serve := func() *httptest.ResponseRecorder {
				request := httptest.NewRequestWithContext(t.Context(), http.MethodPost, spec.Procedure, bytes.NewReader(testCase.body))
				request.Header.Set(headerContentType, testCase.contentType)
				responseWriter := httptest.NewRecorder()
				handler.ServeHTTP(responseWriter, request)
				return responseWriter
			}
			first := serve()
			want := first.Result()
			for _, values := range first.Header() {
				for i := range values {
					values[i] = "mutated"
				}
			}
			got := serve().Result()
			assert.Equal(t, got.Header, want.Header)
			assert.Equal(t, got.Trailer, want.Trailer)
		})
	}
}
