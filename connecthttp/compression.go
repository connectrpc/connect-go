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
	"errors"
	"io"
	"math"
	"strings"

	"connectrpc.com/connect/v2"
)

type compressionPool struct {
	compressor connect.Compressor
}

func newCompressionPool(compressor connect.Compressor) *compressionPool {
	if compressor == nil {
		return nil
	}
	return &compressionPool{
		compressor: compressor,
	}
}

// Decompress decompresses src into dst. malformedCode is the code for data
// that doesn't decompress.
func (c *compressionPool) Decompress(
	dst *bytes.Buffer,
	src *bytes.Buffer,
	readMaxBytes int64,
	malformedCode connect.Code,
) *connect.Error {
	decompressor, err := c.compressor.Decompress(src)
	if err != nil {
		return codecError(malformedCode, "get decompressor", err)
	}
	defer decompressor.Close()
	reader := io.Reader(decompressor)
	if readMaxBytes > 0 && readMaxBytes < math.MaxInt64 {
		reader = io.LimitReader(decompressor, readMaxBytes+1)
	}
	bytesRead, err := dst.ReadFrom(reader)
	if err != nil {
		err = wrapIfContextError(err)
		// Return coded errors as is, unless they match io.EOF.
		if connectErr, ok := asError(err); ok && !errors.Is(connectErr, io.EOF) {
			return connectErr
		}
		return codecError(malformedCode, "decompress", err)
	}
	if readMaxBytes > 0 && bytesRead > readMaxBytes {
		return connect.Errorf(connect.CodeResourceExhausted, "message is larger than configured max %d", readMaxBytes)
	}
	return nil
}

func (c *compressionPool) Compress(dst *bytes.Buffer, src *bytes.Buffer) *connect.Error {
	compressor, err := c.compressor.Compress(dst)
	if err != nil {
		return codecError(connect.CodeUnknown, "get compressor", err)
	}
	_, err = src.WriteTo(compressor)
	if err := errors.Join(err, compressor.Close()); err != nil {
		err = wrapIfContextError(err)
		// Return coded errors as is, unless they match io.EOF.
		if connectErr, ok := asError(err); ok && !errors.Is(connectErr, io.EOF) {
			return connectErr
		}
		return codecError(connect.CodeInternal, "compress", err)
	}
	return nil
}

// readOnlyCompressionPools is a read-only interface to a map of named
// compressionPools.
type readOnlyCompressionPools interface {
	Get(string) *compressionPool
	Contains(string) bool
	// Wordy, but clarifies how this is different from readOnlyCodecs.Names().
	CommaSeparatedNames() string
}

func newReadOnlyCompressionPools(compressors []connect.Compressor) readOnlyCompressionPools {
	// List of compressors in preference order. A repeated name is ignored.
	nameToPool := make(map[string]*compressionPool, len(compressors))
	names := make([]string, 0, len(compressors))
	for _, compressor := range compressors {
		name := compressor.Name()
		if _, ok := nameToPool[name]; ok {
			continue
		}
		nameToPool[name] = newCompressionPool(compressor)
		names = append(names, name)
	}
	return &namedCompressionPools{
		nameToPool:          nameToPool,
		commaSeparatedNames: strings.Join(names, ","),
	}
}

type namedCompressionPools struct {
	nameToPool          map[string]*compressionPool
	commaSeparatedNames string
}

func (m *namedCompressionPools) Get(name string) *compressionPool {
	if name == "" || name == connect.CompressionNameIdentity {
		return nil
	}
	return m.nameToPool[name]
}

func (m *namedCompressionPools) Contains(name string) bool {
	_, ok := m.nameToPool[name]
	return ok
}

func (m *namedCompressionPools) CommaSeparatedNames() string {
	return m.commaSeparatedNames
}
