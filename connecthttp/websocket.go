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
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"slices"
	"strings"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"connectrpc.com/connect/v2"
	"github.com/coder/websocket"
)

const (
	websocketSubprotocolPrefix     = "connectrpc.1+"
	websocketTimeoutQueryParameter = "connect-timeout-ms"

	websocketMarkerBody            = 'B'
	websocketMarkerLeadingMetadata = 'M'
	websocketMarkerServerEndStream = 'S'
	websocketMarkerClientEndStream = 'C'

	websocketStatusClientError websocket.StatusCode = 3102

	websocketCloseGrace = time.Second
)

var (
	// After a protocol error a server closes with 1002. A client closes with
	// 3102.
	errWebSocketProtocol = errors.New("protocol error")
	// Both sides close with 1007. A server sends no S.
	errWebSocketInvalidUTF8 = connect.NewError(connect.CodeInternal, "invalid UTF-8 in text message")
	errWebSocketHTTPClient  = errors.New("HTTP client can't carry a WebSocket")
	errWebSocketFinished    = connect.NewError(connect.CodeCanceled, "stream finished")
	// Unlike coder's read limit, coder sends no Close frame for this error.
	errWebSocketCompressedTooBig = errors.New("compressed message exceeds the read limit")

	// httpTokenBytes follows RFC 9110 Section 5.6.2.
	//
	//nolint:gochecknoglobals
	httpTokenBytes = func() (table [256]bool) {
		for char := range table {
			table[char] = ('a' <= char && char <= 'z') ||
				('A' <= char && char <= 'Z') ||
				('0' <= char && char <= '9') ||
				strings.IndexByte("!#$%&'*+-.^_`|~", byte(char)) >= 0
		}
		return table
	}()
	// websocketReservedKeys follows the reserved names in spec Section 7.3.2.
	//
	//nolint:gochecknoglobals
	websocketReservedKeys = map[string]bool{
		// Fetch forbidden request headers.
		"accept-charset":                 true,
		"accept-encoding":                true,
		"access-control-request-headers": true,
		"access-control-request-method":  true,
		"connection":                     true,
		"content-length":                 true,
		"cookie":                         true,
		"cookie2":                        true,
		"date":                           true,
		"dnt":                            true,
		"expect":                         true,
		"host":                           true,
		"keep-alive":                     true,
		"origin":                         true,
		"referer":                        true,
		"set-cookie":                     true,
		"te":                             true,
		"trailer":                        true,
		"transfer-encoding":              true,
		"upgrade":                        true,
		"via":                            true,
		"x-http-method":                  true,
		"x-http-method-override":         true,
		"x-method-override":              true,
		// Controlled by this protocol.
		"content-type":     true,
		"content-encoding": true,
	}
	// websocketValueBytes follows RFC 9110 Section 5.5 without obs-text. A JSON
	// string can't carry the bytes 0x80-0xFF.
	//
	//nolint:gochecknoglobals
	websocketValueBytes = func() (table [256]bool) {
		for char := range table {
			table[char] = char == '\t' || (' ' <= char && char <= '~')
		}
		return table
	}()
)

// WithWebSocket lets the Connect protocol carry client streaming and bidi
// streaming RPCs over WebSocket.
//
// With [Mount], procedures accept WebSocket upgrades as well as HTTP
// requests. Unary and server streaming procedures fail WebSocket RPCs with
// [connect.CodeUnimplemented]. With [NewTransport], Connect clients call
// client streaming and bidi streaming RPCs over WebSocket and the rest over
// HTTP. The gRPC and gRPC-Web protocols don't use WebSocket. The option has
// no effect with [WithGRPC] or [WithGRPCWeb].
//
// Browsers can't set headers on the WebSocket handshake. Clients send the
// request headers of an RPC in the first WebSocket message instead. A server
// accepts only the request headers listed with [WithWebSocketAllowedHeaders].
// HTTP middleware sees only the handshake. Authenticate RPCs in a
// [connect.ServerInterceptor] or in the procedure.
//
// By default a server rejects handshakes from web pages on other origins. To
// allow them, list their origins with [WithWebSocketAllowedOrigins].
//
// The handshake uses HTTP/1.1. An HTTP/2-only client can't connect.
//
// A server RPC ends at the request context deadline or the client timeout,
// whichever comes first. To bound RPCs on the server, set a deadline on the
// request context in HTTP middleware. A deadline set in a
// [connect.ServerInterceptor] reaches the procedure's context, but it doesn't
// interrupt a blocked Receive or Send.
//
// The [http.Server] ReadTimeout and WriteTimeout stop applying once the
// connection upgrades, and [http.TimeoutHandler] can't upgrade connections.
// The server waits up to 10 seconds for the first message.
//
// An [*http.Client] works as is. Its Timeout bounds only the handshake. To
// bound an RPC, use a context deadline. The transport doesn't follow
// redirects on the handshake. A redirect fails the RPC with
// [connect.CodeUnknown].
//
// Any other [HTTPClient] must return the 101 response with its body
// unchanged, and the body must implement [io.ReadWriteCloser]. If the
// HTTPClient buffers or wraps the body, the RPC fails with
// [connect.CodeInternal]. An [*http.Client] with a Timeout wraps the body,
// so an HTTPClient that delegates to one fails too. An HTTPClient that
// follows a redirect also fails the RPC with [connect.CodeInternal].
func WithWebSocket() Option {
	return websocketOption{}
}

// WithWebSocketAllowedHeaders sets the request headers a server accepts from
// clients over WebSocket, much like AllowedHeaders in a CORS configuration.
// Browsers can't set headers on the WebSocket handshake. Clients send the
// request headers of an RPC in the first WebSocket message instead. A request
// header that isn't on the list fails the RPC with [connect.CodeInternal].
//
// The list applies only to RPCs over WebSocket. It doesn't affect RPCs over
// HTTP. It doesn't affect the headers of the handshake itself, such as
// Cookie, either. If a client sends a listed header, its values replace the
// handshake header of the same name.
//
// The list is empty by default. Names match ignoring case, with no wildcards.
// The server never accepts reserved names, such as Cookie or any name
// starting with Connect-, even if they are listed.
//
// Any client can set a listed header. Don't list a header that a proxy sets
// to identify the user, such as X-Forwarded-User.
//
// Each use of the option replaces the previous list.
func WithWebSocketAllowedHeaders(names ...string) Option {
	return websocketAllowedHeadersOption(names)
}

// WithWebSocketAllowedOrigins sets which cross-origin web pages may call the
// server over WebSocket, much like AllowedOrigins in a CORS configuration.
// CORS doesn't apply to WebSocket. Browsers send the handshake without a
// preflight and attach the user's cookies. For RPCs over HTTP, configure CORS
// in HTTP middleware.
//
// By default a server accepts a handshake only if the host in its Origin
// header matches the host of the request. It rejects other handshakes with
// HTTP status 403. A handshake without an Origin header doesn't come from a
// browser, and the server always accepts it. If your web application runs on
// another origin, or a proxy in front of the server rewrites Host, list the
// application's origin. Pages on every listed origin can call the server
// with the user's cookies.
//
// Each entry is a whole origin as in CORS, such as https://app.example.com.
// The server compares it with the Origin header ignoring case, including the
// scheme and the port. There are no wildcards, and the server never accepts
// null.
//
// On a TLS connection, a same-origin Origin must also use https. Behind a
// proxy that terminates TLS, the server can't check the scheme. Serve the
// host with HSTS to stop a page on plain http from opening a WebSocket.
//
// Each use of the option replaces the previous list.
func WithWebSocketAllowedOrigins(origins ...string) Option {
	return websocketAllowedOriginsOption(origins)
}

type websocketOption struct{}

func (websocketOption) apply(opts *options) { opts.websocket = true }

type websocketAllowedHeadersOption []string

func (o websocketAllowedHeadersOption) apply(opts *options) {
	allowedHeaders := make(map[string]struct{}, len(o))
	for _, name := range o {
		// A token is ASCII, so ToLower folds only ASCII.
		if !isHTTPToken(name) {
			continue
		}
		allowedHeaders[strings.ToLower(name)] = struct{}{}
	}
	opts.websocketAllowedHeaders = allowedHeaders
}

type websocketAllowedOriginsOption []string

func (o websocketAllowedOriginsOption) apply(opts *options) {
	opts.websocketAllowedOrigins = slices.Clone(o)
}

// websocketReadMessage reads a whole message into dst. It reuses dst where
// conn.Read allocates a new slice per message.
func websocketReadMessage(ctx context.Context, conn *websocket.Conn, counter *websocketByteCounter, dst *bytes.Buffer) (websocket.MessageType, error) {
	messageType, reader, err := conn.Reader(ctx)
	if err != nil {
		return 0, err
	}
	// Control frames before the message don't count. coder reads them inside
	// Reader. After a failed read, the counter keeps failing reads, which
	// stops coder's Close from draining the rest of the message.
	counter.start()
	if _, err := dst.ReadFrom(reader); err != nil {
		return 0, err
	}
	counter.stop()
	return messageType, nil
}

// websocketParseMarker removes the marker byte from buffer and returns it.
// The payload stays in buffer.
func websocketParseMarker(messageType websocket.MessageType, buffer *bytes.Buffer, codecName string) (byte, *connect.Error) {
	data := buffer.Bytes()
	text := messageType == websocket.MessageText
	if text && !utf8.Valid(data) {
		return 0, errWebSocketInvalidUTF8
	}
	if len(data) == 0 {
		return 0, newWebSocketProtocolError("empty message")
	}
	marker, payload := data[0], data[1:]
	switch marker {
	case websocketMarkerBody:
		if bodyType := websocketBodyType(codecName); messageType != bodyType {
			return 0, newWebSocketProtocolError("B message in a %s frame, expected a %s frame", websocketFrameName(messageType), websocketFrameName(bodyType))
		}
	case websocketMarkerLeadingMetadata, websocketMarkerServerEndStream, websocketMarkerClientEndStream:
		if !text {
			return 0, newWebSocketProtocolError("%c message in a binary frame, expected a text frame", marker)
		}
		if marker == websocketMarkerClientEndStream && len(payload) > 0 {
			return 0, newWebSocketProtocolError("C message has a payload")
		}
		if marker != websocketMarkerClientEndStream && len(payload) == 0 {
			return 0, newWebSocketProtocolError("%c message has no payload", marker)
		}
	default:
		return 0, newWebSocketProtocolError("unknown marker 0x%02x", marker)
	}
	buffer.Next(1)
	return marker, nil
}

// websocketTrimMetadataValue removes what RFC 9110 Section 5.5 says is not
// part of a field value.
func websocketTrimMetadataValue(value string) string {
	return strings.Trim(value, " \t")
}

func websocketMarshalMetadata(buffer *bytes.Buffer, metadata http.Header) {
	buffer.WriteByte(websocketMarkerLeadingMetadata)
	entries := make([][]string, 0, len(metadata))
	for key, values := range metadata {
		entries = append(entries, append([]string{key}, values...))
	}
	slices.SortFunc(entries, func(a, b []string) int { return strings.Compare(a[0], b[0]) })
	_ = websocketAppendJSON(buffer, entries)
}

func websocketAppendJSON(buffer *bytes.Buffer, value any) error {
	if err := json.NewEncoder(buffer).Encode(value); err != nil {
		return err
	}
	// Encode ends with a newline.
	buffer.Truncate(buffer.Len() - 1)
	return nil
}

// websocketDecodeMetadata also returns the keys in the order of the message.
func websocketDecodeMetadata(payload []byte, fromClient bool) (http.Header, []string, *connect.Error) {
	// encoding/json decodes a JSON null into a string as "".
	var entries [][]*string
	if err := json.Unmarshal(payload, &entries); err != nil {
		return nil, nil, newWebSocketProtocolError("M message is not an array of string arrays: %v", err)
	}
	if entries == nil {
		return nil, nil, newWebSocketProtocolError("M message is null, expected an array")
	}
	header := make(http.Header, len(entries))
	keys := make([]string, 0, len(entries))
	for _, entry := range entries {
		if len(entry) < 2 {
			return nil, nil, newWebSocketProtocolError("M message entry needs a key and at least one value")
		}
		if slices.Contains(entry, nil) {
			return nil, nil, newWebSocketProtocolError("M message entry has a null element")
		}
		key := *entry[0]
		values := make([]string, len(entry)-1)
		for i, value := range entry[1:] {
			values[i] = websocketTrimMetadataValue(*value)
		}
		if err := websocketValidateMetadata(key, values, fromClient); err != nil {
			return nil, nil, err
		}
		canonical := http.CanonicalHeaderKey(key)
		if _, ok := header[canonical]; ok {
			return nil, nil, newWebSocketProtocolError("M message has key %q more than once", key)
		}
		header[canonical] = values
		keys = append(keys, key)
	}
	return header, keys, nil
}

func websocketValidateMetadata(key string, values []string, fromClient bool) *connect.Error {
	switch {
	case key == "":
		return newWebSocketProtocolError("M message has an empty key")
	case !isHTTPToken(key):
		return newWebSocketProtocolError("M message key %q is not a valid header name", key)
	case strings.ToLower(key) != key:
		return newWebSocketProtocolError("M message key %q is not lower-case", key)
	}
	if fromClient && websocketIsReservedKey(key) {
		return newWebSocketProtocolError("M message key %q is reserved", key)
	}
	// RFC 008 §7.3.1 leaves invalid base64 to the application.
	if strings.HasSuffix(key, "-bin") {
		return nil
	}
	for _, value := range values {
		if !websocketIsMetadataValue(value) {
			return newWebSocketProtocolError("M message value for key %q is not a valid header value", key)
		}
	}
	return nil
}

func websocketValidateTrailer(key string, values []string) *connect.Error {
	if !isHTTPToken(key) {
		return newWebSocketProtocolError("S message key %q is not a valid header name", key)
	}
	if strings.HasSuffix(strings.ToLower(key), "-bin") {
		return nil
	}
	for _, value := range values {
		if !websocketIsMetadataValue(value) {
			return newWebSocketProtocolError("S message value for key %q is not a valid header value", key)
		}
	}
	return nil
}

// websocketIsReservedKey follows the reserved names in spec Section 7.3.2.
func websocketIsReservedKey(key string) bool {
	return websocketReservedKeys[key] ||
		strings.HasPrefix(key, "proxy-") || strings.HasPrefix(key, "sec-") ||
		strings.HasPrefix(key, "connect-")
}

func isHTTPToken(key string) bool {
	if key == "" {
		return false
	}
	for i := range len(key) {
		if !httpTokenBytes[key[i]] {
			return false
		}
	}
	return true
}

func websocketIsMetadataValue(value string) bool {
	for i := range len(value) {
		if !websocketValueBytes[value[i]] {
			return false
		}
	}
	return true
}

// websocketReadLimit returns the message read limit for coder. readMaxBytes
// caps the payload, and the message limit is one more for the marker byte.
// readMaxBytes of zero or less means no limit, which coder spells -1.
func websocketReadLimit(readMaxBytes int) int64 {
	if readMaxBytes <= 0 {
		return -1
	}
	return int64(readMaxBytes) + 1
}

func websocketMarshalBody(ctx context.Context, dst *bytes.Buffer, codec connect.Codec, msg any, sendMaxBytes int) error {
	dst.WriteByte(websocketMarkerBody)
	if err := codec.MarshalWrite(ctx, dst, msg); err != nil {
		return codecError(connect.CodeInternal, "marshal message", err)
	}
	if size := dst.Len() - 1; sendMaxBytes > 0 && size > sendMaxBytes {
		return connect.Errorf(connect.CodeResourceExhausted, "message size %d exceeds sendMaxBytes %d", size, sendMaxBytes)
	}
	return nil
}

func websocketBodyType(codecName string) websocket.MessageType {
	if codecName == connect.CodecNameJSON {
		return websocket.MessageText
	}
	return websocket.MessageBinary
}

// websocketGraceContext ends [websocketCloseGrace] after ctx. coder drops the
// connection when a read or write context ends, so a nearly done write or
// close handshake gets time to finish. coder bounds the close handshake at 5s
// but not the drain of a partly read frame.
func websocketGraceContext(ctx context.Context) (context.Context, context.CancelFunc) {
	graceCtx, cancel := context.WithCancel(context.WithoutCancel(ctx))
	stop := context.AfterFunc(ctx, func() {
		time.AfterFunc(websocketCloseGrace, cancel)
	})
	return graceCtx, func() {
		stop()
		cancel()
	}
}

func newWebSocketProtocolError(format string, args ...any) *connect.Error {
	message := fmt.Sprintf(format, args...)
	return connect.NewError(connect.CodeInternal, "protocol error: "+message).WithCause(errWebSocketProtocol)
}

func websocketCause(err error) error {
	if errors.Is(err, io.EOF) {
		return io.ErrUnexpectedEOF
	}
	return err
}

// newWebSocketDecodeError reports a B payload that doesn't decode. request
// says whether it is a request message: see malformedMessageCode.
func newWebSocketDecodeError(request bool, err error) *connect.Error {
	code := malformedMessageCode(request)
	return connect.NewError(code, "protocol error: unmarshal message: "+err.Error()).WithCause(errWebSocketProtocol)
}

func websocketFrameName(messageType websocket.MessageType) string {
	if messageType == websocket.MessageText {
		return "text"
	}
	return "binary"
}

// coder's no-context-takeover mode satisfies RFC 008 Section 10.
func websocketCompressionMode(opts *options) websocket.CompressionMode {
	if len(opts.compressors) == 0 {
		return websocket.CompressionDisabled
	}
	return websocket.CompressionNoContextTakeover
}

func websocketNegotiatedDeflate(header http.Header) (negotiated, noContextTakeover bool) {
	for _, value := range header.Values("Sec-WebSocket-Extensions") {
		for extension := range strings.SplitSeq(value, ",") {
			name, params, _ := strings.Cut(extension, ";")
			if strings.TrimSpace(name) != "permessage-deflate" {
				continue
			}
			var client, server bool
			for param := range strings.SplitSeq(params, ";") {
				switch strings.TrimSpace(param) {
				case "client_no_context_takeover":
					client = true
				case "server_no_context_takeover":
					server = true
				}
			}
			return true, client && server
		}
	}
	return false, false
}

// coder's read limit bounds only the decompressed size, and RFC 008 Section 12
// requires a bound on the compressed bytes too. The margin covers frame
// headers, deflate overhead and bytes buffered ahead of the message.
type websocketByteCounter struct {
	read    atomic.Int64
	limit   atomic.Int64
	reading atomic.Bool
}

func (c *websocketByteCounter) start() {
	c.read.Store(0)
	c.reading.Store(true)
}

func (c *websocketByteCounter) stop() {
	c.reading.Store(false)
}

// setReadLimit follows a coder read limit, where -1 means no limit.
func (c *websocketByteCounter) setReadLimit(readLimit int64) {
	if readLimit < 0 {
		c.limit.Store(math.MaxInt64)
		return
	}
	c.limit.Store(2*readLimit + 4096)
}

func (c *websocketByteCounter) count(n int) error {
	if !c.reading.Load() {
		return nil
	}
	read := c.read.Add(int64(n))
	if limit := c.limit.Load(); read > limit {
		return fmt.Errorf("%w of %d bytes", errWebSocketCompressedTooBig, limit)
	}
	return nil
}

// countRead reads from reader into p and counts the bytes.
func (c *websocketByteCounter) countRead(reader io.Reader, p []byte) (int, error) {
	if err := c.count(0); err != nil {
		return 0, err
	}
	n, err := reader.Read(p)
	if countErr := c.count(n); countErr != nil {
		return n, countErr
	}
	return n, err
}

type websocketCountingConn struct {
	net.Conn

	counter *websocketByteCounter
}

func (c *websocketCountingConn) Read(p []byte) (int, error) {
	return c.counter.countRead(c.Conn, p)
}

type websocketCountingBody struct {
	io.ReadWriteCloser

	counter *websocketByteCounter
}

func (b *websocketCountingBody) Read(p []byte) (int, error) {
	return b.counter.countRead(b.ReadWriteCloser, p)
}
