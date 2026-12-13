package ledger

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/CodeByVoid/guildhall/backend/internal/identity"
	"github.com/CodeByVoid/guildhall/backend/internal/store"
)

// AccountSpendSummary aggregates current-month metered usage for one provider account (WP-507).
type AccountSpendSummary struct {
	AccountID     string `json:"account_id"`
	Vendor        string `json:"vendor"`
	Mode          string `json:"mode"` // "api_key" | "cloud" | "subscription"
	Label         string `json:"label"`
	Enabled       bool   `json:"enabled"`
	WindowResetAt *int64 `json:"window_reset_at,omitempty"`
	TokensIn      int64  `json:"tokens_in"`
	TokensOut     int64  `json:"tokens_out"`
	CostMicro     int64  `json:"cost_micro"`
	UsageCount    int64  `json:"usage_count"`
}

// OrgMonthlySpend summarizes an organization's always-metered monthly spend alongside its optional
// nullable monthly budget cap (nil = "Unlimited", WP-507 / R50 / Q6).
type OrgMonthlySpend struct {
	OrgID                 string                `json:"org_id"`
	OrgName               string                `json:"org_name"`
	Period                string                `json:"period"` // "month"
	Month                 string                `json:"month"`  // YYYY-MM
	CapMicro              *int64                `json:"cap_micro,omitempty"`
	Unlimited             bool                  `json:"unlimited"`
	DisplayLabel          string                `json:"display_label"` // "Unlimited" when CapMicro == nil
	TotalCostMicro        int64                 `json:"total_cost_micro"`
	APIKeyCostMicro       int64                 `json:"api_key_cost_micro"`
	CloudCostMicro        int64                 `json:"cloud_cost_micro"`
	SubscriptionTokensIn  int64                 `json:"subscription_tokens_in"`
	SubscriptionTokensOut int64                 `json:"subscription_tokens_out"`
	TotalTokensIn         int64                 `json:"total_tokens_in"`
	TotalTokensOut        int64                 `json:"total_tokens_out"`
	WarningActive         bool                  `json:"warning_active"` // always false when Unlimited
	HardStopped           bool                  `json:"hard_stopped"`   // always false when Unlimited
	Accounts              []AccountSpendSummary `json:"accounts,omitempty"`
}

// SetOrgBudget sets a positive monthly budget for orgID, or clears it to Unlimited when capMicro is nil.
// Writes a `setting.changed` audit entry with old and new values (WP-507, WP-199).
func (s *Service) SetOrgBudget(ctx context.Context, actorID string, roles []identity.RoleGrant, orgID string, capMicro *int64) (BudgetView, error) {
	return s.SetBudget(ctx, SetBudgetInput{
		ActorID:   actorID,
		Roles:     roles,
		ScopeKind: "organization",
		ScopeID:   orgID,
		Period:    "month",
		CapMicro:  capMicro,
	})
}

// RemoveOrgBudget clears orgID's monthly budget back to nil ("Unlimited") and audits `setting.changed`.
func (s *Service) RemoveOrgBudget(ctx context.Context, actorID string, roles []identity.RoleGrant, orgID string) (BudgetView, error) {
	return s.SetOrgBudget(ctx, actorID, roles, orgID, nil)
}

// GetOrgMonthlySpend aggregates current-month spend & token usage for orgID across all accounts
// (both api_key and subscription usage-window accounts) alongside its nullable monthly budget (WP-507).
func (s *Service) GetOrgMonthlySpend(ctx context.Context, orgID string, at time.Time) (OrgMonthlySpend, error) {
	orgID = strings.TrimSpace(orgID)
	if orgID == "" {
		return OrgMonthlySpend{}, newError(ErrInvalidArgument, "org_id is required", nil)
	}
	if at.IsZero() {
		at = s.now()
	}
	atUTC := at.UTC()
	sinceMs := periodStartMs(atUTC, "month")
	monthEndMs := time.Date(atUTC.Year(), atUTC.Month()+1, 1, 0, 0, 0, 0, time.UTC).UnixMilli()

	var out OrgMonthlySpend
	err := s.store.Read(ctx, func(r *store.Reader) error {
		var orgName string
		qerr := r.QueryRowContext(ctx, `SELECT name FROM organization WHERE id = ?`, orgID).Scan(&orgName)
		if errors.Is(qerr, sql.ErrNoRows) {
			return newError(ErrNotFound, fmt.Sprintf("organization %s not found", orgID), nil)
		}
		if qerr != nil {
			return qerr
		}
		var err error
		out, err = queryOrgMonthlySpendSQL(ctx, r, orgID, orgName, atUTC, sinceMs, monthEndMs)
		return err
	})
	if err != nil {
		return OrgMonthlySpend{}, err
	}
	return out, nil
}

// ListOrgMonthlySpend returns monthly spend and nullable budget status ("Unlimited" when unset) for
// every organization in SQLite (WP-507 / WP-199 P19 › Budgets display).
func (s *Service) ListOrgMonthlySpend(ctx context.Context, at time.Time) ([]OrgMonthlySpend, error) {
	if at.IsZero() {
		at = s.now()
	}
	atUTC := at.UTC()
	sinceMs := periodStartMs(atUTC, "month")
	monthEndMs := time.Date(atUTC.Year(), atUTC.Month()+1, 1, 0, 0, 0, 0, time.UTC).UnixMilli()

	var out []OrgMonthlySpend
	err := s.store.Read(ctx, func(r *store.Reader) error {
		rows, err := r.QueryContext(ctx, `SELECT id, name FROM organization ORDER BY id ASC`)
		if err != nil {
			return err
		}
		type orgPair struct{ id, name string }
		var orgs []orgPair
		for rows.Next() {
			var o orgPair
			if serr := rows.Scan(&o.id, &o.name); serr != nil {
				_ = rows.Close()
				return serr
			}
			orgs = append(orgs, o)
		}
		if cerr := rows.Close(); cerr != nil {
			return cerr
		}
		if rerr := rows.Err(); rerr != nil {
			return rerr
		}
		for _, o := range orgs {
			item, err := queryOrgMonthlySpendSQL(ctx, r, o.id, o.name, atUTC, sinceMs, monthEndMs)
			if err != nil {
				return err
			}
			out = append(out, item)
		}
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("ledger: list org monthly spend: %w", err)
	}
	return out, nil
}

func queryOrgMonthlySpendSQL(
	ctx context.Context,
	r *store.Reader,
	orgID, orgName string,
	atUTC time.Time,
	sinceMs, monthEndMs int64,
) (OrgMonthlySpend, error) {
	capMicro, err := readBudgetCap(ctx, r, "organization", orgID, "month")
	if err != nil {
		return OrgMonthlySpend{}, err
	}

	out := OrgMonthlySpend{
		OrgID:   orgID,
		OrgName: orgName,
		Period:  "month",
		Month:   atUTC.Format("2006-01"),
	}

	if err := r.QueryRowContext(ctx, `
		SELECT COALESCE(SUM(COALESCE(tokens_in, 0)), 0),
		       COALESCE(SUM(COALESCE(tokens_out, 0)), 0),
		       COALESCE(SUM(COALESCE(cost_micro, 0)), 0)
		FROM usage
		WHERE org_id = ? AND at >= ? AND at < ?`,
		orgID, sinceMs, monthEndMs,
	).Scan(&out.TotalTokensIn, &out.TotalTokensOut, &out.TotalCostMicro); err != nil {
		return OrgMonthlySpend{}, fmt.Errorf("ledger: sum org %s monthly usage: %w", orgID, err)
	}

	rows, err := r.QueryContext(ctx, `
		SELECT pa.id, pa.vendor, pa.mode, COALESCE(pa.label, ''), COALESCE(pa.enabled, 1),
		       pa.window_reset_at,
		       COALESCE(SUM(COALESCE(u.tokens_in, 0)), 0),
		       COALESCE(SUM(COALESCE(u.tokens_out, 0)), 0),
		       COALESCE(SUM(COALESCE(u.cost_micro, 0)), 0),
		       COUNT(u.id)
		FROM provider_account pa
		LEFT JOIN usage u
		       ON u.provider_account_id = pa.id
		      AND u.org_id = pa.org_id
		      AND u.at >= ? AND u.at < ?
		WHERE pa.org_id = ?
		GROUP BY pa.id, pa.vendor, pa.mode, pa.label, pa.enabled, pa.window_reset_at
		ORDER BY pa.id ASC`,
		sinceMs, monthEndMs, orgID,
	)
	if err != nil {
		return OrgMonthlySpend{}, fmt.Errorf("ledger: query org %s accounts spend: %w", orgID, err)
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var (
			acc        AccountSpendSummary
			enabledInt int
			winReset   sql.NullInt64
		)
		if err := rows.Scan(&acc.AccountID, &acc.Vendor, &acc.Mode, &acc.Label, &enabledInt,
			&winReset, &acc.TokensIn, &acc.TokensOut, &acc.CostMicro, &acc.UsageCount); err != nil {
			return OrgMonthlySpend{}, err
		}
		acc.Enabled = enabledInt != 0
		if winReset.Valid && winReset.Int64 > 0 {
			v := winReset.Int64
			acc.WindowResetAt = &v
		}
		switch acc.Mode {
		case "api_key":
			out.APIKeyCostMicro += acc.CostMicro
		case "cloud":
			out.CloudCostMicro += acc.CostMicro
		case "subscription":
			out.SubscriptionTokensIn += acc.TokensIn
			out.SubscriptionTokensOut += acc.TokensOut
		}
		out.Accounts = append(out.Accounts, acc)
	}
	if err := rows.Err(); err != nil {
		return OrgMonthlySpend{}, err
	}

	if capMicro == nil {
		out.Unlimited = true
		out.DisplayLabel = LabelUnlimited
		out.WarningActive = false
		out.HardStopped = false
		return out, nil
	}

	c := *capMicro
	out.CapMicro = &c
	out.Unlimited = false
	out.DisplayLabel = fmt.Sprintf("%d", c)
	out.WarningActive = out.TotalCostMicro*100 >= c*80
	out.HardStopped = out.TotalCostMicro >= c
	return out, nil
}
