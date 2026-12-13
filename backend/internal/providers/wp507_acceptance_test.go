package providers_test

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"

	connect "connectrpc.com/connect/v2"

	"github.com/CodeByVoid/guildhall/backend/internal/alerts"
	"github.com/CodeByVoid/guildhall/backend/internal/api"
	"github.com/CodeByVoid/guildhall/backend/internal/audit"
	"github.com/CodeByVoid/guildhall/backend/internal/identity"
	"github.com/CodeByVoid/guildhall/backend/internal/ledger"
	"github.com/CodeByVoid/guildhall/backend/internal/limits"
	"github.com/CodeByVoid/guildhall/backend/internal/onduty"
	"github.com/CodeByVoid/guildhall/backend/internal/providers"
	"github.com/CodeByVoid/guildhall/backend/internal/secrets"
	"github.com/CodeByVoid/guildhall/backend/internal/settings"
	"github.com/CodeByVoid/guildhall/backend/internal/store"
	"github.com/CodeByVoid/guildhall/backend/internal/testkit"
)

type wp507RoleDir struct {
	admins []string
}

func (d wp507RoleDir) IsAdmin(_ context.Context, memberID string) (bool, error) {
	for _, id := range d.admins {
		if id == memberID {
			return true, nil
		}
	}
	return false, nil
}

func (d wp507RoleDir) ListActiveAdminIDs(_ context.Context) ([]string, error) {
	return append([]string(nil), d.admins...), nil
}

// TestWP507_OrgAPISpendGuardrailsAcceptance verifies WP-507 [Approved A7] end to end with real
// SQLite, real alerts.Service + onduty.Service, real audit.Log, real ledger.Service, and real
// providers.Service:
//  1. Default nullable budget (nil = "Unlimited"): 10× typical spend produces ZERO alerts, ZERO
//     banners/warnings, ZERO stops, while spend is ALWAYS metered and displayed.
//  2. Explicit org monthly budget set via SetOrgBudget (audited `setting.changed`):
//     - At 80%: raises exactly ONE deduplicated warning alert via alerts.Service to on-duty person.
//     - At 100% for api_key accounts: hard-stops new turns with canonical
//     `resource_exhausted/budget_cap` (cap & spend details) and raises `budget_cap_reached`
//     alert via alerts.Service; subscription accounts remain tracked by usage windows and are
//     NEVER hard-stopped.
//  3. Removing the budget via RemoveOrgBudget (`nil`, audited `setting.changed`) immediately
//     re-allows turns, displays "Unlimited" + metered spend, and raises zero further alerts.
func TestWP507_OrgAPISpendGuardrailsAcceptance(t *testing.T) {
	ctx := context.Background()
	clk := testkit.NewClock(time.Date(2026, 12, 14, 10, 0, 0, 0, time.UTC))
	tmp := t.TempDir()

	sizes, err := store.SizesForProfile(string(limits.Lean))
	if err != nil {
		t.Fatalf("SizesForProfile: %v", err)
	}
	st, err := store.Open(ctx, store.Options{
		Path: filepath.Join(tmp, "wp507.sqlite"),
		Now:  clk.Now,
	}.WithSizes(sizes))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	auditLog, err := audit.Open(st, audit.Options{
		Dir:          filepath.Join(tmp, "audit"),
		SegmentFsync: -1,
		Now:          clk.Now,
	})
	if err != nil {
		t.Fatalf("audit.Open: %v", err)
	}
	t.Cleanup(func() { _ = auditLog.Close() })

	// Seed admin, on-duty primary/backup members, and active project.
	nowMs := clk.Now().UTC().UnixMilli()
	if err := st.Tx(ctx, func(w *store.Writer) error {
		stmts := []struct {
			q    string
			args []any
		}{
			{`INSERT INTO member (id, feishu_open_id, name, language, status) VALUES ('mem_admin', 'ou_admin', 'Admin', 'en', 'active')`, nil},
			{`INSERT INTO member (id, feishu_open_id, name, language, status) VALUES ('mem_onduty', 'ou_onduty', 'OnDuty Primary', 'en', 'active')`, nil},
			{`INSERT INTO member (id, feishu_open_id, name, language, status) VALUES ('mem_backup', 'ou_backup', 'OnDuty Backup', 'en', 'active')`, nil},
			{`INSERT INTO role_grant (member_id, role, scope, granted_by, at) VALUES ('mem_admin', 'super_admin', 'all', 'system', ?)`, []any{nowMs}},
			{`INSERT INTO role_grant (member_id, role, scope, granted_by, at) VALUES ('mem_onduty', 'admin', 'all', 'system', ?)`, []any{nowMs}},
		}
		for _, s := range stmts {
			if _, err := w.ExecContext(ctx, s.q, s.args...); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatalf("seed members: %v", err)
	}

	// Real on-duty roster assigning mem_onduty as primary.
	ondutySvc, err := onduty.New(st, onduty.Config{}, onduty.Deps{
		Roles: wp507RoleDir{admins: []string{"mem_admin", "mem_onduty"}},
		Now:   clk.Now,
	})
	if err != nil {
		t.Fatalf("onduty.New: %v", err)
	}
	if _, err := ondutySvc.SaveOnDutyRoster(ctx, onduty.SaveRosterInput{
		ActorID: "mem_admin",
		Roster: onduty.Roster{
			Name:                   "Primary Ops",
			Timezone:               "UTC",
			Rotation:               onduty.RotationWeekly,
			HandoffTime:            "09:00",
			Enabled:                true,
			WeeklyStartDate:        "2026-12-01",
			WeeklyPrimaryMemberIDs: []string{"mem_onduty"},
			WeeklyBackupMemberIDs:  []string{"mem_backup"},
		},
	}); err != nil {
		t.Fatalf("onduty SaveOnDutyRoster: %v", err)
	}

	// Real alerts.Service routing alerts to on-duty person!
	alertSvc, err := alerts.New(st, alerts.Config{}, alerts.Deps{
		OnDuty: alerts.NewOnDutyReader(ondutySvc),
		Roles:  wp507RoleDir{admins: []string{"mem_admin", "mem_onduty"}},
		Audit:  alerts.NewAuditLogSink(auditLog),
		Now:    clk.Now,
	})
	if err != nil {
		t.Fatalf("alerts.New: %v", err)
	}

	// Real settings + ledger.Service for monthly spend metering verification.
	reg, err := settings.New(st, settings.Options{
		AuditLog: auditLog,
		Now:      clk.Now,
	})
	if err != nil {
		t.Fatalf("settings.New: %v", err)
	}
	ledgerSvc, err := ledger.New(st, reg, ledger.Options{
		AuditLog: auditLog,
		Now:      clk.Now,
	})
	if err != nil {
		t.Fatalf("ledger.New: %v", err)
	}

	// Real secrets + providers.Service wired to REAL alerts.Service via alerts.NewProvidersSink!
	masterKey := make([]byte, secrets.MasterKeySize)
	if _, err := rand.Read(masterKey); err != nil {
		t.Fatalf("rand masterKey: %v", err)
	}
	kc := secrets.NewMemoryKeychainProvider(masterKey)
	secStore, err := secrets.Open(ctx, secrets.Options{
		Dir:      filepath.Join(tmp, "secrets"),
		Keychain: kc,
		Now:      clk.Now,
	})
	if err != nil {
		t.Fatalf("secrets.Open: %v", err)
	}
	t.Cleanup(func() { _ = secStore.Close() })
	provSvc, err := providers.New(ctx, st, secStore, providers.Config{
		ProvidersDir: filepath.Join(tmp, "providers"),
	}, providers.Deps{
		Audit:  providers.AuditLogSink(auditLog),
		Alerts: alerts.NewProvidersSink(alertSvc),
		Now:    clk.Now,
	})
	if err != nil {
		t.Fatalf("providers.New: %v", err)
	}

	// Create organization, project, api_key account, subscription account, and model binding.
	org, err := provSvc.CreateOrganization(ctx, "mem_admin", providers.CreateOrganizationInput{
		Name: "Acme AI Corp",
		Kind: providers.OrgKindCompany,
	})
	if err != nil {
		t.Fatalf("CreateOrganization: %v", err)
	}
	if err := st.Tx(ctx, func(w *store.Writer) error {
		_, err := w.ExecContext(ctx,
			`INSERT INTO project (id, org_id, name, stage, default_backend, created_at) VALUES ('prj_a7', ?, 'Alpha', 'Development', 'hermes', ?)`,
			org.ID, nowMs,
		)
		return err
	}); err != nil {
		t.Fatalf("insert project: %v", err)
	}

	rawKey := "sk-ant-wp507-test-key-0001"
	apiAcc, err := provSvc.SaveProviderAccount(ctx, "mem_admin", providers.SaveProviderAccountInput{
		OrgID:   org.ID,
		Vendor:  "anthropic",
		Mode:    providers.ModeAPIKey,
		Label:   "Org API Key",
		APIKey:  &rawKey,
		Enabled: true,
	})
	if err != nil {
		t.Fatalf("SaveProviderAccount(api_key): %v", err)
	}
	subAcc, err := provSvc.SaveProviderAccount(ctx, "mem_admin", providers.SaveProviderAccountInput{
		OrgID:   org.ID,
		Vendor:  "openai",
		Mode:    providers.ModeSubscription,
		Label:   "Team Subscription",
		Enabled: true,
	})
	if err != nil {
		t.Fatalf("SaveProviderAccount(subscription): %v", err)
	}
	if _, err := provSvc.SaveModelBinding(ctx, "mem_admin", providers.SaveModelBindingInput{
		ScopeKind:  "project",
		ScopeID:    "prj_a7",
		Role:       "coder",
		Backend:    "claude_code",
		Model:      "claude-sonnet-4-6",
		AccountIDs: []string{apiAcc.ID},
	}); err != nil {
		t.Fatalf("SaveModelBinding: %v", err)
	}

	// =========================================================================
	// 1. Default Unlimited (nil budget): 10× typical spend -> 0 alerts, 0 stops!
	// =========================================================================
	unlimOrg, err := provSvc.CreateOrganization(ctx, "mem_admin", providers.CreateOrganizationInput{
		Name: "Unlimited Org",
		Kind: providers.OrgKindCompany,
	})
	if err != nil {
		t.Fatalf("CreateOrganization(unlimited): %v", err)
	}
	rawKey2 := "sk-ant-wp507-unlim-0002"
	unlimAcc, err := provSvc.SaveProviderAccount(ctx, "mem_admin", providers.SaveProviderAccountInput{
		OrgID:   unlimOrg.ID,
		Vendor:  "anthropic",
		Mode:    providers.ModeAPIKey,
		Label:   "Unlim API Key",
		APIKey:  &rawKey2,
		Enabled: true,
	})
	if err != nil {
		t.Fatalf("SaveProviderAccount(unlim): %v", err)
	}
	if _, err := provSvc.RecordUsage(ctx, providers.UsageRecord{
		OrgID:             unlimOrg.ID,
		ProviderAccountID: unlimAcc.ID,
		Model:             "claude-sonnet-4-6",
		TokensIn:          50_000_000,
		TokensOut:         20_000_000,
		CostMicro:         5_000_000_000, // $5,000 (10× typical month!)
	}); err != nil {
		t.Fatalf("RecordUsage(10x unlimited): %v", err)
	}

	unlimDec, err := provSvc.CheckOrgSpend(ctx, unlimOrg.ID, providers.ModeAPIKey)
	if err != nil {
		t.Fatalf("CheckOrgSpend(unlimited) unexpected error: %v", err)
	}
	if !unlimDec.Allowed || !unlimDec.Unlimited || unlimDec.DisplayLimit != providers.LabelUnlimited ||
		unlimDec.WarningActive || unlimDec.HardStopped || len(unlimDec.Warnings) != 0 ||
		unlimDec.SpentMicros != 5_000_000_000 {
		t.Fatalf("CheckOrgSpend(unlimited) = %+v, want Allowed/Unlimited/no warnings/exact spend", unlimDec)
	}

	// Ledger also displays "Unlimited" + exact metered spend!
	unlimLedger, err := ledgerSvc.GetOrgMonthlySpend(ctx, unlimOrg.ID, clk.Now())
	if err != nil {
		t.Fatalf("ledger.GetOrgMonthlySpend(unlimited): %v", err)
	}
	if !unlimLedger.Unlimited || unlimLedger.DisplayLabel != ledger.LabelUnlimited ||
		unlimLedger.TotalCostMicro != 5_000_000_000 || unlimLedger.WarningActive || unlimLedger.HardStopped {
		t.Fatalf("ledger unlimited view = %+v", unlimLedger)
	}

	// ZERO alerts in real alerts.Service!
	openAlerts0, err := alertSvc.ListAlerts(ctx, "mem_admin", alerts.ListFilter{State: "all"})
	if err != nil {
		t.Fatalf("ListAlerts(0): %v", err)
	}
	if len(openAlerts0.Alerts) != 0 {
		t.Fatalf("expected 0 alerts while Unlimited, got %d: %+v", len(openAlerts0.Alerts), openAlerts0.Alerts)
	}

	// =========================================================================
	// 2. Explicit monthly org budget ($100) -> 80% warning alert once, 100% hard stop
	// =========================================================================
	cap100 := int64(100_000_000) // $100.00
	setSt, err := provSvc.SetOrgBudget(ctx, "mem_admin", org.ID, &cap100)
	if err != nil {
		t.Fatalf("SetOrgBudget($100): %v", err)
	}
	if setSt.Unlimited || setSt.OrgBudgetMicros == nil || *setSt.OrgBudgetMicros != cap100 {
		t.Fatalf("SetOrgBudget status = %+v, want cap=%d", setSt, cap100)
	}

	// Spend $50 (50%) -> allowed, 0 alerts.
	if _, err := provSvc.RecordUsage(ctx, providers.UsageRecord{
		OrgID:             org.ID,
		ProviderAccountID: apiAcc.ID,
		Model:             "claude-sonnet-4-6",
		TokensIn:          100_000,
		TokensOut:         50_000,
		CostMicro:         50_000_000,
	}); err != nil {
		t.Fatalf("RecordUsage($50): %v", err)
	}
	dec50, err := provSvc.CheckOrgSpend(ctx, org.ID, providers.ModeAPIKey)
	if err != nil || !dec50.Allowed || dec50.WarningActive || dec50.HardStopped {
		t.Fatalf("CheckOrgSpend(50%%) = (%+v, %v), want allowed without warning", dec50, err)
	}
	if al, _ := alertSvc.ListAlerts(ctx, "mem_admin", alerts.ListFilter{State: "all"}); len(al.Alerts) != 0 {
		t.Fatalf("expected 0 alerts at 50%%, got %+v", al.Alerts)
	}

	// Spend +$30 -> $80 (80%): raises 1 warning alert via real alerts.Service routed to on-duty primary!
	if _, err := provSvc.RecordUsage(ctx, providers.UsageRecord{
		OrgID:             org.ID,
		ProviderAccountID: apiAcc.ID,
		Model:             "claude-sonnet-4-6",
		TokensIn:          60_000,
		TokensOut:         30_000,
		CostMicro:         30_000_000,
	}); err != nil {
		t.Fatalf("RecordUsage($80): %v", err)
	}
	dec80, err := provSvc.CheckOrgSpend(ctx, org.ID, providers.ModeAPIKey)
	if err != nil || !dec80.Allowed || !dec80.WarningActive || dec80.HardStopped {
		t.Fatalf("CheckOrgSpend(80%%) = (%+v, %v), want allowed + WarningActive", dec80, err)
	}

	// Spend +$10 -> $90 (90%): deduplicated -> STILL exactly 1 budget_threshold alert!
	if _, err := provSvc.RecordUsage(ctx, providers.UsageRecord{
		OrgID:             org.ID,
		ProviderAccountID: apiAcc.ID,
		Model:             "claude-sonnet-4-6",
		TokensIn:          20_000,
		TokensOut:         10_000,
		CostMicro:         10_000_000,
	}); err != nil {
		t.Fatalf("RecordUsage($90): %v", err)
	}
	if _, err := provSvc.CheckOrgSpend(ctx, org.ID, providers.ModeAPIKey); err != nil {
		t.Fatalf("CheckOrgSpend(90%%) unexpected err: %v", err)
	}

	alerts80Res, err := alertSvc.ListAlerts(ctx, "mem_admin", alerts.ListFilter{State: "all"})
	if err != nil {
		t.Fatalf("ListAlerts(80%%): %v", err)
	}
	alerts80 := alerts80Res.Alerts
	if len(alerts80) != 1 || alerts80[0].Kind != alerts.KindBudgetThreshold || alerts80[0].Severity != alerts.SeverityWarning {
		t.Fatalf("expected exactly 1 budget_threshold warning alert at 80-90%%, got %+v", alerts80)
	}
	if alerts80[0].RoutedTo != "mem_onduty" {
		t.Fatalf("budget_threshold alert routed_to = %q, want on-duty primary %q", alerts80[0].RoutedTo, "mem_onduty")
	}

	// Spend +$15 -> $105 (105% >= 100%):
	//  - api_key hard-stopped with resource_exhausted/budget_cap carrying cap & spend!
	//  - budget_cap_reached alert raised via real alerts.Service to on-duty primary!
	//  - Resolve refuses new turn with resource_exhausted/budget_cap!
	//  - subscription account tracked by usage windows and NOT hard-stopped!
	if _, err := provSvc.RecordUsage(ctx, providers.UsageRecord{
		OrgID:             org.ID,
		ProviderAccountID: apiAcc.ID,
		Model:             "claude-sonnet-4-6",
		TokensIn:          30_000,
		TokensOut:         15_000,
		CostMicro:         15_000_000,
	}); err != nil {
		t.Fatalf("RecordUsage($105): %v", err)
	}
	// Also record subscription usage (tokens metered, cost 0 included in plan).
	if _, err := provSvc.RecordUsage(ctx, providers.UsageRecord{
		OrgID:             org.ID,
		ProviderAccountID: subAcc.ID,
		Model:             "gpt-5",
		TokensIn:          40_000,
		TokensOut:         12_000,
		CostMicro:         0,
	}); err != nil {
		t.Fatalf("RecordUsage(sub): %v", err)
	}

	dec100, err := provSvc.CheckOrgSpend(ctx, org.ID, providers.ModeAPIKey)
	if !errors.Is(err, providers.ErrBudgetCap) {
		t.Fatalf("CheckOrgSpend(100%%, api_key) err = %v, want ErrBudgetCap", err)
	}
	if dec100.Allowed || !dec100.HardStopped || dec100.CapMicros == nil || *dec100.CapMicros != cap100 || dec100.SpentMicros != 105_000_000 {
		t.Fatalf("CheckOrgSpend(100%%, api_key) = %+v", dec100)
	}
	ce := providers.ToConnectError(err)
	if ce.Code() != connect.CodeResourceExhausted {
		t.Fatalf("Connect error code = %v, want ResourceExhausted", ce.Code())
	}
	det, ok := api.ExtractErrorDetail(ce)
	if !ok || det.GetReason() != providers.ReasonBudgetCap ||
		det.GetParams()["cap_micro"] != "100000000" ||
		det.GetParams()["spent_micro"] != "105000000" {
		t.Fatalf("ErrorDetail = (%+v, ok=%v), want budget_cap with cap_micro & spent_micro", det, ok)
	}

	// Resolve on api_key binding refuses new turn with resource_exhausted/budget_cap!
	_, resErr := provSvc.Resolve(ctx, "prj_a7", "", "coder")
	if !errors.Is(resErr, providers.ErrBudgetCap) {
		t.Fatalf("Resolve at 100%% err = %v, want ErrBudgetCap", resErr)
	}
	resCE := providers.ToConnectError(resErr)
	resDet, ok := api.ExtractErrorDetail(resCE)
	if resCE.Code() != connect.CodeResourceExhausted || !ok || resDet.GetReason() != providers.ReasonBudgetCap ||
		resDet.GetParams()["cap_micro"] != "100000000" {
		t.Fatalf("Resolve Connect error = (%v, %+v), want resource_exhausted/budget_cap with cap", resCE, resDet)
	}

	// Subscription account on the same org is NEVER hard-stopped!
	decSub, err := provSvc.CheckOrgSpend(ctx, org.ID, providers.ModeSubscription)
	if err != nil || !decSub.Allowed || decSub.HardStopped {
		t.Fatalf("CheckOrgSpend(100%%, subscription) = (%+v, %v), want allowed/not hard-stopped", decSub, err)
	}

	// Real alerts.Service now holds BOTH budget_threshold (80%) and budget_cap_reached (100%), routed to mem_onduty!
	alerts100Res, err := alertSvc.ListAlerts(ctx, "mem_admin", alerts.ListFilter{State: "all"})
	if err != nil {
		t.Fatalf("ListAlerts(100%%): %v", err)
	}
	alerts100 := alerts100Res.Alerts
	found80, found100 := false, false
	for _, a := range alerts100 {
		if a.Kind == providers.AlertKindBudgetThreshold && a.RoutedTo == "mem_onduty" {
			found80 = true
		}
		if a.Kind == providers.AlertKindBudgetCapReached && a.RoutedTo == "mem_onduty" {
			found100 = true
		}
	}
	if !found80 || !found100 || len(alerts100) != 2 {
		t.Fatalf("expected 2 alerts (budget_threshold + budget_cap_reached routed to mem_onduty), got %+v", alerts100)
	}

	// Verify org budget + subscription window metering via both providers and ledger!
	orgStatus, err := provSvc.GetOrgBudget(ctx, org.ID)
	if err != nil {
		t.Fatalf("GetOrgBudget: %v", err)
	}
	if orgStatus.SpentMicros != 105_000_000 || orgStatus.SubscriptionTokensIn != 40_000 || len(orgStatus.SubscriptionWindows) != 1 {
		t.Fatalf("GetOrgBudget metering mismatch: %+v", orgStatus)
	}
	ledgerOrg, err := ledgerSvc.GetOrgMonthlySpend(ctx, org.ID, clk.Now())
	if err != nil {
		t.Fatalf("ledger.GetOrgMonthlySpend: %v", err)
	}
	if ledgerOrg.TotalCostMicro != 105_000_000 || ledgerOrg.APIKeyCostMicro != 105_000_000 ||
		ledgerOrg.SubscriptionTokensIn != 40_000 || !ledgerOrg.HardStopped {
		t.Fatalf("ledger org spend mismatch: %+v", ledgerOrg)
	}

	// =========================================================================
	// 3. Remove budget (`nil`) -> immediately re-allows turn, displays "Unlimited" + spend!
	// =========================================================================
	removedSt, err := provSvc.RemoveOrgBudget(ctx, "mem_admin", org.ID)
	if err != nil {
		t.Fatalf("RemoveOrgBudget: %v", err)
	}
	if !removedSt.Unlimited || removedSt.DisplayLimit != providers.LabelUnlimited ||
		removedSt.OrgBudgetMicros != nil || removedSt.SpentMicros != 105_000_000 ||
		removedSt.WarningActive || removedSt.HardStopped {
		t.Fatalf("RemoveOrgBudget status = %+v, want Unlimited with spend preserved", removedSt)
	}

	decAfterRemove, err := provSvc.CheckOrgSpend(ctx, org.ID, providers.ModeAPIKey)
	if err != nil || !decAfterRemove.Allowed || !decAfterRemove.Unlimited || decAfterRemove.DisplayLimit != providers.LabelUnlimited {
		t.Fatalf("CheckOrgSpend after remove = (%+v, %v), want Allowed/Unlimited", decAfterRemove, err)
	}
	resolved, err := provSvc.Resolve(ctx, "prj_a7", "", "coder")
	if err != nil || resolved.Account.ID != apiAcc.ID {
		t.Fatalf("Resolve after removing budget = (%+v, %v), want api account %s allowed immediately", resolved, err, apiAcc.ID)
	}

	// Also verify ledger.SetOrgBudget / RemoveOrgBudget with admin role grant.
	adminGrants := []identity.RoleGrant{{MemberID: "mem_admin", Role: identity.RoleSuperAdmin, Scope: identity.ScopeAll}}
	cap200 := int64(200_000_000)
	if bv, err := ledgerSvc.SetOrgBudget(ctx, "mem_admin", adminGrants, org.ID, &cap200); err != nil || bv.Unlimited || *bv.CapMicro != cap200 {
		t.Fatalf("ledger.SetOrgBudget = (%+v, %v)", bv, err)
	}
	if bv, err := ledgerSvc.RemoveOrgBudget(ctx, "mem_admin", adminGrants, org.ID); err != nil || !bv.Unlimited || bv.DisplayLabel != ledger.LabelUnlimited {
		t.Fatalf("ledger.RemoveOrgBudget = (%+v, %v)", bv, err)
	}

	// Verify `setting.changed` audit entries exist with old & new values, and audit chain verifies!
	var settingChanges []map[string]any
	if err := st.Read(ctx, func(r *store.Reader) error {
		rows, qerr := r.QueryContext(ctx, `SELECT details FROM audit WHERE action = 'setting.changed' ORDER BY seq ASC`)
		if qerr != nil {
			return qerr
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			var raw string
			if err := rows.Scan(&raw); err != nil {
				return err
			}
			var m map[string]any
			if err := json.Unmarshal([]byte(raw), &m); err == nil {
				settingChanges = append(settingChanges, m)
			}
		}
		return rows.Err()
	}); err != nil {
		t.Fatalf("query setting.changed audit rows: %v", err)
	}
	foundSetAudit, foundRemoveAudit := false, false
	for _, m := range settingChanges {
		if m["scope_kind"] == "organization" && m["scope_id"] == org.ID {
			if m["old"] == "Unlimited" && m["new"] == float64(cap100) {
				foundSetAudit = true
			}
			if m["old"] == float64(cap100) && m["new"] == "Unlimited" {
				foundRemoveAudit = true
			}
		}
	}
	if !foundSetAudit || !foundRemoveAudit {
		t.Fatalf("expected setting.changed audit rows for set & remove (set=%v remove=%v): %+v",
			foundSetAudit, foundRemoveAudit, settingChanges)
	}
	// Ensure no raw API key ever leaked into audit details.
	for _, m := range settingChanges {
		b, _ := json.Marshal(m)
		if strings.Contains(string(b), rawKey) || strings.Contains(string(b), rawKey2) {
			t.Fatalf("secret leaked into audit details: %s", string(b))
		}
	}

	if vres, err := audit.Verify(ctx, st); err != nil || !vres.OK {
		t.Fatalf("audit.Verify = (%+v, %v), want OK", vres, err)
	}
}
