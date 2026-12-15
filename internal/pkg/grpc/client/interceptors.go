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
		sg := cb.allow()
		if sg == breakerRejected {
			return breakerOpenError()
		}

		err := invoker(ctx, method, req, reply, cc, opts...)
		cb.finish(sg, err, circuitNeutral)
		return err
	}
}

func circuitBreakerStreamInterceptor(cb *circuitBreaker) grpc.StreamClientInterceptor {
	return func(ctx context.Context, desc *grpc.StreamDesc, cc *grpc.ClientConn, method string, streamer grpc.Streamer, opts ...grpc.CallOption) (grpc.ClientStream, error) {
		sg := cb.allow()
		if sg == breakerRejected {
			return nil, breakerOpenError()
		}

		stream, err := streamer(ctx, desc, cc, method, opts...)
		cb.finish(sg, err, circuitNeutral)
		return stream, err
	}
}

var errBreakerOpen = status.Error(codes.Unavailable, "upstream circuit breaker is open")

// breakerOpenError reports an open circuit as a retryable unavailability so
// callers (and their HTTP mappings) do not treat it as an internal failure.
func breakerOpenError() error {
	return errBreakerOpen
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
			codes.Unavailable:
			// DataLoss is deliberately absent: it reports one record's
			// undecryptable payload, which says nothing about upstream
			// health and must not open the shared circuit.
			return true
		default:
			return false
		}
	}

	var ne net.Error
	return errors.As(err, &ne) && ne.Timeout()
}
