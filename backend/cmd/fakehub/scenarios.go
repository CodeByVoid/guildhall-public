package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"time"

	"google.golang.org/protobuf/proto"

	v1 "github.com/CodeByVoid/guildhall/backend/gen/guildhall/v1"
	"github.com/CodeByVoid/guildhall/backend/internal/buildq"
	"github.com/CodeByVoid/guildhall/backend/internal/disk"
	"github.com/CodeByVoid/guildhall/backend/internal/mempressure"
	"github.com/CodeByVoid/guildhall/backend/internal/store"
	"github.com/CodeByVoid/guildhall/backend/internal/stream"
	"github.com/CodeByVoid/guildhall/backend/internal/testkit"
)

// Stable deterministic ULID-prefixed IDs seeded by fakehub so clients and tests can connect reliably.
const (
	SeedOrgID        = "org_01JFAKE0000000000000000001"
	SeedProjectID    = "prj_01JFAKE0000000000000000001"
	SeedProjectAltID = "prj_01JFAKE0000000000000000002"
	SeedRepoID       = "rep_01JFAKE0000000000000000001"

	SeedOwnerID   = "mem_01JFAKE0000000000000000001"
	SeedDevID     = "mem_01JFAKE0000000000000000002"
	SeedMemberID  = "mem_01JFAKE0000000000000000003"
	SeedExecID    = "mem_01JFAKE0000000000000000004"
	SeedInvitedID = "mem_01JFAKE0000000000000000005"
	SeedDeactID   = "mem_01JFAKE0000000000000000006"

	SeedThreadBusyID        = "thr_01JFAKE0000000000000000001"
	SeedThreadSteerID       = "thr_01JFAKE0000000000000000002"
	SeedThreadStopID        = "thr_01JFAKE0000000000000000003"
	SeedThreadInterruptedID = "thr_01JFAKE0000000000000000004"
	SeedThreadPrivateID     = "thr_01JFAKE0000000000000000005"

	SeedNodeMacID    = "nod_01JFAKE0000000000000000001"
	SeedCloudRunID   = "clr_01JFAKE0000000000000000001"
	SeedWallFullID   = "wal_01JFAKE0000000000000000001"
	SeedWallSummID   = "wal_01JFAKE0000000000000000002"
	SeedWallAmbID    = "wal_01JFAKE0000000000000000003"
	SeedBacklogID    = "bkl_01JFAKE0000000000000000001"
	SeedHandoverID   = "hnd_01JFAKE0000000000000000001"
	SeedTwoPersonID1 = "tpr_01JFAKE0000000000000000001"
	SeedTwoPersonID2 = "tpr_01JFAKE0000000000000000002"

	SeedWallTokenFull    = "ghw_fake_wall_full_token_001"
	SeedWallTokenSummary = "ghw_fake_wall_summary_token_002"
	SeedWallTokenAmbient = "ghw_fake_wall_ambient_token_003"
)

// ScenarioDef describes one loadable fakehub scenario (WP-024, Dev Plan §18.2).
type ScenarioDef struct {
	Name        string
	Group       string // "v5" or "v6"
	Description string
}

var scenarioCatalog = []ScenarioDef{
	// v5 core scenarios
	{Name: "busy-thread", Group: "v5", Description: "Streaming thread deltas, plan/tool calls, and active Hermes turn via FakeHermes"},
	{Name: "steer", Group: "v5", Description: "Active Hermes turn ready for mid-turn steering (live & queued steer flow)"},
	{Name: "stop", Group: "v5", Description: "Long-running Hermes turn cleanly interruptible via ThreadService.StopTurn"},
	{Name: "queue-of-5", Group: "v5", Description: "5 build jobs spanning hub, online build node, heavy-window wait, and cloud runner"},
	{Name: "interrupted-thread", Group: "v5", Description: "Thread in Interrupted state with confirmed and uncertain outbox side effects"},
	{Name: "sync-conflict", Group: "v5", Description: "Backlog item in Feishu sync conflict and versioned optimistic-locking conflict"},
	{Name: "hub-unreachable", Group: "v5", Description: "Simulated hub disconnect / 503 mode (toggleable via /dev/hub-unreachable)"},
	{Name: "lean-profile", Group: "v5", Description: "8 GB baseline profile chip (hub.profile.chip.lean) and lean memory/concurrency caps"},

	// v6 scenarios (WP-024 + DP §18.2)
	{Name: "alert-escalation", Group: "v6", Description: "Open critical & warning alerts with FakeClock 10/30/10 min escalation to backup & admins"},
	{Name: "no-roster", Group: "v6", Description: "No on-duty roster configured (on_duty.roster_configured=false, warning, alerts to all admins)"},
	{Name: "window-custom", Group: "v6", Description: "Custom exclusive window 22:00-02:00 crossing midnight with derived schedule times"},
	{Name: "queue-eta", Group: "v6", Description: "20 historical duration samples per class computing median eta_at (and null when <3 samples)"},
	{Name: "memory-pressure", Group: "v6", Description: "Lean memory pressure warn/critical in mempressure.Guard, HubStatus, and 200-event ring shrink"},
	{Name: "slow", Group: "v6", Description: "Every RPC delayed (default 3s, configurable with --rpc-delay) for client loading skeletons"},
	{Name: "errors", Group: "v6", Description: "Every AdminService RPC returns canonical unavailable/backend_down for client error states"},
	{Name: "disk-low", Group: "v6", Description: "Disk monitor at 86% used (Level 3 hold_builds) with DEGRADED_KIND_DISK_LOW"},
	{Name: "on-battery", Group: "v6", Description: "FakeUPS on battery power (62%, 19 min) with DEGRADED_KIND_ON_BATTERY and ups_on_battery alert"},
	{Name: "queue-paused", Group: "v6", Description: "Build queue paused by admin with DEGRADED_KIND_QUEUE_PAUSED and waiting jobs"},
	{Name: "privacy-new-version", Group: "v6", Description: "Privacy notice v2 published while member acked v1 (privacy_ack_required gate until acked)"},
	{Name: "crash-reports-off", Group: "v6", Description: "Admin diagnostics master switch off (diagnostics.crash_reports.enabled=false -> crash_reports_off)"},
	{Name: "wall-modes", Group: "v6", Description: "Three paired walls (full, summary, ambient) sharing a project with shared + private threads (D2)"},
	{Name: "member-handover", Group: "v6", Description: "Invited & deactivated members with open multi-item handover checklist and Feishu contact search"},
	{Name: "two-person-pending", Group: "v6", Description: "Pending two-person requests (grant_super_admin, replace_archive_credentials) enforcing self_confirm"},
	{Name: "storage-checks", Group: "v6", Description: "Archive remote, S3 backup target, GitHub Actions cloud runner, and ASC/Play developer accounts"},
}

// AllScenarios returns a copy of all supported scenarios.
func AllScenarios() []ScenarioDef {
	out := make([]ScenarioDef, len(scenarioCatalog))
	copy(out, scenarioCatalog)
	return out
}

// LookupScenario resolves a scenario by exact slug (case-insensitive).
func LookupScenario(name string) (ScenarioDef, bool) {
	key := strings.ToLower(strings.TrimSpace(name))
	for _, s := range scenarioCatalog {
		if s.Name == key {
			return s, true
		}
	}
	return ScenarioDef{}, false
}

// seedBaseData populates the common baseline organization, members, roles, project, threads,
// privacy notice v1, and default on-duty roster in SQLite and testkit fakes.
func (f *FakeHub) seedBaseData(ctx context.Context) error {
	nowMs := f.clock.UnixMilli()

	// Seed FakeFeishu users (including extra unprovisioned contacts for V6 contacts search!).
	f.feishu.AddUser(testkit.FeishuUser{
		OpenID:         "ou_fake_alice",
		UnionID:        "on_fake_alice",
		Name:           "Alice Chen",
		EnName:         "Alice Chen",
		Email:          "alice@guildhall.test",
		DepartmentID:   "od_eng",
		DepartmentName: "Engineering",
		Locale:         "en",
	})
	f.feishu.AddUser(testkit.FeishuUser{
		OpenID:         "ou_fake_bob",
		UnionID:        "on_fake_bob",
		Name:           "Bob Wang",
		EnName:         "Bob Wang",
		Email:          "bob@guildhall.test",
		DepartmentID:   "od_eng",
		DepartmentName: "Engineering",
		Locale:         "zh-Hans",
	})
	f.feishu.AddUser(testkit.FeishuUser{
		OpenID:         "ou_fake_carol",
		UnionID:        "on_fake_carol",
		Name:           "Carol Lin",
		EnName:         "Carol Lin",
		Email:          "carol@guildhall.test",
		DepartmentID:   "od_ops",
		DepartmentName: "Operations",
		Locale:         "zh-Hans",
	})
	f.feishu.AddUser(testkit.FeishuUser{
		OpenID:         "ou_fake_david",
		UnionID:        "on_fake_david",
		Name:           "David Zhao",
		EnName:         "David Zhao",
		Email:          "david@guildhall.test",
		DepartmentID:   "od_exec",
		DepartmentName: "Leadership",
		Locale:         "en",
	})
	f.feishu.AddUser(testkit.FeishuUser{
		OpenID:         "ou_fake_candidate_eva",
		UnionID:        "on_fake_candidate_eva",
		Name:           "Eva Wu",
		EnName:         "Eva Wu",
		Email:          "eva@guildhall.test",
		DepartmentID:   "od_eng",
		DepartmentName: "Engineering",
		Locale:         "zh-Hans",
	})
	f.feishu.AddChat("oc_fake_admins", "Guild Hall Admins")
	f.feishu.AddChat("oc_fake_release", "Guild Hall Release Managers")

	f.github.AddRepo("guildhall-demo", "guild-app", "main", true)
	f.github.AddRepo("guildhall-demo", "guild-devinfo", "main", true)
	f.github.AddTeamMembers("guildhall-demo", "release-managers", []string{"alice-gh"})
	f.github.AddRunner("guildhall-demo", "guild-app", testkit.GitHubRunnerInfo{
		Name:   "gha-android-arm64",
		OS:     "linux",
		Status: "online",
		Labels: []string{"ubuntu-latest", "android"},
	})

	err := f.store.Tx(ctx, func(w *store.Writer) error {
		// Organization
		if _, err := w.ExecContext(ctx, `
			INSERT INTO organization (id, name, kind, billing_contact, created_at)
			VALUES (?, 'Guild Hall Demo Org', 'company', 'billing@guildhall.test', ?)`,
			SeedOrgID, nowMs); err != nil {
			return fmt.Errorf("seed organization: %w", err)
		}

		// Members (Alice=owner/super_admin, Bob=dev/admin, Carol=member/admin, David=executive)
		members := []struct {
			id, openID, unionID, name, lang, email, dept, status string
		}{
			{SeedOwnerID, "ou_fake_alice", "on_fake_alice", "Alice Chen", "en", "alice@guildhall.test", "od_eng", "active"},
			{SeedDevID, "ou_fake_bob", "on_fake_bob", "Bob Wang", "zh-Hans", "bob@guildhall.test", "od_eng", "active"},
			{SeedMemberID, "ou_fake_carol", "on_fake_carol", "Carol Lin", "zh-Hans", "carol@guildhall.test", "od_ops", "active"},
			{SeedExecID, "ou_fake_david", "on_fake_david", "David Zhao", "en", "david@guildhall.test", "od_exec", "active"},
		}
		for _, m := range members {
			if _, err := w.ExecContext(ctx, `
				INSERT INTO member (
					id, feishu_open_id, feishu_union_id, name, language, git_name, git_email,
					status, provisioned_by, provisioned_at, department_id, crash_reports, version
				) VALUES (?, ?, ?, ?, ?, ?, ?, ?, 'guildctl-init', ?, ?, 1, 1)`,
				m.id, m.openID, m.unionID, m.name, m.lang, m.name, m.email, m.status, nowMs, m.dept); err != nil {
				return fmt.Errorf("seed member %s: %w", m.id, err)
			}
		}

		// Hub owner (R3, R29)
		if _, err := w.ExecContext(ctx, `
			INSERT INTO hub_owner (id, member_id, since, transferred_from)
			VALUES (1, ?, ?, NULL)`, SeedOwnerID, nowMs); err != nil {
			return fmt.Errorf("seed hub_owner: %w", err)
		}

		// Role grants (R29)
		grants := []struct {
			mem, role, scope, reason string
		}{
			{SeedOwnerID, "member", "all", "base"},
			{SeedOwnerID, "super_admin", "all", "hub owner"},
			{SeedOwnerID, "admin", "all", "hub admin"},
			{SeedOwnerID, "release_manager", "all", "release manager"},
			{SeedOwnerID, "developer", "project:" + SeedProjectID, "project dev"},
			{SeedDevID, "member", "all", "base"},
			{SeedDevID, "admin", "all", "on-duty primary"},
			{SeedDevID, "developer", "project:" + SeedProjectID, "project dev"},
			{SeedDevID, "lead", "project:" + SeedProjectID, "project lead"},
			{SeedMemberID, "member", "all", "base"},
			{SeedMemberID, "admin", "all", "on-duty backup"},
			{SeedExecID, "member", "all", "base"},
			{SeedExecID, "executive", "all", "executive"},
		}
		for _, g := range grants {
			if _, err := w.ExecContext(ctx, `
				INSERT INTO role_grant (member_id, role, scope, granted_by, at, reason)
				VALUES (?, ?, ?, 'guildctl-init', ?, ?)`,
				g.mem, g.role, g.scope, nowMs, g.reason); err != nil {
				return fmt.Errorf("seed role_grant %s/%s: %w", g.mem, g.role, err)
			}
		}

		// Projects & repository
		if _, err := w.ExecContext(ctx, `
			INSERT INTO project (id, org_id, name, stage, default_backend, feishu_group_id, created_at)
			VALUES (?, ?, 'Guild Hall Mobile', 'build', 'hermes', 'oc_fake_admins', ?),
			       (?, ?, 'New Sandbox App', 'discover', 'hermes', '', ?)`,
			SeedProjectID, SeedOrgID, nowMs,
			SeedProjectAltID, SeedOrgID, nowMs); err != nil {
			return fmt.Errorf("seed projects: %w", err)
		}
		for _, memID := range []string{SeedOwnerID, SeedDevID, SeedMemberID} {
			if _, err := w.ExecContext(ctx, `
				INSERT INTO project_member (project_id, member_id) VALUES (?, ?), (?, ?)`,
				SeedProjectID, memID, SeedProjectAltID, memID); err != nil {
				return fmt.Errorf("seed project_member: %w", err)
			}
		}
		if _, err := w.ExecContext(ctx, `
			INSERT INTO repository (id, project_id, remote_url, default_branch, bare_path)
			VALUES (?, ?, 'https://github.com/guildhall-demo/guild-app.git', 'main', '/tmp/fake-repo.git')`,
			SeedRepoID, SeedProjectID); err != nil {
			return fmt.Errorf("seed repository: %w", err)
		}

		// Primary shared thread + private thread (D2: private threads are creator-only & never on wall).
		if _, err := w.ExecContext(ctx, `
			INSERT INTO thread (
				id, project_id, visibility, creator_id, title, status,
				repository_id, branch, budget_cap_micro, last_seq, created_at, updated_at
			) VALUES
			  (?, ?, 'shared', ?, 'Ship v6 release checklist', 'idle', ?, 'main', NULL, 1, ?, ?),
			  (?, ?, 'private', ?, 'Alice private scratchpad (secret)', 'idle', ?, 'main', NULL, 1, ?, ?)`,
			SeedThreadBusyID, SeedProjectID, SeedOwnerID, SeedRepoID, nowMs-60000, nowMs-5000,
			SeedThreadPrivateID, SeedProjectID, SeedOwnerID, SeedRepoID, nowMs-30000, nowMs-2000); err != nil {
			return fmt.Errorf("seed threads: %w", err)
		}
		if _, err := w.ExecContext(ctx, `
			INSERT INTO message (id, thread_id, seq, sender_id, client_msg_id, kind, mode, state, text, attachments, created_at)
			VALUES
			  ('msg_01JFAKE0000000000000000001', ?, 1, ?, 'seed_busy_0', 'prompt', 'queue', 'answered',
			   'Walk through the current Guild Hall v6 release readiness.', '[]', ?),
			  ('msg_01JFAKE0000000000000000002', ?, 1, ?, 'seed_priv_0', 'prompt', 'queue', 'answered',
			   'CONFIDENTIAL_PRIVATE_NOTE_NEVER_ON_WALL', '[]', ?)`,
			SeedThreadBusyID, SeedOwnerID, nowMs-50000,
			SeedThreadPrivateID, SeedOwnerID, nowMs-20000); err != nil {
			return fmt.Errorf("seed messages: %w", err)
		}
		// Keep topic_seq aligned with thread.last_seq & message.seq so subsequent AppendEvent /
		// MinimalThreadHandler.SendMessage calls get seq=2 without colliding on UNIQUE(thread_id,seq).
		if _, err := w.ExecContext(ctx, `
			INSERT INTO topic_seq (topic, last_seq) VALUES (?, 1), (?, 1)`,
			"thread:"+SeedThreadBusyID, "thread:"+SeedThreadPrivateID); err != nil {
			return fmt.Errorf("seed topic_seq: %w", err)
		}

		// Privacy notice v1 + acks for all seeded active members.
		if _, err := w.ExecContext(ctx, `
			INSERT INTO privacy_notice (version, text_en, text_zh, published_at, published_by)
			VALUES (1, ?, ?, ?, ?)`,
			defaultPrivacyTextEN(1), defaultPrivacyTextZH(1), nowMs-86400000, SeedOwnerID); err != nil {
			return fmt.Errorf("seed privacy_notice v1: %w", err)
		}
		for _, memID := range []string{SeedOwnerID, SeedDevID, SeedMemberID, SeedExecID} {
			if _, err := w.ExecContext(ctx, `
				INSERT INTO privacy_ack (member_id, version, acked_at, client, device_id)
				VALUES (?, 1, ?, 'macos 0.1.0-fake', 'dev_seed')`,
				memID, nowMs-86000000); err != nil {
				return fmt.Errorf("seed privacy_ack: %w", err)
			}
		}

		// Default backlog item for P22 / sync checks.
		if _, err := w.ExecContext(ctx, `
			INSERT INTO backlog_item (id, project_id, key, version, fields, feishu_record_id, sync_state, sync_base, updated_by, updated_at)
			VALUES (?, ?, 'GH-101', 1, ?, 'rec_fake_101', 'synced', ?, ?, ?)`,
			SeedBacklogID, SeedProjectID,
			`{"title":"Verify 8 GB lean profile chip","priority":"P1","status":"in_progress"}`,
			`{"title":"Verify 8 GB lean profile chip","priority":"P1","status":"in_progress"}`,
			SeedOwnerID, nowMs-10000); err != nil {
			return fmt.Errorf("seed backlog_item: %w", err)
		}
		if _, err := w.ExecContext(ctx, `
			INSERT INTO board_card (backlog_item_id, column_key, sort_key, version)
			VALUES (?, 'in_progress', 'a0', 1)`, SeedBacklogID); err != nil {
			return fmt.Errorf("seed board_card: %w", err)
		}

		// Default paired wall (full mode by default, R51).
		if _, err := w.ExecContext(ctx, `
			INSERT INTO wall_device (id, name, scope, mode, token_hash, paired_by, last_seen, app_version)
			VALUES (?, 'Main Studio TV', 'all', 'full', ?, ?, ?, '1.0.0-fake')`,
			SeedWallFullID, sha256Hex(SeedWallTokenFull), SeedOwnerID, nowMs); err != nil {
			return fmt.Errorf("seed default wall: %w", err)
		}

		return nil
	})
	if err != nil {
		return err
	}

	// Default on-duty roster unless scenario is `no-roster`.
	if f.cfg.Scenario != "no-roster" {
		if err := f.seedDefaultRoster(ctx); err != nil {
			return err
		}
	}
	return nil
}

func (f *FakeHub) seedDefaultRoster(ctx context.Context) error {
	nowMs := f.clock.UnixMilli()
	weekEnd := nowMs + (7 * 24 * time.Hour).Milliseconds()
	return f.store.Tx(ctx, func(w *store.Writer) error {
		if _, err := w.ExecContext(ctx, `
			INSERT INTO on_duty_roster (id, name, timezone, rotation, handoff_time, rotation_json, enabled, version, updated_by, updated_at)
			VALUES ('odr_01JFAKE0000000000000000001', 'Primary Ops Roster', 'hub_local', 'weekly', '09:00',
			        ?, 1, 1, ?, ?)`,
			fmt.Sprintf(`{"start_date":"2026-12-07","primary":[%q,%q],"backup":[%q,%q]}`,
				SeedDevID, SeedMemberID, SeedMemberID, SeedOwnerID),
			SeedOwnerID, nowMs); err != nil {
			return fmt.Errorf("seed on_duty_roster: %w", err)
		}
		if _, err := w.ExecContext(ctx, `
			INSERT INTO on_duty_slot (id, roster_id, member_id, kind, starts_at, ends_at) VALUES
			  ('ods_01JFAKE0000000000000000001', 'odr_01JFAKE0000000000000000001', ?, 'primary', ?, ?),
			  ('ods_01JFAKE0000000000000000002', 'odr_01JFAKE0000000000000000001', ?, 'backup', ?, ?)`,
			SeedDevID, nowMs-3600000, weekEnd,
			SeedMemberID, nowMs-3600000, weekEnd); err != nil {
			return fmt.Errorf("seed on_duty_slot: %w", err)
		}
		return nil
	})
}

// preSeedScenarioDB seeds build_job / build_nodes rows BEFORE buildq.New hydrates active jobs
// into memory via loadActive.
func (f *FakeHub) preSeedScenarioDB(ctx context.Context) error {
	nowMs := f.clock.UnixMilli()
	switch f.cfg.Scenario {
	case "queue-of-5":
		if err := f.seedBuildNode(ctx); err != nil {
			return err
		}
		return f.seedQueueOf5(ctx, nowMs)
	case "queue-eta":
		return f.seedQueueETA(ctx, nowMs)
	default:
		return nil
	}
}

// applyScenario seeds scenario-specific SQLite state, FakeHermes scripts, FakeUPS/disk/memory
// readings, and live triggers.
func (f *FakeHub) applyScenario(ctx context.Context) error {
	nowMs := f.clock.UnixMilli()

	switch f.cfg.Scenario {
	case "busy-thread":
		f.primaryThreadID = SeedThreadBusyID
		f.hermes.SetDefaultScript(testkit.HermesRunScript{
			EventDelay: 12 * time.Millisecond,
			Frames: []testkit.HermesSSEFrame{
				{Event: "reasoning.summary", Data: map[string]any{
					"item_id": "rsn_busy_1",
					"text":    "Reviewing active pull requests, build queue health, and 8 GB baseline caps.",
				}},
				{Event: "plan.updated", Data: map[string]any{
					"steps": []map[string]any{
						{"title": "Check open build jobs", "state": "completed"},
						{"title": "Verify stream reducers", "state": "in_progress"},
						{"title": "Report readiness summary", "state": "pending"},
					},
				}},
				{Event: "tool.started", Data: map[string]any{
					"call_id":       "call_busy_1",
					"tool":          "read_file",
					"title":         "Read limits.yaml",
					"input_summary": "backend/internal/limits/limits.yaml",
				}},
				{Event: "tool.ended", Data: map[string]any{
					"call_id":        "call_busy_1",
					"tool":           "read_file",
					"title":          "Read limits.yaml",
					"output_summary": "8 GB baseline caps verified",
					"state":          "succeeded",
					"exit_code":      0,
				}},
				{Event: "text.delta", Data: map[string]any{"item_id": "msg_busy_1", "delta": "Release readiness summary: "}},
				{Event: "text.delta", Data: map[string]any{"item_id": "msg_busy_1", "delta": "all Phase 0 stream reducers pass, "}},
				{Event: "text.delta", Data: map[string]any{"item_id": "msg_busy_1", "delta": "and the hub is running within its 8 GB baseline budget."}},
				{Event: "usage", Data: map[string]any{
					"tokens_in":  512,
					"tokens_out": 128,
					"cost_micro": 2100,
					"model":      "claude-sonnet-4-6",
				}},
				{Event: "run.completed", Data: map[string]any{
					"item_id":    "msg_busy_1",
					"final_text": "Release readiness summary: all Phase 0 stream reducers pass, and the hub is running within its 8 GB baseline budget.",
					"usage": map[string]any{
						"tokens_in":  512,
						"tokens_out": 128,
						"cost_micro": 2100,
						"model":      "claude-sonnet-4-6",
					},
				}},
			},
		})
		f.autoStreamThreadID = SeedThreadBusyID

	case "steer":
		f.primaryThreadID = SeedThreadSteerID
		if err := f.seedExtraThread(ctx, SeedThreadSteerID, "Steerable build investigation", "idle"); err != nil {
			return err
		}
		f.hermes.EnqueueSessionScript(SeedThreadSteerID, testkit.HermesRunScript{
			EventDelay: 10 * time.Millisecond,
			Frames: []testkit.HermesSSEFrame{
				{Event: "text.delta", Data: map[string]any{"item_id": "msg_steer_1", "delta": "Investigating build logs... waiting for steer input. "}},
			},
			WaitForSteer: true,
		})

	case "stop":
		f.primaryThreadID = SeedThreadStopID
		if err := f.seedExtraThread(ctx, SeedThreadStopID, "Long-running cancellable turn", "idle"); err != nil {
			return err
		}
		f.hermes.EnqueueSessionScript(SeedThreadStopID, testkit.HermesRunScript{
			EventDelay:  10 * time.Millisecond,
			WaitForStop: true,
			RepeatDelta: "still working... ",
			RepeatEvery: 40 * time.Millisecond,
		})

	case "queue-of-5":
		// Seeded in preSeedScenarioDB so buildq.Queue.loadActive hydrates all 5 active jobs.

	case "interrupted-thread":
		f.primaryThreadID = SeedThreadInterruptedID
		if err := f.seedInterruptedThread(ctx, nowMs); err != nil {
			return err
		}

	case "sync-conflict":
		if err := f.seedSyncConflict(ctx, nowMs); err != nil {
			return err
		}

	case "hub-unreachable":
		f.unreachable.Store(true)

	case "lean-profile":
		// Profile is already lean by default (or verified against 8 GB baseline caps).

	case "alert-escalation":
		if err := f.seedAlertEscalation(ctx, nowMs); err != nil {
			return err
		}

	case "no-roster":
		if err := f.seedNoRosterAlert(ctx, nowMs); err != nil {
			return err
		}

	case "window-custom":
		if err := f.seedCustomWindow(ctx, nowMs); err != nil {
			return err
		}

	case "queue-eta":
		// Seeded in preSeedScenarioDB so buildq.Queue.loadActive hydrates active jobs + ETAs.

	case "memory-pressure":
		// Lean critical threshold is swap > 3 GiB; warn is swap > 1.5 GiB or compressed > 2 GiB (R20).
		f.memSampler.Set(mempressure.Sample{
			At:              f.clock.Now(),
			Pressure:        mempressure.PressureWarn,
			UsedBytes:       7200 << 20,
			TotalBytes:      8192 << 20,
			SwapUsedBytes:   2200 << 20,
			SwapTotalBytes:  4096 << 20,
			CompressedBytes: 2400 << 20,
			SwapOutBytes:    512 << 20,
		})
		if _, err := f.memGuard.Step(ctx); err != nil {
			return fmt.Errorf("step mempressure warn: %w", err)
		}
		f.streamHub.SetMemoryPressure(true)

	case "slow":
		if f.rpcDelay == 0 {
			f.rpcDelay = 3 * time.Second
		}

	case "errors":
		f.adminErrorsMode.Store(true)

	case "disk-low":
		total := uint64(500) << 30
		used := (total * 86) / 100
		f.diskSampler.Set(disk.Sample{
			At:         f.clock.Now(),
			Path:       f.stateDir,
			TotalBytes: total,
			UsedBytes:  used,
			FreeBytes:  total - used,
		})
		if _, err := f.diskMon.CheckNow(ctx); err != nil {
			return fmt.Errorf("step disk-low: %w", err)
		}

	case "on-battery":
		f.ups.SetOnBattery(62, 19)
		if err := f.insertAlert(ctx, seededAlert{
			ID:         "alr_01JFAKE_UPS_BATT_00001",
			Kind:       "ups_on_battery",
			Severity:   "warning",
			Source:     "ups",
			SubjectRef: "hub",
			TitleKey:   "alert.upsOnBattery.title",
			ParamsJSON: `{"pct":"62","minutes":"19"}`,
			CreatedAt:  nowMs - 120000,
			RoutedTo:   SeedDevID,
			DedupeKey:  "ups_on_battery:hub",
		}); err != nil {
			return err
		}

	case "queue-paused":
		if _, err := f.buildQueue.Submit(ctx, buildq.SubmitSpec{
			Kind:        buildq.KindCompile,
			ProjectID:   SeedProjectID,
			ThreadID:    SeedThreadBusyID,
			InitiatorID: SeedOwnerID,
			Cmd:         "go build ./...",
		}); err != nil {
			return fmt.Errorf("seed paused job 1: %w", err)
		}
		if _, err := f.buildQueue.Submit(ctx, buildq.SubmitSpec{
			Kind:        buildq.KindTest,
			ProjectID:   SeedProjectID,
			ThreadID:    SeedThreadBusyID,
			InitiatorID: SeedDevID,
			Cmd:         "go test ./...",
		}); err != nil {
			return fmt.Errorf("seed paused job 2: %w", err)
		}
		if _, err := f.buildQueue.Pause(ctx, SeedOwnerID, "Paused during release cutover", "idem-pause-seed"); err != nil {
			return fmt.Errorf("pause queue: %w", err)
		}

	case "privacy-new-version":
		if err := f.store.Tx(ctx, func(w *store.Writer) error {
			_, err := w.ExecContext(ctx, `
				INSERT INTO privacy_notice (version, text_en, text_zh, published_at, published_by)
				VALUES (2, ?, ?, ?, ?)`,
				defaultPrivacyTextEN(2), defaultPrivacyTextZH(2), nowMs, SeedOwnerID)
			return err
		}); err != nil {
			return fmt.Errorf("seed privacy notice v2: %w", err)
		}

	case "crash-reports-off":
		if err := f.store.Tx(ctx, func(w *store.Writer) error {
			_, err := w.ExecContext(ctx, `
				UPDATE hub_setting
				SET value_json = 'false', version = version + 1, updated_by = ?, updated_at = ?
				WHERE key = 'diagnostics.crash_reports.enabled'`, SeedOwnerID, nowMs)
			return err
		}); err != nil {
			return fmt.Errorf("seed crash-reports-off: %w", err)
		}

	case "wall-modes":
		if err := f.seedWallModes(ctx, nowMs); err != nil {
			return err
		}

	case "member-handover":
		if err := f.seedMemberHandover(ctx, nowMs); err != nil {
			return err
		}

	case "two-person-pending":
		if err := f.seedTwoPersonPending(ctx, nowMs); err != nil {
			return err
		}

	case "storage-checks":
		if err := f.seedStorageAndDevAccounts(ctx, nowMs); err != nil {
			return err
		}
	}

	f.refreshHubStatus()
	return nil
}

func (f *FakeHub) seedExtraThread(ctx context.Context, threadID, title, status string) error {
	nowMs := f.clock.UnixMilli()
	return f.store.Tx(ctx, func(w *store.Writer) error {
		_, err := w.ExecContext(ctx, `
			INSERT INTO thread (
				id, project_id, visibility, creator_id, title, status,
				repository_id, branch, budget_cap_micro, last_seq, created_at, updated_at
			) VALUES (?, ?, 'shared', ?, ?, ?, ?, 'main', NULL, 0, ?, ?)`,
			threadID, SeedProjectID, SeedOwnerID, title, status, SeedRepoID, nowMs-10000, nowMs-1000)
		return err
	})
}

func (f *FakeHub) seedBuildNode(ctx context.Context) error {
	nowMs := f.clock.UnixMilli()
	capsJSON, _ := json.Marshal([]string{"os:macos", "arch:arm64", "xcode:26.0", "heavy:true"})
	resJSON, _ := json.Marshal(map[string]any{
		"cpu_cores":        12,
		"mem_bytes":        int64(32) << 30,
		"disk_free_bytes":  int64(320) << 30,
		"disk_total_bytes": int64(500) << 30,
		"load1":            0.42,
		"node_time_ms":     nowMs,
	})
	return f.store.Tx(ctx, func(w *store.Writer) error {
		_, err := w.ExecContext(ctx, `
			INSERT OR REPLACE INTO build_nodes (
				id, name, owner_member_id, os, capabilities_json, trusted_signing,
				last_seen_at, state, arch, version, cert_not_after, resources_json,
				created_by, created_at, version_row, health_json
			) VALUES (?, 'mac-studio-node-1', ?, 'macos', ?, 0, ?, 'online', 'arm64', '0.1.0-fake', ?, ?, ?, ?, 1, '[]')`,
			SeedNodeMacID, SeedOwnerID, string(capsJSON), nowMs,
			nowMs+(89*24*time.Hour).Milliseconds(), string(resJSON), SeedOwnerID, nowMs-3600000)
		return err
	})
}

func (f *FakeHub) seedQueueOf5(ctx context.Context, nowMs int64) error {
	return f.store.Tx(ctx, func(w *store.Writer) error {
		jobs := []struct {
			id, kind, prio, state, resClass, route, ranOn, nodeID, waitReason, cmd string
			nodeReq                                                                int
			enqueuedOffset                                                         int64
		}{
			{"job_01JFAKE0000000000000000001", "compile", "normal", "Running", "standard", "hub", "hub", "", "", "go build ./...", 0, -45000},
			{"job_01JFAKE0000000000000000002", "test", "normal", "Running", "standard", "node:" + SeedNodeMacID, "node:" + SeedNodeMacID, SeedNodeMacID, "", "swift test", 0, -35000},
			{"job_01JFAKE0000000000000000003", "compile", "normal", "Queued", "standard", "hub", "", "", "slot_busy", "go test ./internal/...", 0, -20000},
			{"job_01JFAKE0000000000000000004", "package", "normal", "Held", "heavy", "window", "", "", "heavy_window", "xcodebuild archive", 0, -15000},
			{"job_01JFAKE0000000000000000005", "ui-test", "normal", "Held", "heavy", "cloud:" + SeedCloudRunID, "", "", "heavy_window", "gradle connectedAndroidTest", 1, -10000},
		}
		for _, j := range jobs {
			var startedAt any
			if j.state == "Running" {
				startedAt = nowMs + j.enqueuedOffset + 2000
			}
			if _, err := w.ExecContext(ctx, `
				INSERT INTO build_job (
					id, kind, project_id, thread_id, initiator_id, priority, state,
					enqueued_at, started_at, cmd, timeout_s, resource_class, route,
					ran_on, node_id, wait_reason, node_required
				) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, 1800, ?, ?, ?, ?, ?, ?)`,
				j.id, j.kind, SeedProjectID, SeedThreadBusyID, SeedOwnerID, j.prio, j.state,
				nowMs+j.enqueuedOffset, startedAt, j.cmd, j.resClass, j.route,
				j.ranOn, j.nodeID, j.waitReason, j.nodeReq); err != nil {
				return fmt.Errorf("insert queue-of-5 job %s: %w", j.id, err)
			}
		}
		return nil
	})
}

func (f *FakeHub) seedInterruptedThread(ctx context.Context, nowMs int64) error {
	return f.store.Tx(ctx, func(w *store.Writer) error {
		if _, err := w.ExecContext(ctx, `
			INSERT INTO thread (
				id, project_id, visibility, creator_id, title, status,
				repository_id, branch, budget_cap_micro, last_seq, created_at, updated_at
			) VALUES (?, ?, 'shared', ?, 'Release publish interrupted mid-turn', 'interrupted', ?, 'release/v6', NULL, 2, ?, ?)`,
			SeedThreadInterruptedID, SeedProjectID, SeedOwnerID, SeedRepoID, nowMs-180000, nowMs-60000); err != nil {
			return err
		}
		if _, err := w.ExecContext(ctx, `
			INSERT INTO message (id, thread_id, seq, sender_id, client_msg_id, kind, mode, state, text, attachments, turn_id, created_at)
			VALUES ('msg_01JFAKE_INT_0000000000001', ?, 1, ?, 'seed_int_1', 'prompt', 'queue', 'in_turn',
			        'Open the release PR and notify the Feishu group.', '[]', 'trn_01JFAKE_INT_0000000000001', ?)`,
			SeedThreadInterruptedID, SeedOwnerID, nowMs-170000); err != nil {
			return err
		}
		if _, err := w.ExecContext(ctx, `
			INSERT INTO turn (
				id, thread_id, initiator_id, cosender_ids, state, backend, profile, model,
				boot_id, started_at, ended_at, tokens_in, tokens_out, cost_micro, end_reason
			) VALUES ('trn_01JFAKE_INT_0000000000001', ?, ?, '[]', 'interrupted', 'hermes', 'coordinator',
			          'claude-sonnet-4-6', 'boot_prev_crashed', ?, ?, 420, 110, 1800, 'hub_restarted')`,
			SeedThreadInterruptedID, SeedOwnerID, nowMs-170000, nowMs-60000); err != nil {
			return err
		}
		if _, err := w.ExecContext(ctx, `
			INSERT INTO side_effect (
				id, origin_kind, origin_id, thread_id, initiator_id, kind, target, idem_key,
				state, attempts, result, created_at, updated_at
			) VALUES
			  ('sfx_01JFAKE_CONFIRMED_00001', 'turn', 'trn_01JFAKE_INT_0000000000001', ?, ?,
			   'github.pr', 'guildhall-demo/guild-app#42', 'idem-sfx-pr-1', 'confirmed', 1,
			   '{"pr_number":42}', ?, ?),
			  ('sfx_01JFAKE_UNCERTAIN_00002', 'turn', 'trn_01JFAKE_INT_0000000000001', ?, ?,
			   'feishu.message.post', 'oc_fake_admins', 'idem-sfx-feishu-2', 'uncertain', 1,
			   'hub restarted while HTTP request was in flight', ?, ?)`,
			SeedThreadInterruptedID, SeedOwnerID, nowMs-120000, nowMs-115000,
			SeedThreadInterruptedID, SeedOwnerID, nowMs-65000, nowMs-60000); err != nil {
			return err
		}
		if _, err := w.ExecContext(ctx, `INSERT INTO topic_seq (topic, last_seq) VALUES (?, 2)`,
			"thread:"+SeedThreadInterruptedID); err != nil {
			return err
		}
		return nil
	})
}

func (f *FakeHub) seedSyncConflict(ctx context.Context, nowMs int64) error {
	return f.store.Tx(ctx, func(w *store.Writer) error {
		_, err := w.ExecContext(ctx, `
			UPDATE backlog_item
			SET version = 3,
			    fields = '{"title":"Ship 8 GB baseline (local edit)","priority":"P0","status":"in_progress"}',
			    sync_state = 'conflict',
			    sync_base = '{"title":"Verify 8 GB lean profile chip","priority":"P1","status":"in_progress"}',
			    updated_by = ?,
			    updated_at = ?
			WHERE id = ?`,
			SeedOwnerID, nowMs, SeedBacklogID)
		return err
	})
}

type seededAlert struct {
	ID              string
	Kind            string
	Severity        string
	Source          string
	SubjectRef      string
	TitleKey        string
	ParamsJSON      string
	CreatedAt       int64
	RoutedTo        string
	EscalationLevel int
	NextEscAt       *int64
	DedupeKey       string
}

func (f *FakeHub) insertAlert(ctx context.Context, a seededAlert) error {
	return f.store.Tx(ctx, func(w *store.Writer) error {
		var nextEsc any
		if a.NextEscAt != nil {
			nextEsc = *a.NextEscAt
		}
		if _, err := w.ExecContext(ctx, `
			INSERT INTO alert (
				id, kind, severity, source, subject_ref, title_key, params_json,
				created_at, last_seen_at, routed_to, escalation_level, next_escalation_at,
				dedupe_key, count
			) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, 1)`,
			a.ID, a.Kind, a.Severity, a.Source, a.SubjectRef, a.TitleKey, a.ParamsJSON,
			a.CreatedAt, a.CreatedAt, a.RoutedTo, a.EscalationLevel, nextEsc, a.DedupeKey); err != nil {
			return err
		}
		return nil
	})
}

func (f *FakeHub) seedAlertEscalation(ctx context.Context, nowMs int64) error {
	critNext := nowMs + (10 * time.Minute).Milliseconds()
	warnNext := nowMs + (30 * time.Minute).Milliseconds()
	if err := f.insertAlert(ctx, seededAlert{
		ID:              "alr_01JFAKE_CRIT_000000001",
		Kind:            "backup_failed",
		Severity:        "critical",
		Source:          "backup",
		SubjectRef:      "bkt_01JFAKE0000000000000000001",
		TitleKey:        "alert.backupFailed.title",
		ParamsJSON:      `{"target":"s3-offsite"}`,
		CreatedAt:       nowMs,
		RoutedTo:        SeedDevID,
		EscalationLevel: 0,
		NextEscAt:       &critNext,
		DedupeKey:       "backup_failed:s3-offsite",
	}); err != nil {
		return err
	}
	if err := f.insertAlert(ctx, seededAlert{
		ID:              "alr_01JFAKE_WARN_000000002",
		Kind:            "archive_lag",
		Severity:        "warning",
		Source:          "archive",
		SubjectRef:      SeedProjectID,
		TitleKey:        "alert.archiveLag.title",
		ParamsJSON:      `{"hours":"26"}`,
		CreatedAt:       nowMs,
		RoutedTo:        SeedDevID,
		EscalationLevel: 0,
		NextEscAt:       &warnNext,
		DedupeKey:       "archive_lag:" + SeedProjectID,
	}); err != nil {
		return err
	}
	f.sendFakeAlertCard(ctx, "ou_fake_bob", "alr_01JFAKE_CRIT_000000001", "critical", "backup_failed", 0)
	f.sendFakeAlertCard(ctx, "ou_fake_bob", "alr_01JFAKE_WARN_000000002", "warning", "archive_lag", 0)
	return nil
}

func (f *FakeHub) seedNoRosterAlert(ctx context.Context, nowMs int64) error {
	if err := f.insertAlert(ctx, seededAlert{
		ID:              "alr_01JFAKE_NOROSTER_00001",
		Kind:            "node_offline",
		Severity:        "warning",
		Source:          "nodes",
		SubjectRef:      SeedNodeMacID,
		TitleKey:        "alert.nodeOffline.title",
		ParamsJSON:      `{"node":"mac-studio-node-1"}`,
		CreatedAt:       nowMs,
		RoutedTo:        "all_admins",
		EscalationLevel: 2,
		DedupeKey:       "node_offline:" + SeedNodeMacID,
	}); err != nil {
		return err
	}
	for _, openID := range []string{"ou_fake_alice", "ou_fake_bob", "ou_fake_carol"} {
		f.sendFakeAlertCard(ctx, openID, "alr_01JFAKE_NOROSTER_00001", "warning", "node_offline", 2)
	}
	return nil
}

func (f *FakeHub) seedCustomWindow(ctx context.Context, nowMs int64) error {
	// Custom exclusive window 22:00-02:00 crossing midnight (R37, WP-024).
	const customVal = `{"enabled":true,"start":"22:00","end":"02:00","days":["mon","tue","wed","thu","fri","sat","sun"],"tz":"hub_local"}`
	if err := f.store.Tx(ctx, func(w *store.Writer) error {
		if _, err := w.ExecContext(ctx, `
			UPDATE hub_setting
			SET value_json = ?, version = version + 1, updated_by = ?, updated_at = ?
			WHERE key = 'buildq.exclusive_window'`, customVal, SeedOwnerID, nowMs); err != nil {
			return err
		}
		raw, err := stream.EncodePayload("window.changed", &v1.WindowChanged{
			Setting: &v1.ExclusiveWindowSetting{
				Enabled: true,
				Start:   "22:00",
				End:     "02:00",
				Days:    []string{"mon", "tue", "wed", "thu", "fri", "sat", "sun"},
				Tz:      "hub_local",
			},
			Version:      2,
			By:           SeedOwnerID,
			DerivedTimes: computeDerivedWindowTimes("22:00", "02:00"),
		}, "")
		if err != nil {
			return err
		}
		_, err = w.AppendEvent(ctx, "hub", "window.changed", raw)
		return err
	}); err != nil {
		return err
	}
	return nil
}

func (f *FakeHub) seedQueueETA(ctx context.Context, nowMs int64) error {
	// Seed 20 historical completed duration samples per resource class (light=15s, standard=90s, heavy=480s)
	// in SeedProjectID, and only 2 samples in SeedProjectAltID (< 3 samples => eta_at MUST be null, R48).
	return f.store.Tx(ctx, func(w *store.Writer) error {
		classes := []struct {
			resClass string
			kind     string
			baseSec  int64
		}{
			{"light", "compile", 15},
			{"standard", "test", 90},
			{"heavy", "package", 480},
		}
		for _, c := range classes {
			for i := 0; i < 20; i++ {
				// Spread around baseSec so the exact median equals baseSec.
				durMs := (c.baseSec + int64(i-10)) * 1000
				if durMs < 1000 {
					durMs = 1000
				}
				ended := nowMs - int64((20-i)*60000)
				started := ended - durMs
				id := fmt.Sprintf("job_hist_%s_%02d", c.resClass, i+1)
				if _, err := w.ExecContext(ctx, `
					INSERT INTO build_job (
						id, kind, project_id, thread_id, initiator_id, priority, state,
						enqueued_at, started_at, ended_at, cmd, timeout_s, exit_code,
						resource_class, route, ran_on
					) VALUES (?, ?, ?, ?, ?, 'normal', 'Succeeded', ?, ?, ?, 'echo ok', 600, 0, ?, 'hub', 'hub')`,
					id, c.kind, SeedProjectID, SeedThreadBusyID, SeedOwnerID,
					started-1000, started, ended, c.resClass); err != nil {
					return err
				}
			}
		}

		// Only 2 samples for SeedProjectAltID -> fewer than 3 samples -> eta_at MUST be NULL.
		for i := range 2 {
			ended := nowMs - int64((2-i)*60000)
			started := ended - 45000
			if _, err := w.ExecContext(ctx, `
				INSERT INTO build_job (
					id, kind, project_id, thread_id, initiator_id, priority, state,
					enqueued_at, started_at, ended_at, cmd, timeout_s, exit_code,
					resource_class, route, ran_on
				) VALUES (?, 'compile', ?, ?, ?, 'normal', 'Succeeded', ?, ?, ?, 'echo ok', 600, 0, 'standard', 'hub', 'hub')`,
				fmt.Sprintf("job_hist_alt_%02d", i+1), SeedProjectAltID, SeedThreadBusyID, SeedOwnerID,
				started-1000, started, ended); err != nil {
				return err
			}
		}

		// Compute medians using exact R48 helper and seed active queue with computed eta_at.
		lightMed := computeMedianDurationMs(sampleSlice(15, 20))
		stdMed := computeMedianDurationMs(sampleSlice(90, 20))
		heavyMed := computeMedianDurationMs(sampleSlice(480, 20))

		runningRem := int64(30000) // running standard job has ~30s remaining
		etaLight := nowMs + runningRem
		etaStd := etaLight + lightMed
		etaHeavy := etaStd + stdMed

		active := []struct {
			id, proj, kind, state, resClass, route, ranOn, waitReason, cmd string
			eta                                                            *int64
			off                                                            int64
		}{
			{"job_01JFAKE_ETA_000000001", SeedProjectID, "test", "Running", "standard", "hub", "hub", "", "go test ./...", nil, -60000},
			{"job_01JFAKE_ETA_000000002", SeedProjectID, "compile", "Queued", "light", "hub", "", "slot_busy", "go vet ./...", proto.Int64(etaLight), -30000},
			{"job_01JFAKE_ETA_000000003", SeedProjectID, "test", "Queued", "standard", "hub", "", "slot_busy", "go test ./internal/stream/...", proto.Int64(etaStd), -20000},
			{"job_01JFAKE_ETA_000000004", SeedProjectID, "package", "Held", "heavy", "window", "", "heavy_window", "xcodebuild archive", proto.Int64(etaHeavy + heavyMed - heavyMed), -10000},
			{"job_01JFAKE_ETA_000000005", SeedProjectAltID, "compile", "Queued", "standard", "hub", "", "slot_busy", "go build ./sandbox", nil, -5000},
		}
		for _, j := range active {
			var started any
			if j.state == "Running" {
				started = nowMs + j.off
			}
			var etaVal any
			if j.eta != nil {
				etaVal = *j.eta
			}
			if _, err := w.ExecContext(ctx, `
				INSERT INTO build_job (
					id, kind, project_id, thread_id, initiator_id, priority, state,
					enqueued_at, started_at, cmd, timeout_s, resource_class, route,
					ran_on, wait_reason, eta_at
				) VALUES (?, ?, ?, ?, ?, 'normal', ?, ?, ?, ?, 1800, ?, ?, ?, ?, ?)`,
				j.id, j.kind, j.proj, SeedThreadBusyID, SeedOwnerID, j.state,
				nowMs+j.off, started, j.cmd, j.resClass, j.route, j.ranOn, j.waitReason, etaVal); err != nil {
				return err
			}
		}
		return nil
	})
}

func (f *FakeHub) seedWallModes(ctx context.Context, nowMs int64) error {
	return f.store.Tx(ctx, func(w *store.Writer) error {
		if _, err := w.ExecContext(ctx, `
			INSERT OR REPLACE INTO wall_device (id, name, scope, mode, token_hash, paired_by, last_seen, ambient_start, app_version) VALUES
			  (?, 'Engineering Wall (Full)', 'all', 'full', ?, ?, ?, NULL, '1.0.0-fake'),
			  (?, 'Lobby Wall (Summary)', 'all', 'summary', ?, ?, ?, NULL, '1.0.0-fake'),
			  (?, 'Night Wall (Ambient)', 'all', 'ambient', ?, ?, ?, '21:00', '1.0.0-fake')`,
			SeedWallFullID, sha256Hex(SeedWallTokenFull), SeedOwnerID, nowMs,
			SeedWallSummID, sha256Hex(SeedWallTokenSummary), SeedOwnerID, nowMs,
			SeedWallAmbID, sha256Hex(SeedWallTokenAmbient), SeedOwnerID, nowMs); err != nil {
			return err
		}
		return nil
	})
}

func (f *FakeHub) seedMemberHandover(ctx context.Context, nowMs int64) error {
	return f.store.Tx(ctx, func(w *store.Writer) error {
		if _, err := w.ExecContext(ctx, `
			INSERT INTO member (
				id, feishu_open_id, feishu_union_id, name, language, git_email,
				status, provisioned_by, provisioned_at, department_id, crash_reports, version
			) VALUES
			  (?, 'ou_fake_invited', 'on_fake_invited', 'Frank Zhou', 'zh-Hans', 'frank@guildhall.test',
			   'invited', ?, ?, 'od_eng', 1, 1),
			  (?, 'ou_fake_deact', 'on_fake_deact', 'Grace Sun', 'zh-Hans', 'grace@guildhall.test',
			   'deactivated', ?, ?, 'od_ops', 1, 2)`,
			SeedInvitedID, SeedOwnerID, nowMs-3600000,
			SeedDeactID, SeedOwnerID, nowMs-86400000); err != nil {
			return err
		}
		if _, err := w.ExecContext(ctx, `
			UPDATE member SET deactivated_at = ?, deactivated_by = ? WHERE id = ?`,
			nowMs-600000, SeedOwnerID, SeedDeactID); err != nil {
			return err
		}
		if _, err := w.ExecContext(ctx, `
			INSERT INTO handover (id, member_id, reason, started_by, started_at, state)
			VALUES (?, ?, 'deactivation', ?, ?, 'open')`,
			SeedHandoverID, SeedDeactID, SeedOwnerID, nowMs-600000); err != nil {
			return err
		}
		items := []struct {
			id, kind, ref, summary string
		}{
			{"hni_01JFAKE0000000000000000001", "automation", "aut_nightly_sync", "Nightly changelog summary automation"},
			{"hni_01JFAKE0000000000000000002", "on_duty_slot", "ods_next_week", "Next week primary on-duty slot"},
			{"hni_01JFAKE0000000000000000003", "build_node", SeedNodeMacID, "mac-studio-node-1 registration"},
			{"hni_01JFAKE0000000000000000004", "devinfo_recipient", "age1fakegrace", "Release manager age recipient in guild-devinfo"},
		}
		for _, it := range items {
			if _, err := w.ExecContext(ctx, `
				INSERT INTO handover_item (id, handover_id, kind, ref, summary, suggested_to, state)
				VALUES (?, ?, ?, ?, ?, ?, 'todo')`,
				it.id, SeedHandoverID, it.kind, it.ref, it.summary, SeedDevID); err != nil {
				return err
			}
		}
		return nil
	})
}

func (f *FakeHub) seedTwoPersonPending(ctx context.Context, nowMs int64) error {
	exp := nowMs + (24 * time.Hour).Milliseconds()
	return f.store.Tx(ctx, func(w *store.Writer) error {
		_, err := w.ExecContext(ctx, `
			INSERT INTO two_person_request (
				id, action, target, payload_json, initiator_id, initiated_at, expires_at,
				needs_super_admin, state
			) VALUES
			  (?, 'grant_super_admin', ?, '{"summary":"Grant super_admin to Bob Wang"}', ?, ?, ?, 1, 'pending'),
			  (?, 'replace_archive_credentials', 'archive_remote', '{"summary":"Rotate archive remote deploy key"}', ?, ?, ?, 1, 'pending')`,
			SeedTwoPersonID1, SeedDevID, SeedOwnerID, nowMs-300000, exp,
			SeedTwoPersonID2, SeedOwnerID, nowMs-180000, exp)
		return err
	})
}

func (f *FakeHub) seedStorageAndDevAccounts(ctx context.Context, nowMs int64) error {
	f.gitRemote.SetFailure("", "")
	return f.store.Tx(ctx, func(w *store.Writer) error {
		if _, err := w.ExecContext(ctx, `
			INSERT INTO archive_remote (
				id, url, auth_kind, secret_ref, ssh_public_key, host_key_pin, layout,
				branch_template, last_push_at, lag_seconds, status, version, updated_by, updated_at
			) VALUES (
				1, 'git@github.com:guildhall-demo/guild-archives.git', 'ssh_deploy_key',
				'secrets/archive/deploy_key', 'ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIFakeGuildHallKey',
				'SHA256:FakeHostKeyFingerprintGuildHallTest000001', 'single_repo',
				'archive/{project}', ?, 120, 'ok', 1, ?, ?
			)`, nowMs-120000, SeedOwnerID, nowMs); err != nil {
			return err
		}
		s3Cfg, _ := json.Marshal(map[string]string{
			"endpoint":      f.s3.URL(),
			"bucket":        "guildhall-backups",
			"prefix":        "hub/",
			"region":        "us-east-1",
			"access_key_id": "AKIAFAKEGUILDHALL",
		})
		if _, err := w.ExecContext(ctx, `
			INSERT INTO backup_target (
				id, name, kind, config_json, secret_ref, recipients_json, enabled,
				last_backup_at, created_by, created_at, version, updated_at
			) VALUES (
				'bkt_01JFAKE0000000000000000001', 'Off-site S3 Backups', 's3', ?,
				'secrets/backup/s3_secret', '[]', 1, ?, ?, ?, 1, ?
			)`, string(s3Cfg), nowMs-3600000, SeedOwnerID, nowMs-86400000, nowMs); err != nil {
			return err
		}
		if _, err := w.ExecContext(ctx, `
			INSERT INTO cloud_runner (
				id, name, provider, repository, labels_json, secret_ref, cost_per_minute_note,
				spend_cap_micro, enabled, created_by, created_at, version, updated_at
			) VALUES (
				?, 'gha-android-arm64', 'github_actions', 'guildhall-demo/guild-app',
				'["ubuntu-latest","android"]', 'secrets/cloudrunner/gha', '$0.008/min',
				NULL, 1, ?, ?, 1, ?
			)`, SeedCloudRunID, SeedOwnerID, nowMs-86400000, nowMs); err != nil {
			return err
		}
		appleFields, _ := json.Marshal(map[string]any{
			"program_type":            "organization",
			"team_id":                 "TEAMFAKE01",
			"account_holder_name":     "Alice Chen",
			"account_holder_apple_id": "apple@guildhall.test",
			"asc_api_key_path":        "apple/asc-ci-app-manager.p8.sops",
		})
		playFields, _ := json.Marshal(map[string]any{
			"developer_account_id":  "PLAYFAKE01",
			"account_owner":         "Alice Chen",
			"service_account_path":  "android/play-service-account.sops.json",
			"play_internal_enabled": false,
			"check_package":         "com.guildhall.android",
		})
		if _, err := w.ExecContext(ctx, `
			INSERT INTO developer_account (id, platform, account_key, fields_json, status, version, updated_by, updated_at) VALUES
			  ('dva_01JFAKE_APPLE_00000001', 'apple', 'TEAMFAKE01', ?, 'configured', 1, ?, ?),
			  ('dva_01JFAKE_PLAY_000000002', 'google_play', 'PLAYFAKE01', ?, 'configured', 1, ?, ?)`,
			string(appleFields), SeedOwnerID, nowMs,
			string(playFields), SeedOwnerID, nowMs); err != nil {
			return err
		}
		return nil
	})
}

func sha256Hex(raw string) string {
	sum := sha256.Sum256([]byte(raw))
	return hex.EncodeToString(sum[:])
}

func sampleSlice(baseSec int64, count int) []int64 {
	out := make([]int64, count)
	for i := range count {
		dur := (baseSec + int64(i-count/2)) * 1000
		if dur < 1000 {
			dur = 1000
		}
		out[i] = dur
	}
	return out
}

// computeMedianDurationMs computes the R48 median duration in ms (returns 0 if fewer than 3 samples).
func computeMedianDurationMs(samples []int64) int64 {
	if len(samples) < 3 {
		return 0
	}
	cp := append([]int64(nil), samples...)
	slices.Sort(cp)
	mid := len(cp) / 2
	if len(cp)%2 == 1 {
		return cp[mid]
	}
	return (cp[mid-1] + cp[mid]) / 2
}

// computeDerivedWindowTimes derives R12 schedule times strictly from start and end HH:MM values
// without hardcoding any default times.
func computeDerivedWindowTimes(startHHMM, endHHMM string) map[string]string {
	addMinutes := func(hhmm string, delta int) string {
		var h, m int
		if _, err := fmt.Sscanf(hhmm, "%d:%d", &h, &m); err != nil {
			return hhmm
		}
		total := (h*60 + m + delta) % (24 * 60)
		if total < 0 {
			total += 24 * 60
		}
		return fmt.Sprintf("%02d:%02d", total/60, total%60)
	}
	return map[string]string{
		"cleanup_nightly": addMinutes(startHHMM, 90),
		"cleanup_sunday":  addMinutes(startHHMM, 150),
		"restore_drill":   addMinutes(endHHMM, 30),
	}
}

func defaultPrivacyTextEN(ver int) string {
	return fmt.Sprintf(
		"Guild Hall Privacy & Activity Notice (Version %d).\n\n"+
			"What is recorded: foreground active time inside Guild Hall only, prompts and messages "+
			"(retained per hub retention policy, default 180 days), and crash diagnostics "+
			"(app version, platform, OS version, stack trace; opt-out available in Settings).\n\n"+
			"Never recorded: keystrokes, screen content, activity outside Guild Hall, location, "+
			"camera, microphone, or private-thread text for team dashboards or ledgers.",
		ver,
	)
}

func defaultPrivacyTextZH(ver int) string {
	return fmt.Sprintf(
		"百工坊隐私与记录说明（第 %d 版）。\n\n"+
			"记录范围：仅记录百工坊前台活跃时间、账号对话提示词与消息（默认保留 180 天，管理员可配置），"+
			"以及崩溃诊断信息（应用版本、平台、系统版本、堆栈；可在设置中关闭）。\n\n"+
			"绝不记录：键盘敲击、屏幕内容、应用外活动、定位、摄像头、麦克风，"+
			"以及私密对话的正文内容（任何角色包括管理员与所有者均不可查看）。",
		ver,
	)
}
