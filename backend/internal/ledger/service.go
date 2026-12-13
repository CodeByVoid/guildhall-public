package ledger

import (
	"context"
	"crypto/rand"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync/atomic"
	"time"

	"github.com/oklog/ulid/v2"

	v1 "github.com/CodeByVoid/guildhall/backend/gen/guildhall/v1"
	"github.com/CodeByVoid/guildhall/backend/internal/identity"
	"github.com/CodeByVoid/guildhall/backend/internal/settings"
	"github.com/CodeByVoid/guildhall/backend/internal/store"
)

// Service implements daily logs, usage/active-time ledger, prompt retention sweeping,
// P3 merged-PR test reports, P10 Unlimited-by-default budgets, P13 kill switch, and P14 retention.
type Service struct {
	store     *store.Store
	settings  *settings.Registry
	audit     TxAuditSink
	roles     RoleResolver
	verifier  TokenVerifier
	pub       Publisher
	blobs     BlobWriter
	metrics   Metrics
	onKS      KillSwitchHook
	bucketMin int
	now       func() time.Time
	logger    *slog.Logger

	ksCache atomic.Pointer[KillSwitchStatus]
}

// New creates a ledger Service backed by SQLite store st and hub settings registry reg.
// On start it primes the in-memory kill-switch cache from reg (`settings.Get[settings.KillSwitchConfig]`).
func New(st *store.Store, reg *settings.Registry, opts Options) (*Service, error) {
	if st == nil {
		return nil, errors.New("ledger: store is required")
	}
	if reg == nil {
		return nil, errors.New("ledger: settings registry is required")
	}
	auditSink := opts.Audit
	if auditSink == nil && opts.AuditLog != nil {
		auditSink = NewAuditLogAdapter(opts.AuditLog)
	}
	nowFn := opts.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	logger := opts.Logger
	if logger == nil {
		logger = slog.New(slog.DiscardHandler)
	}
	bucketMin := opts.BucketMinutes
	if bucketMin <= 0 {
		bucketMin = DefaultBucketMinutes
	}

	s := &Service{
		store:     st,
		settings:  reg,
		audit:     auditSink,
		roles:     opts.Roles,
		verifier:  opts.Verifier,
		pub:       opts.Publisher,
		blobs:     opts.Blobs,
		metrics:   opts.Metrics,
		onKS:      opts.OnKillSwitchChanged,
		bucketMin: bucketMin,
		now:       nowFn,
		logger:    logger,
	}

	// Prime kill-switch cache from settings registry so zero-arg intake checkers reflect persisted state immediately.
	ksCfg, err := settings.Get[settings.KillSwitchConfig](context.Background(), reg, settings.KeyKillSwitch)
	if err != nil {
		return nil, fmt.Errorf("ledger: load initial kill_switch setting: %w", err)
	}
	stKS := killSwitchFromConfig(ksCfg)
	s.ksCache.Store(&stKS)

	return s, nil
}

// GetRetention returns the P14 retention summary from the hub settings registry
// (Dev Plan §2.3 SettingsService.GetRetention, Master Plan 2.1 P14).
func (s *Service) GetRetention(ctx context.Context) (*v1.GetRetentionResponse, error) {
	return s.settings.GetRetention(ctx)
}

// RetentionRules returns the typed P14 retention rules from the hub settings registry.
func (s *Service) RetentionRules(ctx context.Context) ([]settings.RetentionRule, error) {
	return s.settings.RetentionRules(ctx)
}

func (s *Service) newPrefixedULID(prefix string, at time.Time) string {
	if at.IsZero() {
		at = s.now()
	}
	id, err := ulid.New(ulid.Timestamp(at.UTC()), rand.Reader)
	if err != nil {
		return prefix + ulid.Make().String()
	}
	return prefix + id.String()
}

func parseULIDTimestampMs(id, prefix, fallbackDay string) int64 {
	raw := strings.TrimPrefix(id, prefix)
	if u, err := ulid.Parse(raw); err == nil {
		return int64(u.Time()) //nolint:gosec // ULID ms timestamp fits int64
	}
	if t, err := time.Parse("2006-01-02", fallbackDay); err == nil {
		return t.UTC().UnixMilli()
	}
	return 0
}

func (s *Service) resolveGrants(ctx context.Context, actorID string, provided []identity.RoleGrant) ([]identity.RoleGrant, error) {
	if len(provided) > 0 {
		return provided, nil
	}
	if s.roles == nil {
		return nil, nil
	}
	return s.roles.RolesOf(ctx, actorID)
}

func grantsSatisfy(grants []identity.RoleGrant, scope string, want ...identity.Role) bool {
	if scope == "" {
		scope = identity.ScopeAll
	}
	for _, g := range grants {
		gScope := g.Scope
		if gScope == "" {
			gScope = identity.ScopeAll
		}
		if gScope != identity.ScopeAll && gScope != scope {
			continue
		}
		for _, w := range want {
			if roleSatisfies(g.Role, w) {
				return true
			}
		}
	}
	return false
}

func roleSatisfies(held, want identity.Role) bool {
	if held == want {
		return true
	}
	switch held {
	case identity.RoleSuperAdmin:
		return want == identity.RoleAdmin
	case identity.RoleDeptLead:
		return want == identity.RoleLead || want == identity.RoleDeveloper || want == identity.RoleBuilder || want == identity.RoleMember
	case identity.RoleLead:
		return want == identity.RoleDeveloper || want == identity.RoleBuilder || want == identity.RoleMember
	case identity.RoleDeveloper:
		return want == identity.RoleBuilder || want == identity.RoleMember
	case identity.RoleBuilder:
		return want == identity.RoleMember
	default:
		return false
	}
}

func hubRolesFromGrants(grants []identity.RoleGrant) []identity.Role {
	out := make([]identity.Role, 0, len(grants))
	for _, g := range grants {
		if g.Scope == "" || g.Scope == identity.ScopeAll {
			out = append(out, g.Role)
		}
	}
	return out
}

// isPrivacyAckSatisfied checks Master Plan C26's privacy notice rule:
//   - If no published privacy_notice row exists yet (fresh hub), returns true.
//   - If a published privacy_notice version exists, requires a matching privacy_ack row for memberID.
func (s *Service) isPrivacyAckSatisfied(ctx context.Context, memberID string) (bool, error) {
	var ok bool
	err := s.store.Read(ctx, func(r *store.Reader) error {
		var maxVer int64
		if err := r.QueryRowContext(ctx,
			`SELECT COALESCE(MAX(version), 0) FROM privacy_notice WHERE published_at > 0`,
		).Scan(&maxVer); err != nil {
			return err
		}
		if maxVer == 0 {
			ok = true
			return nil
		}
		var acked int
		err := r.QueryRowContext(ctx,
			`SELECT 1 FROM privacy_ack WHERE member_id = ? AND version = ?`,
			memberID, maxVer,
		).Scan(&acked)
		if errors.Is(err, sql.ErrNoRows) {
			ok = false
			return nil
		}
		if err != nil {
			return err
		}
		ok = acked == 1
		return nil
	})
	return ok, err
}
