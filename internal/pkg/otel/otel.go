package otel

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"sync"
	"time"

	hostmetrics "go.opentelemetry.io/contrib/instrumentation/host"
	runtimemetrics "go.opentelemetry.io/contrib/instrumentation/runtime"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/exporters/otlp/otlplog/otlploggrpc"
	"go.opentelemetry.io/otel/exporters/otlp/otlpmetric/otlpmetricgrpc"
	"go.opentelemetry.io/otel/exporters/otlp/otlptrace/otlptracegrpc"
	"go.opentelemetry.io/otel/log"
	lognoop "go.opentelemetry.io/otel/log/noop"
	"go.opentelemetry.io/otel/metric"
	metricnoop "go.opentelemetry.io/otel/metric/noop"
	"go.opentelemetry.io/otel/propagation"
	sdklog "go.opentelemetry.io/otel/sdk/log"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/resource"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	semconv "go.opentelemetry.io/otel/semconv/v1.26.0"
	"go.opentelemetry.io/otel/trace"
	tracenoop "go.opentelemetry.io/otel/trace/noop"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// TracerProvider is the provider contract service startup owns: the OTEL API
// plus the shutdown that releases the SDK provider when telemetry is enabled.
type TracerProvider interface {
	trace.TracerProvider
	Shutdown(ctx context.Context) error
}

// MeterProvider is the meter counterpart of TracerProvider.
type MeterProvider interface {
	metric.MeterProvider
	Shutdown(ctx context.Context) error
}

// LoggerProvider is the logger counterpart of TracerProvider.
type LoggerProvider interface {
	log.LoggerProvider
	Shutdown(ctx context.Context) error
}

// No-op providers satisfy the shutdown contract without constructing any SDK
// provider, so disabled telemetry runs no env resource detectors, creates no
// exporter, generates no span IDs, and preserves incoming trace context.
type noopTracerProvider struct{ trace.TracerProvider }

func (noopTracerProvider) Shutdown(context.Context) error { return nil }

type noopMeterProvider struct{ metric.MeterProvider }

func (noopMeterProvider) Shutdown(context.Context) error { return nil }

type noopLoggerProvider struct{ log.LoggerProvider }

func (noopLoggerProvider) Shutdown(context.Context) error { return nil }

// sdkDisabledWarning deduplicates the invalid-value warning across the
// resource and provider constructors evaluated during one startup.
var sdkDisabledWarning struct {
	sync.Mutex
	value string
}

// sdkDisabled reports the standard OTEL_SDK_DISABLED opt-out. Only true and
// false (case-insensitive) are valid; an invalid value warns through the
// OTEL error handler and is treated as false, per the environment variable
// specification. An empty value is unset.
func sdkDisabled() bool {
	value := os.Getenv("OTEL_SDK_DISABLED")
	switch {
	case strings.EqualFold(value, "true"):
		return true
	case value == "" || strings.EqualFold(value, "false"):
		return false
	default:
		sdkDisabledWarning.Lock()
		warn := sdkDisabledWarning.value != value
		sdkDisabledWarning.value = value
		sdkDisabledWarning.Unlock()
		if warn {
			otel.Handle(fmt.Errorf(
				"invalid OTEL_SDK_DISABLED value %q: must be true or false, treating as false", value,
			))
		}
		return false
	}
}

// InitResource initializes a resource with the given service name.
func InitResource(ctx context.Context, serviceName, serviceVersion string) (*resource.Resource, error) {
	if sdkDisabled() {
		// Service identity only, no detectors: telemetry config cannot fail
		// or emit diagnostics from a disabled SDK, and the no-op providers
		// never read the resource.
		return resource.NewWithAttributes(semconv.SchemaURL,
			semconv.ServiceName(serviceName),
			semconv.ServiceVersion(serviceVersion),
		), nil
	}
	hostName, err := os.Hostname()
	if err != nil {
		return nil, status.Errorf(codes.Internal, "failed to get hostname: %v", err)
	}

	res, err := resource.New(
		ctx,
		resource.WithFromEnv(),
		resource.WithProcess(),
		resource.WithContainer(),
		resource.WithAttributes(
			semconv.ServiceName(serviceName),
			semconv.ServiceVersion(serviceVersion),
			semconv.HostName(hostName),
		),
	)
	if err != nil {
		return nil, status.Errorf(codes.Internal, "failed to create resource: %v", err)
	}

	return res, nil
}

// InitTracerProvider initializes a new tracer provider with the OTLP gRPC
// exporter, or a no-op provider when the SDK is disabled. The propagator is
// installed either way so incoming trace context keeps propagating unchanged
// while telemetry is off.
func InitTracerProvider(ctx context.Context, res *resource.Resource) (TracerProvider, error) {
	otel.SetTextMapPropagator(propagation.NewCompositeTextMapPropagator(
		propagation.TraceContext{},
		propagation.Baggage{},
	))

	if sdkDisabled() {
		tp := noopTracerProvider{tracenoop.NewTracerProvider()}
		otel.SetTracerProvider(tp)
		return tp, nil
	}

	exporter, err := otlptracegrpc.New(ctx)
	if err != nil {
		return nil, status.Errorf(codes.Internal, "failed to create OTLP trace exporter: %v", err)
	}
	tp := sdktrace.NewTracerProvider(
		sdktrace.WithResource(res),
		sdktrace.WithBatcher(exporter),
	)
	otel.SetTracerProvider(tp)

	return tp, nil
}

// InitMeterProvider initializes a new meter provider with the OTLP gRPC
// exporter, or a no-op provider when the SDK is disabled. Host and runtime
// instrumentation only start for the SDK provider.
func InitMeterProvider(ctx context.Context, res *resource.Resource) (MeterProvider, error) {
	if sdkDisabled() {
		mp := noopMeterProvider{metricnoop.NewMeterProvider()}
		otel.SetMeterProvider(mp)
		return mp, nil
	}

	exporter, err := otlpmetricgrpc.New(ctx)
	if err != nil {
		return nil, status.Errorf(codes.Internal, "failed to create OTLP metric exporter: %v", err)
	}
	mp := sdkmetric.NewMeterProvider(
		sdkmetric.WithResource(res),
		sdkmetric.WithReader(sdkmetric.NewPeriodicReader(exporter)),
	)
	return registerMeterProvider(ctx, mp,
		func(mp *sdkmetric.MeterProvider) error {
			return hostmetrics.Start(hostmetrics.WithMeterProvider(mp))
		},
		func(mp *sdkmetric.MeterProvider) error {
			return runtimemetrics.Start(runtimemetrics.WithMeterProvider(mp))
		},
	)
}

// registerMeterProvider owns the provider until both instrumentation libraries
// have registered successfully. Failed startup closes its reader/exporter without
// publishing a partially initialized provider to the rest of the process.
func registerMeterProvider(
	ctx context.Context,
	mp *sdkmetric.MeterProvider,
	startHost,
	startRuntime func(*sdkmetric.MeterProvider) error,
) (
	*sdkmetric.MeterProvider,
	error,
) {
	rollback := func(err error) (*sdkmetric.MeterProvider, error) {
		shutdownCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
		defer cancel()
		return nil, errors.Join(err, mp.Shutdown(shutdownCtx))
	}
	if err := startHost(mp); err != nil {
		return rollback(status.Errorf(codes.Internal, "failed to start hostmetrics: %v", err))
	}
	if err := startRuntime(mp); err != nil {
		return rollback(status.Errorf(codes.Internal, "failed to start runtime: %v", err))
	}
	otel.SetMeterProvider(mp)
	return mp, nil
}

// InitLogProvider initializes a new logger provider with the OTLP gRPC
// exporter, or a no-op provider when the SDK is disabled.
func InitLogProvider(ctx context.Context, res *resource.Resource) (LoggerProvider, error) {
	if sdkDisabled() {
		return noopLoggerProvider{lognoop.NewLoggerProvider()}, nil
	}

	exporter, err := otlploggrpc.New(ctx)
	if err != nil {
		return nil, status.Errorf(codes.Internal, "failed to create OTLP log exporter: %v", err)
	}
	lp := sdklog.NewLoggerProvider(
		sdklog.WithResource(res),
		sdklog.WithProcessor(sdklog.NewBatchProcessor(exporter)),
	)

	return lp, nil
}
