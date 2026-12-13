package api

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"runtime/debug"
	"strconv"
	"strings"
	"sync"
	"time"

	connect "connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connecthttp"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/reflect/protoregistry"

	v1 "github.com/CodeByVoid/guildhall/backend/gen/guildhall/v1"
	"github.com/CodeByVoid/guildhall/backend/gen/guildhall/v1/guildhallv1connect"
	"github.com/CodeByVoid/guildhall/backend/internal/identity"
	"github.com/CodeByVoid/guildhall/backend/internal/limits"
	"github.com/CodeByVoid/guildhall/backend/internal/store"
)

// Default transport and concurrency limits fixed by Master Plan C1 and Dev Plan §2.3.1 / §2.5.
const (
	DefaultMaxBodyBytes       int64 = 4 << 20 // 4 MiB (resource_exhausted/body_too_large)
	DefaultUnaryDeadline            = 10 * time.Second
	DefaultExportDeadline           = 60 * time.Second
	DefaultSyncTestDeadline         = 90 * time.Second
	DefaultHeavyWaitTimeout         = 2 * time.Second
	DefaultMinProtocolVersion       = 1
)

// MaxInflightForProfile returns Master Plan C1's api.max_inflight (64 / 128 / 256).
func MaxInflightForProfile(p limits.Name) int {
	switch p {
	case limits.Standard:
		return 128
	case limits.Plus:
		return 256
	default:
		return 64
	}
}

// HeavyInflightForProfile returns Master Plan C1's api.heavy_inflight (2 / 4 / 8).
func HeavyInflightForProfile(p limits.Name) int {
	switch p {
	case limits.Standard:
		return 4
	case limits.Plus:
		return 8
	default:
		return 2
	}
}

// Config configures the Guild Hall API Server. Zero values use Master Plan C1 defaults.
type Config struct {
	Profile            limits.Name
	MaxInflight        int
	HeavyInflight      int
	HeavyWaitTimeout   time.Duration
	DefaultDeadline    time.Duration
	ExportDeadline     time.Duration
	SyncTestDeadline   time.Duration
	MaxBodyBytes       int64
	MinProtocolVersion int
	ClientUpdateURL    string
	IdempotencyTTL     time.Duration
	ReauthTTL          time.Duration
	ReauthClockSkew    time.Duration
	RateLimit          RateLimitConfig

	// MethodRoles optionally attaches declarative per-procedure role/permission checks via
	// MethodRoleInterceptor. Handlers may still call RequireRole/RequirePermission dynamically.
	MethodRoles map[string]RoleRequirement

	// ThreadMessageProcedures optionally overrides or extends the set of procedures counted against
	// the 10-messages-per-10s-per-thread bucket (always includes ThreadService.SendMessage).
	ThreadMessageProcedures map[string]struct{}
}

func (c Config) withDefaults() Config {
	if c.Profile == "" {
		c.Profile = limits.Lean
	}
	if c.MaxInflight <= 0 {
		c.MaxInflight = MaxInflightForProfile(c.Profile)
	}
	if c.HeavyInflight <= 0 {
		c.HeavyInflight = HeavyInflightForProfile(c.Profile)
	}
	if c.HeavyWaitTimeout <= 0 {
		c.HeavyWaitTimeout = DefaultHeavyWaitTimeout
	}
	if c.DefaultDeadline <= 0 {
		c.DefaultDeadline = DefaultUnaryDeadline
	}
	if c.ExportDeadline <= 0 {
		c.ExportDeadline = DefaultExportDeadline
	}
	if c.SyncTestDeadline <= 0 {
		c.SyncTestDeadline = DefaultSyncTestDeadline
	}
	if c.MaxBodyBytes <= 0 {
		c.MaxBodyBytes = DefaultMaxBodyBytes
	}
	if c.MinProtocolVersion <= 0 {
		c.MinProtocolVersion = DefaultMinProtocolVersion
	}
	if c.IdempotencyTTL <= 0 {
		c.IdempotencyTTL = DefaultIdempotencyTTL
	}
	if c.ReauthTTL <= 0 {
		c.ReauthTTL = DefaultReauthTTL
	}
	if c.ReauthClockSkew <= 0 {
		c.ReauthClockSkew = DefaultReauthClockSkew
	}
	return c
}

// Deps holds the injected ports and HTTP sub-handlers wired into api.Server.
type Deps struct {
	Store       *store.Store
	Idempotency *IdempotencyStore
	Tokens      TokenVerifier
	WallTokens  WallTokenVerifier
	Privacy     PrivacyChecker
	Roles       RoleChecker
	Permissions PermissionChecker
	ReauthKeys  DeviceReauthKeyLoader
	Recovering  func() bool
	Audit       AuditSink
	Metrics     Metrics
	Logger      *slog.Logger
	Now         func() time.Time

	// Optional HTTP sub-handlers mounted alongside /rpc/ on the shared listener mux.
	AuthCallback      http.Handler // /auth/feishu/callback
	BlobHandler       http.Handler // /blob and /blob/
	StreamHandler     http.Handler // /stream
	HealthHandler     http.Handler // /healthz (if nil and Health != nil, built with NewHealthHandler)
	Health            *HealthConfig
	LocalAdminHandler http.Handler         // /local-admin (always wrapped in LocalAdminGuard)
	ExtraRoutes       func(*http.ServeMux) // optional extra routes (/preview/, /downloads/, /diagnostics/report, /updates/, /app/, /wall/)
}

// Server owns the Connect RPC dispatcher mounted at /rpc/, the full middleware/interceptor chain,
// rate limiters, SQLite idempotency store, and HTTP routing helpers.
type Server struct {
	cfg           Config
	deps          Deps
	log           *slog.Logger
	metrics       Metrics
	now           func() time.Time
	limiter       *RateLimiter
	idem          *IdempotencyStore
	inflightSem   chan struct{}
	heavySem      chan struct{}
	threadMsgProc map[string]struct{}
	errWriter     *connecthttp.ErrorWriter

	connectSrv *connect.Server

	mu      sync.Mutex
	sealed  bool
	handler http.Handler
}

// NewServer constructs an api.Server with the full Master Plan C1 interceptor chain.
// Register Connect service handlers via Register or RegisterAuthService before calling Handler().
func NewServer(cfg Config, deps Deps) (*Server, error) {
	c := cfg.withDefaults()
	log := deps.Logger
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	m := deps.Metrics
	if m == nil {
		m = nopMetrics{}
	}
	now := deps.Now
	if now == nil {
		now = time.Now
	}
	rlCfg := c.RateLimit
	if rlCfg.Now == nil {
		rlCfg.Now = now
	}

	idem := deps.Idempotency
	if idem == nil && deps.Store != nil {
		var err error
		idem, err = NewIdempotencyStore(deps.Store, IdempotencyConfig{
			TTL: c.IdempotencyTTL,
			Now: now,
		})
		if err != nil {
			return nil, err
		}
	}
	if deps.ReauthKeys == nil && deps.Store != nil {
		deps.ReauthKeys = NewSQLDeviceReauthKeyLoader(deps.Store)
	}

	threadProcs := map[string]struct{}{
		guildhallv1connect.ThreadServiceSendMessageProcedure: {},
	}
	for p := range c.ThreadMessageProcedures {
		threadProcs[p] = struct{}{}
	}

	s := &Server{
		cfg:           c,
		deps:          deps,
		log:           log,
		metrics:       m,
		now:           now,
		limiter:       NewRateLimiter(rlCfg),
		idem:          idem,
		inflightSem:   make(chan struct{}, c.MaxInflight),
		heavySem:      make(chan struct{}, c.HeavyInflight),
		threadMsgProc: threadProcs,
		errWriter: connecthttp.NewErrorWriter(
			connecthttp.WithCodecs(newDeterministicProtoCodec(), newDeterministicJSONCodec()),
		),
	}

	interceptors := []connect.ServerInterceptor{
		s.recoverCorrelateMetricsErrorInterceptor(),
		s.recoveringGateInterceptor(),
		s.deadlineInterceptor(),
		s.versionGateInterceptor(),
		s.authenticateInterceptor(),
		s.privacyGateInterceptor(),
	}
	if len(c.MethodRoles) > 0 {
		interceptors = append(interceptors, MethodRoleInterceptor(deps.Roles, deps.Permissions, c.MethodRoles))
	}
	interceptors = append(interceptors,
		s.memberRateLimitInterceptor(),
		s.unaryMessageGateInterceptor(),
	)

	s.connectSrv = connect.NewServer(interceptors...)
	return s, nil
}

// Register invokes fn with the underlying *connect.Server to mount generated Connect v2 service
// handlers (e.g. guildhallv1connect.RegisterThreadServiceHandler). Must be called before Handler().
func (s *Server) Register(fn func(*connect.Server)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.sealed {
		panic("api: Register called after Server.Handler() sealed the Connect dispatcher")
	}
	fn(s.connectSrv)
}

// RegisterAuthService registers an AuthServiceHandler (such as identity.NewAuthHandler(svc)).
func (s *Server) RegisterAuthService(h guildhallv1connect.AuthServiceHandler) {
	s.Register(func(cs *connect.Server) {
		guildhallv1connect.RegisterAuthServiceHandler(cs, h)
	})
}

// ConnectServer returns the underlying *connect.Server.
func (s *Server) ConnectServer() *connect.Server { return s.connectSrv }

// IdempotencyStore returns the server's SQLite-backed IdempotencyStore (may be nil if no store was wired).
func (s *Server) IdempotencyStore() *IdempotencyStore { return s.idem }

// RateLimiter returns the server's RateLimiter.
func (s *Server) RateLimiter() *RateLimiter { return s.limiter }

// Handler seals Connect service registration and returns the complete HTTP handler mounting:
//   - /rpc/                Connect unary RPCs (application/proto and application/json)
//   - /healthz             health endpoint (if configured)
//   - /auth/feishu/callback Feishu OAuth callback (if configured)
//   - /blob, /blob/        blob PUT/GET endpoints (if configured)
//   - /stream              WebSocket stream endpoint (if configured)
//   - /local-admin         loopback-only local admin endpoint wrapped with LocalAdminGuard (if configured)
func (s *Server) Handler() http.Handler {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.handler != nil {
		return s.handler
	}
	s.sealed = true

	rpcMux := http.NewServeMux()
	connecthttp.Mount(rpcMux, s.connectSrv,
		connecthttp.WithCodecs(newDeterministicProtoCodec(), newDeterministicJSONCodec()),
		connecthttp.WithReadMaxBytes(int(s.cfg.MaxBodyBytes)),
	)

	root := http.NewServeMux()
	root.Handle("/rpc/", s.rpcHTTPWrapper(http.StripPrefix("/rpc", rpcMux)))

	if s.deps.HealthHandler != nil {
		root.Handle("/healthz", s.deps.HealthHandler)
	} else if s.deps.Health != nil {
		root.Handle("/healthz", NewHealthHandler(*s.deps.Health))
	}
	if s.deps.AuthCallback != nil {
		root.Handle("/auth/feishu/callback", s.deps.AuthCallback)
	}
	if s.deps.BlobHandler != nil {
		root.Handle("/blob", s.deps.BlobHandler)
		root.Handle("/blob/", s.deps.BlobHandler)
	}
	if s.deps.StreamHandler != nil {
		root.Handle("/stream", s.deps.StreamHandler)
	}
	if s.deps.LocalAdminHandler != nil {
		root.Handle("/local-admin", LocalAdminGuard(s.deps.LocalAdminHandler))
		root.Handle("/local-admin/", LocalAdminGuard(s.deps.LocalAdminHandler))
	}
	if s.deps.ExtraRoutes != nil {
		s.deps.ExtraRoutes(root)
	}

	s.handler = root
	return s.handler
}

// rpcHTTPWrapper enforces the 4 MiB HTTP request body limit and ensures X-Request-Id is set even on
// early transport rejections before Connect dispatch.
func (s *Server) rpcHTTPWrapper(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		corrID := SanitizeCorrelationID(r.Header.Get(HeaderRequestID))
		if corrID == "" {
			corrID = GenerateCorrelationID()
			r.Header.Set(HeaderRequestID, corrID)
		}

		if r.ContentLength > s.cfg.MaxBodyBytes {
			w.Header().Set(HeaderRequestID, corrID)
			ce, _ := NormalizeError(ErrBodyTooLarge(s.cfg.MaxBodyBytes), corrID)
			_ = s.errWriter.Write(w, r, ce)
			return
		}
		r.Body = http.MaxBytesReader(w, r.Body, s.cfg.MaxBodyBytes)
		next.ServeHTTP(w, r)
	})
}

// 1. Outermost interceptor: correlation ID, inflight semaphore, panic recovery, error normalization,
// structured logging, Retry-After header, and RPC metrics.
func (s *Server) recoverCorrelateMetricsErrorInterceptor() connect.ServerInterceptor {
	return func(next connect.ServerFunc) connect.ServerFunc {
		return func(ctx context.Context, spec connect.Spec, stream connect.ServerStream) (retErr error) {
			started := s.now()

			var corrID string
			callInfo, hasCallInfo := connect.CallInfoForServerContext(ctx)
			if hasCallInfo {
				corrID = SanitizeCorrelationID(callInfo.RequestHeader().Get(HeaderRequestID))
			}
			if corrID == "" {
				corrID = GenerateCorrelationID()
			}
			if hasCallInfo {
				callInfo.ResponseHeader().Set(HeaderRequestID, corrID)
			}

			reqLog := s.log.With("correlation_id", corrID, "procedure", spec.Procedure)
			ctx = WithCorrelationID(ctx, corrID)
			ctx = WithLogger(ctx, reqLog)

			// Concurrency cap: wait for an inflight slot (Master Plan C1: 64 / 128 / 256).
			select {
			case s.inflightSem <- struct{}{}:
				defer func() { <-s.inflightSem }()
			case <-ctx.Done():
				ce, meta := NormalizeError(ctx.Err(), corrID)
				s.metrics.ObserveRPC(spec.Procedure, meta.Code.String(), s.now().Sub(started))
				return ce
			}

			s.metrics.IncInflight()
			defer s.metrics.DecInflight()

			defer func() {
				if r := recover(); r != nil {
					s.metrics.IncPanic()
					memberID := ""
					if sess, ok := identity.SessionFromContext(ctx); ok {
						memberID = sess.MemberID
					}
					reqLog.Error("rpc panic recovered",
						"member_id", memberID,
						"panic", fmt.Sprint(r),
						"stack", string(debug.Stack()),
					)
					retErr = internalConnectError(corrID, fmt.Errorf("panic: %v", r))
					s.metrics.ObserveRPC(spec.Procedure, connect.CodeInternal.String(), s.now().Sub(started))
					return
				}

				dur := s.now().Sub(started)
				if retErr == nil {
					s.metrics.ObserveRPC(spec.Procedure, "ok", dur)
					reqLog.Debug("rpc ok", "duration_ms", dur.Milliseconds())
					return
				}

				origErr := retErr
				ce, meta := NormalizeError(origErr, corrID)
				if meta.RetryAfterMs > 0 && hasCallInfo {
					callInfo.ResponseHeader().Set(HeaderRetryAfter, RetryAfterSeconds(meta.RetryAfterMs))
				}

				memberID := ""
				if sess, ok := identity.SessionFromContext(ctx); ok {
					memberID = sess.MemberID
				}
				if meta.Internal {
					reqLog.Error("rpc internal error",
						"member_id", memberID,
						"code", meta.Code.String(),
						"duration_ms", dur.Milliseconds(),
						"err", origErr,
					)
				} else {
					reqLog.Warn("rpc error",
						"member_id", memberID,
						"code", meta.Code.String(),
						"reason", meta.Reason,
						"duration_ms", dur.Milliseconds(),
					)
				}
				s.metrics.ObserveRPC(spec.Procedure, meta.Code.String(), dur)
				retErr = ce
			}()

			return next(ctx, spec, stream)
		}
	}
}

// 2. Recovering gate: blocks RPCs with failed_precondition/hub_recovering + Retry-After while
// start-up recovery (Master Plan 11.4) is still running.
func (s *Server) recoveringGateInterceptor() connect.ServerInterceptor {
	return func(next connect.ServerFunc) connect.ServerFunc {
		return func(ctx context.Context, spec connect.Spec, stream connect.ServerStream) error {
			if s.deps.Recovering != nil && s.deps.Recovering() {
				return ErrHubRecovering(time.Second)
			}
			return next(ctx, spec, stream)
		}
	}
}

// 3. Deadline interceptor: applies 10 s default, 60 s export/log, or 90 s sync Test/Check deadline.
func (s *Server) deadlineInterceptor() connect.ServerInterceptor {
	return func(next connect.ServerFunc) connect.ServerFunc {
		return func(ctx context.Context, spec connect.Spec, stream connect.ServerStream) error {
			d := s.cfg.DefaultDeadline
			switch {
			case IsSyncTestOrCheckProcedure(spec.Procedure):
				d = s.cfg.SyncTestDeadline
			case IsLongExportProcedure(spec.Procedure):
				d = s.cfg.ExportDeadline
			}
			if d > 0 {
				var cancel context.CancelFunc
				ctx, cancel = context.WithTimeout(ctx, d)
				defer cancel()
			}
			return next(ctx, spec, stream)
		}
	}
}

// 4. Protocol version gate: rejects clients older than MinProtocolVersion with client_too_old.
func (s *Server) versionGateInterceptor() connect.ServerInterceptor {
	return func(next connect.ServerFunc) connect.ServerFunc {
		return func(ctx context.Context, spec connect.Spec, stream connect.ServerStream) error {
			callInfo, ok := connect.CallInfoForServerContext(ctx)
			if !ok {
				return next(ctx, spec, stream)
			}
			raw := callInfo.RequestHeader().Get(HeaderProtocolVersion)
			if raw == "" {
				raw = callInfo.RequestHeader().Get(HeaderProtocolAlt)
			}
			if raw != "" {
				ver, err := strconv.Atoi(strings.TrimSpace(raw))
				if err != nil || ver < s.cfg.MinProtocolVersion {
					return ErrClientTooOld(s.cfg.ClientUpdateURL)
				}
			}
			return next(ctx, spec, stream)
		}
	}
}

// 5. Authenticate interceptor: skips public RPCs, enforces wall tokens on WallService, and
// verifies member Bearer access tokens via TokenVerifier on all other RPCs.
func (s *Server) authenticateInterceptor() connect.ServerInterceptor {
	return func(next connect.ServerFunc) connect.ServerFunc {
		return func(ctx context.Context, spec connect.Spec, stream connect.ServerStream) error {
			if IsPublicProcedure(spec.Procedure) {
				// AuthService.PairWall accepts either an admin Bearer token (P18 › Walls) or an
				// unauthenticated pre-approved pairing code; attach session when Bearer is present.
				if spec.Procedure == guildhallv1connect.AuthServicePairWallProcedure && s.deps.Tokens != nil {
					if callInfo, ok := connect.CallInfoForServerContext(ctx); ok {
						if tok, ok := identity.ExtractBearerToken(callInfo.RequestHeader().Get("Authorization")); ok {
							sess, err := s.deps.Tokens.VerifyAccessToken(ctx, tok)
							if err != nil {
								s.metrics.IncAuthFailure(authFailureReason(err))
								return err
							}
							ctx = identity.WithSession(ctx, sess)
						}
					}
				}
				return next(ctx, spec, stream)
			}

			var authHeader string
			if callInfo, ok := connect.CallInfoForServerContext(ctx); ok {
				authHeader = callInfo.RequestHeader().Get("Authorization")
			}

			// WallService accepts ONLY wall tokens (Dev Plan §2.2 step 7, Master Plan C1).
			if IsWallProcedure(spec.Procedure) {
				tok, ok := identity.ExtractBearerToken(authHeader)
				if !ok {
					s.metrics.IncAuthFailure(ReasonTokenExpired)
					return ErrUnauthenticated(ReasonTokenExpired, "missing wall bearer token")
				}
				if s.deps.WallTokens == nil {
					s.metrics.IncAuthFailure(ReasonTokenExpired)
					return ErrUnauthenticated(ReasonTokenExpired, "wall token verifier not configured")
				}
				wallSess, err := s.deps.WallTokens.VerifyWallToken(ctx, tok)
				if err != nil {
					s.metrics.IncAuthFailure(authFailureReason(err))
					return err
				}
				ctx = WithWallSession(ctx, wallSess)
				return next(ctx, spec, stream)
			}

			// Already authenticated by an outer wrapper or test helper? Keep it.
			if _, ok := identity.SessionFromContext(ctx); ok {
				return next(ctx, spec, stream)
			}

			tok, ok := identity.ExtractBearerToken(authHeader)
			if !ok {
				s.metrics.IncAuthFailure(ReasonTokenExpired)
				return ErrUnauthenticated(ReasonTokenExpired, "missing bearer token")
			}
			if s.deps.Tokens == nil {
				s.metrics.IncAuthFailure(ReasonTokenExpired)
				return ErrUnauthenticated(ReasonTokenExpired, "token verifier not configured")
			}
			sess, err := s.deps.Tokens.VerifyAccessToken(ctx, tok)
			if err != nil {
				s.metrics.IncAuthFailure(authFailureReason(err))
				return err
			}
			ctx = identity.WithSession(ctx, sess)
			return next(ctx, spec, stream)
		}
	}
}

func authFailureReason(err error) string {
	if r := identity.ReasonOf(err); r != "" {
		return r
	}
	var ae *Error
	if errors.As(err, &ae) && ae.Reason != "" {
		return ae.Reason
	}
	return ReasonTokenExpired
}

// 6. Privacy notice gate: rejects unacknowledged members with failed_precondition/privacy_ack_required
// on all non-exempt RPCs (Dev Plan §2.2 step 8, R38, ADR 0013).
func (s *Server) privacyGateInterceptor() connect.ServerInterceptor {
	return func(next connect.ServerFunc) connect.ServerFunc {
		return func(ctx context.Context, spec connect.Spec, stream connect.ServerStream) error {
			if s.deps.Privacy == nil || IsPrivacyExemptProcedure(spec.Procedure) {
				return next(ctx, spec, stream)
			}
			sess, ok := identity.SessionFromContext(ctx)
			if !ok {
				return next(ctx, spec, stream)
			}
			needsAck, err := s.deps.Privacy.NeedsPrivacyAck(ctx, sess.MemberID)
			if err != nil {
				return fmt.Errorf("api: privacy check for %s: %w", sess.MemberID, err)
			}
			if needsAck {
				s.metrics.IncPrivacyGate()
				return ErrPrivacyAckRequired()
			}
			return next(ctx, spec, stream)
		}
	}
}

// 7. Member / wall / test-check rate limiter (Master Plan 5.5 & C1).
func (s *Server) memberRateLimitInterceptor() connect.ServerInterceptor {
	return func(next connect.ServerFunc) connect.ServerFunc {
		return func(ctx context.Context, spec connect.Spec, stream connect.ServerStream) error {
			if wallSess, ok := WallSessionFromContext(ctx); ok {
				if allowed, retry := s.limiter.AllowWallSnapshot(wallSess.WallID); !allowed {
					s.metrics.IncRateLimited(BucketWallSnapshot)
					return ErrRateLimited(retry)
				}
				return next(ctx, spec, stream)
			}

			sess, ok := identity.SessionFromContext(ctx)
			if !ok {
				return next(ctx, spec, stream)
			}

			if allowed, retry := s.limiter.AllowMemberRPC(sess.MemberID); !allowed {
				s.metrics.IncRateLimited(BucketMemberRPC)
				return ErrRateLimited(retry)
			}
			if IsTestOrCheckProcedure(spec.Procedure) {
				if allowed, retry := s.limiter.AllowTestCheck(sess.MemberID); !allowed {
					s.metrics.IncRateLimited(BucketTests)
					return ErrRateLimited(retry)
				}
			}
			return next(ctx, spec, stream)
		}
	}
}

// 8. Message-aware unary interceptor:
//   - decodes the protobuf request message once via spec.Schema
//   - enforces mobile/H5 client gate (desktop_required)
//   - enforces login-start & per-thread message rate limits (10 messages / 10 s / thread)
//   - enforces mobile/H5 emergency re-authentication (reauth_required)
//   - checks & persists SQLite idempotency (24 h TTL, request hash validation, singleflight)
//   - acquires heavy-query admission semaphore (2/4/8, 2 s wait)
//   - runs the mutation audit hook
func (s *Server) unaryMessageGateInterceptor() connect.ServerInterceptor {
	return func(next connect.ServerFunc) connect.ServerFunc {
		return func(ctx context.Context, spec connect.Spec, stream connect.ServerStream) error {
			if spec.StreamType != connect.StreamTypeUnary {
				return next(ctx, spec, stream)
			}

			inType, outType, hasTypes := resolveUnaryTypes(spec)
			if !hasTypes {
				return next(ctx, spec, stream)
			}

			reqMsg := inType.New().Interface()
			if err := stream.Receive(reqMsg); err != nil {
				return err
			}

			sess, hasSess := identity.SessionFromContext(ctx)

			// Client gate (V6-5, R36): refuse non-allowlisted admin-grade mutations from mobile/H5.
			if hasSess && IsMobileOrH5Client(sess.ClientKind) && IsDesktopOnlyMutation(spec.Procedure, reqMsg) {
				s.metrics.IncDesktopRequired(spec.Procedure)
				return ErrDesktopRequired()
			}

			// Login start rate limit (10 / hour per source device or peer IP).
			if spec.Procedure == guildhallv1connect.AuthServiceStartFeishuLoginProcedure {
				srcKey := loginSourceKey(ctx, reqMsg)
				if allowed, retry := s.limiter.AllowLoginStart(srcKey); !allowed {
					s.metrics.IncRateLimited(BucketLoginStart)
					return ErrRateLimited(retry)
				}
			}

			// Per-thread message rate limit (10 messages / 10 s / (member, thread), Master Plan 5.5).
			if _, isThreadMsg := s.threadMsgProc[spec.Procedure]; isThreadMsg && hasSess {
				if threadID := extractThreadID(reqMsg); threadID != "" {
					if allowed, retry := s.limiter.AllowThreadMessage(sess.MemberID, threadID); !allowed {
						s.metrics.IncRateLimited(BucketThreadMessage)
						return ErrRateLimited(retry)
					}
				}
			}

			idemKey := extractIdempotencyKey(ctx, reqMsg)

			// Mobile / H5 emergency-action re-authentication gate (Dev Plan §2.2 step 9, R36).
			if hasSess && IsMobileOrH5Client(sess.ClientKind) && RequiresReauthOnMobileOrH5(spec.Procedure) {
				reauth := extractReauth(reqMsg)
				proof, err := VerifyEmergencyReauth(ctx, ReauthVerifierConfig{
					KeyLoader: s.deps.ReauthKeys,
					TTL:       s.cfg.ReauthTTL,
					ClockSkew: s.cfg.ReauthClockSkew,
					Now:       s.now,
				}, sess, spec.Procedure, idemKey, reauth)
				if err != nil {
					s.metrics.IncReauth(string(sess.ClientKind), spec.Procedure, "denied")
					return err
				}
				s.metrics.IncReauth(string(sess.ClientKind), spec.Procedure, "ok")
				if IsEmergencyAction(spec.Procedure) {
					s.metrics.IncEmergencyAction(procedureMethodName(spec.Procedure), string(sess.ClientKind))
				}
				ctx = WithReauthProof(ctx, proof)
			}

			// Heavy-query admission semaphore (Master Plan C1: 2 / 4 / 8, 2 s wait).
			if IsHeavyQuery(spec.Procedure) {
				timer := time.NewTimer(s.cfg.HeavyWaitTimeout)
				select {
				case s.heavySem <- struct{}{}:
					timer.Stop()
					defer func() { <-s.heavySem }()
				case <-timer.C:
					s.metrics.IncRateLimited(BucketHeavyQuery)
					return ErrRateLimited(time.Second)
				case <-ctx.Done():
					timer.Stop()
					return ctx.Err()
				}
			}

			// Idempotency check & singleflight guard (SQLite table `idempotency`, 24 h TTL).
			var idemHandle *IdempotencyHandle
			if idemKey != "" && s.idem != nil {
				actorScope := "anonymous"
				if hasSess {
					actorScope = sess.MemberID
				}
				reqHash, err := HashProtoRequest(reqMsg)
				if err != nil {
					return err
				}
				compKey := CompositeKey(actorScope, spec.Procedure, idemKey)
				release, err := s.idem.AcquireKey(ctx, compKey)
				if err != nil {
					return err
				}
				defer release()

				status, storedBytes, err := s.idem.Lookup(ctx, actorScope, spec.Procedure, idemKey, reqHash)
				if err != nil {
					return err
				}
				switch status {
				case IdemHit:
					s.metrics.IncIdempotentHit()
					respMsg := outType.New().Interface()
					if err := proto.Unmarshal(storedBytes, respMsg); err != nil {
						return fmt.Errorf("api: unmarshal cached idempotency response: %w", err)
					}
					return stream.Send(respMsg)
				case IdemMismatch:
					return ErrInvalidArgument("", "idempotency_key reused with different request payload")
				case IdemMiss:
					idemHandle = &IdempotencyHandle{
						store:     s.idem,
						memberID:  actorScope,
						procedure: spec.Procedure,
						idemKey:   idemKey,
						reqHash:   reqHash,
					}
					ctx = withIdempotencyHandle(ctx, idemHandle)
				}
			}

			ctx, auditSkip := withAuditSkipSlot(ctx)
			wrapped := &unaryInterceptStream{
				ServerStream: stream,
				ctx:          ctx,
				reqMsg:       reqMsg,
				idemHandle:   idemHandle,
			}

			err := next(ctx, spec, wrapped)

			// Audit hook for mutations (Master Plan C1).
			if s.deps.Audit != nil && hasSess && !auditSkip.skipped.Load() && !IsReadMethodName(spec.Procedure) {
				s.recordMutationAudit(ctx, sess, spec.Procedure, err)
			}

			return err
		}
	}
}

func (s *Server) recordMutationAudit(ctx context.Context, sess identity.Session, procedure string, callErr error) {
	resultCode := "ok"
	if callErr != nil {
		_, meta := NormalizeError(callErr, CorrelationIDFromContext(ctx))
		resultCode = meta.Code.String()
	}
	details := map[string]any{
		"procedure":      procedure,
		"result":         resultCode,
		"correlation_id": CorrelationIDFromContext(ctx),
		"client_kind":    string(sess.ClientKind),
		"device_id":      sess.DeviceID,
	}
	if proof, ok := ReauthProofFromContext(ctx); ok {
		details["reauth"] = map[string]any{
			"method": proof.Method,
			"at":     proof.At.UTC().UnixMilli(),
		}
	}
	if err := s.deps.Audit.Record(ctx, AuditEvent{
		Actor:   sess.MemberID,
		Action:  "rpc." + procedureMethodName(procedure),
		Target:  procedure,
		Details: details,
		At:      s.now().UTC(),
	}); err != nil {
		LoggerFromContext(ctx).Warn("api: mutation audit hook failed", "err", err)
	}
}

type unaryInterceptStream struct {
	connect.ServerStream
	ctx        context.Context
	reqMsg     proto.Message
	received   bool
	idemHandle *IdempotencyHandle
}

func (u *unaryInterceptStream) Receive(dst any) error {
	if u.received {
		return errors.New("api: Receive called more than once on unary RPC")
	}
	u.received = true
	dstMsg, ok := dst.(proto.Message)
	if !ok {
		return errors.New("api: destination is not a proto.Message")
	}
	proto.Reset(dstMsg)
	proto.Merge(dstMsg, u.reqMsg)
	return nil
}

func (u *unaryInterceptStream) Send(msg any) error {
	if u.idemHandle != nil && !u.idemHandle.wasSaved() {
		respMsg, ok := msg.(proto.Message)
		if !ok {
			return errors.New("api: response is not a proto.Message")
		}
		if err := u.idemHandle.store.Save(
			u.ctx,
			u.idemHandle.memberID,
			u.idemHandle.procedure,
			u.idemHandle.idemKey,
			u.idemHandle.reqHash,
			respMsg,
		); err != nil {
			return err
		}
		u.idemHandle.saved.Store(true)
	}
	return u.ServerStream.Send(msg)
}

func resolveUnaryTypes(spec connect.Spec) (protoreflect.MessageType, protoreflect.MessageType, bool) {
	md, ok := spec.Schema.(protoreflect.MethodDescriptor)
	if !ok || md == nil {
		return nil, nil, false
	}
	inType, err := protoregistry.GlobalTypes.FindMessageByName(md.Input().FullName())
	if err != nil {
		return nil, nil, false
	}
	outType, err := protoregistry.GlobalTypes.FindMessageByName(md.Output().FullName())
	if err != nil {
		return nil, nil, false
	}
	return inType, outType, true
}

func extractIdempotencyKey(ctx context.Context, msg proto.Message) string {
	type idempGetter interface {
		GetIdempotencyKey() string
	}
	if g, ok := msg.(idempGetter); ok {
		if k := strings.TrimSpace(g.GetIdempotencyKey()); k != "" {
			return k
		}
	}
	if callInfo, ok := connect.CallInfoForServerContext(ctx); ok {
		if k := strings.TrimSpace(callInfo.RequestHeader().Get(HeaderIdempotencyKey)); k != "" {
			return k
		}
	}
	return ""
}

func extractReauth(msg proto.Message) *v1.Reauth {
	type reauthGetter interface {
		GetReauth() *v1.Reauth
	}
	if g, ok := msg.(reauthGetter); ok {
		return g.GetReauth()
	}
	return nil
}

func extractThreadID(msg proto.Message) string {
	type threadGetter interface {
		GetThread() string
	}
	if g, ok := msg.(threadGetter); ok {
		if t := strings.TrimSpace(g.GetThread()); t != "" {
			return t
		}
	}
	type threadIDGetter interface {
		GetThreadId() string
	}
	if g, ok := msg.(threadIDGetter); ok {
		if t := strings.TrimSpace(g.GetThreadId()); t != "" {
			return t
		}
	}
	return ""
}

func loginSourceKey(ctx context.Context, msg proto.Message) string {
	if req, ok := msg.(*v1.StartFeishuLoginRequest); ok {
		if id := strings.TrimSpace(req.GetDeviceId()); id != "" {
			return "dev:" + id
		}
	}
	if callInfo, ok := connect.CallInfoForServerContext(ctx); ok && callInfo.PeerAddr != "" {
		host, _, err := net.SplitHostPort(callInfo.PeerAddr)
		if err == nil && host != "" {
			return "ip:" + host
		}
		return "ip:" + callInfo.PeerAddr
	}
	return "unknown"
}
