package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"log/slog"
	"net/http"
	"sync/atomic"
	"time"
)

// reqInfoKey carries per-request fields that downstream handlers
// populate for the logging middleware to read after ServeHTTP returns
// (e.g. the routed model name, which isn't known until Route() runs).
type reqInfoKey struct{}

type reqInfo struct {
	model           string
	requestID       string
	endpoint        string
	stream          bool
	backend         string
	backendKind     string
	outcome         string
	attempts        int
	tokenAccounting *TokenAccounting
}

var requestIDFallback atomic.Uint64

func newRequestID() string {
	var b [16]byte
	if _, err := rand.Read(b[:]); err == nil {
		return hex.EncodeToString(b[:])
	}
	return fmt.Sprintf("%x-%x", time.Now().UnixNano(), requestIDFallback.Add(1))
}

func reqInfoFrom(ctx context.Context) *reqInfo {
	v, _ := ctx.Value(reqInfoKey{}).(*reqInfo)
	return v
}

// SetRequestModel records the routed model on the request context so
// LoggingMiddleware can include it in the access log. No-op if the
// context wasn't initialised by LoggingMiddleware.
func SetRequestModel(ctx context.Context, model string) {
	if info := reqInfoFrom(ctx); info != nil {
		info.model = model
	}
}

func SetRequestEndpoint(ctx context.Context, endpoint string) {
	if info := reqInfoFrom(ctx); info != nil {
		info.endpoint = endpoint
	}
}

func SetRequestStream(ctx context.Context, stream bool) {
	if info := reqInfoFrom(ctx); info != nil {
		info.stream = stream
	}
}

func SetRequestOutcome(ctx context.Context, outcome string) {
	if info := reqInfoFrom(ctx); info != nil {
		info.outcome = outcome
	}
}

func SetRequestTokenAccounting(ctx context.Context, acct *TokenAccounting) {
	if info := reqInfoFrom(ctx); info != nil {
		info.tokenAccounting = acct
	}
}

func noteRequestAttempt(ctx context.Context, backend, kind string) {
	if info := reqInfoFrom(ctx); info != nil {
		info.attempts++
		info.backend = backend
		info.backendKind = normalizeBackendKind(kind)
	}
}

func requestAttempts(ctx context.Context) int {
	if info := reqInfoFrom(ctx); info != nil {
		return info.attempts
	}
	return 0
}

func requestLastBackend(ctx context.Context) (string, string) {
	if info := reqInfoFrom(ctx); info != nil {
		return info.backend, info.backendKind
	}
	return "", BackendKindUnknown
}

// statusWriter wraps http.ResponseWriter to capture status code and
// bytes written for logging. Implements Unwrap so that
// http.NewResponseController can reach the underlying Flusher (needed
// for streaming).
type statusWriter struct {
	http.ResponseWriter
	status int
	bytes  int64
}

func (w *statusWriter) WriteHeader(code int) {
	w.status = code
	w.ResponseWriter.WriteHeader(code)
}

func (w *statusWriter) Write(p []byte) (int, error) {
	if w.status == 0 {
		w.status = http.StatusOK
	}
	n, err := w.ResponseWriter.Write(p)
	w.bytes += int64(n)
	return n, err
}

func (w *statusWriter) Unwrap() http.ResponseWriter {
	return w.ResponseWriter
}

// LoggingMiddleware logs one structured record per request: method,
// path, status, duration, bytes out, X-User-Id and X-User-Groups (if
// present), and remote addr. Logger may be nil to use slog.Default().
func LoggingMiddleware(logger *slog.Logger, next http.Handler) http.Handler {
	if logger == nil {
		logger = slog.Default()
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		sw := &statusWriter{ResponseWriter: w}
		info := &reqInfo{requestID: newRequestID()}
		r = r.WithContext(context.WithValue(r.Context(), reqInfoKey{}, info))
		next.ServeHTTP(sw, r)
		attrs := []slog.Attr{
			slog.String("method", r.Method),
			slog.String("path", r.URL.Path),
			slog.Int("status", sw.status),
			slog.Int64("duration_ms", time.Since(start).Milliseconds()),
			slog.Int64("bytes_out", sw.bytes),
			slog.String("user", r.Header.Get("X-User-Id")),
			slog.String("groups", r.Header.Get("X-User-Groups")),
			slog.String("remote", r.RemoteAddr),
			slog.String("model", info.model),
			slog.String("request_id", info.requestID),
			slog.String("endpoint", info.endpoint),
			slog.Bool("stream", info.stream),
			slog.String("backend", info.backend),
			slog.String("backend_kind", info.backendKind),
			slog.String("outcome", info.outcome),
			slog.Int("attempts", info.attempts),
		}
		if info.tokenAccounting != nil {
			attrs = append(attrs, slog.Any("token_accounting", info.tokenAccounting))
		}
		logger.LogAttrs(r.Context(), slog.LevelInfo, "request", attrs...)
	})
}
