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
	"net/url"
)

// peer describes the server for a client RPC.
//
// Addr contains the host or host:port from the server's URL. Protocol is the
// RPC protocol in use. Currently, it's either [connect.ProtocolNameConnect],
// [connect.ProtocolNameGRPC], or [connect.ProtocolNameGRPCWeb], but additional
// protocols may be added in the future.
type peer struct {
	Addr     string
	Protocol string
}

func newPeerForURL(url *url.URL, protocol string) peer {
	return peer{
		Addr:     url.Host,
		Protocol: protocol,
	}
}
