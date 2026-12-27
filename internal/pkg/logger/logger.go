package logger

import (
	"context"
	"os"

	"go.opentelemetry.io/contrib/bridges/otelzap"
	"go.opentelemetry.io/otel/log"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
)

// loggerKey is the key for the logger in the context.
type loggerKey struct{}

// FromContext extracts the logger from the context.
func FromContext(ctx context.Context) *zap.Logger {
	value := ctx.Value(loggerKey{})
	if value == nil {
		return zap.NewNop()
	}

	logger, ok := value.(*zap.Logger)
	if !ok {
		return zap.NewNop()
	}

	return logger
}

// Init initializes a new logger bridging to the given OTEL logger provider
// (SDK or no-op) and sets it in the context.
func Init(ctx context.Context, serviceName string, lp log.LoggerProvider) (context.Context, *zap.Logger) {
	logger := zap.New(
		zapcore.NewTee(
			zapcore.NewCore(zapcore.NewJSONEncoder(zap.NewProductionEncoderConfig()), zapcore.AddSync(os.Stdout), zapcore.InfoLevel),
			otelzap.NewCore(serviceName, otelzap.WithLoggerProvider(lp)),
		),
	)

	return context.WithValue(ctx, loggerKey{}, logger), logger
}

// TraceContext supplies correlation to the OTEL bridge without encoding context values.
func TraceContext(ctx context.Context) zap.Field {
	return zap.Field{Type: zapcore.SkipType, Interface: ctx}
}
