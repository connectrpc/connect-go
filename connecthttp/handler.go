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
	"context"
	"errors"
	"maps"
	"net/http"
	"net/url"
	"slices"
	"strings"

	"connectrpc.com/connect/v2"
)

// A handler is the server-side implementation of a single RPC defined by a
// service schema.
//
// By default, handlers support the Connect, gRPC, and gRPC-Web protocols with
// the binary Protobuf and JSON codecs. They support gzip compression using the
// standard library's [compress/gzip].
type handler struct {
	server                       *connect.Server
	spec                         connect.Spec
	codecs                       readOnlyCodecs
	compressionPools             readOnlyCompressionPools
	compressMinBytes             int
	readMaxBytes                 int
	sendMaxBytes                 int
	requireConnectProtocolHeader bool
	protocols                    map[string]protocolType // POST Content-Type to protocol
	allowGet                     bool                    // Connect unary GET
	allowMethod                  string                  // Allow header
	acceptPost                   string                  // Accept-Post header
}

// newProcedureHandler returns an [http.Handler] for a single procedure that
// negotiates the wire protocol and dispatches through [connect.Server.Call].
func newProcedureHandler(server *connect.Server, spec connect.Spec, opts *options) http.Handler {
	opts = opts.forSpec(spec)
	codecs := newReadOnlyCodecs(opts.codecs)
	connectProtocol, connectPrefix := connectStreamProtocol, connectStreamingContentTypePrefix
	if spec.StreamType == connect.StreamTypeUnary {
		connectProtocol, connectPrefix = connectUnaryProtocol, connectUnaryContentTypePrefix
	}
	protocols := make(map[string]protocolType)
	for _, name := range codecs.Names() {
		addContentTypes(protocols, connectProtocol, connectPrefix, name)
		addContentTypes(protocols, grpcProtocol, grpcContentTypePrefix, name)
		addContentTypes(protocols, grpcWebProtocol, grpcWebContentTypePrefix, name)
	}
	if codecs.Get(connect.CodecNameProto) != nil {
		// The bare gRPC content types imply Protobuf.
		protocols[grpcContentTypeDefault] = grpcProtocol
		protocols[grpcWebContentTypeDefault] = grpcWebProtocol
	}
	allowGet := spec.StreamType == connect.StreamTypeUnary && spec.IdempotencyLevel == connect.IdempotencyNoSideEffects
	allowMethod := http.MethodPost
	if allowGet {
		allowMethod = http.MethodGet + ", " + http.MethodPost
	}
	compressionPools := newReadOnlyCompressionPools(opts.compressors)
	return &handler{
		server:                       server,
		spec:                         spec,
		codecs:                       codecs,
		compressionPools:             compressionPools,
		compressMinBytes:             opts.compressMinBytes,
		readMaxBytes:                 opts.readMaxBytes,
		sendMaxBytes:                 opts.sendMaxBytes,
		requireConnectProtocolHeader: opts.requireConnectProtocolHeader,
		protocols:                    protocols,
		allowGet:                     allowGet,
		allowMethod:                  allowMethod,
		acceptPost:                   strings.Join(slices.Sorted(maps.Keys(protocols)), ", "),
	}
}

// ServeHTTP implements [http.Handler].
func (h *handler) ServeHTTP(responseWriter http.ResponseWriter, request *http.Request) {
	// We don't need to defer a function to close the request body: the stream
	// we construct later on already does that, and we only return early when
	// dealing with misbehaving clients. In those cases, it's okay if we can't
	// re-use the connection.
	contentType := canonicalizeContentType(getHeaderCanonical(request.Header, headerContentType))

	// Find the RPC protocol in use.
	var protocol protocolType
	var query url.Values
	switch {
	case request.Method == http.MethodPost:
		protocol = h.protocols[contentType]
	case request.Method == http.MethodGet && h.allowGet:
		// Connect GET requests name the codec in the query.
		query = request.URL.Query()
		codecName := query.Get(connectUnaryEncodingQueryParameter)
		if h.protocols[connectUnaryContentTypePrefix+codecName] == connectUnaryProtocol {
			protocol = connectUnaryProtocol
		}
	default:
		responseWriter.Header().Set("Allow", h.allowMethod)
		responseWriter.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	if protocol == unknownProtocol {
		responseWriter.Header().Set("Accept-Post", h.acceptPost)
		responseWriter.WriteHeader(http.StatusUnsupportedMediaType)
		return
	}

	if request.Method == http.MethodGet {
		// A body must not be present.
		hasBody := request.ContentLength > 0
		if request.ContentLength < 0 {
			// No content-length header.
			// Test if body is empty by trying to read a single byte.
			var b [1]byte
			n, _ := request.Body.Read(b[:])
			hasBody = n > 0
		}
		if hasBody {
			responseWriter.WriteHeader(http.StatusUnsupportedMediaType)
			return
		}
		_ = request.Body.Close()
	}

	// Establish a stream and serve the RPC.
	if values := request.Header[headerContentType]; len(values) != 1 || values[0] != contentType {
		setHeaderCanonical(request.Header, headerContentType, contentType)
	}
	setHeaderCanonical(request.Header, headerHost, request.Host)
	isGRPC := protocol == grpcProtocol || protocol == grpcWebProtocol
	setTimeout := connectSetTimeout
	if isGRPC {
		setTimeout = grpcSetTimeout
	}
	ctx, cancel, timeoutErr := setTimeout(request) //nolint: contextcheck
	if timeoutErr != nil {
		ctx = request.Context()
	}
	if cancel != nil {
		defer cancel()
	}
	unary := h.spec.StreamType == connect.StreamTypeUnary
	stream := &serverStream{
		request:        request,
		responseWriter: responseWriter,
		serverInfo:     ServerInfo{request: request},
		sender:         writeSender{writer: responseWriter},
		unary:          unary,
		singleRequest:  unary || h.spec.StreamType == connect.StreamTypeServer,
	}
	info := &stream.info
	info.TransportInfo = &stream.serverInfo
	var failed *connect.Error
	if isGRPC {
		stream.conn, failed = newGRPCHandlerConn(ctx, h, stream, protocol == grpcWebProtocol)
	} else {
		stream.conn, failed = newConnectHandlerConn(ctx, h, stream, query)
	}
	switch {
	case failed != nil:
		// Negotiation failed, usually because the client used an unknown
		// compression algorithm.
		stream.close(ctx, failed)
	case timeoutErr != nil:
		stream.close(ctx, timeoutErr)
	case errors.Is(ctx.Err(), context.DeadlineExceeded):
		// A zero timeout expires before the RPC starts. Report it here, since
		// the implementation may never check its context.
		stream.close(ctx, wrapIfContextError(ctx.Err()))
	default:
		info.Spec = h.spec
		info.PeerAddr = request.RemoteAddr
		fromHTTPHeader(info.RequestHeader(), request.Header)
		stream.close(ctx, h.server.Call(ctx, h.spec.Procedure, info, stream))
	}
}
