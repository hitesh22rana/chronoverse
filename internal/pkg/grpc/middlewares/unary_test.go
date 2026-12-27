package middlewares_test

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"go.opentelemetry.io/otel/trace"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"

	"github.com/hitesh22rana/chronoverse/internal/pkg/auth"
	grpcmiddlewares "github.com/hitesh22rana/chronoverse/internal/pkg/grpc/middlewares"
	jobspb "github.com/hitesh22rana/chronoverse/pkg/proto/go/jobs"
)

type unaryTransport struct{ method string }

func (s unaryTransport) Method() string             { return s.method }
func (unaryTransport) SetHeader(metadata.MD) error  { return nil }
func (unaryTransport) SendHeader(metadata.MD) error { return nil }
func (unaryTransport) SetTrailer(metadata.MD) error { return nil }

func TestUnaryLoggingInterceptorDoesNotLogAuthorizationToken(t *testing.T) {
	const sensitiveToken = "sensitive-bearer-token"

	core, logs := observer.New(zapcore.InfoLevel)
	interceptor := grpcmiddlewares.UnaryLoggingInterceptor(zap.New(core))
	// Audience and role are now derived from the validated JWT context
	// (set by auth.ValidateToken), never from the metadata header. The
	// metadata "audience"/"role" entries are intentionally NOT logged —
	// the validated context is the only authoritative source.
	ctx := metadata.NewIncomingContext(context.Background(), metadata.Pairs(
		"authorization", "Bearer "+sensitiveToken,
	))
	ctx = auth.WithAudience(ctx, "users-service")
	ctx = auth.WithRole(ctx, string(auth.RoleUser))
	// A valid span and transport method cover the trace and method log
	// fields directly; disabled telemetry no longer creates a span in
	// native fixtures for this branch to ride on.
	span := trace.NewSpanContext(trace.SpanContextConfig{
		TraceID: trace.TraceID{1},
		SpanID:  trace.SpanID{2},
	})
	ctx = trace.ContextWithSpanContext(ctx, span)
	ctx = grpc.NewContextWithServerTransportStream(
		ctx, unaryTransport{method: "/test.Service/Test"},
	)

	_, err := interceptor(
		ctx,
		struct{}{},
		&grpc.UnaryServerInfo{FullMethod: "/test.Service/Test"},
		func(context.Context, any) (any, error) { return struct{}{}, nil },
	)
	if err != nil {
		t.Fatalf("expected interceptor to succeed, got %v", err)
	}

	entries := logs.All()
	if len(entries) != 1 {
		t.Fatalf("expected one log entry, got %d", len(entries))
	}

	fields := entries[0].ContextMap()
	if _, ok := fields["auth_token"]; ok {
		t.Fatalf("authorization token field must not be logged: %#v", fields)
	}
	if strings.Contains(fmt.Sprint(fields), sensitiveToken) {
		t.Fatalf("authorization token value must not be logged: %#v", fields)
	}
	if fields["audience"] != "users-service" {
		t.Fatalf("expected audience field to remain available, got %#v", fields)
	}
	if fields["role"] != "user" {
		t.Fatalf("expected role field to remain available, got %#v", fields)
	}
	if fields["trace_id"] != span.TraceID().String() ||
		fields["span_id"] != span.SpanID().String() {
		t.Fatalf("expected trace fields to remain available, got %#v", fields)
	}
	if fields["method"] != "test.Service" {
		t.Fatalf("expected method field to remain available, got %#v", fields)
	}
}

func TestUnaryAuthorizationInterceptorsBypassHealthWithoutTransportStream(t *testing.T) {
	info := &grpc.UnaryServerInfo{FullMethod: "/grpc.health.v1.Health/Check"}
	handlerCalled := false
	handler := func(_ context.Context, req any) (any, error) {
		handlerCalled = true
		return req, nil
	}
	role := grpcmiddlewares.UnaryRoleInterceptor(func(string, string) bool {
		t.Fatal("health check must not invoke role authorization")
		return false
	})

	_, err := grpcmiddlewares.UnaryAudienceInterceptor()(
		t.Context(), struct{}{}, info,
		func(ctx context.Context, req any) (any, error) {
			return role(ctx, req, info, handler)
		},
	)
	if err != nil {
		t.Fatalf("expected health check to bypass authorization, got %v", err)
	}
	if !handlerCalled {
		t.Fatal("expected health handler to run")
	}
}

func TestLogAuthenticationFailure(t *testing.T) {
	core, logs := observer.New(zapcore.WarnLevel)
	err := status.Error(codes.Unauthenticated, "invalid token")

	grpcmiddlewares.LogAuthenticationFailure(context.Background(), zap.New(core), err)

	entries := logs.All()
	if len(entries) != 1 {
		t.Fatalf("expected one log entry, got %d", len(entries))
	}
	fields := entries[0].ContextMap()
	if fields["grpc.code"] != codes.Unauthenticated.String() || fields["grpc.error"] != err.Error() {
		t.Fatalf("unexpected authentication failure fields: %#v", fields)
	}
}

func TestRequireRequestOwnerDeniesRequestWithoutOwnerField(t *testing.T) {
	t.Parallel()
	ctx := auth.WithRole(t.Context(), auth.RoleAdmin.String())
	err := grpcmiddlewares.RequireRequestOwner(ctx, &jobspb.GetJobByIDRequest{})
	if status.Code(err) != codes.PermissionDenied {
		t.Fatalf("request without an owner policy returned %v, want PermissionDenied", err)
	}
}
