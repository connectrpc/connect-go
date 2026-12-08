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

package bufferpool_test

import (
	"bytes"
	"errors"
	"io"
	"math"
	"testing"
	"testing/iotest"

	"connectrpc.com/connect/v2/internal/assert"
	"connectrpc.com/connect/v2/internal/bufferpool"
)

// TestReadFrom tests that ReadFrom reads everything and bounds buffer growth.
func TestReadFrom(t *testing.T) {
	t.Parallel()
	const size = 5 << 20
	payload := bytes.Repeat([]byte("x"), size)
	const slack = 8 << 10
	t.Run("exact hint", func(t *testing.T) {
		t.Parallel()
		for name, reader := range map[string]io.Reader{
			"whole":    bytes.NewReader(payload),
			"half":     iotest.HalfReader(bytes.NewReader(payload)),
			"data_eof": iotest.DataErrReader(bytes.NewReader(payload)),
		} {
			t.Run(name, func(t *testing.T) {
				t.Parallel()
				var buf bytes.Buffer
				n, err := bufferpool.ReadFrom(&buf, reader, size)
				assert.Nil(t, err)
				assert.Equal(t, n, int64(size))
				assert.True(t, bytes.Equal(buf.Bytes(), payload))
				assert.True(t, buf.Cap() <= size+1+slack, assert.Sprintf("capacity %d", buf.Cap()))
			})
		}
	})
	t.Run("no hint", func(t *testing.T) {
		t.Parallel()
		var buf bytes.Buffer
		n, err := bufferpool.ReadFrom(&buf, bytes.NewReader(payload), 0)
		assert.Nil(t, err)
		assert.Equal(t, n, int64(size))
		assert.True(t, bytes.Equal(buf.Bytes(), payload))
		assert.True(t, buf.Cap() <= 2*size, assert.Sprintf("capacity %d", buf.Cap()))
	})
	t.Run("hint too large", func(t *testing.T) {
		t.Parallel()
		const sent = 64 << 10
		for _, hint := range []int64{1 << 40, math.MaxInt64} {
			var buf bytes.Buffer
			n, err := bufferpool.ReadFrom(&buf, bytes.NewReader(payload[:sent]), hint)
			assert.Nil(t, err)
			assert.Equal(t, n, int64(sent))
			assert.True(t, buf.Cap() <= 2*sent, assert.Sprintf("hint %d: capacity %d", hint, buf.Cap()))
		}
	})
	t.Run("hint too small", func(t *testing.T) {
		t.Parallel()
		var buf bytes.Buffer
		n, err := bufferpool.ReadFrom(&buf, bytes.NewReader(payload), 10)
		assert.Nil(t, err)
		assert.Equal(t, n, int64(size))
		assert.True(t, bytes.Equal(buf.Bytes(), payload))
		assert.True(t, buf.Cap() <= 2*size, assert.Sprintf("capacity %d", buf.Cap()))
	})
	t.Run("hint lies near double", func(t *testing.T) {
		t.Parallel()
		const sent = 1 << 20
		for _, hint := range []int64{5*sent/2 - 2, 3*sent - 1} {
			var buf bytes.Buffer
			n, err := bufferpool.ReadFrom(&buf, bytes.NewReader(payload[:sent]), hint)
			assert.Nil(t, err)
			assert.Equal(t, n, int64(sent))
			assert.True(t, buf.Cap() <= 5*sent/2+slack, assert.Sprintf("hint %d: capacity %d", hint, buf.Cap()))
		}
	})
	t.Run("hint well short", func(t *testing.T) {
		t.Parallel()
		var buf bytes.Buffer
		n, err := bufferpool.ReadFrom(&buf, bytes.NewReader(payload), size/2-1)
		assert.Nil(t, err)
		assert.Equal(t, n, int64(size))
		assert.True(t, bytes.Equal(buf.Bytes(), payload))
	})
	t.Run("hint one short", func(t *testing.T) {
		t.Parallel()
		var buf bytes.Buffer
		n, err := bufferpool.ReadFrom(&buf, bytes.NewReader(payload), size-1)
		assert.Nil(t, err)
		assert.Equal(t, n, int64(size))
		assert.True(t, bytes.Equal(buf.Bytes(), payload))
	})
	t.Run("appends", func(t *testing.T) {
		t.Parallel()
		buf := bytes.NewBufferString("abc")
		_, err := buf.ReadByte()
		assert.Nil(t, err)
		n, err := bufferpool.ReadFrom(buf, iotest.OneByteReader(bytes.NewReader([]byte("def"))), 3)
		assert.Nil(t, err)
		assert.Equal(t, n, int64(3))
		assert.Equal(t, buf.String(), "bcdef")
		assert.True(t, buf.Cap() <= 16, assert.Sprintf("capacity %d", buf.Cap()))
	})
	t.Run("pooled buffer", func(t *testing.T) {
		t.Parallel()
		buf := bufferpool.Get()
		defer bufferpool.Put(buf)
		n, err := bufferpool.ReadFrom(buf, bytes.NewReader(payload[:100]), 100)
		assert.Nil(t, err)
		assert.Equal(t, n, int64(100))
		assert.Equal(t, buf.Bytes(), payload[:100])
	})
	t.Run("error", func(t *testing.T) {
		t.Parallel()
		errBroken := errors.New("broken")
		reader := io.MultiReader(bytes.NewReader(payload[:2000]), iotest.ErrReader(errBroken))
		var buf bytes.Buffer
		n, err := bufferpool.ReadFrom(&buf, reader, size)
		assert.ErrorIs(t, err, errBroken)
		assert.Equal(t, n, int64(2000))
		assert.Equal(t, buf.Bytes(), payload[:2000])
	})
}

// TestReadFromJustPastDouble tests that a hint just past a doubling step
// doesn't cost a second copy of nearly all the data.
func TestReadFromJustPastDouble(t *testing.T) {
	t.Parallel()
	const size = 4<<20 + 6
	reader := &capacityReader{Reader: bytes.NewReader(make([]byte, size))}
	var buf bytes.Buffer
	_, err := bufferpool.ReadFrom(&buf, reader, size)
	assert.Nil(t, err)
	assert.Equal(t, len(reader.capacities), 13, assert.Sprintf("capacities %v", reader.capacities))
	assert.True(t, reader.capacities[12] > size+1, assert.Sprintf("capacity %d", reader.capacities[12]))
}

type capacityReader struct {
	io.Reader

	read       int
	capacities []int
}

func (r *capacityReader) Read(data []byte) (int, error) {
	if capacity := r.read + len(data); len(r.capacities) == 0 || r.capacities[len(r.capacities)-1] != capacity {
		r.capacities = append(r.capacities, capacity)
	}
	n, err := r.Reader.Read(data)
	r.read += n
	return n, err
}
