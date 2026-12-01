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
	"net/http"

	"connectrpc.com/connect/v2"
)

// serverStream implements [connect.ServerStream] for one HTTP request. It
// copies the response headers from [connect.CallInfo] before the first write,
// owns the trailing io.EOF for single-request receives, and leaves framing to
// its [handlerConn]. It holds the call's metadata and the marshalers' sender
// by value to save allocations.
type serverStream struct {
	conn           handlerConn
	request        *http.Request
	responseWriter http.ResponseWriter
	info           connect.CallInfo
	serverInfo     ServerInfo
	sender         writeSender
	unary          bool
	singleRequest  bool

	headerFlushed bool
	rxEnd         bool
}

func (s *serverStream) Receive(dst any) error {
	if !s.singleRequest {
		return s.receive(dst)
	}
	if s.rxEnd {
		return io.EOF
	}
	s.rxEnd = true
	if err := s.receive(dst); err != nil {
		if errors.Is(err, io.EOF) {
			return connect.Errorf(connect.CodeUnimplemented, "unary request has zero messages")
		}
		return err
	}
	// Drain the conn directly. Its clean end may be a bare io.EOF, which
	// needs no wrapping.
	if err := s.conn.Receive(dst); err == nil {
		return connect.Errorf(connect.CodeUnimplemented, "unary request has multiple messages")
	} else if !errors.Is(err, io.EOF) {
		return wrapIfUncoded(err)
	}
	return nil
}

func (s *serverStream) SendHeaders() error {
	// Unary responses defer headers to Send or handler return. The Connect
	// unary protocol encodes errors in the HTTP status, so flushing now would
	// commit a 200 and hide a later handler error.
	if s.unary || s.headerFlushed {
		return nil
	}
	s.flushHeader()
	return wrapIfUncoded(s.conn.Send(s, nil))
}

func (s *serverStream) Send(msg any) error {
	s.flushHeader()
	return wrapIfUncoded(s.conn.Send(s, msg))
}

// close ends the response with the handler's err, scrubbed for the wire, and
// closes the request body.
func (s *serverStream) close(err error) {
	s.flushHeader()
	s.conn.Close(s, scrubHandlerError(err))
	// We don't want to copy unread portions of the body to /dev/null here: if
	// the client hasn't closed the request body, we'll block until the server
	// timeout kicks in. This could happen because the client is malicious, but
	// a well-intentioned client may just not expect the server to be returning
	// an error for a streaming RPC. Better to accept that we can't always reuse
	// TCP connections.
	_ = s.request.Body.Close()
}

func (s *serverStream) flushHeader() {
	if s.headerFlushed {
		return
	}
	s.headerFlushed = true
	toHTTPHeader(s.responseWriter.Header(), s.info.ResponseHeader())
}

func (s *serverStream) receive(dst any) error {
	return wrapIfUncoded(s.conn.Receive(dst))
}

// handlerConn is a protocol's framing for a [serverStream]. It reads
// messages and writes messages, errors, and trailers.
type handlerConn interface {
	// Receive reads the next request message. When the client has finished
	// sending, it returns [io.EOF] or an error wrapping it.
	Receive(dst any) error
	// Send writes msg, or flushes the response headers if msg is nil.
	Send(stream *serverStream, msg any) error
	// Close ends the response with err, which is already scrubbed, and the
	// stream's trailers.
	Close(stream *serverStream, err error)
}
