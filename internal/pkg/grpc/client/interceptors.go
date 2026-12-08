package client

import (
	"context"
	"errors"
	"net"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func circuitBreakerUnaryInterceptor(cb *circuitBreaker) grpc.UnaryClientInterceptor {
	return func(ctx context.Context, method string, req, reply any, cc *grpc.ClientConn, invoker grpc.UnaryInvoker, opts ...grpc.CallOption) error {
		var rpcErr error

		cbErr := cb.Run(func() error {
			rpcErr = invoker(ctx, method, req, reply, cc, opts...)
			return rpcErr
		}, circuitNeutral)

		// If breaker returned an error, prefer the RPC error if it exists.
		if cbErr != nil {
			if rpcErr != nil {
				return rpcErr
			}
			return breakerOpenError()
		}

		return rpcErr
	}
}

func circuitBreakerStreamInterceptor(cb *circuitBreaker) grpc.StreamClientInterceptor {
	return func(ctx context.Context, desc *grpc.StreamDesc, cc *grpc.ClientConn, method string, streamer grpc.Streamer, opts ...grpc.CallOption) (grpc.ClientStream, error) {
		var stream grpc.ClientStream
		var streamErr error
		cbErr := cb.Run(func() error {
			stream, streamErr = streamer(ctx, desc, cc, method, opts...)
			return streamErr
		}, circuitNeutral)

		if cbErr != nil {
			// Prefer the RPC error when counted; otherwise the breaker is open.
			if streamErr != nil {
				return stream, streamErr
			}
			return stream, breakerOpenError()
		}

		// Uncounted RPC error; return as-is.
		return stream, streamErr
	}
}

// breakerOpenError reports an open circuit as a retryable unavailability so
// callers (and their HTTP mappings) do not treat it as an internal failure.
func breakerOpenError() error {
	return status.Error(codes.Unavailable, "upstream circuit breaker is open")
}

// circuitNeutral reports results that say nothing about upstream health:
// cancellations and application-level errors. They must neither open the
// circuit nor satisfy a half-open probe.
func circuitNeutral(err error) bool {
	return !isCircuitBreakerError(err)
}

// isCircuitBreakerError reports whether err should count against the circuit.
// Deadline and network-timeout failures along with the gRPC codes in the switch
// below count; application-level errors do not. Canceled requests are excluded:
// a caller aborting a request (for example, a browser reload) says nothing
// about upstream health and must not open the shared breaker.
func isCircuitBreakerError(err error) bool {
	if err == nil {
		return false
	}

	if errors.Is(err, context.DeadlineExceeded) {
		return true
	}

	//nolint:exhaustive // Only treating some codes as circuit-breaker errors
	if st, ok := status.FromError(err); ok {
		switch st.Code() {
		case codes.DeadlineExceeded,
			codes.ResourceExhausted,
			codes.Aborted,
			codes.Unimplemented,
			codes.Internal,
			codes.Unavailable,
			codes.DataLoss:
			return true
		default:
			return false
		}
	}

	var ne net.Error
	return errors.As(err, &ne) && ne.Timeout()
}
