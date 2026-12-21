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
	"context"
	"encoding/json"
	"errors"
	"io"
	"maps"
	"net"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/internal/bufferpool"
	"github.com/coder/websocket"
)

const (
	websocketFirstMessageTimeout = 10 * time.Second
	websocketCloseTimeout        = 5 * time.Second
	// The server pings after writing nothing for this long, below the common
	// 60s idle timeout of proxies and load balancers.
	websocketPingInterval = 30 * time.Second
	// An error names at most this many refused keys of M.
	websocketMaxRefusedKeys = 10
)

// websocketServerStream's Receive and Send may run concurrently. read owns
// the connection's reads and hands each message to Receive. finish runs once,
// after the handler returns or when the RPC fails before dispatch. Writes end
// websocketCloseGrace after ctx.
type websocketServerStream struct {
	ctx          context.Context //nolint:containedctx // the stream is the RPC's lifetime
	ioCtx        context.Context //nolint:containedctx // ends shortly after ctx, see websocketGraceContext
	cancel       context.CancelCauseFunc
	sendMaxBytes int
	conn         *websocket.Conn
	netConn      net.Conn
	counter      *websocketByteCounter
	compressed   bool
	readCtx      context.Context //nolint:containedctx // ctx without its cancelation
	codec        connect.Codec
	info         *connect.CallInfo
	messages     chan websocketMessage

	peerGone          atomic.Bool
	lastWriteUnixNano atomic.Int64

	receivedEnd bool
	sentHeader  bool
}

type websocketMessage struct {
	marker byte
	buffer *bytes.Buffer
}

func (s *websocketServerStream) SendHeaders() error {
	if err := context.Cause(s.ctx); err != nil {
		return wrapIfContextError(err)
	}
	return s.writeHeader(s.ioCtx)
}

func (s *websocketServerStream) Send(msg any) error {
	if err := context.Cause(s.ctx); err != nil {
		return wrapIfContextError(err)
	}
	body := bufferpool.Get()
	defer bufferpool.Put(body)
	if err := websocketMarshalBody(s.ctx, body, s.codec, msg, s.sendMaxBytes); err != nil {
		return err
	}
	if err := s.writeHeader(s.ioCtx); err != nil {
		return err
	}
	if err := s.write(s.ioCtx, websocketBodyType(s.codec.Name()), body.Bytes()); err != nil {
		return s.writeError(err)
	}
	s.info.SendStats = connect.MessageStats{Size: body.Len() - 1}
	return nil
}

func (s *websocketServerStream) Receive(msg any) error {
	if s.receivedEnd {
		return io.EOF
	}
	if err := context.Cause(s.ctx); err != nil {
		return wrapIfContextError(err)
	}
	var message websocketMessage
	var more bool
	select {
	case message, more = <-s.messages:
	case <-s.ctx.Done():
		return wrapIfContextError(context.Cause(s.ctx))
	}
	if !more {
		s.receivedEnd = true
		return io.EOF
	}
	defer bufferpool.Put(message.buffer)
	if message.marker != websocketMarkerBody {
		return s.fail(newWebSocketProtocolError("unexpected %c message from client", message.marker))
	}
	s.info.ReceiveStats = connect.MessageStats{Size: message.buffer.Len()}
	if err := s.codec.UnmarshalRead(s.ctx, message.buffer, msg); err != nil {
		return s.fail(newWebSocketDecodeError(true, err))
	}
	return nil
}

// writeHeader sends M with the response headers if it hasn't been sent. A
// connect- header is left out of M and then fails the RPC.
func (s *websocketServerStream) writeHeader(ctx context.Context) error {
	if s.sentHeader {
		return nil
	}
	header, headerErr := websocketResponseMetadata(s.info.ResponseHeader(), "header")
	buffer := bufferpool.Get()
	defer bufferpool.Put(buffer)
	websocketMarshalMetadata(buffer, header)
	if err := s.write(ctx, websocket.MessageText, buffer.Bytes()); err != nil {
		return s.writeError(err)
	}
	s.sentHeader = true
	if headerErr != nil {
		return s.fail(headerErr)
	}
	return nil
}

func (s *websocketServerStream) write(ctx context.Context, messageType websocket.MessageType, data []byte) error {
	err := s.conn.Write(ctx, messageType, data)
	s.lastWriteUnixNano.Store(time.Now().UnixNano())
	return err
}

func (s *websocketServerStream) writeError(err error) error {
	if s.ctx.Err() != nil {
		return wrapIfContextDone(s.ctx, err)
	}
	return s.connectionEnded(err)
}

// finish writes the RPC's outcome. A failure recorded as the context's cause
// replaces the handler's error, and so does an expired deadline.
func (s *websocketServerStream) finish(ctx context.Context, err error) {
	s.cancel(errWebSocketFinished)
	cause := context.Cause(ctx)
	if errors.Is(cause, errWebSocketFinished) {
		cause = nil
	}
	if s.peerGone.Load() {
		// RFC 008 Section 8: no S once the connection has ended.
		_ = s.conn.CloseNow()
		return
	}
	switch {
	case errors.Is(cause, websocket.ErrMessageTooBig):
		// coder already sent 1009. Close would drain the rest of the message
		// with no deadline and hang on a client that stalls.
		_ = s.conn.CloseNow()
		return
	case errors.Is(cause, errWebSocketCompressedTooBig):
		s.close(websocket.StatusMessageTooBig)
		return
	case errors.Is(cause, errWebSocketInvalidUTF8):
		s.close(websocket.StatusInvalidFramePayloadData)
		return
	}
	writeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), websocketCloseTimeout)
	defer cancel()
	if headerErr := s.writeHeader(writeCtx); headerErr != nil {
		if !s.sentHeader {
			_ = s.conn.CloseNow()
			return
		}
		if cause == nil {
			cause = headerErr
		}
	}
	closeCode := websocket.StatusNormalClosure
	trailer, trailerErr := websocketResponseMetadata(s.info.ResponseTrailer(), "trailer")
	if causeErr, ok := asError(cause); ok {
		err = causeErr
		if errors.Is(causeErr, errWebSocketProtocol) {
			closeCode = websocket.StatusProtocolError
		}
	} else if errors.Is(cause, context.DeadlineExceeded) {
		// RFC 008 Section 11.1, even if the handler returned nil.
		err = wrapIfContextError(cause)
	} else if trailerErr != nil {
		err = trailerErr
	}
	buffer := bufferpool.Get()
	defer bufferpool.Put(buffer)
	if s.encodeEndStream(buffer, trailer, err) != nil {
		s.close(websocket.StatusInternalError)
		return
	}
	if writeErr := s.conn.Write(writeCtx, websocket.MessageText, buffer.Bytes()); writeErr != nil {
		_ = s.conn.CloseNow()
		return
	}
	s.close(closeCode)
}

// close bounds the close handshake with a deadline on the connection. coder
// otherwise waits with no deadline for the rest of a message the client is
// sending.
func (s *websocketServerStream) close(code websocket.StatusCode) {
	_ = s.netConn.SetDeadline(time.Now().Add(websocketCloseTimeout))
	_ = s.conn.Close(code, "")
}

func (s *websocketServerStream) setReadLimit(readLimit int64) {
	s.conn.SetReadLimit(readLimit)
	if s.compressed {
		s.counter.setReadLimit(readLimit)
	}
}

// encodeEndStream writes S into buffer. Over sendMaxBytes it falls back to
// only the error code and message, as on Connect.
func (s *websocketServerStream) encodeEndStream(buffer *bytes.Buffer, trailer http.Header, rpcErr error) error {
	end := &connectEndStreamMessage{Trailer: trailer}
	if rpcErr != nil {
		end.Error = newConnectWireError(rpcErr)
	}
	buffer.WriteByte(websocketMarkerServerEndStream)
	if err := websocketAppendJSON(buffer, end); err != nil {
		return err
	}
	size := buffer.Len() - 1
	if s.sendMaxBytes <= 0 || size <= s.sendMaxBytes {
		return nil
	}
	if rpcErr == nil {
		rpcErr = connect.Errorf(connect.CodeResourceExhausted, "end of stream size %d exceeds sendMaxBytes %d", size, s.sendMaxBytes)
	}
	end = &connectEndStreamMessage{Error: newConnectWireError(rpcErr)}
	end.Error.Details = nil
	// Discard all but the marker byte.
	buffer.Truncate(1)
	return websocketAppendJSON(buffer, end)
}

// read reads the connection until it ends, which finish does on close. It
// raises the read limit after M and closes messages at C. A message after C
// fails the RPC, as RFC 008 Section 8.1 requires.
func (s *websocketServerStream) read(readMaxBytes int) {
	receivedEnd := false
	for {
		buffer := bufferpool.Get()
		marker, err := s.readMessage(buffer)
		if err == nil && receivedEnd {
			err = s.fail(newWebSocketProtocolError("%c message after C", marker))
		}
		if err != nil {
			bufferpool.Put(buffer)
			s.drain()
			return
		}
		if marker == websocketMarkerLeadingMetadata {
			s.setReadLimit(websocketReadLimit(readMaxBytes))
		}
		if marker == websocketMarkerClientEndStream {
			bufferpool.Put(buffer)
			close(s.messages)
			receivedEnd = true
			continue
		}
		select {
		case s.messages <- websocketMessage{marker: marker, buffer: buffer}:
		case <-s.ctx.Done():
			bufferpool.Put(buffer)
			s.drain()
			return
		}
	}
}

// drain discards messages until the connection ends, so the client's writes
// don't block finish's.
func (s *websocketServerStream) drain() {
	buffer := bufferpool.Get()
	defer bufferpool.Put(buffer)
	for {
		buffer.Reset()
		if _, err := websocketReadMessage(s.readCtx, s.conn, s.counter, buffer); err != nil {
			return
		}
	}
}

func (s *websocketServerStream) readMessage(buffer *bytes.Buffer) (byte, error) {
	messageType, err := websocketReadMessage(s.readCtx, s.conn, s.counter, buffer)
	if err != nil {
		return 0, s.connectionEnded(err)
	}
	marker, parseErr := websocketParseMarker(messageType, buffer, s.codec.Name())
	if parseErr != nil {
		return 0, s.fail(parseErr)
	}
	return marker, nil
}

// connectionEnded before S means the client canceled, or coder closed with
// 1009 for a message over the read limit. It returns the RPC's first cause.
func (s *websocketServerStream) connectionEnded(err error) error {
	err = websocketCause(err)
	if errors.Is(err, websocket.ErrMessageTooBig) || errors.Is(err, errWebSocketCompressedTooBig) {
		err = connect.Errorf(connect.CodeResourceExhausted, "read message: %s", err).WithCause(err)
	} else {
		s.peerGone.Store(true)
		err = connect.Errorf(connect.CodeCanceled, "client closed the connection: %s", err).WithCause(err)
	}
	s.cancel(err)
	return wrapIfContextError(context.Cause(s.ctx))
}

// receiveMetadata waits for M, failing the RPC if it doesn't arrive in time.
func (s *websocketServerStream) receiveMetadata() (http.Header, []string, error) {
	timer := time.NewTimer(websocketFirstMessageTimeout)
	defer timer.Stop()
	var message websocketMessage
	var more bool
	select {
	case message, more = <-s.messages:
	case <-timer.C:
		return nil, nil, s.fail(connect.Errorf(connect.CodeDeadlineExceeded, "no M message within %s", websocketFirstMessageTimeout))
	case <-s.ctx.Done():
		return nil, nil, wrapIfContextError(context.Cause(s.ctx))
	}
	if !more {
		return nil, nil, s.fail(newWebSocketProtocolError("first message is C, expected M"))
	}
	defer bufferpool.Put(message.buffer)
	if message.marker != websocketMarkerLeadingMetadata {
		return nil, nil, s.fail(newWebSocketProtocolError("first message is %c, expected M", message.marker))
	}
	metadata, keys, decodeErr := websocketDecodeMetadata(message.buffer.Bytes(), true)
	if decodeErr != nil {
		return nil, nil, s.fail(decodeErr)
	}
	return metadata, keys, nil
}

// fail records err as the RPC's cause, which finish writes in S.
func (s *websocketServerStream) fail(err error) error {
	s.cancel(err)
	return err
}

func newWebSocketHandler(server *connect.Server, spec connect.Spec, opts *options, next http.Handler) http.Handler {
	codecs := newReadOnlyCodecs(opts.codecs)
	return http.HandlerFunc(func(responseWriter http.ResponseWriter, request *http.Request) {
		if !websocketIsUpgrade(request) {
			next.ServeHTTP(responseWriter, request)
			return
		}
		// A cache must not store a refused handshake for the procedure's URL.
		responseWriter.Header().Set("Cache-Control", "no-store")
		if !opts.websocket {
			http.Error(responseWriter, "WebSocket is not enabled for this procedure", http.StatusBadRequest)
			return
		}
		websocketServe(server, spec, opts, codecs, responseWriter, request)
	})
}

func websocketServe(
	server *connect.Server,
	spec connect.Spec,
	opts *options,
	codecs readOnlyCodecs,
	responseWriter http.ResponseWriter,
	request *http.Request,
) {
	codec, subprotocol := websocketNegotiateCodec(request.Header, codecs)
	if codec == nil {
		http.Error(responseWriter, "no supported Connect subprotocol offered", http.StatusBadRequest)
		return
	}
	allowedOrigin := websocketIsAllowedOrigin(request.Header, opts.websocketAllowedOrigins)
	// coder's same-origin check compares only the host.
	if !allowedOrigin && request.TLS != nil && !websocketIsSecureOrigin(request.Header) {
		http.Error(responseWriter, "request Origin must use https on a TLS connection", http.StatusForbidden)
		return
	}
	// coder writes 101 before it hijacks, so refuse up front.
	if !websocketCanHijack(responseWriter) {
		websocketRefuse(responseWriter, connect.Errorf(connect.CodeInternal, "%T does not implement http.Hijacker", responseWriter))
		return
	}
	hijacker := &websocketHijacker{ResponseWriter: responseWriter}
	hijacker.counter.setReadLimit(-1)
	// Accept checks the Origin and writes 403 for a cross-origin handshake
	// that isn't allowed. Its OriginPatterns are globs, so they aren't used.
	conn, err := websocket.Accept(hijacker, request, &websocket.AcceptOptions{
		Subprotocols:         []string{subprotocol},
		InsecureSkipVerify:   allowedOrigin,
		CompressionMode:      websocketCompressionMode(opts),
		CompressionThreshold: opts.compressMinBytes,
	})
	if err != nil {
		return
	}
	// net/http doesn't close hijacked connections, even after a panic.
	defer func() { _ = conn.CloseNow() }()

	ctx, cancel := context.WithCancelCause(request.Context())
	defer cancel(nil)
	timeout, hasTimeout, timeoutErr := websocketParseTimeout(request.URL.RawQuery)
	if hasTimeout {
		var cancelTimeout context.CancelFunc
		ctx, cancelTimeout = context.WithTimeout(ctx, timeout)
		defer cancelTimeout()
	}
	ioCtx, cancelIO := websocketGraceContext(ctx)
	defer cancelIO()
	info := &connect.CallInfo{TransportInfo: &ServerInfo{request: request}}
	info.Spec = spec
	info.PeerAddr = request.RemoteAddr
	info.Protocol = connect.ProtocolNameConnect
	info.Codec = codec.Name()
	info.RequestEncoding = connect.CompressionNameIdentity
	info.ResponseEncoding = connect.CompressionNameIdentity
	stream := &websocketServerStream{
		ctx:          ctx,
		ioCtx:        ioCtx,
		readCtx:      context.WithoutCancel(ctx),
		cancel:       cancel,
		sendMaxBytes: opts.sendMaxBytes,
		conn:         conn,
		netConn:      hijacker.conn,
		counter:      &hijacker.counter,
		codec:        codec,
		info:         info,
		messages:     make(chan websocketMessage),
	}
	stream.compressed, _ = websocketNegotiatedDeflate(responseWriter.Header())
	// M is bounded like HTTP headers, whatever the message read limit.
	stream.setReadLimit(websocketReadLimit(http.DefaultMaxHeaderBytes))
	go stream.read(opts.readMaxBytes)
	if spec.StreamType&connect.StreamTypeClient == 0 {
		stream.finish(ctx, connect.NewError(connect.CodeUnimplemented, "WebSocket supports only client and bidi streaming RPCs"))
		return
	}
	if timeoutErr != nil {
		stream.finish(ctx, timeoutErr)
		return
	}
	metadata, metadataKeys, err := stream.receiveMetadata()
	if err != nil {
		stream.finish(ctx, err)
		return
	}
	header, headerErr := websocketRequestHeader(request, metadata, metadataKeys, opts.websocketAllowedHeaders)
	if headerErr != nil {
		stream.cancel(headerErr)
		stream.finish(ctx, headerErr)
		return
	}
	go stream.heartbeat() //nolint:contextcheck // the stream holds ctx
	fromHTTPHeader(info.RequestHeader(), header)
	stream.finish(ctx, scrubHandlerError(ctx, server.Call(ctx, spec.Procedure, info, stream)))
}

// heartbeat pings the client after websocketPingInterval without a write.
// coder closes the connection when a ping can't be written within 5s, which
// Receive reports as a client disconnect.
func (s *websocketServerStream) heartbeat() {
	timer := time.NewTimer(websocketPingInterval)
	defer timer.Stop()
	for {
		select {
		case <-s.ioCtx.Done():
			return
		case <-timer.C:
		}
		idle := time.Since(time.Unix(0, s.lastWriteUnixNano.Load()))
		if idle < websocketPingInterval {
			timer.Reset(websocketPingInterval - idle)
			continue
		}
		// Reset before Ping, which can wait a whole interval for the pong.
		timer.Reset(websocketPingInterval)
		// Return pong frames may not be read if the handler is not calling
		// Receive, or if the client is busy sending payloads. We ignore the
		// deadline since it does not mean the client disappeared.
		pingCtx, cancel := context.WithTimeout(s.ioCtx, websocketPingInterval)
		err := s.conn.Ping(pingCtx)
		cancel()
		if err != nil && !errors.Is(err, context.DeadlineExceeded) {
			return
		}
	}
}

type websocketHijacker struct {
	http.ResponseWriter

	conn     net.Conn
	counting websocketCountingConn
	counter  websocketByteCounter
}

func (h *websocketHijacker) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	conn, readWriter, err := http.NewResponseController(h.ResponseWriter).Hijack()
	if err != nil {
		return conn, readWriter, err
	}
	h.conn = conn
	h.counting = websocketCountingConn{Conn: conn, counter: &h.counter}
	return &h.counting, readWriter, nil
}

// websocketCanHijack reports whether [http.ResponseController] can hijack
// responseWriter.
func websocketCanHijack(responseWriter http.ResponseWriter) bool {
	for {
		switch writer := responseWriter.(type) {
		case http.Hijacker:
			return true
		case interface{ Unwrap() http.ResponseWriter }:
			responseWriter = writer.Unwrap()
		default:
			return false
		}
	}
}

// websocketRefuse refuses the handshake with a Connect JSON error body.
func websocketRefuse(responseWriter http.ResponseWriter, err *connect.Error) {
	data, marshalErr := json.Marshal(newConnectWireError(err))
	if marshalErr != nil {
		http.Error(responseWriter, err.Message(), connectCodeToHTTP(err.Code()))
		return
	}
	setHeaderCanonical(responseWriter.Header(), headerContentType, connectUnaryContentTypeJSON)
	responseWriter.WriteHeader(connectCodeToHTTP(err.Code()))
	_, _ = responseWriter.Write(data)
}

// websocketRequestHeader validates the metadata and builds the RPC's
// effective headers to present to the handler. A metadata key must be on
// allowedHeaders. Its values replace the handshake headers of that name,
// which a proxy may have set.
func websocketRequestHeader(
	request *http.Request,
	metadata http.Header,
	metadataKeys []string,
	allowedHeaders map[string]struct{},
) (http.Header, *connect.Error) {
	var refusedKeys []string
	for _, key := range metadataKeys {
		if _, ok := allowedHeaders[key]; !ok {
			refusedKeys = append(refusedKeys, key)
		}
	}
	if len(refusedKeys) > 0 {
		return nil, newWebSocketRefusedKeysError(refusedKeys)
	}
	header := make(http.Header, len(request.Header)+len(metadata)+1)
	for key, values := range request.Header {
		if key == "Connection" || key == "Upgrade" ||
			strings.HasPrefix(key, "Sec-Websocket-") || strings.HasPrefix(key, "Connect-") {
			continue
		}
		// HTTP middleware can add a handshake header in any spelling.
		if _, ok := metadata[http.CanonicalHeaderKey(key)]; ok {
			continue
		}
		header[key] = values
	}
	header.Set(headerHost, request.Host)
	maps.Copy(header, metadata)
	return header, nil
}

// newWebSocketRefusedKeysError names the keys in the order of M.
func newWebSocketRefusedKeysError(refusedKeys []string) *connect.Error {
	if len(refusedKeys) == 1 {
		return newWebSocketProtocolError("M message key %q is not on the server's allow list", refusedKeys[0])
	}
	var more string
	if rest := len(refusedKeys) - websocketMaxRefusedKeys; rest > 0 {
		refusedKeys = refusedKeys[:websocketMaxRefusedKeys]
		more = " and " + strconv.Itoa(rest) + " more"
	}
	quotedKeys := make([]string, len(refusedKeys))
	for i, key := range refusedKeys {
		quotedKeys[i] = strconv.Quote(key)
	}
	return newWebSocketProtocolError(
		"M message keys %s%s are not on the server's allow list",
		strings.Join(quotedKeys, ", "), more,
	)
}

// websocketResponseMetadata builds M or S metadata. A client fails the call on
// invalid metadata but a server drops it, like a net/http server on HTTP/2. A
// connect- key is left out and fails the RPC, as spec Sections 7.4 and 9
// require.
func websocketResponseMetadata(header *connect.Header, kind string) (http.Header, error) {
	metadata := make(http.Header)
	var err error
	for key, values := range header.All() {
		if len(values) == 0 {
			continue
		}
		lowerKey := strings.ToLower(key)
		if strings.HasPrefix(lowerKey, "connect-") {
			if err == nil {
				err = connect.Errorf(connect.CodeInternal, "response %s %q is reserved for the protocol", kind, lowerKey)
			}
			continue
		}
		if _, ok := protocolHeaders[key]; ok || !isHTTPToken(lowerKey) {
			continue
		}
		for _, value := range values {
			value = websocketTrimMetadataValue(value)
			if strings.HasSuffix(lowerKey, "-bin") || websocketIsMetadataValue(value) {
				metadata[lowerKey] = append(metadata[lowerKey], value)
			}
		}
	}
	return metadata, err
}

// websocketIsAllowedOrigin reports whether the handshake's only Origin is on
// allowedOrigins. Origins are compared whole, ignoring ASCII case.
func websocketIsAllowedOrigin(header http.Header, allowedOrigins []string) bool {
	origins := header.Values("Origin")
	if len(origins) != 1 || !websocketIsOrigin(origins[0]) {
		return false
	}
	// Both are ASCII, so EqualFold folds only ASCII.
	return slices.ContainsFunc(allowedOrigins, func(allowedOrigin string) bool {
		return websocketIsOrigin(allowedOrigin) && strings.EqualFold(allowedOrigin, origins[0])
	})
}

// websocketIsSecureOrigin reports whether the handshake has no Origin or its
// Origin uses https. coder checks only the first Origin.
func websocketIsSecureOrigin(header http.Header) bool {
	origin := header.Get("Origin")
	if origin == "" {
		return true
	}
	scheme, _, _ := strings.Cut(origin, "://")
	return strings.EqualFold(scheme, "https")
}

// websocketIsOrigin reports whether origin is an ASCII scheme://host[:port].
func websocketIsOrigin(origin string) bool {
	scheme, host, ok := strings.Cut(origin, "://")
	if !ok || scheme == "" || host == "" {
		return false
	}
	for _, char := range scheme + host {
		switch {
		case 'a' <= char && char <= 'z', 'A' <= char && char <= 'Z', '0' <= char && char <= '9':
		case strings.ContainsRune("+-.:[]_", char):
		default:
			return false
		}
	}
	return true
}

func websocketNegotiateCodec(header http.Header, codecs readOnlyCodecs) (connect.Codec, string) {
	for _, value := range header.Values("Sec-WebSocket-Protocol") {
		for token := range strings.SplitSeq(value, ",") {
			token = strings.TrimSpace(token)
			name, ok := strings.CutPrefix(token, websocketSubprotocolPrefix)
			if !ok {
				continue
			}
			if codec := codecs.Get(name); codec != nil {
				return codec, token
			}
		}
	}
	return nil, ""
}

func websocketParseTimeout(rawQuery string) (time.Duration, bool, error) {
	// Scanned by hand, since ParseQuery skips a pair it can't unescape.
	var timeoutValue string
	var found bool
	for pair := range strings.SplitSeq(rawQuery, "&") {
		key, value, _ := strings.Cut(pair, "=")
		if key, err := url.QueryUnescape(key); err != nil || key != websocketTimeoutQueryParameter {
			continue
		}
		value, err := url.QueryUnescape(value)
		if err != nil {
			return 0, false, connect.Errorf(connect.CodeInvalidArgument, "parse timeout: %s", err)
		}
		if found {
			return 0, false, connect.NewError(connect.CodeInvalidArgument, "parse timeout: more than one value supplied")
		}
		timeoutValue, found = value, true
	}
	if !found {
		return 0, false, nil
	} else if timeoutValue == "" {
		return 0, false, connect.NewError(connect.CodeInvalidArgument, "parse timeout: no value supplied")
	}
	timeout, err := connectParseTimeout(timeoutValue)
	if err != nil {
		return 0, false, err
	}
	return timeout, true, nil
}

func websocketIsUpgrade(request *http.Request) bool {
	return request.Method == http.MethodGet &&
		headerHasToken(request.Header, "Connection", "upgrade") &&
		headerHasToken(request.Header, "Upgrade", "websocket")
}

func headerHasToken(header http.Header, key, token string) bool {
	for _, value := range header.Values(key) {
		for field := range strings.SplitSeq(value, ",") {
			if strings.EqualFold(strings.TrimSpace(field), token) {
				return true
			}
		}
	}
	return false
}
