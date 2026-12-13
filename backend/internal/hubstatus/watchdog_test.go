package hubstatus_test

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/CodeByVoid/guildhall/backend/internal/hubstatus"
)

// Acceptance (WP-130): simulated hub stops responding for 6 minutes -> watchdog posts bilingual
// "Guild Hall is offline" / "Guild Hall 已离线" via fake Feishu webhook mentioning the cached
// on-duty person + admins' group, deduplicates ticks while down, and posts recovery when hub returns.
func TestWatchdogAcceptance6MinDowntimeAndRecovery(t *testing.T) {
	var hubDown atomic.Bool
	var onBattery atomic.Bool

	hubSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/healthz":
			if hubDown.Load() {
				w.WriteHeader(http.StatusServiceUnavailable)
				_, _ = w.Write([]byte(`{"status":"unavailable"}`))
				return
			}
			payload := hubstatus.HealthzPayload{
				Status:  "ok",
				BootID:  "boot_wd_1",
				Version: "1.0.0",
			}
			if onBattery.Load() {
				payload.Power = &hubstatus.HealthPowerPayload{
					State:       "on_battery",
					OnBattery:   true,
					Percent:     72,
					MinutesLeft: 25,
				}
			} else {
				payload.Power = &hubstatus.HealthPowerPayload{State: "normal"}
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(payload)
		case "/roster":
			if hubDown.Load() {
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"roster_configured": true,
				"admins_group_id":   "oc_admins_group_99",
				"primary": map[string]any{
					"member_id":      "mem_alice",
					"name":           "Alice OnDuty",
					"feishu_open_id": "ou_alice_001",
					"until":          1799999999000,
				},
				"backup": map[string]any{
					"member_id":      "mem_bob",
					"name":           "Bob Backup",
					"feishu_open_id": "ou_bob_002",
					"until":          1799999999000,
				},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer hubSrv.Close()

	var (
		hookMu   sync.Mutex
		hookBody []string
	)
	webhookSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		hookMu.Lock()
		hookBody = append(hookBody, string(raw))
		hookMu.Unlock()
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"StatusCode":0}`))
	}))
	defer webhookSrv.Close()

	tmpDir := t.TempDir()
	rosterCachePath := filepath.Join(tmpDir, "roster-cache.json")
	stateFilePath := filepath.Join(tmpDir, "watchdog-state.json")

	cur := time.Date(2026, 12, 13, 10, 0, 0, 0, time.UTC)
	nowFn := func() time.Time { return cur }

	wd, err := hubstatus.NewWatchdog(hubstatus.WatchdogConfig{
		HubURL:          hubSrv.URL,
		WebhookURL:      webhookSrv.URL,
		RosterURL:       hubSrv.URL + "/roster",
		RosterCachePath: rosterCachePath,
		StateFilePath:   stateFilePath,
		OfflineAfter:    5 * time.Minute,
		RepeatInterval:  30 * time.Minute,
		Now:             nowFn,
	})
	if err != nil {
		t.Fatalf("NewWatchdog: %v", err)
	}

	ctx := context.Background()

	// T+0m: hub is healthy -> caches on-duty roster snapshot on disk, 0 webhook posts.
	res, err := wd.Tick(ctx)
	if err != nil || !res.Reachable || !res.RosterRefreshed {
		t.Fatalf("initial healthy tick: res=%+v err=%v", res, err)
	}
	if _, err := os.Stat(rosterCachePath); err != nil {
		t.Fatalf("roster cache not persisted: %v", err)
	}

	// Simulate hub going down continuously for 6 minutes (T+1m through T+7m).
	hubDown.Store(true)
	cur = cur.Add(1 * time.Minute) // T+1m: down 0m
	res, _ = wd.Tick(ctx)
	if res.Reachable || res.OfflineAlerted {
		t.Fatalf("T+1m (down 0m) should not alert yet: %+v", res)
	}

	for minDown := 1; minDown <= 4; minDown++ {
		cur = cur.Add(1 * time.Minute) // down 1m..4m (< 5m)
		res, _ = wd.Tick(ctx)
		if res.OfflineAlerted {
			t.Fatalf("down %dm (< 5m) should not alert: %+v", minDown, res)
		}
	}
	hookMu.Lock()
	if len(hookBody) != 0 {
		t.Fatalf("expected 0 webhook posts before 5m down, got %d", len(hookBody))
	}
	hookMu.Unlock()

	// Down 5m (T+6m): MUST post bilingual offline alert mentioning cached primary, backup, and admins' group.
	cur = cur.Add(1 * time.Minute) // down 5m
	res, _ = wd.Tick(ctx)
	if !res.OfflineAlerted {
		t.Fatalf("down 5m MUST send offline alert: %+v", res)
	}

	// Down 6m (T+7m) and 15m (T+16m): MUST deduplicate (no spam on every tick).
	cur = cur.Add(1 * time.Minute) // down 6m
	res, _ = wd.Tick(ctx)
	if res.OfflineAlerted {
		t.Fatalf("down 6m must be deduplicated, not spammed: %+v", res)
	}
	cur = cur.Add(9 * time.Minute) // down 15m
	res, _ = wd.Tick(ctx)
	if res.OfflineAlerted {
		t.Fatalf("down 15m (< 30m repeat interval) must be deduplicated: %+v", res)
	}

	hookMu.Lock()
	if len(hookBody) != 1 {
		t.Fatalf("expected exactly 1 offline alert post, got %d", len(hookBody))
	}
	offlineMsg := hookBody[0]
	hookMu.Unlock()

	for _, want := range []string{
		"Guild Hall is offline",
		"Guild Hall 已离线",
		"ou_alice_001",
		"Alice OnDuty",
		"ou_bob_002",
		"Bob Backup",
		"oc_admins_group_99",
	} {
		if !strings.Contains(offlineMsg, want) {
			t.Errorf("offline webhook payload missing %q:\n%s", want, offlineMsg)
		}
	}

	// Simulate fresh Watchdog instance loading persisted --state-file and --roster-cache (launchd StartInterval).
	wd2, err := hubstatus.NewWatchdog(hubstatus.WatchdogConfig{
		HubURL:          hubSrv.URL,
		WebhookURL:      webhookSrv.URL,
		RosterURL:       hubSrv.URL + "/roster",
		RosterCachePath: rosterCachePath,
		StateFilePath:   stateFilePath,
		OfflineAfter:    5 * time.Minute,
		RepeatInterval:  30 * time.Minute,
		Now:             nowFn,
	})
	if err != nil {
		t.Fatalf("NewWatchdog reload: %v", err)
	}

	// Hub recovers at T+17m -> posts bilingual recovery alert once.
	hubDown.Store(false)
	cur = cur.Add(1 * time.Minute)
	res, err = wd2.Tick(ctx)
	if err != nil || !res.Reachable || !res.RecoveryAlerted {
		t.Fatalf("recovery tick: res=%+v err=%v", res, err)
	}
	// Next healthy tick does NOT duplicate recovery alert.
	cur = cur.Add(1 * time.Minute)
	res, err = wd2.Tick(ctx)
	if err != nil || !res.Reachable || res.RecoveryAlerted {
		t.Fatalf("second healthy tick must not duplicate recovery: res=%+v err=%v", res, err)
	}

	hookMu.Lock()
	if len(hookBody) != 2 {
		t.Fatalf("expected 2 total webhook posts (offline + recovery), got %d", len(hookBody))
	}
	recoveryMsg := hookBody[1]
	hookMu.Unlock()
	for _, want := range []string{"Guild Hall is back online", "Guild Hall 已恢复在线", "Alice OnDuty"} {
		if !strings.Contains(recoveryMsg, want) {
			t.Errorf("recovery webhook payload missing %q:\n%s", want, recoveryMsg)
		}
	}

	// Master Plan C23: /healthz power.state=on_battery posts once per battery event.
	onBattery.Store(true)
	cur = cur.Add(1 * time.Minute)
	res, err = wd2.Tick(ctx)
	if err != nil || !res.BatteryAlerted {
		t.Fatalf("on_battery tick should alert once: res=%+v err=%v", res, err)
	}
	cur = cur.Add(1 * time.Minute)
	res, err = wd2.Tick(ctx)
	if err != nil || res.BatteryAlerted {
		t.Fatalf("second on_battery tick should deduplicate: res=%+v err=%v", res, err)
	}

	hookMu.Lock()
	if len(hookBody) != 3 || !strings.Contains(hookBody[2], "Guild Hall is on battery") || !strings.Contains(hookBody[2], "Guild Hall 正在使用电池供电") {
		t.Fatalf("unexpected on_battery webhook: %+v", hookBody)
	}
	hookMu.Unlock()
}

func TestWatchdogTransientOutageBelowThresholdDoesNotAlert(t *testing.T) {
	var down atomic.Bool
	hubSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if down.Load() {
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		_, _ = w.Write([]byte(`{"status":"ok"}`))
	}))
	defer hubSrv.Close()

	var posts atomic.Int32
	hookSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		posts.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer hookSrv.Close()

	cur := time.Date(2026, 12, 13, 11, 0, 0, 0, time.UTC)
	wd, err := hubstatus.NewWatchdog(hubstatus.WatchdogConfig{
		HubURL:       hubSrv.URL,
		WebhookURL:   hookSrv.URL,
		OfflineAfter: 5 * time.Minute,
		Now:          func() time.Time { return cur },
	})
	if err != nil {
		t.Fatal(err)
	}

	ctx := context.Background()
	down.Store(true)
	_, _ = wd.Tick(ctx) // down 0m
	cur = cur.Add(3 * time.Minute)
	_, _ = wd.Tick(ctx) // down 3m
	down.Store(false)
	cur = cur.Add(1 * time.Minute)
	res, err := wd.Tick(ctx) // recovered before 5m
	if err != nil || !res.Reachable || res.RecoveryAlerted {
		t.Fatalf("transient recovery: res=%+v err=%v", res, err)
	}

	// Going down again starts a fresh 5m timer; 3m later still no alert.
	down.Store(true)
	cur = cur.Add(1 * time.Minute)
	_, _ = wd.Tick(ctx)
	cur = cur.Add(3 * time.Minute)
	_, _ = wd.Tick(ctx)

	if posts.Load() != 0 {
		t.Fatalf("expected 0 webhook posts for transient outages < 5m, got %d", posts.Load())
	}
}
