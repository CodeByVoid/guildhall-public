package testkit_test

import (
	"bytes"
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	v1 "github.com/CodeByVoid/guildhall/backend/gen/guildhall/v1"
	"github.com/CodeByVoid/guildhall/backend/internal/adapters"
	"github.com/CodeByVoid/guildhall/backend/internal/api"
	"github.com/CodeByVoid/guildhall/backend/internal/archive"
	"github.com/CodeByVoid/guildhall/backend/internal/audit"
	"github.com/CodeByVoid/guildhall/backend/internal/blob"
	"github.com/CodeByVoid/guildhall/backend/internal/diagnostics"
	"github.com/CodeByVoid/guildhall/backend/internal/feishu"
	"github.com/CodeByVoid/guildhall/backend/internal/identity"
	"github.com/CodeByVoid/guildhall/backend/internal/library"
	"github.com/CodeByVoid/guildhall/backend/internal/limits"
	"github.com/CodeByVoid/guildhall/backend/internal/locks"
	"github.com/CodeByVoid/guildhall/backend/internal/policy"
	"github.com/CodeByVoid/guildhall/backend/internal/privacy"
	"github.com/CodeByVoid/guildhall/backend/internal/relay"
	"github.com/CodeByVoid/guildhall/backend/internal/reports"
	"github.com/CodeByVoid/guildhall/backend/internal/secrets"
	"github.com/CodeByVoid/guildhall/backend/internal/settings"
	"github.com/CodeByVoid/guildhall/backend/internal/signer"
	"github.com/CodeByVoid/guildhall/backend/internal/store"
	"github.com/CodeByVoid/guildhall/backend/internal/stream"
	"github.com/CodeByVoid/guildhall/backend/internal/testkit"
	"github.com/CodeByVoid/guildhall/backend/internal/twoperson"
	"github.com/CodeByVoid/guildhall/backend/internal/wall"
)

// ---------- 1. Exhaustive Secret Canary Audit (WP-173) ----------

func TestWP173_ExhaustiveSecretCanaryAudit(t *testing.T) {
	ctx := context.Background()
	clk := testkit.NewClock(time.Date(2026, 12, 14, 14, 0, 0, 0, time.UTC))
	rootDir := t.TempDir()

	sizes, err := store.SizesForProfile("lean")
	if err != nil {
		t.Fatalf("SizesForProfile: %v", err)
	}
	st, err := store.Open(ctx, store.Options{
		Path:    filepath.Join(rootDir, "privacy_canary.db"),
		Readers: 4,
	}.WithSizes(sizes))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	auditDir := filepath.Join(rootDir, "audit")
	alog, err := audit.Open(st, audit.Options{Dir: auditDir, Now: clk.Now})
	if err != nil {
		t.Fatalf("audit.Open: %v", err)
	}
	t.Cleanup(func() { _ = alog.Close() })

	// Capture ALL structured logs emitted during the audit.
	var logBuf bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelDebug}))

	// Plant 6 distinct synthetic secret canaries matching every WP-173 category
	// (constructed via concatenation so static repo secret scanners never false-positive on test source).
	canaries := map[string]string{
		"anthropic_api_key": "sk-" + "ant-api03-CANARYSECRET99887766554433221100",
		"github_pat":        "ghp" + "_CANARYGITHUBPAT99887766554433221100",
		"aws_access_key":    "AKIA" + "IOSFODNN7CANARY9",
		"tailscale_ip":      "100.88.77.66",
		"tailscale_host":    "guild-hub-canary.tail1234.ts.net",
		"signing_pem_body":  "MIIEvgIBADANBgkqhkiG9w0BAQEFAASCBKCANARYKEY99",
		"age_secret_key":    "AGE-SECRET-" + "KEY-1QQQQQQQQQQQQQQQQQQQQQQQQQQQQQQQQQQQQQQQQQQQQQQQQQQQQCANARY",
	}
	fullPEM := "-----BEGIN " + "PRIVATE KEY-----\n" + canaries["signing_pem_body"] + "\n-----END " + "PRIVATE KEY-----"
	combinedRaw := fmt.Sprintf(
		"prompt leak anthropic=%s github=%s aws=%s ip=%s host=%s age=%s pem=%s",
		canaries["anthropic_api_key"],
		canaries["github_pat"],
		canaries["aws_access_key"],
		canaries["tailscale_ip"],
		canaries["tailscale_host"],
		canaries["age_secret_key"],
		fullPEM,
	)

	assertNoCanary := func(where string, data string) {
		t.Helper()
		for name, val := range canaries {
			if strings.Contains(data, val) {
				t.Fatalf("SECRET CANARY LEAK (%s) detected in %s! snippet=%q", name, where, truncateSnippet(data, 240))
			}
		}
	}

	// (a) Encrypted secrets store: write all secrets via secrets.Put -> raw ciphertext on disk MUST NOT contain plaintext;
	// Secret / Secrets / ProviderCreds String(), JSON, and slog formatting MUST emit [redacted].
	masterKey := make([]byte, 32)
	if _, err := rand.Read(masterKey); err != nil {
		t.Fatal(err)
	}
	secretsDir := filepath.Join(rootDir, "secrets")
	secStore, err := secrets.Open(ctx, secrets.Options{
		Dir:      secretsDir,
		Keychain: secrets.NewMemoryKeychainProvider(masterKey),
		Now:      clk.Now,
	})
	if err != nil {
		t.Fatalf("secrets.Open: %v", err)
	}
	for k, v := range canaries {
		if err := secStore.Put(ctx, "canary/"+k, secrets.NewSecret(v)); err != nil {
			t.Fatalf("secStore.Put(%s): %v", k, err)
		}
	}
	if err := filepath.WalkDir(secretsDir, func(path string, d fs.DirEntry, werr error) error {
		if werr != nil || d.IsDir() {
			return werr
		}
		raw, rerr := os.ReadFile(path)
		if rerr != nil {
			return rerr
		}
		assertNoCanary("secrets file "+filepath.Base(path), string(raw))
		return nil
	}); err != nil {
		t.Fatalf("walk secretsDir: %v", err)
	}

	creds := adapters.ProviderCreds{
		AccountID: "acc_1",
		OrgID:     "org_1",
		Vendor:    "anthropic",
		Secrets:   secrets.NewSecrets(canaries),
	}
	credsJSON, _ := json.Marshal(creds)
	assertNoCanary("ProviderCreds.String()", creds.String())
	assertNoCanary("ProviderCreds JSON", string(credsJSON))
	logger.Info("executor launch test", "creds", creds, "raw_secret", secrets.NewSecret(canaries["anthropic_api_key"]))

	// (b) OutputFilter (Layer-2 Rabin-Karp + SHA-256 signing fingerprints + Layer-3 credential/network patterns):
	// scrubs prompts, tool outputs, build logs, and Feishu alert card JSON!
	filter := feishu.NewOutputFilter(nil)
	filter.AddSecretValue("signing_job_1", canaries["signing_pem_body"])
	filter.AddSecretValue("signing_job_1", canaries["age_secret_key"])

	scrubbedText := filter.FilterText(combinedRaw)
	assertNoCanary("feishu.OutputFilter.FilterText", scrubbedText)

	card := feishu.RenderAlertCard("en", feishu.DeepLinkConfig{H5BaseURL: "https://guild.example"}, feishu.AlertCardData{
		AlertID:      "alr_canary_1",
		Kind:         "backup_failed",
		Severity:     "critical",
		Subject:      filter.FilterText(combinedRaw),
		Source:       "backup",
		RoutedToName: "Primary OnDuty",
		FirstSeen:    clk.Now(),
		LastSeen:     clk.Now(),
		Count:        1,
	})
	cardRaw, err := json.Marshal(card)
	if err != nil {
		t.Fatalf("marshal alert card: %v", err)
	}
	filteredCardRaw, _, err := filter.FilterJSON(cardRaw)
	if err != nil {
		t.Fatalf("filter card JSON: %v", err)
	}
	assertNoCanary("Feishu alert card JSON", string(filteredCardRaw))

	// (c) Signer LogScrubber (streaming signing build log redaction including chunk boundary splits!).
	rkKey, err := signer.NewRabinKarpKey()
	if err != nil {
		t.Fatalf("NewRabinKarpKey: %v", err)
	}
	scrubber := signer.NewLogScrubber()
	var fps []signer.SecretFingerprint
	for name, val := range canaries {
		fps = append(fps, signer.ComputeFingerprints("devinfo/"+name, []byte(val), 8, rkKey)...)
	}
	scrubber.RegisterFingerprints("job_sign_canary", rkKey, fps)
	var scrubbedLog bytes.Buffer
	sw := signer.NewScrubWriter(&scrubbedLog, scrubber, "job_sign_canary")
	// Write byte-by-byte / small awkward chunks to prove carry-over catches cross-chunk secrets!
	for i := 0; i < len(combinedRaw); i += 13 {
		end := min(i+13, len(combinedRaw))
		if _, err := sw.Write([]byte(combinedRaw[i:end])); err != nil {
			t.Fatalf("ScrubWriter.Write: %v", err)
		}
	}
	if err := sw.Flush(); err != nil {
		t.Fatalf("ScrubWriter.Flush: %v", err)
	}
	assertNoCanary("signer.ScrubWriter build log", scrubbedLog.String())

	// (d) Diagnostics crash reports: planted canaries in crash stack & error fields are scrubbed before storage;
	// member opt-out discards report, admin master switch off refuses with crash_reports_off, and
	// ListMyDiagnostics / DeleteMyDiagnostic isolate members strictly!
	seedCanaryUsers(t, st, clk.UnixMilli())
	hub := stream.New(stream.Config{Caps: limits.For(limits.Lean, limits.DiskNormal), Store: st})
	t.Cleanup(func() { _ = hub.Close() })

	reg, err := settings.New(st, settings.Options{AuditLog: alog, Publisher: hub, Now: clk.Now})
	if err != nil {
		t.Fatalf("settings.New: %v", err)
	}
	diagSvc, err := diagnostics.NewService(st, diagnostics.Options{
		Settings: reg,
		Roles:    streamRoleAdapter{st: st},
		AuditLog: alog,
		Filter:   filter,
		Now:      clk.Now,
		Logger:   logger,
	})
	if err != nil {
		t.Fatalf("diagnostics.NewService: %v", err)
	}

	ce, err := diagSvc.SubmitCrashReport(ctx, diagnostics.CrashReportInput{
		MemberID:    "mem_alice",
		DeviceID:    "dev_alice_mac",
		Platform:    "macos",
		AppVersion:  "1.0.0",
		Build:       "42",
		OSVersion:   "macOS 15.2",
		DeviceClass: "mac_arm64",
		Kind:        diagnostics.KindCrash,
		ErrorCode:   "EXC_BAD_ACCESS",
		Stack:       "frame0: " + combinedRaw + "\nframe1: main.run()",
		OccurredAt:  clk.UnixMilli(),
	})
	if err != nil {
		t.Fatalf("SubmitCrashReport: %v", err)
	}
	ceJSON, _ := json.Marshal(ce)
	assertNoCanary("SubmitCrashReport response", string(ceJSON))

	// Member's ListMyDiagnostics returns only own rows; another member cannot delete alice's diagnostic!
	myDiag, err := diagSvc.ListMyDiagnostics(ctx, "mem_alice", "", 20)
	if err != nil || len(myDiag.Reports) != 1 {
		t.Fatalf("ListMyDiagnostics(alice) = (%+v, %v), want 1 item", myDiag, err)
	}
	myDiagJSON, _ := json.Marshal(myDiag)
	assertNoCanary("ListMyDiagnostics RPC response", string(myDiagJSON))

	bobDiag, err := diagSvc.ListMyDiagnostics(ctx, "mem_bob", "", 20)
	if err != nil || len(bobDiag.Reports) != 0 {
		t.Fatalf("ListMyDiagnostics(bob) = (%+v, %v), want 0 items", bobDiag, err)
	}
	if err := diagSvc.DeleteMyDiagnostic(ctx, "mem_bob", ce.ID); err == nil {
		t.Fatalf("expected bob deleting alice's diagnostic to fail")
	}

	// Member opt-out (me.crash_reports=false) drops incoming crash report without storing a row.
	if _, err := diagSvc.SetMyCrashReporting(ctx, "mem_bob", false); err != nil {
		t.Fatalf("SetMyCrashReporting(false): %v", err)
	}
	if _, err := diagSvc.SubmitCrashReport(ctx, diagnostics.CrashReportInput{
		MemberID:    "mem_bob",
		DeviceID:    "dev_bob_mac",
		Platform:    "macos",
		AppVersion:  "1.0.0",
		Build:       "42",
		OSVersion:   "macOS 15.2",
		DeviceClass: "mac_arm64",
		Kind:        diagnostics.KindCrash,
		ErrorCode:   "OPTED_OUT_CRASH",
		Stack:       "should be discarded",
	}); err == nil {
		// Check that even if dropped cleanly without error, ZERO row was persisted for mem_bob!
		afterBob, _ := diagSvc.ListMyDiagnostics(ctx, "mem_bob", "", 20)
		if len(afterBob.Reports) != 0 {
			t.Fatalf("opted-out member crash report was persisted! items=%+v", afterBob.Reports)
		}
	}

	// Admin master switch off refuses crash report with canonical reason `crash_reports_off`.
	if _, err := diagSvc.SetDiagnosticsPolicy(ctx, diagnostics.SetPolicyInput{
		ActorID:             "mem_super",
		CrashReportsEnabled: false,
		RetentionDays:       90,
	}); err != nil {
		t.Fatalf("SetDiagnosticsPolicy(off): %v", err)
	}
	if _, err := diagSvc.SubmitCrashReport(ctx, diagnostics.CrashReportInput{
		MemberID:    "mem_alice",
		DeviceID:    "dev_alice_mac",
		Platform:    "macos",
		AppVersion:  "1.0.0",
		Build:       "42",
		OSVersion:   "macOS 15.2",
		DeviceClass: "mac_arm64",
		Kind:        diagnostics.KindCrash,
		ErrorCode:   "MASTER_OFF",
		Stack:       "must refuse",
	}); diagnostics.ReasonOf(err) != "crash_reports_off" {
		t.Fatalf("SubmitCrashReport while master off: err=%v reason=%q, want crash_reports_off",
			err, diagnostics.ReasonOf(err))
	}

	// (e) Audit events: append entries carrying secret-keyed fields and scrubbed details ->
	// audit.RedactDetails strips secret keys & values; audit.Verify passes 100%!
	if _, err := alog.Append(ctx, audit.Entry{
		Actor:  "mem_super",
		Action: "setting.changed",
		Target: "providers.anthropic",
		Details: map[string]any{
			"api_key":           canaries["anthropic_api_key"],
			"token":             canaries["github_pat"],
			"secret_access_key": canaries["aws_access_key"],
			"private_key":       fullPEM,
			"age_identity":      canaries["age_secret_key"],
			"note":              filter.FilterText(combinedRaw),
		},
	}); err != nil {
		t.Fatalf("audit.Append: %v", err)
	}
	vrep, err := audit.Verify(ctx, st)
	if err != nil || !vrep.OK || vrep.Checked == 0 {
		t.Fatalf("audit.Verify failed: ok=%v checked=%d err=%v", vrep.OK, vrep.Checked, err)
	}

	// (f) Wall & WS stream filtering: verify wall.Service.BuildSnapshotForDevice runs OutputFilter
	// and scrubs every secret canary before emitting any WallSnapshot WS frame!
	// Use a dedicated adversarial wall DB so the primary SQLite audit DB below remains 100% canary-free.
	advSt, advAudit := openChaosStore(t, limits.Lean)
	advNow := clk.UnixMilli()
	if err := advSt.Tx(ctx, func(w *store.Writer) error {
		if _, err := w.ExecContext(ctx, `INSERT INTO organization (id, name, kind, created_at) VALUES ('org_w1', 'Wall Org', 'company', ?)`, advNow); err != nil {
			return err
		}
		if _, err := w.ExecContext(ctx, `INSERT INTO project (id, org_id, name, stage, default_backend, created_at) VALUES ('prj_w1', 'org_w1', 'Wall Proj', 'active', 'hermes', ?)`, advNow); err != nil {
			return err
		}
		if _, err := w.ExecContext(ctx, `INSERT INTO member (id, feishu_open_id, name, language, status) VALUES ('mem_w1', 'ou_w1', 'Alice', 'en', 'active')`); err != nil {
			return err
		}
		if _, err := w.ExecContext(ctx, `
			INSERT INTO thread (id, project_id, visibility, creator_id, title, status, last_seq, created_at, updated_at)
			VALUES ('thr_adv_1', 'prj_w1', 'shared', 'mem_w1', ?, 'running', 1, ?, ?)`,
			"Build status: "+canaries["tailscale_host"], advNow, advNow); err != nil {
			return err
		}
		_, err := w.ExecContext(ctx, `
			INSERT INTO message (id, thread_id, seq, sender_id, client_msg_id, kind, mode, state, text, attachments, created_at)
			VALUES ('msg_adv_1', 'thr_adv_1', 1, 'mem_w1', 'cm_adv_1', 'prompt', 'queue', 'sent', ?, '[]', ?)`,
			combinedRaw, advNow)
		return err
	}); err != nil {
		t.Fatalf("seed adversarial wall db: %v", err)
	}
	advReg, err := settings.New(advSt, settings.Options{AuditLog: advAudit, Now: clk.Now})
	if err != nil {
		t.Fatalf("adv settings.New: %v", err)
	}
	advPol, err := policy.New(ctx, policy.Options{Store: advSt, Now: clk.Now})
	if err != nil {
		t.Fatalf("adv policy.New: %v", err)
	}
	wallSvc, err := wall.New(wall.Config{
		Caps:            limits.For(limits.Lean, limits.DiskNormal),
		Location:        time.UTC,
		DisableAutoHook: true,
	}, wall.Deps{
		Store:        advSt,
		Settings:     advReg,
		Stream:       hub,
		Policy:       advPol,
		AuditLog:     advAudit,
		OutputFilter: filter,
		Now:          clk.Now,
	})
	if err != nil {
		t.Fatalf("wall.New: %v", err)
	}
	t.Cleanup(func() { _ = wallSvc.Close() })

	snapDetail, err := wallSvc.BuildSnapshotForDevice(ctx, wall.WallDevice{
		ID:    "wall_canary_1",
		Name:  "Wall Canary",
		Scope: "all",
		Mode:  wall.ModeFull,
	})
	if err != nil {
		t.Fatalf("wall.BuildSnapshotForDevice: %v", err)
	}
	if len(snapDetail.Snapshot.GetThreads()) == 0 {
		t.Fatalf("expected adversarial shared thread in wall full snapshot (non-vacuous check)")
	}
	projRaw, err := proto.Marshal(&v1.ServerFrame{
		Frame: &v1.ServerFrame_Snapshot{
			Snapshot: &v1.Snapshot{
				Topic: "wall",
				Seq:   1,
				State: &v1.Snapshot_Wall{Wall: snapDetail.Snapshot},
			},
		},
	})
	if err != nil {
		t.Fatalf("marshal wall frame: %v", err)
	}
	assertNoCanary("Wall Snapshot WS frame", string(projRaw))

	// (g) EXHAUSTIVE SCAN: scan EVERY table/row/column in SQLite, ALL audit JSONL segment files,
	// and the ENTIRE slog JSON log buffer -> ZERO secret canary leaks!
	scanAllSQLiteTablesForCanaries(t, st, canaries)
	assertNoCanary("slog JSON log buffer", logBuf.String())

	if err := filepath.WalkDir(auditDir, func(path string, d fs.DirEntry, werr error) error {
		if werr != nil || d.IsDir() {
			return werr
		}
		raw, rerr := os.ReadFile(path)
		if rerr != nil {
			return rerr
		}
		assertNoCanary("audit JSONL "+filepath.Base(path), string(raw))
		return nil
	}); err != nil && !os.IsNotExist(err) {
		t.Fatalf("walk auditDir: %v", err)
	}
}

// ---------- 2. Exhaustive D2 Private-Thread Isolation Audit (WP-173) ----------

func TestWP173_ExhaustiveD2PrivateThreadIsolation(t *testing.T) {
	ctx := context.Background()
	clk := testkit.NewClock(time.Date(2026, 12, 14, 15, 0, 0, 0, time.UTC))
	rootDir := t.TempDir()

	const d2Canary = "D2_PRIVATE_SECRET_CANARY_999"
	const sharedMarker = "SHARED_PUBLIC_SPRINT_UPDATE_777"

	st, alog := openChaosStore(t, limits.Lean)
	nowMs := clk.UnixMilli()

	// Seed org, project, and ALL v6 roles: owner+super_admin, super_admin, admin, executive, bob (lead/dev), alice (creator).
	const (
		orgID  = "org_d2_01"
		projID = "prj_d2_01"
	)
	err := st.Tx(ctx, func(w *store.Writer) error {
		if _, err := w.ExecContext(ctx,
			`INSERT INTO organization (id, name, kind, created_at) VALUES (?, 'D2 Org', 'company', ?)`,
			orgID, nowMs); err != nil {
			return err
		}
		if _, err := w.ExecContext(ctx,
			`INSERT INTO project (id, org_id, name, stage, default_backend, created_at) VALUES (?, ?, 'D2 Project', 'active', 'hermes', ?)`,
			projID, orgID, nowMs); err != nil {
			return err
		}
		actors := []struct {
			id, name, role, scope string
		}{
			{"mem_owner", "Owner Account", "super_admin", "all"},
			{"mem_super", "Super Admin", "super_admin", "all"},
			{"mem_admin", "Hub Admin", "admin", "all"},
			{"mem_exec", "Executive Officer", "executive", "all"},
			{"mem_bob", "Bob Lead", "lead", "project:" + projID},
			{"mem_alice", "Alice Creator", "developer", "project:" + projID},
		}
		for _, a := range actors {
			if _, err := w.ExecContext(ctx,
				`INSERT INTO member (id, feishu_open_id, name, language, status) VALUES (?, ?, ?, 'en', 'active')`,
				a.id, "ou_"+a.id, a.name); err != nil {
				return err
			}
			if _, err := w.ExecContext(ctx,
				`INSERT INTO role_grant (member_id, role, scope, granted_by, at) VALUES (?, ?, ?, 'system', ?)`,
				a.id, a.role, a.scope, nowMs); err != nil {
				return err
			}
			if _, err := w.ExecContext(ctx,
				`INSERT INTO project_member (project_id, member_id) VALUES (?, ?)`,
				projID, a.id); err != nil {
				return err
			}
		}
		// Designate mem_owner as the hub owner in hub_setting via policy/identity convention.
		if _, err := w.ExecContext(ctx,
			`INSERT OR REPLACE INTO hub_setting (key, value_json, version, updated_by, updated_at) VALUES ('hub.owner_id', '"mem_owner"', 1, 'system', ?)`,
			nowMs); err != nil {
			return err
		}
		return nil
	})
	if err != nil {
		t.Fatalf("seed D2 workspace: %v", err)
	}

	pol, err := policy.New(ctx, policy.Options{Store: st, Now: clk.Now})
	if err != nil {
		t.Fatalf("policy.New: %v", err)
	}

	feishuMirror := &spyFeishuMirror{}
	relaySvc, err := relay.New(ctx, relay.Config{Profile: limits.Lean}, relay.Deps{
		Store:  st,
		Policy: pol,
		Audit:  alog,
		Feishu: feishuMirror,
		Now:    clk.Now,
	})
	if err != nil {
		t.Fatalf("relay.New: %v", err)
	}

	sessionCtx := func(memberID string) context.Context {
		return identity.WithSession(ctx, identity.Session{
			MemberID:   memberID,
			DeviceID:   "dev_" + memberID,
			ClientKind: identity.ClientKindMacOS,
		})
	}

	// Create Alice's PRIVATE thread containing D2_PRIVATE_SECRET_CANARY_999 (in both title and message)
	// AND a shared thread in the SAME project containing SHARED_PUBLIC_SPRINT_UPDATE_777.
	privResp, err := relaySvc.CreateThread(sessionCtx("mem_alice"), &v1.CreateThreadRequest{
		IdempotencyKey: "cr_priv_1",
		ProjectId:      proto.String(projID),
		Visibility:     v1.ThreadVisibility_THREAD_VISIBILITY_PRIVATE,
		Title:          "Private Scratch " + d2Canary,
	})
	if err != nil {
		t.Fatalf("CreateThread(private): %v", err)
	}
	privThreadID := privResp.GetThread().GetId()

	if _, err := relaySvc.SendMessage(sessionCtx("mem_alice"), &v1.SendMessageRequest{
		Thread:      privThreadID,
		ClientMsgId: "cm_priv_1",
		Text:        "Confidential private thought: " + d2Canary,
		Mode:        v1.MessageMode_MESSAGE_MODE_QUEUE,
	}); err != nil {
		t.Fatalf("SendMessage(private as alice): %v", err)
	}

	sharedResp, err := relaySvc.CreateThread(sessionCtx("mem_alice"), &v1.CreateThreadRequest{
		IdempotencyKey: "cr_shared_1",
		ProjectId:      proto.String(projID),
		Visibility:     v1.ThreadVisibility_THREAD_VISIBILITY_SHARED,
		Title:          "Shared Sprint Thread",
	})
	if err != nil {
		t.Fatalf("CreateThread(shared): %v", err)
	}
	sharedThreadID := sharedResp.GetThread().GetId()

	if _, err := relaySvc.SendMessage(sessionCtx("mem_alice"), &v1.SendMessageRequest{
		Thread:      sharedThreadID,
		ClientMsgId: "cm_shared_1",
		Text:        "Team visible update: " + sharedMarker,
		Mode:        v1.MessageMode_MESSAGE_MODE_QUEUE,
	}); err != nil {
		t.Fatalf("SendMessage(shared as alice): %v", err)
	}

	// Creator alice CAN read her own private thread!
	if got, err := relaySvc.GetThread(sessionCtx("mem_alice"), &v1.GetThreadRequest{ThreadId: privThreadID}); err != nil || got.GetThread().GetId() != privThreadID {
		t.Fatalf("creator alice GetThread(private) = (%+v, %v)", got, err)
	}

	nonCreators := []string{"mem_owner", "mem_super", "mem_admin", "mem_exec", "mem_bob"}

	// ---- Surface 1: relay (ThreadService RPCs) ----
	for _, actor := range nonCreators {
		actCtx := sessionCtx(actor)
		assertPrivateDenied := func(op string, opErr error) {
			t.Helper()
			if opErr == nil {
				t.Fatalf("D2 BREACH: %s succeeded on %s for private thread!", actor, op)
			}
			det, ok := api.ExtractErrorDetail(opErr)
			if !ok || det.GetReason() != api.ReasonPrivateThread {
				// Also accept relay's typed ErrPrivateThread unwrapped.
				if !strings.Contains(opErr.Error(), "private_thread") {
					t.Fatalf("%s %s err=%v det=%+v, want private_thread", actor, op, opErr, det)
				}
			}
		}

		_, err := relaySvc.GetThread(actCtx, &v1.GetThreadRequest{ThreadId: privThreadID})
		assertPrivateDenied("GetThread", err)

		_, err = relaySvc.SendMessage(actCtx, &v1.SendMessageRequest{
			Thread: privThreadID, ClientMsgId: "cm_intrude_" + actor, Text: "probe",
		})
		assertPrivateDenied("SendMessage", err)

		_, err = relaySvc.GetHistory(actCtx, &v1.GetHistoryRequest{Thread: privThreadID, Limit: 50})
		assertPrivateDenied("GetHistory", err)

		_, err = relaySvc.GetCatchUpCard(actCtx, &v1.GetCatchUpCardRequest{ThreadId: privThreadID})
		assertPrivateDenied("GetCatchUpCard", err)

		_, err = relaySvc.BranchThread(actCtx, &v1.BranchThreadRequest{
			IdempotencyKey: "br_" + actor, FromThread: privThreadID, Title: "copy",
		})
		assertPrivateDenied("BranchThread", err)

		_, err = relaySvc.RenameThread(actCtx, &v1.RenameThreadRequest{
			IdempotencyKey: "rn_" + actor, ThreadId: privThreadID, Title: "pwned",
		})
		assertPrivateDenied("RenameThread", err)

		// ListThreads MUST omit the private thread and NEVER contain D2_PRIVATE_SECRET_CANARY_999.
		listResp, lerr := relaySvc.ListThreads(actCtx, &v1.ListThreadsRequest{ProjectId: projID})
		if lerr != nil {
			t.Fatalf("%s ListThreads: %v", actor, lerr)
		}
		listRaw, _ := json.Marshal(listResp)
		if strings.Contains(string(listRaw), d2Canary) || strings.Contains(string(listRaw), privThreadID) {
			t.Fatalf("D2 BREACH: %s ListThreads leaked private thread or canary! resp=%s", actor, string(listRaw))
		}
	}

	// ---- Surface 2: stream.Hub (WebSocket topic thread:<id> + wall token) ----
	ver := chaosTokenVerifier{
		"tok_alice": {MemberID: "mem_alice", DeviceID: "dev_alice", ClientKind: identity.ClientKindMacOS},
		"tok_owner": {MemberID: "mem_owner", DeviceID: "dev_owner", ClientKind: identity.ClientKindMacOS},
		"tok_super": {MemberID: "mem_super", DeviceID: "dev_super", ClientKind: identity.ClientKindMacOS},
		"tok_admin": {MemberID: "mem_admin", DeviceID: "dev_admin", ClientKind: identity.ClientKindMacOS},
		"tok_exec":  {MemberID: "mem_exec", DeviceID: "dev_exec", ClientKind: identity.ClientKindMacOS},
		"tok_bob":   {MemberID: "mem_bob", DeviceID: "dev_bob", ClientKind: identity.ClientKindMacOS},
	}
	reg, err := settings.New(st, settings.Options{AuditLog: alog, Now: clk.Now})
	if err != nil {
		t.Fatalf("settings.New: %v", err)
	}
	authz := stream.NewRoleAuthorizer(st, streamRoleAdapter{st: st})

	hub := stream.New(stream.Config{
		BootID:         "boot_d2_stream",
		Caps:           limits.For(limits.Lean, limits.DiskNormal),
		Store:          st,
		Verifier:       ver,
		Authorizer:     authz,
		AllowAnyOrigin: true,
	})
	t.Cleanup(func() { _ = hub.Close() })

	wallSvc, err := wall.New(wall.Config{
		Caps:            limits.For(limits.Lean, limits.DiskNormal),
		Location:        time.UTC,
		DisableAutoHook: true,
	}, wall.Deps{
		Store:    st,
		Settings: reg,
		Stream:   hub,
		Policy:   pol,
		AuditLog: alog,
		Now:      clk.Now,
	})
	if err != nil {
		t.Fatalf("wall.New: %v", err)
	}
	t.Cleanup(func() { _ = wallSvc.Close() })

	// Verify RoleAuthorizer refuses thread:<privThreadID> for every non-creator + wall device.
	for _, actor := range nonCreators {
		dec, err := authz.CanSubscribe(ctx, stream.Subscriber{MemberID: actor, DeviceID: "dev_" + actor}, "thread:"+privThreadID)
		if err != nil {
			t.Fatalf("CanSubscribe(%s): %v", actor, err)
		}
		if dec.Allowed || dec.Reason != "private_thread" {
			t.Fatalf("D2 BREACH: stream CanSubscribe(%s, private) = %+v, want Allowed=false Reason=private_thread", actor, dec)
		}
	}
	// Wall token also refused on private thread topic!
	wallDec, err := authz.CanSubscribe(ctx, stream.Subscriber{IsWall: true, Wall: &v1.WallDevice{Id: "wall_1", Scope: "all"}}, "thread:"+privThreadID)
	if err != nil || wallDec.Allowed {
		t.Fatalf("D2 BREACH: wall subscribed to private thread: dec=%+v err=%v", wallDec, err)
	}
	// Creator alice IS allowed!
	aliceDec, err := authz.CanSubscribe(ctx, stream.Subscriber{MemberID: "mem_alice", DeviceID: "dev_alice"}, "thread:"+privThreadID)
	if err != nil || !aliceDec.Allowed {
		t.Fatalf("creator alice CanSubscribe(private) = (%+v, %v), want Allowed=true", aliceDec, err)
	}

	// Real WS end-to-end check: mem_owner connecting over WebSocket and subscribing to thread:<privThreadID> receives Error(private_thread)!
	wsSrv := httptest.NewServer(hub.Handler())
	t.Cleanup(wsSrv.Close)
	ownerWS := dialChaosWS(t, "ws"+strings.TrimPrefix(wsSrv.URL, "http"), "tok_owner", "dev_owner")
	chaosSubscribe(t, ownerWS, "thread:"+privThreadID)
	sf, err := readWSFrame(ownerWS, 3*time.Second)
	if err != nil {
		t.Fatalf("owner WS read: %v", err)
	}
	if ef := sf.GetError(); ef == nil || ef.GetReason() != "private_thread" {
		t.Fatalf("D2 BREACH: owner WS subscribe to private thread got %+v, want Error(private_thread)", sf)
	}

	// ---- Surface 3: reports (brief / daily / weekly / lead / catchup / evening handoff) ----
	ib := reports.NewInputBuilder(st, feishu.NewOutputFilter(nil), time.UTC)
	day := clk.Now().UTC().Format("2006-01-02")

	briefIn, _, err := ib.BuildMorningBriefInput(ctx, day, clk.Now(), 8000)
	if err != nil {
		t.Fatalf("BuildMorningBriefInput: %v", err)
	}
	if strings.Contains(string(briefIn.JSON), d2Canary) {
		t.Fatalf("D2 BREACH: MorningBriefInput leaked private canary: %s", string(briefIn.JSON))
	}

	for _, actor := range []string{"mem_owner", "mem_bob", "mem_alice"} {
		dailyIn, _, derr := ib.BuildDailyUpdateInput(ctx, actor, day, projID, true, 15, 8000)
		if derr != nil {
			t.Fatalf("BuildDailyUpdateInput(%s): %v", actor, derr)
		}
		if strings.Contains(string(dailyIn.JSON), d2Canary) {
			t.Fatalf("D2 BREACH: DailyUpdateInput(%s) leaked private canary!", actor)
		}
	}

	leadIn, _, err := ib.BuildDailyLeadReportInput(ctx, projID, "", day, 8000)
	if err != nil {
		t.Fatalf("BuildDailyLeadReportInput: %v", err)
	}
	if strings.Contains(string(leadIn.JSON), d2Canary) {
		t.Fatalf("D2 BREACH: DailyLeadReportInput leaked private canary!")
	}

	weeklyIn, err := ib.BuildWeeklyReportInput(ctx, projID, day, day, reports.WeeklyOpsSummary{}, 8000)
	if err != nil {
		t.Fatalf("BuildWeeklyReportInput: %v", err)
	}
	if strings.Contains(string(weeklyIn.JSON), d2Canary) {
		t.Fatalf("D2 BREACH: WeeklyReportInput leaked private canary!")
	}

	// Catch-up and Evening Handoff explicitly refuse private threads with ErrPrivateThread!
	if _, err := ib.BuildCatchUpInput(ctx, privThreadID, 4000, clk.Now()); !errors.Is(err, reports.ErrPrivateThread) {
		t.Fatalf("BuildCatchUpInput(private) err = %v, want reports.ErrPrivateThread", err)
	}
	if _, err := ib.BuildEveningHandoffInput(ctx, privThreadID, day, 4000); !errors.Is(err, reports.ErrPrivateThread) {
		t.Fatalf("BuildEveningHandoffInput(private) err = %v, want reports.ErrPrivateThread", err)
	}

	activeShared, err := ib.ListActiveSharedThreadsForDay(ctx, day)
	if err != nil {
		t.Fatalf("ListActiveSharedThreadsForDay: %v", err)
	}
	foundShared := false
	for _, cand := range activeShared {
		if cand.ThreadID == privThreadID || strings.Contains(cand.Title, d2Canary) {
			t.Fatalf("D2 BREACH: private thread listed in ListActiveSharedThreadsForDay: %+v", cand)
		}
		if cand.ThreadID == sharedThreadID {
			foundShared = true
		}
	}
	if !foundShared {
		t.Fatalf("expected shared thread %s in ListActiveSharedThreadsForDay (non-vacuous check)", sharedThreadID)
	}

	// ---- Surface 4: archive (stage release notes input + stage snapshot) ----
	blobStore, err := blob.Open(st, blob.Config{Root: filepath.Join(rootDir, "blobs")})
	if err != nil {
		t.Fatalf("blob.Open: %v", err)
	}
	locksMgr, err := locks.New(st, "boot_d2_arch", locks.Options{})
	if err != nil {
		t.Fatalf("locks.New: %v", err)
	}
	archSvc, err := archive.New(archive.Config{
		HubRoot:    rootDir,
		ArchiveDir: filepath.Join(rootDir, "archive"),
		Store:      st,
		Blobs:      blobStore,
		Locks:      locksMgr,
		Policy:     pol,
		Audit:      archive.NewAuditSink(alog),
		Now:        clk.Now,
	})
	if err != nil {
		t.Fatalf("archive.New: %v", err)
	}
	rnIn, _, err := archSvc.BuildReleaseNotesInput(ctx, projID, "active", "v1.0.0")
	if err != nil {
		t.Fatalf("archive.BuildReleaseNotesInput: %v", err)
	}
	rnJSON, _ := json.Marshal(rnIn)
	if strings.Contains(string(rnJSON), d2Canary) || strings.Contains(string(rnJSON), privThreadID) {
		t.Fatalf("D2 BREACH: archive ReleaseNotesInput leaked private canary: %s", string(rnJSON))
	}

	// ---- Surface 5: library (P12 prompt stats) ----
	libSvc, err := library.New(st, library.Config{}, library.Deps{
		Policy: library.NewPolicyAuthorizer(pol),
		Audit:  library.NewAuditLogSink(alog),
		Now:    clk.Now,
	})
	if err != nil {
		t.Fatalf("library.New: %v", err)
	}
	tmpl, err := libSvc.CreateTemplate(ctx, library.CreateTemplateInput{
		ActorID:   "mem_alice",
		ScopeKind: "project",
		ScopeID:   projID,
		Name:      "Sprint Summary Prompt",
		Body:      "Summarize progress for {{sprint}}",
		Kind:      "prompt",
	})
	if err != nil {
		t.Fatalf("library.CreateTemplate: %v", err)
	}
	if err := libSvc.RecordPromptOutcome(ctx, tmpl.ID, privThreadID, true, true); err != nil {
		t.Fatalf("RecordPromptOutcome(private): %v", err)
	}
	if err := libSvc.RecordPromptOutcome(ctx, tmpl.ID, sharedThreadID, true, true); err != nil {
		t.Fatalf("RecordPromptOutcome(shared): %v", err)
	}
	pStats, err := libSvc.GetPromptStats(ctx, "mem_owner", tmpl.ID)
	if err != nil {
		t.Fatalf("GetPromptStats: %v", err)
	}
	pStatsJSON, _ := json.Marshal(pStats)
	if strings.Contains(string(pStatsJSON), d2Canary) || strings.Contains(string(pStatsJSON), privThreadID) {
		t.Fatalf("D2 BREACH: library P12 stats leaked private thread/canary: %s", string(pStatsJSON))
	}

	// ---- Surface 6: wall (full, summary, ambient + preview) ----
	for _, mode := range []wall.WallMode{wall.ModeFull, wall.ModeSummary, wall.ModeAmbient} {
		snapDetail, err := wallSvc.BuildSnapshotForDevice(ctx, wall.WallDevice{
			ID:    "wall_d2_" + string(mode),
			Name:  "Wall " + string(mode),
			Scope: "project:" + projID,
			Mode:  mode,
		})
		if err != nil {
			t.Fatalf("wall BuildSnapshotForDevice(%s): %v", mode, err)
		}
		rawSnap, _ := json.Marshal(snapDetail.Snapshot)
		if strings.Contains(string(rawSnap), d2Canary) || strings.Contains(string(rawSnap), privThreadID) {
			t.Fatalf("D2 BREACH: wall mode %s snapshot leaked private thread/canary: %s", mode, string(rawSnap))
		}
		if mode == wall.ModeFull && !strings.Contains(string(rawSnap), sharedMarker) {
			t.Fatalf("expected wall full mode to include shared thread update (non-vacuous check); got %s", string(rawSnap))
		}
		if mode == wall.ModeSummary && strings.Contains(string(rawSnap), sharedMarker) {
			t.Fatalf("wall summary mode must NOT include thread message text: %s", string(rawSnap))
		}

		prev, err := wallSvc.GetWallPreview(ctx, "mem_owner", wall.PreviewInput{})
		if err != nil {
			t.Fatalf("wall GetWallPreview(%s): %v", mode, err)
		}
		rawPrev, _ := json.Marshal(prev)
		if strings.Contains(string(rawPrev), d2Canary) || strings.Contains(string(rawPrev), privThreadID) {
			t.Fatalf("D2 BREACH: wall preview %s leaked private thread/canary: %s", mode, string(rawPrev))
		}
	}

	// ---- Surface 7: Feishu card renderer & mirror (private threads refused with feishu.ErrPrivateThread) ----
	if _, err := feishu.RenderThreadStatusCard(feishu.LocaleEN, feishu.DeepLinkConfig{H5BaseURL: "https://guild.example"}, feishu.ThreadStatusCardData{
		ThreadID:  privThreadID,
		Title:     "Private Scratch " + d2Canary,
		IsPrivate: true,
	}); !errors.Is(err, feishu.ErrPrivateThread) {
		t.Fatalf("D2 BREACH: feishu.RenderThreadStatusCard(IsPrivate=true) = %v, want feishu.ErrPrivateThread", err)
	}
	sharedCard, err := feishu.RenderThreadStatusCard(feishu.LocaleEN, feishu.DeepLinkConfig{H5BaseURL: "https://guild.example"}, feishu.ThreadStatusCardData{
		ThreadID:  sharedThreadID,
		Title:     "Shared Sprint Thread",
		IsPrivate: false,
	})
	if err != nil {
		t.Fatalf("feishu.RenderThreadStatusCard(shared): %v", err)
	}
	sharedCardRaw, _ := json.Marshal(sharedCard)
	if strings.Contains(string(sharedCardRaw), d2Canary) {
		t.Fatalf("D2 BREACH: shared Feishu card contained private canary!")
	}
	if len(feishuMirror.threadIDs()) == 0 {
		t.Fatalf("expected non-empty Feishu mirror notifications for shared thread")
	}
}

// ---------- 3. WP-173 Step 5 & §18.5: Owner/SuperAdmin Immutability & Privacy Notice Versioning ----------

func TestWP173_SuperAdminOwnerImmutabilityAndPrivacyNoticeVersioning(t *testing.T) {
	ctx := context.Background()
	clk := testkit.NewClock(time.Date(2026, 12, 14, 16, 0, 0, 0, time.UTC))
	st, alog := openChaosStore(t, limits.Lean)
	seedCanaryUsers(t, st, clk.UnixMilli())

	pol, err := policy.New(ctx, policy.Options{Store: st, Now: clk.Now})
	if err != nil {
		t.Fatalf("policy.New: %v", err)
	}

	// 1. Owner / super_admin CANNOT approve their own two-person action (Master Plan Part 8.3, AGENTS.md §3).
	tpMgr, err := twoperson.New(st, pol, twoperson.Options{
		Audit: twopersonAuditAdapter{log: alog},
		Now:   clk.Now,
	})
	if err != nil {
		t.Fatalf("twoperson.New: %v", err)
	}
	req, err := tpMgr.Request(ctx, twoperson.RequestInput{
		Action:      policy.TwoPersonGrantSuperAdmin,
		Target:      "mem_alice",
		Summary:     "Promote alice to super_admin",
		Reason:      "test self-approval guard",
		InitiatorID: "mem_super",
		ClientKind:  identity.ClientKindMacOS,
	})
	if err != nil {
		t.Fatalf("twoperson.Request: %v", err)
	}
	if _, err := tpMgr.Confirm(ctx, twoperson.ConfirmInput{
		RequestID:  req.ID,
		ActorID:    "mem_super",
		ClientKind: identity.ClientKindMacOS,
	}); err == nil {
		t.Fatalf("SECURITY BREACH: super_admin was allowed to approve their own two-person action!")
	}

	// 2. Compiled policy hard rule: nobody (owner/super_admin included) may disable or delete audit rows,
	// AND any direct SQL tampering/deletion breaks the SHA-256 hash chain detected by audit.Verify!
	for _, action := range []string{"audit.disable", "audit.delete"} {
		for _, actor := range []string{"mem_super", "mem_admin2"} {
			dec := pol.Evaluate(ctx, policy.Request{
				ActorIDs: []string{actor},
				Action:   action,
			})
			if dec.Effect != policy.EffectDeny || dec.Rule != "hard:audit_immutable" {
				t.Fatalf("SECURITY BREACH: %s %s = %+v, want EffectDeny Rule=hard:audit_immutable", actor, action, dec)
			}
		}
	}

	// Verify SHA-256 hash chain detects tampering on a scratch database immediately.
	tamperSt, tamperLog := openChaosStore(t, limits.Lean)
	if _, err := tamperLog.Append(ctx, audit.Entry{Actor: "mem_super", Action: "test.row1", Target: "audit"}); err != nil {
		t.Fatalf("tamperLog.Append(1): %v", err)
	}
	if _, err := tamperLog.Append(ctx, audit.Entry{Actor: "mem_super", Action: "test.row2", Target: "audit"}); err != nil {
		t.Fatalf("tamperLog.Append(2): %v", err)
	}
	if repOK, err := audit.Verify(ctx, tamperSt); err != nil || !repOK.OK {
		t.Fatalf("clean tamperSt audit.Verify = (%+v, %v), want OK", repOK, err)
	}
	if err := tamperSt.Tx(ctx, func(w *store.Writer) error {
		_, err := w.ExecContext(ctx, `UPDATE audit SET action = 'tampered' WHERE seq = 1`)
		return err
	}); err != nil {
		t.Fatalf("inject tamper: %v", err)
	}
	if repBad, err := audit.Verify(ctx, tamperSt); err == nil && repBad.OK {
		t.Fatalf("SECURITY BREACH: audit.Verify failed to detect tampered audit row!")
	}

	// 3. Privacy notice versioning (§18.5 step 1): acking v1 NEVER satisfies v2!
	reg, err := settings.New(st, settings.Options{AuditLog: alog, Now: clk.Now})
	if err != nil {
		t.Fatalf("settings.New: %v", err)
	}
	privSvc, err := privacy.New(st, privacy.Options{
		Settings: reg,
		Roles:    streamRoleAdapter{st: st},
		Audit:    privacy.NewAuditLogAdapter(alog),
		Now:      clk.Now,
	})
	if err != nil {
		t.Fatalf("privacy.New: %v", err)
	}
	if _, _, err := privSvc.EnsureDefaultNotice(ctx, "mem_super"); err != nil {
		t.Fatalf("EnsureDefaultNotice: %v", err)
	}
	if needs, err := privSvc.NeedsPrivacyAck(ctx, "mem_alice"); err != nil || !needs {
		t.Fatalf("new member alice NeedsPrivacyAck = (%v, %v), want true", needs, err)
	}
	if _, err := privSvc.AckPrivacyNotice(ctx, privacy.AckInput{
		MemberID: "mem_alice",
		Version:  1,
		Client:   "macos 1.0.0",
		DeviceID: "dev_alice_mac",
	}); err != nil {
		t.Fatalf("AckPrivacyNotice(v1): %v", err)
	}
	if needs, err := privSvc.NeedsPrivacyAck(ctx, "mem_alice"); err != nil || needs {
		t.Fatalf("after v1 ack NeedsPrivacyAck = (%v, %v), want false", needs, err)
	}

	// Publish version 2 -> v1 ack MUST NOT satisfy v2!
	v2TextEN := strings.Repeat("Updated Guild Hall privacy notice version 2 describing active time, prompt retention {days} days, and crash reports. ", 3)
	v2TextZH := strings.Repeat("更新后的百工坊隐私声明第 2 版：说明活跃时间、提示词保留 {days} 天和崩溃报告采集范围及不记录的内容。", 5)
	if _, err := privSvc.PublishPrivacyNotice(ctx, privacy.PublishInput{
		ActorID: "mem_super",
		TextEN:  v2TextEN,
		TextZH:  v2TextZH,
	}); err != nil {
		t.Fatalf("PublishPrivacyNotice(v2): %v", err)
	}
	if needs, err := privSvc.NeedsPrivacyAck(ctx, "mem_alice"); err != nil || !needs {
		t.Fatalf("v1 ack erroneously satisfied v2! NeedsPrivacyAck = (%v, %v), want true", needs, err)
	}

	// Full audit chain integrity still 100% intact.
	vrep, err := audit.Verify(ctx, st)
	if err != nil || !vrep.OK {
		t.Fatalf("audit.Verify: ok=%v err=%v", vrep.OK, err)
	}
}

// ---------- WP-173 Supporting Helpers ----------

func seedCanaryUsers(t *testing.T, st *store.Store, nowMs int64) {
	t.Helper()
	ctx := context.Background()
	err := st.Tx(ctx, func(w *store.Writer) error {
		for _, m := range []struct{ id, name, role string }{
			{"mem_super", "Super Admin", "super_admin"},
			{"mem_admin2", "Second Admin", "super_admin"},
			{"mem_alice", "Alice", "developer"},
			{"mem_bob", "Bob", "developer"},
		} {
			if _, err := w.ExecContext(ctx,
				`INSERT INTO member (id, feishu_open_id, name, language, status) VALUES (?, ?, ?, 'en', 'active')`,
				m.id, "ou_"+m.id, m.name); err != nil {
				return err
			}
			if _, err := w.ExecContext(ctx,
				`INSERT INTO role_grant (member_id, role, scope, granted_by, at) VALUES (?, ?, 'all', 'system', ?)`,
				m.id, m.role, nowMs); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		t.Fatalf("seedCanaryUsers: %v", err)
	}
}

func scanAllSQLiteTablesForCanaries(t *testing.T, st *store.Store, canaries map[string]string) {
	t.Helper()
	ctx := context.Background()
	err := st.Read(ctx, func(r *store.Reader) error {
		tRows, err := r.QueryContext(ctx, `SELECT name FROM sqlite_master WHERE type='table' AND name NOT LIKE 'sqlite_%'`)
		if err != nil {
			return err
		}
		var tables []string
		for tRows.Next() {
			var name string
			if err := tRows.Scan(&name); err != nil {
				_ = tRows.Close()
				return err
			}
			tables = append(tables, name)
		}
		_ = tRows.Close()

		for _, tbl := range tables {
			rows, err := r.QueryContext(ctx, fmt.Sprintf(`SELECT * FROM "%s"`, tbl))
			if err != nil {
				return fmt.Errorf("scan table %s: %w", tbl, err)
			}
			cols, err := rows.Columns()
			if err != nil {
				_ = rows.Close()
				return err
			}
			vals := make([]any, len(cols))
			ptrs := make([]any, len(cols))
			for i := range vals {
				ptrs[i] = &vals[i]
			}
			for rows.Next() {
				if err := rows.Scan(ptrs...); err != nil {
					_ = rows.Close()
					return err
				}
				for i, v := range vals {
					var text string
					switch x := v.(type) {
					case []byte:
						text = string(x)
					case string:
						text = x
					case sql.RawBytes:
						text = string(x)
					default:
						continue
					}
					for cname, cval := range canaries {
						if strings.Contains(text, cval) {
							_ = rows.Close()
							return fmt.Errorf("SECRET CANARY LEAK (%s) in SQLite table %s.%s", cname, tbl, cols[i])
						}
					}
				}
			}
			_ = rows.Close()
		}
		return nil
	})
	if err != nil {
		t.Fatalf("SQLite canary scan failed: %v", err)
	}
}

type spyFeishuMirror struct {
	mu      sync.Mutex
	threads []string
}

func (s *spyFeishuMirror) NotifyThreadUpdated(_ context.Context, threadID, _ string, _ int64) {
	s.mu.Lock()
	s.threads = append(s.threads, threadID)
	s.mu.Unlock()
}

func (s *spyFeishuMirror) threadIDs() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.threads...)
}

type streamRoleAdapter struct {
	st *store.Store
}

func (a streamRoleAdapter) RolesOf(ctx context.Context, memberID string) ([]identity.RoleGrant, error) {
	var out []identity.RoleGrant
	err := a.st.Read(ctx, func(r *store.Reader) error {
		rows, err := r.QueryContext(ctx, `SELECT member_id, role, scope FROM role_grant WHERE member_id = ?`, memberID)
		if err != nil {
			return err
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			var g identity.RoleGrant
			var roleStr string
			if err := rows.Scan(&g.MemberID, &roleStr, &g.Scope); err != nil {
				return err
			}
			g.Role = identity.Role(roleStr)
			out = append(out, g)
		}
		return rows.Err()
	})
	return out, err
}

type twopersonAuditAdapter struct {
	log *audit.Log
}

func (a twopersonAuditAdapter) Record(ctx context.Context, ev twoperson.AuditEvent) error {
	_, err := a.log.Append(ctx, audit.Entry{
		Actor:   ev.Actor,
		Action:  ev.Action,
		Target:  ev.Target,
		Details: ev.Detail,
	})
	return err
}

func truncateSnippet(s string, max int) string {
	if len(s) <= max {
		return s
	}
	return s[:max] + "..."
}
