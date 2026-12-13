package providers

import (
	"context"
	"database/sql"
	"fmt"
	"strconv"
	"strings"

	"github.com/CodeByVoid/guildhall/backend/internal/store"
)

// WP-507 [Approved A7] API spend guardrail constants (Master Plan Part 10.6, Part 20 C8, Part 23·A7).
const (
	// LabelUnlimited is the canonical display label when an organization's monthly budget is nil (R50 / Q6).
	LabelUnlimited = "Unlimited"

	// HardAlertPercent is the 100% hard-stop threshold for api_key/cloud accounts when an admin has set a cap.
	HardAlertPercent = 100

	// AlertKindBudgetThreshold is the 80% warning alert kind routed through internal/alerts to on-duty.
	AlertKindBudgetThreshold = "budget_threshold"

	// AlertKindBudgetCapReached is the 100% hard-stop alert kind routed through internal/alerts to on-duty.
	AlertKindBudgetCapReached = "budget_cap_reached"
)

// SubscriptionWindowStatus tracks one subscription provider account's usage window and token counts.
// Subscription accounts are tracked strictly by usage windows and are NEVER hard-stopped by org budgets.
type SubscriptionWindowStatus struct {
	AccountID     string `json:"account_id"`
	Vendor        string `json:"vendor"`
	Label         string `json:"label"`
	Enabled       bool   `json:"enabled"`
	WindowResetAt *int64 `json:"window_reset_at,omitempty"`
	RateLimited   bool   `json:"rate_limited"`
	TokensIn      int64  `json:"tokens_in"`
	TokensOut     int64  `json:"tokens_out"`
	UsageCount    int64  `json:"usage_count"`
}

// OrgBudgetStatus is the complete monthly spend and nullable guardrail view for one organization (WP-507).
// When OrgBudgetMicros is nil (the default), Unlimited is true, DisplayLimit is "Unlimited",
// WarningActive is false, and HardStopped is false regardless of SpentMicros.
type OrgBudgetStatus struct {
	OrgID                 string                     `json:"org_id"`
	Period                string                     `json:"period"`
	OrgBudgetMicros       *int64                     `json:"org_budget_micros,omitempty"`
	DisplayLimit          string                     `json:"display_limit"`
	Unlimited             bool                       `json:"unlimited"`
	SpentMicros           int64                      `json:"spent_micros"`
	APIKeySpentMicros     int64                      `json:"api_key_spent_micros"`
	CloudSpentMicros      int64                      `json:"cloud_spent_micros"`
	SubscriptionTokensIn  int64                      `json:"subscription_tokens_in"`
	SubscriptionTokensOut int64                      `json:"subscription_tokens_out"`
	SubscriptionWindows   []SubscriptionWindowStatus `json:"subscription_windows,omitempty"`
	PercentUsed           float64                    `json:"percent_used"`
	WarningActive         bool                       `json:"warning_active"`
	HardStopped           bool                       `json:"hard_stopped"`
}

// OrgSpendDecision is returned by CheckOrgSpend when evaluating whether a new turn may run.
// When Unlimited is true (org_budget_micros == nil), Allowed is ALWAYS true, WarningActive and
// HardStopped are ALWAYS false, and zero alerts or budget_alert rows are produced.
type OrgSpendDecision struct {
	OrgID          string          `json:"org_id"`
	AccountMode    ProviderMode    `json:"account_mode"`
	Allowed        bool            `json:"allowed"`
	Unlimited      bool            `json:"unlimited"`
	DisplayLimit   string          `json:"display_limit"`
	CapMicros      *int64          `json:"cap_micros,omitempty"`
	SpentMicros    int64           `json:"spent_micros"`
	PercentUsed    float64         `json:"percent_used"`
	WarningActive  bool            `json:"warning_active"`
	HardStopped    bool            `json:"hard_stopped"`
	Alert80Raised  bool            `json:"alert_80_raised"`
	Alert100Raised bool            `json:"alert_100_raised"`
	Warnings       []BudgetWarning `json:"warnings,omitempty"`
	Err            error           `json:"-"`
}

// SetOrgBudget sets a positive monthly API spend budget for orgID, or clears it back to Unlimited
// when budgetMicros is nil (WP-507, R50 / Q6). Atomically audits `setting.changed` with old & new value.
func (s *Service) SetOrgBudget(ctx context.Context, actorID, orgID string, budgetMicros *int64) (OrgBudgetStatus, error) {
	orgID = strings.TrimSpace(orgID)
	if orgID == "" {
		return OrgBudgetStatus{}, newError(ErrInvalidArgument, "organization id is required", nil)
	}
	if _, err := s.GetOrganization(ctx, orgID); err != nil {
		return OrgBudgetStatus{}, err
	}
	if _, err := s.SaveBudget(ctx, actorID, SaveBudgetInput{
		ScopeKind: "organization",
		ScopeID:   orgID,
		Period:    "month",
		CapMicro:  budgetMicros,
	}); err != nil {
		return OrgBudgetStatus{}, err
	}
	return s.GetOrgBudget(ctx, orgID)
}

// RemoveOrgBudget clears orgID's monthly budget back to nil ("Unlimited"), clears any monthly
// budget_alert deduplication rows for orgID, audits `setting.changed`, and immediately re-allows turns.
func (s *Service) RemoveOrgBudget(ctx context.Context, actorID, orgID string) (OrgBudgetStatus, error) {
	return s.SetOrgBudget(ctx, actorID, orgID, nil)
}

// GetOrgBudget returns orgID's nullable monthly budget ("Unlimited" when unset) alongside always-on
// monthly spend metering across api_key, cloud, and subscription usage-window accounts (WP-507).
func (s *Service) GetOrgBudget(ctx context.Context, orgID string) (OrgBudgetStatus, error) {
	orgID = strings.TrimSpace(orgID)
	if orgID == "" {
		return OrgBudgetStatus{}, newError(ErrInvalidArgument, "organization id is required", nil)
	}
	if _, err := s.GetOrganization(ctx, orgID); err != nil {
		return OrgBudgetStatus{}, err
	}

	capVal, hasCap, err := s.lookupBudgetCap(ctx, "organization", orgID, "month")
	if err != nil {
		return OrgBudgetStatus{}, err
	}

	nowUTC := s.now().UTC()
	nowMs := nowUTC.UnixMilli()
	sinceMs := periodStartMs(nowUTC, "month")

	var (
		totalSpent int64
		apiSpent   int64
		cloudSpent int64
		subTokIn   int64
		subTokOut  int64
		subWindows []SubscriptionWindowStatus
	)

	err = s.store.Read(ctx, func(r *store.Reader) error {
		// Total monthly spend across all org usage rows (including rows without a provider_account_id).
		if err := r.QueryRowContext(ctx,
			`SELECT COALESCE(SUM(COALESCE(cost_micro, 0)), 0) FROM usage WHERE org_id = ? AND at >= ?`,
			orgID, sinceMs,
		).Scan(&totalSpent); err != nil {
			return fmt.Errorf("providers: sum org monthly spend: %w", err)
		}

		// Breakdown by provider account mode for this organization.
		rows, err := r.QueryContext(ctx, `
			SELECT pa.id, pa.vendor, pa.mode, COALESCE(pa.label, ''), COALESCE(pa.enabled, 1),
			       pa.window_reset_at,
			       COALESCE(SUM(COALESCE(u.tokens_in, 0)), 0),
			       COALESCE(SUM(COALESCE(u.tokens_out, 0)), 0),
			       COALESCE(SUM(COALESCE(u.cost_micro, 0)), 0),
			       COUNT(u.id)
			FROM provider_account pa
			LEFT JOIN usage u ON u.provider_account_id = pa.id AND u.org_id = pa.org_id AND u.at >= ?
			WHERE pa.org_id = ?
			GROUP BY pa.id, pa.vendor, pa.mode, pa.label, pa.enabled, pa.window_reset_at
			ORDER BY pa.id ASC`,
			sinceMs, orgID,
		)
		if err != nil {
			return fmt.Errorf("providers: query org account usage breakdown: %w", err)
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			var (
				accID, vendor, modeStr, label string
				enabledInt                    int
				winReset                      sql.NullInt64
				tokIn, tokOut, cost, cnt      int64
			)
			if err := rows.Scan(&accID, &vendor, &modeStr, &label, &enabledInt, &winReset, &tokIn, &tokOut, &cost, &cnt); err != nil {
				return err
			}
			switch ProviderMode(modeStr) {
			case ModeAPIKey:
				apiSpent += cost
			case ModeCloud:
				cloudSpent += cost
			case ModeSubscription:
				subTokIn += tokIn
				subTokOut += tokOut
				sw := SubscriptionWindowStatus{
					AccountID:  accID,
					Vendor:     vendor,
					Label:      label,
					Enabled:    enabledInt != 0,
					TokensIn:   tokIn,
					TokensOut:  tokOut,
					UsageCount: cnt,
				}
				if winReset.Valid && winReset.Int64 > 0 {
					v := winReset.Int64
					sw.WindowResetAt = &v
					sw.RateLimited = v > nowMs
				}
				subWindows = append(subWindows, sw)
			}
		}
		return rows.Err()
	})
	if err != nil {
		return OrgBudgetStatus{}, err
	}

	status := OrgBudgetStatus{
		OrgID:                 orgID,
		Period:                "month",
		SpentMicros:           totalSpent,
		APIKeySpentMicros:     apiSpent,
		CloudSpentMicros:      cloudSpent,
		SubscriptionTokensIn:  subTokIn,
		SubscriptionTokensOut: subTokOut,
		SubscriptionWindows:   subWindows,
	}
	if !hasCap {
		status.Unlimited = true
		status.DisplayLimit = LabelUnlimited
		return status, nil
	}

	c := capVal
	status.OrgBudgetMicros = &c
	status.DisplayLimit = formatMicroUSD(c)
	status.Unlimited = false
	status.PercentUsed = (float64(totalSpent) * 100.0) / float64(c)
	status.WarningActive = totalSpent*100 >= c*softAlertPercent
	status.HardStopped = totalSpent >= c
	return status, nil
}

// CheckOrgSpend evaluates the WP-507 [Approved A7] per-organization monthly spend guardrail:
//   - If org_budget_micros == nil (Unlimited, default): ALWAYS allows turn, emits ZERO warnings,
//     ZERO banners, ZERO budget_alert rows, and ZERO alerts even at 10× typical spend.
//   - If org_budget_micros != nil:
//   - At >= 80%: raises deduplicated `budget_threshold` warning alert ONCE per org/month via
//     `alerts.Service` to the on-duty person.
//   - At >= 100% for `api_key` (or `cloud`) accounts: hard-stops new turns with canonical
//     `resource_exhausted/budget_cap` (including cap and spend details) and raises deduplicated
//     `budget_cap_reached` alert via `alerts.Service` to the on-duty person.
//   - Subscription accounts are tracked by usage windows only and are NEVER hard-stopped.
func (s *Service) CheckOrgSpend(ctx context.Context, orgID string, accountMode ProviderMode) (OrgSpendDecision, error) {
	orgID = strings.TrimSpace(orgID)
	if orgID == "" {
		return OrgSpendDecision{}, newError(ErrInvalidArgument, "organization id is required", nil)
	}
	if accountMode == "" {
		accountMode = ModeAPIKey
	}

	spent, err := s.spentForScope(ctx, "organization", orgID, "month")
	if err != nil {
		return OrgSpendDecision{}, err
	}

	capVal, hasCap, err := s.lookupBudgetCap(ctx, "organization", orgID, "month")
	if err != nil {
		return OrgSpendDecision{}, err
	}
	if !hasCap {
		// R50 / Q6: nil = Unlimited -> zero warnings, zero alerts, zero hard stops.
		return OrgSpendDecision{
			OrgID:        orgID,
			AccountMode:  accountMode,
			Allowed:      true,
			Unlimited:    true,
			DisplayLimit: LabelUnlimited,
			SpentMicros:  spent,
		}, nil
	}

	c := capVal
	scopeLabel := fmt.Sprintf("organization:%s:month", orgID)
	s.deps.Metrics.SetBudgetRatio(scopeLabel, float64(spent)/float64(c))

	dec := OrgSpendDecision{
		OrgID:        orgID,
		AccountMode:  accountMode,
		Allowed:      true,
		Unlimited:    false,
		DisplayLimit: formatMicroUSD(c),
		CapMicros:    &c,
		SpentMicros:  spent,
		PercentUsed:  (float64(spent) * 100.0) / float64(c),
	}

	if spent*100 >= c*softAlertPercent {
		dec.WarningActive = true
		dec.Warnings = append(dec.Warnings, BudgetWarning{
			ScopeKind:  "organization",
			ScopeID:    orgID,
			Period:     "month",
			CapMicro:   c,
			SpentMicro: spent,
			Level:      softAlertPercent,
		})
		dec.Alert80Raised = s.maybeRaiseSoftBudgetAlertBool(ctx, "organization", orgID, "month", c, spent)
	}

	if spent >= c && (accountMode == ModeAPIKey || accountMode == ModeCloud) {
		dec.Allowed = false
		dec.HardStopped = true
		dec.Alert100Raised = s.maybeRaiseHardBudgetAlert(ctx, "organization", orgID, "month", c, spent)
		s.recordAudit(ctx, "guildhall-hub", "budget.hard_stop", scopeLabel, map[string]any{
			"scope_kind":   "organization",
			"scope_id":     orgID,
			"period":       "month",
			"account_mode": string(accountMode),
			"cap_micro":    c,
			"spent_micro":  spent,
		})
		capErr := budgetCapError(BudgetCheckResult{
			Allowed:       false,
			Exceeded:      true,
			ExceededScope: &BudgetScope{ScopeKind: "organization", ScopeID: orgID, Period: "month"},
			CapMicro:      c,
			SpentMicro:    spent,
		})
		dec.Err = capErr
		return dec, capErr
	}

	return dec, nil
}

func (s *Service) maybeRaiseSoftBudgetAlertBool(ctx context.Context, scopeKind, scopeID, period string, capMicro, spent int64) bool {
	periodKey := periodBucketKey(s.now().UTC(), period)
	nowMs := s.now().UTC().UnixMilli()
	var inserted bool
	err := s.store.Tx(ctx, func(w *store.Writer) error {
		res, err := w.ExecContext(ctx, `INSERT OR IGNORE INTO budget_alert (scope_kind, scope_id, period, level, sent_at)
			VALUES (?, ?, ?, ?, ?)`,
			scopeKind, scopeID, periodKey, softAlertPercent, nowMs,
		)
		if err != nil {
			return err
		}
		n, _ := res.RowsAffected()
		inserted = n > 0
		return nil
	})
	if err != nil || !inserted {
		return false
	}
	target := fmt.Sprintf("%s:%s:%s", scopeKind, scopeID, period)
	_ = s.deps.Alerts.Raise(ctx, Alert{
		Kind:      AlertKindBudgetThreshold,
		Severity:  "warning",
		Subject:   target,
		DedupeKey: AlertKindBudgetThreshold + ":" + scopeKind + ":" + scopeID + ":" + periodKey,
		Detail: map[string]any{
			"scope_kind":  scopeKind,
			"scope_id":    scopeID,
			"period":      period,
			"level":       softAlertPercent,
			"cap_micro":   capMicro,
			"spent_micro": spent,
		},
	})
	s.recordAudit(ctx, "guildhall-hub", "budget.alert", target, map[string]any{
		"scope_kind":  scopeKind,
		"scope_id":    scopeID,
		"period":      period,
		"level":       softAlertPercent,
		"cap_micro":   capMicro,
		"spent_micro": spent,
	})
	return true
}

func (s *Service) maybeRaiseHardBudgetAlert(ctx context.Context, scopeKind, scopeID, period string, capMicro, spent int64) bool {
	periodKey := periodBucketKey(s.now().UTC(), period)
	nowMs := s.now().UTC().UnixMilli()
	var inserted bool
	err := s.store.Tx(ctx, func(w *store.Writer) error {
		res, err := w.ExecContext(ctx, `INSERT OR IGNORE INTO budget_alert (scope_kind, scope_id, period, level, sent_at)
			VALUES (?, ?, ?, ?, ?)`,
			scopeKind, scopeID, periodKey, HardAlertPercent, nowMs,
		)
		if err != nil {
			return err
		}
		n, _ := res.RowsAffected()
		inserted = n > 0
		return nil
	})
	if err != nil || !inserted {
		return false
	}
	target := fmt.Sprintf("%s:%s:%s", scopeKind, scopeID, period)
	_ = s.deps.Alerts.Raise(ctx, Alert{
		Kind:      AlertKindBudgetCapReached,
		Severity:  "warning",
		Subject:   target,
		DedupeKey: AlertKindBudgetCapReached + ":" + scopeKind + ":" + scopeID + ":" + periodKey,
		Detail: map[string]any{
			"scope_kind":  scopeKind,
			"scope_id":    scopeID,
			"period":      period,
			"level":       HardAlertPercent,
			"cap_micro":   capMicro,
			"spent_micro": spent,
		},
	})
	s.recordAudit(ctx, "guildhall-hub", "budget.cap_reached", target, map[string]any{
		"scope_kind":  scopeKind,
		"scope_id":    scopeID,
		"period":      period,
		"level":       HardAlertPercent,
		"cap_micro":   capMicro,
		"spent_micro": spent,
	})
	return true
}

func budgetCapError(res BudgetCheckResult) *Error {
	scopeKind := "organization"
	scopeID := ""
	period := "month"
	if res.ExceededScope != nil {
		if res.ExceededScope.ScopeKind != "" {
			scopeKind = res.ExceededScope.ScopeKind
		}
		scopeID = res.ExceededScope.ScopeID
		if res.ExceededScope.Period != "" {
			period = res.ExceededScope.Period
		}
	}
	msg := fmt.Sprintf("%s budget cap reached (spent %s of %s cap)",
		scopeKind, formatMicroUSD(res.SpentMicro), formatMicroUSD(res.CapMicro))
	err := newError(ErrBudgetCap, msg, nil)
	err.Params = map[string]string{
		"scope_kind":  scopeKind,
		"scope_id":    scopeID,
		"period":      period,
		"cap_micro":   strconv.FormatInt(res.CapMicro, 10),
		"spent_micro": strconv.FormatInt(res.SpentMicro, 10),
	}
	return err
}

func formatMicroUSD(micros int64) string {
	neg := micros < 0
	if neg {
		micros = -micros
	}
	dollars := micros / 1_000_000
	cents := (micros % 1_000_000) / 10_000
	prefix := "$"
	if neg {
		prefix = "-$"
	}
	return fmt.Sprintf("%s%d.%02d", prefix, dollars, cents)
}
