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
	"io"
	"net/http"

	"connectrpc.com/connect/v2"
)

// messageSender sends a message. Empty data sends nothing, other than any
// headers not yet sent. Send doesn't retain data after it returns. The
// interface is implemented by clientSender and writeSender.
type messageSender interface {
	Send(data []byte) error
}

// writeSender is a sender that writes to an [io.Writer]. Useful for wrapping
// [http.ResponseWriter].
type writeSender struct {
	writer io.Writer
}

var _ messageSender = writeSender{}

func (w writeSender) Send(data []byte) error {
	if len(data) == 0 {
		return nil
	}
	_, err := w.writer.Write(data)
	// The request context is cancelled from a different goroutine than the one
	// failing the write, so a write can fail while ctx.Err() is still nil.
	if err != nil && isClientDisconnected(err) {
		err = connect.NewError(connect.CodeCanceled, err.Error()).WithCause(err)
	}
	return err
}

type serverRequestBody struct {
	request *http.Request
}

func (b serverRequestBody) Read(data []byte) (int, error) {
	bytesRead, err := b.request.Body.Read(data)
	if err != nil && isClientDisconnected(err) {
		err = connect.NewError(connect.CodeCanceled, err.Error()).WithCause(err)
	}
	return bytesRead, err
}

func (b serverRequestBody) Close() error {
	return b.request.Body.Close()
}
