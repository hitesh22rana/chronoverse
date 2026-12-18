package otel

import (
	"context"
	"net/http"
	"os"
	"slices"
	"strings"
	"sync"

	"go.opentelemetry.io/contrib/instrumentation/google.golang.org/grpc/otelgrpc"
	"go.opentelemetry.io/contrib/instrumentation/net/http/otelhttp"
	"go.opentelemetry.io/otel"
	semconv "go.opentelemetry.io/otel/semconv/v1.37.0"
	"go.opentelemetry.io/otel/trace"
	"google.golang.org/grpc/stats"
)

// HTTPHandler instruments an HTTP server handler with the configured global
// OpenTelemetry providers. Route templates from http.ServeMux are used for
// span names and metric attributes to avoid recording high-cardinality paths.
func HTTPHandler(handler http.Handler, operation string, opts ...otelhttp.Option) http.Handler {
	// otelhttp v0.73 made body-size histograms opt-in; Chronoverse documents
	// and dashboards them, so they are force-enabled below, restoring the
	// pre-v0.73 behaviour. There is no operator opt-out.
	ensureHTTPMetricOptIns("http.server.request.body.size", "http.server.response.body.size")
	defaultOpts := make([]otelhttp.Option, 0, 3+len(opts))
	defaultOpts = append(defaultOpts,
		otelhttp.WithTracerProvider(otel.GetTracerProvider()),
		otelhttp.WithMeterProvider(otel.GetMeterProvider()),
		otelhttp.WithSpanNameFormatter(func(operation string, request *http.Request) string {
			if state, ok := request.Context().Value(httpRouteStateKey{}).(*httpRouteState); ok && state.route != "" {
				return request.Method + " " + state.route
			}
			if request.Pattern == "" {
				return operation
			}

			return request.Method + " " + request.Pattern
		}),
	)

	instrumented := otelhttp.NewHandler(withHTTPRouteAttributes(handler), operation, append(defaultOpts, opts...)...)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		state := &httpRouteState{}
		ctx := context.WithValue(r.Context(), httpRouteStateKey{}, state)
		instrumented.ServeHTTP(w, r.WithContext(ctx))
	})
}

type httpRouteStateKey struct{}

type httpRouteState struct {
	route string
}

func withHTTPRouteAttributes(handler http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		handler.ServeHTTP(w, r)

		route := httpRoute(r.Pattern)
		if route == "" {
			return
		}

		attr := semconv.HTTPRoute(route)
		if state, ok := r.Context().Value(httpRouteStateKey{}).(*httpRouteState); ok {
			state.route = route
		}
		labeler, _ := otelhttp.LabelerFromContext(r.Context())
		labeler.Add(attr)
		trace.SpanFromContext(r.Context()).SetAttributes(attr)
	})
}

func httpRoute(pattern string) string {
	if index := strings.IndexByte(pattern, '/'); index >= 0 {
		return pattern[index:]
	}

	return ""
}

// HTTPTransport instruments outbound HTTP requests with the configured global
// OpenTelemetry providers.
func HTTPTransport(transport http.RoundTripper, opts ...otelhttp.Option) http.RoundTripper {
	ensureHTTPMetricOptIns("http.client.request.body.size")
	if transport == nil {
		transport = http.DefaultTransport
	}

	defaultOpts := make([]otelhttp.Option, 0, 2+len(opts))
	defaultOpts = append(defaultOpts,
		otelhttp.WithTracerProvider(otel.GetTracerProvider()),
		otelhttp.WithMeterProvider(otel.GetMeterProvider()),
	)

	return otelhttp.NewTransport(transport, append(defaultOpts, opts...)...)
}

// GRPCServerHandler instruments inbound gRPC calls with the configured global
// OpenTelemetry providers.
func GRPCServerHandler(opts ...otelgrpc.Option) stats.Handler {
	defaultOpts := make([]otelgrpc.Option, 0, 2+len(opts))
	defaultOpts = append(defaultOpts,
		otelgrpc.WithTracerProvider(otel.GetTracerProvider()),
		otelgrpc.WithMeterProvider(otel.GetMeterProvider()),
	)

	return otelgrpc.NewServerHandler(append(defaultOpts, opts...)...)
}

// GRPCClientHandler instruments outbound gRPC calls with the configured global
// OpenTelemetry providers.
func GRPCClientHandler(opts ...otelgrpc.Option) stats.Handler {
	defaultOpts := make([]otelgrpc.Option, 0, 2+len(opts))
	defaultOpts = append(defaultOpts,
		otelgrpc.WithTracerProvider(otel.GetTracerProvider()),
		otelgrpc.WithMeterProvider(otel.GetMeterProvider()),
	)

	return otelgrpc.NewClientHandler(append(defaultOpts, opts...)...)
}

// httpMetricOptInsMu serialises the read-merge-write of the otelhttp opt-in
// environment variable so concurrent handler/transport construction cannot
// overwrite each other's entries.
var httpMetricOptInsMu sync.Mutex

// ensureHTTPMetricOptIns merges metric names into the otelhttp opt-in
// environment variable, preserving any operator-provided entries and
// force-enabling the named metrics.
func ensureHTTPMetricOptIns(names ...string) {
	httpMetricOptInsMu.Lock()
	defer httpMetricOptInsMu.Unlock()

	const envKey = "OTEL_GO_X_HTTP_METRICS_OPTIN"
	enabled := strings.Split(os.Getenv(envKey), ",")
	for i := range enabled {
		enabled[i] = strings.TrimSpace(enabled[i])
	}
	enabled = slices.DeleteFunc(enabled, func(name string) bool { return name == "" })
	for _, name := range names {
		if !slices.Contains(enabled, name) {
			enabled = append(enabled, name)
		}
	}
	_ = os.Setenv(envKey, strings.Join(enabled, ","))
}
