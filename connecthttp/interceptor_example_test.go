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

package connecthttp_test

import (
	"context"
	"log"
	"net/http"
	"os"

	"connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connecthttp"
	pingv1 "connectrpc.com/connect/v2/internal/gen/connect/ping/v1"
	"connectrpc.com/connect/v2/internal/gen/connect/ping/v1/pingv1connect"
)

func Example_clientInterceptor() {
	logger := log.New(os.Stdout, "" /* prefix */, 0 /* flags */)
	loggingInterceptor := func(next connect.ClientFunc) connect.ClientFunc {
		return func(ctx context.Context, spec connect.Spec) (connect.ClientStream, error) {
			logger.Println("calling:", spec.Procedure)
			return next(ctx, spec)
		}
	}
	client := pingv1connect.NewPingServiceClient(
		connect.NewClient(connecthttp.NewTransport(examplePingServer.Client(), examplePingServer.URL()), loggingInterceptor),
	)
	if _, err := client.Ping(context.Background(), &pingv1.PingRequest{Number: 42}); err != nil {
		logger.Println("error:", err)
		return
	}

	// Output:
	// calling: /connect.ping.v1.PingService/Ping
}

func Example_interceptors() {
	logger := log.New(os.Stdout, "" /* prefix */, 0 /* flags */)
	logInterceptor := func(name string) connect.ClientInterceptor {
		return func(next connect.ClientFunc) connect.ClientFunc {
			return func(ctx context.Context, spec connect.Spec) (connect.ClientStream, error) {
				logger.Printf("%s interceptor: before call", name)
				stream, err := next(ctx, spec)
				if err != nil {
					return nil, err
				}
				return &loggingClientStream{ClientStream: stream, name: name, logger: logger}, nil
			}
		}
	}
	client := pingv1connect.NewPingServiceClient(
		connect.NewClient(connecthttp.NewTransport(examplePingServer.Client(), examplePingServer.URL()), logInterceptor("outer"), logInterceptor("inner")),
	)
	if _, err := client.Ping(context.Background(), &pingv1.PingRequest{}); err != nil {
		logger.Println("error:", err)
		return
	}

	// Output:
	// outer interceptor: before call
	// inner interceptor: before call
	// inner interceptor: after call
	// outer interceptor: after call
}

// This example shows how to give every call of a client an application-wide
// User-Agent. The interceptor only sets the header when the call doesn't
// already carry one, so a single request can still provide its own.
func Example_clientUserAgent() {
	logger := log.New(os.Stdout, "" /* prefix */, 0 /* flags */)
	const appUserAgent = "my-app/1.2.3"
	defaultUserAgent := func(next connect.ClientFunc) connect.ClientFunc {
		return func(ctx context.Context, spec connect.Spec) (connect.ClientStream, error) {
			if info, ok := connect.CallInfoForClientContext(ctx); ok {
				if !info.RequestHeader().Has("User-Agent") {
					info.RequestHeader().Set("User-Agent", appUserAgent)
				}
			}
			return next(ctx, spec)
		}
	}
	client := pingv1connect.NewPingServiceClient(
		connect.NewClient(
			connecthttp.NewTransport(&userAgentRecorder{HTTPClient: examplePingServer.Client(), logger: logger}, examplePingServer.URL()),
			defaultUserAgent,
		),
	)

	// The default is applied to the call...
	if _, err := client.Ping(context.Background(), &pingv1.PingRequest{Number: 42}); err != nil {
		logger.Println("error:", err)
		return
	}
	// ...unless the request sets its own User-Agent.
	ctx, info := connect.NewClientContext(context.Background())
	info.RequestHeader().Set("User-Agent", "my-app/1.2.3 batch-job")
	if _, err := client.Ping(ctx, &pingv1.PingRequest{Number: 42}); err != nil {
		logger.Println("error:", err)
		return
	}

	// Output:
	// User-Agent: "my-app/1.2.3"
	// User-Agent: "my-app/1.2.3 batch-job"
}

type loggingClientStream struct {
	connect.ClientStream

	name   string
	logger *log.Logger
}

func (s *loggingClientStream) Close() error {
	err := s.ClientStream.Close()
	s.logger.Printf("%s interceptor: after call", s.name)
	return err
}

// Unwrap returns the wrapped stream, so callers can reach optional methods
// such as ReceiveHeaders that the wrapper doesn't implement.
func (s *loggingClientStream) Unwrap() connect.ClientStream {
	return s.ClientStream
}

// userAgentRecorder wraps an HTTP client and logs the User-Agent header of
// each request.
type userAgentRecorder struct {
	connecthttp.HTTPClient

	logger *log.Logger
}

func (r *userAgentRecorder) Do(request *http.Request) (*http.Response, error) {
	r.logger.Printf("User-Agent: %q", request.Header.Get("User-Agent"))
	return r.HTTPClient.Do(request)
}
