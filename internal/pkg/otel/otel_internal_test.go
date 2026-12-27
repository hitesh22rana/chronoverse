// Tests private provider ownership without exposing instrumentation hooks.
package otel

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"

	apiotel "go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/log"
	"go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/propagation"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
	"go.opentelemetry.io/otel/sdk/resource"
	"go.opentelemetry.io/otel/trace"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// Embed a real SDK reader: instrumentation registration and shutdown still use
// the actual SDK, while the wrapper records the reader ownership boundary.
type shutdownContextKey struct{}

type shutdownReader struct {
	sdkmetric.Reader
	calls        int
	contextErr   error
	deadline     time.Time
	hasDeadline  bool
	contextValue any
	shutdownErr  error
}

func (r *shutdownReader) Shutdown(ctx context.Context) error {
	r.calls++
	r.contextErr = ctx.Err()
	r.deadline, r.hasDeadline = ctx.Deadline()
	r.contextValue = ctx.Value(shutdownContextKey{})
	return errors.Join(r.Reader.Shutdown(ctx), r.shutdownErr)
}

type meterStartupFixture struct {
	previous   metric.MeterProvider
	manual     *sdkmetric.ManualReader
	reader     *shutdownReader
	mp         *sdkmetric.MeterProvider
	stage      string
	calls      []string
	cleanupErr error
}

func newMeterStartupFixture(t *testing.T, stage string) *meterStartupFixture {
	t.Helper()
	f := &meterStartupFixture{previous: apiotel.GetMeterProvider(), stage: stage, cleanupErr: errors.New("reader close failed")}
	t.Cleanup(func() {
		if apiotel.GetMeterProvider() != f.previous {
			apiotel.SetMeterProvider(f.previous)
		}
	})
	f.manual = sdkmetric.NewManualReader()
	f.reader = &shutdownReader{Reader: f.manual}
	if stage == "cleanup" {
		f.reader.shutdownErr = f.cleanupErr
	}
	f.mp = sdkmetric.NewMeterProvider(sdkmetric.WithReader(f.reader))
	t.Cleanup(func() {
		if err := f.mp.Shutdown(context.Background()); err != nil && !errors.Is(err, sdkmetric.ErrReaderShutdown) {
			t.Errorf("provider cleanup: %v", err)
		}
	})
	return f
}

func (f *meterStartupFixture) starter(t *testing.T, name string) func(*sdkmetric.MeterProvider) error {
	t.Helper()
	return func(got *sdkmetric.MeterProvider) error {
		f.calls = append(f.calls, name)
		if got != f.mp {
			t.Fatal("instrumentation received a different provider")
		}
		if apiotel.GetMeterProvider() != f.previous {
			t.Fatal("provider published before instrumentation completed")
		}
		counter, err := got.Meter(name).Int64Counter("startup.count")
		if err != nil {
			t.Fatal(err)
		}
		counter.Add(context.Background(), 1)
		if f.stage == name || (f.stage == "cleanup" && name == "runtime") {
			return errors.New("registration failed")
		}
		return nil
	}
}

func (f *meterStartupFixture) assertSuccess(t *testing.T, got *sdkmetric.MeterProvider, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
	if got != f.mp || apiotel.GetMeterProvider() != f.mp || f.reader.calls != 0 {
		t.Fatal("successful provider not transferred to caller")
	}
	var data metricdata.ResourceMetrics
	if collectErr := f.manual.Collect(context.Background(), &data); collectErr != nil {
		t.Fatal(collectErr)
	}
	if len(data.ScopeMetrics) != 2 {
		t.Fatalf("registered metrics missing: %#v", data.ScopeMetrics)
	}
}

func (f *meterStartupFixture) assertRegistrationError(t *testing.T, err error) {
	t.Helper()
	if status.Code(err) != codes.Internal || !strings.Contains(err.Error(), "registration failed") {
		t.Fatalf("lost registration failure: %v", err)
	}
	wantStage := "runtime"
	if f.stage == "host" {
		wantStage = "hostmetrics"
	}
	if !strings.Contains(err.Error(), "failed to start "+wantStage) {
		t.Fatalf("lost failing instrumentation stage: %v", err)
	}
	if f.stage == "cleanup" && !errors.Is(err, f.cleanupErr) {
		t.Fatalf("lost cleanup failure: %v", err)
	}
}

func (f *meterStartupFixture) assertRollback(t *testing.T, got *sdkmetric.MeterProvider, started time.Time) {
	t.Helper()
	if got != nil || apiotel.GetMeterProvider() != f.previous {
		t.Fatal("failed provider escaped or replaced global provider")
	}
	if f.reader.calls != 1 || f.reader.contextErr != nil {
		t.Fatalf("shutdown calls=%d context error=%v", f.reader.calls, f.reader.contextErr)
	}
	if !f.reader.hasDeadline || f.reader.deadline.Before(started.Add(9*time.Second)) || f.reader.deadline.After(time.Now().Add(10*time.Second)) {
		t.Fatalf("cleanup deadline = %v (present %v), want a fresh bounded ten seconds", f.reader.deadline, f.reader.hasDeadline)
	}
	if f.reader.contextValue != f.stage {
		t.Fatalf("cleanup lost parent value: %v", f.reader.contextValue)
	}
	var data metricdata.ResourceMetrics
	if err := f.manual.Collect(context.Background(), &data); !errors.Is(err, sdkmetric.ErrReaderShutdown) {
		t.Fatalf("reader still active: %v", err)
	}
	if err := f.mp.Shutdown(context.Background()); !errors.Is(err, sdkmetric.ErrReaderShutdown) {
		t.Fatalf("repeated shutdown: %v", err)
	}
	if f.reader.calls != 1 {
		t.Fatalf("reader closed again: %d", f.reader.calls)
	}
}

func TestRegisterMeterProviderOwnership(t *testing.T) {
	for _, stage := range []string{"success", "host", "runtime", "cleanup"} {
		t.Run(stage, func(t *testing.T) {
			f := newMeterStartupFixture(t, stage)
			ctx, cancel := context.WithDeadline(context.WithValue(t.Context(), shutdownContextKey{}, stage), time.Now().Add(-time.Second))
			cancel()
			started := time.Now()
			got, err := registerMeterProvider(ctx, f.mp, f.starter(t, "host"), f.starter(t, "runtime"))
			wantCalls := []string{"host", "runtime"}
			if stage == "host" {
				wantCalls = []string{"host"}
			}
			if !reflect.DeepEqual(f.calls, wantCalls) {
				t.Fatalf("registration order: got %v, want %v", f.calls, wantCalls)
			}
			if stage == "success" {
				f.assertSuccess(t, got, err)
				return
			}
			f.assertRegistrationError(t, err)
			f.assertRollback(t, got, started)
		})
	}
}

func TestInitResourceAttributesAndDetectorFailure(t *testing.T) {
	t.Setenv("OTEL_RESOURCE_ATTRIBUTES", "deployment.environment.name=test")
	t.Setenv("OTEL_SERVICE_NAME", "environment-name")
	res, err := InitResource(t.Context(), "explicit-name", "v1.2.3")
	if err != nil {
		t.Fatal(err)
	}
	attrs := res.Set()
	for key, want := range map[string]string{"service.name": "explicit-name", "service.version": "v1.2.3", "deployment.environment.name": "test"} {
		got, ok := attrs.Value(attribute.Key(key))
		if !ok || got.AsString() != want {
			t.Fatalf("%s = %v, want %s", key, got, want)
		}
	}
	got, ok := attrs.Value("host.name")
	if !ok || got.AsString() == "" {
		t.Fatal("host identity missing")
	}
	t.Setenv("OTEL_RESOURCE_ATTRIBUTES", "invalid-attribute-without-equals")
	res, err = InitResource(t.Context(), "service", "version")
	if res != nil || status.Code(err) != codes.Internal || !strings.Contains(err.Error(), "failed to create resource") {
		t.Fatalf("detector failure: resource=%v error=%v", res, err)
	}
}

func assertDisabledServiceResource(t *testing.T, res *resource.Resource) {
	t.Helper()
	attrs := res.Set()
	for key, want := range map[string]string{"service.name": "service", "service.version": "version"} {
		got, ok := attrs.Value(attribute.Key(key))
		if !ok || got.AsString() != want {
			t.Fatalf("disabled resource %s = %v, want %s", key, got, want)
		}
	}
	if _, ok := attrs.Value("host.name"); ok {
		t.Fatal("disabled resource ran host detection")
	}
}

func assertDisabledPropagation(t *testing.T, tp TracerProvider) {
	t.Helper()
	propagator := apiotel.GetTextMapPropagator()
	for _, tc := range []struct {
		name        string
		traceparent string
	}{
		{name: "absent"},
		{name: "sampled", traceparent: "00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01"},
		{name: "unsampled", traceparent: "00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-00"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			carrier := propagation.MapCarrier{}
			if tc.traceparent != "" {
				carrier.Set("traceparent", tc.traceparent)
			}
			parent := propagator.Extract(t.Context(), carrier)
			ctx, span := tp.Tracer("test").Start(parent, "disabled")
			defer span.End()
			if span.IsRecording() {
				t.Fatal("disabled SDK span is recording")
			}
			if got, want := span.SpanContext(), trace.SpanContextFromContext(parent); !got.Equal(want) {
				t.Fatalf("span context = %v, want parent %v unchanged", got, want)
			}
			out := propagation.MapCarrier{}
			propagator.Inject(ctx, out)
			if got := out.Get("traceparent"); got != tc.traceparent {
				t.Fatalf("propagated traceparent = %q, want %q", got, tc.traceparent)
			}
		})
	}
}

// OTEL_SDK_DISABLED must install no-op providers: no exporter is created, no
// env resource detector runs (malformed telemetry config produces neither a
// failure nor a diagnostic), incoming trace context propagates unchanged
// without new IDs or a cleared sampled flag, and shutdown returns
// immediately.
func TestInitProvidersWithSDKDisabled(t *testing.T) {
	t.Setenv("OTEL_SDK_DISABLED", "true")
	t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", "http://[invalid")
	t.Setenv("OTEL_RESOURCE_ATTRIBUTES", "invalid-attribute-without-equals")
	t.Setenv("OTEL_SERVICE_NAME", "environment-name")
	previousTracer := apiotel.GetTracerProvider()
	previousMeter := apiotel.GetMeterProvider()
	previousPropagator := apiotel.GetTextMapPropagator()
	previousErrorHandler := apiotel.GetErrorHandler()
	var handled []error
	apiotel.SetErrorHandler(apiotel.ErrorHandlerFunc(func(err error) {
		handled = append(handled, err)
	}))
	t.Cleanup(func() {
		apiotel.SetTracerProvider(previousTracer)
		apiotel.SetMeterProvider(previousMeter)
		apiotel.SetTextMapPropagator(previousPropagator)
		apiotel.SetErrorHandler(previousErrorHandler)
	})

	res, err := InitResource(t.Context(), "service", "version")
	if err != nil {
		t.Fatal(err)
	}
	assertDisabledServiceResource(t, res)
	tp, err := InitTracerProvider(t.Context(), res)
	if err != nil {
		t.Fatal(err)
	}
	mp, err := InitMeterProvider(t.Context(), res)
	if err != nil {
		t.Fatal(err)
	}
	lp, err := InitLogProvider(t.Context(), res)
	if err != nil {
		t.Fatal(err)
	}
	if apiotel.GetTracerProvider() != trace.TracerProvider(tp) {
		t.Fatal("disabled tracer provider not installed globally")
	}
	if apiotel.GetMeterProvider() != metric.MeterProvider(mp) {
		t.Fatal("disabled meter provider not installed globally")
	}

	assertDisabledPropagation(t, tp)

	counter, err := mp.Meter("test").Int64Counter("disabled.count")
	if err != nil {
		t.Fatal(err)
	}
	counter.Add(t.Context(), 1)
	if lp.Logger("test").Enabled(t.Context(), log.EnabledParameters{Severity: log.SeverityInfo}) {
		t.Fatal("disabled logger reports enabled")
	}
	if len(handled) != 0 {
		t.Fatalf("disabled SDK reported diagnostics for ignored telemetry config: %v", handled)
	}
	started := time.Now()
	for _, shutdown := range []func(context.Context) error{tp.Shutdown, mp.Shutdown, lp.Shutdown} {
		if err := shutdown(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
	if elapsed := time.Since(started); elapsed > time.Second {
		t.Fatalf("disabled provider shutdown took %v", elapsed)
	}
}

// An invalid OTEL_SDK_DISABLED value warns through the OTEL error handler and
// is treated as false, per the environment variable specification. Repeated
// provider construction with the same invalid value warns once.
func TestSDKDisabledInvalidValueWarns(t *testing.T) {
	t.Setenv("OTEL_RESOURCE_ATTRIBUTES", "")
	previousErrorHandler := apiotel.GetErrorHandler()
	var handled []error
	apiotel.SetErrorHandler(apiotel.ErrorHandlerFunc(func(err error) {
		handled = append(handled, err)
	}))
	t.Cleanup(func() { apiotel.SetErrorHandler(previousErrorHandler) })

	// Warning deduplication state persists for the process, so use fresh
	// invalid values to keep repeated test runs in one binary deterministic.
	stamp := time.Now().UnixNano()
	invalidA := fmt.Sprintf("banana-%d", stamp)
	invalidB := fmt.Sprintf("maybe-%d", stamp)
	for _, tc := range []struct {
		value    string
		disabled bool
		warnings int
	}{
		{value: "true", disabled: true},
		{value: "TRUE", disabled: true},
		{value: "false"},
		{value: "False"},
		{value: ""},
		{value: invalidA, warnings: 1},
		{value: invalidA, warnings: 1},
		{value: invalidB, warnings: 2},
	} {
		t.Setenv("OTEL_SDK_DISABLED", tc.value)
		if got := sdkDisabled(); got != tc.disabled {
			t.Fatalf("sdkDisabled(%q) = %v, want %v", tc.value, got, tc.disabled)
		}
		if len(handled) != tc.warnings {
			t.Fatalf("sdkDisabled(%q) warnings = %v, want %d", tc.value, handled, tc.warnings)
		}
	}
	if !strings.Contains(handled[0].Error(), "OTEL_SDK_DISABLED") || !strings.Contains(handled[0].Error(), invalidA) {
		t.Fatalf("warning does not name the variable and value: %v", handled[0])
	}

	// The full resource path also warns and stays enabled.
	t.Setenv("OTEL_SDK_DISABLED", fmt.Sprintf("perhaps-%d", stamp))
	res, err := InitResource(t.Context(), "service", "version")
	if err != nil || res == nil {
		t.Fatalf("invalid OTEL_SDK_DISABLED resource: resource=%v error=%v", res, err)
	}
	if len(handled) != 3 {
		t.Fatalf("InitResource warnings = %v, want one more", handled)
	}
}
