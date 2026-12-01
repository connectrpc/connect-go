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
	"errors"
	"io"
	"net/http"
	"net/url"
	"sync"

	"connectrpc.com/connect/v2"
)

// selectClientProtocol resolves a protocol name to the in-package protocol
// implementation used to build a client.
func selectClientProtocol(name string) (protocol, error) {
	switch name {
	case "", connect.ProtocolNameConnect:
		return &protocolConnect{}, nil
	case connect.ProtocolNameGRPC:
		return &protocolGRPC{web: false}, nil
	case connect.ProtocolNameGRPCWeb:
		return &protocolGRPC{web: true}, nil
	default:
		return nil, connect.Errorf(connect.CodeInternal, "unknown protocol %q", name)
	}
}

type clientStream struct {
	ctx            context.Context    //nolint:containedctx
	cancel         context.CancelFunc // cancels the request, not ctx
	httpClient     HTTPClient
	protocolClient protocolClient
	conn           clientConn
	info           *connect.CallInfo
	clientInfo     ClientInfo
	streamType     connect.StreamType
	url            url.URL
	request        *http.Request

	headerFlushed  bool
	headerReceived bool
	rxErr          error // returned by Receive once the stream has ended

	mu             sync.Mutex
	requestClaimed bool
	responseDone   bool
	responseReady  chan struct{}

	response    *http.Response
	responseErr error

	messageSent bool
	sendClosed  bool
	requestBody payloadCloser

	requestBodyWriter *io.PipeWriter
}

var _ connect.ClientStream = (*clientStream)(nil)

func (s *clientStream) SendHeaders() error {
	s.flushHeader()
	if !s.isDuplex() {
		return nil
	}
	s.startRequest()
	return wrapIfContextError(s.ctx.Err())
}

func (s *clientStream) Send(msg any) error {
	if !s.isDuplex() {
		if s.sendClosed {
			return io.EOF
		}
		if s.messageSent {
			return errors.New("connecthttp: unary stream sent more than once")
		}
		s.messageSent = true
	}
	s.flushHeader()
	err := wrapIfUncoded(s.conn.Send(msg))
	if err != nil && !s.isDuplex() {
		s.failSend(err)
	}
	return err
}

func (s *clientStream) CloseSend() error {
	s.flushHeader()
	if s.isDuplex() {
		return wrapIfUncoded(s.closeRequest())
	}
	s.sendClosed = true
	if s.claimRequest() {
		s.roundTrip()
		s.finishRequest()
	}
	return nil
}

func (s *clientStream) Receive(msg any) error {
	if s.rxErr != nil {
		return s.rxErr
	}
	if s.streamType&connect.StreamTypeServer != 0 {
		err := s.receive(msg)
		if err != nil {
			s.rxErr = err
			s.endReceive()
		}
		return err
	}
	s.rxErr = io.EOF
	err := s.receive(msg)
	if err == nil {
		if drainErr := s.conn.Receive(msg); drainErr == nil {
			err = connect.Errorf(connect.CodeUnimplemented, "unary stream has multiple messages")
		} else if !errors.Is(drainErr, io.EOF) {
			err = wrapIfUncoded(drainErr)
		}
	} else if errors.Is(err, io.EOF) {
		err = connect.Errorf(connect.CodeUnimplemented, "unary stream has zero messages")
	}
	if err != nil {
		s.rxErr = err
	}
	s.endReceive()
	return err
}

func (s *clientStream) Close() error {
	// Close the response first: it aborts the call, so closing the request
	// after it doesn't send a request that was never started.
	err := s.closeResponse()
	_ = s.closeRequest()
	return wrapIfUncoded(err)
}

// newProtocolClient builds a protocol client from the transport's resolved
// options, adapting the v2 codec/compressors to the in-package types.
func newProtocolClient(opts *options) (protocolClient, error) {
	proto, err := selectClientProtocol(opts.protocol)
	if err != nil {
		return nil, err
	}
	codecs := newReadOnlyCodecs(opts.codecs)
	return proto.NewClient(&protocolClientParams{
		CompressionName:  opts.sendCompressor,
		CompressionPools: newReadOnlyCompressionPools(opts.compressors),
		Codec:            codecs.Get(opts.getSendCodecName()),
		Protobuf:         codecs.Protobuf(),
		CompressMinBytes: opts.compressMinBytes,
		ReadMaxBytes:     opts.readMaxBytes,
		SendMaxBytes:     opts.sendMaxBytes,
		EnableGet:        opts.getEnabled,
		GetURLMaxBytes:   opts.getMaxURLBytes,
		GetUseFallback:   opts.getUseFallback,
	})
}

func (s *clientStream) init(
	ctx context.Context,
	httpClient HTTPClient,
	protocolClient protocolClient,
	targetURL *url.URL,
	spec connect.Spec,
) {
	s.ctx = ctx
	s.httpClient = httpClient
	s.protocolClient = protocolClient
	s.streamType = spec.StreamType
	// ensure we make a copy of the url before we pass along to the
	// Request. This ensures if a transport out of our control wants
	// to mutate the req.URL, we don't feel the effects of it.
	s.url = *targetURL
	// The request gets its own ctx so Close can abort it without
	// canceling the caller's ctx, which is still used to classify errors.
	requestCtx, cancel := context.WithCancel(ctx)
	s.cancel = cancel
	// This is mirroring what http.NewRequestContext did, but
	// using an already parsed url.URL object, rather than a string
	// and parsing it again. This is a bit funny with HTTP/1.1
	// explicitly, but this is logic copied over from
	// NewRequestContext and doesn't effect the actual version
	// being transmitted.
	s.request = (&http.Request{
		Method:     http.MethodPost,
		URL:        &s.url,
		Header:     make(http.Header, 8),
		Proto:      "HTTP/1.1",
		ProtoMajor: 1,
		ProtoMinor: 1,
		Body:       http.NoBody,
		GetBody:    getNoBody,
		Host:       s.url.Host,
	}).WithContext(requestCtx)
	// Client-streaming and bidi RPCs stream the request body through an
	// io.Pipe. Set it up here so requestBodyWriter is assigned once at
	// construction and safe to read concurrently from Send and CloseSend.
	if s.isDuplex() {
		pipeReader, pipeWriter := io.Pipe()
		s.requestBodyWriter = pipeWriter
		s.request.Body = pipeReader
		s.request.GetBody = nil // GetBody is not supported for client streaming.
		s.request.ContentLength = -1
	}
	s.conn = protocolClient.NewConn(s, spec)
}

func (s *clientStream) isDuplex() bool {
	return s.streamType&connect.StreamTypeClient != 0
}

// flushHeader merges request metadata, then writes protocol headers.
func (s *clientStream) flushHeader() {
	if s.headerFlushed {
		return
	}
	s.headerFlushed = true
	toHTTPHeader(s.request.Header, s.info.RequestHeader())
	s.protocolClient.WriteRequestHeader(s.streamType, s.request.Header)
}

func (s *clientStream) receive(msg any) error {
	response, err := s.awaitResponse() //nolint:bodyclose
	if response != nil && !s.headerReceived {
		s.headerReceived = true
		fromHTTPHeader(s.info.ResponseHeader(), s.conn.ResponseHeader())
	}
	if err != nil {
		return err
	}
	return wrapIfUncoded(s.conn.Receive(msg))
}

func (s *clientStream) endReceive() {
	if s.headerReceived {
		fromHTTPHeader(s.info.ResponseTrailer(), s.conn.ResponseTrailer())
	}
	_ = s.closeResponse()
}

func (s *clientStream) sendDuplex(data []byte) error {
	s.startRequest()
	if err := s.ctx.Err(); err != nil {
		return wrapIfContextError(err)
	}
	if len(data) == 0 {
		// A nil Send is used to send request headers. Avoid writing a
		// zero-length payload, which blocks on the pipe until it's read.
		return nil
	}
	// It's safe to write to this side of the pipe while net/http concurrently
	// reads from the other side.
	_, err := s.requestBodyWriter.Write(data)
	if err != nil && errors.Is(err, io.ErrClosedPipe) {
		// Signal that the stream is closed with the more-typical io.EOF instead of
		// io.ErrClosedPipe. This makes it easier for protocol-specific wrappers to
		// match grpc-go's behavior.
		err = io.EOF
	}
	return err
}

func (s *clientStream) sendUnary(data []byte) error {
	// Unary messages are sent as a single HTTP request. We don't need to use a
	// pipe for the request body and we don't need to send headers separately.
	if !s.claimRequest() {
		return errors.New("request already sent")
	}
	if len(data) > 0 {
		// Build the request body from the payload.
		payloadBody := &s.requestBody
		payloadBody.data = data
		s.request.Body = payloadBody
		s.request.ContentLength = int64(len(data))
		s.request.GetBody = func() (io.ReadCloser, error) {
			payloadBody.Rewind()
			return payloadBody, nil
		}
		// Release the payload ensuring that after Send returns the
		// payload is safe to be reused. See [http.RoundTripper] for
		// more details.
		defer payloadBody.Release()
	}
	s.roundTrip()
	s.finishRequest()
	if s.responseErr != nil {
		// Check on response errors for context errors. Other errors are
		// handled on read.
		if err := s.ctx.Err(); err != nil {
			return wrapIfContextError(err)
		}
	}
	return nil
}

func (s *clientStream) startRequest() {
	if s.claimRequest() {
		go s.makeRequest() // concurrent request
	}
}

func (s *clientStream) failSend(err error) {
	if s.claimRequest() {
		s.responseErr = err
		s.finishRequest()
	}
}

func (s *clientStream) claimRequest() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	claimed := !s.requestClaimed
	s.requestClaimed = true
	return claimed
}

func (s *clientStream) finishRequest() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.responseDone = true
	if s.responseReady != nil {
		close(s.responseReady)
	}
}

// awaitResponse blocks until the response is ready or the context is
// cancelled. It returns a nil response when none was received,
// either because the request failed or the context was cancelled before the
// response arrived.
//
// The response and the error may both be non-nil. An error response (one with a
// non-success status or that fails validation) still carries a body to close
// and headers to forward, so it is returned alongside its error.
func (s *clientStream) awaitResponse() (*http.Response, error) {
	s.mu.Lock()
	done, ready := s.responseDone, s.responseReady
	if !done && ready == nil {
		ready = make(chan struct{})
		s.responseReady = ready
	}
	s.mu.Unlock()
	if !done {
		select {
		case <-ready:
		case <-s.ctx.Done():
			return nil, wrapIfContextError(s.ctx.Err())
		}
	}
	return s.response, s.responseErr
}

// closeRequest closes the request body. Callers *must* call closeRequest
// before Read when using HTTP/1.x.
func (s *clientStream) closeRequest() error {
	if !s.isDuplex() {
		return nil
	}
	// Even if Send was never called, we need to make an HTTP request. This
	// ensures that we've sent any headers to the server and that we have an HTTP
	// response to read from.
	s.startRequest()
	// The user calls CloseSend to indicate that they're done sending data. It's
	// safe to close the write side of the pipe while net/http is reading from
	// it.
	//
	// Because connect also supports some RPC types over HTTP/1.1, we need to be
	// careful how we expose this method to users. HTTP/1.1 doesn't support
	// bidirectional streaming - the write side of the stream (aka request body)
	// must be closed before we start reading the response or we'll just block
	// forever. To make sure users don't have to worry about this, the generated
	// code for unary, client streaming, and server streaming RPCs must call
	// CloseSend automatically rather than requiring the user to do it.
	return s.requestBodyWriter.Close()
}

func (s *clientStream) Read(data []byte) (int, error) {
	// Before we read, check if the context has been canceled.
	if err := s.ctx.Err(); err != nil {
		return 0, wrapIfContextError(err)
	}
	bytesRead, err := s.response.Body.Read(data)
	if err != nil && !errors.Is(err, io.EOF) {
		err = wrapIfContextDone(s.ctx, err)
		err = wrapIfRSTError(s.ctx, err)
		err = wrapIfClientTransportError(err)
	}
	return bytesRead, err
}

// closeResponse closes the response body. It cancels the request first, so it
// doesn't wait for response headers the server hasn't sent, and a pending
// Receive returns. A request that hasn't been sent is never sent.
func (s *clientStream) closeResponse() error {
	s.cancel()
	if s.claimRequest() {
		s.responseErr = wrapIfContextError(context.Canceled)
		s.finishRequest()
		return nil
	}
	// Ignore the error: an error response still has a body that must be closed.
	response, _ := s.awaitResponse()
	if response == nil {
		return nil // No response, so nothing to close.
	}
	err := response.Body.Close()
	err = wrapIfContextDone(s.ctx, err)
	err = wrapIfRSTError(s.ctx, err)
	return wrapIfClientTransportError(err)
}

func (s *clientStream) makeRequest() {
	// This runs concurrently with Send and CloseSend. Receive and Close wait
	// on finishRequest, so we can't race with them.
	s.roundTrip()
	if s.responseErr != nil {
		// On error, we close the request body using the Write side of the pipe.
		// This ensures HTTP2 streams receive an io.EOF from the Read side of the
		// pipe. Write's check for io.ErrClosedPipe and will convert this to io.EOF.
		_ = s.requestBodyWriter.Close()
	}
	s.finishRequest()
}

func (s *clientStream) roundTrip() {
	// Promote the header Host to the request object.
	if host := getHeaderCanonical(s.request.Header, headerHost); len(host) > 0 {
		s.request.Host = host
	}
	s.clientInfo.request.Store(s.request)
	// Once we send a message to the server, they send a message back and
	// establish the receive side of the stream.
	response, err := s.httpClient.Do(s.request) //nolint:bodyclose
	if err != nil {
		if errors.Is(err, io.EOF) {
			// We use io.EOF as a sentinel in many places and don't want this
			// transport error to be confused for those other situations.
			err = io.ErrUnexpectedEOF
		}
		err = wrapIfContextError(err)
		err = wrapIfLikelyH2CNotConfiguredError(s.request, err)
		err = wrapIfLikelyWithGRPCNotUsedError(err)
		err = wrapIfRSTError(s.ctx, err)
		if _, ok := asError(err); !ok {
			err = connect.Errorf(connect.CodeUnavailable, "%s", err).WithCause(err)
		}
		s.responseErr = err
		return
	}
	// We've got a response. We can now read from the response body.
	// Closing the response body is delegated to closeResponse even on error.
	s.response = response
	s.clientInfo.response.Store(response)
	if err := s.conn.validateResponse(response); err != nil {
		s.responseErr = err
		return
	}
	if s.streamType == connect.StreamTypeBidi && response.ProtoMajor < 2 {
		// If we somehow dialed an HTTP/1.x server, fail with an explicit message
		// rather than returning a more cryptic error later on.
		s.responseErr = connect.Errorf(
			connect.CodeUnimplemented,
			"response from %v is HTTP/%d.%d: bidi streams require at least HTTP/2",
			s.request.URL,
			response.ProtoMajor,
			response.ProtoMinor,
		)
	}
}

type clientSender struct {
	stream *clientStream
}

var _ messageSender = clientSender{}

func (c clientSender) Send(data []byte) error {
	if c.stream.isDuplex() {
		return c.stream.sendDuplex(data)
	}
	return c.stream.sendUnary(data)
}

// getNoBody is a GetBody function for http.NoBody.
func getNoBody() (io.ReadCloser, error) {
	return http.NoBody, nil
}

// payloadCloser is an [io.ReadCloser] over a message. It's used to implement
// the request body for unary calls. To safely reuse the message's buffer, call
// Release once the response is received.
type payloadCloser struct {
	mu     sync.Mutex
	data   []byte
	offset int
}

// Read implements [io.Reader].
func (p *payloadCloser) Read(dst []byte) (int, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.offset >= len(p.data) {
		return 0, io.EOF
	}
	n := copy(dst, p.data[p.offset:])
	p.offset += n
	return n, nil
}

// WriteTo implements [io.WriterTo].
func (p *payloadCloser) WriteTo(dst io.Writer) (int64, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	n, err := dst.Write(p.data[p.offset:])
	p.offset += n
	return int64(n), err
}

// Close implements [io.Closer].
func (p *payloadCloser) Close() error {
	return nil
}

// Rewind rewinds the payload to the beginning. It must not be called after
// Release, which is only called once the request is no longer retried.
func (p *payloadCloser) Rewind() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.offset = 0
}

// Release detaches the payload so the caller's buffer is safe to reuse. The
// transport may still be sending it if the server responded early, so unread
// bytes are copied rather than dropped.
func (p *payloadCloser) Release() {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.offset < len(p.data) {
		p.data = bytes.Clone(p.data[p.offset:])
	} else {
		p.data = nil
	}
	p.offset = 0
}
