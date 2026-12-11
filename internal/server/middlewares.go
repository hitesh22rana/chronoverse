package server

import (
	"compress/gzip"
	"context"
	"crypto/subtle"
	"fmt"
	"net/http"
	"strings"

	"github.com/felixge/httpsnoop"
	"go.opentelemetry.io/otel/trace"
	"go.uber.org/zap"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/hitesh22rana/chronoverse/internal/pkg/auth"
	loggerpkg "github.com/hitesh22rana/chronoverse/internal/pkg/logger"
	svcpkg "github.com/hitesh22rana/chronoverse/internal/pkg/svc"
)

// withRequestLoggingMiddleware logs completed HTTP requests. OpenTelemetry
// tracing and metrics are provided by the shared OTEL HTTP handler wrapper.
func (s *Server) withRequestLoggingMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		spanCtx := trace.SpanContextFromContext(r.Context())
		requestLogFields := []zap.Field{
			loggerpkg.TraceContext(r.Context()),
			zap.String("method", r.Method),
			zap.String("path", requestLogPath(r)),
			zap.String("host", r.Host),
			zap.String("remote_addr", r.RemoteAddr),
			zap.String("user_agent", r.UserAgent()),
		}
		if spanCtx.IsValid() {
			requestLogFields = append(requestLogFields,
				zap.String("trace_id", spanCtx.TraceID().String()),
				zap.String("span_id", spanCtx.SpanID().String()),
			)
		}
		log := s.logger.With(requestLogFields...)

		metrics := httpsnoop.CaptureMetrics(next, w, r)

		logFields := []zap.Field{
			zap.Int("status", metrics.Code),
			zap.Duration("duration_ms", metrics.Duration),
			zap.String("duration", metrics.Duration.String()),
		}

		msg := fmt.Sprintf("%s %s", r.Method, requestLogPath(r))
		//nolint:gocritic // This if-else chain is better than a switch statement
		if metrics.Code >= 500 {
			log.Error(msg, logFields...)
		} else if metrics.Code >= 400 {
			log.Warn(msg, logFields...)
		} else {
			log.Info(msg, logFields...)
		}
	})
}

func requestLogPath(r *http.Request) string {
	if r.Pattern != "" {
		return r.Pattern
	}

	return r.URL.Path
}

// withSecurityHeadersMiddleware adds browser security headers to all responses.
func (s *Server) withSecurityHeadersMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Security-Policy", "default-src 'none'; frame-ancestors 'none'")
		w.Header().Set("Referrer-Policy", "no-referrer")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("X-Frame-Options", "DENY")
		if s.hostConfig != nil && s.hostConfig.Secure {
			w.Header().Set("Strict-Transport-Security", "max-age=31536000; includeSubDomains")
		}
		next.ServeHTTP(w, r)
	})
}

// withCORSMiddleware adds CORS headers to all responses.
func (s *Server) withCORSMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		origin := r.Header.Get("Origin")
		if origin != "" {
			if _, ok := s.allowedOrigins[origin]; ok {
				w.Header().Set("Access-Control-Allow-Origin", origin)
				w.Header().Set("Access-Control-Allow-Methods", "GET, POST, PUT, PATCH, DELETE, OPTIONS")
				w.Header().Set("Access-Control-Allow-Headers", "Content-Type, Idempotency-Key, X-CSRF-Token")
				w.Header().Set("Access-Control-Allow-Credentials", "true") // Critical for cookies
				w.Header().Set("Access-Control-Max-Age", "86400")

				if r.Method == http.MethodOptions {
					w.WriteHeader(http.StatusNoContent)
					return
				}
			}
		}
		next.ServeHTTP(w, r)
	})
}

// withCompressionMiddleware adds HTTP gzip compression for JSON responses.
func (s *Server) withCompressionMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodHead || strings.Contains(r.URL.Path, "/logs/raw") || strings.Contains(r.URL.Path, "/events") {
			next.ServeHTTP(w, r)
			return
		}

		if !strings.Contains(r.Header.Get("Accept-Encoding"), "gzip") {
			next.ServeHTTP(w, r)
			return
		}

		gz, _ := gzip.NewWriterLevel(w, gzip.BestSpeed) //nolint:errcheck // BestSpeed is always a valid level.

		// Set Vary header to indicate response varies based on Accept-Encoding
		w.Header().Set("Vary", "Accept-Encoding")

		gzipWriter := &gzipResponseWriter{
			ResponseWriter: w,
			gzipWriter:     gz,
		}

		defer func() {
			if gzipWriter.canWriteBody() {
				_ = gz.Close()
			}
		}()

		next.ServeHTTP(gzipWriter, r)
	})
}

// withAllowedMethodMiddleware is a middleware that only allows specific HTTP methods.
// HEAD is served by GET routes; net/http strips the response body.
// It also limits the request body size for [POST, PUT, PATCH] methods.
func (s *Server) withAllowedMethodMiddleware(allowedMethod string, next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		allowed := r.Method == allowedMethod || (allowedMethod == http.MethodGet && r.Method == http.MethodHead)
		if !allowed {
			allow := allowedMethod
			if allowedMethod == http.MethodGet {
				allow = http.MethodGet + ", " + http.MethodHead
			}
			w.Header().Set("Allow", allow)
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}

		if r.Method == http.MethodPost ||
			r.Method == http.MethodPut ||
			r.Method == http.MethodPatch {
			r.Body = http.MaxBytesReader(w, r.Body, s.validationCfg.RequestBodyLimit)
		}

		next.ServeHTTP(w, r)
	}
}

// withVerifyCSRFMiddleware is a middleware that checks the CSRF token.
func (s *Server) withVerifyCSRFMiddleware(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		csrfCookie, err := r.Cookie(csrfCookieName)
		if err != nil {
			http.Error(w, "csrf token not found", http.StatusBadRequest)
			return
		}
		csrfToken := csrfCookie.Value

		sessionCookie, err := r.Cookie(sessionCookieName)
		if err != nil {
			http.Error(w, "session token not found", http.StatusBadRequest)
			return
		}
		sessionToken := sessionCookie.Value

		if err := verifyCSRFToken(csrfToken, sessionToken, s.validationCfg.CSRFHMACSecret, s.validationCfg.CSRFExpiry); err != nil {
			s.handleError(w, r, err, "failed to verify csrf token")
			return
		}

		// Cookie-to-header bind; cross-site pages can't set headers.
		if subtle.ConstantTimeCompare([]byte(r.Header.Get(csrfHeaderName)), []byte(csrfToken)) != 1 {
			http.Error(w, "csrf mismatch", http.StatusForbidden)
			return
		}

		next.ServeHTTP(w, r)
	}
}

// withVerifySessionMiddleware is a middleware that verifies the attached token.
func (s *Server) withVerifySessionMiddleware(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet || r.Method == http.MethodHead {
			w.Header().Set("Cache-Control", "no-store")
		}
		cookie, err := r.Cookie(sessionCookieName)
		if err != nil {
			http.Error(w, "session not found", http.StatusUnauthorized)
			return
		}
		session := cookie.Value

		authToken, err := s.crypto.Decrypt(session)
		if err != nil {
			http.Error(w, "failed to decrypt session", http.StatusUnauthorized)
			return
		}

		ctx := auth.WithAuthorizationToken(r.Context(), authToken)

		// The cookie holds a server-audience token minted at login/register.
		// Role/audience for downstream calls are re-issued per service below.
		if _, _, err = s.auth.ValidateToken(ctx, svcpkg.Info().GetName()); err != nil && status.Code(err) != codes.DeadlineExceeded {
			http.Error(w, "invalid token", http.StatusUnauthorized)
			return
		}

		var userID string
		if _, err = s.rdb.Get(r.Context(), session, &userID); err != nil {
			// A caller who went away mid-check is not a store outage: the store
			// call fails with the request context error even when Redis is healthy.
			if ctxErr := r.Context().Err(); ctxErr != nil {
				s.handleError(w, r, status.FromContextError(ctxErr).Err(), "failed to verify session")
				return
			}
			// A missing key is a real rejection; a store outage is retryable and
			// must not retire a valid session.
			if status.Code(err) == codes.NotFound {
				http.Error(w, "invalid auth token", http.StatusUnauthorized)
				return
			}
			s.handleError(w, r, status.Errorf(codes.Unavailable, "failed to verify session: %v", err), "session store unavailable")
			return
		}

		ctx = context.WithValue(ctx, sessionKey{}, session)
		ctx = context.WithValue(ctx, userIDKey{}, userID)

		next.ServeHTTP(w, r.WithContext(ctx))
	}
}

// Issues a short-lived JWT for one service; call after session check.
// Redis is the session truth, JWTs expire in 15m.
func (s *Server) withAttachAuthorizationTokenInMetadataHeaderMiddleware(audience string, next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		// Session outlives the token, so re-issue here.
		userID, ok := r.Context().Value(userIDKey{}).(string)
		if !ok {
			http.Error(w, "user ID not found in context", http.StatusUnauthorized)
			return
		}

		ctx := auth.WithRole(r.Context(), auth.RoleUser.String())
		authToken, err := s.auth.IssueToken(ctx, userID, audience)
		if err != nil {
			http.Error(w, "failed to issue token", http.StatusInternalServerError)
			return
		}

		// Forward as bearer metadata.
		ctx = auth.WithAuthorizationTokenInMetadata(ctx, authToken)
		next.ServeHTTP(w, r.WithContext(ctx))
	}
}
