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

package connect

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"connectrpc.com/connect/internal/assert"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/descriptorpb"
	"google.golang.org/protobuf/types/known/durationpb"
)

func TestConnectErrorDetailMarshaling(t *testing.T) {
	t.Parallel()
	testCases := []struct {
		name        string
		errorDetail proto.Message
		expectDebug any
	}{
		{
			name: "normal",
			errorDetail: &descriptorpb.FieldOptions{
				Deprecated: new(true),
				Jstype:     descriptorpb.FieldOptions_JS_STRING.Enum(),
			},
			expectDebug: map[string]any{
				"deprecated": true,
				"jstype":     "JS_STRING",
			},
		},
		{
			name:        "well-known type with custom JSON",
			errorDetail: durationpb.New(time.Second),
			expectDebug: "1s", // special JS representation as duration string
		},
	}
	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			detail, err := NewErrorDetail(testCase.errorDetail)
			assert.Nil(t, err)
			data, err := json.Marshal((*connectWireDetail)(detail))
			assert.Nil(t, err)
			t.Logf("marshaled error detail: %s", string(data))

			var unmarshaled connectWireDetail
			assert.Nil(t, json.Unmarshal(data, &unmarshaled))
			assert.Equal(t, unmarshaled.wireJSON, string(data))
			assert.Equal(t, unmarshaled.pbAny, detail.pbAny)

			var extractDetails struct {
				Debug any `json:"debug"`
			}
			assert.Nil(t, json.Unmarshal(data, &extractDetails))
			assert.Equal(t, extractDetails.Debug, testCase.expectDebug)
		})
	}
}

func TestConnectErrorDetailMarshalingNoDescriptor(t *testing.T) {
	t.Parallel()
	raw := `{"type":"acme.user.v1.User","value":"DEADBF",` +
		`"debug":{"email":"someone@connectrpc.com"}}`
	var detail connectWireDetail
	assert.Nil(t, json.Unmarshal([]byte(raw), &detail))
	assert.Equal(t, detail.pbAny.GetTypeUrl(), defaultAnyResolverPrefix+"acme.user.v1.User")

	_, err := (*ErrorDetail)(&detail).Value()
	assert.NotNil(t, err)
	assert.True(t, strings.HasSuffix(err.Error(), "not found"))

	encoded, err := json.Marshal(&detail)
	assert.Nil(t, err)
	assert.Equal(t, string(encoded), raw)
}

func TestConnectEndOfResponseCanonicalTrailers(t *testing.T) {
	t.Parallel()

	buffer := bytes.Buffer{}
	bufferPool := newBufferPool()

	endStreamMessage := connectEndStreamMessage{Trailer: make(http.Header)}
	endStreamMessage.Trailer["not-canonical-header"] = []string{"a"}
	endStreamMessage.Trailer["mixed-Canonical"] = []string{"b"}
	endStreamMessage.Trailer["Mixed-Canonical"] = []string{"b"}
	endStreamMessage.Trailer["Canonical-Header"] = []string{"c"}
	endStreamData, err := json.Marshal(endStreamMessage)
	assert.Nil(t, err)

	writer := envelopeWriter{
		sender:     writeSender{writer: &buffer},
		bufferPool: bufferPool,
	}
	err = writer.Write(&envelope{
		Flags: connectFlagEnvelopeEndStream,
		Data:  bytes.NewBuffer(endStreamData),
	})
	assert.Nil(t, err)

	unmarshaler := connectStreamingUnmarshaler{
		envelopeReader: envelopeReader{
			ctx:        t.Context(),
			reader:     &buffer,
			bufferPool: bufferPool,
		},
	}
	err = unmarshaler.Unmarshal(nil) // parameter won't be used
	assert.ErrorIs(t, err, errSpecialEnvelope)
	assert.Equal(t, unmarshaler.Trailer().Values("Not-Canonical-Header"), []string{"a"})
	assert.Equal(t, unmarshaler.Trailer().Values("Mixed-Canonical"), []string{"b", "b"})
	assert.Equal(t, unmarshaler.Trailer().Values("Canonical-Header"), []string{"c"})
}

func TestConnectValidateUnaryResponseContentType(t *testing.T) {
	t.Parallel()
	testCases := []struct {
		codecName            string
		get                  bool
		statusCode           int
		responseContentType  string
		expectCode           Code
		expectBadContentType bool
		expectNotModified    bool
	}{
		// Allowed content-types for OK responses.
		{
			codecName:           codecNameProto,
			statusCode:          http.StatusOK,
			responseContentType: "application/proto",
		},
		{
			codecName:           codecNameJSON,
			statusCode:          http.StatusOK,
			responseContentType: "application/json",
		},
		{
			codecName:           codecNameJSON,
			statusCode:          http.StatusOK,
			responseContentType: "application/json; charset=utf-8",
		},
		{
			codecName:           codecNameJSONCharsetUTF8,
			statusCode:          http.StatusOK,
			responseContentType: "application/json",
		},
		{
			codecName:           codecNameJSONCharsetUTF8,
			statusCode:          http.StatusOK,
			responseContentType: "application/json; charset=utf-8",
		},
		{
			codecName:           codecNameJSON,
			statusCode:          http.StatusOK,
			responseContentType: "application/json;charset=utf-8",
		},
		{
			codecName:           codecNameJSON,
			statusCode:          http.StatusOK,
			responseContentType: "Application/JSON; Charset=UTF-8",
		},
		{
			codecName:           codecNameJSON,
			statusCode:          http.StatusOK,
			responseContentType: "application/json; foo=bar",
		},
		{
			codecName:           codecNameJSON,
			statusCode:          http.StatusOK,
			responseContentType: "application/json; a=1; charset=utf-8; b=2",
		},
		{
			codecName:           codecNameProto,
			statusCode:          http.StatusOK,
			responseContentType: "Application/Proto",
		},
		{
			codecName:           codecNameProto,
			statusCode:          http.StatusOK,
			responseContentType: "application/proto; foo=bar",
		},
		{
			codecName:           codecNameProto,
			statusCode:          http.StatusOK,
			responseContentType: "application/proto; charset=utf-8",
		},
		{
			codecName:           codecNameProto,
			statusCode:          http.StatusOK,
			responseContentType: "application/proto; charset=latin1",
		},
		// Allowed content-types for error responses.
		{
			codecName:           codecNameProto,
			statusCode:          http.StatusNotFound,
			responseContentType: "application/json",
		},
		{
			codecName:           codecNameProto,
			statusCode:          http.StatusBadRequest,
			responseContentType: "application/json; charset=utf-8",
		},
		{
			codecName:           codecNameJSON,
			statusCode:          http.StatusInternalServerError,
			responseContentType: "application/json",
		},
		{
			codecName:           codecNameJSON,
			statusCode:          http.StatusPreconditionFailed,
			responseContentType: "application/json; charset=utf-8",
		},
		{
			codecName:           codecNameProto,
			statusCode:          http.StatusBadRequest,
			responseContentType: "application/json;charset=utf-8",
		},
		{
			codecName:           codecNameProto,
			statusCode:          http.StatusBadRequest,
			responseContentType: "Application/JSON; Charset=UTF-8",
		},
		{
			codecName:           codecNameProto,
			statusCode:          http.StatusBadRequest,
			responseContentType: "application/json; foo=bar",
		},
		{
			codecName:           codecNameProto,
			statusCode:          http.StatusBadRequest,
			responseContentType: "application/json; foo=bar; charset=utf-8",
		},
		// 304 Not Modified for GET request gets a special error, regardless of content-type
		{
			codecName:           codecNameProto,
			get:                 true,
			statusCode:          http.StatusNotModified,
			responseContentType: "application/json",
			expectCode:          CodeUnknown,
			expectNotModified:   true,
		},
		{
			codecName:           codecNameJSON,
			get:                 true,
			statusCode:          http.StatusNotModified,
			responseContentType: "application/json",
			expectCode:          CodeUnknown,
			expectNotModified:   true,
		},
		// OK status, invalid content-type
		{
			codecName:            codecNameJSON,
			statusCode:           http.StatusOK,
			responseContentType:  "application/json; charset=latin1",
			expectCode:           CodeInternal,
			expectBadContentType: true,
		},
		{
			codecName:            codecNameJSON,
			statusCode:           http.StatusOK,
			responseContentType:  "application/json; a=1; charset=latin1; b=2",
			expectCode:           CodeInternal,
			expectBadContentType: true,
		},
		{
			codecName:            codecNameJSONCharsetUTF8,
			statusCode:           http.StatusOK,
			responseContentType:  "application/json; charset=latin1",
			expectCode:           CodeInternal,
			expectBadContentType: true,
		},
		{
			codecName:            codecNameProto,
			statusCode:           http.StatusOK,
			responseContentType:  "application/proto; foo",
			expectCode:           CodeInternal,
			expectBadContentType: true,
		},
		{
			codecName:            codecNameProto,
			statusCode:           http.StatusOK,
			responseContentType:  "application/json",
			expectCode:           CodeInternal,
			expectBadContentType: true,
		},
		{
			codecName:            codecNameJSON,
			statusCode:           http.StatusOK,
			responseContentType:  "application/proto",
			expectCode:           CodeInternal,
			expectBadContentType: true,
		},
		{
			codecName:            codecNameJSON,
			statusCode:           http.StatusOK,
			responseContentType:  "some/garbage",
			expectCode:           CodeUnknown, // doesn't even look like it could be connect protocol
			expectBadContentType: true,
		},
		// Error status, invalid content-type, returns code based on HTTP status code
		{
			codecName:           codecNameProto,
			statusCode:          http.StatusBadRequest,
			responseContentType: "application/json; charset=latin1",
			expectCode:          httpToCode(http.StatusBadRequest),
		},
		{
			codecName:           codecNameProto,
			statusCode:          http.StatusBadRequest,
			responseContentType: "application/json; foo=bar; charset=latin1",
			expectCode:          httpToCode(http.StatusBadRequest),
		},
		{
			codecName:           codecNameProto,
			statusCode:          http.StatusNotFound,
			responseContentType: "application/proto",
			expectCode:          httpToCode(http.StatusNotFound),
		},
		{
			codecName:           codecNameJSON,
			statusCode:          http.StatusBadRequest,
			responseContentType: "some/garbage",
			expectCode:          httpToCode(http.StatusBadRequest),
		},
		{
			codecName:           codecNameJSON,
			statusCode:          http.StatusTooManyRequests,
			responseContentType: "some/garbage",
			expectCode:          httpToCode(http.StatusTooManyRequests),
		},
	}
	for _, testCase := range testCases {
		httpMethod := http.MethodPost
		if testCase.get {
			httpMethod = http.MethodGet
		}
		testCaseName := fmt.Sprintf("%s_%s->%d_%s", httpMethod, testCase.codecName, testCase.statusCode, testCase.responseContentType)
		t.Run(testCaseName, func(t *testing.T) {
			t.Parallel()
			err := connectValidateUnaryResponseContentType(
				testCase.codecName,
				httpMethod,
				testCase.statusCode,
				http.StatusText(testCase.statusCode),
				testCase.responseContentType,
			)
			if testCase.expectCode == 0 {
				assert.Nil(t, err)
			} else if assert.NotNil(t, err) {
				assert.Equal(t, CodeOf(err), testCase.expectCode)
				switch {
				case testCase.expectNotModified:
					assert.ErrorIs(t, err, errNotModified)
				case testCase.expectBadContentType:
					assert.True(t, strings.Contains(err.Message(), fmt.Sprintf("invalid content-type: %q; expecting", testCase.responseContentType)))
				default:
					assert.Equal(t, err.Message(), http.StatusText(testCase.statusCode))
				}
			}
		})
	}
}

func TestConnectValidateStreamResponseContentType(t *testing.T) {
	t.Parallel()
	testCases := []struct {
		codecName           string
		responseContentType string
		expectCode          Code
	}{
		// Allowed content-types
		{
			codecName:           codecNameProto,
			responseContentType: "application/connect+proto",
		},
		{
			codecName:           codecNameJSON,
			responseContentType: "application/connect+json",
		},
		{
			codecName:           codecNameJSON,
			responseContentType: "application/connect+json; charset=utf-8",
		},
		{
			codecName:           codecNameJSON,
			responseContentType: "Application/Connect+JSON;Charset=UTF-8",
		},
		{
			codecName:           codecNameJSON,
			responseContentType: "application/connect+json; foo=bar",
		},
		{
			codecName:           codecNameJSON,
			responseContentType: "application/connect+json; a=1; b=2; charset=utf-8",
		},
		{
			codecName:           codecNameProto,
			responseContentType: "Application/Connect+Proto",
		},
		{
			codecName:           codecNameProto,
			responseContentType: "application/connect+proto; foo=bar",
		},
		{
			codecName:           codecNameProto,
			responseContentType: "application/connect+proto; charset=latin1",
		},
		// Mismatched response codec
		{
			codecName:           codecNameProto,
			responseContentType: "application/connect+json",
			expectCode:          CodeInternal,
		},
		{
			codecName:           codecNameJSON,
			responseContentType: "application/connect+proto",
			expectCode:          CodeInternal,
		},
		// Disallowed content-types
		{
			codecName:           codecNameJSON,
			responseContentType: "application/connect+json; charset=latin1",
			expectCode:          CodeInternal, // *almost* looks right
		},
		{
			codecName:           codecNameJSON,
			responseContentType: "application/connect+json; a=1; charset=latin1; b=2",
			expectCode:          CodeInternal,
		},
		{
			codecName:           codecNameProto,
			responseContentType: "application/connect+proto; foo",
			expectCode:          CodeInternal,
		},
		{
			codecName:           codecNameProto,
			responseContentType: "application/connectproto",
			expectCode:          CodeUnknown,
		},
		{
			codecName:           codecNameProto,
			responseContentType: "application/proto",
			expectCode:          CodeUnknown,
		},
		{
			codecName:           codecNameJSON,
			responseContentType: "application/json",
			expectCode:          CodeUnknown,
		},
		{
			codecName:           codecNameJSON,
			responseContentType: "application/json; charset=utf-8",
			expectCode:          CodeUnknown,
		},
		{
			codecName:           codecNameProto,
			responseContentType: "some/garbage",
			expectCode:          CodeUnknown,
		},
	}
	for _, testCase := range testCases {
		testCaseName := fmt.Sprintf("%s->%s", testCase.codecName, testCase.responseContentType)
		t.Run(testCaseName, func(t *testing.T) {
			t.Parallel()
			err := connectValidateStreamResponseContentType(
				testCase.codecName,
				StreamTypeServer,
				testCase.responseContentType,
			)
			if testCase.expectCode == 0 {
				assert.Nil(t, err)
			} else if assert.NotNil(t, err) {
				assert.Equal(t, CodeOf(err), testCase.expectCode)
				assert.True(t, strings.Contains(err.Message(), fmt.Sprintf("invalid content-type: %q; expecting", testCase.responseContentType)))
			}
		})
	}
}

func TestConnectUnaryGetURLQueryOrder(t *testing.T) {
	t.Parallel()
	const baseURL = "http://example.com/connect.ping.v1.PingService/Ping"
	newMarshaler := func(t *testing.T, codec stableCodec, compressionName string) *connectUnaryRequestMarshaler {
		t.Helper()
		req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, baseURL, http.NoBody)
		assert.Nil(t, err)
		return &connectUnaryRequestMarshaler{
			connectUnaryMarshaler: connectUnaryMarshaler{
				codec:           codec,
				compressionName: compressionName,
			},
			stableCodec: codec,
			duplexCall:  &duplexHTTPCall{request: req},
		}
	}
	jsonCodec := &protoJSONCodec{name: "json"}
	protoCodec := &protoBinaryCodec{}
	testCases := []struct {
		name            string
		codec           stableCodec
		data            []byte
		compressed      bool
		compressionName string
		expectRawQuery  string
	}{
		{
			name:           "binary uncompressed",
			codec:          protoCodec,
			data:           []byte{0x01, 0x02, 0x03},
			expectRawQuery: "connect=v1&base64=1&encoding=proto&message=AQID",
		},
		{
			name:            "binary compressed",
			codec:           protoCodec,
			data:            []byte{0x04, 0x05, 0x06},
			compressed:      true,
			compressionName: "gzip",
			expectRawQuery:  "connect=v1&base64=1&compression=gzip&encoding=proto&message=BAUG",
		},
		{
			name:           "text uncompressed",
			codec:          jsonCodec,
			data:           []byte(`{"value":"hi"}`),
			expectRawQuery: "connect=v1&encoding=json&message=%7B%22value%22%3A%22hi%22%7D",
		},
		{
			name:            "text compressed forces base64",
			codec:           jsonCodec,
			data:            []byte{0x07, 0x08, 0x09},
			compressed:      true,
			compressionName: "gzip",
			expectRawQuery:  "connect=v1&base64=1&compression=gzip&encoding=json&message=BwgJ",
		},
	}
	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()
			marshaler := newMarshaler(t, testCase.codec, testCase.compressionName)
			got := marshaler.buildGetURL(testCase.data, testCase.compressed)
			assert.Equal(t, got.RawQuery, testCase.expectRawQuery)
		})
	}
}

func TestConnectEncodeTimeout(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name    string
		timeout time.Duration
		want    string
	}{
		{name: "hour", timeout: time.Hour, want: "3600000"},
		{name: "millisecond", timeout: time.Millisecond, want: "1"},
		{name: "rounds_down", timeout: 10*time.Millisecond + 1, want: "10"},
		{name: "sub_millisecond", timeout: 999 * time.Microsecond, want: "1"}, // Clamp to 1ms, always set.
		{name: "zero", timeout: 0, want: "1"},
		{name: "expired", timeout: -time.Hour, want: "1"},
		{name: "max_digits", timeout: 9999999999 * time.Millisecond, want: "9999999999"}, // 10 digit max.
		{name: "eleven_digits", timeout: 10000000000 * time.Millisecond, want: ""},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			assert.Equal(t, connectEncodeTimeout(test.timeout), test.want)
		})
	}
}

func TestSetTimeout(t *testing.T) {
	t.Parallel()
	data := []struct {
		name             string
		value            string
		expectedDuration time.Duration
		expectedError    error
	}{
		{
			name:          "empty",
			value:         "",
			expectedError: errorf(CodeInvalidArgument, "parse timeout: no value supplied"),
		},
		{
			name:             "ok",
			value:            "100",
			expectedDuration: 100 * time.Millisecond,
		},
		{
			name:          "plus",
			value:         "+100",
			expectedError: errorf(CodeInvalidArgument, `parse timeout: "+100" has non-digit characters`),
		},
		{
			name:          "minus",
			value:         "-100",
			expectedError: errorf(CodeInvalidArgument, `parse timeout: "-100" has non-digit characters`),
		},
		{
			name:  "zero",
			value: "0",
		},
		{
			name:          "long",
			value:         "123456789801234567890",
			expectedError: errorf(CodeInvalidArgument, `parse timeout: "123456789801234567890" has >10 digits`),
		},
	}
	handler := connectHandler{}
	// First, test a missing header.
	request := httptest.NewRequestWithContext(context.Background(), http.MethodGet, "/", nil)
	request.Header = http.Header{}
	ctx, cancel, err := handler.SetTimeout(request)
	assert.NotNil(t, ctx)
	_, ok := ctx.Deadline()
	assert.False(t, ok)
	assert.Nil(t, cancel)
	assert.Nil(t, err)
	for _, d := range data {
		t.Run(d.name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				request := httptest.NewRequestWithContext(context.Background(), http.MethodGet, "/", nil)
				request.Header = http.Header{
					connectHeaderTimeout: []string{d.value},
				}
				ctx, cancel, err := handler.SetTimeout(request)
				if d.expectedError != nil {
					assert.Nil(t, ctx)
					assert.Nil(t, cancel)
					if assert.NotNil(t, err) {
						assert.Equal(t, err.Error(), d.expectedError.Error())
					}
					return
				}
				assert.NotNil(t, ctx)
				assert.NotNil(t, cancel)
				assert.Nil(t, err)
				deadline, ok := ctx.Deadline()
				assert.True(t, ok)
				assert.Equal(t, deadline, time.Now().Add(d.expectedDuration))
			})
		})
	}
}
