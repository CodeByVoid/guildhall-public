package turns

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"time"

	"github.com/oklog/ulid/v2"

	"github.com/CodeByVoid/guildhall/backend/internal/adapters"
	"github.com/CodeByVoid/guildhall/backend/internal/audit"
	"github.com/CodeByVoid/guildhall/backend/internal/buildq"
	"github.com/CodeByVoid/guildhall/backend/internal/disk"
	"github.com/CodeByVoid/guildhall/backend/internal/limits"
	"github.com/CodeByVoid/guildhall/backend/internal/locks"
	"github.com/CodeByVoid/guildhall/backend/internal/mempressure"
	"github.com/CodeByVoid/guildhall/backend/internal/policy"
	"github.com/CodeByVoid/guildhall/backend/internal/providers"
	"github.com/CodeByVoid/guildhall/backend/internal/relay"
	"github.com/CodeByVoid/guildhall/backend/internal/store"
)

// Default operational timings from Master Plan 11.2 & Part 20 C4 Configuration.
// Note: NO concurrency cap constants are defined here; ALL concurrency caps come strictly from limits.Caps!
const (
	DefaultInactivityTimeout = 10 * time.Minute // Master Plan 11.2, C4 `turns.inactivity_kill`
	DefaultMaxTurnDuration   = 6 * time.Hour    // Master Plan C4 `turns.max_duration`
	DefaultAdmissionTick     = 1 * time.Second  // Master Plan C4 `turns.admission_tick`
	DefaultMCPURL            = "http://127.0.0.1:8481/mcp"
	DefaultModelName         = "claude-sonnet-4-5"
	DefaultETASampleWindow   = 20 // R48 / WP-196: median of last 20 samples
	DefaultETAMinSamples     = 3  // R48 / WP-196: no ETA below 3 samples
)

// Clock abstracts wall time and timer callbacks so inactivity kills (10 min), lock heartbeats (15 s),
// and ETA calculations are deterministic under testkit.FakeClock.
type Clock interface {
	Now() time.Time
	AfterFunc(d time.Duration, fn func()) (cancel func())
}

type realClock struct {
	now func() time.Time
}

func (c realClock) Now() time.Time {
	if c.now != nil {
		return c.now()
	}
	return time.Now()
}

func (c realClock) AfterFunc(d time.Duration, fn func()) func() {
	t := time.AfterFunc(d, fn)
	return func() { t.Stop() }
}

// Config configures the turns Scheduler.
// Every concurrency cap comes strictly from Caps (`limits.Caps`, Dev Plan §0.2 item 17).
type Config struct {
	// Caps is the immutable hub profile limits struct (default: limits.For(limits.Lean, limits.DiskNormal)).
	Caps limits.Caps

	// BootID identifies this guildd process lifetime (stamped on turn rows and locks).
	BootID string

	// MCPURL is the loopback Guild Hall MCP endpoint passed to backend sessions.
	MCPURL string

	// DefaultOrgID is used when a private scratch thread has no project organization.
	DefaultOrgID string

	// DefaultModel is used when no model binding overrides it.
	DefaultModel string

	// InactivityTimeout kills a hanging executor after this duration with no adapter events and
	// no pending build job (default 10 min, Master Plan 11.2 / C4).
	InactivityTimeout time.Duration

	// MaxTurnDuration hard-stops a runaway turn (default 6 h, Master Plan C4).
	MaxTurnDuration time.Duration

	// LockHeartbeatInterval overrides locks.Manager.HeartbeatInterval() when positive (default 15 s).
	LockHeartbeatInterval time.Duration

	// AdmissionTick is the periodic background wake interval for the admission loop (default 1 s).
	AdmissionTick time.Duration

	// LazyBranchLock acquires branch locks on the first AdapterEvent with WriteIntent == true
	// rather than eagerly at turn start for code threads (Dev Plan §3.4).
	LazyBranchLock bool

	// MemberTurnsPerInitiator optionally enforces a per-initiator concurrency fairness cap
	// (0 = disabled, bounded solely by Caps.AgentTurnsTotal(); when positive, clamped to Caps.AgentTurnsTotal()).
	MemberTurnsPerInitiator int

	// Location is the hub's local timezone for interpreting configured window HH:MM strings (default time.Local).
	Location *time.Location
}

func (c Config) withDefaults() Config {
	if c.Caps.Name() == "" {
		c.Caps = limits.For(limits.Lean, limits.DiskNormal)
	}
	if strings.TrimSpace(c.BootID) == "" {
		c.BootID = "boot_" + ulid.Make().String()
	}
	if strings.TrimSpace(c.MCPURL) == "" {
		c.MCPURL = DefaultMCPURL
	}
	if strings.TrimSpace(c.DefaultModel) == "" {
		c.DefaultModel = DefaultModelName
	}
	if c.InactivityTimeout <= 0 {
		c.InactivityTimeout = DefaultInactivityTimeout
	}
	if c.MaxTurnDuration <= 0 {
		c.MaxTurnDuration = DefaultMaxTurnDuration
	}
	if c.AdmissionTick <= 0 {
		c.AdmissionTick = DefaultAdmissionTick
	}
	if c.MemberTurnsPerInitiator > c.Caps.AgentTurnsTotal() {
		c.MemberTurnsPerInitiator = c.Caps.AgentTurnsTotal()
	}
	if c.Location == nil {
		c.Location = time.Local
	}
	return c
}

// AdapterLookup resolves a backend kind ("hermes", "claudecode", "codex", "acp") to its Adapter.
type AdapterLookup interface {
	Get(kind string) (adapters.Adapter, bool)
}

// AdapterMap is a simple map-backed AdapterLookup.
type AdapterMap map[string]adapters.Adapter

// Get returns the adapter registered for kind (normalized).
func (m AdapterMap) Get(kind string) (adapters.Adapter, bool) {
	if m == nil {
		return nil, false
	}
	a, ok := m[strings.ToLower(strings.TrimSpace(kind))]
	return a, ok
}

// BatchClaimer atomically claims the next queued message(s) for a turn inside store.Tx.
// `*relay.Service` satisfies this interface directly (ADR 0120).
type BatchClaimer interface {
	ClaimQueuedBatch(ctx context.Context, w *store.Writer, threadID, turnID string) (relay.TurnBatch, bool, error)
}

// ResolvedBinding describes the provider/model/credentials chosen for a turn (Master Plan C8).
type ResolvedBinding struct {
	Backend   string
	Profile   string
	Model     string
	Effort    string
	OrgID     string
	AccountID string
	Creds     adapters.ProviderCreds
}

// ProviderResolver resolves provider bindings and credentials without ever receiving sender identity (§0.2 item 5).
type ProviderResolver interface {
	Resolve(ctx context.Context, projectID, threadID, role string) (ResolvedBinding, error)
}

// UsageEntry is recorded on every `agent.usage` event regardless of whether any budget cap is set (R50).
type UsageEntry struct {
	TurnID            string
	RunID             string
	OrgID             string
	ProjectID         string
	ThreadID          string
	MemberID          string
	ProviderAccountID string
	Model             string
	TokensIn          int64
	TokensOut         int64
	CostMicro         int64
	At                int64
}

// UsageMeter records metering data on every `agent.usage` event (always on, even when budgets are Unlimited).
type UsageMeter interface {
	RecordUsage(ctx context.Context, entry UsageEntry) error
	MarkWindowExhausted(ctx context.Context, accountID string, resetAt *int64) error
}

// BudgetScope identifies one scope in the nullable budget hierarchy (thread, member, project, organization).
type BudgetScope struct {
	ScopeKind string // "thread" | "member" | "project" | "organization"
	ScopeID   string
	Period    string // default "month"
}

// BudgetCheckRequest carries the scopes and cumulative turn usage when checking non-null caps.
type BudgetCheckRequest struct {
	Scopes        []BudgetScope
	TurnID        string
	ThreadID      string
	AccountID     string
	TurnTokensIn  int64
	TurnTokensOut int64
	TurnCostMicro int64
}

// BudgetCheckResult is returned by BudgetChecker.CheckBudget ONLY when HasAnyCap returned true.
type BudgetCheckResult struct {
	Allowed       bool
	Unlimited     bool
	ExceededScope *BudgetScope
	CapValue      int64
	SpentValue    int64
	Unit          string // "micro" or "tokens"
}

// BudgetChecker implements the V6 nullable budget contract (R50, Q6, Dev Plan §0.2 item 26):
// Scheduler calls CheckBudget ONLY when HasAnyCap returns true. When all caps are null (Unlimited),
// HasAnyCap returns false and CheckBudget is NEVER invoked.
type BudgetChecker interface {
	HasAnyCap(ctx context.Context, scopes []BudgetScope) (bool, error)
	CheckBudget(ctx context.Context, req BudgetCheckRequest) (BudgetCheckResult, error)
}

// PermissionResolver resolves effective permissions for a member at a scope so per-turn MCP tokens
// carry the exact narrowest permission intersection of initiator and co-senders (Master Plan C6).
type PermissionResolver interface {
	EffectiveAllowedPermissions(ctx context.Context, memberID, scope string) (perms []string, active bool, err error)
}

// BuildQueuePort integrates with `internal/buildq` for stop cleanup and inactivity suppression (Master Plan C4).
type BuildQueuePort interface {
	CancelTurnJobs(ctx context.Context, turnID string) error
	PendingFor(ctx context.Context, turnID string) (int, error)
}

// MemoryGuardPort reads the current memory guard status (`*mempressure.Guard` satisfies via adapter).
type MemoryGuardPort interface {
	Status() mempressure.Status
}

// DiskGuardPort reads the current disk monitor status (`*disk.Monitor` satisfies via adapter).
type DiskGuardPort interface {
	Status() disk.Status
}

// AuditSink records standalone audit entries (fallback when TxAuditSink is unavailable).
type AuditSink interface {
	Record(ctx context.Context, actor, action, target string, details map[string]any) error
}

// TxAuditSink appends hash-chained audit entries inside store.Tx.
type TxAuditSink interface {
	AppendTx(ctx context.Context, w *store.Writer, e audit.Entry) (audit.Record, error)
}

// KillSwitchChecker reports whether a kill switch blocks unattended runs for projectID.
type KillSwitchChecker func(ctx context.Context, projectID string) bool

// HermesWindowController optionally notifies C5.1 Hermes ProcessManager when entering/leaving
// an exclusive window (R14: live Hermes processes drop to 1 on lean).
type HermesWindowController interface {
	SetExclusiveWindow(ctx context.Context, active bool) int
}

// Deps injects collaborating packages into Scheduler.
type Deps struct {
	Store         *store.Store // required
	Adapters      AdapterLookup
	BatchClaimer  BatchClaimer // optional; *relay.Service satisfies directly (fallback SQL claim when nil)
	Locks         *locks.Manager
	Providers     ProviderResolver
	Usage         UsageMeter
	Budgets       BudgetChecker
	Policy        *policy.Engine     // optional; supplies permissions & merge_same_sender fallback
	Permissions   PermissionResolver // optional; overrides Policy for token permission intersection
	BuildQueue    BuildQueuePort
	MemoryGuard   MemoryGuardPort
	DiskGuard     DiskGuardPort
	HermesWindow  HermesWindowController
	KillSwitch    KillSwitchChecker
	Audit         AuditSink
	TxAudit       TxAuditSink
	Metrics       Metrics
	Clock         Clock            // optional; takes precedence over Now
	Now           func() time.Time // optional; used if Clock is nil
	Logger        *slog.Logger
	OnTurnWaiting func(threadID string, ev WaitingTurnSummary) // optional hook for HubStatus/tests
}

// ---------- Standard Concrete Adapters (Zero-Glue Wiring) ----------

// PolicyPermissionResolver adapts *policy.Engine onto PermissionResolver.
type PolicyPermissionResolver struct {
	Engine *policy.Engine
}

// EffectiveAllowedPermissions returns all allowed canonical permission keys for memberID at scope,
// plus whether the member is currently active.
func (p PolicyPermissionResolver) EffectiveAllowedPermissions(ctx context.Context, memberID, scope string) ([]string, bool, error) {
	if p.Engine == nil {
		return nil, true, nil
	}
	actor, err := p.Engine.LoadActor(ctx, memberID)
	if err != nil {
		return nil, false, err
	}
	if actor.EffectiveStatus() != policy.MemberStatusActive {
		return nil, false, nil
	}
	if scope == "" {
		scope = policy.ScopeAll
	}
	rows := p.Engine.EffectivePermissions(ctx, actor, scope)
	out := make([]string, 0, len(rows))
	for _, r := range rows {
		if r.Allowed && r.Effect == policy.EffectAllow {
			out = append(out, r.Permission)
		}
	}
	slices.Sort(out)
	out = slices.Compact(out)
	return out, true, nil
}

// AuditLogSink adapts *audit.Log onto both AuditSink and TxAuditSink.
type AuditLogSink struct {
	Log *audit.Log
}

// Record appends a standalone hash-chained audit entry.
func (a AuditLogSink) Record(ctx context.Context, actor, action, target string, details map[string]any) error {
	if a.Log == nil {
		return nil
	}
	if actor == "" {
		actor = "system"
	}
	_, err := a.Log.Append(ctx, audit.Entry{
		Actor:   actor,
		Action:  action,
		Target:  target,
		Details: details,
	})
	return err
}

// AppendTx appends a hash-chained audit entry inside w.
func (a AuditLogSink) AppendTx(ctx context.Context, w *store.Writer, e audit.Entry) (audit.Record, error) {
	if a.Log == nil {
		return audit.Record{}, nil
	}
	if e.Actor == "" {
		e.Actor = "system"
	}
	return a.Log.AppendTx(ctx, w, e)
}

// ProvidersAdapter adapts *providers.Service onto ProviderResolver, UsageMeter, and BudgetChecker.
type ProvidersAdapter struct {
	Store *store.Store
	Svc   *providers.Service
}

var (
	_ ProviderResolver = (*ProvidersAdapter)(nil)
	_ UsageMeter       = (*ProvidersAdapter)(nil)
	_ BudgetChecker    = (*ProvidersAdapter)(nil)
)

// Resolve delegates to providers.Service.Resolve.
func (p *ProvidersAdapter) Resolve(ctx context.Context, projectID, threadID, role string) (ResolvedBinding, error) {
	if p == nil || p.Svc == nil {
		return ResolvedBinding{}, providers.ErrNotFound
	}
	res, err := p.Svc.Resolve(ctx, projectID, threadID, role)
	if err != nil {
		return ResolvedBinding{}, err
	}
	backend, profile := normalizeBackendAndProfile(res.Binding.Backend, adapters.KindHermes)
	if role != "" && backend == adapters.KindHermes {
		profile = role
	}
	return ResolvedBinding{
		Backend:   backend,
		Profile:   profile,
		Model:     res.Binding.Model,
		Effort:    res.Binding.Effort,
		OrgID:     res.Account.OrgID,
		AccountID: res.Account.ID,
		Creds:     adapters.ProviderCredsFromLaunchSpec(res.LaunchSpec),
	}, nil
}

// RecordUsage persists a usage row via providers.Service (always on, even with Unlimited budgets).
func (p *ProvidersAdapter) RecordUsage(ctx context.Context, entry UsageEntry) error {
	if p == nil || p.Svc == nil {
		return nil
	}
	_, err := p.Svc.RecordUsage(ctx, providers.UsageRecord{
		TurnID:            entry.TurnID,
		RunID:             entry.RunID,
		OrgID:             entry.OrgID,
		ProjectID:         entry.ProjectID,
		ThreadID:          entry.ThreadID,
		MemberID:          entry.MemberID,
		ProviderAccountID: entry.ProviderAccountID,
		Model:             entry.Model,
		TokensIn:          entry.TokensIn,
		TokensOut:         entry.TokensOut,
		CostMicro:         entry.CostMicro,
		At:                entry.At,
	})
	return err
}

// MarkWindowExhausted records a provider account's rate-limit reset window.
func (p *ProvidersAdapter) MarkWindowExhausted(ctx context.Context, accountID string, resetAt *int64) error {
	if p == nil || p.Svc == nil || accountID == "" {
		return nil
	}
	return p.Svc.MarkWindowExhausted(ctx, accountID, resetAt)
}

// HasAnyCap checks SQLite `thread.budget_cap_micro` and `budget.cap_micro` without running spend
// queries or raising warnings (R50, Q6).
func (p *ProvidersAdapter) HasAnyCap(ctx context.Context, scopes []BudgetScope) (bool, error) {
	if p == nil || p.Store == nil {
		return false, nil
	}
	return sqlHasAnyBudgetCap(ctx, p.Store, scopes)
}

// CheckBudget delegates to providers.Service.CheckBudget (invoked strictly when HasAnyCap is true).
func (p *ProvidersAdapter) CheckBudget(ctx context.Context, req BudgetCheckRequest) (BudgetCheckResult, error) {
	if p == nil || p.Svc == nil {
		return BudgetCheckResult{Allowed: true, Unlimited: true}, nil
	}
	pScopes := make([]providers.BudgetScope, 0, len(req.Scopes))
	for _, sc := range req.Scopes {
		period := sc.Period
		if period == "" {
			period = "month"
		}
		pScopes = append(pScopes, providers.BudgetScope{
			ScopeKind: sc.ScopeKind,
			ScopeID:   sc.ScopeID,
			Period:    period,
		})
	}
	res, err := p.Svc.CheckBudget(ctx, pScopes)
	if err != nil {
		return BudgetCheckResult{}, err
	}
	out := BudgetCheckResult{
		Allowed:   res.Allowed,
		Unlimited: res.Unlimited,
		Unit:      "micro",
	}
	if res.ExceededScope != nil {
		out.ExceededScope = &BudgetScope{
			ScopeKind: res.ExceededScope.ScopeKind,
			ScopeID:   res.ExceededScope.ScopeID,
			Period:    res.ExceededScope.Period,
		}
		for _, w := range res.Warnings {
			if w.ScopeKind == res.ExceededScope.ScopeKind && w.ScopeID == res.ExceededScope.ScopeID {
				out.CapValue = w.CapMicro
				out.SpentValue = w.SpentMicro
				break
			}
		}
	}
	return out, nil
}

// BuildqTurnVerifier adapts Scheduler.VerifyTurnToken onto buildq.TurnTokenVerifier so WP-022
// `guild-shim` and `buildq` authenticate per-turn tokens with zero glue.
type BuildqTurnVerifier struct {
	Tokens *TokenStore
}

var _ buildq.TurnTokenVerifier = BuildqTurnVerifier{}

// VerifyTurnToken verifies rawToken against the active per-turn token store and maps it to buildq.TurnClaims.
func (v BuildqTurnVerifier) VerifyTurnToken(ctx context.Context, rawToken string) (buildq.TurnClaims, error) {
	if v.Tokens == nil {
		return buildq.TurnClaims{}, buildq.ErrUnauthenticated
	}
	binding, err := v.Tokens.VerifyTurnToken(ctx, rawToken)
	if err != nil {
		return buildq.TurnClaims{}, fmt.Errorf("%w: %w", buildq.ErrUnauthenticated, err)
	}
	return buildq.TurnClaims{
		TurnID:       binding.TurnID,
		ThreadID:     binding.ThreadID,
		ProjectID:    binding.ProjectID,
		InitiatorID:  binding.InitiatorID,
		RepositoryID: binding.RepositoryID,
		WorkDir:      binding.WorkDir,
		ExpiresAt:    binding.ExpiresAt,
	}, nil
}

// sqlHasAnyBudgetCap reports whether any scope in scopes has a non-null positive cap in SQLite
// (`thread.budget_cap_micro` or `budget.cap_micro`). NULL or absent rows mean Unlimited (R50).
func sqlHasAnyBudgetCap(ctx context.Context, st *store.Store, scopes []BudgetScope) (bool, error) {
	if st == nil || len(scopes) == 0 {
		return false, nil
	}
	var hasCap bool
	err := st.Read(ctx, func(r *store.Reader) error {
		for _, sc := range scopes {
			if sc.ScopeKind == "" || sc.ScopeID == "" {
				continue
			}
			if sc.ScopeKind == "thread" {
				var capNull sql.NullInt64
				err := r.QueryRowContext(ctx,
					`SELECT budget_cap_micro FROM thread WHERE id = ?`, sc.ScopeID,
				).Scan(&capNull)
				if err != nil && !errors.Is(err, sql.ErrNoRows) {
					return err
				}
				if capNull.Valid && capNull.Int64 > 0 {
					hasCap = true
					return nil
				}
			}
			period := sc.Period
			if period == "" {
				period = "month"
			}
			var capNull sql.NullInt64
			err := r.QueryRowContext(ctx,
				`SELECT cap_micro FROM budget WHERE scope_kind = ? AND scope_id = ? AND period = ?`,
				sc.ScopeKind, sc.ScopeID, period,
			).Scan(&capNull)
			if err != nil && !errors.Is(err, sql.ErrNoRows) {
				return err
			}
			if capNull.Valid && capNull.Int64 > 0 {
				hasCap = true
				return nil
			}
		}
		return nil
	})
	if err != nil {
		return false, fmt.Errorf("turns: check budget caps: %w", err)
	}
	return hasCap, nil
}

// sqlCheckBudget checks explicit non-null micro-cost caps in SQLite when no custom BudgetChecker is wired.
func sqlCheckBudget(ctx context.Context, st *store.Store, req BudgetCheckRequest) (BudgetCheckResult, error) {
	if st == nil {
		return BudgetCheckResult{Allowed: true, Unlimited: true}, nil
	}
	out := BudgetCheckResult{Allowed: true, Unlimited: true, Unit: "micro"}
	err := st.Read(ctx, func(r *store.Reader) error {
		for _, sc := range req.Scopes {
			if sc.ScopeKind == "" || sc.ScopeID == "" {
				continue
			}
			period := sc.Period
			if period == "" {
				period = "month"
			}
			var capNull sql.NullInt64
			if sc.ScopeKind == "thread" {
				err := r.QueryRowContext(ctx,
					`SELECT budget_cap_micro FROM thread WHERE id = ?`, sc.ScopeID,
				).Scan(&capNull)
				if err != nil && !errors.Is(err, sql.ErrNoRows) {
					return err
				}
			}
			if !capNull.Valid || capNull.Int64 <= 0 {
				err := r.QueryRowContext(ctx,
					`SELECT cap_micro FROM budget WHERE scope_kind = ? AND scope_id = ? AND period = ?`,
					sc.ScopeKind, sc.ScopeID, period,
				).Scan(&capNull)
				if err != nil && !errors.Is(err, sql.ErrNoRows) {
					return err
				}
			}
			if !capNull.Valid || capNull.Int64 <= 0 {
				continue
			}
			out.Unlimited = false
			spent, err := sqlSpentMicroForScope(ctx, r, sc.ScopeKind, sc.ScopeID)
			if err != nil {
				return err
			}
			if spent >= capNull.Int64 {
				exceeded := sc
				exceeded.Period = period
				out.Allowed = false
				out.ExceededScope = &exceeded
				out.CapValue = capNull.Int64
				out.SpentValue = spent
				return nil
			}
		}
		return nil
	})
	if err != nil {
		return BudgetCheckResult{}, fmt.Errorf("turns: check sql budget: %w", err)
	}
	return out, nil
}

func sqlSpentMicroForScope(ctx context.Context, r *store.Reader, scopeKind, scopeID string) (int64, error) {
	var spent sql.NullInt64
	var err error
	switch scopeKind {
	case "thread":
		err = r.QueryRowContext(ctx, `
			SELECT COALESCE(SUM(u.cost_micro), 0)
			FROM usage u
			JOIN turn t ON t.id = u.turn_id
			WHERE t.thread_id = ?`, scopeID).Scan(&spent)
	case "member":
		err = r.QueryRowContext(ctx, `
			SELECT COALESCE(SUM(u.cost_micro), 0)
			FROM usage u
			JOIN turn t ON t.id = u.turn_id
			WHERE t.initiator_id = ?`, scopeID).Scan(&spent)
	case "project":
		err = r.QueryRowContext(ctx, `
			SELECT COALESCE(SUM(u.cost_micro), 0)
			FROM usage u
			JOIN turn t ON t.id = u.turn_id
			JOIN thread th ON th.id = t.thread_id
			WHERE th.project_id = ?`, scopeID).Scan(&spent)
	case "organization":
		err = r.QueryRowContext(ctx, `
			SELECT COALESCE(SUM(cost_micro), 0)
			FROM usage
			WHERE org_id = ?`, scopeID).Scan(&spent)
	default:
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	return spent.Int64, nil
}
