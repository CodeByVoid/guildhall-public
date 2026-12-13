package hubstatus_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	v1 "github.com/CodeByVoid/guildhall/backend/gen/guildhall/v1"
	"github.com/CodeByVoid/guildhall/backend/internal/audit"
	"github.com/CodeByVoid/guildhall/backend/internal/disk"
	"github.com/CodeByVoid/guildhall/backend/internal/hubstatus"
	"github.com/CodeByVoid/guildhall/backend/internal/limits"
	"github.com/CodeByVoid/guildhall/backend/internal/mempressure"
)

type fakeDrainController struct {
	st          hubstatus.DrainStatus
	interrupted []string
}

func (f *fakeDrainController) Status(context.Context) (hubstatus.DrainStatus, error) {
	return f.st, nil
}
func (f *fakeDrainController) StartDrain(_ context.Context, reason string, _ time.Duration) (hubstatus.DrainStatus, error) {
	f.st.Draining = true
	f.st.Reason = reason
	return f.st, nil
}
func (f *fakeDrainController) CancelDrain(context.Context) (hubstatus.DrainStatus, error) {
	f.st.Draining = false
	f.st.Reason = ""
	return f.st, nil
}
func (f *fakeDrainController) InterruptLiveTurns(_ context.Context, reason string) (hubstatus.DrainInterruptResult, error) {
	f.interrupted = []string{"trn_live_1"}
	f.st.ActiveTurns = 0
	return hubstatus.DrainInterruptResult{Reason: reason, InterruptedTurns: f.interrupted, InterruptedAt: time.Now().UnixMilli()}, nil
}

type fakeLocalAdminDiag struct {
	owner  hubstatus.LocalAdminOwnerInfo
	alerts []hubstatus.LocalAdminAlertSummary
}

func (f fakeLocalAdminDiag) HubOwner(context.Context) (hubstatus.LocalAdminOwnerInfo, error) {
	return f.owner, nil
}
func (f fakeLocalAdminDiag) OpenAlerts(context.Context, int) ([]hubstatus.LocalAdminAlertSummary, error) {
	return f.alerts, nil
}

type fakeEmergencyCtrl struct {
	on bool
}

func (f *fakeEmergencyCtrl) ToggleKillSwitch(_ context.Context, _, scope string) (hubstatus.KillSwitchSnapshot, error) {
	f.on = !f.on
	return hubstatus.KillSwitchSnapshot{On: f.on, Scope: scope}, nil
}

// Acceptance (WP-130): /local-admin succeeds on loopback (127.0.0.1 / ::1) with hub status and zero
// secrets, and strictly rejects non-loopback RemoteAddr or forwarded proxy / Tailscale Serve headers with 403.
func TestLocalAdminLoopbackSecurityAndZeroSecrets(t *testing.T) {
	now := time.Date(2026, 12, 13, 18, 0, 0, 0, time.UTC)
	caps := limits.For(limits.Lean, limits.DiskSmall)

	agg := hubstatus.New(hubstatus.Options{
		Profile: staticProfileSource{snap: hubstatus.ProfileSnapshot{
			Name:        limits.Lean,
			DisplayName: caps.DisplayName(),
			DisplayKey:  caps.DisplayKey(),
			DiskClass:   limits.DiskSmall,
			MemoryBytes: 8 << 30,
			Caps:        caps,
		}},
		Memory: &mutableMemSource{snap: hubstatus.MemorySnapshot{
			Level:                mempressure.LevelWarn,
			UsedBytes:            6 << 30,
			TotalBytes:           8 << 30,
			SwapUsedBytes:        2 << 30,
			SwapTotalBytes:       4 << 30,
			CompressedBytes:      1 << 30,
			SwapWritesTodayBytes: 22 << 30,
			SwapWearWarning:      true,
		}},
		Disk: &mutableDiskSource{snap: hubstatus.DiskSnapshot{
			Class:       limits.DiskSmall,
			Level:       disk.Level2,
			UsedPercent: 82,
			FreeBytes:   40 << 30,
		}},
		Window: staticWindowSource{snap: hubstatus.WindowSnapshot{
			Start: "03:00",
			End:   "06:00",
			State: v1.WindowState_WINDOW_STATE_SCHEDULED,
		}},
		OnDuty: staticOnDutySource{snap: hubstatus.OnDutySnapshot{
			RosterConfigured: true,
			RosterState:      hubstatus.RosterStateOK,
			Primary:          &hubstatus.OnDutyPerson{MemberID: "mem_pri", Name: "Duty Alice"},
			Backup:           &hubstatus.OnDutyPerson{MemberID: "mem_bak", Name: "Duty Bob"},
		}},
		Alerts: staticAlertsSource{snap: hubstatus.AlertCountsSnapshot{Open: 1, Warning: 1, Unacknowledged: 1}},
		Runtime: staticRuntimeSource{snap: hubstatus.RuntimeSnapshot{
			BootID:        "boot_localadmin",
			GuilddVersion: "1.4.0",
			StartedAt:     now.Add(-60 * time.Second),
		}},
		Now: func() time.Time { return now },
	})

	drain := &fakeDrainController{st: hubstatus.DrainStatus{ActiveTurns: 1, BootID: "boot_localadmin"}}
	emerg := &fakeEmergencyCtrl{}
	h := hubstatus.NewLocalAdminHandler(hubstatus.LocalAdminConfig{
		Aggregator: agg,
		Audit: hubstatus.AuditVerifierFunc(func(context.Context) (audit.VerifyReport, error) {
			return audit.VerifyReport{OK: true, Checked: 42, LastSeq: 42, HeadHashHex: "abcdef0123456789deadbeef"}, nil
		}),
		Diagnostics: fakeLocalAdminDiag{
			owner: hubstatus.LocalAdminOwnerInfo{MemberID: "mem_owner", Name: "Owner Lin"},
			alerts: []hubstatus.LocalAdminAlertSummary{
				{ID: "alr_1", Kind: "watchdog_restart", Severity: "warning", Source: "C23", Count: 1},
			},
		},
		Drain:     drain,
		Emergency: emerg,
		Now:       func() time.Time { return now },
	})

	// 1. Direct IPv4 and IPv6 loopback requests succeed (200).
	for _, peer := range []string{"127.0.0.1:51234", "[::1]:51234"} {
		req := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:8480/local-admin", nil)
		req.RemoteAddr = peer
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("GET /local-admin from %s = %d, want 200 (body=%s)", peer, rec.Code, rec.Body.String())
		}
		body := rec.Body.String()
		for _, want := range []string{
			"8 GB baseline",
			"boot_localadmin",
			"Owner Lin",
			"Duty Alice",
			"Duty Bob",
			"watchdog_restart",
			"swap wear",
			"03:00–06:00",
			"42 rows",
		} {
			if !strings.Contains(body, want) {
				t.Errorf("HTML missing %q", want)
			}
		}
		// Zero JS scripts and strict CSP.
		if strings.Contains(strings.ToLower(body), "<script") {
			t.Errorf("/local-admin HTML must contain zero JavaScript <script> tags")
		}
		if csp := rec.Header().Get("Content-Security-Policy"); !strings.Contains(csp, "default-src 'none'") {
			t.Errorf("unexpected CSP header: %q", csp)
		}
	}

	// 2. JSON status endpoint works on loopback.
	jsonReq := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:8480/local-admin/status.json", nil)
	jsonReq.RemoteAddr = "127.0.0.1:50000"
	jsonRec := httptest.NewRecorder()
	h.ServeHTTP(jsonRec, jsonReq)
	if jsonRec.Code != http.StatusOK {
		t.Fatalf("GET /local-admin/status.json = %d, want 200", jsonRec.Code)
	}
	var parsed map[string]any
	if err := json.Unmarshal(jsonRec.Body.Bytes(), &parsed); err != nil {
		t.Fatalf("decode status.json: %v", err)
	}
	if parsed["profile_name"] != "8 GB baseline" || parsed["audit_ok"] != true {
		t.Fatalf("unexpected status.json: %+v", parsed)
	}

	// 3. Non-loopback RemoteAddr MUST be rejected with HTTP 403.
	for _, badPeer := range []string{"100.64.0.12:41234", "192.168.1.25:443", "8.8.8.8:80", "", "invalid-peer"} {
		req := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:8480/local-admin", nil)
		req.RemoteAddr = badPeer
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusForbidden {
			t.Fatalf("GET /local-admin from non-loopback %q = %d, want 403", badPeer, rec.Code)
		}
	}

	// 4. Forwarded / proxy / Tailscale Serve headers MUST be rejected with HTTP 403 even from 127.0.0.1.
	proxyHeaders := []string{
		"X-Forwarded-For",
		"X-Forwarded-Host",
		"X-Forwarded-Proto",
		"X-Real-IP",
		"Forwarded",
		"Via",
		"Tailscale-User-Login",
		"Tailscale-User-Name",
		"Tailscale-User-Profile-Pic",
	}
	for _, hdr := range proxyHeaders {
		for _, path := range []string{"/local-admin", "/local-admin/status.json", "/local-admin/drain"} {
			req := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:8480"+path, nil)
			req.RemoteAddr = "127.0.0.1:51234"
			req.Header.Set(hdr, "spoofed-value")
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)
			if rec.Code != http.StatusForbidden {
				t.Fatalf("GET %s with %s = %d, want 403", path, hdr, rec.Code)
			}
		}
	}

	// 5. Local emergency controls work over loopback.
	form := url.Values{"action": {"toggle_kill_switch"}}
	actReq := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:8480/local-admin/action", strings.NewReader(form.Encode()))
	actReq.RemoteAddr = "127.0.0.1:51234"
	actReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	actRec := httptest.NewRecorder()
	h.ServeHTTP(actRec, actReq)
	if actRec.Code != http.StatusOK || !emerg.on {
		t.Fatalf("POST /local-admin/action toggle_kill_switch = %d emerg.on=%v", actRec.Code, emerg.on)
	}

	// 6. Drain and drain/interrupt endpoints work over loopback.
	dReq := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:8480/local-admin/drain", strings.NewReader(`{"reason":"upgrade","timeout_s":600}`))
	dReq.RemoteAddr = "127.0.0.1:51234"
	dRec := httptest.NewRecorder()
	h.ServeHTTP(dRec, dReq)
	if dRec.Code != http.StatusOK || !drain.st.Draining {
		t.Fatalf("POST /local-admin/drain = %d draining=%v", dRec.Code, drain.st.Draining)
	}

	iReq := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:8480/local-admin/drain/interrupt", strings.NewReader(`{"reason":"upgrade"}`))
	iReq.RemoteAddr = "127.0.0.1:51234"
	iRec := httptest.NewRecorder()
	h.ServeHTTP(iRec, iReq)
	if iRec.Code != http.StatusOK || len(drain.interrupted) != 1 || drain.interrupted[0] != "trn_live_1" {
		t.Fatalf("POST /local-admin/drain/interrupt = %d interrupted=%v", iRec.Code, drain.interrupted)
	}
}
