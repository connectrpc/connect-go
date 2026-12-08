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

// Package bufferpool provides a pool of reusable byte buffers shared by
// the codecs and transport.
package bufferpool

import (
	"bytes"
	"io"
	"math"
	"sync"
)

const (
	initialBufferSize    = 1024
	maxRecycleBufferSize = 8 * 1024 * 1024 // if >8MiB, don't recycle
)

//nolint:gochecknoglobals // package-level pool is the standard sync.Pool idiom
var pool = sync.Pool{
	New: func() any { return bytes.NewBuffer(make([]byte, 0, initialBufferSize)) },
}

// Get returns a reset buffer ready for use.
func Get() *bytes.Buffer {
	buf, ok := pool.Get().(*bytes.Buffer)
	if !ok {
		buf = bytes.NewBuffer(make([]byte, 0, initialBufferSize))
	}
	buf.Reset()
	return buf
}

// Put returns a buffer to the pool, dropping it if it grew past the
// recycle ceiling.
func Put(buf *bytes.Buffer) {
	if buf.Cap() > maxRecycleBufferSize {
		return
	}
	pool.Put(buf)
}

// ReadFrom reads from reader into buf until [io.EOF] and returns the number
// of bytes read. Like [bytes.Buffer.ReadFrom], it doesn't return [io.EOF].
//
// hint is the expected number of bytes, or zero or less if unknown. It is
// never trusted. A peer that lies about it makes buf at most 2.5 times the
// bytes it sends.
func ReadFrom(buf *bytes.Buffer, reader io.Reader, hint int64) (int64, error) {
	data := buf.Bytes()
	start := len(data)
	var limit int64
	if hint > 0 && hint < math.MaxInt-int64(start) {
		limit = int64(start) + hint + 1
	}
	for {
		if len(data) == cap(data) {
			data = grow(data, limit)
		}
		n, err := reader.Read(data[len(data):cap(data)])
		data = data[:len(data)+n]
		if err != nil {
			*buf = *bytes.NewBuffer(data)
			if err == io.EOF {
				err = nil
			}
			return int64(len(data) - start), err
		}
	}
}

func grow(data []byte, limit int64) []byte {
	next := max(2*cap(data), initialBufferSize)
	if int64(len(data)) < limit && int64(next)+int64(next/4) >= limit {
		next = int(limit)
	}
	// Unlike make, append reports the capacity the allocator rounded up to.
	grown := append([]byte(nil), make([]byte, next)...)
	copy(grown, data)
	return grown[:len(data)]
}
