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
	"fmt"
	"os"
	"strings"
	"syscall"
	"testing"
	"time"

	"connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connectproto"
	"connectrpc.com/connect/v2/internal/assert"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/durationpb"
	"google.golang.org/protobuf/types/known/emptypb"
)

func TestErrorNilUnderlying(t *testing.T) {
	t.Parallel()
	err := connect.NewError(connect.CodeUnknown, "")
	assert.NotNil(t, err)
	assert.Equal(t, err.Error(), connect.CodeUnknown.String())
	assert.Equal(t, err.Code(), connect.CodeUnknown)
	assert.Zero(t, err.Details())
	detail, detailErr := connectproto.NewErrorDetail(&emptypb.Empty{})
	assert.Nil(t, detailErr)
	err = err.WithDetail(detail)
	assert.Equal(t, len(err.Details()), 1)
	anyDetail := connectproto.ErrorDetailToAny(err.Details()[0])
	assert.Equal(t, anyDetail.GetTypeUrl(), "type.googleapis.com/google.protobuf.Empty")
}

func TestErrorFormatting(t *testing.T) {
	t.Parallel()
	assert.Equal(
		t,
		connect.NewError(connect.CodeUnavailable, "").Error(),
		connect.CodeUnavailable.String(),
	)
	got := connect.NewError(connect.CodeUnavailable, "Foo").Error()
	assert.True(t, strings.Contains(got, connect.CodeUnavailable.String()))
	assert.True(t, strings.Contains(got, "Foo"))
}

func TestErrorCode(t *testing.T) {
	t.Parallel()
	err := fmt.Errorf(
		"another: %w",
		connect.NewError(connect.CodeUnavailable, "foo"),
	)
	connectErr, ok := asError(err)
	assert.True(t, ok)
	assert.Equal(t, connectErr.Code(), connect.CodeUnavailable)
}

func TestCodeOf(t *testing.T) {
	t.Parallel()
	assert.Equal(
		t,
		connect.CodeOf(connect.NewError(connect.CodeUnavailable, "foo")),
		connect.CodeUnavailable,
	)
	assert.Equal(t, connect.CodeOf(errors.New("foo")), connect.CodeUnknown)
	assert.Equal(t, connect.CodeOf(nil), connect.CodeUnknown)
	var nilErr *connect.Error
	assert.Equal(t, connect.CodeOf(nilErr), connect.CodeUnknown)
	assert.Equal(t, connect.CodeOf(fmt.Errorf("wrapped: %w", nilErr)), connect.CodeUnknown)
}

func TestWrapIfClientTransportError(t *testing.T) {
	t.Parallel()
	assert.Nil(t, wrapIfClientTransportError(nil))
	tests := []struct {
		name          string
		err           error
		wantCode      connect.Code
		wantUnchanged bool
	}{
		{
			name:          "generic",
			err:           errors.New("boom"),
			wantCode:      connect.CodeUnknown,
			wantUnchanged: true,
		},
		{
			name:          "non-reset syscall",
			err:           fmt.Errorf("read: %w", syscall.ECONNREFUSED),
			wantCode:      connect.CodeUnknown,
			wantUnchanged: true,
		},
		{
			name:          "already coded",
			err:           connect.NewError(connect.CodeCanceled, "canceled"),
			wantCode:      connect.CodeCanceled,
			wantUnchanged: true,
		},
		{
			name:     "EPIPE",
			err:      fmt.Errorf("read: %w", syscall.EPIPE),
			wantCode: connect.CodeUnavailable,
		},
		{
			name:     "ECONNRESET",
			err:      fmt.Errorf("read: %w", syscall.ECONNRESET),
			wantCode: connect.CodeUnavailable,
		},
		{
			name:     "WSAECONNRESET",
			err:      fmt.Errorf("wsarecv: %w", errWSAConnReset),
			wantCode: connect.CodeUnavailable,
		},
		{
			name:     "WSAECONNABORTED",
			err:      fmt.Errorf("wsarecv: %w", errWSAConnAborted),
			wantCode: connect.CodeUnavailable,
		},
		{
			name:     "client disconnected",
			err:      errors.New(clientDisconnectedMessage),
			wantCode: connect.CodeUnavailable,
		},
		{
			name:     "stream closed",
			err:      errors.New(streamClosedMessage),
			wantCode: connect.CodeUnavailable,
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			got := wrapIfClientTransportError(test.err)
			assert.Equal(t, connect.CodeOf(got), test.wantCode)
			if test.wantUnchanged {
				// The mapping must return non-reset and already-coded errors unchanged.
				assert.True(t, got == test.err) //nolint:err113,errorlint
				return
			}
			assert.True(t, errors.Is(got, test.err))
		})
	}
}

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
			_, err := sender.Write([]byte("payload"))
			assert.Equal(t, connect.CodeOf(err), connect.CodeCanceled)
			assert.ErrorIs(t, err, writeErr)
		})
	}
	t.Run("other", func(t *testing.T) {
		t.Parallel()
		writeErr := errors.New("other")
		sender := writeSender{writer: errWriter{writeErr}}
		_, err := sender.Write([]byte("payload"))
		_, ok := asError(err)
		assert.False(t, ok)
		assert.ErrorIs(t, err, writeErr)
	})
}

func TestErrorTypedNil(t *testing.T) {
	t.Parallel()
	// The library never boxes (*connect.Error)(nil) as an error, but users
	// may. asError must not report it as a Connect error.
	var nilErr *connect.Error
	_, ok := asError(nilErr)
	assert.False(t, ok)
	_, ok = asError(fmt.Errorf("wrapped: %w", nilErr))
	assert.False(t, ok)
}

func TestErrorDetails(t *testing.T) {
	t.Parallel()
	second := durationpb.New(time.Second)
	detail, err := connectproto.NewErrorDetail(second)
	assert.Nil(t, err)
	connectErr := connect.NewError(connect.CodeUnknown, "error with details")
	assert.Zero(t, connectErr.Details())
	connectErr = connectErr.WithDetail(detail)
	assert.Equal(t, len(connectErr.Details()), 1)
	unmarshaled, err := connectproto.UnmarshalErrorDetail(connectErr.Details()[0])
	assert.Nil(t, err)
	assert.Equal(t, unmarshaled, proto.Message(second))
	gotAny := connectproto.ErrorDetailToAny(connectErr.Details()[0])
	secondBin, err := proto.Marshal(second)
	assert.Nil(t, err)
	assert.Equal(t, gotAny.Value, secondBin)
}

func TestErrorIs(t *testing.T) {
	t.Parallel()
	// errors.New and fmt.Errorf return *errors.errorString. errors.Is
	// considers two *errors.errorStrings equal iff they have the same address.
	err := errors.New("oh no")
	assert.False(t, errors.Is(err, errors.New("oh no")))
	assert.True(t, errors.Is(err, err))
	// Our errors should have the same semantics. Note that we'd need to extend
	// the ErrorDetail interface to support value equality.
	connectErr := connect.NewError(connect.CodeUnavailable, err.Error())
	assert.False(t, errors.Is(connectErr, connect.NewError(connect.CodeUnavailable, err.Error())))
	assert.True(t, errors.Is(connectErr, connectErr))
}

type errWriter struct {
	err error
}

func (w errWriter) Write([]byte) (int, error) {
	return 0, w.err
}
