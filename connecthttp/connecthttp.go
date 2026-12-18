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

// Package connecthttp adapts [connect] onto [net/http]. It provides
// [NewTransport] for client-side [connect.Client] values and a [Mount] entry
// point for servers.
//
// The package implements the Connect, gRPC, and gRPC-Web wire protocols.
package connecthttp

import (
	"context"
	"crypto/tls"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"sync/atomic"

	"connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connectgzip"
	"connectrpc.com/connect/v2/connectproto"
)

// HTTPClient is the HTTP client surface the transport drives. The
// standard library's [*http.Client] satisfies it.
type HTTPClient interface {
	// Do sends request and returns the HTTP response.
	Do(*http.Request) (*http.Response, error)
}

// ClientInfo is the HTTP metadata for a client RPC, carried on
// [connect.CallInfo.TransportInfo]. Its methods are safe for concurrent use.
// They return zero values until the request is sent or the response arrives.
type ClientInfo struct {
	request  atomic.Pointer[http.Request]
	response atomic.Pointer[http.Response]

	websocketBody *websocketCountingBody // counts a WebSocket call's reads
}

// ClientInfoForContext returns the [*ClientInfo] carried on the client-side
// [connect.CallInfo]'s TransportInfo, if there is one. It reports false when
// the RPC is not dispatched over HTTP. The transport sets it when it opens
// the stream. To read it after a call returns, attach the CallInfo with
// [connect.NewClientContext] first.
func ClientInfoForContext(ctx context.Context) (*ClientInfo, bool) {
	callInfo, ok := connect.CallInfoForClientContext(ctx)
	if !ok {
		return nil, false
	}
	info, ok := callInfo.TransportInfo.(*ClientInfo)
	return info, ok
}

// HTTPMethod is the HTTP method of the dispatched request, "POST" by
// default, "GET" when [WithHTTPGet] upgrades a side-effect-free unary call.
// A [WithWebSocket] call reports "GET", the handshake's method.
func (c *ClientInfo) HTTPMethod() string {
	request := c.loadRequest()
	if request == nil {
		return ""
	}
	return request.Method
}

// RequestURL is the URL the transport dispatched to. Returned by
// value, so callers may inspect or modify their copy without
// affecting the live request.
func (c *ClientInfo) RequestURL() url.URL {
	request := c.loadRequest()
	if request == nil || request.URL == nil {
		return url.URL{}
	}
	return *request.URL
}

// ResponseStatus is the HTTP status code returned by the server. Zero
// before the response arrives.
func (c *ClientInfo) ResponseStatus() int {
	response := c.loadResponse()
	if response == nil {
		return 0
	}
	return response.StatusCode
}

// ResponseProto is the HTTP protocol version reported on the
// response, e.g. "HTTP/2.0". Empty before the response arrives.
func (c *ClientInfo) ResponseProto() string {
	response := c.loadResponse()
	if response == nil {
		return ""
	}
	return response.Proto
}

// TLS is the TLS connection state for the response, or nil if the
// transport was plain HTTP or the response has not yet arrived.
func (c *ClientInfo) TLS() *tls.ConnectionState {
	response := c.loadResponse()
	if response == nil {
		return nil
	}
	return response.TLS
}

func (c *ClientInfo) loadRequest() *http.Request {
	if c == nil {
		return nil
	}
	return c.request.Load()
}

func (c *ClientInfo) loadResponse() *http.Response {
	if c == nil {
		return nil
	}
	return c.response.Load()
}

// ServerInfo is the HTTP metadata for a server RPC, carried on
// [connect.CallInfo.TransportInfo].
type ServerInfo struct {
	request *http.Request
}

// ServerInfoForContext returns the [*ServerInfo] carried on the server-side
// [connect.CallInfo]'s TransportInfo, if there is one. It reports false when
// the RPC is not served over HTTP.
func ServerInfoForContext(ctx context.Context) (*ServerInfo, bool) {
	callInfo, ok := connect.CallInfoForServerContext(ctx)
	if !ok {
		return nil, false
	}
	info, ok := callInfo.TransportInfo.(*ServerInfo)
	return info, ok
}

// HTTPMethod is the HTTP method of the incoming request.
func (s *ServerInfo) HTTPMethod() string {
	if s == nil || s.request == nil {
		return ""
	}
	return s.request.Method
}

// RequestURL is the URL of the incoming request as net/http parsed
// it (request-URI form, not absolute). Returned by value.
func (s *ServerInfo) RequestURL() url.URL {
	if s == nil || s.request == nil || s.request.URL == nil {
		return url.URL{}
	}
	return *s.request.URL
}

// RequestProto is the HTTP protocol version reported on the request,
// e.g. "HTTP/1.1" or "HTTP/2.0".
func (s *ServerInfo) RequestProto() string {
	if s == nil || s.request == nil {
		return ""
	}
	return s.request.Proto
}

// TLS is the TLS connection state for the incoming connection, or
// nil for plain HTTP.
func (s *ServerInfo) TLS() *tls.ConnectionState {
	if s == nil || s.request == nil {
		return nil
	}
	return s.request.TLS
}

// HTTPGetQueryParams returns the raw HTTP Get URL parameters.
func (s *ServerInfo) HTTPGetQueryParams() url.Values {
	if s == nil || s.request == nil || s.request.Method != http.MethodGet {
		return nil
	}
	return s.request.URL.Query()
}

// ServeMux is the subset of [http.ServeMux] used by [Mount].
// Any router that satisfies this interface can host Connect routes.
type ServeMux interface {
	// Handle registers handler for pattern.
	Handle(pattern string, handler http.Handler)
}

// encodingOrIdentity normalizes an empty compression name to "identity".
func encodingOrIdentity(name string) string {
	if name == "" {
		return connect.CompressionNameIdentity
	}
	return name
}

// NewTransport returns a [connect.Transport] that dispatches RPCs over
// httpClient against baseURL. Pass the returned transport to
// [connect.NewClient] before constructing generated service clients.
func NewTransport(httpClient HTTPClient, baseURL string, options ...Option) connect.Transport {
	parsed, err := url.Parse(baseURL)
	if err != nil {
		parsed = nil
	}
	opts := defaultOptions()
	for _, opt := range options {
		opt.apply(&opts)
	}
	return &transport{
		httpClient: httpClient,
		baseURLPtr: parsed,
		baseURLErr: err,
		options:    opts,
	}
}

// defaultOptions returns the options with the defaults every transport and
// server starts from before user options are applied.
func defaultOptions() options {
	return options{
		protocol:       connect.ProtocolNameConnect,
		codecs:         defaultCodecs(),
		compressors:    defaultCompressors(),
		readMaxBytes:   defaultReadMaxBytes,
		getUseFallback: true,
	}
}

// defaultCodecs returns the proto and JSON codecs every transport and handler
// registers by default.
func defaultCodecs() []connect.Codec {
	return []connect.Codec{
		connectproto.NewBinaryCodec(),
		connectproto.NewJSONCodec(),
	}
}

// defaultCompressors returns the gzip compressor registered by default.
func defaultCompressors() []connect.Compressor {
	return []connect.Compressor{connectgzip.New()}
}

// Mount registers an [http.Handler] for each of server's procedures on mux,
// plus a per-service catch-all that routes RPC requests for unknown methods
// through [connect.Server.Call]. Non-RPC requests get a plain 404, and
// requests for unknown services fall through to mux.
func Mount(mux ServeMux, server *connect.Server, options ...Option) {
	opts := defaultOptions()
	for _, opt := range options {
		opt.apply(&opts)
	}
	services := make(map[string]struct{})
	for spec := range server.Specs() {
		specOpts := opts.forSpec(spec)
		procedureHandler := newProcedureHandler(server, spec, specOpts)
		if spec.StreamType == connect.StreamTypeBidi {
			procedureHandler = requireHTTP2(procedureHandler)
		}
		procedureHandler = newWebSocketHandler(server, spec, specOpts, procedureHandler)
		mux.Handle(spec.Procedure, procedureHandler)
		// "/package.Service/Method" -> subtree pattern "/package.Service/".
		if idx := strings.LastIndexByte(spec.Procedure, '/'); idx > 0 {
			services[spec.Procedure[:idx+1]] = struct{}{}
		}
	}
	for service := range services {
		mux.Handle(service, newUnknownMethodHandler(server, &opts))
	}
}

// requireHTTP2 wraps next to answer HTTP/1.x requests with 505 HTTP Version
// Not Supported. Clients coded to expect full-duplex connections may hang if
// they've mistakenly negotiated HTTP/1.1, so the response also closes the
// underlying TCP connection to unblock them.
func requireHTTP2(next http.Handler) http.Handler {
	return http.HandlerFunc(func(responseWriter http.ResponseWriter, request *http.Request) {
		if request.ProtoMajor < 2 {
			responseWriter.Header().Set("Connection", "close")
			responseWriter.WriteHeader(http.StatusHTTPVersionNotSupported)
			return
		}
		next.ServeHTTP(responseWriter, request)
	})
}

// newUnknownMethodHandler routes RPC-shaped POST requests through
// [connect.Server.Call] and 404s everything else. Connect GET requests are
// not dispatched: an unknown method's idempotency is unknown.
func newUnknownMethodHandler(server *connect.Server, opts *options) http.Handler {
	classifier := &ErrorWriter{
		protobuf:                     newReadOnlyCodecs(opts.codecs).Protobuf(),
		requireConnectProtocolHeader: opts.requireConnectProtocolHeader,
	}
	return http.HandlerFunc(func(responseWriter http.ResponseWriter, request *http.Request) {
		if request.Method != http.MethodPost {
			http.NotFound(responseWriter, request)
			return
		}
		streamType := connect.StreamTypeBidi
		switch classifier.classifyRequest(request) {
		case unknownProtocol:
			http.NotFound(responseWriter, request)
			return
		case connectUnaryProtocol:
			// Connect unary framing differs; other protocols use one framing
			// for every stream shape.
			streamType = connect.StreamTypeUnary
		case connectStreamProtocol, grpcProtocol, grpcWebProtocol:
		}
		spec := connect.Spec{
			StreamType: streamType,
			Procedure:  request.URL.Path,
		}
		// Bidi stands in for every streaming type here, so HTTP/1.x
		// requests run in full-duplex mode to let a fallback interleave
		// receives and sends.
		if streamType == connect.StreamTypeBidi && request.ProtoMajor < 2 {
			_ = http.NewResponseController(responseWriter).EnableFullDuplex()
		}
		// Cold path: build the handler per request to reuse the
		// registered-procedure machinery.
		newProcedureHandler(server, spec, opts.forSpec(spec)).ServeHTTP(responseWriter, request)
	})
}

type transport struct {
	httpClient HTTPClient
	options    options

	baseURLPtr *url.URL
	baseURLErr error

	clientStates sync.Map // procedure string -> func() *clientState
}

// clientState is the per-call-invariant client state resolved from the options
// for a spec. A failed resolution is cached as err.
type clientState struct {
	opts          *options
	sendCodecName string
	client        protocolClient
	url           *url.URL
	websocket     *websocketClientConfig
	err           error
}

// NewClientStream implements [connect.Transport].
func (t *transport) NewClientStream(ctx context.Context, spec connect.Spec) (connect.ClientStream, error) {
	info, ok := connect.CallInfoForClientContext(ctx)
	if !ok {
		ctx, info = connect.NewClientContext(ctx)
	}
	clientInfo := &ClientInfo{}
	info.TransportInfo = clientInfo
	state := t.clientStateForSpec(spec)
	if state.err != nil {
		return nil, state.err // already converted by toRemoteError
	}
	if state.websocket != nil {
		return newWebSocketClientStream(ctx, spec, state.websocket, info, clientInfo), nil
	}
	opts, sendCodecName, protocolClient := state.opts, state.sendCodecName, state.client
	conn := protocolClient.NewConn(ctx, spec, make(http.Header, 8))
	info.Spec = spec
	info.PeerAddr = state.url.Host
	info.Protocol = opts.protocol
	info.Codec = sendCodecName
	info.RequestEncoding = encodingOrIdentity(opts.sendCompressor)
	conn.onRequestSend(func(request *http.Request) {
		clientInfo.request.Store(request)
	})
	conn.onResponseReceive(func(response *http.Response) {
		clientInfo.response.Store(response)
	})
	if spec.StreamType == connect.StreamTypeUnary {
		stream := &connectUnaryClientStream{conn: conn, info: info, protoClient: protocolClient, streamType: spec.StreamType}
		info.SetAwaitResponseHeader(stream.awaitResponseHeader)
		return stream, nil
	}
	stream := &connectStreamingClientStream{conn: conn, info: info, protoClient: protocolClient, streamType: spec.StreamType}
	info.SetAwaitResponseHeader(stream.awaitResponseHeader)
	return stream, nil
}

// clientStateForSpec returns the client state for spec. It resolves on first
// use and is keyed by procedure, because a procedure always has the same spec.
// The resolver is only allocated on a miss, so cached calls don't allocate.
func (t *transport) clientStateForSpec(spec connect.Spec) *clientState {
	resolve, ok := t.clientStates.Load(spec.Procedure)
	if !ok {
		resolve, _ = t.clientStates.LoadOrStore(spec.Procedure, sync.OnceValue(func() *clientState {
			state := t.newClientState(spec)
			state.err = toRemoteError(state.err)
			return state
		}))
	}
	return resolve.(func() *clientState)() //nolint:errcheck,forcetypeassert // map only stores func() *clientState
}

func (t *transport) newClientState(spec connect.Spec) *clientState {
	opts := t.options.forSpec(spec)
	if opts.sendCompressor != "" && opts.sendCompressor != connect.CompressionNameIdentity {
		if !slices.ContainsFunc(opts.compressors, func(c connect.Compressor) bool {
			return c.Name() == opts.sendCompressor
		}) {
			return &clientState{err: connect.Errorf(connect.CodeUnknown, "unknown compression %q", opts.sendCompressor)}
		}
	}
	sendCodecName := opts.getSendCodecName()
	if sendCodecName == "" {
		return &clientState{err: connect.Errorf(connect.CodeUnknown, "no codecs registered")}
	}
	codecIndex := slices.IndexFunc(opts.codecs, func(c connect.Codec) bool {
		return c.Name() == sendCodecName
	})
	if codecIndex < 0 {
		return &clientState{err: connect.Errorf(connect.CodeUnknown, "unknown codec %q", sendCodecName)}
	}
	if t.baseURLErr != nil {
		return &clientState{err: connect.Errorf(connect.CodeUnavailable, "invalid base URL: %v", t.baseURLErr)}
	}
	procedureURL := *t.baseURLPtr
	procedureURL.Path = joinURLPath(t.baseURLPtr.Path, spec.Procedure)
	if opts.websocket && (opts.protocol == "" || opts.protocol == connect.ProtocolNameConnect) && spec.StreamType&connect.StreamTypeClient != 0 {
		config := newWebSocketClientConfig(t.httpClient, procedureURL, opts.codecs[codecIndex], opts)
		return &clientState{websocket: config}
	}
	client, err := t.newProtocolClient(opts, &procedureURL)
	if err != nil {
		return &clientState{err: err}
	}
	return &clientState{opts: opts, sendCodecName: sendCodecName, client: client, url: &procedureURL}
}

// options holds the resolved options for a transport ([NewTransport]) or server
// ([Mount]). A single [Option] list builds it up; each entry point reads the
// fields relevant to it and ignores the rest.
type options struct {
	// Shared by clients and servers.
	codecs           []connect.Codec
	compressors      []connect.Compressor
	compressMinBytes int
	readMaxBytes     int
	sendMaxBytes     int

	// Client-only ([Mount] ignores these).
	protocol       string
	sendCodecName  string
	sendCompressor string
	getEnabled     bool
	getMaxURLBytes int
	getUseFallback bool

	// Server-only ([NewTransport] ignores these).
	requireConnectProtocolHeader bool
	websocket                    bool
	websocketAllowedHeaders      map[string]struct{} // lower-case names
	websocketAllowedOrigins      []string

	// conditional holds per-procedure option functions registered with
	// WithConditionalOptions. They are evaluated against each spec by forSpec.
	conditional []func(connect.Spec) []Option
}

// forSpec returns the options to apply for spec. When no conditional options are
// registered it returns the receiver unchanged; otherwise it clones the options
// and applies the options each conditional returns for spec.
func (o *options) forSpec(spec connect.Spec) *options {
	if len(o.conditional) == 0 {
		return o
	}
	clone := o.clone()
	for _, conditional := range o.conditional {
		for _, opt := range conditional(spec) {
			opt.apply(clone)
		}
	}
	return clone
}

// getSendCodecName returns the name of codec to use.
func (o *options) getSendCodecName() string {
	if o.sendCodecName != "" {
		return o.sendCodecName
	}
	if len(o.codecs) == 0 {
		return ""
	}
	return o.codecs[0].Name()
}

// clone returns a deep-enough copy of c that applying options to the copy does
// not mutate the receiver's maps and slices. The conditional list is dropped to
// avoid re-evaluating it.
func (o *options) clone() *options {
	opts := *o
	opts.codecs = slices.Clone(o.codecs)
	opts.compressors = slices.Clone(o.compressors)
	opts.conditional = nil
	return &opts
}

// joinURLPath joins a base path and a procedure path with exactly one
// '/' between them. Connect procedures always begin with '/'.
func joinURLPath(base, procedure string) string {
	switch {
	case base == "":
		return procedure
	case base[len(base)-1] == '/' && len(procedure) > 0 && procedure[0] == '/':
		return base + procedure[1:]
	default:
		return base + procedure
	}
}
