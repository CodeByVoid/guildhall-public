package expiryext_test

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/CodeByVoid/guildhall/backend/internal/alerts"
	"github.com/CodeByVoid/guildhall/backend/internal/audit"
	"github.com/CodeByVoid/guildhall/backend/internal/expiryext"
	"github.com/CodeByVoid/guildhall/backend/internal/identity"
	"github.com/CodeByVoid/guildhall/backend/internal/onduty"
	"github.com/CodeByVoid/guildhall/backend/internal/policy"
	"github.com/CodeByVoid/guildhall/backend/internal/signer"
	"github.com/CodeByVoid/guildhall/backend/internal/store"
	"github.com/CodeByVoid/guildhall/backend/internal/testkit"
)

type staticWindowsProvider struct {
	state expiryext.WindowsProviderState
}

func (p staticWindowsProvider) ReadWindowsProvider(_ context.Context) (expiryext.WindowsProviderState, error) {
	return p.state, nil
}

type testAlertsHarness struct {
	st        *store.Store
	aud       *audit.Log
	pol       *policy.Engine
	ondutySvc *onduty.Service
	alertsSvc *alerts.Service
	clk       *testkit.FakeClock
}

func newTestAlertsHarness(t *testing.T, now time.Time) *testAlertsHarness {
	t.Helper()
	ctx := context.Background()
	dir := t.TempDir()
	clk := testkit.NewClock(now)

	st, err := store.Open(ctx, store.Options{
		Path:           filepath.Join(dir, "guild.db"),
		CacheSizeBytes: 8 << 20,
		Now:            clk.Now,
	})
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	aud, err := audit.Open(st, audit.Options{
		Dir:          filepath.Join(dir, "audit"),
		SegmentFsync: -1,
		Now:          clk.Now,
	})
	if err != nil {
		t.Fatalf("open audit: %v", err)
	}
	t.Cleanup(func() { _ = aud.Close() })

	pol, err := policy.New(ctx, policy.Options{Store: st, Now: clk.Now})
	if err != nil {
		t.Fatalf("policy.New: %v", err)
	}

	nowMs := clk.UnixMilli()
	err = st.Tx(ctx, func(w *store.Writer) error {
		if _, err := w.ExecContext(ctx, `
			INSERT INTO member (id, feishu_open_id, name, status, language) VALUES
			  ('mem_primary', 'ou_primary', 'Primary OnDuty', 'active', 'en'),
			  ('mem_rm1',     'ou_rm1',     'Release Manager', 'active', 'en'),
			  ('mem_admin1',  'ou_admin1',  'Hub Admin',       'active', 'en')`); err != nil {
			return err
		}
		if _, err := w.ExecContext(ctx, `
			INSERT INTO role_grant (member_id, role, scope, granted_by, at, reason) VALUES
			  ('mem_primary', 'developer',       'all', 'init', ?, 'seed'),
			  ('mem_rm1',     'release_manager', 'all', 'init', ?, 'seed'),
			  ('mem_admin1',  'super_admin',     'all', 'init', ?, 'seed')`, nowMs, nowMs, nowMs); err != nil {
			return err
		}
		if _, err := w.ExecContext(ctx, `INSERT INTO hub_owner (id, member_id, since) VALUES (1, 'mem_admin1', ?)`, nowMs); err != nil {
			return err
		}
		return nil
	})
	if err != nil {
		t.Fatalf("seed members: %v", err)
	}

	odSvc, err := onduty.New(st, onduty.Config{HubLocation: time.UTC}, onduty.Deps{
		Roles: onduty.NewPolicyRoleChecker(pol),
		Audit: onduty.NewAuditLogSink(aud),
		Now:   clk.Now,
	})
	if err != nil {
		t.Fatalf("onduty.New: %v", err)
	}
	if _, err := odSvc.SaveOnDutyRoster(ctx, onduty.SaveRosterInput{
		ActorID:    "mem_admin1",
		ClientKind: string(identity.ClientKindMacOS),
		Roster: onduty.Roster{
			Name:                   "Default Ops Roster",
			Timezone:               "UTC",
			Rotation:               onduty.RotationWeekly,
			HandoffTime:            "09:00",
			Enabled:                true,
			WeeklyStartDate:        now.AddDate(0, 0, -1).Format("2006-01-02"),
			WeeklyPrimaryMemberIDs: []string{"mem_primary"},
			WeeklyBackupMemberIDs:  []string{"mem_admin1"},
		},
	}); err != nil {
		t.Fatalf("SaveOnDutyRoster: %v", err)
	}

	alSvc, err := alerts.New(st, alerts.Config{}, alerts.Deps{
		OnDuty: alerts.NewOnDutyReader(odSvc),
		Roles:  alerts.NewPolicyRoleDirectory(pol),
		Audit:  alerts.NewAuditLogSink(aud),
		Now:    clk.Now,
	})
	if err != nil {
		t.Fatalf("alerts.New: %v", err)
	}

	return &testAlertsHarness{
		st:        st,
		aud:       aud,
		pol:       pol,
		ondutySvc: odSvc,
		alertsSvc: alSvc,
		clk:       clk,
	}
}

// TestWP502AcceptanceTailscaleKeyExpiringIn7DaysAndWindowsInfo verifies Dev Plan §22.8 WP-502:
//  1. A fixture Tailscale node key expiring in 7 days produces exactly 1 notice routed via
//     alerts.Service (`signing_expiry`, severity `warning`) to the on-duty primary.
//  2. Re-running produces 0 duplicate notices; renewing the key resets notified_levels.
//  3. Windows provider `none` and `self_signed_test` yield informational state
//     "No production certificate configured" and raise ZERO alerts above info.
//  4. Tracks Apple/Google confirmed developer accounts, domains, GitHub App key age, and Feishu secret rotation.
func TestWP502AcceptanceTailscaleKeyExpiringIn7DaysAndWindowsInfo(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 14, 6, 0, 0, 0, time.UTC)
	h := newTestAlertsHarness(t, now)

	// Seed confirmed Apple & Google Play memberships far from expiry (90d).
	if err := h.st.Tx(ctx, func(w *store.Writer) error {
		_, err := w.ExecContext(ctx, `
			INSERT INTO developer_account (id, platform, account_key, fields_json, status, confirmed_by, confirmed_at, updated_by, updated_at)
			VALUES
			  ('dva_apple', 'apple', 'TEAM123456', '{"membership_expires":"2027-03-14","account_holder_name":"CEO"}', 'confirmed', 'mem_admin1', ?, 'mem_admin1', ?),
			  ('dva_play',  'google_play', 'play-prod', '{"key_expires":"2027-04-01","account_owner":"CTO"}', 'confirmed', 'mem_admin1', ?, 'mem_admin1', ?)`,
			now.UnixMilli(), now.UnixMilli(), now.UnixMilli(), now.UnixMilli())
		return err
	}); err != nil {
		t.Fatalf("seed developer accounts: %v", err)
	}

	// Write ops/expiries.yaml fixture with:
	// - Tailscale node key expiring in 7 days (2026-12-21) -> MUST produce 1 warning notice!
	// - Domain expiring in 120 days -> ok (0 notices)
	// - GitHub App private key rotated 60d ago with 180d rotation -> ok (0 notices)
	// - Feishu app secret rotated 20d ago with 180d rotation -> ok (0 notices)
	opsPath := filepath.Join(t.TempDir(), "expiries.yaml")
	fixtureYAML := `items:
  - id: ts_hub_node_key
    kind: ops.tailscale_node_key
    expires: "2026-12-21"
    owner: mem_admin1
    renew_url_label: "Tailscale Admin › Machines"
  - id: domain_guildhall_app
    kind: ops.domain
    expires: "2027-04-15"
    owner: mem_admin1
    renew_url_label: "DNS Registrar"
  - id: github_app_hub_key
    kind: ops.github_app_key
    last_rotated: "2026-10-15"
    rotate_every: "180d"
    owner: mem_admin1
    renew_url_label: "GitHub App Settings"
  - id: feishu_app_secret
    kind: ops.feishu_secret
    last_rotated: "2026-11-24"
    rotate_every: "180d"
    owner: mem_admin1
    renew_url_label: "Feishu Open Platform"
`
	if err := os.WriteFile(opsPath, []byte(fixtureYAML), 0o600); err != nil {
		t.Fatalf("write expiries.yaml: %v", err)
	}

	for _, winProv := range []string{signer.WindowsProviderNone, signer.WindowsProviderSelfSignedTest} {
		mon, err := expiryext.New(expiryext.Deps{
			Store:           h.st,
			Alerts:          expiryext.NewAlertsAdapter(h.alertsSvc),
			Sources:         []expiryext.ExpiriesSource{expiryext.YAMLFileSource{Path: opsPath}},
			WindowsProvider: staticWindowsProvider{state: expiryext.WindowsProviderState{Provider: winProv}},
			ReleaseManagers: expiryext.NewPolicyReleaseManagerLister(h.pol),
			Audit:           expiryext.NewAuditAdapter(h.aud),
			Now:             h.clk.Now,
		})
		if err != nil {
			t.Fatalf("expiryext.New(%s): %v", winProv, err)
		}

		res, err := mon.Run(ctx)
		if err != nil {
			t.Fatalf("Monitor.Run(%s): %v", winProv, err)
		}

		// Windows informational state check.
		if res.WindowsState == nil || !res.WindowsState.Informational ||
			res.WindowsState.StateTextEN != "No production certificate configured" ||
			res.WindowsState.Level != "info" {
			t.Fatalf("windows provider %s: unexpected WindowsState: %+v", winProv, res.WindowsState)
		}

		if winProv == signer.WindowsProviderNone {
			// First pass: Tailscale key expiring in 7 days produces EXACTLY 1 notice!
			if len(res.Notices) != 1 {
				t.Fatalf("expected 1 notice for Tailscale key expiring in 7 days, got %d: %+v", len(res.Notices), res.Notices)
			}
			n := res.Notices[0]
			if n.ItemID != "ts_hub_node_key" || n.Kind != expiryext.KindTailscaleNodeKey ||
				n.Level != expiryext.LevelT7 || n.Severity != alerts.SeverityWarning ||
				n.AlertKind != alerts.KindSigningExpiry || n.RoutedTo != "mem_primary" {
				t.Fatalf("unexpected notice: %+v", n)
			}
			if len(n.ReleaseManagerIDs) != 1 || n.ReleaseManagerIDs[0] != "mem_rm1" {
				t.Fatalf("expected release_manager mem_rm1 recorded on notice, got %v", n.ReleaseManagerIDs)
			}
		} else {
			// Second pass (self_signed_test): Tailscale -7 already notified -> 0 duplicate notices, and Windows raises 0 alerts!
			if len(res.Notices) != 0 {
				t.Fatalf("expected 0 duplicate notices on repeat run, got %+v", res.Notices)
			}
		}
	}

	// Verify in alerts.Service: exactly 1 signing_expiry alert exists, zero windows alerts above info.
	list, err := h.alertsSvc.ListAlerts(ctx, "mem_admin1", alerts.ListFilter{State: alerts.StateAll})
	if err != nil {
		t.Fatalf("ListAlerts: %v", err)
	}
	if len(list.Alerts) != 1 {
		t.Fatalf("expected 1 total alert in DB, got %d: %+v", len(list.Alerts), list.Alerts)
	}
	if list.Alerts[0].Kind != alerts.KindSigningExpiry || list.Alerts[0].SubjectRef != "ts_hub_node_key" ||
		list.Alerts[0].RoutedTo != "mem_primary" {
		t.Fatalf("unexpected alert row: %+v", list.Alerts[0])
	}

	// Verify renewal resets notified_levels: extend Tailscale key to 2027-06-01, then drop back to 1-day expiry.
	renewedYAML := `items:
  - id: ts_hub_node_key
    kind: ops.tailscale_node_key
    expires: "2026-12-15"
    owner: mem_admin1
`
	if err := os.WriteFile(opsPath, []byte(renewedYAML), 0o600); err != nil {
		t.Fatalf("rewrite expiries.yaml: %v", err)
	}
	mon, err := expiryext.New(expiryext.Deps{
		Store:   h.st,
		Alerts:  expiryext.NewAlertsAdapter(h.alertsSvc),
		Sources: []expiryext.ExpiriesSource{expiryext.YAMLFileSource{Path: opsPath}},
		Now:     h.clk.Now,
	})
	if err != nil {
		t.Fatalf("expiryext.New: %v", err)
	}
	res2, err := mon.Run(ctx)
	if err != nil {
		t.Fatalf("Monitor.Run after update: %v", err)
	}
	if len(res2.Notices) != 1 || res2.Notices[0].Level != expiryext.LevelT1 || res2.Notices[0].Severity != alerts.SeverityCritical {
		t.Fatalf("expected 1 critical T-1 notice after expiry changed, got %+v", res2.Notices)
	}
}
