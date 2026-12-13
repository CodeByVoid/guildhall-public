package turns

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"sync"

	"github.com/CodeByVoid/guildhall/backend/internal/store"
)

// ScopeCap configures nullable budget limits for one scope (R50, Q6, Dev Plan §0.2 item 26).
// nil fields ALWAYS mean Unlimited; never store 0 to mean Unlimited.
type ScopeCap struct {
	CapMicro  *int64 // nullable micro-currency cap
	CapTokens *int64 // nullable token-count cap (tokens_in + tokens_out)
}

type scopeKey struct {
	kind   string
	id     string
	period string
}

// NullableBudgetChecker evaluates optional per-scope micro-currency and token-count caps alongside
// SQLite `thread.budget_cap_micro` and `budget.cap_micro` while strictly enforcing R50 / Q6:
//   - When every cap across thread, member, project, and organization is null, HasAnyCap returns
//     false so Scheduler NEVER calls CheckBudget and ZERO budget warnings or stops occur.
//   - When any cap is non-null, CheckBudget evaluates cumulative metered spend (cost_micro and/or
//     total tokens) and triggers `budget_cap` as soon as spend >= cap.
type NullableBudgetChecker struct {
	store *store.Store

	mu   sync.RWMutex
	caps map[scopeKey]ScopeCap
}

var _ BudgetChecker = (*NullableBudgetChecker)(nil)

// NewNullableBudgetChecker creates a BudgetChecker backed by SQLite plus optional nullable
// in-memory overrides (e.g. per-thread token caps for testing or custom rules).
func NewNullableBudgetChecker(st *store.Store) *NullableBudgetChecker {
	return &NullableBudgetChecker{
		store: st,
		caps:  make(map[scopeKey]ScopeCap),
	}
}

// SetCap configures nullable micro and/or token caps for (scopeKind, scopeID, period).
// Passing both nil clears the scope back to Unlimited (R50).
func (b *NullableBudgetChecker) SetCap(scopeKind, scopeID, period string, capMicro, capTokens *int64) {
	if period == "" {
		period = "month"
	}
	k := scopeKey{kind: scopeKind, id: scopeID, period: period}
	b.mu.Lock()
	defer b.mu.Unlock()
	if capMicro == nil && capTokens == nil {
		delete(b.caps, k)
		return
	}
	b.caps[k] = ScopeCap{
		CapMicro:  cloneInt64Ptr(capMicro),
		CapTokens: cloneInt64Ptr(capTokens),
	}
}

// HasAnyCap reports whether at least one scope in scopes has a non-null cap (in memory or SQLite).
func (b *NullableBudgetChecker) HasAnyCap(ctx context.Context, scopes []BudgetScope) (bool, error) {
	b.mu.RLock()
	for _, sc := range scopes {
		period := sc.Period
		if period == "" {
			period = "month"
		}
		if c, ok := b.caps[scopeKey{kind: sc.ScopeKind, id: sc.ScopeID, period: period}]; ok {
			if (c.CapMicro != nil && *c.CapMicro > 0) || (c.CapTokens != nil && *c.CapTokens > 0) {
				b.mu.RUnlock()
				return true, nil
			}
		}
	}
	b.mu.RUnlock()

	return sqlHasAnyBudgetCap(ctx, b.store, scopes)
}

// CheckBudget compares cumulative spend against all non-null caps across scopes.
func (b *NullableBudgetChecker) CheckBudget(ctx context.Context, req BudgetCheckRequest) (BudgetCheckResult, error) {
	out := BudgetCheckResult{Allowed: true, Unlimited: true}

	b.mu.RLock()
	localCaps := make(map[scopeKey]ScopeCap, len(req.Scopes))
	for _, sc := range req.Scopes {
		period := sc.Period
		if period == "" {
			period = "month"
		}
		k := scopeKey{kind: sc.ScopeKind, id: sc.ScopeID, period: period}
		if c, ok := b.caps[k]; ok {
			localCaps[k] = c
		}
	}
	b.mu.RUnlock()

	for _, sc := range req.Scopes {
		if sc.ScopeKind == "" || sc.ScopeID == "" {
			continue
		}
		period := sc.Period
		if period == "" {
			period = "month"
		}
		k := scopeKey{kind: sc.ScopeKind, id: sc.ScopeID, period: period}
		if c, ok := localCaps[k]; ok {
			if c.CapTokens != nil && *c.CapTokens > 0 {
				out.Unlimited = false
				spentTokens, err := b.spentTokensForScope(ctx, sc.ScopeKind, sc.ScopeID, req)
				if err != nil {
					return BudgetCheckResult{}, err
				}
				if spentTokens >= *c.CapTokens {
					exceeded := sc
					exceeded.Period = period
					return BudgetCheckResult{
						Allowed:       false,
						Unlimited:     false,
						ExceededScope: &exceeded,
						CapValue:      *c.CapTokens,
						SpentValue:    spentTokens,
						Unit:          "tokens",
					}, nil
				}
			}
			if c.CapMicro != nil && *c.CapMicro > 0 {
				out.Unlimited = false
				spentMicro, err := b.spentMicroForScope(ctx, sc.ScopeKind, sc.ScopeID, req)
				if err != nil {
					return BudgetCheckResult{}, err
				}
				if spentMicro >= *c.CapMicro {
					exceeded := sc
					exceeded.Period = period
					return BudgetCheckResult{
						Allowed:       false,
						Unlimited:     false,
						ExceededScope: &exceeded,
						CapValue:      *c.CapMicro,
						SpentValue:    spentMicro,
						Unit:          "micro",
					}, nil
				}
			}
		}
	}

	sqlRes, err := sqlCheckBudget(ctx, b.store, req)
	if err != nil {
		return BudgetCheckResult{}, err
	}
	if !sqlRes.Unlimited {
		out.Unlimited = false
	}
	if !sqlRes.Allowed {
		return sqlRes, nil
	}
	return out, nil
}

func (b *NullableBudgetChecker) spentTokensForScope(ctx context.Context, scopeKind, scopeID string, req BudgetCheckRequest) (int64, error) {
	if b.store == nil {
		return req.TurnTokensIn + req.TurnTokensOut, nil
	}
	var total sql.NullInt64
	err := b.store.Read(ctx, func(r *store.Reader) error {
		switch scopeKind {
		case "thread":
			return r.QueryRowContext(ctx, `
				SELECT COALESCE(SUM(u.tokens_in + u.tokens_out), 0)
				FROM usage u
				JOIN turn t ON t.id = u.turn_id
				WHERE t.thread_id = ?`, scopeID).Scan(&total)
		case "member":
			return r.QueryRowContext(ctx, `
				SELECT COALESCE(SUM(u.tokens_in + u.tokens_out), 0)
				FROM usage u
				JOIN turn t ON t.id = u.turn_id
				WHERE t.initiator_id = ?`, scopeID).Scan(&total)
		case "project":
			return r.QueryRowContext(ctx, `
				SELECT COALESCE(SUM(u.tokens_in + u.tokens_out), 0)
				FROM usage u
				JOIN turn t ON t.id = u.turn_id
				JOIN thread th ON th.id = t.thread_id
				WHERE th.project_id = ?`, scopeID).Scan(&total)
		case "organization":
			return r.QueryRowContext(ctx, `
				SELECT COALESCE(SUM(tokens_in + tokens_out), 0)
				FROM usage
				WHERE org_id = ?`, scopeID).Scan(&total)
		default:
			return nil
		}
	})
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return 0, fmt.Errorf("turns: sum tokens for %s:%s: %w", scopeKind, scopeID, err)
	}
	turnTokens := req.TurnTokensIn + req.TurnTokensOut
	if turnTokens > total.Int64 {
		return turnTokens, nil
	}
	return total.Int64, nil
}

func (b *NullableBudgetChecker) spentMicroForScope(ctx context.Context, scopeKind, scopeID string, req BudgetCheckRequest) (int64, error) {
	if b.store == nil {
		return req.TurnCostMicro, nil
	}
	var spent int64
	err := b.store.Read(ctx, func(r *store.Reader) error {
		var qerr error
		spent, qerr = sqlSpentMicroForScope(ctx, r, scopeKind, scopeID)
		return qerr
	})
	if err != nil {
		return 0, err
	}
	if req.TurnCostMicro > spent {
		return req.TurnCostMicro, nil
	}
	return spent, nil
}
