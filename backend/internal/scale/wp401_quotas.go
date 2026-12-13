package scale

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/CodeByVoid/guildhall/backend/internal/alerts"
	"github.com/CodeByVoid/guildhall/backend/internal/audit"
	"github.com/CodeByVoid/guildhall/backend/internal/policy"
	"github.com/CodeByVoid/guildhall/backend/internal/store"
)

const (
	// DefaultQuotaPeriod is the monthly quota period for WP-401 department quotas.
	DefaultQuotaPeriod = "month"
	// QuotaScopeDepartment is the SQLite `budget.scope_kind` value for department quotas.
	QuotaScopeDepartment = "department"
	// QuotaWarnThresholdPercent triggers a warning alert via alerts.Service when an explicit cap is set.
	QuotaWarnThresholdPercent = policy.BudgetWarnThresholdPercent // 80
	// LabelUnlimited is the canonical English label when a quota cap is nil (R50, Q6).
	LabelUnlimited = "Unlimited"
)

// AlertRaiser raises operational alerts strictly via internal/alerts (never writing table `alert`
// directly, AGENTS.md §4 & WP-182 TestNoDirectAdminNotificationsOutsideAlerts).
type AlertRaiser interface {
	RaiseAlert(ctx context.Context, in alerts.RaiseInput) (alerts.RaiseResult, error)
}

// AlertsServiceAdapter adapts *alerts.Service onto AlertRaiser.
type AlertsServiceAdapter struct {
	Service *alerts.Service
}

// RaiseAlert delegates to *alerts.Service.Raise.
func (a AlertsServiceAdapter) RaiseAlert(ctx context.Context, in alerts.RaiseInput) (alerts.RaiseResult, error) {
	if a.Service == nil {
		return alerts.RaiseResult{}, nil
	}
	return a.Service.Raise(ctx, in)
}

// DepartmentQuota represents an optional per-department monthly quota (WP-401, R50, Q6).
// Every field defaults to nil ("Unlimited"): nothing is shown, warned, or enforced until an
// admin (or scoped dept_admin) explicitly configures a positive cap.
type DepartmentQuota struct {
	DepartmentID       string `json:"department_id"`
	Period             string `json:"period"`
	SpendCapMicro      *int64 `json:"spend_cap_micro,omitempty"`      // nil = Unlimited
	TokenCap           *int64 `json:"token_cap,omitempty"`            // nil = Unlimited
	MaxConcurrentTurns *int32 `json:"max_concurrent_turns,omitempty"` // nil = Unlimited
	IsSet              bool   `json:"is_set"`
	UpdatedBy          string `json:"updated_by,omitempty"`
	UpdatedAt          int64  `json:"updated_at,omitempty"`
}

// IsUnlimited reports whether every quota dimension is unset (nil).
func (q DepartmentQuota) IsUnlimited() bool {
	return q.SpendCapMicro == nil && q.TokenCap == nil && q.MaxConcurrentTurns == nil
}

// DisplaySummary returns "" when no quota is set (WP-401: no quota string appears on any page
// until an admin configures a cap), or a concise summary when configured.
func (q DepartmentQuota) DisplaySummary() string {
	if q.IsUnlimited() {
		return ""
	}
	var parts []string
	if q.SpendCapMicro != nil {
		parts = append(parts, fmt.Sprintf("spend_cap_micro=%d", *q.SpendCapMicro))
	}
	if q.TokenCap != nil {
		parts = append(parts, fmt.Sprintf("token_cap=%d", *q.TokenCap))
	}
	if q.MaxConcurrentTurns != nil {
		parts = append(parts, fmt.Sprintf("max_concurrent_turns=%d", *q.MaxConcurrentTurns))
	}
	return strings.Join(parts, ", ")
}

// CapLabel returns "Unlimited" when cap is nil, otherwise the formatted integer value.
func CapLabel(cap *int64) string {
	if cap == nil {
		return LabelUnlimited
	}
	return fmt.Sprintf("%d", *cap)
}

// SetDepartmentQuotaInput sets or clears (by passing nil fields) a department's optional quota.
type SetDepartmentQuotaInput struct {
	ActorID            string
	Actor              *policy.Actor // optional in-memory actor
	DepartmentID       string
	Period             string // defaults to "month"
	SpendCapMicro      *int64 // nil clears spend cap -> Unlimited
	TokenCap           *int64 // nil clears token cap -> Unlimited
	MaxConcurrentTurns *int32 // nil clears concurrency cap -> Unlimited
}

// DepartmentUsage is the observed usage evaluated against a department's optional quota.
type DepartmentUsage struct {
	DepartmentID      string
	Period            string // defaults to "month"
	SpentMicro        int64
	TokensUsed        int64
	ActiveConcurrency int32
}

// QuotaWarning describes an 80% threshold warning emitted only when a non-nil cap is configured.
type QuotaWarning struct {
	Dimension string // "spend" | "tokens" | "concurrency"
	Limit     int64
	Used      int64
	Percent   int
}

// QuotaDecision is the result of EvaluateDepartmentUsage.
type QuotaDecision struct {
	Allowed     bool
	Unlimited   bool
	Warnings    []QuotaWarning // guaranteed empty when Unlimited == true
	AlertRaised bool
	BreachedDim string
	Code        policy.ErrorCode
	Reason      string
	Err         error
}

// DepartmentQuotaOptions configures DepartmentQuotaManager.
type DepartmentQuotaOptions struct {
	Store  *store.Store
	Roles  *RoleSplitEngine
	Policy *policy.Engine
	Audit  *audit.Log
	Alerts AlertRaiser
	Now    func() time.Time
}

// DepartmentQuotaManager manages nullable per-department quotas (WP-401, R50, Q6).
type DepartmentQuotaManager struct {
	store  *store.Store
	roles  *RoleSplitEngine
	policy *policy.Engine
	audit  *audit.Log
	alerts AlertRaiser
	now    func() time.Time

	mu     sync.Mutex
	schema bool
}

// NewDepartmentQuotaManager constructs a DepartmentQuotaManager backed by SQLite st.
func NewDepartmentQuotaManager(ctx context.Context, opts DepartmentQuotaOptions) (*DepartmentQuotaManager, error) {
	if opts.Store == nil {
		return nil, errors.New("scale: store is required for department quota manager")
	}
	nowFn := opts.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	m := &DepartmentQuotaManager{
		store:  opts.Store,
		roles:  opts.Roles,
		policy: opts.Policy,
		audit:  opts.Audit,
		alerts: opts.Alerts,
		now:    nowFn,
	}
	if err := m.ensureSchema(ctx); err != nil {
		return nil, err
	}
	return m, nil
}

func (m *DepartmentQuotaManager) ensureSchema(ctx context.Context) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.schema {
		return nil
	}
	err := m.store.Tx(ctx, func(w *store.Writer) error {
		_, err := w.ExecContext(ctx, `
			CREATE TABLE IF NOT EXISTS scale_dept_quota_ext (
				department_id TEXT NOT NULL,
				period TEXT NOT NULL,
				token_cap INTEGER,
				max_concurrent_turns INTEGER,
				updated_by TEXT NOT NULL,
				updated_at INTEGER NOT NULL,
				PRIMARY KEY (department_id, period)
			)`)
		if err != nil {
			return fmt.Errorf("scale: create scale_dept_quota_ext table: %w", err)
		}
		return nil
	})
	if err == nil {
		m.schema = true
	}
	return err
}

// GetDepartmentQuota returns the configured quota for deptID, or an Unlimited (all-nil, IsSet=false)
// quota when none has been configured.
func (m *DepartmentQuotaManager) GetDepartmentQuota(ctx context.Context, deptID, period string) (DepartmentQuota, error) {
	deptID = strings.TrimSpace(deptID)
	if deptID == "" {
		return DepartmentQuota{}, wrapWire(ErrInvalidArgument, "department_id is required", nil)
	}
	period = normalizeQuotaPeriod(period)

	out := DepartmentQuota{
		DepartmentID: deptID,
		Period:       period,
	}
	err := m.store.Read(ctx, func(r *store.Reader) error {
		var spendCap sql.NullInt64
		err := r.QueryRowContext(ctx,
			`SELECT cap_micro FROM budget WHERE scope_kind = ? AND scope_id = ? AND period = ?`,
			QuotaScopeDepartment, deptID, period,
		).Scan(&spendCap)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("scale: read department spend cap: %w", err)
		}
		if spendCap.Valid && spendCap.Int64 > 0 {
			v := spendCap.Int64
			out.SpendCapMicro = &v
		}

		var (
			tokCap    sql.NullInt64
			concCap   sql.NullInt64
			updatedBy sql.NullString
			updatedAt sql.NullInt64
		)
		err = r.QueryRowContext(ctx, `
			SELECT token_cap, max_concurrent_turns, updated_by, updated_at
			FROM scale_dept_quota_ext
			WHERE department_id = ? AND period = ?`,
			deptID, period,
		).Scan(&tokCap, &concCap, &updatedBy, &updatedAt)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("scale: read department extended quota: %w", err)
		}
		if tokCap.Valid && tokCap.Int64 > 0 {
			v := tokCap.Int64
			out.TokenCap = &v
		}
		if concCap.Valid && concCap.Int64 > 0 {
			v := int32(concCap.Int64) //nolint:gosec // bounded positive concurrency cap
			out.MaxConcurrentTurns = &v
		}
		if updatedBy.Valid {
			out.UpdatedBy = updatedBy.String
		}
		if updatedAt.Valid {
			out.UpdatedAt = updatedAt.Int64
		}
		return nil
	})
	if err != nil {
		return DepartmentQuota{}, err
	}
	out.IsSet = !out.IsUnlimited()
	return out, nil
}

// SetDepartmentQuota updates or clears a department's optional monthly quota and atomically writes
// a canonical `setting.changed` audit entry with old and new values (R50, WP-401).
func (m *DepartmentQuotaManager) SetDepartmentQuota(ctx context.Context, in SetDepartmentQuotaInput) (DepartmentQuota, error) {
	deptID := strings.TrimSpace(in.DepartmentID)
	if deptID == "" {
		return DepartmentQuota{}, wrapWire(ErrInvalidArgument, "department_id is required", nil)
	}
	actorID := strings.TrimSpace(in.ActorID)
	if actorID == "" && in.Actor != nil {
		actorID = strings.TrimSpace(in.Actor.MemberID)
	}
	if actorID == "" {
		return DepartmentQuota{}, wrapWire(ErrInvalidArgument, "actor_id is required", nil)
	}
	period := normalizeQuotaPeriod(in.Period)

	// R50: never treat <= 0 as a cap — callers must pass nil to clear back to Unlimited.
	if in.SpendCapMicro != nil && *in.SpendCapMicro <= 0 {
		return DepartmentQuota{}, wrapWire(ErrInvalidArgument, "spend_cap_micro must be > 0 or nil for Unlimited", nil)
	}
	if in.TokenCap != nil && *in.TokenCap <= 0 {
		return DepartmentQuota{}, wrapWire(ErrInvalidArgument, "token_cap must be > 0 or nil for Unlimited", nil)
	}
	if in.MaxConcurrentTurns != nil && *in.MaxConcurrentTurns <= 0 {
		return DepartmentQuota{}, wrapWire(ErrInvalidArgument, "max_concurrent_turns must be > 0 or nil for Unlimited", nil)
	}

	if err := m.authorizeQuotaWrite(ctx, actorID, in.Actor, deptID); err != nil {
		return DepartmentQuota{}, err
	}

	oldQuota, err := m.GetDepartmentQuota(ctx, deptID, period)
	if err != nil {
		return DepartmentQuota{}, err
	}

	nowMs := m.now().UTC().UnixMilli()
	newQuota := DepartmentQuota{
		DepartmentID:       deptID,
		Period:             period,
		SpendCapMicro:      cloneInt64Ptr(in.SpendCapMicro),
		TokenCap:           cloneInt64Ptr(in.TokenCap),
		MaxConcurrentTurns: cloneInt32Ptr(in.MaxConcurrentTurns),
		UpdatedBy:          actorID,
		UpdatedAt:          nowMs,
	}
	newQuota.IsSet = !newQuota.IsUnlimited()

	err = m.store.Tx(ctx, func(w *store.Writer) error {
		if newQuota.SpendCapMicro == nil {
			if _, err := w.ExecContext(ctx,
				`DELETE FROM budget WHERE scope_kind = ? AND scope_id = ? AND period = ?`,
				QuotaScopeDepartment, deptID, period,
			); err != nil {
				return fmt.Errorf("scale: delete department spend cap: %w", err)
			}
		} else {
			if _, err := w.ExecContext(ctx, `
				INSERT INTO budget (scope_kind, scope_id, period, cap_micro)
				VALUES (?, ?, ?, ?)
				ON CONFLICT(scope_kind, scope_id, period) DO UPDATE SET cap_micro = excluded.cap_micro`,
				QuotaScopeDepartment, deptID, period, *newQuota.SpendCapMicro,
			); err != nil {
				return fmt.Errorf("scale: upsert department spend cap: %w", err)
			}
		}

		if newQuota.TokenCap == nil && newQuota.MaxConcurrentTurns == nil {
			if _, err := w.ExecContext(ctx,
				`DELETE FROM scale_dept_quota_ext WHERE department_id = ? AND period = ?`,
				deptID, period,
			); err != nil {
				return fmt.Errorf("scale: delete department extended quota: %w", err)
			}
		} else {
			var tokVal, concVal any
			if newQuota.TokenCap != nil {
				tokVal = *newQuota.TokenCap
			}
			if newQuota.MaxConcurrentTurns != nil {
				concVal = int64(*newQuota.MaxConcurrentTurns)
			}
			if _, err := w.ExecContext(ctx, `
				INSERT INTO scale_dept_quota_ext (department_id, period, token_cap, max_concurrent_turns, updated_by, updated_at)
				VALUES (?, ?, ?, ?, ?, ?)
				ON CONFLICT(department_id, period) DO UPDATE SET
					token_cap = excluded.token_cap,
					max_concurrent_turns = excluded.max_concurrent_turns,
					updated_by = excluded.updated_by,
					updated_at = excluded.updated_at`,
				deptID, period, tokVal, concVal, actorID, nowMs,
			); err != nil {
				return fmt.Errorf("scale: upsert department extended quota: %w", err)
			}
		}

		// Clear prior threshold alert markers whenever caps change so new thresholds fire accurately.
		if _, err := w.ExecContext(ctx,
			`DELETE FROM budget_alert WHERE scope_kind = ? AND scope_id = ? AND period = ?`,
			QuotaScopeDepartment, deptID, period,
		); err != nil {
			return fmt.Errorf("scale: reset department budget_alert rows: %w", err)
		}

		if m.audit != nil {
			target := fmt.Sprintf("budget:%s:%s:%s", QuotaScopeDepartment, deptID, period)
			if _, err := m.audit.AppendTx(ctx, w, audit.Entry{
				Actor:  actorID,
				Action: "setting.changed",
				Target: target,
				Details: map[string]any{
					"key":        target,
					"scope_kind": QuotaScopeDepartment,
					"scope_id":   deptID,
					"period":     period,
					"old":        quotaAuditSnapshot(oldQuota),
					"new":        quotaAuditSnapshot(newQuota),
				},
			}); err != nil {
				return fmt.Errorf("scale: audit department quota setting.changed: %w", err)
			}
		}
		return nil
	})
	if err != nil {
		return DepartmentQuota{}, err
	}
	return newQuota, nil
}

// EvaluateDepartmentUsage evaluates observed department spend, token count, and active concurrency
// against any admin-configured department quota:
//   - When no quota is configured (all fields nil = Unlimited): returns Allowed=true, Unlimited=true,
//     ZERO warnings, ZERO alerts, ZERO blocks regardless of usage volume (R50, Q6, WP-401).
//   - At >= 80% and < 100% of any configured cap: returns Allowed=true with Warnings and raises one
//     deduped warning alert (`budget_threshold`) via alerts.Service.
//   - At >= 100% of any configured cap: returns Allowed=false with Err wrapping
//     `resource_exhausted/budget_cap` and raises one deduped 100% warning alert via alerts.Service.
func (m *DepartmentQuotaManager) EvaluateDepartmentUsage(ctx context.Context, usage DepartmentUsage) (QuotaDecision, error) {
	deptID := strings.TrimSpace(usage.DepartmentID)
	if deptID == "" {
		return QuotaDecision{Allowed: true, Unlimited: true}, nil
	}
	period := normalizeQuotaPeriod(usage.Period)

	q, err := m.GetDepartmentQuota(ctx, deptID, period)
	if err != nil {
		return QuotaDecision{}, err
	}
	// R50 / Q6 / WP-401 invariant: nil quota = Unlimited -> never warn, never alert, never stop!
	if q.IsUnlimited() {
		return QuotaDecision{
			Allowed:   true,
			Unlimited: true,
		}, nil
	}

	var (
		warnings    []QuotaWarning
		breachedDim string
		breachMsg   string
	)

	// 1. Spend cap via canonical policy.EvaluateBudget.
	if q.SpendCapMicro != nil {
		bDec := policy.EvaluateBudget(&policy.BudgetState{
			ExtraScopes: []policy.BudgetScope{{
				ScopeKind:  QuotaScopeDepartment,
				ScopeID:    deptID,
				CapMicro:   q.SpendCapMicro,
				SpentMicro: usage.SpentMicro,
			}},
		})
		for _, w := range bDec.Warnings {
			warnings = append(warnings, QuotaWarning{
				Dimension: "spend",
				Limit:     w.CapMicro,
				Used:      w.SpentMicro,
				Percent:   w.Percent,
			})
		}
		if !bDec.Allowed {
			breachedDim = "spend"
			breachMsg = fmt.Sprintf("department %s monthly spend cap reached (%d >= %d micro)", deptID, usage.SpentMicro, *q.SpendCapMicro)
		}
	}

	// 2. Token cap.
	if q.TokenCap != nil {
		limit := *q.TokenCap
		if usage.TokensUsed >= limit {
			if breachedDim == "" {
				breachedDim = "tokens"
				breachMsg = fmt.Sprintf("department %s monthly token cap reached (%d >= %d tokens)", deptID, usage.TokensUsed, limit)
			}
		} else {
			pct := int((float64(usage.TokensUsed) * 100.0) / float64(limit))
			if pct >= QuotaWarnThresholdPercent {
				warnings = append(warnings, QuotaWarning{
					Dimension: "tokens",
					Limit:     limit,
					Used:      usage.TokensUsed,
					Percent:   pct,
				})
			}
		}
	}

	// 3. Concurrency cap.
	if q.MaxConcurrentTurns != nil {
		limit := int64(*q.MaxConcurrentTurns)
		used := int64(usage.ActiveConcurrency)
		if used >= limit {
			if breachedDim == "" {
				breachedDim = "concurrency"
				breachMsg = fmt.Sprintf("department %s concurrency quota reached (%d >= %d active turns)", deptID, used, limit)
			}
		} else {
			pct := int((float64(used) * 100.0) / float64(limit))
			if pct >= QuotaWarnThresholdPercent {
				warnings = append(warnings, QuotaWarning{
					Dimension: "concurrency",
					Limit:     limit,
					Used:      used,
					Percent:   pct,
				})
			}
		}
	}

	if breachedDim != "" {
		raised, aErr := m.maybeRaiseThresholdAlert(ctx, deptID, period, 100, breachedDim, breachMsg)
		if aErr != nil {
			return QuotaDecision{}, aErr
		}
		capErr := BudgetCapError(breachMsg)
		return QuotaDecision{
			Allowed:     false,
			Unlimited:   false,
			Warnings:    warnings,
			AlertRaised: raised,
			BreachedDim: breachedDim,
			Code:        policy.CodeResourceExhausted,
			Reason:      policy.ReasonBudgetCap,
			Err:         capErr,
		}, capErr
	}

	alertRaised := false
	if len(warnings) > 0 {
		w := warnings[0]
		msg := fmt.Sprintf("department %s reached %d%% of monthly %s quota (%d/%d)", deptID, w.Percent, w.Dimension, w.Used, w.Limit)
		raised, aErr := m.maybeRaiseThresholdAlert(ctx, deptID, period, QuotaWarnThresholdPercent, w.Dimension, msg)
		if aErr != nil {
			return QuotaDecision{}, aErr
		}
		alertRaised = raised
	}

	return QuotaDecision{
		Allowed:     true,
		Unlimited:   false,
		Warnings:    warnings,
		AlertRaised: alertRaised,
	}, nil
}

func (m *DepartmentQuotaManager) maybeRaiseThresholdAlert(
	ctx context.Context,
	deptID, period string,
	level int,
	dimension, detail string,
) (bool, error) {
	if m.alerts == nil {
		return false, nil
	}
	nowMs := m.now().UTC().UnixMilli()
	var inserted bool
	err := m.store.Tx(ctx, func(w *store.Writer) error {
		res, err := w.ExecContext(ctx, `
			INSERT OR IGNORE INTO budget_alert (scope_kind, scope_id, period, level, sent_at)
			VALUES (?, ?, ?, ?, ?)`,
			QuotaScopeDepartment, deptID, period, level, nowMs,
		)
		if err != nil {
			return fmt.Errorf("scale: record department budget_alert: %w", err)
		}
		n, _ := res.RowsAffected()
		inserted = n > 0
		return nil
	})
	if err != nil {
		return false, err
	}
	if !inserted {
		return false, nil
	}

	_, err = m.alerts.RaiseAlert(ctx, alerts.RaiseInput{
		Kind:       alerts.KindBudgetThreshold,
		Severity:   alerts.SeverityWarning,
		Source:     "scale/quotas",
		SubjectRef: fmt.Sprintf("department:%s", deptID),
		DedupeKey:  fmt.Sprintf("budget_threshold:department:%s:%s:%d", deptID, period, level),
		Params: map[string]string{
			"department_id": deptID,
			"period":        period,
			"dimension":     dimension,
			"level":         fmt.Sprintf("%d", level),
			"detail":        detail,
		},
	})
	if err != nil {
		return false, fmt.Errorf("scale: raise budget_threshold alert: %w", err)
	}
	return true, nil
}

func (m *DepartmentQuotaManager) authorizeQuotaWrite(ctx context.Context, actorID string, actor *policy.Actor, deptID string) error {
	req := policy.Request{
		Action: ActionDeptQuotaSet,
		Target: policy.Target{
			Kind:         "department",
			ID:           deptID,
			DepartmentID: deptID,
			Scope:        "department:" + deptID,
		},
	}
	if actor != nil {
		req.Actors = []policy.Actor{*actor}
	} else {
		req.ActorIDs = []string{actorID}
	}

	if m.roles != nil {
		dec := m.roles.Evaluate(ctx, req)
		if !dec.Allowed {
			return dec.Err()
		}
		return nil
	}
	if m.policy != nil {
		req.Action = "policy.settings"
		dec := m.policy.Evaluate(ctx, req)
		if !dec.Allowed {
			return dec.Err()
		}
		return nil
	}
	return nil
}

func normalizeQuotaPeriod(period string) string {
	p := strings.TrimSpace(period)
	if p == "" {
		return DefaultQuotaPeriod
	}
	return p
}

func quotaAuditSnapshot(q DepartmentQuota) map[string]any {
	out := map[string]any{
		"unlimited": q.IsUnlimited(),
	}
	if q.SpendCapMicro != nil {
		out["spend_cap_micro"] = *q.SpendCapMicro
	} else {
		out["spend_cap_micro"] = nil
	}
	if q.TokenCap != nil {
		out["token_cap"] = *q.TokenCap
	} else {
		out["token_cap"] = nil
	}
	if q.MaxConcurrentTurns != nil {
		out["max_concurrent_turns"] = *q.MaxConcurrentTurns
	} else {
		out["max_concurrent_turns"] = nil
	}
	return out
}

func cloneInt64Ptr(p *int64) *int64 {
	if p == nil {
		return nil
	}
	v := *p
	return &v
}

func cloneInt32Ptr(p *int32) *int32 {
	if p == nil {
		return nil
	}
	v := *p
	return &v
}
