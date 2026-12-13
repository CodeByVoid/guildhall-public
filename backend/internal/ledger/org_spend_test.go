package ledger_test

import (
	"context"
	"testing"
	"time"

	"github.com/CodeByVoid/guildhall/backend/internal/identity"
	"github.com/CodeByVoid/guildhall/backend/internal/ledger"
	"github.com/CodeByVoid/guildhall/backend/internal/store"
)

func TestWP507_LedgerOrgMonthlySpendAndUnlimitedDefault(t *testing.T) {
	ctx := context.Background()
	env := newLedgerEnv(t)
	now := env.clock.Now().UTC()
	nowMs := now.UnixMilli()

	const (
		orgID   = "org_1"
		adminID = "mem_admin"
	)

	// Seed api_key + subscription provider accounts and monthly usage rows for org_1.
	if err := env.st.Tx(ctx, func(w *store.Writer) error {
		stmts := []struct {
			q    string
			args []any
		}{
			{`INSERT OR IGNORE INTO organization (id, name, kind, created_at) VALUES (?, 'Test Org', 'company', ?)`, []any{orgID, nowMs}},
			{`INSERT INTO provider_account (id, org_id, vendor, mode, label, enabled)
			  VALUES ('acc_api_1', ?, 'anthropic', 'api_key', 'Primary Key', 1)`, []any{orgID}},
			{`INSERT INTO provider_account (id, org_id, vendor, mode, label, enabled, window_reset_at)
			  VALUES ('acc_sub_1', ?, 'openai', 'subscription', 'Team Sub', 1, ?)`, []any{orgID, now.Add(2 * time.Hour).UnixMilli()}},
			{`INSERT INTO usage (id, org_id, provider_account_id, model, tokens_in, tokens_out, cost_micro, at)
			  VALUES ('usg_wp507_1', ?, 'acc_api_1', 'claude-sonnet-4-6', 100000, 40000, 85000000, ?)`, []any{orgID, nowMs}},
			{`INSERT INTO usage (id, org_id, provider_account_id, model, tokens_in, tokens_out, cost_micro, at)
			  VALUES ('usg_wp507_2', ?, 'acc_sub_1', 'gpt-5', 25000, 9000, 0, ?)`, []any{orgID, nowMs}},
		}
		for _, s := range stmts {
			if _, err := w.ExecContext(ctx, s.q, s.args...); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatalf("seed org usage: %v", err)
	}

	// 1. Default: no org budget set -> Unlimited=true, DisplayLabel="Unlimited", WarningActive=false, HardStopped=false, spend metered!
	sp, err := env.svc.GetOrgMonthlySpend(ctx, orgID, now)
	if err != nil {
		t.Fatalf("GetOrgMonthlySpend: %v", err)
	}
	if !sp.Unlimited || sp.CapMicro != nil || sp.DisplayLabel != ledger.LabelUnlimited ||
		sp.WarningActive || sp.HardStopped ||
		sp.TotalCostMicro != 85_000_000 || sp.APIKeyCostMicro != 85_000_000 ||
		sp.SubscriptionTokensIn != 25_000 || len(sp.Accounts) != 2 {
		t.Fatalf("unexpected unlimited org spend summary: %+v", sp)
	}

	list, err := env.svc.ListOrgMonthlySpend(ctx, now)
	if err != nil || len(list) == 0 || list[0].DisplayLabel != ledger.LabelUnlimited {
		t.Fatalf("ListOrgMonthlySpend = (%+v, %v)", list, err)
	}

	// 2. Set explicit $100 cap -> 85% shows WarningActive=true, HardStopped=false.
	adminGrants := []identity.RoleGrant{{MemberID: adminID, Role: identity.RoleSuperAdmin, Scope: identity.ScopeAll}}
	cap100 := int64(100_000_000)
	if _, err := env.svc.SetOrgBudget(ctx, adminID, adminGrants, orgID, &cap100); err != nil {
		t.Fatalf("SetOrgBudget: %v", err)
	}
	sp85, err := env.svc.GetOrgMonthlySpend(ctx, orgID, now)
	if err != nil || sp85.Unlimited || !sp85.WarningActive || sp85.HardStopped {
		t.Fatalf("GetOrgMonthlySpend at 85%% = (%+v, %v), want WarningActive=true HardStopped=false", sp85, err)
	}

	// 3. Lower cap to $80 -> 85M >= 80M shows HardStopped=true.
	cap80 := int64(80_000_000)
	if _, err := env.svc.SetOrgBudget(ctx, adminID, adminGrants, orgID, &cap80); err != nil {
		t.Fatalf("SetOrgBudget(80): %v", err)
	}
	spHard, err := env.svc.GetOrgMonthlySpend(ctx, orgID, now)
	if err != nil || !spHard.HardStopped {
		t.Fatalf("GetOrgMonthlySpend at 106%% = (%+v, %v), want HardStopped=true", spHard, err)
	}

	// 4. Remove budget -> immediately returns to Unlimited with spend preserved!
	if _, err := env.svc.RemoveOrgBudget(ctx, adminID, adminGrants, orgID); err != nil {
		t.Fatalf("RemoveOrgBudget: %v", err)
	}
	spUnlim, err := env.svc.GetOrgMonthlySpend(ctx, orgID, now)
	if err != nil || !spUnlim.Unlimited || spUnlim.DisplayLabel != ledger.LabelUnlimited || spUnlim.WarningActive || spUnlim.HardStopped || spUnlim.TotalCostMicro != 85_000_000 {
		t.Fatalf("GetOrgMonthlySpend after remove = (%+v, %v), want Unlimited + metered spend", spUnlim, err)
	}
}
