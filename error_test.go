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

package connect

import (
	"errors"
	"fmt"
	"strings"
	"syscall"
	"testing"
	"time"

	"connectrpc.com/connect/internal/assert"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/durationpb"
	"google.golang.org/protobuf/types/known/emptypb"
)

func TestErrorNilUnderlying(t *testing.T) {
	t.Parallel()
	err := NewError(CodeUnknown, nil)
	assert.NotNil(t, err)
	assert.Equal(t, err.Error(), CodeUnknown.String())
	assert.Equal(t, err.Code(), CodeUnknown)
	assert.Zero(t, err.Details())
	detail, detailErr := NewErrorDetail(&emptypb.Empty{})
	assert.Nil(t, detailErr)
	err.AddDetail(detail)
	assert.Equal(t, len(err.Details()), 1)
	assert.Equal(t, err.Details()[0].Type(), "google.protobuf.Empty")
	err.Meta().Set("Foo", "bar")
	assert.Equal(t, err.Meta().Get("Foo"), "bar")
	assert.Equal(t, CodeOf(err), CodeUnknown)
}

func TestErrorFormatting(t *testing.T) {
	t.Parallel()
	assert.Equal(
		t,
		NewError(CodeUnavailable, errors.New("")).Error(),
		CodeUnavailable.String(),
	)
	got := NewError(CodeUnavailable, errors.New("Foo")).Error()
	assert.True(t, strings.Contains(got, CodeUnavailable.String()))
	assert.True(t, strings.Contains(got, "Foo"))
}

func TestErrorCode(t *testing.T) {
	t.Parallel()
	err := fmt.Errorf(
		"another: %w",
		NewError(CodeUnavailable, errors.New("foo")),
	)
	connectErr, ok := asError(err)
	assert.True(t, ok)
	assert.Equal(t, connectErr.Code(), CodeUnavailable)
}

func TestCodeOf(t *testing.T) {
	t.Parallel()
	assert.Equal(
		t,
		CodeOf(NewError(CodeUnavailable, errors.New("foo"))),
		CodeUnavailable,
	)
	assert.Equal(t, CodeOf(errors.New("foo")), CodeUnknown)
	assert.Equal(t, CodeOf(nil), CodeUnknown)
	var nilErr *Error
	assert.Equal(t, CodeOf(nilErr), CodeUnknown)
	assert.Equal(t, CodeOf(fmt.Errorf("wrapped: %w", nilErr)), CodeUnknown)
}

func TestWrapIfClientTransportError(t *testing.T) {
	t.Parallel()
	assert.Nil(t, wrapIfClientTransportError(nil))
	tests := []struct {
		name          string
		err           error
		wantCode      Code
		wantUnchanged bool
	}{
		{
			name:          "generic",
			err:           errors.New("boom"),
			wantCode:      CodeUnknown,
			wantUnchanged: true,
		},
		{
			name:          "non-reset syscall",
			err:           fmt.Errorf("read: %w", syscall.ECONNREFUSED),
			wantCode:      CodeUnknown,
			wantUnchanged: true,
		},
		{
			name:          "already coded",
			err:           NewError(CodeCanceled, errors.New("canceled")),
			wantCode:      CodeCanceled,
			wantUnchanged: true,
		},
		{
			name:     "EPIPE",
			err:      fmt.Errorf("read: %w", syscall.EPIPE),
			wantCode: CodeUnavailable,
		},
		{
			name:     "ECONNRESET",
			err:      fmt.Errorf("read: %w", syscall.ECONNRESET),
			wantCode: CodeUnavailable,
		},
		{
			name:     "client disconnected",
			err:      errors.New(clientDisconnectedMessage),
			wantCode: CodeUnavailable,
		},
		{
			name:     "stream closed",
			err:      errors.New(streamClosedMessage),
			wantCode: CodeUnavailable,
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			got := wrapIfClientTransportError(test.err)
			assert.Equal(t, CodeOf(got), test.wantCode)
			if test.wantUnchanged {
				// The mapping must return non-reset and already-coded errors unchanged.
				assert.True(t, got == test.err) //nolint:err113,errorlint
				return
			}
			assert.True(t, errors.Is(got, test.err))
		})
	}
}

func TestErrorTypedNil(t *testing.T) {
	t.Parallel()
	// The library never boxes (*Error)(nil) as an error, but users may.
	// asError must not report it as a Connect error.
	var nilErr *Error
	_, ok := asError(nilErr)
	assert.False(t, ok)
	_, ok = asError(fmt.Errorf("wrapped: %w", nilErr))
	assert.False(t, ok)
	assert.False(t, IsWireError(nilErr))
}

func TestErrorDetails(t *testing.T) {
	t.Parallel()
	second := durationpb.New(time.Second)
	detail, err := NewErrorDetail(second)
	assert.Nil(t, err)
	connectErr := NewError(CodeUnknown, errors.New("error with details"))
	assert.Zero(t, connectErr.Details())
	connectErr.AddDetail(detail)
	assert.Equal(t, len(connectErr.Details()), 1)
	unmarshaled, err := connectErr.Details()[0].Value()
	assert.Nil(t, err)
	assert.Equal(t, unmarshaled, proto.Message(second))
	secondBin, err := proto.Marshal(second)
	assert.Nil(t, err)
	assert.Equal(t, detail.Bytes(), secondBin)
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
	connectErr := NewError(CodeUnavailable, err)
	assert.False(t, errors.Is(connectErr, NewError(CodeUnavailable, err)))
	assert.True(t, errors.Is(connectErr, connectErr))
}

func TestTypeNameForURL(t *testing.T) {
	t.Parallel()
	testCases := []struct {
		name     string
		url      string
		typeName string
	}{
		{
			name:     "no-prefix",
			url:      "foo.bar.Baz",
			typeName: "foo.bar.Baz",
		},
		{
			name:     "standard-prefix",
			url:      defaultAnyResolverPrefix + "foo.bar.Baz",
			typeName: "foo.bar.Baz",
		},
		{
			name:     "different-hostname",
			url:      "abc.com/foo.bar.Baz",
			typeName: "foo.bar.Baz",
		},
		{
			name:     "additional-path-elements",
			url:      defaultAnyResolverPrefix + "abc/def/foo.bar.Baz",
			typeName: "foo.bar.Baz",
		},
		{
			name:     "full-url",
			url:      "https://abc.com/abc/def/foo.bar.Baz",
			typeName: "foo.bar.Baz",
		},
	}
	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()
			assert.Equal(t, typeNameForURL(testCase.url), testCase.typeName)
		})
	}
}
