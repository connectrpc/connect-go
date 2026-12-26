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
	"bufio"
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"net/textproto"
	"strconv"
	"strings"
	"testing"
	"testing/quick"
	"time"
	"unicode/utf8"

	"connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connectproto"
	"connectrpc.com/connect/v2/internal/assert"
	pingv1 "connectrpc.com/connect/v2/internal/gen/connect/ping/v1"
	"github.com/google/go-cmp/cmp"
)

func TestGRPCHandlerSender(t *testing.T) {
	t.Parallel()
	newConn := func(web, customHeader bool) (*grpcHandlerConn, *httptest.ResponseRecorder) {
		responseWriter := httptest.NewRecorder()
		protobufCodec := &connectproto.BinaryCodec{}
		request := httptest.NewRequestWithContext(
			t.Context(),
			http.MethodPost,
			"https://demo.example.com",
			strings.NewReader(""),
		)
		conn := &grpcHandlerConn{
			web:      web,
			protobuf: protobufCodec,
			marshaler: grpcMarshaler{
				envelopeWriter: envelopeWriter{
					sender: writeSender{writer: responseWriter},
					codec:  protobufCodec,
				},
			},
			responseWriter:  responseWriter,
			responseHeader:  make(http.Header),
			responseTrailer: make(http.Header),
			request:         request,
			unmarshaler: grpcUnmarshaler{
				envelopeReader: envelopeReader{
					reader: request.Body,
					codec:  protobufCodec,
				},
			},
		}
		if customHeader {
			conn.responseHeader.Set("Custom-Header", "foo")
		}
		conn.responseTrailer.Set("Custom-Trailer", "bar")
		conn.responseTrailer["Empty-Trailer"] = nil
		return conn, responseWriter
	}
	t.Run("web", func(t *testing.T) {
		t.Parallel()
		conn, responseWriter := newConn(true, true)
		testGRPCHandlerConnMetadata(t, conn)
		assert.Equal(t, responseWriter.Header().Get("Custom-Header"), "foo")
		assert.Equal(t, responseWriter.Header().Get(grpcHeaderStatus), "")
		responseWriter.Body.Next(5) // skip flags and message length
		assert.Equal(t, responseWriter.Body.String(), "grpc-status: 14\r\ngrpc-message: oh no\r\ncustom-trailer: bar\r\n")
	})
	t.Run("web_trailers_only", func(t *testing.T) {
		t.Parallel()
		conn, responseWriter := newConn(true, false)
		testGRPCHandlerConnMetadata(t, conn)
		assert.Equal(t, responseWriter.Header().Get(grpcHeaderStatus), "14")
		assert.Equal(t, responseWriter.Header().Get(grpcHeaderMessage), "oh no")
		assert.Equal(t, responseWriter.Header().Get("Custom-Trailer"), "bar")
		_, hasEmptyTrailer := responseWriter.Header()["Empty-Trailer"]
		assert.False(t, hasEmptyTrailer)
		assert.Zero(t, responseWriter.Body.Len())
	})
	t.Run("http2", func(t *testing.T) {
		t.Parallel()
		conn, responseWriter := newConn(false, true)
		testGRPCHandlerConnMetadata(t, conn)
		result := responseWriter.Result()
		assert.Equal(t, result.Header.Get("Custom-Header"), "foo")
		assert.Equal(t, result.Trailer, http.Header{
			grpcHeaderStatus:  {"14"},
			grpcHeaderMessage: {"oh no"},
			"Custom-Trailer":  {"bar"},
		})
	})
	t.Run("http2_existing_trailer", func(t *testing.T) {
		t.Parallel()
		conn, responseWriter := newConn(false, true)
		// Trailers set by middleware before the handler runs. User trailers
		// append to them and the status replaces them.
		responseWriter.Header()[http.TrailerPrefix+"Custom-Trailer"] = []string{"middleware"}
		responseWriter.Header()[http.TrailerPrefix+grpcHeaderStatus] = []string{"7"}
		testGRPCHandlerConnMetadata(t, conn)
		assert.Equal(t, responseWriter.Result().Trailer, http.Header{
			grpcHeaderStatus:  {"14"},
			grpcHeaderMessage: {"oh no"},
			"Custom-Trailer":  {"middleware", "bar"},
		})
	})
}

func testGRPCHandlerConnMetadata(t *testing.T, conn handlerConnCloser) {
	// Closing the sender shouldn't unpredictably mutate user-visible headers or
	// trailers.
	t.Helper()
	expectHeaders := conn.ResponseHeader().Clone()
	expectTrailers := conn.ResponseTrailer().Clone()
	conn.Close(connect.NewError(connect.CodeUnavailable, "oh no"))
	if diff := cmp.Diff(expectHeaders, conn.ResponseHeader()); diff != "" {
		t.Errorf("headers changed:\n%s", diff)
	}
	gotTrailers := conn.ResponseTrailer()
	if diff := cmp.Diff(expectTrailers, gotTrailers); diff != "" {
		t.Errorf("trailers changed:\n%s", diff)
	}
}

func TestGRPCParseTimeout(t *testing.T) {
	t.Parallel()
	_, err := grpcParseTimeout("")
	assert.True(t, errors.Is(err, errNoTimeout))

	_, err = grpcParseTimeout("foo")
	assert.NotNil(t, err)
	_, err = grpcParseTimeout("12xS")
	assert.NotNil(t, err)
	_, err = grpcParseTimeout("999999999n") // 9 digits
	assert.NotNil(t, err)
	assert.False(t, errors.Is(err, errNoTimeout))
	_, err = grpcParseTimeout("99999999H") // 8 digits but overflows time.Duration
	assert.True(t, errors.Is(err, errNoTimeout))

	duration, err := grpcParseTimeout("45S")
	assert.Nil(t, err)
	assert.Equal(t, duration, 45*time.Second)

	const long = "99999999S"
	duration, err = grpcParseTimeout(long) // 8 digits, shouldn't overflow
	assert.Nil(t, err)
	assert.Equal(t, duration, 99999999*time.Second)
}

func TestGRPCEncodeTimeout(t *testing.T) {
	t.Parallel()
	timeout := grpcEncodeTimeout(time.Hour + time.Second)
	assert.Equal(t, timeout, "3601000m") // NB, m is milliseconds

	// overflow and underflow
	timeout = grpcEncodeTimeout(time.Duration(math.MaxInt64))
	assert.Equal(t, timeout, "2562047H")
	timeout = grpcEncodeTimeout(-1)
	assert.Equal(t, timeout, "0n")
	timeout = grpcEncodeTimeout(-1 * time.Hour)
	assert.Equal(t, timeout, "0n")

	// unit conversions
	const eightDigitsNanos = 99999999 * time.Nanosecond
	timeout = grpcEncodeTimeout(eightDigitsNanos) // shouldn't need unit conversion
	assert.Equal(t, timeout, "99999999n")
	timeout = grpcEncodeTimeout(eightDigitsNanos + 1) // 9 digits, convert to micros
	assert.Equal(t, timeout, "100000u")

	// rounding
	timeout = grpcEncodeTimeout(10*time.Millisecond + 1) // shouldn't round
	assert.Equal(t, timeout, "10000001n")
	timeout = grpcEncodeTimeout(10*time.Second + 1) // should round down
	assert.Equal(t, timeout, "10000000u")
}

func TestGRPCPercentEncodingQuick(t *testing.T) {
	t.Parallel()
	roundtrip := func(input string) bool {
		if !utf8.ValidString(input) {
			return true
		}
		encoded := grpcPercentEncode(input)
		return grpcPercentDecode(encoded) == input
	}
	if err := quick.Check(roundtrip, nil /* config */); err != nil {
		t.Error(err)
	}
}

func TestGRPCPercentEncoding(t *testing.T) {
	t.Parallel()
	roundtrip := func(input string) {
		assert.True(t, utf8.ValidString(input), assert.Sprintf("input invalid UTF-8"))
		encoded := grpcPercentEncode(input)
		t.Logf("%q encoded as %q", input, encoded)
		assert.Equal(t, grpcPercentDecode(encoded), input)
	}

	roundtrip("foo")
	roundtrip("foo bar")
	roundtrip(`foo%bar`)
	roundtrip("fiancée")
}

func TestGRPCPercentDecodingInvalid(t *testing.T) {
	t.Parallel()
	for input, want := range map[string]string{
		"100%":                  "100%",
		"100% full":             "100% full",
		"%4":                    "%4",
		"%zz":                   "%zz",
		"50%25 done, 100% full": "50% done, 100% full",
		"%E4%B8%96%":            "世%",
	} {
		assert.Equal(t, grpcPercentDecode(input), want, assert.Sprintf("input %q", input))
	}
}

func TestGRPCWebTrailerMarshalling(t *testing.T) {
	t.Parallel()
	protobufCodec := &connectproto.BinaryCodec{}
	marshal := func(t *testing.T, trailer http.Header, err error) string {
		t.Helper()
		responseWriter := httptest.NewRecorder()
		marshaler := grpcMarshaler{
			envelopeWriter: envelopeWriter{
				sender: writeSender{writer: responseWriter},
			},
		}
		assert.Nil(t, marshaler.MarshalWebTrailers(trailer, protobufCodec, err))
		responseWriter.Body.Next(5) // skip flags and message length
		return responseWriter.Body.String()
	}
	t.Run("ok", func(t *testing.T) {
		t.Parallel()
		assert.Equal(t, marshal(t, nil, nil), "grpc-status: 0\r\n")
	})
	t.Run("error", func(t *testing.T) {
		t.Parallel()
		trailer := http.Header{}
		trailer.Set("User-Provided", "bar")
		got := marshal(t, trailer, connect.NewError(connect.CodeNotFound, " Foo "))
		assert.Equal(t, got, "grpc-status: 5\r\ngrpc-message: Foo\r\nuser-provided: bar\r\n")
	})
	t.Run("sanitized", func(t *testing.T) {
		t.Parallel()
		trailer := http.Header{
			"Bad Key":       {"dropped"},
			"User-Provided": {" bar\r\nInjected: baz\n"},
		}
		got := marshal(t, trailer, nil)
		assert.Equal(t, got, "grpc-status: 0\r\nuser-provided: bar  Injected: baz\r\n")
	})
}

func BenchmarkGRPCPercentEncoding(b *testing.B) {
	input := "Hello, 世界"
	want := "Hello, %E4%B8%96%E7%95%8C"
	b.ReportAllocs()
	for b.Loop() {
		got := grpcPercentEncode(input)
		if got != want {
			b.Fatalf("grpcPercentEncode(%q) = %s, want %s", input, got, want)
		}
	}
}

func BenchmarkGRPCPercentDecoding(b *testing.B) {
	input := "Hello, %E4%B8%96%E7%95%8C"
	want := "Hello, 世界"
	b.ReportAllocs()
	for b.Loop() {
		got := grpcPercentDecode(input)
		if got != want {
			b.Fatalf("grpcPercentDecode(%q) = %s, want %s", input, got, want)
		}
	}
}

func BenchmarkGRPCTimeoutEncoding(b *testing.B) {
	input := time.Second * 45
	want := "45000000u"
	b.ReportAllocs()
	for b.Loop() {
		got := grpcEncodeTimeout(input)
		if got != want {
			b.Fatalf("grpcEncodeTimeout(%q) = %s, want %s", input, got, want)
		}
	}
}

func BenchmarkGRPCWebTrailerUnmarshal(b *testing.B) {
	for _, tc := range []struct {
		name    string
		payload string
	}{
		{name: "status_only", payload: "grpc-status: 0\r\n"},
		{name: "error_with_custom", payload: "grpc-status: 5\r\ngrpc-message: resource%20not%20found\r\nx-request-id: req-123456\r\nx-trace-id: trace-abcdef\r\n"},
	} {
		b.Run(tc.name, func(b *testing.B) {
			frame := make([]byte, envelopePrefixSize+len(tc.payload))
			frame[0] = grpcFlagEnvelopeTrailer
			binary.BigEndian.PutUint32(frame[1:envelopePrefixSize], uint32(len(tc.payload)))
			copy(frame[envelopePrefixSize:], tc.payload)
			reader := bytes.NewReader(frame)
			b.ReportAllocs()
			for b.Loop() {
				reader.Reset(frame)
				unmarshaler := grpcUnmarshaler{
					envelopeReader: envelopeReader{
						ctx:    b.Context(),
						reader: reader,
					},
					web: true,
				}
				err := unmarshaler.Unmarshal(nil)
				if !errors.Is(err, errSpecialEnvelope) {
					b.Fatalf("unexpected error: %v", err)
				}
			}
		})
	}
}

func TestGRPCWebTrailerUnmarshalParity(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name    string
		payload string
	}{
		{name: "empty", payload: ""},
		{name: "ok_crlf", payload: "grpc-status: 0\r\n"},
		{name: "ok_lf", payload: "grpc-status: 0\n"},
		{name: "error_and_details", payload: "grpc-status: 5\r\ngrpc-message: not%20found\r\ngrpc-status-details-bin: CgA\r\n"},
		{name: "custom_duplicate_keys", payload: "grpc-status: 0\r\nx-custom: one\r\nX-Custom: two\r\n"},
		{name: "leading_and_trailing_ows", payload: "grpc-status: \t 0 \t \r\nx-empty:   \t \r\n"},
		{name: "obs_text_value", payload: "grpc-status: 0\r\nx-bin: \x80\xff\r\n"},
		{name: "blank_line_stops_parsing", payload: "grpc-status: 0\r\n\r\nx-ignored: 1\r\n"},
		{name: "leading_blank_line", payload: "\r\ngrpc-status: 0\r\n"},
		{name: "obs_fold_continuation", payload: "grpc-status: 0\r\nx-fold: part1\r\n part2\r\n"},
		{name: "space_before_colon", payload: "bad key: val\r\n"},
		{name: "missing_trailing_newline", payload: "grpc-status: 0"},
		{name: "missing_colon", payload: "grpc-status\r\n"},
		{name: "leading_space_first_line", payload: " grpc-status: 0\r\n"},
		{name: "double_cr", payload: "grpc-status: 0\r\r\n"},
		{name: "del_in_value", payload: "grpc-status: 0\x7f\r\n"},
		{name: "control_in_value", payload: "grpc-status: 0\x01\r\n"},
		{name: "empty_key", payload: ": value\r\n"},
		{name: "only_spaces_line", payload: "grpc-status: 0\r\n   \r\n"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			// Reference oracle: textproto.NewReader(bufio.NewReader(payload+"\n")).ReadMIMEHeader().
			oracleBuf := bytes.NewBufferString(tc.payload)
			_ = oracleBuf.WriteByte('\n')
			oracleHeader, oracleErr := textproto.NewReader(bufio.NewReader(oracleBuf)).ReadMIMEHeader()

			frame := make([]byte, envelopePrefixSize+len(tc.payload))
			frame[0] = grpcFlagEnvelopeTrailer
			binary.BigEndian.PutUint32(frame[1:envelopePrefixSize], uint32(len(tc.payload)))
			copy(frame[envelopePrefixSize:], tc.payload)
			unmarshaler := grpcUnmarshaler{
				envelopeReader: envelopeReader{
					ctx:    t.Context(),
					reader: bytes.NewReader(frame),
				},
				web: true,
			}
			gotErr := unmarshaler.Unmarshal(nil)
			if oracleErr != nil {
				assert.NotNil(t, gotErr)
				assert.Equal(t, gotErr.Code(), connect.CodeInternal)
				assert.Equal(t, gotErr.Message(), "gRPC-Web protocol error: trailers invalid: "+oracleErr.Error())
				return
			}
			assert.True(t, errors.Is(gotErr, errSpecialEnvelope))
			if diff := cmp.Diff(http.Header(oracleHeader), unmarshaler.WebTrailer()); diff != "" {
				t.Fatalf("trailer mismatch (-want +got):\n%s", diff)
			}
		})
	}
}

//nolint:paralleltest // testing.Benchmark cannot run in parallel
func TestGRPCWebTrailerUnmarshalAvoidsBufioAlloc(t *testing.T) {
	payload := "grpc-status: 0\r\n"
	frame := make([]byte, envelopePrefixSize+len(payload))
	frame[0] = grpcFlagEnvelopeTrailer
	binary.BigEndian.PutUint32(frame[1:envelopePrefixSize], uint32(len(payload)))
	copy(frame[envelopePrefixSize:], payload)
	reader := bytes.NewReader(frame)
	unmarshaler := grpcUnmarshaler{
		envelopeReader: envelopeReader{ctx: t.Context(), reader: reader},
		web:            true,
	}
	// Warm bufferpool once before measuring.
	assert.True(t, errors.Is(unmarshaler.Unmarshal(nil), errSpecialEnvelope))

	var lastHeader http.Header
	res := testing.Benchmark(func(b *testing.B) {
		b.Helper()
		b.ReportAllocs()
		for b.Loop() {
			reader.Reset(frame)
			unmarshaler.bytesRead = 0
			unmarshaler.webTrailer = nil
			if err := unmarshaler.Unmarshal(nil); !errors.Is(err, errSpecialEnvelope) {
				b.Fatalf("unexpected error: %v", err)
			}
			lastHeader = unmarshaler.WebTrailer()
		}
	})
	assert.Equal(t, lastHeader.Get(grpcHeaderStatus), "0")
	// Without bufio.NewReader's 4 KiB buffer, parsing "grpc-status: 0\r\n"
	// stays below 4 KiB/op even when -race drops sync.Pool entries.
	if bytesPerOp := res.AllocedBytesPerOp(); bytesPerOp >= 4096 {
		t.Fatalf("grpc-web trailer unmarshal allocated %d B/op, want < 4096 B/op", bytesPerOp)
	}
}

func TestGRPCPercentCodingLongAndEdgeParity(t *testing.T) {
	t.Parallel()
	inputs := []string{
		"",
		"plain ascii ~!@#$^&*()_+-=",
		"%",
		"%%%",
		"Hello, 世界",
		strings.Repeat("Hello, 世界 100% \x00\x7f\n", 8), // >64 bytes builder path
		"100%25 done, %00%1F%7F%80%FF %zz %4 %",
		strings.Repeat("prefix-%E4%B8%96%E7%95%8C-100%-bad%zz-", 6), // >64 bytes decode path
	}
	for _, input := range inputs {
		encoded := grpcPercentEncode(input)
		assert.Equal(t, grpcPercentDecode(encoded), input, assert.Sprintf("roundtrip %q", input))
	}
	assert.Equal(
		t,
		grpcPercentDecode(strings.Repeat("a%20b%zz", 12)),
		strings.Repeat("a b%zz", 12),
	)
}

func TestGRPCValidateResponseContentType(t *testing.T) {
	t.Parallel()
	testCases := []struct {
		web                 bool
		codecName           string
		responseContentType string
		expectCode          connect.Code
	}{
		// Allowed content-types
		{
			codecName:           connect.CodecNameProto,
			responseContentType: "application/grpc",
		},
		{
			codecName:           connect.CodecNameProto,
			responseContentType: "application/grpc+proto",
		},
		{
			codecName:           connect.CodecNameJSON,
			responseContentType: "application/grpc+json",
		},
		{
			codecName:           connect.CodecNameProto,
			web:                 true,
			responseContentType: "application/grpc-web",
		},
		{
			codecName:           connect.CodecNameProto,
			web:                 true,
			responseContentType: "application/grpc-web+proto",
		},
		{
			codecName:           connect.CodecNameJSON,
			web:                 true,
			responseContentType: "application/grpc-web+json",
		},
		// Mismatched response codec
		{
			codecName:           connect.CodecNameProto,
			responseContentType: "application/grpc+json",
			expectCode:          connect.CodeInternal,
		},
		{
			codecName:           connect.CodecNameJSON,
			responseContentType: "application/grpc",
			expectCode:          connect.CodeInternal,
		},
		{
			codecName:           connect.CodecNameJSON,
			responseContentType: "application/grpc+proto",
			expectCode:          connect.CodeInternal,
		},
		{
			codecName:           connect.CodecNameProto,
			web:                 true,
			responseContentType: "application/grpc-web+json",
			expectCode:          connect.CodeInternal,
		},
		{
			codecName:           connect.CodecNameJSON,
			web:                 true,
			responseContentType: "application/grpc-web",
			expectCode:          connect.CodeInternal,
		},
		{
			codecName:           connect.CodecNameJSON,
			web:                 true,
			responseContentType: "application/grpc-web+proto",
			expectCode:          connect.CodeInternal,
		},
		// Disallowed content-types
		{
			codecName:           connect.CodecNameProto,
			responseContentType: "application/proto",
			expectCode:          connect.CodeUnknown,
		},
		{
			codecName:           connect.CodecNameProto,
			responseContentType: "application/grpc-web",
			expectCode:          connect.CodeUnknown,
		},
		{
			codecName:           connect.CodecNameProto,
			responseContentType: "application/grpc-web+proto",
			expectCode:          connect.CodeUnknown,
		},
		{
			codecName:           connect.CodecNameJSON,
			responseContentType: "application/json",
			expectCode:          connect.CodeUnknown,
		},
		{
			codecName:           connect.CodecNameJSON,
			responseContentType: "application/grpc-web+json",
			expectCode:          connect.CodeUnknown,
		},
		{
			codecName:           connect.CodecNameProto,
			web:                 true,
			responseContentType: "application/proto",
			expectCode:          connect.CodeUnknown,
		},
		{
			codecName:           connect.CodecNameProto,
			web:                 true,
			responseContentType: "application/grpc",
			expectCode:          connect.CodeUnknown,
		},
		{
			codecName:           connect.CodecNameProto,
			web:                 true,
			responseContentType: "application/grpc+proto",
			expectCode:          connect.CodeUnknown,
		},
		{
			codecName:           connect.CodecNameJSON,
			web:                 true,
			responseContentType: "application/json",
			expectCode:          connect.CodeUnknown,
		},
		{
			codecName:           connect.CodecNameJSON,
			web:                 true,
			responseContentType: "application/grpc+json",
			expectCode:          connect.CodeUnknown,
		},
		{
			codecName:           connect.CodecNameProto,
			responseContentType: "some/garbage",
			expectCode:          connect.CodeUnknown,
		},
	}
	for _, testCase := range testCases {
		protocol := connect.ProtocolNameGRPC
		if testCase.web {
			protocol = connect.ProtocolNameGRPCWeb
		}
		testCaseName := fmt.Sprintf("%s_%s->%s", protocol, testCase.codecName, testCase.responseContentType)
		t.Run(testCaseName, func(t *testing.T) {
			t.Parallel()
			err := grpcValidateResponseContentType(
				testCase.web,
				testCase.codecName,
				testCase.responseContentType,
			)
			if testCase.expectCode == 0 {
				assert.Nil(t, err)
			} else if assert.NotNil(t, err) {
				assert.Equal(t, connect.CodeOf(err), testCase.expectCode)
				assert.True(t, strings.Contains(err.Message(), fmt.Sprintf("invalid content-type: %q; expecting", testCase.responseContentType)))
			}
		})
	}
}

func TestGRPCErrorToTrailerDetailRoundTrip(t *testing.T) {
	t.Parallel()
	protobufCodec := &connectproto.BinaryCodec{}
	detail, err := connectproto.NewErrorDetail(&pingv1.PingResponse{Number: 42})
	assert.Nil(t, err)
	rpcErr := connect.NewError(connect.CodeInvalidArgument, "validation failed").
		WithDetail(detail)

	trailer := make(http.Header)
	grpcErrorToTrailer(t.Context(), trailer, protobufCodec, rpcErr)
	assert.Equal(t, trailer.Get(grpcHeaderStatus), strconv.Itoa(int(connect.CodeInvalidArgument)))
	assert.NotEqual(t, trailer.Get(grpcHeaderDetails), "")

	gotErr := grpcErrorForTrailer(t.Context(), protobufCodec, trailer)
	assert.NotNil(t, gotErr)
	assert.Equal(t, gotErr.Code(), connect.CodeInvalidArgument)
	details := gotErr.Details()
	if assert.Equal(t, len(details), 1) {
		assert.Equal(t, details[0].Type, detail.Type)
		assert.Equal(t, details[0].Value, detail.Value)
	}
}

func TestGRPCErrorForTrailerInvalidPercentEncoding(t *testing.T) {
	t.Parallel()
	trailer := make(http.Header)
	trailer.Set(grpcHeaderStatus, strconv.Itoa(int(connect.CodeNotFound)))
	trailer.Set(grpcHeaderMessage, "disk 50%25 full, then 100% full")
	gotErr := grpcErrorForTrailer(t.Context(), &connectproto.BinaryCodec{}, trailer)
	assert.NotNil(t, gotErr)
	assert.Equal(t, gotErr.Code(), connect.CodeNotFound)
	assert.Equal(t, gotErr.Message(), "disk 50% full, then 100% full")
}
