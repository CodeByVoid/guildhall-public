package ledger

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/CodeByVoid/guildhall/backend/internal/identity"
	"github.com/CodeByVoid/guildhall/backend/internal/policy"
	"github.com/CodeByVoid/guildhall/backend/internal/store"
)

// ValidBudgetScopeKind reports whether kind is one of thread, member, project, organization.
func ValidBudgetScopeKind(kind string) bool {
	switch kind {
	case "thread", "member", "project", "organization":
		return true
	default:
		return false
	}
}

// ValidBudgetPeriod reports whether period is day, week, or month.
func ValidBudgetPeriod(period string) bool {
	switch period {
	case "day", "week", "month":
		return true
	default:
		return false
	}
}

// GetThreadBudget returns the P10 per-thread budget (R50, Q6, WP-127, WP-199).
// When no cap is set (NULL), returns Unlimited=true, CapMicro=nil, DisplayLabel="Unlimited",
// Warnings=nil, AtCap=false regardless of SpentMicro.
func (s *Service) GetThreadBudget(ctx context.Context, threadID string) (BudgetView, error) {
	return s.GetBudget(ctx, "thread", threadID, "")
}

// SetThreadBudget sets or clears (CapMicro == nil -> Unlimited) the P10 per-thread budget.
// Refuses cap <= 0 (R50: never store 0 as an accidental cap) and writes a `setting.changed` audit row.
func (s *Service) SetThreadBudget(ctx context.Context, in SetThreadBudgetInput) (BudgetView, error) {
	return s.SetBudget(ctx, SetBudgetInput{
		ActorID:   in.ActorID,
		Roles:     in.Roles,
		ScopeKind: "thread",
		ScopeID:   in.ThreadID,
		Period:    "",
		CapMicro:  in.CapMicro,
	})
}

// GetBudget reads one nullable budget scope (`thread`, `member`, `project`, or `organization`).
// Null/absent cap ALWAYS yields Unlimited=true, DisplayLabel="Unlimited", Warnings=nil, AtCap=false (R50).
func (s *Service) GetBudget(ctx context.Context, scopeKind, scopeID, period string) (BudgetView, error) {
	scopeKind = strings.TrimSpace(scopeKind)
	scopeID = strings.TrimSpace(scopeID)
	period = strings.TrimSpace(period)
	if !ValidBudgetScopeKind(scopeKind) {
		return BudgetView{}, newError(ErrInvalidArgument, fmt.Sprintf("invalid budget scope_kind %q", scopeKind), nil)
	}
	if scopeID == "" {
		return BudgetView{}, newError(ErrInvalidArgument, "scope_id is required", nil)
	}
	if scopeKind != "thread" {
		if period == "" {
			period = "month"
		}
		if !ValidBudgetPeriod(period) {
			return BudgetView{}, newError(ErrInvalidArgument, fmt.Sprintf("invalid budget period %q", period), nil)
		}
	} else {
		period = ""
	}

	var capMicro *int64
	var spentMicro int64

	err := s.store.Read(ctx, func(r *store.Reader) error {
		var err error
		capMicro, err = readBudgetCap(ctx, r, scopeKind, scopeID, period)
		if err != nil {
			return err
		}
		spentMicro, err = readBudgetSpent(ctx, r, scopeKind, scopeID, period, s.now())
		return err
	})
	if err != nil {
		return BudgetView{}, err
	}

	return buildBudgetView(scopeKind, scopeID, period, capMicro, spentMicro), nil
}

// SetBudget sets a positive budget cap or clears it to Unlimited (`CapMicro == nil`).
// Refuses `*CapMicro <= 0` so 0 is never accidentally persisted as a zero-spend cap (R50, Q6).
// Atomically audits `setting.changed` with old and new values (WP-199 step 4).
func (s *Service) SetBudget(ctx context.Context, in SetBudgetInput) (BudgetView, error) {
	actorID := strings.TrimSpace(in.ActorID)
	if actorID == "" {
		return BudgetView{}, newError(ErrUnauthenticated, "actor_id is required", nil)
	}
	scopeKind := strings.TrimSpace(in.ScopeKind)
	scopeID := strings.TrimSpace(in.ScopeID)
	period := strings.TrimSpace(in.Period)

	if !ValidBudgetScopeKind(scopeKind) {
		return BudgetView{}, newError(ErrInvalidArgument, fmt.Sprintf("invalid budget scope_kind %q", scopeKind), nil)
	}
	if scopeID == "" {
		return BudgetView{}, newError(ErrInvalidArgument, "scope_id is required", nil)
	}
	if scopeKind != "thread" {
		if period == "" {
			period = "month"
		}
		if !ValidBudgetPeriod(period) {
			return BudgetView{}, newError(ErrInvalidArgument, fmt.Sprintf("invalid budget period %q", period), nil)
		}
	} else {
		period = ""
	}

	// R50 / Q6: never store 0 or negative as a cap; nil means Unlimited.
	if in.CapMicro != nil && *in.CapMicro <= 0 {
		return BudgetView{}, newError(ErrInvalidArgument, "budget cap_micro must be positive; omit or pass nil for Unlimited", nil)
	}

	grants, err := s.resolveGrants(ctx, actorID, in.Roles)
	if err != nil {
		return BudgetView{}, fmt.Errorf("ledger: resolve roles for %s: %w", actorID, err)
	}

	var threadProjectID string
	if scopeKind == "thread" {
		if err := s.store.Read(ctx, func(r *store.Reader) error {
			var pid sql.NullString
			qerr := r.QueryRowContext(ctx, `SELECT project_id FROM thread WHERE id = ?`, scopeID).Scan(&pid)
			if errors.Is(qerr, sql.ErrNoRows) {
				return newError(ErrNotFound, fmt.Sprintf("thread %s not found", scopeID), nil)
			}
			if qerr != nil {
				return qerr
			}
			threadProjectID = pid.String
			return nil
		}); err != nil {
			return BudgetView{}, err
		}
	}

	if err := authorizeBudgetEdit(grants, scopeKind, scopeID, threadProjectID); err != nil {
		return BudgetView{}, err
	}

	var spentMicro int64
	err = s.store.Tx(ctx, func(w *store.Writer) error {
		var oldCap *int64
		if scopeKind == "thread" {
			var cur sql.NullInt64
			qerr := w.QueryRowContext(ctx, `SELECT budget_cap_micro FROM thread WHERE id = ?`, scopeID).Scan(&cur)
			if errors.Is(qerr, sql.ErrNoRows) {
				return newError(ErrNotFound, fmt.Sprintf("thread %s not found", scopeID), nil)
			}
			if qerr != nil {
				return qerr
			}
			if cur.Valid && cur.Int64 > 0 {
				v := cur.Int64
				oldCap = &v
			}
			if in.CapMicro == nil {
				if _, err := w.ExecContext(ctx, `UPDATE thread SET budget_cap_micro = NULL WHERE id = ?`, scopeID); err != nil {
					return err
				}
				if _, err := w.ExecContext(ctx, `DELETE FROM budget_alert WHERE scope_kind = 'thread' AND scope_id = ?`, scopeID); err != nil {
					return err
				}
			} else {
				if _, err := w.ExecContext(ctx, `UPDATE thread SET budget_cap_micro = ? WHERE id = ?`, *in.CapMicro, scopeID); err != nil {
					return err
				}
			}
		} else {
			var cur sql.NullInt64
			qerr := w.QueryRowContext(ctx,
				`SELECT cap_micro FROM budget WHERE scope_kind = ? AND scope_id = ? AND period = ?`,
				scopeKind, scopeID, period,
			).Scan(&cur)
			if qerr != nil && !errors.Is(qerr, sql.ErrNoRows) {
				return qerr
			}
			if cur.Valid && cur.Int64 > 0 {
				v := cur.Int64
				oldCap = &v
			}
			if in.CapMicro == nil {
				if _, err := w.ExecContext(ctx,
					`DELETE FROM budget WHERE scope_kind = ? AND scope_id = ? AND period = ?`,
					scopeKind, scopeID, period,
				); err != nil {
					return err
				}
				if _, err := w.ExecContext(ctx,
					`DELETE FROM budget_alert WHERE scope_kind = ? AND scope_id = ? AND (period = ? OR period LIKE ?)`,
					scopeKind, scopeID, period, period+":%",
				); err != nil {
					return err
				}
			} else {
				if _, err := w.ExecContext(ctx, `
					INSERT INTO budget (scope_kind, scope_id, period, cap_micro)
					VALUES (?, ?, ?, ?)
					ON CONFLICT(scope_kind, scope_id, period) DO UPDATE SET cap_micro = excluded.cap_micro`,
					scopeKind, scopeID, period, *in.CapMicro,
				); err != nil {
					return err
				}
			}
		}

		if s.audit != nil {
			target := fmt.Sprintf("budget:%s:%s", scopeKind, scopeID)
			if period != "" {
				target += ":" + period
			}
			var oldVal, newVal any
			if oldCap != nil {
				oldVal = *oldCap
			}
			if in.CapMicro != nil {
				newVal = *in.CapMicro
			}
			if err := s.audit.AppendTx(ctx, w, AuditEvent{
				Actor:  actorID,
				Action: "setting.changed",
				Target: target,
				Details: map[string]any{
					"key":        target,
					"scope_kind": scopeKind,
					"scope_id":   scopeID,
					"period":     period,
					"old":        oldVal,
					"new":        newVal,
				},
			}); err != nil {
				return fmt.Errorf("ledger: audit budget change: %w", err)
			}
		}
		return nil
	})
	if err != nil {
		return BudgetView{}, err
	}

	if err := s.store.Read(ctx, func(r *store.Reader) error {
		var rerr error
		spentMicro, rerr = readBudgetSpent(ctx, r, scopeKind, scopeID, period, s.now())
		return rerr
	}); err != nil {
		return BudgetView{}, err
	}

	return buildBudgetView(scopeKind, scopeID, period, in.CapMicro, spentMicro), nil
}

// ListBudgets returns all configured budgets (and thread budgets when scopeKind is "" or "thread").
// Absent/null caps mean Unlimited (R50).
func (s *Service) ListBudgets(ctx context.Context, scopeKind string) ([]BudgetView, error) {
	scopeKind = strings.TrimSpace(scopeKind)
	if scopeKind != "" && !ValidBudgetScopeKind(scopeKind) {
		return nil, newError(ErrInvalidArgument, fmt.Sprintf("invalid scope_kind %q", scopeKind), nil)
	}
	now := s.now()
	var out []BudgetView

	err := s.store.Read(ctx, func(r *store.Reader) error {
		if scopeKind != "thread" {
			q := `SELECT scope_kind, scope_id, period, cap_micro FROM budget WHERE 1=1`
			var args []any
			if scopeKind != "" {
				q += ` AND scope_kind = ?`
				args = append(args, scopeKind)
			}
			q += ` ORDER BY scope_kind, scope_id, period`
			rows, err := r.QueryContext(ctx, q, args...)
			if err != nil {
				return err
			}
			type rawBudget struct {
				kind, id, period string
				capMicro         *int64
			}
			var items []rawBudget
			for rows.Next() {
				var it rawBudget
				var capNull sql.NullInt64
				if err := rows.Scan(&it.kind, &it.id, &it.period, &capNull); err != nil {
					_ = rows.Close()
					return err
				}
				if capNull.Valid && capNull.Int64 > 0 {
					v := capNull.Int64
					it.capMicro = &v
				}
				items = append(items, it)
			}
			if err := rows.Close(); err != nil {
				return err
			}
			if err := rows.Err(); err != nil {
				return err
			}
			for _, it := range items {
				spent, err := readBudgetSpent(ctx, r, it.kind, it.id, it.period, now)
				if err != nil {
					return err
				}
				out = append(out, buildBudgetView(it.kind, it.id, it.period, it.capMicro, spent))
			}
		}

		if scopeKind == "" || scopeKind == "thread" {
			rows, err := r.QueryContext(ctx,
				`SELECT id, budget_cap_micro FROM thread WHERE budget_cap_micro IS NOT NULL AND budget_cap_micro > 0 ORDER BY id ASC`,
			)
			if err != nil {
				return err
			}
			type rawThread struct {
				id       string
				capMicro int64
			}
			var items []rawThread
			for rows.Next() {
				var it rawThread
				if err := rows.Scan(&it.id, &it.capMicro); err != nil {
					_ = rows.Close()
					return err
				}
				items = append(items, it)
			}
			if err := rows.Close(); err != nil {
				return err
			}
			if err := rows.Err(); err != nil {
				return err
			}
			for _, it := range items {
				spent, err := readBudgetSpent(ctx, r, "thread", it.id, "", now)
				if err != nil {
					return err
				}
				c := it.capMicro
				out = append(out, buildBudgetView("thread", it.id, "", &c, spent))
			}
		}
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("ledger: list budgets: %w", err)
	}
	return out, nil
}

// EvaluateBudgets evaluates nullable budget caps across thread, member, project, and organization
// scopes using policy.EvaluateBudget (R50, Q6). When every cap is nil (Unlimited), returns
// Allowed=true, Unlimited=true, Warnings=nil, Reason="" regardless of spend.
func (s *Service) EvaluateBudgets(ctx context.Context, in EvaluateBudgetInput) (policy.BudgetDecision, error) {
	period := strings.TrimSpace(in.Period)
	if period == "" {
		period = "month"
	}
	if !ValidBudgetPeriod(period) {
		return policy.BudgetDecision{}, newError(ErrInvalidArgument, fmt.Sprintf("invalid budget period %q", period), nil)
	}
	now := s.now()
	state := &policy.BudgetState{}

	err := s.store.Read(ctx, func(r *store.Reader) error {
		var err error
		if in.ThreadID != "" {
			if state.ThreadCapMicro, err = readBudgetCap(ctx, r, "thread", in.ThreadID, ""); err != nil {
				return err
			}
			if state.ThreadSpentMicro, err = readBudgetSpent(ctx, r, "thread", in.ThreadID, "", now); err != nil {
				return err
			}
		}
		if in.MemberID != "" {
			if state.MemberCapMicro, err = readBudgetCap(ctx, r, "member", in.MemberID, period); err != nil {
				return err
			}
			if state.MemberSpentMicro, err = readBudgetSpent(ctx, r, "member", in.MemberID, period, now); err != nil {
				return err
			}
		}
		if in.ProjectID != "" {
			if state.ProjectCapMicro, err = readBudgetCap(ctx, r, "project", in.ProjectID, period); err != nil {
				return err
			}
			if state.ProjectSpentMicro, err = readBudgetSpent(ctx, r, "project", in.ProjectID, period, now); err != nil {
				return err
			}
		}
		if in.OrgID != "" {
			if state.OrgCapMicro, err = readBudgetCap(ctx, r, "organization", in.OrgID, period); err != nil {
				return err
			}
			if state.OrgSpentMicro, err = readBudgetSpent(ctx, r, "organization", in.OrgID, period, now); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return policy.BudgetDecision{}, err
	}
	return policy.EvaluateBudget(state), nil
}

func authorizeBudgetEdit(grants []identity.RoleGrant, scopeKind, scopeID, threadProjectID string) error {
	if grantsSatisfy(grants, identity.ScopeAll, identity.RoleAdmin) {
		return nil
	}
	switch scopeKind {
	case "project":
		if grantsSatisfy(grants, "project:"+scopeID, identity.RoleLead) {
			return nil
		}
	case "thread":
		if threadProjectID != "" && grantsSatisfy(grants, "project:"+threadProjectID, identity.RoleLead) {
			return nil
		}
	}
	return newError(ErrRoleDenied, fmt.Sprintf("editing %s budget requires appropriate lead or admin role", scopeKind), nil)
}

func buildBudgetView(scopeKind, scopeID, period string, capMicro *int64, spentMicro int64) BudgetView {
	if capMicro == nil {
		return BudgetView{
			ScopeKind:    scopeKind,
			ScopeID:      scopeID,
			Period:       period,
			CapMicro:     nil,
			Unlimited:    true,
			DisplayLabel: LabelUnlimited,
			SpentMicro:   spentMicro,
			Warnings:     nil,
			AtCap:        false,
		}
	}
	c := *capMicro
	dec := policy.EvaluateBudget(&policy.BudgetState{
		ExtraScopes: []policy.BudgetScope{{
			ScopeKind:  scopeKind,
			ScopeID:    scopeID,
			CapMicro:   &c,
			SpentMicro: spentMicro,
		}},
	})
	return BudgetView{
		ScopeKind:    scopeKind,
		ScopeID:      scopeID,
		Period:       period,
		CapMicro:     &c,
		Unlimited:    false,
		DisplayLabel: fmt.Sprintf("%d", c),
		SpentMicro:   spentMicro,
		Warnings:     dec.Warnings,
		AtCap:        !dec.Allowed,
	}
}

func readBudgetCap(ctx context.Context, r *store.Reader, scopeKind, scopeID, period string) (*int64, error) {
	if scopeKind == "thread" {
		var cur sql.NullInt64
		err := r.QueryRowContext(ctx, `SELECT budget_cap_micro FROM thread WHERE id = ?`, scopeID).Scan(&cur)
		if errors.Is(err, sql.ErrNoRows) {
			return nil, newError(ErrNotFound, fmt.Sprintf("thread %s not found", scopeID), nil)
		}
		if err != nil {
			return nil, err
		}
		if !cur.Valid || cur.Int64 <= 0 {
			return nil, nil
		}
		v := cur.Int64
		return &v, nil
	}

	var cur sql.NullInt64
	err := r.QueryRowContext(ctx,
		`SELECT cap_micro FROM budget WHERE scope_kind = ? AND scope_id = ? AND period = ?`,
		scopeKind, scopeID, period,
	).Scan(&cur)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if !cur.Valid || cur.Int64 <= 0 {
		return nil, nil
	}
	v := cur.Int64
	return &v, nil
}

func readBudgetSpent(ctx context.Context, r *store.Reader, scopeKind, scopeID, period string, now time.Time) (int64, error) {
	sinceMs := periodStartMs(now, period)
	var spent int64
	var err error
	switch scopeKind {
	case "thread":
		err = r.QueryRowContext(ctx, `
			SELECT COALESCE(SUM(COALESCE(u.cost_micro, 0)), 0)
			FROM usage u
			INNER JOIN turn t ON t.id = u.turn_id
			WHERE t.thread_id = ?`,
			scopeID,
		).Scan(&spent)
	case "member":
		err = r.QueryRowContext(ctx, `
			SELECT COALESCE(SUM(COALESCE(u.cost_micro, 0)), 0)
			FROM usage u
			LEFT JOIN turn t ON t.id = u.turn_id
			LEFT JOIN run rn ON rn.id = u.run_id
			WHERE (t.initiator_id = ? OR rn.initiator_id = ?) AND u.at >= ?`,
			scopeID, scopeID, sinceMs,
		).Scan(&spent)
	case "project":
		err = r.QueryRowContext(ctx, `
			SELECT COALESCE(SUM(COALESCE(u.cost_micro, 0)), 0)
			FROM usage u
			INNER JOIN turn t ON t.id = u.turn_id
			INNER JOIN thread th ON th.id = t.thread_id
			WHERE th.project_id = ? AND u.at >= ?`,
			scopeID, sinceMs,
		).Scan(&spent)
	case "organization":
		err = r.QueryRowContext(ctx, `
			SELECT COALESCE(SUM(COALESCE(u.cost_micro, 0)), 0)
			FROM usage u
			WHERE u.org_id = ? AND u.at >= ?`,
			scopeID, sinceMs,
		).Scan(&spent)
	}
	return spent, err
}

func periodStartMs(now time.Time, period string) int64 {
	u := now.UTC()
	switch period {
	case "day":
		return time.Date(u.Year(), u.Month(), u.Day(), 0, 0, 0, 0, time.UTC).UnixMilli()
	case "week":
		wd := int(u.Weekday())
		if wd == 0 {
			wd = 7 // Sunday -> 6 days after Monday
		}
		mon := u.AddDate(0, 0, -(wd - 1))
		return time.Date(mon.Year(), mon.Month(), mon.Day(), 0, 0, 0, 0, time.UTC).UnixMilli()
	case "month":
		return time.Date(u.Year(), u.Month(), 1, 0, 0, 0, 0, time.UTC).UnixMilli()
	default:
		return 0
	}
}
