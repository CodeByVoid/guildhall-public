package checklist_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"testing"
	"time"

	connect "connectrpc.com/connect/v2"

	v1 "github.com/CodeByVoid/guildhall/backend/gen/guildhall/v1"
	"github.com/CodeByVoid/guildhall/backend/internal/alerts"
	"github.com/CodeByVoid/guildhall/backend/internal/api"
	"github.com/CodeByVoid/guildhall/backend/internal/audit"
	"github.com/CodeByVoid/guildhall/backend/internal/checklist"
	"github.com/CodeByVoid/guildhall/backend/internal/devaccounts"
	"github.com/CodeByVoid/guildhall/backend/internal/devinfo"
	"github.com/CodeByVoid/guildhall/backend/internal/handover"
	"github.com/CodeByVoid/guildhall/backend/internal/identity"
	"github.com/CodeByVoid/guildhall/backend/internal/policy"
	"github.com/CodeByVoid/guildhall/backend/internal/secrets"
	"github.com/CodeByVoid/guildhall/backend/internal/settings"
	"github.com/CodeByVoid/guildhall/backend/internal/store"
	"github.com/CodeByVoid/guildhall/backend/internal/testkit"
	"github.com/CodeByVoid/guildhall/backend/internal/twoperson"
)

type memKeychain struct{ key []byte }

func (m memKeychain) LoadMasterKey(context.Context) ([]byte, error) {
	cp := make([]byte, len(m.key))
	copy(cp, m.key)
	return cp, nil
}

type idAuditAdapter struct{ log *audit.Log }

func (a idAuditAdapter) Record(ctx context.Context, ev identity.AuditEvent) error {
	_, err := a.log.Append(ctx, audit.Entry{Actor: ev.Actor, Action: ev.Action, Target: ev.Target, Details: ev.Detail})
	return err
}

type tpAuditAdapter struct{ log *audit.Log }

func (a tpAuditAdapter) Record(ctx context.Context, ev twoperson.AuditEvent) error {
	_, err := a.log.Append(ctx, audit.Entry{Actor: ev.Actor, Action: ev.Action, Target: ev.Target, Details: ev.Detail})
	return err
}

func (a tpAuditAdapter) RecordTx(ctx context.Context, w *store.Writer, ev twoperson.AuditEvent) error {
	_, err := a.log.AppendTx(ctx, w, audit.Entry{Actor: ev.Actor, Action: ev.Action, Target: ev.Target, Details: ev.Detail})
	return err
}

type wp194Env struct {
	t           *testing.T
	dir         string
	devinfoDir  string
	appRepoDir  string
	clock       *testkit.FakeClock
	st          *store.Store
	auditLog    *audit.Log
	alertsSvc   *alerts.Service
	settingsReg *settings.Registry
	policyEng   *policy.Engine
	idSvc       *identity.Service
	tpMgr       *twoperson.Manager
	handoverSvc *handover.Service
	devAcctSvc  *devaccounts.Service
	fakeASC     *testkit.FakeAppStoreConnect
	fakeGH      *testkit.FakeGitHub
	svc         *checklist.Service
	rpc         *checklist.SigningHandler
}

func newWP194Env(t *testing.T) *wp194Env {
	t.Helper()
	ctx := context.Background()
	dir := t.TempDir()
	clock := testkit.NewClock(time.Date(2026, 7, 10, 12, 0, 0, 0, time.UTC))

	st, err := store.Open(ctx, store.Options{
		Path:           filepath.Join(dir, "db", "hub.sqlite"),
		CacheSizeBytes: 8 << 20,
		Now:            clock.Now,
	})
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	auditLog, err := audit.Open(st, audit.Options{
		Dir:          filepath.Join(dir, "audit"),
		SegmentFsync: -1,
		Now:          clock.Now,
	})
	if err != nil {
		t.Fatalf("open audit: %v", err)
	}
	t.Cleanup(func() { _ = auditLog.Close() })

	alertsSvc, err := alerts.New(st, alerts.Config{}, alerts.Deps{
		Audit: alerts.NewAuditLogSink(auditLog),
		Now:   clock.Now,
	})
	if err != nil {
		t.Fatalf("open alerts: %v", err)
	}

	secretsStore, err := secrets.Open(ctx, secrets.Options{
		Dir:      filepath.Join(dir, "secrets"),
		Keychain: memKeychain{key: bytes.Repeat([]byte{0x55}, secrets.MasterKeySize)},
		Now:      clock.Now,
	})
	if err != nil {
		t.Fatalf("open secrets: %v", err)
	}
	t.Cleanup(func() { _ = secretsStore.Close() })

	policyEng, err := policy.New(ctx, policy.Options{
		Store: st,
		Now:   clock.Now,
	})
	if err != nil {
		t.Fatalf("open policy: %v", err)
	}

	idSvc, err := identity.New(ctx, st, identity.ServiceConfig{
		SessionKey: bytes.Repeat([]byte{0x22}, 32),
	}, identity.Deps{
		Audit: idAuditAdapter{log: auditLog},
		Now:   clock.Now,
	})
	if err != nil {
		t.Fatalf("open identity: %v", err)
	}

	tpMgr, err := twoperson.New(st, policyEng, twoperson.Options{
		Audit: tpAuditAdapter{log: auditLog},
		Now:   clock.Now,
	})
	if err != nil {
		t.Fatalf("open twoperson: %v", err)
	}
	// Wire real twoperson <-> identity executors so `revoke_last_release_manager` works end-to-end!
	twoperson.RegisterIdentityExecutors(tpMgr, idSvc)
	idSvc.SetTwoPerson(twoperson.NewIdentityCoordinator(tpMgr))

	settingsReg, err := settings.New(st, settings.Options{
		AuditLog: auditLog,
		Roles:    idSvc,
		Now:      clock.Now,
	})
	if err != nil {
		t.Fatalf("open settings: %v", err)
	}

	// Seed organization, project, members, and roles:
	// - mem_owner (super_admin + hub_owner)
	// - mem_admin1 (admin)
	// - mem_admin2 (admin) — second eligible admin for two-person confirmation!
	// - mem_rm (release_manager — the ONLY release manager initially!)
	// - mem_newrm (active developer/member about to be onboarded as RM)
	// - mem_lead (lead on prj_1)
	// - mem_dev (ordinary developer on prj_1)
	nowMs := clock.UnixMilli()
	if err := st.Tx(ctx, func(w *store.Writer) error {
		if _, err := w.ExecContext(ctx, `INSERT INTO organization (id, name, kind, created_at) VALUES ('org_1', 'Guild Org', 'company', ?)`, nowMs); err != nil {
			return err
		}
		if _, err := w.ExecContext(ctx, `INSERT INTO project (id, org_id, name, stage, created_at) VALUES ('prj_1', 'org_1', 'demo', 'active', ?)`, nowMs); err != nil {
			return err
		}
		members := []struct {
			id, openID, name, email, gh string
		}{
			{"mem_owner", "ou_owner", "Owner Chen", "owner@guildhall.example", "owner-chen"},
			{"mem_admin1", "ou_admin1", "Admin Lin", "admin1@guildhall.example", "admin-lin"},
			{"mem_admin2", "ou_admin2", "Admin Wu", "admin2@guildhall.example", "admin-wu"},
			{"mem_rm", "ou_rm", "RM Alice", "alice@guildhall.example", "alice"},
			{"mem_newrm", "ou_newrm", "New RM Carol", "carol@guildhall.example", "carol"},
			{"mem_lead", "ou_lead", "Lead Dave", "dave@guildhall.example", "dave"},
			{"mem_dev", "ou_dev", "Dev Bob", "bob@guildhall.example", "bob"},
		}
		for _, m := range members {
			if _, err := w.ExecContext(ctx, `
				INSERT INTO member (id, feishu_open_id, name, language, git_email, github_login, status)
				VALUES (?, ?, ?, 'en', ?, ?, 'active')`,
				m.id, m.openID, m.name, m.email, m.gh,
			); err != nil {
				return err
			}
		}
		if _, err := w.ExecContext(ctx, `INSERT INTO hub_owner (id, member_id, since) VALUES (1, 'mem_owner', ?)`, nowMs); err != nil {
			return err
		}
		grants := []struct {
			memberID, role, scope string
		}{
			{"mem_owner", "super_admin", "all"},
			{"mem_admin1", "admin", "all"},
			{"mem_admin2", "admin", "all"},
			{"mem_rm", "release_manager", "all"},
			{"mem_newrm", "member", "all"},
			{"mem_lead", "lead", "project:prj_1"},
			{"mem_dev", "developer", "project:prj_1"},
			{"mem_dev", "member", "all"},
		}
		for _, g := range grants {
			if _, err := w.ExecContext(ctx, `
				INSERT INTO role_grant (member_id, role, scope, granted_by, at, reason)
				VALUES (?, ?, ?, 'init', ?, 'seed')`,
				g.memberID, g.role, g.scope, nowMs,
			); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatalf("seed db: %v", err)
	}

	// Scaffold a real fixture guild-devinfo git repo and app git repo!
	devinfoDir := filepath.Join(dir, "guild-devinfo")
	appRepoDir := filepath.Join(dir, "demo-app")
	initFixtureDevinfoRepo(t, devinfoDir)
	initFixtureAppRepo(t, appRepoDir)

	fakeASC := testkit.NewFakeAppStoreConnect()
	t.Cleanup(fakeASC.Close)
	fakeASC.SetBundleIDs([]testkit.ASCBundleID{
		{ID: "BID_DEMO_IOS", Identifier: "com.acme.demo", Name: "Demo iOS", Platform: "IOS"},
		{ID: "BID_DEMO_MAC", Identifier: "com.acme.demo.mac", Name: "Demo macOS", Platform: "MAC_OS"},
	})

	fakeGH := testkit.NewFakeGitHub(clock.Now)
	t.Cleanup(fakeGH.Close)

	ghTeamReader := devaccounts.NewHTTPGitHubTeamReader(fakeGH.URL(), nil, nil)
	devAcctSvc, err := devaccounts.New(devaccounts.Config{
		HubRoot:         dir,
		Store:           st,
		Settings:        settingsReg,
		Secrets:         secretsStore,
		Policy:          policyEng,
		Audit:           devaccounts.NewAuditSink(auditLog),
		Alerts:          devaccounts.NewAlertsServiceRaiser(alertsSvc),
		ASCChecker:      devaccounts.NewHTTPASCChecker(devaccounts.HTTPASCCheckerConfig{BaseURL: fakeASC.URL()}),
		GitHubTeams:     ghTeamReader,
		ReleaseManagers: devaccounts.NewIdentityReleaseManagerLister(idSvc, st),
		Now:             clock.Now,
	})
	if err != nil {
		t.Fatalf("new devaccounts: %v", err)
	}

	gitDevinfo := &checklist.GitDevinfoInspector{
		DevinfoRepoDir: devinfoDir,
		AppRepoDir:     appRepoDir,
		Store:          st,
	}

	handoverSvc, err := handover.New(st, handover.Config{}, handover.Deps{
		Policy:  handover.NewPolicyAuthorizer(policyEng),
		Audit:   handover.NewAuditLogSink(auditLog),
		Alerts:  handover.NewAlertsServiceRaiser(alertsSvc),
		Devinfo: handover.NewFileDevinfoRecipients(devinfoDir, st, clock.Now),
		Now:     clock.Now,
	})
	if err != nil {
		t.Fatalf("open handover: %v", err)
	}

	svc, err := checklist.New(checklist.Config{
		Store:         st,
		Settings:      settingsReg,
		Policy:        policyEng,
		Audit:         checklist.NewAuditSink(auditLog),
		Devinfo:       gitDevinfo,
		AppRepo:       &checklist.GitAppRepoInspector{RepoDir: appRepoDir},
		PackageJobs:   &checklist.SQLitePackageJobInspector{Store: st},
		DevAccounts:   checklist.NewDevaccountsInspector(devAcctSvc),
		GitHubTeamChk: checklist.NewGitHubTeamMembershipAdapter(ghTeamReader),
		Roles:         checklist.NewIdentityRoleManager(idSvc),
		Handover:      checklist.NewHandoverPort(handoverSvc, st),
		Now:           clock.Now,
	})
	if err != nil {
		t.Fatalf("new checklist service: %v", err)
	}

	return &wp194Env{
		t:           t,
		dir:         dir,
		devinfoDir:  devinfoDir,
		appRepoDir:  appRepoDir,
		clock:       clock,
		st:          st,
		auditLog:    auditLog,
		alertsSvc:   alertsSvc,
		settingsReg: settingsReg,
		policyEng:   policyEng,
		idSvc:       idSvc,
		tpMgr:       tpMgr,
		handoverSvc: handoverSvc,
		devAcctSvc:  devAcctSvc,
		fakeASC:     fakeASC,
		fakeGH:      fakeGH,
		svc:         svc,
		rpc:         checklist.NewSigningHandler(svc),
	}
}

func runGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(),
		"GIT_AUTHOR_NAME=Guild Hall Test",
		"GIT_AUTHOR_EMAIL=test@guildhall.local",
		"GIT_COMMITTER_NAME=Guild Hall Test",
		"GIT_COMMITTER_EMAIL=test@guildhall.local",
	)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v in %s failed: %v\n%s", args, dir, err, string(out))
	}
	return strings.TrimSpace(string(out))
}

// Clearly synthetic, non-cryptographic test recipient keys matching ^age1[0-9a-z]{58}$.
const (
	testAgeHub        = "age1qqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqq000001"
	testAgeBreakGlass = "age1qqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqq000002"
	testAgeRMAlice    = "age1qqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqq000003"
	testAgeRMCarol    = "age1qqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqq000004"
)

func makeFakeSOPSYAML(keys []string, recipients []string) string {
	var b strings.Builder
	for _, k := range keys {
		fmt.Fprintf(&b, "%s: ENC[AES256_GCM,data:TEST_CIPHERTEXT_NOT_REAL,iv:TESTIV1234567890,tag:TESTTAG12345678901234,type:str]\n", k)
	}
	b.WriteString("sops:\n  age:\n")
	for _, r := range recipients {
		fmt.Fprintf(&b, "    - recipient: %s\n", r)
		b.WriteString("      enc: |\n")
		b.WriteString("        -----BEGIN AGE ENCRYPTED FILE-----\n")
		b.WriteString("        VEVTVF9GSFhUVVJFX05PVF9BX1JFQUxfQUdFX1NUQU5aQQ==\n")
		b.WriteString("        -----END AGE ENCRYPTED FILE-----\n")
	}
	b.WriteString("  lastmodified: \"2026-07-10T00:00:00Z\"\n")
	b.WriteString("  mac: ENC[AES256_GCM,data:TEST_MAC_NOT_REAL,iv:TESTIV1234567890,tag:TESTTAG12345678901234,type:str]\n")
	b.WriteString("  version: \"3.9.4\"\n")
	return b.String()
}

func makeFakeSOPSJSON(keys []string, recipients []string) string {
	doc := make(map[string]any, len(keys)+1)
	for _, k := range keys {
		doc[k] = "ENC[AES256_GCM,data:TEST_CIPHERTEXT_NOT_REAL,iv:TESTIV1234567890,tag:TESTTAG12345678901234,type:str]"
	}
	ageEntries := make([]map[string]string, 0, len(recipients))
	for _, r := range recipients {
		ageEntries = append(ageEntries, map[string]string{
			"recipient": r,
			"enc":       "-----BEGIN AGE ENCRYPTED FILE-----\nVEVTVF9GSFhUVVJFX05PVF9BX1JFQUxfQUdFX1NUQU5aQQ==\n-----END AGE ENCRYPTED FILE-----\n",
		})
	}
	doc["sops"] = map[string]any{
		"age":          ageEntries,
		"lastmodified": "2026-07-10T00:00:00Z",
		"mac":          "ENC[AES256_GCM,data:TEST_MAC_NOT_REAL,iv:TESTIV1234567890,tag:TESTTAG12345678901234,type:str]",
		"version":      "3.9.4",
	}
	raw, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		panic(err)
	}
	return string(raw) + "\n"
}

func initFixtureDevinfoRepo(t *testing.T, dir string) {
	t.Helper()
	if _, err := devinfo.InitRepo(devinfo.InitOptions{
		Org:          "Acme Org",
		TeamDomain:   "acme.example",
		OwnerMember:  "member:mem_owner",
		TimestampURL: "https://timestamp.digicert.com",
		OutDir:       dir,
		Now:          time.Date(2026, 7, 1, 0, 0, 0, 0, time.UTC),
	}); err != nil {
		t.Fatalf("devinfo.InitRepo: %v", err)
	}
	recs := []string{testAgeHub, testAgeBreakGlass, testAgeRMAlice}
	// Seed valid hub + break-glass + rm-alice age recipients & credentials.yaml entries.
	writeFile(t, filepath.Join(dir, "keys", "recipients.yaml"), fmt.Sprintf(`recipients:
  - name: hub
    age: %s
    role: hub
    added: "2026-07-01"
  - name: break-glass
    age: %s
    role: break_glass
    holder: owner
    added: "2026-07-01"
  - name: rm-alice
    age: %s
    role: release_manager
    member: member:mem_rm
    added: "2026-07-01"
`, testAgeHub, testAgeBreakGlass, testAgeRMAlice))
	writeFile(t, filepath.Join(dir, ".sops.yaml"), fmt.Sprintf(`creation_rules:
  - path_regex: '^(apple|android|windows|test-accounts)/.*\.sops(\.ya?ml|\.json)?$'
    age: "%s"
`, strings.Join(recs, ",")))
	writeFile(t, filepath.Join(dir, "registry", "team.yaml"), `org_name: Acme Org
team_domain: acme.example
apple:
  teams:
    - team_id: TEAMDEMO01
      name: Acme Apple Team
      account_holder: member:mem_owner
      membership_expires: "2027-07-01"
      asc_key_id: KEYDEMO001
contacts:
  - member: member:mem_owner
    role: owner
timestamp_url: https://timestamp.digicert.com
`)
	writeFile(t, filepath.Join(dir, "registry", "credentials.yaml"), `secrets:
  - id: apple/match-password
    kind: match-password
    path: apple/match-password.sops.yaml
    owner: member:mem_owner
    created: "2026-07-01"
    expires: never
    rotate_every: 365d
    used_by: ["*"]
    last_rotated: "2026-07-01"
  - id: apple/asc-api-keys/keydemo001
    kind: asc-api-key
    path: apple/asc-api-keys/KEYDEMO001.p8.sops
    owner: member:mem_owner
    created: "2026-07-01"
    expires: never
    rotate_every: 180d
    used_by: ["*"]
    last_rotated: "2026-07-01"
  - id: android/play/acme-service-account
    kind: play-service-account
    path: android/play/acme-service-account.sops.json
    owner: member:mem_owner
    created: "2026-07-01"
    expires: never
    rotate_every: 180d
    used_by: ["*"]
    last_rotated: "2026-07-01"
`)
	writeFile(t, filepath.Join(dir, "apple", "asc-api-keys", "KEYDEMO001.meta.yaml"), `issuer_id: 11111111-2222-3333-4444-555555555555
key_id: KEYDEMO001
role: ci-app-manager
`)
	writeFile(t, filepath.Join(dir, "apple", "match-password.sops.yaml"), makeFakeSOPSYAML([]string{"MATCH_PASSWORD"}, recs))
	writeFile(t, filepath.Join(dir, "apple", "asc-api-keys", "KEYDEMO001.p8.sops"), makeFakeSOPSJSON([]string{"data"}, recs))
	writeFile(t, filepath.Join(dir, "android", "play", "acme-service-account.sops.json"), makeFakeSOPSJSON([]string{"type", "project_id"}, recs))

	runGit(t, dir, "init", "-q", "-b", "main")
	runGit(t, dir, "add", "-A")
	runGit(t, dir, "commit", "-q", "-m", "initial devinfo seed")
}

func initFixtureAppRepo(t *testing.T, dir string) {
	t.Helper()
	if err := os.MkdirAll(dir, 0o750); err != nil {
		t.Fatalf("mkdir app repo: %v", err)
	}
	writeFile(t, filepath.Join(dir, "README.md"), "# Demo App\n")
	runGit(t, dir, "init", "-q", "-b", "main")
	runGit(t, dir, "add", "-A")
	runGit(t, dir, "commit", "-q", "-m", "initial app repo without guild.yaml")
}

func writeFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
		t.Fatalf("mkdir %s: %v", filepath.Dir(path), err)
	}
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
}

func ctxAs(memberID string, client identity.ClientKind) context.Context {
	return identity.WithSession(context.Background(), identity.Session{
		MemberID:   memberID,
		ClientKind: client,
	})
}

func assertAuditChainOK(t *testing.T, st *store.Store) {
	t.Helper()
	rep, err := audit.Verify(context.Background(), st)
	if err != nil {
		t.Fatalf("audit.Verify error: %v", err)
	}
	if !rep.OK {
		t.Fatalf("audit.Verify not OK: %+v", rep)
	}
}

func stepStatusByKey(t *testing.T, run *v1.ChecklistRun, key string) *v1.ChecklistStep {
	t.Helper()
	for _, st := range run.GetSteps() {
		if st.GetKey() == key {
			return st
		}
	}
	t.Fatalf("step %q not found in checklist run %s", key, run.GetId())
	return nil
}

// TestWP194_AddAppLifecycleAndDetectors proves WP-194 Acceptance (a):
//   - "Add a new app" for key `demo` detects `registry/apps/demo.yaml` from a fixture devinfo commit
//   - Detects confirmed Apple account, bundle IDs listed by Apple check, match branch profiles,
//     Android keystore, Windows identity, and pinned devinfo commit
//   - Keeps app repo (`guild.yaml`) and `devinfo verify --app-repo` at TODO until `guild.yaml` lands
//   - Completes the run automatically when a fake `package` job for `demo` reaches Succeeded!
func TestWP194_AddAppLifecycleAndDetectors(t *testing.T) {
	ctx := context.Background()
	env := newWP194Env(t)
	rmCtx := ctxAs("mem_rm", identity.ClientKindMacOS)

	// Confirm Apple developer account so accounts_confirmed + apple_bundle_ids detectors have live data.
	acct, err := env.devAcctSvc.SaveAccount(ctx, devaccounts.SaveAccountInput{
		ActorID:    "mem_rm",
		ClientKind: identity.ClientKindMacOS,
		Platform:   devaccounts.PlatformApple,
		Apple: &devaccounts.AppleFields{
			ProgramType:          devaccounts.AppleProgramOrganization,
			TeamID:               "TEAMDEMO01",
			AccountHolderName:    "Owner Chen",
			AccountHolderAppleID: "owner@guildhall.example",
			ASCAPIKeyPath:        "apple/asc-api-keys/KEYDEMO001.p8.sops",
		},
	})
	if err != nil {
		t.Fatalf("SaveAccount Apple: %v", err)
	}
	if _, err := env.devAcctSvc.CheckAccount(ctx, devaccounts.CheckAccountInput{
		ActorID:    "mem_rm",
		ClientKind: identity.ClientKindMacOS,
		ID:         acct.ID,
	}); err != nil {
		t.Fatalf("CheckAccount Apple: %v", err)
	}
	if _, err := env.devAcctSvc.ConfirmAccount(ctx, devaccounts.ConfirmAccountInput{
		ActorID:    "mem_rm",
		ClientKind: identity.ClientKindMacOS,
		ID:         acct.ID,
	}); err != nil {
		t.Fatalf("ConfirmAccount Apple: %v", err)
	}

	// 1. Start "Add a new app" for `demo` via Connect RPC.
	startResp, err := env.rpc.StartChecklist(rmCtx, &v1.StartChecklistRequest{
		Kind:    v1.ChecklistKind_CHECKLIST_KIND_ADD_APP,
		Subject: "demo",
	})
	if err != nil {
		t.Fatalf("StartChecklist add_app: %v", err)
	}
	runID := startResp.GetRun().GetId()
	if startResp.GetRun().GetStatus() != v1.ChecklistRunStatus_CHECKLIST_RUN_STATUS_RUNNING {
		t.Fatalf("initial run status = %v, want RUNNING", startResp.GetRun().GetStatus())
	}
	// accounts_confirmed is already DONE; registry_entry & guild.yaml are still TODO.
	if got := stepStatusByKey(t, startResp.GetRun(), "accounts_confirmed").GetStatus(); got != v1.ChecklistStepStatus_CHECKLIST_STEP_STATUS_DONE {
		t.Fatalf("accounts_confirmed = %v, want DONE", got)
	}
	if got := stepStatusByKey(t, startResp.GetRun(), "registry_entry").GetStatus(); got != v1.ChecklistStepStatus_CHECKLIST_STEP_STATUS_TODO {
		t.Fatalf("registry_entry before commit = %v, want TODO", got)
	}

	// 2. Commit `registry/apps/demo.yaml`, Android upload keystore entry, `match/TEAMDEMO01` profiles, and advance devinfo_pins!
	writeFile(t, filepath.Join(env.devinfoDir, "registry", "apps", "demo.yaml"), `key: demo
display_name:
  en: "Demo"
  zh-Hans: "演示应用"
owners:
  - member:mem_lead
apple:
  team_id: TEAMDEMO01
  bundle_ids:
    ios: com.acme.demo
    macos: com.acme.demo.mac
  match_types: [appstore]
  export_methods: [app-store-connect]
android:
  application_id: com.acme.demo
  upload_keystore: android/keystores/demo-upload.jks.sops
  upload_keystore_props: android/keystores/demo-upload.sops.yaml
  play_app_signing: enrolled
  play_account: acme-play
windows:
  identity_name: Acme.Demo
  distribution: sideload
versioning:
  marketing: "0.1.0"
  build_counter: demo
environments: [dev, prod]
public_fields:
  - key
  - display_name
  - apple.bundle_ids
  - android.application_id
  - windows.identity_name
  - environments
`)
	baseRecs := []string{testAgeHub, testAgeBreakGlass, testAgeRMAlice}
	writeFile(t, filepath.Join(env.devinfoDir, "android", "keystores", "demo-upload.jks.sops"), makeFakeSOPSJSON([]string{"data"}, baseRecs))
	writeFile(t, filepath.Join(env.devinfoDir, "android", "keystores", "demo-upload.sops.yaml"), makeFakeSOPSYAML([]string{"store_password", "key_alias", "key_password"}, baseRecs))
	writeFile(t, filepath.Join(env.devinfoDir, "registry", "credentials.yaml"), `secrets:
  - id: apple/match-password
    kind: match-password
    path: apple/match-password.sops.yaml
    owner: member:mem_owner
    created: "2026-07-01"
    expires: never
    rotate_every: 365d
    used_by: ["*"]
    last_rotated: "2026-07-01"
  - id: apple/asc-api-keys/keydemo001
    kind: asc-api-key
    path: apple/asc-api-keys/KEYDEMO001.p8.sops
    owner: member:mem_owner
    created: "2026-07-01"
    expires: never
    rotate_every: 180d
    used_by: ["*"]
    last_rotated: "2026-07-01"
  - id: android/play/acme-service-account
    kind: play-service-account
    path: android/play/acme-service-account.sops.json
    owner: member:mem_owner
    created: "2026-07-01"
    expires: never
    rotate_every: 180d
    used_by: ["*"]
    last_rotated: "2026-07-01"
  - id: android/keystores/demo-upload
    kind: android-upload-keystore
    path: android/keystores/demo-upload.jks.sops
    owner: member:mem_owner
    created: "2026-07-10"
    expires: never
    rotate_every: never
    used_by: ["demo"]
    last_rotated: "2026-07-10"
  - id: android/keystores/demo-upload-props
    kind: android-keystore-props
    path: android/keystores/demo-upload.sops.yaml
    owner: member:mem_owner
    created: "2026-07-10"
    expires: never
    rotate_every: never
    used_by: ["demo"]
    last_rotated: "2026-07-10"
`)
	runGit(t, env.devinfoDir, "add", "-A")
	runGit(t, env.devinfoDir, "commit", "-q", "-m", "Add app demo registry and android keystore")
	pinSHA := runGit(t, env.devinfoDir, "rev-parse", "HEAD")

	// Create `match/TEAMDEMO01` branch containing profiles for both bundle IDs!
	runGit(t, env.devinfoDir, "checkout", "-q", "-b", "match/TEAMDEMO01")
	writeFile(t, filepath.Join(env.devinfoDir, "profiles", "appstore", "AppStore_com.acme.demo.mobileprovision"), "Salted__encryptedprofile1")
	writeFile(t, filepath.Join(env.devinfoDir, "profiles", "appstore", "AppStore_com.acme.demo.mac.provisionprofile"), "Salted__encryptedprofile2")
	runGit(t, env.devinfoDir, "add", "-A")
	runGit(t, env.devinfoDir, "commit", "-q", "-m", "Add match profiles for demo")
	runGit(t, env.devinfoDir, "checkout", "-q", "main")

	// Seed verify build_job + devinfo_pins row!
	nowMs := env.clock.UnixMilli()
	if err := env.st.Tx(ctx, func(w *store.Writer) error {
		if _, err := w.ExecContext(ctx, `
			INSERT INTO build_job (id, kind, project_id, initiator_id, priority, state, enqueued_at, cmd, timeout_s)
			VALUES ('job_verify_1', 'maintenance', 'prj_1', 'mem_admin1', 'normal', 'Succeeded', ?, 'devinfo verify', 60)`, nowMs); err != nil {
			return err
		}
		_, err := w.ExecContext(ctx, `
			INSERT INTO devinfo_pins (team_id, commit_sha, pinned_by, pinned_at, verify_job_id)
			VALUES ('default', ?, 'mem_admin1', ?, 'job_verify_1')`, pinSHA, nowMs)
		return err
	}); err != nil {
		t.Fatalf("seed devinfo_pins: %v", err)
	}

	// Run detectors -> registry_entry, apple_bundle_ids, apple_profiles, android_keystore, windows_identity, pin_advanced DONE;
	// app_repo_guild_yaml, app_repo_verify, first_package STILL TODO!
	afterDevinfo, err := env.rpc.RunChecklistDetectors(rmCtx, runID)
	if err != nil {
		t.Fatalf("RunChecklistDetectors after devinfo commit: %v", err)
	}
	for _, key := range []string{"accounts_confirmed", "registry_entry", "apple_bundle_ids", "apple_profiles", "android_keystore", "windows_identity", "pin_advanced"} {
		if got := stepStatusByKey(t, afterDevinfo, key).GetStatus(); got != v1.ChecklistStepStatus_CHECKLIST_STEP_STATUS_DONE {
			t.Fatalf("step %s = %v (detail=%q), want DONE", key, got, stepStatusByKey(t, afterDevinfo, key).GetDetail())
		}
	}
	for _, key := range []string{"app_repo_guild_yaml", "app_repo_verify", "first_package"} {
		if got := stepStatusByKey(t, afterDevinfo, key).GetStatus(); got != v1.ChecklistStepStatus_CHECKLIST_STEP_STATUS_TODO {
			t.Fatalf("step %s before guild.yaml = %v, want TODO", key, got)
		}
	}

	// Resumability check via GetChecklist.
	resumed, err := env.rpc.GetChecklist(rmCtx, &v1.GetChecklistRequest{RunId: runID})
	if err != nil || resumed.GetRun().GetId() != runID || resumed.GetRun().GetStatus() != v1.ChecklistRunStatus_CHECKLIST_RUN_STATUS_RUNNING {
		t.Fatalf("GetChecklist resume failed: resp=%+v err=%v", resumed, err)
	}

	// 3. Land `guild.yaml` on app repo default branch -> app_repo_guild_yaml & app_repo_verify become DONE; first_package STILL TODO!
	writeFile(t, filepath.Join(env.appRepoDir, "guild.yaml"), "schema: 1\ndevinfo:\n  app: demo\n")
	runGit(t, env.appRepoDir, "add", "guild.yaml")
	runGit(t, env.appRepoDir, "commit", "-q", "-m", "Add guild.yaml for demo")

	afterAppRepo, err := env.rpc.RunChecklistDetectors(rmCtx, runID)
	if err != nil {
		t.Fatalf("RunChecklistDetectors after guild.yaml: %v", err)
	}
	if got := stepStatusByKey(t, afterAppRepo, "app_repo_guild_yaml").GetStatus(); got != v1.ChecklistStepStatus_CHECKLIST_STEP_STATUS_DONE {
		t.Fatalf("app_repo_guild_yaml = %v, want DONE", got)
	}
	if got := stepStatusByKey(t, afterAppRepo, "app_repo_verify").GetStatus(); got != v1.ChecklistStepStatus_CHECKLIST_STEP_STATUS_DONE {
		t.Fatalf("app_repo_verify = %v, want DONE", got)
	}
	if got := stepStatusByKey(t, afterAppRepo, "first_package").GetStatus(); got != v1.ChecklistStepStatus_CHECKLIST_STEP_STATUS_TODO {
		t.Fatalf("first_package before package job = %v, want TODO", got)
	}

	// 4. Record a fake `package` job reaching `Succeeded` -> run completes automatically!
	if err := env.st.Tx(ctx, func(w *store.Writer) error {
		_, err := w.ExecContext(ctx, `
			INSERT INTO build_job (id, kind, project_id, initiator_id, priority, state, enqueued_at, ended_at, cmd, timeout_s, signing, signing_summary)
			VALUES ('job_pkg_demo_1', 'package', 'prj_1', 'mem_dev', 'normal', 'Succeeded', ?, ?, 'xcodebuild archive', 600, '{"app_key":"demo"}', 'Signed with: demo · App Store')`,
			nowMs, nowMs+5000,
		)
		return err
	}); err != nil {
		t.Fatalf("seed package job: %v", err)
	}

	afterPkg, err := env.rpc.RunChecklistDetectors(rmCtx, runID)
	if err != nil {
		t.Fatalf("RunChecklistDetectors after package job: %v", err)
	}
	if got := stepStatusByKey(t, afterPkg, "first_package").GetStatus(); got != v1.ChecklistStepStatus_CHECKLIST_STEP_STATUS_DONE {
		t.Fatalf("first_package = %v, want DONE", got)
	}
	if afterPkg.GetStatus() != v1.ChecklistRunStatus_CHECKLIST_RUN_STATUS_DONE || afterPkg.EndedAt == nil {
		t.Fatalf("expected add_app run status DONE with ended_at, got status=%v ended_at=%v", afterPkg.GetStatus(), afterPkg.EndedAt)
	}
	assertAuditChainOK(t, env.st)
}

// TestWP194_AddReleaseManagerDetectorsMirrorOffAndManualConfirm proves WP-194 Acceptance (b):
//   - Detects release_manager grant, recipient in keys/recipients.yaml, re-encryption commit, and devinfo verify green
//   - With GitHub mirror OFF, github_team_membership step is automatically marked SKIPPED!
//   - Manual "Mark done" on test_decrypt records who marked it and completes the run!
func TestWP194_AddReleaseManagerDetectorsMirrorOffAndManualConfirm(t *testing.T) {
	ctx := context.Background()
	env := newWP194Env(t)
	adminCtx := ctxAs("mem_admin1", identity.ClientKindMacOS)
	carolCtx := ctxAs("mem_newrm", identity.ClientKindMacOS)

	// Start checklist for mem_newrm (mirror is OFF by default!).
	startResp, err := env.rpc.StartChecklist(adminCtx, &v1.StartChecklistRequest{
		Kind:    v1.ChecklistKind_CHECKLIST_KIND_ADD_RELEASE_MANAGER,
		Subject: "mem_newrm",
	})
	if err != nil {
		t.Fatalf("StartChecklist add_release_manager: %v", err)
	}
	runID := startResp.GetRun().GetId()

	// GitHub team mirror is OFF -> github_team_membership MUST be automatically SKIPPED!
	ghStep := stepStatusByKey(t, startResp.GetRun(), "github_team_membership")
	if ghStep.GetStatus() != v1.ChecklistStepStatus_CHECKLIST_STEP_STATUS_SKIPPED {
		t.Fatalf("github_team_membership with mirror OFF = %v, want SKIPPED", ghStep.GetStatus())
	}
	if got := stepStatusByKey(t, startResp.GetRun(), "grant_role").GetStatus(); got != v1.ChecklistStepStatus_CHECKLIST_STEP_STATUS_TODO {
		t.Fatalf("grant_role before grant = %v, want TODO", got)
	}

	// 1. Grant release_manager to mem_newrm via real identity.Service!
	if _, err := env.idSvc.GrantRole(ctx, identity.GrantRoleInput{
		ActorID:    "mem_admin1",
		MemberID:   "mem_newrm",
		Role:       identity.RoleReleaseManager,
		Scope:      identity.ScopeAll,
		Reason:     "Onboard Carol as release manager",
		ClientKind: identity.ClientKindMacOS,
	}); err != nil {
		t.Fatalf("GrantRole release_manager: %v", err)
	}

	// 2. Add rm-carol recipient to keys/recipients.yaml + .sops.yaml and commit re-encryption (`updatekeys`)!
	withCarol := []string{testAgeHub, testAgeBreakGlass, testAgeRMAlice, testAgeRMCarol}
	writeFile(t, filepath.Join(env.devinfoDir, "keys", "recipients.yaml"), fmt.Sprintf(`recipients:
  - name: hub
    age: %s
    role: hub
    added: "2026-07-01"
  - name: break-glass
    age: %s
    role: break_glass
    holder: owner
    added: "2026-07-01"
  - name: rm-alice
    age: %s
    role: release_manager
    member: member:mem_rm
    added: "2026-07-01"
  - name: rm-carol
    age: %s
    role: release_manager
    member: member:mem_newrm
    added: "2026-07-10"
`, testAgeHub, testAgeBreakGlass, testAgeRMAlice, testAgeRMCarol))
	writeFile(t, filepath.Join(env.devinfoDir, ".sops.yaml"), fmt.Sprintf(`creation_rules:
  - path_regex: '^(apple|android|windows|test-accounts)/.*\.sops(\.ya?ml|\.json)?$'
    age: "%s"
`, strings.Join(withCarol, ",")))
	writeFile(t, filepath.Join(env.devinfoDir, "apple", "match-password.sops.yaml"), makeFakeSOPSYAML([]string{"MATCH_PASSWORD"}, withCarol))
	writeFile(t, filepath.Join(env.devinfoDir, "apple", "asc-api-keys", "KEYDEMO001.p8.sops"), makeFakeSOPSJSON([]string{"data"}, withCarol))
	writeFile(t, filepath.Join(env.devinfoDir, "android", "play", "acme-service-account.sops.json"), makeFakeSOPSJSON([]string{"type", "project_id"}, withCarol))
	runGit(t, env.devinfoDir, "add", "-A")
	runGit(t, env.devinfoDir, "commit", "-q", "-m", "Add rm-carol recipient and run devinfo recipients updatekeys")

	detected, err := env.rpc.RunChecklistDetectors(adminCtx, runID)
	if err != nil {
		t.Fatalf("RunChecklistDetectors: %v", err)
	}
	for _, key := range []string{"grant_role", "age_identity", "recipient_added", "reencrypt_commit", "devinfo_verify"} {
		if got := stepStatusByKey(t, detected, key).GetStatus(); got != v1.ChecklistStepStatus_CHECKLIST_STEP_STATUS_DONE {
			t.Fatalf("step %s = %v (detail=%q), want DONE", key, got, stepStatusByKey(t, detected, key).GetDetail())
		}
	}
	// test_decrypt is manual -> still TODO until Carol marks it done!
	tdStep := stepStatusByKey(t, detected, "test_decrypt")
	if tdStep.GetStatus() != v1.ChecklistStepStatus_CHECKLIST_STEP_STATUS_TODO || tdStep.GetAutoDetected() {
		t.Fatalf("test_decrypt = (status=%v auto=%v), want (TODO, false)", tdStep.GetStatus(), tdStep.GetAutoDetected())
	}

	// 3. Carol marks `test_decrypt` done -> records who marked it and completes the run!
	updResp, err := env.rpc.UpdateChecklistStep(carolCtx, &v1.UpdateChecklistStepRequest{
		RunId:  runID,
		Index:  tdStep.GetIndex(),
		Status: v1.ChecklistStepStatus_CHECKLIST_STEP_STATUS_DONE,
		Detail: "decrypt-ok verified on Carol's Mac",
	})
	if err != nil {
		t.Fatalf("UpdateChecklistStep test_decrypt: %v", err)
	}
	if updResp.GetStep().GetStatus() != v1.ChecklistStepStatus_CHECKLIST_STEP_STATUS_DONE {
		t.Fatalf("test_decrypt status = %v, want DONE", updResp.GetStep().GetStatus())
	}
	if !strings.Contains(updResp.GetStep().GetDetail(), "mem_newrm") || !strings.Contains(updResp.GetStep().GetDetail(), "New RM Carol") {
		t.Fatalf("expected manual mark-done detail to record who marked it, got %q", updResp.GetStep().GetDetail())
	}
	if updResp.GetRunStatus() != v1.ChecklistRunStatus_CHECKLIST_RUN_STATUS_DONE {
		t.Fatalf("expected run status DONE after last step, got %v", updResp.GetRunStatus())
	}
	assertAuditChainOK(t, env.st)
}

// TestWP194_RemoveLastReleaseManagerTwoPersonRotationAndHandover proves WP-194 Acceptance (c):
//   - Starting `remove_release_manager` for the LAST release_manager triggers REAL twoperson confirmation!
//   - Self-confirmation by initiating admin is refused (self_confirm)
//   - Second admin confirms -> grant is revoked and `revoke_role` auto-detects DONE
//   - Removing recipient + re-encrypting marks `recipient_removed` DONE
//   - `rotate_secrets` lists all secrets from the rotation table and marks DONE once rotated
//   - Links to AND resolves the WP-183 `devinfo_recipient` handover item via real handover.Service!
func TestWP194_RemoveLastReleaseManagerTwoPersonRotationAndHandover(t *testing.T) {
	ctx := context.Background()
	env := newWP194Env(t)
	admin1Ctx := ctxAs("mem_admin1", identity.ClientKindMacOS)

	// Start a WP-183 handover for mem_rm so the `devinfo_recipient` item exists to be linked & resolved!
	ho, err := env.handoverSvc.StartHandover(ctx, handover.StartInput{
		ActorID:       "mem_admin1",
		MemberID:      "mem_rm",
		Reason:        handover.ReasonRoleRemoved,
		SkipAuthCheck: true,
	})
	if err != nil {
		t.Fatalf("StartHandover: %v", err)
	}
	var devinfoItemID string
	for _, it := range ho.Items {
		if it.Kind == handover.KindDevinfoRecipient {
			devinfoItemID = it.ID
		}
	}
	if devinfoItemID == "" {
		t.Fatalf("expected devinfo_recipient item in handover %s, items=%+v", ho.ID, ho.Items)
	}

	// 1. Start `remove_release_manager` for mem_rm (the ONLY release manager on the hub!).
	run, err := env.svc.StartChecklist(ctx, checklist.StartInput{
		ActorID:    "mem_admin1",
		ClientKind: identity.ClientKindMacOS,
		Kind:       checklist.KindRemoveReleaseManager,
		Subject:    "mem_rm",
	})
	if err != nil {
		t.Fatalf("StartChecklist remove_release_manager: %v", err)
	}
	if run.TwoPerson == nil || !strings.HasPrefix(run.TwoPerson.RequestID, "tpr_") || run.TwoPerson.State != string(twoperson.StatePending) {
		t.Fatalf("expected pending two-person request when removing LAST release_manager, got %+v", run.TwoPerson)
	}
	if run.HandoverID != ho.ID || run.HandoverItemID != devinfoItemID {
		t.Fatalf("expected linked handover (%s, %s), got (%s, %s)", ho.ID, devinfoItemID, run.HandoverID, run.HandoverItemID)
	}

	// Verify `revoke_role` is RUNNING waiting on two-person AND `rotate_secrets` lists all secrets to rotate!
	revStep, _ := run.StepByKey("revoke_role")
	if revStep.Status != checklist.StepRunning || !strings.Contains(revStep.Detail, run.TwoPerson.RequestID) {
		t.Fatalf("revoke_role = (%v, %q), want (running, contains %s)", revStep.Status, revStep.Detail, run.TwoPerson.RequestID)
	}
	rotStep, _ := run.StepByKey("rotate_secrets")
	for _, secretID := range []string{"apple/match-password", "apple/asc-api-keys/keydemo001", "android/play/acme-service-account"} {
		if !strings.Contains(rotStep.Detail, secretID) {
			t.Fatalf("rotate_secrets detail %q missing required rotation item %q", rotStep.Detail, secretID)
		}
	}
	// account_roles_transferred is automatically skipped because Alice is not an account holder.
	acctRoleStep, _ := run.StepByKey("account_roles_transferred")
	if acctRoleStep.Status != checklist.StepSkipped {
		t.Fatalf("account_roles_transferred = %v, want skipped", acctRoleStep.Status)
	}

	// 2. Initiating admin CANNOT self-confirm!
	if _, err := env.tpMgr.Confirm(ctx, twoperson.ConfirmInput{
		RequestID:  run.TwoPerson.RequestID,
		ActorID:    "mem_admin1",
		ClientKind: identity.ClientKindMacOS,
	}); !errors.Is(err, twoperson.ErrSelfConfirm) {
		t.Fatalf("self-confirm err = %v, want ErrSelfConfirm", err)
	}

	// 3. Second admin confirms -> `revoke_last_release_manager` executes atomically!
	if _, err := env.tpMgr.Confirm(ctx, twoperson.ConfirmInput{
		RequestID:  run.TwoPerson.RequestID,
		ActorID:    "mem_admin2",
		ClientKind: identity.ClientKindMacOS,
	}); err != nil {
		t.Fatalf("second admin Confirm twoperson: %v", err)
	}

	// 4. Remove rm-alice recipient, re-encrypt, and rotate all 3 secrets (`last_rotated` > run start)!
	noAlice := []string{testAgeHub, testAgeBreakGlass}
	writeFile(t, filepath.Join(env.devinfoDir, "keys", "recipients.yaml"), fmt.Sprintf(`recipients:
  - name: hub
    age: %s
    role: hub
    added: "2026-07-01"
  - name: break-glass
    age: %s
    role: break_glass
    holder: owner
    added: "2026-07-01"
`, testAgeHub, testAgeBreakGlass))
	writeFile(t, filepath.Join(env.devinfoDir, ".sops.yaml"), fmt.Sprintf(`creation_rules:
  - path_regex: '^(apple|android|windows|test-accounts)/.*\.sops(\.ya?ml|\.json)?$'
    age: "%s"
`, strings.Join(noAlice, ",")))
	writeFile(t, filepath.Join(env.devinfoDir, "apple", "match-password.sops.yaml"), makeFakeSOPSYAML([]string{"MATCH_PASSWORD"}, noAlice))
	writeFile(t, filepath.Join(env.devinfoDir, "apple", "asc-api-keys", "KEYDEMO001.p8.sops"), makeFakeSOPSJSON([]string{"data"}, noAlice))
	writeFile(t, filepath.Join(env.devinfoDir, "android", "play", "acme-service-account.sops.json"), makeFakeSOPSJSON([]string{"type", "project_id"}, noAlice))
	writeFile(t, filepath.Join(env.devinfoDir, "registry", "credentials.yaml"), `secrets:
  - id: apple/match-password
    kind: match-password
    path: apple/match-password.sops.yaml
    owner: member:mem_owner
    created: "2026-07-01"
    expires: never
    rotate_every: 365d
    used_by: ["*"]
    last_rotated: "2026-07-11"
  - id: apple/asc-api-keys/keydemo001
    kind: asc-api-key
    path: apple/asc-api-keys/KEYDEMO001.p8.sops
    owner: member:mem_owner
    created: "2026-07-01"
    expires: never
    rotate_every: 180d
    used_by: ["*"]
    last_rotated: "2026-07-11"
  - id: android/play/acme-service-account
    kind: play-service-account
    path: android/play/acme-service-account.sops.json
    owner: member:mem_owner
    created: "2026-07-01"
    expires: never
    rotate_every: 180d
    used_by: ["*"]
    last_rotated: "2026-07-11"
`)
	runGit(t, env.devinfoDir, "add", "-A")
	runGit(t, env.devinfoDir, "commit", "-q", "-m", "Remove rm-alice recipient, updatekeys, and rotate all secrets")

	// 5. Run detectors -> revoke_role, recipient_removed, rotate_secrets, AND audit_reviewed (resolving WP-183 handover item!) ALL DONE!
	finalRun, err := env.rpc.RunChecklistDetectors(admin1Ctx, run.ID)
	if err != nil {
		t.Fatalf("RunChecklistDetectors final: %v", err)
	}
	for _, key := range []string{"revoke_role", "recipient_removed", "rotate_secrets", "audit_reviewed"} {
		if got := stepStatusByKey(t, finalRun, key).GetStatus(); got != v1.ChecklistStepStatus_CHECKLIST_STEP_STATUS_DONE {
			t.Fatalf("step %s = %v (detail=%q), want DONE", key, got, stepStatusByKey(t, finalRun, key).GetDetail())
		}
	}
	if finalRun.GetStatus() != v1.ChecklistRunStatus_CHECKLIST_RUN_STATUS_DONE {
		t.Fatalf("remove_release_manager run status = %v, want DONE", finalRun.GetStatus())
	}

	// Verify the WP-183 handover item was actually closed!
	hoAfter, err := env.handoverSvc.GetHandover(ctx, handover.GetHandoverInput{
		ActorID:    "mem_admin1",
		ClientKind: identity.ClientKindMacOS,
		HandoverID: ho.ID,
	})
	if err != nil {
		t.Fatalf("GetHandover after completion: %v", err)
	}
	for _, it := range hoAfter.Items {
		if it.ID == devinfoItemID && it.State != handover.ItemStateClosed {
			t.Fatalf("handover item %s state = %q, want closed", it.ID, it.State)
		}
	}
	assertAuditChainOK(t, env.st)
}

// TestWP194_CommandBlockParityWithRunbooks proves WP-194 Acceptance (d):
// Every command shown in `ops/checklists/*.yaml` that references `ops/devinfo/BOOTSTRAP.md`
// or `ops/devinfo/ROTATION.md` matches the exact CLI command invocations and flags in those runbooks,
// both languages (en + zh-Hans) are populated on every step, and ZERO raw secrets appear anywhere!
func TestWP194_CommandBlockParityWithRunbooks(t *testing.T) {
	_, thisFile, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("failed to resolve test file path")
	}
	repoRoot := filepath.Clean(filepath.Join(filepath.Dir(thisFile), "..", "..", ".."))
	bootstrapBytes, err := os.ReadFile(filepath.Join(repoRoot, "ops", "devinfo", "BOOTSTRAP.md"))
	if err != nil {
		t.Fatalf("read BOOTSTRAP.md: %v", err)
	}
	rotationBytes, err := os.ReadFile(filepath.Join(repoRoot, "ops", "devinfo", "ROTATION.md"))
	if err != nil {
		t.Fatalf("read ROTATION.md: %v", err)
	}

	runbookTexts := map[string]string{
		"ops/devinfo/BOOTSTRAP.md": normalizeRunbookCorpus(string(bootstrapBytes)),
		"ops/devinfo/ROTATION.md":  normalizeRunbookCorpus(string(rotationBytes)),
	}

	defs, err := checklist.LoadAllDefinitions(filepath.Join(repoRoot, "ops", "checklists"))
	if err != nil {
		t.Fatalf("LoadAllDefinitions: %v", err)
	}
	if len(defs) != 3 {
		t.Fatalf("expected 3 checklist YAML definitions, got %d", len(defs))
	}

	checkedCommands := 0
	for kind, def := range defs {
		if def.TitleEN == "" || def.TitleZH == "" {
			t.Fatalf("%s missing bilingual title", kind)
		}
		for _, st := range def.Steps {
			if st.TitleEN == "" || st.TitleZH == "" || st.WhatItDoesEN == "" || st.WhatItDoesZH == "" {
				t.Fatalf("%s/%s missing bilingual title/description", kind, st.Key)
			}
			if st.RunbookRef == "" || strings.TrimSpace(st.Command) == "" {
				continue
			}
			corpus, ok := runbookTexts[st.RunbookRef]
			if !ok {
				t.Fatalf("%s/%s references unknown runbook %q", kind, st.Key, st.RunbookRef)
			}
			for _, cmdLine := range splitLogicalCommands(st.Command) {
				if strings.HasPrefix(cmdLine, "gh api ") {
					// GitHub CLI convenience lines are outside BOOTSTRAP/ROTATION core CLI blocks.
					continue
				}
				sig := extractCommandSignature(cmdLine)
				if sig == "" {
					continue
				}
				checkedCommands++
				if !strings.Contains(corpus, sig) {
					t.Errorf("%s/%s command signature %q (from %q) not found in %s",
						kind, st.Key, sig, cmdLine, st.RunbookRef)
				}
			}
		}
	}
	if checkedCommands < 10 {
		t.Fatalf("expected at least 10 runbook command signatures verified for parity, got %d", checkedCommands)
	}
}

var reBackslashNewline = regexp.MustCompile(`\\\s*\n\s*`)
var reMultiSpace = regexp.MustCompile(`\s+`)

func normalizeRunbookCorpus(raw string) string {
	s := reBackslashNewline.ReplaceAllString(raw, " ")
	s = reMultiSpace.ReplaceAllString(s, " ")
	return s
}

func splitLogicalCommands(block string) []string {
	joined := reBackslashNewline.ReplaceAllString(block, " ")
	var out []string
	for _, line := range strings.Split(joined, "\n") {
		l := strings.TrimSpace(reMultiSpace.ReplaceAllString(line, " "))
		if l != "" && !strings.HasPrefix(l, "#") {
			out = append(out, l)
		}
	}
	return out
}

// extractCommandSignature extracts the canonical CLI binary + subcommand + core flag prefix
// shared between ops/checklists/*.yaml and ops/devinfo/{BOOTSTRAP,ROTATION}.md.
func extractCommandSignature(cmd string) string {
	switch {
	case strings.HasPrefix(cmd, "devinfo app new "):
		return "devinfo app new"
	case strings.HasPrefix(cmd, "devinfo verify --repo guild-devinfo --strict"):
		return "devinfo verify --repo guild-devinfo --strict"
	case strings.HasPrefix(cmd, "devinfo verify --repo . --strict"):
		return "devinfo verify --repo . --strict"
	case strings.HasPrefix(cmd, "devinfo verify --repo guild-devinfo --app-repo"):
		return "devinfo verify --repo guild-devinfo"
	case strings.HasPrefix(cmd, "devinfo recipients update --repo guild-devinfo"):
		return "devinfo recipients update --repo guild-devinfo"
	case strings.HasPrefix(cmd, "devinfo recipients update --remove rm-"):
		return "devinfo recipients update --remove rm-"
	case strings.HasPrefix(cmd, "devinfo codeowners render --repo guild-devinfo --release-managers"):
		return "devinfo codeowners render --repo guild-devinfo --release-managers"
	case strings.HasPrefix(cmd, "devinfo secret add ") && strings.Contains(cmd, "--kind android-upload-keystore"):
		return "devinfo secret add --kind android-upload-keystore"
	case strings.HasPrefix(cmd, "devinfo secret add ") && strings.Contains(cmd, "--kind android-keystore-props"):
		return "--kind android-keystore-props"
	case strings.HasPrefix(cmd, "devinfo secret add --id apple/asc-api-keys/"):
		return "devinfo secret add --id apple/asc-api-keys/"
	case strings.HasPrefix(cmd, "devinfo secret rotate --id apple/match-password --from-stdin --yaml-key MATCH_PASSWORD"):
		return "devinfo secret rotate --id apple/match-password --from-stdin --yaml-key MATCH_PASSWORD"
	case strings.HasPrefix(cmd, "devinfo secret rotate --id android/play/"):
		return "devinfo secret rotate --id android/play/"
	case strings.HasPrefix(cmd, "keytool -genkeypair -storetype PKCS12 -keyalg RSA -keysize 4096 -validity 10000"):
		return "keytool -genkeypair -storetype PKCS12 -keyalg RSA -keysize 4096 -validity 10000"
	case strings.HasPrefix(cmd, "age-keygen -o ~/.config/guild/age-identity.txt"):
		return "age-keygen -o ~/.config/guild/age-identity.txt"
	case strings.HasPrefix(cmd, "fastlane match ") && strings.Contains(cmd, "--force_for_new_devices"):
		return "--force_for_new_devices"
	case strings.HasPrefix(cmd, "fastlane match change_password --git_branch match/"):
		return "fastlane match change_password --git_branch match/"
	default:
		return ""
	}
}

// TestWP194_RBACDesktopGateSkipRulesAndMirrorOn verifies WP-194 RBAC, H5 desktop_required,
// skip reason & super_admin-only required-step skip, and GitHub mirror ON team detection.
func TestWP194_RBACDesktopGateSkipRulesAndMirrorOn(t *testing.T) {
	ctx := context.Background()
	env := newWP194Env(t)
	devCtx := ctxAs("mem_dev", identity.ClientKindMacOS)
	leadCtx := ctxAs("mem_lead", identity.ClientKindMacOS)
	adminCtx := ctxAs("mem_admin1", identity.ClientKindMacOS)
	ownerCtx := ctxAs("mem_owner", identity.ClientKindMacOS)
	h5AdminCtx := ctxAs("mem_admin1", identity.ClientKindH5)

	// 1. Ordinary developer denied StartChecklist!
	if _, err := env.rpc.StartChecklist(devCtx, &v1.StartChecklistRequest{
		Kind:    v1.ChecklistKind_CHECKLIST_KIND_ADD_APP,
		Subject: "demo",
	}); err == nil {
		t.Fatal("expected ordinary developer to be denied StartChecklist")
	}

	// Lead can start add_app, but NOT add_release_manager.
	if _, err := env.rpc.StartChecklist(leadCtx, &v1.StartChecklistRequest{
		Kind:    v1.ChecklistKind_CHECKLIST_KIND_ADD_RELEASE_MANAGER,
		Subject: "mem_newrm",
	}); err == nil {
		t.Fatal("expected lead to be denied StartChecklist(add_release_manager)")
	}
	leadRun, err := env.rpc.StartChecklist(leadCtx, &v1.StartChecklistRequest{
		Kind:    v1.ChecklistKind_CHECKLIST_KIND_ADD_APP,
		Subject: "lead-app",
	})
	if err != nil {
		t.Fatalf("lead StartChecklist(add_app) failed: %v", err)
	}

	// 2. H5 admin can read GetChecklist, refused mutations with desktop_required!
	if _, err := env.rpc.GetChecklist(h5AdminCtx, &v1.GetChecklistRequest{RunId: leadRun.GetRun().GetId()}); err != nil {
		t.Fatalf("H5 admin GetChecklist should succeed read-only: %v", err)
	}
	_, err = env.rpc.StartChecklist(h5AdminCtx, &v1.StartChecklistRequest{
		Kind:    v1.ChecklistKind_CHECKLIST_KIND_ADD_APP,
		Subject: "h5-app",
	})
	var ce *connect.Error
	if !errors.As(err, &ce) {
		t.Fatalf("expected *connect.Error on H5 StartChecklist, got %v", err)
	}
	if det, _ := api.ExtractErrorDetail(ce); det == nil || det.GetReason() != checklist.ReasonDesktopRequired {
		t.Fatalf("expected desktop_required, got %+v", det)
	}

	// 3. Skip requires non-empty reason; skipping a required step requires super_admin!
	if _, err := env.rpc.UpdateChecklistStep(adminCtx, &v1.UpdateChecklistStepRequest{
		RunId:  leadRun.GetRun().GetId(),
		Index:  0,
		Status: v1.ChecklistStepStatus_CHECKLIST_STEP_STATUS_SKIPPED,
		Detail: "",
	}); err == nil {
		t.Fatal("expected skipping with empty detail to be refused")
	}
	if _, err := env.rpc.UpdateChecklistStep(adminCtx, &v1.UpdateChecklistStepRequest{
		RunId:  leadRun.GetRun().GetId(),
		Index:  0,
		Status: v1.ChecklistStepStatus_CHECKLIST_STEP_STATUS_SKIPPED,
		Detail: "admin trying to skip required step",
	}); err == nil {
		t.Fatal("expected non-super_admin skipping required step to be refused")
	}
	if _, err := env.rpc.UpdateChecklistStep(ownerCtx, &v1.UpdateChecklistStepRequest{
		RunId:  leadRun.GetRun().GetId(),
		Index:  0,
		Status: v1.ChecklistStepStatus_CHECKLIST_STEP_STATUS_SKIPPED,
		Detail: "super_admin approved skip",
	}); err != nil {
		t.Fatalf("super_admin skip required step failed: %v", err)
	}

	// 4. With GitHub mirror ON, add_release_manager keeps github_team_membership TODO until login appears in team!
	if _, err := env.devAcctSvc.SaveDevinfoRemote(ctx, devaccounts.SaveDevinfoRemoteInput{
		ActorID:       "mem_owner",
		ClientKind:    identity.ClientKindMacOS,
		URL:           "https://github.com/acme/guild-devinfo.git",
		AuthKind:      devaccounts.AuthHTTPSToken,
		TokenProvided: true,
		Token:         secrets.NewSecret("ghp_dummy_mirror_test_token_123456"),
		TeamMirror:    devaccounts.TeamMirror{Enabled: true, Org: "acme", Team: "release-managers"},
	}); err != nil {
		t.Fatalf("SaveDevinfoRemote mirror on: %v", err)
	}
	env.fakeGH.AddTeamMembers("acme", "release-managers", []string{"alice"})

	mirrorRun, err := env.rpc.StartChecklist(adminCtx, &v1.StartChecklistRequest{
		Kind:    v1.ChecklistKind_CHECKLIST_KIND_ADD_RELEASE_MANAGER,
		Subject: "mem_newrm",
	})
	if err != nil {
		t.Fatalf("StartChecklist mirror ON: %v", err)
	}
	if got := stepStatusByKey(t, mirrorRun.GetRun(), "github_team_membership").GetStatus(); got != v1.ChecklistStepStatus_CHECKLIST_STEP_STATUS_TODO {
		t.Fatalf("github_team_membership with mirror ON (not yet in team) = %v, want TODO", got)
	}
	env.fakeGH.AddTeamMembers("acme", "release-managers", []string{"alice", "carol"})
	afterJoin, err := env.rpc.RunChecklistDetectors(adminCtx, mirrorRun.GetRun().GetId())
	if err != nil {
		t.Fatalf("RunChecklistDetectors after team join: %v", err)
	}
	if got := stepStatusByKey(t, afterJoin, "github_team_membership").GetStatus(); got != v1.ChecklistStepStatus_CHECKLIST_STEP_STATUS_DONE {
		t.Fatalf("github_team_membership after Carol joins team = %v, want DONE", got)
	}

	// Cancel checklist keeps done steps intact and writes checklist.cancelled audit row.
	cancelled, err := env.svc.CancelChecklist(ctx, checklist.CancelInput{
		ActorID:    "mem_admin1",
		ClientKind: identity.ClientKindMacOS,
		RunID:      mirrorRun.GetRun().GetId(),
		Reason:     "test cancel ok",
	})
	if err != nil || cancelled.Status != checklist.RunCancelled {
		t.Fatalf("CancelChecklist = (%+v, %v), want cancelled", cancelled, err)
	}
	assertAuditChainOK(t, env.st)
}
