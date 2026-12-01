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
	"os"
	"syscall"
	"testing"

	"connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/internal/assert"
)

func TestWriteSenderClientDisconnected(t *testing.T) {
	t.Parallel()
	for _, writeErr := range []error{
		os.NewSyscallError("write", syscall.EPIPE),
		os.NewSyscallError("write", syscall.ECONNRESET),
		errors.New(clientDisconnectedMessage),
		errors.New(streamClosedMessage),
	} {
		t.Run(writeErr.Error(), func(t *testing.T) {
			t.Parallel()
			sender := writeSender{writer: errWriter{writeErr}}
			err := sender.Send([]byte("payload"))
			assert.Equal(t, connect.CodeOf(err), connect.CodeCanceled)
			assert.ErrorIs(t, err, writeErr)
		})
	}
	t.Run("other", func(t *testing.T) {
		t.Parallel()
		writeErr := errors.New("other")
		sender := writeSender{writer: errWriter{writeErr}}
		err := sender.Send([]byte("payload"))
		_, ok := asError(err)
		assert.False(t, ok)
		assert.ErrorIs(t, err, writeErr)
	})
}

type errWriter struct {
	err error
}

func (w errWriter) Write([]byte) (int, error) {
	return 0, w.err
}
