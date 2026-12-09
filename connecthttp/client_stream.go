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
	"errors"
	"io"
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

// connectUnaryClientStream adapts a unary [streamingClientConn] to [connect.ClientStream].
type connectUnaryClientStream struct {
	conn        streamingClientConn
	info        *connect.CallInfo
	protoClient protocolClient
	streamType  connect.StreamType

	headerFlushed bool
	sentOnce      bool
	sendClosed    bool
	rxEnd         bool
}

// flushHeader merges request metadata, then writes protocol headers.
func (s *connectUnaryClientStream) flushHeader() {
	if s.headerFlushed {
		return
	}
	s.headerFlushed = true
	header := s.conn.RequestHeader()
	if s.info != nil {
		toHTTPHeader(header, s.info.RequestHeader())
	}
	s.protoClient.WriteRequestHeader(s.streamType, header)
}

func (s *connectUnaryClientStream) SendHeaders() error {
	s.flushHeader()
	return nil
}

func (s *connectUnaryClientStream) Send(msg any) error {
	if s.sendClosed {
		return io.EOF
	}
	if s.sentOnce {
		return toRemoteError(errors.New("connecthttp: unary stream sent more than once"))
	}
	s.sentOnce = true
	s.flushHeader()
	return toRemoteError(s.conn.Send(msg))
}

func (s *connectUnaryClientStream) CloseSend() error {
	s.sendClosed = true
	s.flushHeader()
	return toRemoteError(s.conn.CloseRequest())
}

// ReceiveHeaders waits for the response headers without reading the response
// message. See [connect.ClientStream] for this optional method's contract.
func (s *connectUnaryClientStream) ReceiveHeaders() error {
	if err := s.conn.awaitResponseHeader(); err != nil {
		return err
	}
	if s.info != nil {
		fromHTTPHeader(s.info.ResponseHeader(), s.conn.ResponseHeader())
	}
	return nil
}

func (s *connectUnaryClientStream) Receive(dst any) error {
	if s.rxEnd {
		return io.EOF
	}
	s.rxEnd = true
	return receiveUnaryResponse(s.conn, dst, s.info)
}

// receiveUnaryResponse reads the single response message, mapping a cardinality
// violation to CodeUnimplemented, then syncs trailers and closes the response.
func receiveUnaryResponse(conn streamingClientConn, dst any, info *connect.CallInfo) error {
	err := toRemoteError(conn.Receive(dst))
	if err == nil {
		if drainErr := toRemoteError(conn.Receive(dst)); drainErr == nil {
			err = connect.Errorf(connect.CodeUnimplemented, "unary stream has multiple messages")
		} else if !errors.Is(drainErr, io.EOF) {
			err = drainErr
		}
	} else if errors.Is(err, io.EOF) {
		err = connect.Errorf(connect.CodeUnimplemented, "unary stream has zero messages")
	}
	if info != nil {
		fromHTTPHeader(info.ResponseHeader(), conn.ResponseHeader())
		fromHTTPHeader(info.ResponseTrailer(), conn.ResponseTrailer())
	}
	_ = conn.CloseResponse()
	return toRemoteError(err)
}

func (s *connectUnaryClientStream) Close() error {
	err := s.conn.CloseResponse()
	_ = s.conn.CloseRequest()
	return toRemoteError(err)
}

// connectStreamingClientStream adapts a streaming [streamingClientConn] to [connect.ClientStream].
type connectStreamingClientStream struct {
	conn        streamingClientConn
	info        *connect.CallInfo
	protoClient protocolClient
	streamType  connect.StreamType

	headerOnce     sync.Once
	syncedHeader   bool
	receiveStarted bool
	rxErr          error // returned by Receive once the stream has ended
}

// flushHeader merges request metadata, then writes protocol headers.
func (s *connectStreamingClientStream) flushHeader() {
	s.headerOnce.Do(func() {
		header := s.conn.RequestHeader()
		if s.info != nil {
			toHTTPHeader(header, s.info.RequestHeader())
		}
		s.protoClient.WriteRequestHeader(s.streamType, header)
	})
}

// SendHeaders opens the stream without sending a message.
func (s *connectStreamingClientStream) SendHeaders() error {
	s.flushHeader()
	if s.streamType&connect.StreamTypeClient == 0 {
		return nil
	}
	return toRemoteError(s.conn.Send(nil))
}

func (s *connectStreamingClientStream) Send(msg any) error {
	s.flushHeader()
	return toRemoteError(s.conn.Send(msg))
}

func (s *connectStreamingClientStream) CloseSend() error {
	s.flushHeader()
	return toRemoteError(s.conn.CloseRequest())
}

// ReceiveHeaders waits for the response headers without reading a response
// message. See [connect.ClientStream] for this optional method's contract.
func (s *connectStreamingClientStream) ReceiveHeaders() error {
	if err := s.startRequest(); err != nil {
		return io.EOF // Receive reports the error that ended the call.
	}
	if err := s.conn.awaitResponseHeader(); err != nil {
		return err
	}
	if !s.syncedHeader && s.info != nil {
		fromHTTPHeader(s.info.ResponseHeader(), s.conn.ResponseHeader())
		s.syncedHeader = true
	}
	return nil
}

func (s *connectStreamingClientStream) Receive(dst any) error {
	if s.rxErr != nil {
		return s.rxErr
	}
	err := s.startRequest()
	if err == nil && s.streamType == connect.StreamTypeClient {
		s.rxErr = io.EOF
		err = receiveUnaryResponse(s.conn, dst, s.info)
		if err != nil {
			s.rxErr = err
		}
		return err
	}
	if err == nil {
		err = toRemoteError(s.conn.Receive(dst))
	}
	if !s.syncedHeader && s.info != nil {
		fromHTTPHeader(s.info.ResponseHeader(), s.conn.ResponseHeader())
		s.syncedHeader = true
	}
	if err != nil {
		// Stream ended or failed: trailers are now available.
		if s.info != nil {
			fromHTTPHeader(s.info.ResponseTrailer(), s.conn.ResponseTrailer())
		}
		_ = s.conn.CloseResponse()
		s.rxErr = err
	}
	return err
}

// startRequest starts the request on the first Receive if no Send has.
func (s *connectStreamingClientStream) startRequest() error {
	if s.receiveStarted {
		return nil
	}
	s.receiveStarted = true
	return s.SendHeaders()
}

func (s *connectStreamingClientStream) Close() error {
	// Close the response first: it aborts the call, so closing the request
	// after it doesn't send a request that was never started.
	err := s.conn.CloseResponse()
	_ = s.conn.CloseRequest()
	return toRemoteError(err)
}

func (t *transport) newProtocolClient(opts *options, procedureURL *url.URL) (protocolClient, error) {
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
		HTTPClient:       t.httpClient,
		URL:              procedureURL,
		ReadMaxBytes:     opts.readMaxBytes,
		SendMaxBytes:     opts.sendMaxBytes,
		EnableGet:        opts.getEnabled,
		GetURLMaxBytes:   opts.getMaxURLBytes,
		GetUseFallback:   opts.getUseFallback,
	})
}
