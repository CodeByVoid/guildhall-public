package api

import (
	"context"
	"log/slog"
	"strings"
	"sync/atomic"
	"time"

	"github.com/oklog/ulid/v2"
)

// Standard HTTP headers used by Guild Hall's API surface.
const (
	HeaderRequestID       = "X-Request-Id"
	HeaderProtocolVersion = "X-Guildhall-Protocol-Version"
	HeaderProtocolAlt     = "Guildhall-Protocol-Version"
	HeaderIdempotencyKey  = "X-Idempotency-Key"
	HeaderRetryAfter      = "Retry-After"
)

type (
	corrIDCtxKey    struct{}
	loggerCtxKey    struct{}
	wallSessCtxKey  struct{}
	reauthCtxKey    struct{}
	auditSkipCtxKey struct{}
)

// GenerateCorrelationID produces a new prefixed ULID correlation identifier (`req_<ulid>`).
func GenerateCorrelationID() string {
	return "req_" + ulid.Make().String()
}

// SanitizeCorrelationID validates an incoming X-Request-Id header value. If empty, too long, or
// containing control/whitespace characters, it returns "" so the server generates a fresh req_ ULID.
func SanitizeCorrelationID(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" || len(s) > 128 {
		return ""
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c <= 0x20 || c >= 0x7f {
			return ""
		}
	}
	return s
}

// WithCorrelationID attaches a request correlation ID to ctx.
func WithCorrelationID(ctx context.Context, id string) context.Context {
	return context.WithValue(ctx, corrIDCtxKey{}, id)
}

// CorrelationIDFromContext retrieves the request correlation ID attached to ctx.
func CorrelationIDFromContext(ctx context.Context) string {
	if id, ok := ctx.Value(corrIDCtxKey{}).(string); ok {
		return id
	}
	return ""
}

// WithLogger attaches a request-scoped structured logger to ctx.
func WithLogger(ctx context.Context, log *slog.Logger) context.Context {
	return context.WithValue(ctx, loggerCtxKey{}, log)
}

// LoggerFromContext returns the request-scoped logger attached to ctx, or slog.Default().
func LoggerFromContext(ctx context.Context) *slog.Logger {
	if log, ok := ctx.Value(loggerCtxKey{}).(*slog.Logger); ok && log != nil {
		return log
	}
	return slog.Default()
}

// WallSession describes a verified TV wall device token (Dev Plan §2.2 step 7).
type WallSession struct {
	WallID string
	Name   string
	Scope  string
	Mode   string
}

// WithWallSession attaches a verified WallSession to ctx.
func WithWallSession(ctx context.Context, sess WallSession) context.Context {
	return context.WithValue(ctx, wallSessCtxKey{}, sess)
}

// WallSessionFromContext retrieves the verified WallSession attached to ctx.
func WallSessionFromContext(ctx context.Context) (WallSession, bool) {
	sess, ok := ctx.Value(wallSessCtxKey{}).(WallSession)
	return sess, ok
}

// ReauthProof records verified emergency-action re-authentication metadata for audit entries (R36).
type ReauthProof struct {
	Method string // "device_key" (iOS/iPadOS/Android) or "feishu" (H5)
	At     time.Time
}

// WithReauthProof attaches verified emergency re-authentication proof metadata to ctx.
func WithReauthProof(ctx context.Context, proof ReauthProof) context.Context {
	return context.WithValue(ctx, reauthCtxKey{}, proof)
}

// ReauthProofFromContext returns the verified ReauthProof attached to ctx, if any.
func ReauthProofFromContext(ctx context.Context) (ReauthProof, bool) {
	p, ok := ctx.Value(reauthCtxKey{}).(ReauthProof)
	return p, ok
}

type auditSkipFlag struct {
	skipped atomic.Bool
}

func withAuditSkipSlot(ctx context.Context) (context.Context, *auditSkipFlag) {
	flag := &auditSkipFlag{}
	return context.WithValue(ctx, auditSkipCtxKey{}, flag), flag
}

// MarkAuditRecorded tells the API mutation audit hook that the handler already wrote its own
// domain audit record inside its store transaction, preventing duplicate audit rows.
func MarkAuditRecorded(ctx context.Context) {
	if flag, ok := ctx.Value(auditSkipCtxKey{}).(*auditSkipFlag); ok && flag != nil {
		flag.skipped.Store(true)
	}
}
