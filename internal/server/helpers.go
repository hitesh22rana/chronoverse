package server

import (
	"compress/gzip"
	"context"
	"net/http"
	"slices"
	"strings"
	"time"

	"go.opentelemetry.io/otel/trace"
	"go.uber.org/zap"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	jobsmodel "github.com/hitesh22rana/chronoverse/internal/model/jobs"
	workflowsmodel "github.com/hitesh22rana/chronoverse/internal/model/workflows"
	"github.com/hitesh22rana/chronoverse/internal/pkg/idempotency"
	loggerpkg "github.com/hitesh22rana/chronoverse/internal/pkg/logger"
	jobspb "github.com/hitesh22rana/chronoverse/pkg/proto/go/jobs"
)

const (
	cookieSameSiteLax     = "LAX"
	cookieSameSiteStrict  = "STRICT"
	cookieSameSiteNone    = "NONE"
	urlSchemeHTTPS        = "https"
	contentTypeJSON       = "application/json"
	logStreamStderr       = "stderr"
	serverShutdownTimeout = 10 * time.Second
	csrfCookieName        = "csrf"
	sessionCookieName     = "session"
	csrfHeaderName        = "X-CSRF-Token"
	idempotencyKeyHeader  = "Idempotency-Key"
	logStreamStdout       = "stdout"
	workflowKindHeartbeat = "HEARTBEAT"
	workflowKindContainer = "CONTAINER"
)

var (
	validKinds = []string{
		workflowKindHeartbeat,
		workflowKindContainer,
	}
	validBuildStatuses = []string{
		workflowsmodel.WorkflowBuildStatusQueued.ToString(),
		workflowsmodel.WorkflowBuildStatusStarted.ToString(),
		workflowsmodel.WorkflowBuildStatusCompleted.ToString(),
		workflowsmodel.WorkflowBuildStatusFailed.ToString(),
		workflowsmodel.WorkflowBuildStatusCanceled.ToString(),
	}
	validJobStatuses = []string{
		jobsmodel.JobStatusPending.ToString(),
		jobsmodel.JobStatusQueued.ToString(),
		jobsmodel.JobStatusRunning.ToString(),
		jobsmodel.JobStatusCompleted.ToString(),
		jobsmodel.JobStatusFailed.ToString(),
		jobsmodel.JobStatusCanceled.ToString(),
	}
	validJobTriggers = []string{
		jobsmodel.JobTriggerAutomatic.ToString(),
		jobsmodel.JobTriggerManual.ToString(),
	}
	terminalJobStatuses = []string{
		jobsmodel.JobStatusCompleted.ToString(),
		jobsmodel.JobStatusFailed.ToString(),
		jobsmodel.JobStatusCanceled.ToString(),
	}
)

// sessionKey is the key used to store the session in the context.
type sessionKey struct{}

// userIDKey is the key used to store the user ID in the context.
type userIDKey struct{}

func idempotencyKeyFromHeader(r *http.Request) (string, bool) {
	key := r.Header.Get(idempotencyKeyHeader)
	return key, key != ""
}

// decodeJSONRequest rejects non-JSON bodies before parsing. Requiring
// application/json forces a CORS preflight on cross-site browser requests,
// which the allowlist denies, blocking login CSRF via simple text/plain forms.
func decodeJSONRequest(r *http.Request, destination any) error {
	contentType := strings.ToLower(strings.TrimSpace(strings.Split(r.Header.Get("Content-Type"), ";")[0]))
	if contentType != contentTypeJSON {
		return status.Error(codes.InvalidArgument, "content-type must be application/json")
	}
	return idempotency.DecodeUniqueJSON(r.Body, destination)
}

// sessionFromContext returns the session from the context.
func sessionFromContext(ctx context.Context) (string, error) {
	session, ok := ctx.Value(sessionKey{}).(string)
	if !ok {
		return "", status.Error(codes.FailedPrecondition, "session not found in context")
	}

	return session, nil
}

// Host-only cookie unless CookieDomain is set for subdomain sharing.
// csrf is JS-readable for header echo, session stays HttpOnly.
func setCookie(
	w http.ResponseWriter,
	name,
	value,
	cookieDomain string,
	secure,
	httpOnly bool,
	expires time.Duration,
	sameSite http.SameSite,
) {
	cookie := &http.Cookie{ //nolint:gosec // Secure is configurable so local HTTP development remains supported.
		Name:     name,
		Value:    value,
		Path:     "/",
		Domain:   cookieDomain,
		HttpOnly: httpOnly,
		Secure:   secure,
		MaxAge:   int(expires.Seconds()),
		SameSite: sameSite,
	}
	if expires < 0 {
		cookie.MaxAge = -1
		cookie.Expires = time.Unix(0, 0).UTC()
	}

	http.SetCookie(w, cookie)
}

// grpcToHTTPStatus maps gRPC codes to HTTP statuses. codes.OK is absent on
// purpose: like the switch it replaces, OK and unmapped codes write nothing.
var grpcToHTTPStatus = map[codes.Code]int{
	codes.Unauthenticated:    http.StatusUnauthorized,
	codes.PermissionDenied:   http.StatusForbidden,
	codes.NotFound:           http.StatusNotFound,
	codes.AlreadyExists:      http.StatusConflict,
	codes.Aborted:            http.StatusConflict,
	codes.InvalidArgument:    http.StatusBadRequest,
	codes.Unimplemented:      http.StatusNotImplemented,
	codes.Unavailable:        http.StatusServiceUnavailable,
	codes.FailedPrecondition: http.StatusPreconditionFailed,
	codes.ResourceExhausted:  http.StatusTooManyRequests,
	codes.Canceled:           http.StatusRequestTimeout,
	codes.DeadlineExceeded:   http.StatusGatewayTimeout,
	codes.Internal:           http.StatusInternalServerError,
	codes.DataLoss:           http.StatusInternalServerError,
	codes.OutOfRange:         http.StatusInternalServerError,
	codes.Unknown:            http.StatusInternalServerError,
}

func handleError(w http.ResponseWriter, err error, message ...string) {
	msg := err.Error()
	if len(message) > 0 {
		msg = strings.Join(message, " ")
	}

	code := status.Code(err)
	httpStatus, ok := grpcToHTTPStatus[code]
	if !ok {
		return
	}
	http.Error(w, msg, httpStatus)
}

// handleError keeps upstream detail out of the response while recording the
// mapped server failure with its trace context for diagnosis.
func (s *Server) handleError(w http.ResponseWriter, r *http.Request, err error, message ...string) {
	httpStatus, mapped := grpcToHTTPStatus[status.Code(err)]
	if mapped && httpStatus >= http.StatusInternalServerError && s.logger != nil {
		s.logger.Error("request failed", errorLogFields(r, httpStatus, err, message)...)
	}
	handleError(w, err, message...)
}

// errorLogFields collects the diagnostic fields for a mapped server error,
// adding trace context when the request carries a valid span.
func errorLogFields(r *http.Request, httpStatus int, err error, message []string) []zap.Field {
	fields := []zap.Field{zap.Error(err), zap.Int("status", httpStatus)}
	if len(message) > 0 {
		fields = append(fields, zap.String("message", strings.Join(message, " ")))
	}
	if r == nil {
		return fields
	}

	if spanCtx := trace.SpanContextFromContext(r.Context()); spanCtx.IsValid() {
		fields = append(fields,
			zap.String("trace_id", spanCtx.TraceID().String()),
			zap.String("span_id", spanCtx.SpanID().String()),
		)
	}
	return append(fields, loggerpkg.TraceContext(r.Context()))
}

// gzipResponseWriter combines gzip compression with status code capture.
type gzipResponseWriter struct {
	http.ResponseWriter
	gzipWriter *gzip.Writer
	status     int
}

func (w *gzipResponseWriter) WriteHeader(statusCode int) {
	if w.status != 0 {
		return
	}
	if statusCode >= 100 && statusCode < 200 && statusCode != http.StatusSwitchingProtocols {
		w.ResponseWriter.WriteHeader(statusCode)
		return
	}
	w.status = statusCode
	if w.canWriteBody() {
		w.Header().Set("Content-Encoding", "gzip")
		w.Header().Del("Content-Length")
	}
	w.ResponseWriter.WriteHeader(statusCode)
}

func (w *gzipResponseWriter) Write(b []byte) (int, error) {
	if w.status == 0 {
		w.WriteHeader(http.StatusOK)
	}
	if !w.canWriteBody() {
		return w.ResponseWriter.Write(b)
	}
	return w.gzipWriter.Write(b)
}

func (w *gzipResponseWriter) canWriteBody() bool {
	return w.status >= 200 && w.status != http.StatusNoContent && w.status != http.StatusNotModified
}

// isValidValue reports whether value belongs to the valid set.
func isValidValue(value string, valid []string) bool {
	return slices.Contains(valid, value)
}

// isValidKind checks if the given kind is valid.
func isValidKind(kind string) bool {
	return isValidValue(kind, validKinds)
}

// isValidBuildStatus checks if the given build status is valid.
func isValidBuildStatus(buildStatus string) bool {
	return isValidValue(buildStatus, validBuildStatuses)
}

// isValidJobStatus checks if the given job status is valid.
func isValidJobStatus(status string) bool {
	return isValidValue(status, validJobStatuses)
}

// isValidJobTrigger checks if the given job trigger is valid.
func isValidJobTrigger(trigger string) bool {
	return isValidValue(trigger, validJobTriggers)
}

// getJobLogsStreamType returns the joblogs stream type.
func getJobLogsStreamType(stream string) (jobspb.LogStream, error) {
	switch stream {
	case logStreamStdout:
		return jobspb.LogStream_LOG_STREAM_STDOUT, nil
	case logStreamStderr:
		return jobspb.LogStream_LOG_STREAM_STDERR, nil
	case "":
		return jobspb.LogStream_LOG_STREAM_ALL, nil
	default:
		return jobspb.LogStream_LOG_STREAM_UNSPECIFIED, status.Errorf(codes.InvalidArgument, "invalid log stream type")
	}
}

// isTerminalJobStatus checks if the given job status is terminal(will no longer change).
func isTerminalJobStatus(status string) bool {
	return isValidValue(status, terminalJobStatuses)
}

// requestUserID applies the shared authenticated-user validation for HTTP handlers.
func requestUserID(w http.ResponseWriter, r *http.Request) (string, bool) {
	userID, ok := r.Context().Value(userIDKey{}).(string)
	if !ok || userID == "" {
		http.Error(w, "user ID not found", http.StatusBadRequest)
		return "", false
	}
	return userID, true
}
