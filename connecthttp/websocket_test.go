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
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/internal/assert"
	"github.com/coder/websocket"
)

func TestWebSocketParseMarker(t *testing.T) {
	t.Parallel()
	const text, binary = websocket.MessageText, websocket.MessageBinary
	tests := []struct {
		name        string
		messageType websocket.MessageType
		data        string
		codecName   string
		wantMarker  byte
		wantPayload string
		wantErr     string
	}{
		{name: "metadata", messageType: text, data: "M[]", codecName: connect.CodecNameProto, wantMarker: 'M', wantPayload: "[]"},
		{name: "end_stream", messageType: text, data: "S{}", codecName: connect.CodecNameProto, wantMarker: 'S', wantPayload: "{}"},
		{name: "client_end_stream", messageType: text, data: "C", codecName: connect.CodecNameProto, wantMarker: 'C'},
		{name: "binary_body", messageType: binary, data: "B\x08\xff", codecName: connect.CodecNameProto, wantMarker: 'B', wantPayload: "\x08\xff"},
		{name: "text_body", messageType: text, data: "B{}", codecName: connect.CodecNameJSON, wantMarker: 'B', wantPayload: "{}"},
		// Section 6.1: an empty B goes to the codec, under either codec.
		{name: "empty_binary_body", messageType: binary, data: "B", codecName: connect.CodecNameProto, wantMarker: 'B'},
		{name: "empty_text_body", messageType: text, data: "B", codecName: connect.CodecNameJSON, wantMarker: 'B'},
		{name: "empty_message", messageType: text, data: "", codecName: connect.CodecNameProto, wantErr: "empty message"},
		{name: "unknown_marker", messageType: text, data: "X{}", codecName: connect.CodecNameProto, wantErr: "unknown marker 0x58"},
		{name: "body_in_text_frame", messageType: text, data: "B", codecName: connect.CodecNameProto, wantErr: "expected a binary frame"},
		{name: "body_in_binary_frame", messageType: binary, data: "B{}", codecName: connect.CodecNameJSON, wantErr: "expected a text frame"},
		{name: "metadata_in_binary_frame", messageType: binary, data: "M[]", codecName: connect.CodecNameProto, wantErr: "expected a text frame"},
		{name: "client_end_stream_with_payload", messageType: text, data: "C{}", codecName: connect.CodecNameProto, wantErr: "C message has a payload"},
		{name: "metadata_without_payload", messageType: text, data: "M", codecName: connect.CodecNameProto, wantErr: "M message has no payload"},
		{name: "end_stream_without_payload", messageType: text, data: "S", codecName: connect.CodecNameProto, wantErr: "S message has no payload"},
		{name: "invalid_utf8", messageType: text, data: "M\xff", codecName: connect.CodecNameProto, wantErr: "invalid UTF-8"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			buffer := bytes.NewBufferString(test.data)
			marker, err := websocketParseMarker(test.messageType, buffer, test.codecName)
			if test.wantErr != "" {
				assert.NotNil(t, err)
				assert.Equal(t, connect.CodeOf(err), connect.CodeInternal)
				assert.True(t, strings.Contains(err.Message(), test.wantErr), assert.Sprintf("message %q", err.Message()))
				assert.True(t, errors.Is(err, errWebSocketProtocol) || errors.Is(err, errWebSocketInvalidUTF8))
				return
			}
			assert.Nil(t, err)
			assert.Equal(t, marker, test.wantMarker)
			assert.Equal(t, buffer.String(), test.wantPayload)
		})
	}
}

func TestWebSocketDecodeMetadata(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name       string
		payload    string
		fromClient bool
		want       http.Header
		wantKeys   []string
		wantErr    string
	}{
		{name: "empty", payload: "[]", want: http.Header{}},
		{name: "key_order", payload: `[["x-b","1"],["x-a","2"]]`, want: http.Header{"X-A": {"2"}, "X-B": {"1"}}, wantKeys: []string{"x-b", "x-a"}},
		{name: "entries", payload: `[["x-a","1","2"],["x-b",""]]`, want: http.Header{"X-A": {"1", "2"}, "X-B": {""}}},
		{name: "trimmed", payload: `[["x-a"," \t1 2\t ","  "]]`, want: http.Header{"X-A": {"1 2", ""}}},
		{name: "bin_value_unchecked", payload: `[["x-a-bin","café"]]`, fromClient: true, want: http.Header{"X-A-Bin": {"café"}}},
		{name: "reserved_from_server", payload: `[["cookie","a"]]`, want: http.Header{"Cookie": {"a"}}},
		{name: "reserved_from_client", payload: `[["cookie","a"]]`, fromClient: true, wantErr: `key "cookie" is reserved`},
		{name: "reserved_prefix_from_client", payload: `[["proxy-authorization","a"]]`, fromClient: true, wantErr: `key "proxy-authorization" is reserved`},
		{name: "connect_prefix_from_client", payload: `[["connect-timeout-ms","1"]]`, fromClient: true, wantErr: `key "connect-timeout-ms" is reserved`},
		{name: "null", payload: "null", wantErr: "M message is null"},
		{name: "object", payload: `{"x-a":["1"]}`, wantErr: "not an array of string arrays"},
		{name: "element_not_string", payload: `[["x-a",1]]`, wantErr: "not an array of string arrays"},
		{name: "null_element", payload: `[["x-a",null]]`, wantErr: "null element"},
		{name: "key_only", payload: `[["x-a"]]`, wantErr: "needs a key and at least one value"},
		{name: "empty_key", payload: `[["","1"]]`, wantErr: "empty key"},
		{name: "invalid_key", payload: `[["x a","1"]]`, wantErr: "not a valid header name"},
		{name: "upper_case_key", payload: `[["X-A","1"]]`, wantErr: "not lower-case"},
		{name: "duplicate_key", payload: `[["x-a","1"],["x-a","2"]]`, wantErr: "more than once"},
		{name: "control_character", payload: `[["x-a","a\nb"]]`, wantErr: "not a valid header value"},
		{name: "delete_character", payload: `[["x-a","\u007f"]]`, wantErr: "not a valid header value"},
		{name: "obs_text", payload: `[["x-a","café"]]`, wantErr: "not a valid header value"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			got, gotKeys, err := websocketDecodeMetadata([]byte(test.payload), test.fromClient)
			if test.wantErr != "" {
				assert.NotNil(t, err)
				assert.Equal(t, connect.CodeOf(err), connect.CodeInternal)
				assert.True(t, strings.Contains(err.Message(), test.wantErr), assert.Sprintf("message %q", err.Message()))
				assert.ErrorIs(t, err, errWebSocketProtocol)
				return
			}
			assert.Nil(t, err)
			assert.Equal(t, got, test.want)
			if test.wantKeys != nil {
				assert.Equal(t, gotKeys, test.wantKeys)
			}
		})
	}
}

func TestWebSocketRequestHeader(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name      string
		allowed   []string
		handshake http.Header
		payload   string
		want      http.Header
		wantErr   string
	}{
		{name: "app_header", allowed: []string{"x-tenant"}, payload: `[["x-tenant","a"]]`, want: http.Header{"X-Tenant": {"a"}}},
		{
			name:      "browser_header",
			allowed:   []string{"accept-language"},
			handshake: http.Header{"Accept-Language": {"de"}},
			payload:   `[["accept-language","en"]]`,
			want:      http.Header{"Accept-Language": {"en"}},
		},
		{
			name:      "bearer_token",
			allowed:   []string{"authorization"},
			handshake: http.Header{"Authorization": {"Basic dTpw"}},
			payload:   `[["authorization","Bearer a"]]`,
			want:      http.Header{"Authorization": {"Bearer a"}},
		},
		{
			name:      "proxy_header_on_handshake",
			allowed:   []string{"x-forwarded-user"},
			handshake: http.Header{"X-Forwarded-User": {"proxy"}},
			payload:   `[["x-forwarded-user","client"]]`,
			want:      http.Header{"X-Forwarded-User": {"client"}},
		},
		{
			name:      "proxy_header_on_handshake_unlisted",
			handshake: http.Header{"X-Forwarded-User": {"proxy"}},
			payload:   `[["x-forwarded-user","client"]]`,
			wantErr:   `key "x-forwarded-user" is not on the server's allow list`,
		},
		{
			name:    "proxy_headers_not_on_handshake",
			allowed: []string{"forwarded", "x-forwarded-for", "x-real-ip"},
			payload: `[["x-forwarded-for","a"],["forwarded","b"],["x-real-ip","c"]]`,
			want:    http.Header{"X-Forwarded-For": {"a"}, "Forwarded": {"b"}, "X-Real-Ip": {"c"}},
		},
		{
			name:    "proxy_headers_not_on_handshake_unlisted",
			payload: `[["x-forwarded-for","a"],["forwarded","b"],["x-real-ip","c"]]`,
			wantErr: `keys "x-forwarded-for", "forwarded", "x-real-ip" are not on the server's allow list`,
		},
		{
			name:    "unlisted_in_message_order",
			allowed: []string{"x-test", "x-other"},
			payload: `[["x-c","1"],["x-test","1"],["x-a","1"],["x-other","1"],["x-b","1"]]`,
			wantErr: `keys "x-c", "x-a", "x-b" are not on the server's allow list`,
		},
		{
			name:      "replaces_every_spelling",
			allowed:   []string{"x-test"},
			handshake: http.Header{"X-Test": {"a", "b"}, "x-test": {"c"}, "X-TEST": {"d"}, "x-other": {"e"}, "X-OTHER": {"f"}},
			payload:   `[["x-test","2","1"]]`,
			want:      http.Header{"X-Test": {"2", "1"}, "x-other": {"e"}, "X-OTHER": {"f"}},
		},
		{name: "reserved_listed", allowed: []string{"cookie"}, payload: `[["cookie","a"]]`, wantErr: `key "cookie" is reserved`},
		{name: "reserved_before_unlisted", payload: `[["x-a","1"],["cookie","a"]]`, wantErr: `key "cookie" is reserved`},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			opts := &options{}
			WithWebSocketAllowedHeaders(test.allowed...).apply(opts)
			request := &http.Request{Host: "example.com", Header: test.handshake}
			// Like websocketServe, decode M first: that refuses a reserved key
			// before the allow list is looked at.
			metadata, metadataKeys, err := websocketDecodeMetadata([]byte(test.payload), true)
			var got http.Header
			if err == nil {
				got, err = websocketRequestHeader(request, metadata, metadataKeys, opts.websocketAllowedHeaders)
			}
			if test.wantErr != "" {
				assert.NotNil(t, err)
				assert.Equal(t, connect.CodeOf(err), connect.CodeInternal)
				assert.True(t, strings.Contains(err.Message(), test.wantErr), assert.Sprintf("message %q", err.Message()))
				return
			}
			assert.Nil(t, err)
			assert.Equal(t, got.Get("Host"), "example.com")
			got.Del("Host")
			assert.Equal(t, got, test.want)
		})
	}
}

func TestWebSocketRequestHeaderRefusedKeys(t *testing.T) {
	t.Parallel()
	metadataKeys := []string{"x-k", "x-j", "x-i", "x-h", "x-g", "x-f", "x-e", "x-d", "x-c", "x-b", "x-a"}
	const firstTen = `protocol error: M message keys "x-k", "x-j", "x-i", "x-h", "x-g", "x-f", "x-e", "x-d", "x-c", "x-b"`
	_, err := websocketRequestHeader(&http.Request{}, nil, metadataKeys[:10], nil)
	assert.Equal(t, err.Message(), firstTen+" are not on the server's allow list")
	_, err = websocketRequestHeader(&http.Request{}, nil, metadataKeys, nil)
	assert.Equal(t, err.Message(), firstTen+" and 1 more are not on the server's allow list")
}

func TestWithWebSocketAllowedHeaders(t *testing.T) {
	t.Parallel()
	opts := &options{}
	// U+212A, the Kelvin sign, lower-cases to k in Unicode but not in ASCII.
	WithWebSocketAllowedHeaders("X-Test", "x-\u212aelvin", "x a", "").apply(opts)
	assert.Equal(t, opts.websocketAllowedHeaders, map[string]struct{}{"x-test": {}})
	WithWebSocketAllowedHeaders("x-a").apply(opts)
	assert.Equal(t, opts.websocketAllowedHeaders, map[string]struct{}{"x-a": {}})
	WithConditionalOptions(func(spec connect.Spec) []Option {
		if spec.Procedure == "/test.Service/Other" {
			return []Option{WithWebSocketAllowedHeaders("x-b")}
		}
		return nil
	}).apply(opts)
	assert.Equal(t, opts.forSpec(connect.Spec{Procedure: "/test.Service/Other"}).websocketAllowedHeaders, map[string]struct{}{"x-b": {}})
	assert.Equal(t, opts.forSpec(connect.Spec{Procedure: "/test.Service/Same"}).websocketAllowedHeaders, map[string]struct{}{"x-a": {}})
	WithWebSocketAllowedHeaders().apply(opts)
	assert.Equal(t, len(opts.websocketAllowedHeaders), 0)
}

func TestWithWebSocketAllowedOrigins(t *testing.T) {
	t.Parallel()
	opts := &options{}
	origins := []string{"https://c.example"}
	WithWebSocketAllowedOrigins("https://a.example", "https://b.example").apply(opts)
	WithWebSocketAllowedOrigins(origins...).apply(opts)
	origins[0] = "https://d.example"
	assert.Equal(t, opts.websocketAllowedOrigins, []string{"https://c.example"})
	WithWebSocketAllowedOrigins().apply(opts)
	assert.Equal(t, len(opts.websocketAllowedOrigins), 0)
}

func TestWebSocketIsAllowedOrigin(t *testing.T) {
	t.Parallel()
	// U+212A, the Kelvin sign, folds to k in Unicode but not in ASCII.
	allowedOrigins := []string{
		"https://app.example", "http://localhost:3000", "https://kelvin.example", "https://\u212aelvin.test",
		"null", "", "other.example", "https://slash.example/", "https://*.wild.example",
	}
	tests := []struct {
		name    string
		origins []string
		want    bool
	}{
		{name: "allowed", origins: []string{"https://app.example"}, want: true},
		{name: "wrong_scheme", origins: []string{"http://app.example"}},
		{name: "port", origins: []string{"http://localhost:3000"}, want: true},
		{name: "port_missing", origins: []string{"http://localhost"}},
		{name: "default_port", origins: []string{"https://app.example:443"}},
		{name: "case", origins: []string{"HTTPS://App.example"}, want: true},
		{name: "non_ascii", origins: []string{"https://\u212aelvin.example"}},
		{name: "entry_non_ascii", origins: []string{"https://kelvin.test"}},
		{name: "null_listed", origins: []string{"null"}},
		{name: "empty_listed", origins: []string{""}},
		{name: "entry_without_scheme", origins: []string{"https://other.example"}},
		{name: "entry_with_trailing_slash", origins: []string{"https://slash.example"}},
		{name: "entry_with_wildcard", origins: []string{"https://a.wild.example"}},
		{name: "two_origins", origins: []string{"https://app.example", "https://app.example"}},
		{name: "no_origin"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			header := http.Header{}
			if test.origins != nil {
				header["Origin"] = test.origins
			}
			assert.Equal(t, websocketIsAllowedOrigin(header, allowedOrigins), test.want)
		})
	}
}

func TestWebSocketParseTimeout(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name    string
		query   string
		want    time.Duration
		wantSet bool
		wantErr string
	}{
		{name: "absent", query: ""},
		{name: "other_parameter", query: "a=b"},
		{name: "unrelated_malformed_parameter", query: "x=connect-timeout-ms%zz"},
		{name: "zero", query: "connect-timeout-ms=0", wantSet: true},
		{name: "value", query: "connect-timeout-ms=50", want: 50 * time.Millisecond, wantSet: true},
		{name: "after_other_parameter", query: "a=b&connect-timeout-ms=50", want: 50 * time.Millisecond, wantSet: true},
		{name: "ten_digits", query: "connect-timeout-ms=9999999999", want: 9999999999 * time.Millisecond, wantSet: true},
		{name: "empty", query: "connect-timeout-ms=", wantErr: "no value supplied"},
		{name: "no_equals", query: "connect-timeout-ms", wantErr: "no value supplied"},
		{name: "plus_sign", query: "connect-timeout-ms=%2B5", wantErr: "has non-digit characters"},
		{name: "repeated", query: "connect-timeout-ms=1&connect-timeout-ms=1", wantErr: "more than one value"},
		{name: "repeated_malformed", query: "connect-timeout-ms=1&connect-timeout-ms=%zz", wantErr: "invalid URL escape"},
		{name: "malformed_escape", query: "connect-timeout-ms=1%zz", wantErr: "invalid URL escape"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			got, set, err := websocketParseTimeout(test.query)
			if test.wantErr != "" {
				assert.NotNil(t, err)
				assert.Equal(t, connect.CodeOf(err), connect.CodeInvalidArgument)
				assert.True(t, strings.Contains(err.Error(), test.wantErr), assert.Sprintf("error %q", err))
				return
			}
			assert.Nil(t, err)
			assert.Equal(t, got, test.want)
			assert.Equal(t, set, test.wantSet)
		})
	}
}
