package nodes_test

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
	"google.golang.org/protobuf/proto"

	v1 "github.com/CodeByVoid/guildhall/backend/gen/guildhall/v1"
	"github.com/CodeByVoid/guildhall/backend/internal/alerts"
	"github.com/CodeByVoid/guildhall/backend/internal/audit"
	"github.com/CodeByVoid/guildhall/backend/internal/blob"
	"github.com/CodeByVoid/guildhall/backend/internal/buildq"
	"github.com/CodeByVoid/guildhall/backend/internal/identity"
	"github.com/CodeByVoid/guildhall/backend/internal/nodes"
	"github.com/CodeByVoid/guildhall/backend/internal/onduty"
	"github.com/CodeByVoid/guildhall/backend/internal/secrets"
	"github.com/CodeByVoid/guildhall/backend/internal/store"
	"github.com/CodeByVoid/guildhall/backend/internal/testkit"
)

type wp190Keychain struct{ key []byte }

func (k wp190Keychain) LoadMasterKey(context.Context) ([]byte, error) {
	out := make([]byte, len(k.key))
	copy(out, k.key)
	return out, nil
}

type wp190Roles struct{}

func (wp190Roles) HasRole(context.Context, string, identity.Role, string) (bool, error) {
	return true, nil
}

type wp190AlertRoles struct {
	admins []string
}

func (d wp190AlertRoles) IsAdmin(_ context.Context, memberID string) (bool, error) {
	for _, id := range d.admins {
		if id == memberID {
			return true, nil
		}
	}
	return false, nil
}

func (d wp190AlertRoles) ListActiveAdminIDs(context.Context) ([]string, error) {
	return append([]string(nil), d.admins...), nil
}

type wp190Env struct {
	st       *store.Store
	aud      *audit.Log
	alertSvc *alerts.Service
	mgr      *nodes.Manager
	clock    *testkit.FakeClock
}

func newWP190Env(t *testing.T, cfgMod func(*nodes.Config), depsMod func(*nodes.Deps)) *wp190Env {
	t.Helper()
	ctx := context.Background()
	tmp := t.TempDir()
	clock := testkit.NewClock(time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC))

	sizes, _ := store.SizesForProfile("lean")
	st, err := store.Open(ctx, store.Options{Path: filepath.Join(tmp, "guild.db")}.WithSizes(sizes))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	nowMs := clock.Now().UnixMilli()
	if err := st.Tx(ctx, func(w *store.Writer) error {
		for _, m := range []struct{ id, openID, name string }{
			{"mem_admin", "ou_admin", "Admin"},
			{"mem_oncall", "ou_oncall", "Primary OnCall"},
			{"mem_backup", "ou_backup", "Backup OnCall"},
		} {
			if _, err := w.ExecContext(ctx, `
				INSERT INTO member (id, feishu_open_id, name, language, status)
				VALUES (?, ?, ?, 'en', 'active')`, m.id, m.openID, m.name); err != nil {
				return err
			}
		}
		if _, err := w.ExecContext(ctx, `INSERT INTO organization (id, name, kind, created_at) VALUES ('org_1', 'Guild', 'company', ?)`, nowMs); err != nil {
			return err
		}
		if _, err := w.ExecContext(ctx, `INSERT INTO project (id, org_id, name, stage, created_at) VALUES ('prj_android', 'org_1', 'Android App', 'active', ?)`, nowMs); err != nil {
			return err
		}
		if _, err := w.ExecContext(ctx, `INSERT INTO thread (id, project_id, visibility, creator_id, status, created_at) VALUES ('thr_1', 'prj_android', 'shared', 'mem_admin', 'active', ?)`, nowMs); err != nil {
			return err
		}
		return nil
	}); err != nil {
		t.Fatalf("seed db: %v", err)
	}

	aud, err := audit.Open(st, audit.Options{Now: clock.Now})
	if err != nil {
		t.Fatalf("audit.Open: %v", err)
	}
	t.Cleanup(func() { _ = aud.Close() })

	roleDir := wp190AlertRoles{admins: []string{"mem_admin", "mem_oncall", "mem_backup"}}
	odSvc, err := onduty.New(st, onduty.Config{}, onduty.Deps{Now: clock.Now, Roles: roleDir})
	if err != nil {
		t.Fatalf("onduty.New: %v", err)
	}
	if _, err := odSvc.SaveOnDutyRoster(ctx, onduty.SaveRosterInput{
		ActorID: "mem_admin",
		Roster: onduty.Roster{
			Name:        "Ops Roster",
			Timezone:    "UTC",
			Rotation:    onduty.RotationCustom,
			HandoffTime: "09:00",
			Enabled:     true,
		},
		Slots: []onduty.Slot{
			{
				MemberID: "mem_oncall",
				Kind:     onduty.SlotKindPrimary,
				StartsAt: clock.Now().Add(-1 * time.Hour).UnixMilli(),
				EndsAt:   clock.Now().Add(23 * time.Hour).UnixMilli(),
			},
			{
				MemberID: "mem_backup",
				Kind:     onduty.SlotKindBackup,
				StartsAt: clock.Now().Add(-1 * time.Hour).UnixMilli(),
				EndsAt:   clock.Now().Add(23 * time.Hour).UnixMilli(),
			},
		},
	}); err != nil {
		t.Fatalf("SaveOnDutyRoster: %v", err)
	}

	alertSvc, err := alerts.New(st, alerts.Config{}, alerts.Deps{
		OnDuty: alerts.NewOnDutyReader(odSvc),
		Roles:  roleDir,
		Audit:  alerts.NewAuditLogSink(aud),
		Now:    clock.Now,
	})
	if err != nil {
		t.Fatalf("alerts.New: %v", err)
	}

	sec, err := secrets.Open(ctx, secrets.Options{
		Dir:      filepath.Join(tmp, "secrets"),
		Keychain: wp190Keychain{key: bytes.Repeat([]byte{0x77}, 32)},
	})
	if err != nil {
		t.Fatal(err)
	}
	blobs, err := blob.Open(st, blob.Config{Root: filepath.Join(tmp, "blobs"), Now: clock.Now})
	if err != nil {
		t.Fatal(err)
	}

	cfg := nodes.Config{
		ListenAddr:           "127.0.0.1:0",
		BundleDir:            filepath.Join(tmp, "bundles"),
		LivenessTickInterval: -1,
	}
	if cfgMod != nil {
		cfgMod(&cfg)
	}
	deps := nodes.Deps{
		Store:   st,
		Secrets: sec,
		Blobs:   blobs,
		Audit:   nodes.AuditLogAdapter{Log: aud},
		Alerts:  alerts.NewNodesRaiser(alertSvc), // Real alerts.Service + on-duty routing!
		Roles:   wp190Roles{},
		Now:     clock.Now,
	}
	if depsMod != nil {
		depsMod(&deps)
	}

	mgr, err := nodes.New(ctx, cfg, deps)
	if err != nil {
		t.Fatalf("nodes.New: %v", err)
	}
	if err := mgr.Start(ctx); err != nil {
		t.Fatalf("nodes.Start: %v", err)
	}
	t.Cleanup(func() { _ = mgr.Close(context.Background()) })

	return &wp190Env{st: st, aud: aud, alertSvc: alertSvc, mgr: mgr, clock: clock}
}

func waitCond(t *testing.T, timeout time.Duration, desc string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(15 * time.Millisecond)
	}
	t.Fatalf("timed out after %s waiting for: %s", timeout, desc)
}

func enrollFakeNode(t *testing.T, env *wp190Env, name string, osProto v1.NodeOs, osStr string, caps []string) *nodes.EnrolledCredentials {
	t.Helper()
	ctx := context.Background()
	tok, err := env.mgr.CreateBuildNodeToken(ctx, "mem_admin", &v1.CreateBuildNodeTokenRequest{
		Name: name,
		Os:   osProto,
	})
	if err != nil {
		t.Fatalf("CreateBuildNodeToken: %v", err)
	}
	creds, err := nodes.EnrollNode(ctx, env.mgr.BaseURL(), env.mgr.HubPin(), nodes.RegisterRequest{
		Token:        tok.GetOneTimeToken(),
		Name:         name,
		OS:           osStr,
		Arch:         "amd64",
		Version:      "0.4.0",
		Capabilities: caps,
	}, env.clock.Now)
	if err != nil {
		t.Fatalf("EnrollNode: %v", err)
	}
	return creds
}

func dialRawNodeWS(t *testing.T, ctx context.Context, env *wp190Env, creds *nodes.EnrolledCredentials, caps []string, kinds []v1.JobKind, freeDisk, totalDisk int64) *websocket.Conn {
	t.Helper()
	ws, _, err := websocket.Dial(ctx, env.mgr.WebSocketURL(), &websocket.DialOptions{
		Subprotocols: []string{nodes.ChannelSubprotocol},
		HTTPClient: &http.Client{
			Transport: &http.Transport{TLSClientConfig: creds.TLSConfig(env.clock.Now)},
		},
	})
	if err != nil {
		t.Fatalf("dial node ws: %v", err)
	}
	writeClientFrame(t, ctx, ws, &v1.NodeClientFrame{
		Frame: &v1.NodeClientFrame_Hello{
			Hello: &v1.NodeHello{
				NodeId:       creds.NodeID,
				Version:      "0.4.0",
				BootId:       "boot_raw_1",
				Capabilities: caps,
				Resources: &v1.NodeResources{
					CpuCores:       8,
					MemBytes:       16 << 30,
					DiskFreeBytes:  freeDisk,
					DiskTotalBytes: totalDisk,
					NodeTimeMs:     env.clock.Now().UTC().UnixMilli(),
				},
			},
		},
	})
	_, rawWel, err := ws.Read(ctx)
	if err != nil {
		t.Fatalf("read welcome: %v", err)
	}
	var sf v1.NodeServerFrame
	if err := proto.Unmarshal(rawWel, &sf); err != nil || sf.GetWelcome() == nil {
		t.Fatalf("expected NodeWelcome, got %+v err=%v", &sf, err)
	}
	if len(kinds) > 0 {
		writeClientFrame(t, ctx, ws, &v1.NodeClientFrame{
			Frame: &v1.NodeClientFrame_Ready{
				Ready: &v1.NodeReady{Kinds: kinds},
			},
		})
	}
	return ws
}

func writeClientFrame(t *testing.T, ctx context.Context, ws *websocket.Conn, fr *v1.NodeClientFrame) {
	t.Helper()
	raw, err := proto.Marshal(fr)
	if err != nil {
		t.Fatalf("marshal client frame: %v", err)
	}
	if err := ws.Write(ctx, websocket.MessageBinary, raw); err != nil {
		t.Fatalf("write client frame: %v", err)
	}
}

// TestWP190Acceptance_HealthAlertRulesOfflineDiskToolchainFailures verifies all four WP-190
// node health alert rules routed through real `alerts.Service` to the on-duty primary:
//  1. Offline > 5 min (6 min) with pinned job -> 1 `node_offline` warning (escalates to `critical` when a `release` job waits), auto-resolves on reconnect.
//  2. Disk free at 10% (< 15%) -> `node_unhealthy` (`disk_low`) with node summary; resolves at >= 20% free.
//  3. Toolchain report mismatch vs lockfile -> `node_unhealthy` (`toolchain_mismatch`); resolves when covered.
//  4. 3 consecutive failed jobs -> `node_unhealthy` (`repeated_failures`); resets & resolves on 1 passing job.
func TestWP190Acceptance_HealthAlertRulesOfflineDiskToolchainFailures(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()

	// Write a real `toolchains.lock.yaml` pinning Linux JDK 21 + Android SDK 36.
	lockPath := filepath.Join(tmp, "toolchains.lock.yaml")
	lockYAML := `required_by_os:
  linux:
    - jdk:21
    - android-sdk:36
`
	if err := os.WriteFile(lockPath, []byte(lockYAML), 0o644); err != nil {
		t.Fatal(err)
	}

	env := newWP190Env(t, func(c *nodes.Config) {
		c.ToolchainLockPath = lockPath
	}, nil)

	// Enroll Linux Android-only node with matching toolchains initially.
	creds := enrollFakeNode(t, env, "Linux Android 01", v1.NodeOs_NODE_OS_LINUX, nodes.OSLinux, []string{"jdk:21", "android-sdk:36"})

	// Verify Linux node cannot be marked trusted_signing (Dev Plan §20.20 step 7: linux_node_no_signing).
	if _, err := env.mgr.SetNodeTrustedSigning(ctx, "mem_admin", &v1.SetNodeTrustedSigningRequest{
		Id:             creds.NodeID,
		TrustedSigning: true,
	}); !errors.Is(err, nodes.ErrSigningNotAllowed) {
		t.Fatalf("expected ErrSigningNotAllowed for Linux trusted_signing, got %v", err)
	}

	fn := testkit.NewFakeNode(testkit.FakeNodeConfig{
		NodeID:         creds.NodeID,
		Name:           "Linux Android 01",
		OS:             v1.NodeOs_NODE_OS_LINUX,
		Arch:           "amd64",
		Capabilities:   []string{"os:linux", "arch:amd64", "jdk:21", "android-sdk:36"},
		ReadyKinds:     []v1.JobKind{v1.JobKind_JOB_KIND_COMPILE, v1.JobKind_JOB_KIND_TEST},
		DiskTotalBytes: 100 << 30,
		DiskFreeBytes:  50 << 30, // 50% free (healthy)
		Clock:          env.clock.Now,
	})
	if err := fn.Connect(ctx, env.mgr.WebSocketURL(), creds.TLSConfig(env.clock.Now)); err != nil {
		t.Fatalf("Connect: %v", err)
	}
	waitCond(t, 2*time.Second, "node online", func() bool {
		rec, err := env.mgr.GetNodeRecord(ctx, creds.NodeID)
		return err == nil && rec.State == nodes.StateOnline
	})

	// ---- Rule 1: Offline 6 min with pinned job -> 1 `node_offline` warning -> critical when `release` waits ----
	nowMs := env.clock.Now().UnixMilli()
	if err := env.st.Tx(ctx, func(w *store.Writer) error {
		_, err := w.ExecContext(ctx, `
			INSERT INTO build_job (
				id, kind, project_id, thread_id, initiator_id, state, priority,
				route, node_id, enqueued_at, cmd, timeout_s
			) VALUES ('job_pin_compile', 'compile', 'prj_android', 'thr_1', 'mem_admin', 'Queued', 'normal', ?, ?, ?, './gradlew assembleDebug', 1800)`,
			buildq.RouteNodePrefix+creds.NodeID, creds.NodeID, nowMs)
		return err
	}); err != nil {
		t.Fatal(err)
	}

	fn.Disconnect()
	waitCond(t, 2*time.Second, "node offline after disconnect", func() bool {
		rec, err := env.mgr.GetNodeRecord(ctx, creds.NodeID)
		return err == nil && rec.State == nodes.StateOffline
	})

	// At 4 minutes offline: still 0 alerts.
	env.clock.Advance(4 * time.Minute)
	if err := env.mgr.EvaluateLiveness(ctx); err != nil {
		t.Fatal(err)
	}
	openAlerts, err := env.alertSvc.ListAlerts(ctx, "mem_admin", alerts.ListFilter{State: alerts.StateOpen})
	if err != nil {
		t.Fatal(err)
	}
	if len(openAlerts.Alerts) != 0 {
		t.Fatalf("expected 0 alerts at 4 min offline, got %+v", openAlerts.Alerts)
	}

	// Advance +2 min (total 6 min offline) -> raises 1 `node_offline` WARNING routed to on-duty primary with node summary!
	env.clock.Advance(2 * time.Minute)
	if err := env.mgr.EvaluateLiveness(ctx); err != nil {
		t.Fatal(err)
	}
	openAlerts, err = env.alertSvc.ListAlerts(ctx, "mem_admin", alerts.ListFilter{
		State: alerts.StateOpen,
		Kinds: []string{alerts.KindNodeOffline},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(openAlerts.Alerts) != 1 {
		t.Fatalf("expected 1 node_offline alert at 6 min, got %d (%+v)", len(openAlerts.Alerts), openAlerts.Alerts)
	}
	offAl := openAlerts.Alerts[0]
	if offAl.Severity != alerts.SeverityWarning || offAl.RoutedTo != "mem_oncall" || offAl.SubjectRef != creds.NodeID {
		t.Fatalf("unexpected node_offline warning alert: %+v", offAl)
	}
	if offAl.Params["name"] != "Linux Android 01" || offAl.Params["os"] != "linux" || offAl.Params["waiting_jobs"] != "1" {
		t.Fatalf("node_offline alert missing node summary params: %+v", offAl.Params)
	}
	if offAl.Params["last_checks"] == "" && offAl.Params["node_summary"] == "" {
		t.Fatalf("node_offline alert missing last_checks / node_summary: %+v", offAl.Params)
	}

	// Queue a pinned `release` job -> EvaluateLiveness escalates `node_offline` immediately to CRITICAL!
	if err := env.st.Tx(ctx, func(w *store.Writer) error {
		_, err := w.ExecContext(ctx, `
			INSERT INTO build_job (
				id, kind, project_id, thread_id, initiator_id, state, priority,
				route, node_id, enqueued_at, cmd, timeout_s
			) VALUES ('job_pin_release', 'release', 'prj_android', 'thr_1', 'mem_admin', 'Queued', 'release', ?, ?, ?, './gradlew bundleRelease', 1800)`,
			buildq.RouteNodePrefix+creds.NodeID, creds.NodeID, env.clock.Now().UnixMilli())
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if err := env.mgr.EvaluateLiveness(ctx); err != nil {
		t.Fatal(err)
	}
	openAlerts, err = env.alertSvc.ListAlerts(ctx, "mem_admin", alerts.ListFilter{
		State: alerts.StateOpen,
		Kinds: []string{alerts.KindNodeOffline},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(openAlerts.Alerts) != 1 || openAlerts.Alerts[0].Severity != alerts.SeverityCritical {
		t.Fatalf("expected node_offline escalated to CRITICAL when release waits, got %+v", openAlerts.Alerts)
	}

	// Reconnect via raw WS -> `node_offline` auto-resolves!
	ws := dialRawNodeWS(t, ctx, env, creds,
		[]string{"os:linux", "arch:amd64", "jdk:21", "android-sdk:36"},
		[]v1.JobKind{v1.JobKind_JOB_KIND_COMPILE, v1.JobKind_JOB_KIND_TEST},
		50<<30, 100<<30)
	waitCond(t, 2*time.Second, "node_offline auto-resolved on reconnect", func() bool {
		res, _ := env.alertSvc.ListAlerts(ctx, "mem_admin", alerts.ListFilter{
			State: alerts.StateOpen,
			Kinds: []string{alerts.KindNodeOffline},
		})
		return len(res.Alerts) == 0
	})

	// ---- Rule 2: Disk at 10% free (< 15%) -> raises `node_unhealthy` (`disk_low`) ----
	env.clock.Advance(10 * time.Second)
	writeClientFrame(t, ctx, ws, &v1.NodeClientFrame{
		Frame: &v1.NodeClientFrame_Heartbeat{
			Heartbeat: &v1.Heartbeat{
				Seq: 1,
				Resources: &v1.NodeResources{
					CpuCores:       8,
					MemBytes:       16 << 30,
					DiskTotalBytes: 100 << 30,
					DiskFreeBytes:  10 << 30, // 10% free (< 15% threshold!)
					NodeTimeMs:     env.clock.Now().UnixMilli(),
				},
			},
		},
	})

	waitCond(t, 2*time.Second, "disk_low node_unhealthy alert raised", func() bool {
		res, _ := env.alertSvc.ListAlerts(ctx, "mem_admin", alerts.ListFilter{
			State: alerts.StateOpen,
			Kinds: []string{alerts.KindNodeUnhealthy},
		})
		for _, a := range res.Alerts {
			if a.DedupeKey == "node_unhealthy:"+creds.NodeID+":disk" {
				return true
			}
		}
		return false
	})

	diskAlerts, err := env.alertSvc.ListAlerts(ctx, "mem_admin", alerts.ListFilter{
		State: alerts.StateOpen,
		Kinds: []string{alerts.KindNodeUnhealthy},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(diskAlerts.Alerts) != 1 || diskAlerts.Alerts[0].Params["reason"] != "disk_low" || diskAlerts.Alerts[0].RoutedTo != "mem_oncall" {
		t.Fatalf("unexpected disk_low alert: %+v", diskAlerts.Alerts)
	}

	// Disk recovers to 30% free (>= 20% hysteresis) -> auto-resolves!
	env.clock.Advance(10 * time.Second)
	writeClientFrame(t, ctx, ws, &v1.NodeClientFrame{
		Frame: &v1.NodeClientFrame_Heartbeat{
			Heartbeat: &v1.Heartbeat{
				Seq: 2,
				Resources: &v1.NodeResources{
					CpuCores:       8,
					MemBytes:       16 << 30,
					DiskTotalBytes: 100 << 30,
					DiskFreeBytes:  30 << 30,
					NodeTimeMs:     env.clock.Now().UnixMilli(),
				},
			},
		},
	})
	waitCond(t, 2*time.Second, "disk_low alert auto-resolved", func() bool {
		res, _ := env.alertSvc.ListAlerts(ctx, "mem_admin", alerts.ListFilter{
			State: alerts.StateOpen,
			Kinds: []string{alerts.KindNodeUnhealthy},
		})
		return len(res.Alerts) == 0
	})

	// ---- Rule 3: Toolchain mismatch vs lockfile -> raises `node_unhealthy` (`toolchain_mismatch`) ----
	writeClientFrame(t, ctx, ws, &v1.NodeClientFrame{
		Frame: &v1.NodeClientFrame_Caps{
			Caps: &v1.CapabilitiesUpdate{
				Capabilities: []string{"os:linux", "arch:amd64", "jdk:21", "android-sdk:35"},
			},
		},
	})
	waitCond(t, 2*time.Second, "toolchain_mismatch node_unhealthy alert raised", func() bool {
		res, _ := env.alertSvc.ListAlerts(ctx, "mem_admin", alerts.ListFilter{
			State: alerts.StateOpen,
			Kinds: []string{alerts.KindNodeUnhealthy},
		})
		for _, a := range res.Alerts {
			if a.DedupeKey == "node_unhealthy:"+creds.NodeID+":toolchain" {
				return true
			}
		}
		return false
	})

	tcAlerts, err := env.alertSvc.ListAlerts(ctx, "mem_admin", alerts.ListFilter{
		State: alerts.StateOpen,
		Kinds: []string{alerts.KindNodeUnhealthy},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(tcAlerts.Alerts) != 1 || tcAlerts.Alerts[0].Params["reason"] != "toolchain_mismatch" ||
		!strings.Contains(tcAlerts.Alerts[0].Params["missing_toolchains"], "android-sdk:36") {
		t.Fatalf("unexpected toolchain_mismatch alert: %+v", tcAlerts.Alerts)
	}

	// Restore android-sdk:36 -> mismatch clears and alert auto-resolves!
	writeClientFrame(t, ctx, ws, &v1.NodeClientFrame{
		Frame: &v1.NodeClientFrame_Caps{
			Caps: &v1.CapabilitiesUpdate{
				Capabilities: []string{"os:linux", "arch:amd64", "jdk:21", "android-sdk:36"},
			},
		},
	})
	waitCond(t, 2*time.Second, "toolchain_mismatch alert auto-resolved", func() bool {
		res, _ := env.alertSvc.ListAlerts(ctx, "mem_admin", alerts.ListFilter{
			State: alerts.StateOpen,
			Kinds: []string{alerts.KindNodeUnhealthy},
		})
		return len(res.Alerts) == 0
	})
	_ = ws.Close(websocket.StatusNormalClosure, "switch to fakenode")

	// ---- Rule 4: 3 consecutive failed jobs -> `node_unhealthy` (`repeated_failures`), resets on passing job ----
	fn3 := testkit.NewFakeNode(testkit.FakeNodeConfig{
		NodeID:         creds.NodeID,
		Name:           "Linux Android 01",
		OS:             v1.NodeOs_NODE_OS_LINUX,
		Arch:           "amd64",
		Capabilities:   []string{"os:linux", "arch:amd64", "jdk:21", "android-sdk:36"},
		ReadyKinds:     []v1.JobKind{v1.JobKind_JOB_KIND_COMPILE, v1.JobKind_JOB_KIND_TEST},
		DiskTotalBytes: 100 << 30,
		DiskFreeBytes:  50 << 30,
		Clock:          env.clock.Now,
	})
	fn3.SetDefaultPlan(testkit.FakeNodeJobPlan{
		ExitCode:  1,
		Outcome:   v1.NodeJobOutcome_NODE_JOB_OUTCOME_FAILED,
		EndReason: "prepare_failed",
		Summary:   "simulated infra failure",
	})
	if err := fn3.Connect(ctx, env.mgr.WebSocketURL(), creds.TLSConfig(env.clock.Now)); err != nil {
		t.Fatal(err)
	}
	defer fn3.Disconnect()
	waitCond(t, 2*time.Second, "fn3 online", func() bool {
		rec, err := env.mgr.GetNodeRecord(ctx, creds.NodeID)
		return err == nil && rec.State == nodes.StateOnline
	})

	for i := 1; i <= 2; i++ {
		dj, err := env.mgr.DispatchJob(ctx, creds.NodeID, nodes.DispatchRequest{
			JobID: "job_fail_" + string(rune('0'+i)),
			Kind:  buildq.KindCompile,
		})
		if err != nil {
			t.Fatalf("DispatchJob fail %d: %v", i, err)
		}
		<-dj.Done
	}
	after2, err := env.alertSvc.ListAlerts(ctx, "mem_admin", alerts.ListFilter{
		State: alerts.StateOpen,
		Kinds: []string{alerts.KindNodeUnhealthy},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(after2.Alerts) != 0 {
		t.Fatalf("expected 0 alerts after 2 consecutive failures, got %+v", after2.Alerts)
	}

	// 3rd consecutive failure raises `node_unhealthy` (`repeated_failures`)!
	dj3, err := env.mgr.DispatchJob(ctx, creds.NodeID, nodes.DispatchRequest{
		JobID: "job_fail_3",
		Kind:  buildq.KindCompile,
	})
	if err != nil {
		t.Fatalf("DispatchJob fail 3: %v", err)
	}
	<-dj3.Done

	after3, err := env.alertSvc.ListAlerts(ctx, "mem_admin", alerts.ListFilter{
		State: alerts.StateOpen,
		Kinds: []string{alerts.KindNodeUnhealthy},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(after3.Alerts) != 1 || after3.Alerts[0].DedupeKey != "node_unhealthy:"+creds.NodeID+":failures" ||
		after3.Alerts[0].Params["reason"] != "repeated_failures" || after3.Alerts[0].RoutedTo != "mem_oncall" {
		t.Fatalf("expected repeated_failures alert after 3rd consecutive failure, got %+v", after3.Alerts)
	}

	// Passing job resets consecutive failure counter to 0 and auto-resolves the alert!
	fn3.SetDefaultPlan(testkit.FakeNodeJobPlan{
		ExitCode: 0,
		Outcome:  v1.NodeJobOutcome_NODE_JOB_OUTCOME_SUCCEEDED,
		Summary:  "passed",
	})
	djPass, err := env.mgr.DispatchJob(ctx, creds.NodeID, nodes.DispatchRequest{
		JobID: "job_pass_reset",
		Kind:  buildq.KindCompile,
	})
	if err != nil {
		t.Fatalf("DispatchJob pass: %v", err)
	}
	<-djPass.Done

	afterPass, err := env.alertSvc.ListAlerts(ctx, "mem_admin", alerts.ListFilter{
		State: alerts.StateOpen,
		Kinds: []string{alerts.KindNodeUnhealthy},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(afterPass.Alerts) != 0 {
		t.Fatalf("expected repeated_failures alert auto-resolved after passing job, got %+v", afterPass.Alerts)
	}
	recAfterPass, err := env.mgr.GetNodeRecord(ctx, creds.NodeID)
	if err != nil || recAfterPass.Meta.ConsecutiveFailures != 0 {
		t.Fatalf("expected ConsecutiveFailures reset to 0, got %+v (err=%v)", recAfterPass.Meta, err)
	}
}

// TestWP190Acceptance_UpdateBuildNodeDrainAndEnableAudited verifies WP-190 step 4 & Acceptance (d):
//  1. Draining a node via `UpdateBuildNode{enabled: false}` while a job is running lets the
//     in-flight job finish cleanly and offers ZERO new jobs while draining.
//  2. Re-enabling via `UpdateBuildNode{enabled: true}` resumes offers immediately.
//  3. Both transitions write `node.drained` and `node.enabled` audit rows, and `audit.Verify` passes OK!
func TestWP190Acceptance_UpdateBuildNodeDrainAndEnableAudited(t *testing.T) {
	ctx := context.Background()
	env := newWP190Env(t, nil, nil)

	creds := enrollFakeNode(t, env, "Drain Test Linux", v1.NodeOs_NODE_OS_LINUX, nodes.OSLinux, []string{"jdk:21", "android-sdk:36"})

	ws := dialRawNodeWS(t, ctx, env, creds,
		[]string{"os:linux", "arch:amd64", "jdk:21", "android-sdk:36"},
		[]v1.JobKind{v1.JobKind_JOB_KIND_COMPILE},
		50<<30, 100<<30)
	defer func() { _ = ws.Close(websocket.StatusNormalClosure, "done") }()

	waitCond(t, 2*time.Second, "node online", func() bool {
		rec, err := env.mgr.GetNodeRecord(ctx, creds.NodeID)
		return err == nil && rec.State == nodes.StateOnline
	})

	// 1. Dispatch an in-flight job; node accepts and holds it open while admin drains the node!
	dispCh := make(chan *nodes.DispatchedJob, 1)
	dispErrCh := make(chan error, 1)
	go func() {
		dj, err := env.mgr.DispatchJob(ctx, creds.NodeID, nodes.DispatchRequest{
			JobID: "job_inflight",
			Kind:  buildq.KindCompile,
		})
		if err != nil {
			dispErrCh <- err
			return
		}
		dispCh <- dj
	}()

	// Node reads JobOffer and sends JobAccept.
	_, rawOffer, err := ws.Read(ctx)
	if err != nil {
		t.Fatalf("read JobOffer: %v", err)
	}
	var offerSF v1.NodeServerFrame
	if err := proto.Unmarshal(rawOffer, &offerSF); err != nil || offerSF.GetOffer().GetSpec().GetJobId() != "job_inflight" {
		t.Fatalf("unexpected offer frame: %+v err=%v", &offerSF, err)
	}
	writeClientFrame(t, ctx, ws, &v1.NodeClientFrame{
		Frame: &v1.NodeClientFrame_Accept{Accept: &v1.JobAccept{JobId: "job_inflight"}},
	})

	var disp1 *nodes.DispatchedJob
	select {
	case disp1 = <-dispCh:
	case derr := <-dispErrCh:
		t.Fatalf("DispatchJob(job_inflight): %v", derr)
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for DispatchJob accept")
	}

	// 2. Drain the node via UpdateBuildNode{enabled: false} while job_inflight is running!
	cur, err := env.mgr.GetBuildNode(ctx, &v1.GetBuildNodeRequest{Id: creds.NodeID})
	if err != nil {
		t.Fatal(err)
	}
	drainedResp, err := env.mgr.UpdateBuildNode(ctx, "mem_admin", &v1.UpdateBuildNodeRequest{
		Id:              creds.NodeID,
		ExpectedVersion: cur.GetNode().GetVersionRow(),
		Enabled:         proto.Bool(false),
	})
	if err != nil {
		t.Fatalf("UpdateBuildNode(enabled=false): %v", err)
	}
	if drainedResp.GetNode().GetState() != v1.NodeState_NODE_STATE_DRAINING || drainedResp.GetNode().GetEnabled() {
		t.Fatalf("expected state=DRAINING enabled=false, got state=%v enabled=%v",
			drainedResp.GetNode().GetState(), drainedResp.GetNode().GetEnabled())
	}

	// Node receives NodeDrain frame over WebSocket.
	_, rawDrain, err := ws.Read(ctx)
	if err != nil {
		t.Fatalf("read NodeDrain: %v", err)
	}
	var drainSF v1.NodeServerFrame
	if err := proto.Unmarshal(rawDrain, &drainSF); err != nil || drainSF.GetDrain() == nil {
		t.Fatalf("expected NodeDrain frame, got %+v err=%v", &drainSF, err)
	}

	// Node must NOT be assignable in buildq.NodeDirectory, and ZERO new jobs are offered!
	dirList, err := env.mgr.ListNodes(ctx)
	if err != nil || len(dirList) != 1 || dirList[0].IsAssignable() {
		t.Fatalf("draining node must NOT be assignable, got %+v (err=%v)", dirList, err)
	}
	if _, err := env.mgr.DispatchJob(ctx, creds.NodeID, nodes.DispatchRequest{
		JobID: "job_blocked_during_drain",
		Kind:  buildq.KindCompile,
	}); !errors.Is(err, nodes.ErrNodeOffline) {
		t.Fatalf("expected new job blocked while draining (ErrNodeOffline), got %v", err)
	}

	// 3. In-flight job finishes cleanly during drain!
	writeClientFrame(t, ctx, ws, &v1.NodeClientFrame{
		Frame: &v1.NodeClientFrame_Log{
			Log: &v1.LogBatch{
				JobId:  "job_inflight",
				Seq:    1,
				Stream: v1.LogStream_LOG_STREAM_STDOUT,
				Data:   []byte("finished cleanly during drain\n"),
			},
		},
	})
	// Consume LogAck frame.
	_, _, _ = ws.Read(ctx)

	writeClientFrame(t, ctx, ws, &v1.NodeClientFrame{
		Frame: &v1.NodeClientFrame_Result{
			Result: &v1.JobResult{
				JobId:    "job_inflight",
				ExitCode: 0,
				Outcome:  v1.NodeJobOutcome_NODE_JOB_OUTCOME_SUCCEEDED,
				Summary:  "completed during drain",
			},
		},
	})

	select {
	case comp := <-disp1.Done:
		if comp.Outcome != v1.NodeJobOutcome_NODE_JOB_OUTCOME_SUCCEEDED || comp.Interrupted {
			t.Fatalf("expected in-flight job to finish cleanly during drain, got %+v", comp)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for in-flight job completion during drain")
	}

	// Still blocked after in-flight job ends until admin re-enables!
	if _, err := env.mgr.DispatchJob(ctx, creds.NodeID, nodes.DispatchRequest{
		JobID: "job_still_blocked_after_drain",
		Kind:  buildq.KindCompile,
	}); !errors.Is(err, nodes.ErrNodeOffline) {
		t.Fatalf("expected drained node to refuse new offers until re-enabled, got %v", err)
	}

	// 4. Re-enable via UpdateBuildNode{enabled: true} -> resumes offers immediately!
	enabledResp, err := env.mgr.UpdateBuildNode(ctx, "mem_admin", &v1.UpdateBuildNodeRequest{
		Id:              creds.NodeID,
		ExpectedVersion: drainedResp.GetNode().GetVersionRow(),
		Enabled:         proto.Bool(true),
	})
	if err != nil {
		t.Fatalf("UpdateBuildNode(enabled=true): %v", err)
	}
	if enabledResp.GetNode().GetState() != v1.NodeState_NODE_STATE_ONLINE || !enabledResp.GetNode().GetEnabled() {
		t.Fatalf("expected state=ONLINE enabled=true, got state=%v enabled=%v",
			enabledResp.GetNode().GetState(), enabledResp.GetNode().GetEnabled())
	}

	disp2Ch := make(chan *nodes.DispatchedJob, 1)
	go func() {
		dj, derr := env.mgr.DispatchJob(ctx, creds.NodeID, nodes.DispatchRequest{
			JobID: "job_after_enable",
			Kind:  buildq.KindCompile,
		})
		if derr != nil {
			t.Errorf("DispatchJob after enable failed: %v", derr)
			return
		}
		disp2Ch <- dj
	}()
	_, rawOffer2, err := ws.Read(ctx)
	if err != nil {
		t.Fatalf("read second JobOffer: %v", err)
	}
	var offer2SF v1.NodeServerFrame
	if err := proto.Unmarshal(rawOffer2, &offer2SF); err != nil || offer2SF.GetOffer().GetSpec().GetJobId() != "job_after_enable" {
		t.Fatalf("expected second offer job_after_enable, got %+v err=%v", &offer2SF, err)
	}
	writeClientFrame(t, ctx, ws, &v1.NodeClientFrame{
		Frame: &v1.NodeClientFrame_Accept{Accept: &v1.JobAccept{JobId: "job_after_enable"}},
	})
	disp2 := <-disp2Ch
	writeClientFrame(t, ctx, ws, &v1.NodeClientFrame{
		Frame: &v1.NodeClientFrame_Result{
			Result: &v1.JobResult{
				JobId:    "job_after_enable",
				ExitCode: 0,
				Outcome:  v1.NodeJobOutcome_NODE_JOB_OUTCOME_SUCCEEDED,
				Summary:  "resumed offer succeeded",
			},
		},
	})
	select {
	case comp := <-disp2.Done:
		if comp.Outcome != v1.NodeJobOutcome_NODE_JOB_OUTCOME_SUCCEEDED {
			t.Fatalf("expected resumed job succeeded, got %+v", comp)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for resumed job completion")
	}

	// 5. Verify both `node.drained` and `node.enabled` audit rows exist and `audit.Verify` passes OK!
	var actions []string
	if err := env.st.Read(ctx, func(r *store.Reader) error {
		rows, err := r.QueryContext(ctx, `SELECT action FROM audit WHERE target = ? ORDER BY seq ASC`, creds.NodeID)
		if err != nil {
			return err
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			var act string
			if err := rows.Scan(&act); err != nil {
				return err
			}
			actions = append(actions, act)
		}
		return rows.Err()
	}); err != nil {
		t.Fatalf("query audit rows: %v", err)
	}
	var sawDrained, sawEnabled bool
	for _, a := range actions {
		if a == "node.drained" {
			sawDrained = true
		}
		if a == "node.enabled" {
			sawEnabled = true
		}
	}
	if !sawDrained || !sawEnabled {
		t.Fatalf("expected both node.drained and node.enabled audit rows, got %v", actions)
	}

	verRes, err := audit.Verify(ctx, env.st)
	if err != nil {
		t.Fatalf("audit.Verify failed: %v", err)
	}
	if !verRes.OK {
		t.Fatalf("expected audit.Verify OK, got %+v", verRes)
	}
}
