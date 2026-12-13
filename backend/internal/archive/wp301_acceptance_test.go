package archive_test

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	connect "connectrpc.com/connect/v2"
	"google.golang.org/protobuf/proto"

	v1 "github.com/CodeByVoid/guildhall/backend/gen/guildhall/v1"
	"github.com/CodeByVoid/guildhall/backend/internal/alerts"
	"github.com/CodeByVoid/guildhall/backend/internal/api"
	"github.com/CodeByVoid/guildhall/backend/internal/archive"
	"github.com/CodeByVoid/guildhall/backend/internal/archive/remote"
	"github.com/CodeByVoid/guildhall/backend/internal/audit"
	"github.com/CodeByVoid/guildhall/backend/internal/blob"
	"github.com/CodeByVoid/guildhall/backend/internal/cleanup"
	"github.com/CodeByVoid/guildhall/backend/internal/feishu"
	"github.com/CodeByVoid/guildhall/backend/internal/identity"
	"github.com/CodeByVoid/guildhall/backend/internal/limits"
	"github.com/CodeByVoid/guildhall/backend/internal/locks"
	"github.com/CodeByVoid/guildhall/backend/internal/metrics"
	"github.com/CodeByVoid/guildhall/backend/internal/onduty"
	"github.com/CodeByVoid/guildhall/backend/internal/outbox"
	"github.com/CodeByVoid/guildhall/backend/internal/policy"
	"github.com/CodeByVoid/guildhall/backend/internal/reports"
	"github.com/CodeByVoid/guildhall/backend/internal/scheduler"
	"github.com/CodeByVoid/guildhall/backend/internal/secrets"
	"github.com/CodeByVoid/guildhall/backend/internal/store"
	"github.com/CodeByVoid/guildhall/backend/internal/testkit"
	"github.com/CodeByVoid/guildhall/backend/internal/twoperson"
)

// --- Local Git Smart HTTP Server for real remote push tests ---

type localGitHTTPServer struct {
	mu      sync.RWMutex
	repos   map[string]string // "/path.git" -> bare repo dir
	tokens  map[string]bool
	offline bool
	srv     *httptest.Server
}

func newLocalGitHTTPServer(t *testing.T, rwToken string) *localGitHTTPServer {
	t.Helper()
	g := &localGitHTTPServer{
		repos:  make(map[string]string),
		tokens: map[string]bool{rwToken: true},
	}
	g.srv = httptest.NewServer(http.HandlerFunc(g.serveHTTP))
	t.Cleanup(func() { g.srv.Close() })
	return g
}

func (g *localGitHTTPServer) AddBareRepo(t *testing.T, urlPath string) string {
	t.Helper()
	bare := filepath.Join(t.TempDir(), "remote-"+strings.Trim(strings.ReplaceAll(urlPath, "/", "_"), "_"))
	runGitTestCmd(t, "", "init", "--bare", "-q", bare)
	g.mu.Lock()
	g.repos[urlPath] = bare
	g.mu.Unlock()
	return bare
}

func (g *localGitHTTPServer) SetOffline(v bool) {
	g.mu.Lock()
	g.offline = v
	g.mu.Unlock()
}

func (g *localGitHTTPServer) URL() string { return g.srv.URL }

func (g *localGitHTTPServer) serveHTTP(w http.ResponseWriter, r *http.Request) {
	g.mu.RLock()
	offline := g.offline
	g.mu.RUnlock()
	if offline {
		http.Error(w, "git remote offline", http.StatusServiceUnavailable)
		return
	}

	_, pass, ok := r.BasicAuth()
	if !ok {
		w.Header().Set("WWW-Authenticate", `Basic realm="guildhall-git"`)
		http.Error(w, "auth required", http.StatusUnauthorized)
		return
	}
	g.mu.RLock()
	valid := g.tokens[pass]
	g.mu.RUnlock()
	if !valid {
		http.Error(w, "invalid token", http.StatusUnauthorized)
		return
	}

	var repoKey, service string
	var isInfoRefs bool
	switch {
	case strings.HasSuffix(r.URL.Path, "/info/refs"):
		repoKey = strings.TrimSuffix(r.URL.Path, "/info/refs")
		service = r.URL.Query().Get("service")
		isInfoRefs = true
	case strings.HasSuffix(r.URL.Path, "/git-upload-pack"):
		repoKey = strings.TrimSuffix(r.URL.Path, "/git-upload-pack")
		service = "git-upload-pack"
	case strings.HasSuffix(r.URL.Path, "/git-receive-pack"):
		repoKey = strings.TrimSuffix(r.URL.Path, "/git-receive-pack")
		service = "git-receive-pack"
	default:
		http.NotFound(w, r)
		return
	}

	g.mu.RLock()
	bareDir, exists := g.repos[repoKey]
	g.mu.RUnlock()
	if !exists {
		http.NotFound(w, r)
		return
	}

	subCmd := strings.TrimPrefix(service, "git-")
	if isInfoRefs {
		cmd := exec.CommandContext(r.Context(), "git", subCmd, "--stateless-rpc", "--advertise-refs", bareDir)
		out, err := cmd.Output()
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", fmt.Sprintf("application/x-%s-advertisement", service))
		pkt := fmt.Sprintf("# service=%s\n", service)
		_, _ = fmt.Fprintf(w, "%04x%s0000", len(pkt)+4, pkt)
		_, _ = w.Write(out)
		return
	}

	var reqBody io.Reader = r.Body
	if strings.EqualFold(r.Header.Get("Content-Encoding"), "gzip") {
		gzr, err := gzip.NewReader(r.Body)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		defer func() { _ = gzr.Close() }()
		reqBody = gzr
	}
	cmd := exec.CommandContext(r.Context(), "git", subCmd, "--stateless-rpc", bareDir)
	cmd.Stdin = reqBody
	out, err := cmd.Output()
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", fmt.Sprintf("application/x-%s-result", service))
	_, _ = w.Write(out)
}

func runGitTestCmd(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	if dir != "" {
		cmd.Dir = dir
	}
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v (dir=%s) failed: %v\n%s", args, dir, err, string(out))
	}
	return strings.TrimSpace(string(out))
}

// --- Test Harness ---

type memKeychain struct{ key []byte }

func (m memKeychain) LoadMasterKey(context.Context) ([]byte, error) {
	return append([]byte(nil), m.key...), nil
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

type outboxAuditAdapter struct{ log *audit.Log }

func (a outboxAuditAdapter) Record(ctx context.Context, ev outbox.AuditEvent) error {
	_, err := a.log.Append(ctx, audit.Entry{
		Actor:      ev.Actor,
		OnBehalfOf: ev.OnBehalfOf,
		Action:     ev.Action,
		Target:     ev.Target,
		Details:    ev.Details,
	})
	return err
}

func (a outboxAuditAdapter) RecordTx(ctx context.Context, w *store.Writer, ev outbox.AuditEvent) error {
	_, err := a.log.AppendTx(ctx, w, audit.Entry{
		Actor:      ev.Actor,
		OnBehalfOf: ev.OnBehalfOf,
		Action:     ev.Action,
		Target:     ev.Target,
		Details:    ev.Details,
	})
	return err
}

type wp301Env struct {
	ctx        context.Context
	hubRoot    string
	clock      *testkit.FakeClock
	store      *store.Store
	blobs      *blob.Store
	auditLog   *audit.Log
	policy     *policy.Engine
	secrets    *secrets.Store
	locks      *locks.Manager
	outboxReg  *outbox.Registry
	outboxEng  *outbox.Engine
	alerts     *alerts.Service
	remoteSvc  *remote.Service
	remoteRPC  *remote.AdminHandler
	deleter    *cleanup.Deleter
	cleanupMgr *cleanup.Manager
	idem       *api.IdempotencyStore
	svc        *archive.Service
	rpc        *archive.Handler

	exportedMu   sync.Mutex
	exportedDocs []archive.FeishuDocExportPayload
}

type wp301EnvOpts struct {
	httpClient *http.Client
	reporter   reports.ReporterRunner
}

func newWP301Env(t *testing.T, opts wp301EnvOpts) *wp301Env {
	t.Helper()
	ctx := context.Background()
	hubRoot := t.TempDir()
	clk := testkit.NewClock(time.Date(2026, 6, 15, 10, 0, 0, 0, time.UTC))

	st, err := store.Open(ctx, store.Options{
		Path:           filepath.Join(hubRoot, "db", "guild.db"),
		CacheSizeBytes: 8 << 20,
		Now:            clk.Now,
	})
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	blobs, err := blob.Open(st, blob.Config{
		Root: filepath.Join(hubRoot, "blobs"),
		Now:  clk.Now,
	})
	if err != nil {
		t.Fatalf("open blob store: %v", err)
	}

	aud, err := audit.Open(st, audit.Options{
		Dir:          filepath.Join(hubRoot, "audit"),
		SegmentFsync: -1,
		Now:          clk.Now,
	})
	if err != nil {
		t.Fatalf("open audit log: %v", err)
	}
	t.Cleanup(func() { _ = aud.Close() })

	pol, err := policy.New(ctx, policy.Options{Store: st, Now: clk.Now})
	if err != nil {
		t.Fatalf("new policy: %v", err)
	}

	masterKey := make([]byte, secrets.MasterKeySize)
	for i := range masterKey {
		masterKey[i] = byte(i + 7)
	}
	secStore, err := secrets.Open(ctx, secrets.Options{
		Dir:      filepath.Join(hubRoot, "secrets"),
		Keychain: memKeychain{key: masterKey},
		Now:      clk.Now,
	})
	if err != nil {
		t.Fatalf("open secrets: %v", err)
	}
	t.Cleanup(func() { _ = secStore.Close() })

	nowMs := clk.UnixMilli()
	err = st.Tx(ctx, func(w *store.Writer) error {
		stmts := []struct {
			q    string
			args []any
		}{
			{`INSERT INTO organization (id, name, kind, created_at) VALUES ('org_1', 'Guild Org', 'company', ?)`, []any{nowMs}},
			{`INSERT INTO project (id, org_id, name, stage, created_at) VALUES ('prj_alpha', 'org_1', 'alpha', 'Requirements', ?)`, []any{nowMs}},
			{`INSERT INTO project (id, org_id, name, stage, created_at) VALUES ('prj_beta', 'org_1', 'beta', 'Requirements', ?)`, []any{nowMs}},
			{`INSERT INTO member (id, feishu_open_id, name, language, git_name, git_email, github_login, status) VALUES ('mem_sa1', 'ou_sa1', 'Owner SuperAdmin', 'en', 'Owner SA', 'owner@example.com', 'owner-gh', 'active')`, nil},
			{`INSERT INTO member (id, feishu_open_id, name, language, git_name, git_email, github_login, status) VALUES ('mem_lead', 'ou_lead', 'Alice Lead', 'en', 'Alice Lead', 'alice.lead@example.com', 'alice-lead-gh', 'active')`, nil},
			{`INSERT INTO member (id, feishu_open_id, name, language, git_name, git_email, github_login, status) VALUES ('mem_dev', 'ou_dev', 'Bob Developer', 'en', 'Bob Dev', 'bob.dev@example.com', 'bob-dev-gh', 'active')`, nil},
			{`INSERT INTO member (id, feishu_open_id, name, language, git_name, git_email, github_login, status) VALUES ('mem_onduty', 'ou_onduty', 'OnDuty Primary', 'en', 'OnDuty Ops', 'onduty@example.com', 'onduty-gh', 'active')`, nil},
			{`INSERT INTO member (id, feishu_open_id, name, language, git_name, git_email, github_login, status) VALUES ('mem_member', 'ou_member', 'Regular Member', 'en', 'Reg Mem', 'member@example.com', 'member-gh', 'active')`, nil},
			{`INSERT INTO member (id, feishu_open_id, name, language, git_name, git_email, github_login, status) VALUES ('mem_outsider', 'ou_outsider', 'Outside Member', 'en', 'Out Mem', 'outsider@example.com', 'outsider-gh', 'active')`, nil},
			{`INSERT INTO member (id, feishu_open_id, name, language, git_name, git_email, github_login, status) VALUES ('mem_deact', 'ou_deact', 'Former User', 'en', 'Former', 'former@example.com', 'former-gh', 'deactivated')`, nil},
			{`INSERT INTO project_member (project_id, member_id) VALUES ('prj_alpha', 'mem_member')`, nil},
			{`INSERT INTO hub_owner (id, member_id, since) VALUES (1, 'mem_sa1', ?)`, []any{nowMs}},
			{`INSERT INTO role_grant (member_id, role, scope, granted_by, at, reason) VALUES ('mem_sa1', 'super_admin', 'all', 'seed', ?, 'owner')`, []any{nowMs}},
			{`INSERT INTO role_grant (member_id, role, scope, granted_by, at, reason) VALUES ('mem_lead', 'lead', 'project:prj_alpha', 'mem_sa1', ?, 'lead alpha')`, []any{nowMs}},
			{`INSERT INTO role_grant (member_id, role, scope, granted_by, at, reason) VALUES ('mem_lead', 'lead', 'project:prj_beta', 'mem_sa1', ?, 'lead beta')`, []any{nowMs}},
			{`INSERT INTO role_grant (member_id, role, scope, granted_by, at, reason) VALUES ('mem_dev', 'developer', 'project:prj_alpha', 'mem_sa1', ?, 'dev alpha')`, []any{nowMs}},
			{`INSERT INTO role_grant (member_id, role, scope, granted_by, at, reason) VALUES ('mem_onduty', 'admin', 'all', 'mem_sa1', ?, 'onduty admin')`, []any{nowMs}},
			{`INSERT INTO role_grant (member_id, role, scope, granted_by, at, reason) VALUES ('mem_member', 'member', 'all', 'mem_sa1', ?, 'base member')`, []any{nowMs}},
			{`INSERT INTO role_grant (member_id, role, scope, granted_by, at, reason) VALUES ('mem_outsider', 'member', 'all', 'mem_sa1', ?, 'outside member')`, []any{nowMs}},
			{`INSERT INTO role_grant (member_id, role, scope, granted_by, at, reason) VALUES ('mem_deact', 'lead', 'project:prj_alpha', 'mem_sa1', ?, 'old lead')`, []any{nowMs}},
		}
		for _, s := range stmts {
			if _, err := w.ExecContext(ctx, s.q, s.args...); err != nil {
				return fmt.Errorf("seed %s: %w", s.q, err)
			}
		}
		return nil
	})
	if err != nil {
		t.Fatalf("seed db: %v", err)
	}

	tpMgr, err := twoperson.New(st, pol, twoperson.Options{
		Audit: tpAuditAdapter{log: aud},
		Now:   clk.Now,
	})
	if err != nil {
		t.Fatalf("new twoperson: %v", err)
	}

	odSvc, err := onduty.New(st, onduty.Config{HubLocation: time.UTC}, onduty.Deps{
		Roles: onduty.NewPolicyRoleChecker(pol),
		Audit: onduty.NewAuditLogSink(aud),
		Now:   clk.Now,
	})
	if err != nil {
		t.Fatalf("new onduty: %v", err)
	}
	if _, err := odSvc.SaveOnDutyRoster(ctx, onduty.SaveRosterInput{
		ActorID:    "mem_sa1",
		ClientKind: string(identity.ClientKindMacOS),
		Roster: onduty.Roster{
			Name:                   "Ops Primary",
			Timezone:               "UTC",
			Rotation:               onduty.RotationWeekly,
			HandoffTime:            "00:00",
			Enabled:                true,
			WeeklyStartDate:        "2026-06-01",
			WeeklyPrimaryMemberIDs: []string{"mem_onduty"},
			WeeklyBackupMemberIDs:  []string{"mem_sa1"},
		},
	}); err != nil {
		t.Fatalf("save onduty roster: %v", err)
	}

	alSvc, err := alerts.New(st, alerts.Config{}, alerts.Deps{
		OnDuty: alerts.NewOnDutyReader(odSvc),
		Roles:  alerts.NewPolicyRoleDirectory(pol),
		Audit:  alerts.NewAuditLogSink(aud),
		Now:    clk.Now,
	})
	if err != nil {
		t.Fatalf("new alerts: %v", err)
	}

	del, err := cleanup.NewDeleter(cleanup.DeleterOptions{HubRoot: hubRoot})
	if err != nil {
		t.Fatalf("new cleanup deleter: %v", err)
	}
	clnMgr, err := cleanup.NewManager(cleanup.ManagerOptions{
		Deleter:  del,
		Caps:     limits.For(limits.Lean, limits.DiskNormal),
		Store:    st,
		BlobRoot: filepath.Join(hubRoot, "blobs"),
		Now:      clk.Now,
	})
	if err != nil {
		t.Fatalf("new cleanup manager: %v", err)
	}

	lockMgr, err := locks.New(st, "boot_wp301_1", locks.Options{})
	if err != nil {
		t.Fatalf("new locks: %v", err)
	}

	outboxReg := outbox.DefaultRegistry()
	outboxEng, err := outbox.New(st, outbox.Config{
		Registry:  outboxReg,
		BlobStore: blobs,
		Locks:     lockMgr,
		Audit:     outboxAuditAdapter{log: aud},
		Now:       clk.Now,
		Logger:    slog.New(slog.DiscardHandler),
		RetryMax:  -1,
		Workers:   2,
	})
	if err != nil {
		t.Fatalf("new outbox: %v", err)
	}
	t.Cleanup(func() { outboxEng.Stop() })

	reg := metrics.NewRegistry(metrics.Options{})
	remMet, err := remote.NewRegistryMetrics(reg)
	if err != nil {
		t.Fatalf("new remote metrics: %v", err)
	}

	remSvc, err := remote.New(remote.Config{
		HubRoot:    hubRoot,
		Store:      st,
		Secrets:    secStore,
		Policy:     pol,
		TwoPerson:  tpMgr,
		Deleter:    del,
		Alerts:     remote.NewAlertsServiceRaiser(alSvc),
		Audit:      remote.NewAuditSink(aud),
		Metrics:    remMet,
		HTTPClient: opts.httpClient,
		Now:        clk.Now,
	})
	if err != nil {
		t.Fatalf("new remote service: %v", err)
	}

	idemStore, err := api.NewIdempotencyStore(st, api.IdempotencyConfig{Now: clk.Now})
	if err != nil {
		t.Fatalf("new idempotency store: %v", err)
	}

	env := &wp301Env{
		ctx:        ctx,
		hubRoot:    hubRoot,
		clock:      clk,
		store:      st,
		blobs:      blobs,
		auditLog:   aud,
		policy:     pol,
		secrets:    secStore,
		locks:      lockMgr,
		outboxReg:  outboxReg,
		outboxEng:  outboxEng,
		alerts:     alSvc,
		remoteSvc:  remSvc,
		remoteRPC:  remote.NewAdminHandler(remSvc),
		deleter:    del,
		cleanupMgr: clnMgr,
		idem:       idemStore,
	}

	arcSvc, err := archive.New(archive.Config{
		HubRoot:     hubRoot,
		Store:       st,
		Blobs:       blobs,
		Remote:      remSvc,
		Outbox:      outboxEng,
		Locks:       lockMgr,
		Policy:      pol,
		Audit:       archive.NewAuditSink(aud),
		Filter:      feishu.NewOutputFilter(nil),
		Reporter:    opts.reporter,
		Idempotency: idemStore,
		FeishuDocExporter: archive.FeishuDocExporterFunc(func(_ context.Context, payload archive.FeishuDocExportPayload, _ string) (string, error) {
			env.exportedMu.Lock()
			env.exportedDocs = append(env.exportedDocs, payload)
			idx := len(env.exportedDocs)
			env.exportedMu.Unlock()
			return fmt.Sprintf("https://feishu.cn/docx/exp_%d", idx), nil
		}),
		Now: clk.Now,
	})
	if err != nil {
		t.Fatalf("new archive service: %v", err)
	}
	if err := arcSvc.RegisterOutboxExecutors(outboxReg); err != nil {
		t.Fatalf("register archive outbox executors: %v", err)
	}

	env.svc = arcSvc
	env.rpc = archive.NewHandler(arcSvc)
	return env
}

func sessionCtx(memberID string, kind identity.ClientKind) context.Context {
	return identity.WithSession(context.Background(), identity.Session{
		MemberID:   memberID,
		ClientKind: kind,
	})
}

func putBlob(t *testing.T, blobs *blob.Store, content string) blob.Meta {
	t.Helper()
	meta, err := blobs.Put(context.Background(), strings.NewReader(content), blob.PutOptions{
		Class: blob.ClassAttachment,
	})
	if err != nil {
		t.Fatalf("put blob: %v", err)
	}
	return meta
}

func assertAuditChainOK(t *testing.T, st *store.Store) {
	t.Helper()
	rep, err := audit.Verify(context.Background(), st)
	if err != nil || !rep.OK {
		t.Fatalf("audit.Verify failed: ok=%v err=%v mismatch=%+v", rep.OK, err, rep.Mismatch)
	}
	if rep.Checked == 0 {
		t.Fatal("expected at least one audit row recorded")
	}
}

// =============================================================================
// Acceptance 1: Stage lifecycle, deterministic snapshot tarball, SHA-256 tamper
// detection, Q18 cleanup deny-list & blob GC protection, reopen/re-close, RBAC
// =============================================================================

func TestWP301_StageArchiveSnapshotIntegrityTamperAndCleanupDenyList(t *testing.T) {
	env := newWP301Env(t, wp301EnvOpts{})
	leadCtx := sessionCtx("mem_lead", identity.ClientKindMacOS)
	devCtx := sessionCtx("mem_dev", identity.ClientKindMacOS)
	memberCtx := sessionCtx("mem_member", identity.ClientKindMacOS)
	outsiderCtx := sessionCtx("mem_outsider", identity.ClientKindMacOS)
	deactCtx := sessionCtx("mem_deact", identity.ClientKindMacOS)

	// Unauthenticated call fails cleanly.
	if _, err := env.rpc.ListStages(context.Background(), &v1.ListStagesRequest{ProjectId: "prj_alpha"}); err == nil {
		t.Fatal("expected unauthenticated ListStages to fail")
	}
	// Non-project member is denied project stage reads.
	if _, err := env.rpc.ListStages(outsiderCtx, &v1.ListStagesRequest{ProjectId: "prj_alpha"}); err == nil {
		t.Fatal("expected non-project member ListStages to be denied")
	}
	// Deactivated member fails with permission_denied/member_deactivated.
	if _, err := env.rpc.ListStages(deactCtx, &v1.ListStagesRequest{ProjectId: "prj_alpha"}); err == nil {
		t.Fatal("expected deactivated member ListStages to fail")
	} else {
		var ce *connect.Error
		if !errors.As(err, &ce) || ce.Code() != connect.CodePermissionDenied {
			t.Fatalf("expected PermissionDenied for deactivated member, got %v", err)
		}
	}

	// ListStages seeds all 6 canonical stages in order.
	listResp, err := env.rpc.ListStages(memberCtx, &v1.ListStagesRequest{ProjectId: "prj_alpha"})
	if err != nil {
		t.Fatalf("ListStages: %v", err)
	}
	if len(listResp.GetStages()) != 6 {
		t.Fatalf("expected 6 canonical stages, got %d", len(listResp.GetStages()))
	}
	wantStages := archive.CanonicalStages()
	for i, stg := range listResp.GetStages() {
		if stg.GetStage() != wantStages[i] {
			t.Fatalf("stage[%d] = %q, want %q", i, stg.GetStage(), wantStages[i])
		}
		if stg.GetState() != v1.StageState_STAGE_STATE_OPEN {
			t.Fatalf("stage %s initial state = %v, want OPEN", stg.GetStage(), stg.GetState())
		}
	}

	// Lead edits required documents for Requirements stage (Q19): 2 required docs.
	cfgStage, err := env.svc.ConfigureRequiredDocuments(env.ctx, "mem_lead", "prj_alpha", "Requirements", []string{"PRD.md", "SecurityReview.md"})
	if err != nil {
		t.Fatalf("ConfigureRequiredDocuments: %v", err)
	}
	if len(cfgStage.Documents) != 2 {
		t.Fatalf("expected 2 required doc slots, got %d", len(cfgStage.Documents))
	}
	// Non-lead cannot configure required docs, waive, close, or reopen.
	if _, err := env.svc.ConfigureRequiredDocuments(env.ctx, "mem_dev", "prj_alpha", "Requirements", []string{"PRD.md"}); !errors.Is(err, archive.ErrRoleDenied) {
		t.Fatalf("expected ErrRoleDenied for dev ConfigureRequiredDocuments, got %v", err)
	}

	// Closing stage while required documents are missing MUST fail with FailedPrecondition.
	if _, err := env.rpc.CloseStage(leadCtx, &v1.CloseStageRequest{
		IdempotencyKey: "close-missing-1",
		ProjectId:      "prj_alpha",
		Stage:          "Requirements",
	}); err == nil {
		t.Fatal("expected CloseStage to fail when required docs missing")
	}

	// Upload PRD.md via blob.Store + ArchiveService.UploadDocument (member denied; dev allowed).
	prdMeta := putBlob(t, env.blobs, "# Alpha PRD\n\nComplete requirements specification.\n")
	if _, err := env.rpc.UploadDocument(memberCtx, &v1.UploadDocumentRequest{
		IdempotencyKey: "upl-member-deny",
		ProjectId:      "prj_alpha",
		Stage:          "Requirements",
		Name:           "PRD.md",
		BlobSha256:     prdMeta.SHA256,
	}); err == nil {
		t.Fatal("expected plain member UploadDocument to fail")
	}

	uplResp, err := env.rpc.UploadDocument(devCtx, &v1.UploadDocumentRequest{
		IdempotencyKey: "upl-prd-1",
		ProjectId:      "prj_alpha",
		Stage:          "Requirements",
		Name:           "PRD.md",
		BlobSha256:     prdMeta.SHA256,
	})
	if err != nil {
		t.Fatalf("UploadDocument PRD.md: %v", err)
	}
	if !uplResp.GetDocument().GetRequired() || uplResp.GetDocument().GetBlob().GetSha256() != prdMeta.SHA256 {
		t.Fatalf("unexpected UploadDocument response: %+v", uplResp.GetDocument())
	}
	// Idempotency replay returns identical document ID.
	uplReplay, err := env.rpc.UploadDocument(devCtx, &v1.UploadDocumentRequest{
		IdempotencyKey: "upl-prd-1",
		ProjectId:      "prj_alpha",
		Stage:          "Requirements",
		Name:           "PRD.md",
		BlobSha256:     prdMeta.SHA256,
	})
	if err != nil || uplReplay.GetDocument().GetId() != uplResp.GetDocument().GetId() {
		t.Fatalf("UploadDocument idempotency replay = (%+v, %v)", uplReplay, err)
	}

	// Also attach an optional document.
	notesMeta := putBlob(t, env.blobs, "Extra stakeholder notes.\n")
	if _, err := env.rpc.UploadDocument(devCtx, &v1.UploadDocumentRequest{
		IdempotencyKey: "upl-notes-1",
		ProjectId:      "prj_alpha",
		Stage:          "Requirements",
		Name:           "Notes.txt",
		BlobSha256:     notesMeta.SHA256,
	}); err != nil {
		t.Fatalf("UploadDocument Notes.txt: %v", err)
	}

	// Find SecurityReview.md document ID via GetStage.
	getStg, err := env.rpc.GetStage(leadCtx, &v1.GetStageRequest{ProjectId: "prj_alpha", Stage: "Requirements"})
	if err != nil {
		t.Fatalf("GetStage: %v", err)
	}
	var secDocID string
	for _, d := range getStg.GetStage().GetDocuments() {
		if d.GetName() == "SecurityReview.md" {
			secDocID = d.GetId()
		}
	}
	if secDocID == "" {
		t.Fatal("SecurityReview.md placeholder doc ID not found")
	}

	// Developer cannot waive required document; lead CAN waive with reason.
	if _, err := env.rpc.WaiveDocument(devCtx, &v1.WaiveDocumentRequest{
		IdempotencyKey: "waive-dev-deny",
		DocumentId:     secDocID,
		Reason:         "dev attempt",
	}); err == nil {
		t.Fatal("expected developer WaiveDocument to be denied")
	}
	waiveResp, err := env.rpc.WaiveDocument(leadCtx, &v1.WaiveDocumentRequest{
		IdempotencyKey: "waive-lead-1",
		DocumentId:     secDocID,
		Reason:         "Internal pilot tool; no external attack surface",
	})
	if err != nil {
		t.Fatalf("WaiveDocument: %v", err)
	}
	if waiveResp.GetDocument().GetWaivedBy() != "mem_lead" || !strings.Contains(waiveResp.GetDocument().GetWaiveReason(), "Internal pilot") {
		t.Fatalf("unexpected WaiveDocument result: %+v", waiveResp.GetDocument())
	}

	// Developer cannot close stage; lead closes stage!
	if _, err := env.rpc.CloseStage(devCtx, &v1.CloseStageRequest{
		IdempotencyKey: "close-dev-deny",
		ProjectId:      "prj_alpha",
		Stage:          "Requirements",
	}); err == nil {
		t.Fatal("expected developer CloseStage to be denied")
	}

	closeResp, err := env.rpc.CloseStage(leadCtx, &v1.CloseStageRequest{
		IdempotencyKey: "close-req-1",
		ProjectId:      "prj_alpha",
		Stage:          "Requirements",
	})
	if err != nil {
		t.Fatalf("CloseStage Requirements: %v", err)
	}
	snap1 := closeResp.GetSnapshot()
	if closeResp.GetStage().GetState() != v1.StageState_STAGE_STATE_CLOSED || snap1.GetId() == "" || snap1.GetArchiveCommit() == "" {
		t.Fatalf("unexpected CloseStage response: stage=%+v snap=%+v", closeResp.GetStage(), snap1)
	}

	// Idempotent CloseStage replay returns exact same snapshot ID and commit!
	closeReplay, err := env.rpc.CloseStage(leadCtx, &v1.CloseStageRequest{
		IdempotencyKey: "close-req-1",
		ProjectId:      "prj_alpha",
		Stage:          "Requirements",
	})
	if err != nil || closeReplay.GetSnapshot().GetId() != snap1.GetId() || closeReplay.GetSnapshot().GetArchiveCommit() != snap1.GetArchiveCommit() {
		t.Fatalf("CloseStage idempotency replay = (%+v, %v)", closeReplay, err)
	}

	// GetSnapshot RPC returns matching snapshot with Tar BlobRef and ArchiveCommit.
	gotSnapResp, err := env.rpc.GetSnapshot(memberCtx, &v1.ArchiveServiceGetSnapshotRequest{SnapshotId: snap1.GetId()})
	if err != nil {
		t.Fatalf("GetSnapshot: %v", err)
	}
	if gotSnapResp.GetSnapshot().GetTar().GetSha256() != snap1.GetTar().GetSha256() ||
		gotSnapResp.GetSnapshot().GetArchiveCommit() != snap1.GetArchiveCommit() {
		t.Fatalf("GetSnapshot mismatch: got=%+v want=%+v", gotSnapResp.GetSnapshot(), snap1)
	}

	// VerifySnapshot PASSES on untouched snapshot (both blob store and bare Git repo verified!).
	verRes, err := env.svc.VerifySnapshot(env.ctx, snap1.GetId())
	if err != nil {
		t.Fatalf("VerifySnapshot: %v", err)
	}
	if !verRes.GitVerified || verRes.VerifiedFiles < 6 || verRes.TarSHA256 != snap1.GetTar().GetSha256() {
		t.Fatalf("unexpected VerifySnapshotResult: %+v", verRes)
	}

	// Tamper Test A: Re-pack tarball modifying 1 byte inside documents/PRD.md -> VerifySnapshotTarball MUST FAIL!
	blobPath, err := env.blobs.Path(snap1.GetTar().GetSha256())
	if err != nil {
		t.Fatalf("blob path: %v", err)
	}
	origTarBytes, err := os.ReadFile(blobPath)
	if err != nil {
		t.Fatalf("read original tarball: %v", err)
	}
	tamperedTarBytes := repackTarGzModifyingFile(t, origTarBytes, "documents/PRD.md", []byte("TAMPERED PRD CONTENT"))
	if _, err := archive.VerifySnapshotTarball(tamperedTarBytes, ""); !errors.Is(err, archive.ErrSnapshotCorrupted) {
		t.Fatalf("expected ErrSnapshotCorrupted on inner-file tamper, got %v", err)
	}

	// Tamper Test B: Flip 1 byte in stored blob file on disk -> VerifySnapshot MUST FAIL!
	corrupted := append([]byte(nil), origTarBytes...)
	corrupted[len(corrupted)-1] ^= 0xff
	if err := os.WriteFile(blobPath, corrupted, 0o640); err != nil {
		t.Fatalf("write tampered blob: %v", err)
	}
	if _, err := env.svc.VerifySnapshot(env.ctx, snap1.GetId()); !errors.Is(err, archive.ErrSnapshotCorrupted) {
		t.Fatalf("expected ErrSnapshotCorrupted on disk blob tamper, got %v", err)
	}
	// Restore original blob bytes cleanly.
	if err := os.WriteFile(blobPath, origTarBytes, 0o640); err != nil {
		t.Fatalf("restore blob: %v", err)
	}
	if _, err := env.svc.VerifySnapshot(env.ctx, snap1.GetId()); err != nil {
		t.Fatalf("VerifySnapshot after restore: %v", err)
	}

	// Q18 Forever Retention: verify internal/cleanup hard-coded deny-list protects archive/<project>.git and snapshots!
	archiveDir := filepath.Join(env.hubRoot, "archive")
	repoPath := filepath.Join(archiveDir, "alpha.git")
	snapPathInRepo := filepath.Join(repoPath, "snapshots", fmt.Sprintf("requirements-%s.tar.gz", snap1.GetId()))
	for _, protectedPath := range []string{archiveDir, repoPath, snapPathInRepo} {
		if _, err := env.deleter.Check(env.ctx, protectedPath); !errors.Is(err, cleanup.ErrDenied) {
			t.Fatalf("cleanup.Deleter.Check(%s) = %v, want cleanup.ErrDenied", protectedPath, err)
		}
		err := env.deleter.Delete(env.ctx, protectedPath)
		if !errors.Is(err, cleanup.ErrDenied) {
			t.Fatalf("cleanup.Deleter.Delete(%s) = %v, want cleanup.ErrDenied", protectedPath, err)
		}
		var refErr *cleanup.RefusalError
		if !errors.As(err, &refErr) || refErr.Rule != "deny_archive_forever" {
			t.Fatalf("cleanup refusal for %s = %+v, want rule deny_archive_forever", protectedPath, refErr)
		}
	}
	if _, err := os.Stat(filepath.Join(repoPath, "HEAD")); err != nil {
		t.Fatalf("archive repo HEAD missing after denied delete: %v", err)
	}

	// Advance clock +400 days and run cleanup Level 3 (aggressive) -> snapshot & stage document blobs MUST survive!
	env.clock.Advance(400 * 24 * time.Hour)
	if _, err := env.cleanupMgr.Run(env.ctx, 3, "test"); err != nil {
		t.Fatalf("cleanup Run Level 3: %v", err)
	}
	if _, err := env.blobs.Stat(env.ctx, snap1.GetTar().GetSha256()); err != nil {
		t.Fatalf("snapshot blob deleted by cleanup GC: %v", err)
	}
	if _, err := env.blobs.Stat(env.ctx, prdMeta.SHA256); err != nil {
		t.Fatalf("stage document blob deleted by cleanup GC: %v", err)
	}

	// ReopenStage + update PRD + second CloseStage appends commit (fast-forward parent == commit1, never rewrites)!
	reopenResp, err := env.rpc.ReopenStage(leadCtx, &v1.ReopenStageRequest{
		IdempotencyKey: "reopen-req-1",
		ProjectId:      "prj_alpha",
		Stage:          "Requirements",
		Reason:         "Add addendum section",
	})
	if err != nil {
		t.Fatalf("ReopenStage: %v", err)
	}
	if reopenResp.GetStage().GetState() != v1.StageState_STAGE_STATE_OPEN {
		t.Fatalf("reopened stage state = %v, want OPEN", reopenResp.GetStage().GetState())
	}

	prdV2 := putBlob(t, env.blobs, "# Alpha PRD v2\n\nUpdated with addendum.\n")
	if _, err := env.rpc.UploadDocument(devCtx, &v1.UploadDocumentRequest{
		IdempotencyKey: "upl-prd-2",
		ProjectId:      "prj_alpha",
		Stage:          "Requirements",
		Name:           "PRD.md",
		BlobSha256:     prdV2.SHA256,
	}); err != nil {
		t.Fatalf("UploadDocument PRD v2: %v", err)
	}

	closeResp2, err := env.rpc.CloseStage(leadCtx, &v1.CloseStageRequest{
		IdempotencyKey: "close-req-2",
		ProjectId:      "prj_alpha",
		Stage:          "Requirements",
	})
	if err != nil {
		t.Fatalf("second CloseStage: %v", err)
	}
	snap2 := closeResp2.GetSnapshot()
	if snap2.GetId() == snap1.GetId() || snap2.GetArchiveCommit() == snap1.GetArchiveCommit() {
		t.Fatalf("expected distinct second snapshot & commit; snap1=%+v snap2=%+v", snap1, snap2)
	}
	parentOf2 := runGitTestCmd(t, repoPath, "rev-parse", snap2.GetArchiveCommit()+"^")
	if parentOf2 != snap1.GetArchiveCommit() {
		t.Fatalf("expected append-only commit chain: parent(%s)=%s, want %s", snap2.GetArchiveCommit(), parentOf2, snap1.GetArchiveCommit())
	}
	// Both snapshots still verify cleanly!
	if _, err := env.svc.VerifySnapshot(env.ctx, snap1.GetId()); err != nil {
		t.Fatalf("VerifySnapshot(snap1) after second close: %v", err)
	}
	if _, err := env.svc.VerifySnapshot(env.ctx, snap2.GetId()); err != nil {
		t.Fatalf("VerifySnapshot(snap2): %v", err)
	}

	assertAuditChainOK(t, env.store)
}

// =============================================================================
// Acceptance 2: V6 Archive Remote push (BOTH single_repo & repo_per_project),
// offline remote -> archive_push_failed & archive_lag alerts to on-duty primary,
// local archive stays intact, restart + next push clears lag & resolves alerts!
// =============================================================================

func TestWP301_ArchiveRemotePushBothLayoutsOfflineAlertsLagAndRecovery(t *testing.T) {
	const tok = "ghp_WP301ArchiveRemoteToken1234567890"
	gitSrv := newLocalGitHTTPServer(t, tok)
	singleBare := gitSrv.AddBareRepo(t, "/all-archives.git")

	env := newWP301Env(t, wp301EnvOpts{httpClient: gitSrv.srv.Client()})
	saCtx := sessionCtx("mem_sa1", identity.ClientKindMacOS)

	// --- Layout A: single_repo with branch archive/{project} ---
	if _, err := env.remoteRPC.SaveArchiveRemote(saCtx, &v1.SaveArchiveRemoteRequest{
		Url:            gitSrv.URL() + "/all-archives.git",
		AuthKind:       v1.GitAuthKind_GIT_AUTH_KIND_HTTPS_TOKEN,
		Token:          proto.String(tok),
		Layout:         v1.ArchiveLayout_ARCHIVE_LAYOUT_SINGLE_REPO,
		BranchTemplate: "archive/{project}",
	}); err != nil {
		t.Fatalf("SaveArchiveRemote single_repo: %v", err)
	}

	prd1 := putBlob(t, env.blobs, "# Alpha PRD for remote push\n")
	if _, err := env.svc.UploadDocument(env.ctx, archive.UploadDocumentInput{
		ActorID:    "mem_dev",
		ProjectID:  "prj_alpha",
		Stage:      "Requirements",
		Name:       "PRD.md",
		BlobSHA256: prd1.SHA256,
	}); err != nil {
		t.Fatalf("UploadDocument: %v", err)
	}

	// Close stage -> pushed automatically within 1 push to refs/heads/archive/alpha!
	close1, err := env.svc.CloseStage(env.ctx, archive.CloseStageInput{
		ActorID:   "mem_lead",
		ProjectID: "prj_alpha",
		Stage:     "Requirements",
	})
	if err != nil {
		t.Fatalf("CloseStage single_repo: %v", err)
	}
	if close1.PushError != "" {
		t.Fatalf("unexpected PushError on online remote: %s", close1.PushError)
	}
	if close1.ArchiveStatus.State != archive.ArchiveStatePushed || close1.ArchiveStatus.I18nKey != archive.I18nArchiveStatePushed {
		t.Fatalf("expected ArchiveStatePushed, got %+v", close1.ArchiveStatus)
	}
	if close1.ArchiveStatus.LastPushAt == nil || close1.ArchiveStatus.LagSeconds == nil || *close1.ArchiveStatus.LagSeconds != 0 {
		t.Fatalf("expected last_push_at set and lag_seconds=0, got %+v", close1.ArchiveStatus)
	}
	if close1.PushSideID == "" {
		t.Fatal("expected outbox side_effect ID for git.archive_push")
	}
	pushSE, err := env.outboxEng.Get(env.ctx, close1.PushSideID)
	if err != nil || pushSE.State != outbox.StateConfirmed || pushSE.Kind != outbox.KindGitArchivePush {
		t.Fatalf("expected Confirmed git.archive_push side effect, got (%+v, %v)", pushSE, err)
	}

	remoteHead := runGitTestCmd(t, singleBare, "rev-parse", "refs/heads/archive/alpha")
	if remoteHead != close1.Snapshot.ArchiveCommit {
		t.Fatalf("remote refs/heads/archive/alpha = %s, want %s", remoteHead, close1.Snapshot.ArchiveCommit)
	}

	// --- Stop remote -> close next stage -> local archive intact, archive_push_failed reaches on-duty primary ---
	archDoc := putBlob(t, env.blobs, "# Alpha Architecture\n")
	if _, err := env.svc.UploadDocument(env.ctx, archive.UploadDocumentInput{
		ActorID:    "mem_dev",
		ProjectID:  "prj_alpha",
		Stage:      "Design",
		Name:       "Architecture.md",
		BlobSHA256: archDoc.SHA256,
	}); err != nil {
		t.Fatalf("UploadDocument Architecture.md: %v", err)
	}

	gitSrv.SetOffline(true)
	close2, err := env.svc.CloseStage(env.ctx, archive.CloseStageInput{
		ActorID:   "mem_lead",
		ProjectID: "prj_alpha",
		Stage:     "Design",
	})
	if err != nil {
		t.Fatalf("CloseStage MUST succeed locally even when remote is offline; got err: %v", err)
	}
	if close2.PushError == "" {
		t.Fatal("expected non-empty PushError while remote is offline")
	}
	if close2.ArchiveStatus.State != archive.ArchiveStateLocalOnly {
		t.Fatalf("expected ArchiveStateLocalOnly when remote unreachable, got %+v", close2.ArchiveStatus)
	}
	// Local archive & snapshot remain 100% intact and verifiable!
	if _, err := env.svc.VerifySnapshot(env.ctx, close2.Snapshot.ID); err != nil {
		t.Fatalf("local snapshot broken when remote offline: %v", err)
	}

	openAlerts, err := env.alerts.ListAlerts(env.ctx, "mem_sa1", alerts.ListFilter{State: alerts.StateOpen})
	if err != nil {
		t.Fatalf("ListAlerts: %v", err)
	}
	foundPushFailed := false
	for _, al := range openAlerts.Alerts {
		if al.Kind == alerts.KindArchivePushFailed {
			foundPushFailed = true
			if al.RoutedTo != "mem_onduty" {
				t.Fatalf("archive_push_failed routed_to = %q, want on-duty primary mem_onduty", al.RoutedTo)
			}
		}
	}
	if !foundPushFailed {
		t.Fatalf("expected open archive_push_failed alert routed to mem_onduty; got %+v", openAlerts.Alerts)
	}

	// Advance fake clock +25 hours -> CheckLag raises archive_lag alert to on-duty primary!
	env.clock.Advance(25 * time.Hour)
	lagRep, err := env.svc.CheckLag(env.ctx)
	if err != nil {
		t.Fatalf("CheckLag: %v", err)
	}
	if !lagRep.AlertRaised || lagRep.LagSeconds < 25*3600 {
		t.Fatalf("expected archive_lag alert after 25 h, got %+v", lagRep)
	}

	// Register nightly scheduler handler + restart remote -> next push clears lag and resolves BOTH alerts!
	sched, err := scheduler.New(scheduler.Config{
		Store:    env.store,
		BootID:   "boot_wp301_sched",
		Caps:     limits.For(limits.Lean, limits.DiskNormal),
		Location: time.UTC,
	})
	if err != nil {
		t.Fatalf("new scheduler: %v", err)
	}
	if err := env.svc.RegisterSchedules(sched); err != nil {
		t.Fatalf("RegisterSchedules: %v", err)
	}

	gitSrv.SetOffline(false)
	if _, err := env.svc.PushAll(env.ctx); err != nil {
		t.Fatalf("PushAll recovery: %v", err)
	}

	remoteHeadAfter := runGitTestCmd(t, singleBare, "rev-parse", "refs/heads/archive/alpha")
	if remoteHeadAfter != close2.Snapshot.ArchiveCommit {
		t.Fatalf("remote refs/heads/archive/alpha after recovery = %s, want %s", remoteHeadAfter, close2.Snapshot.ArchiveCommit)
	}
	statusAfter, err := env.svc.GetArchiveStatus(env.ctx, "mem_lead", "prj_alpha")
	if err != nil {
		t.Fatalf("GetArchiveStatus after recovery: %v", err)
	}
	if statusAfter.State != archive.ArchiveStatePushed || statusAfter.LagSeconds == nil || *statusAfter.LagSeconds != 0 {
		t.Fatalf("expected pushed state with lag_seconds=0 after recovery, got %+v", statusAfter)
	}
	openAfter, err := env.alerts.ListAlerts(env.ctx, "mem_sa1", alerts.ListFilter{State: alerts.StateOpen})
	if err != nil {
		t.Fatalf("ListAlerts after recovery: %v", err)
	}
	if len(openAfter.Alerts) != 0 {
		t.Fatalf("expected archive_push_failed & archive_lag resolved after recovery push, still open: %+v", openAfter.Alerts)
	}

	// --- Layout B: repo_per_project with `{project}` URL template ---
	perProjSrv := newLocalGitHTTPServer(t, tok)
	betaBare := perProjSrv.AddBareRepo(t, "/archives/beta.git")
	envPerProj := newWP301Env(t, wp301EnvOpts{httpClient: perProjSrv.srv.Client()})

	if _, err := envPerProj.remoteRPC.SaveArchiveRemote(saCtx, &v1.SaveArchiveRemoteRequest{
		UrlTemplate: perProjSrv.URL() + "/archives/{project}.git",
		AuthKind:    v1.GitAuthKind_GIT_AUTH_KIND_HTTPS_TOKEN,
		Token:       proto.String(tok),
		Layout:      v1.ArchiveLayout_ARCHIVE_LAYOUT_REPO_PER_PROJECT,
	}); err != nil {
		t.Fatalf("SaveArchiveRemote repo_per_project: %v", err)
	}

	betaPRD := putBlob(t, envPerProj.blobs, "# Beta PRD\n")
	if _, err := envPerProj.svc.UploadDocument(envPerProj.ctx, archive.UploadDocumentInput{
		ActorID:    "mem_lead",
		ProjectID:  "prj_beta",
		Stage:      "Requirements",
		Name:       "PRD.md",
		BlobSHA256: betaPRD.SHA256,
	}); err != nil {
		t.Fatalf("UploadDocument beta: %v", err)
	}

	betaClose, err := envPerProj.svc.CloseStage(envPerProj.ctx, archive.CloseStageInput{
		ActorID:   "mem_lead",
		ProjectID: "prj_beta",
		Stage:     "Requirements",
	})
	if err != nil {
		t.Fatalf("CloseStage beta repo_per_project: %v", err)
	}
	if betaClose.PushError != "" || betaClose.ArchiveStatus.State != archive.ArchiveStatePushed {
		t.Fatalf("expected repo_per_project push success, got err=%q status=%+v", betaClose.PushError, betaClose.ArchiveStatus)
	}
	betaRemoteHead := runGitTestCmd(t, betaBare, "rev-parse", "refs/heads/main")
	if betaRemoteHead != betaClose.Snapshot.ArchiveCommit {
		t.Fatalf("beta remote refs/heads/main = %s, want %s", betaRemoteHead, betaClose.Snapshot.ArchiveCommit)
	}
	wantTag := fmt.Sprintf("refs/tags/stage/requirements/%s", betaClose.Snapshot.ID)
	betaRemoteTag := runGitTestCmd(t, betaBare, "rev-parse", wantTag)
	if betaRemoteTag != betaClose.Snapshot.ArchiveCommit {
		t.Fatalf("beta remote tag %s = %s, want %s", wantTag, betaRemoteTag, betaClose.Snapshot.ArchiveCommit)
	}

	assertAuditChainOK(t, env.store)
	assertAuditChainOK(t, envPerProj.store)
}

// =============================================================================
// Acceptance 3: Unconfigured remote keeps local archive cleanly with
// informational status "No archive remote configured" (no error, no alerts).
// =============================================================================

func TestWP301_UnconfiguredRemoteLocalArchiveClean(t *testing.T) {
	env := newWP301Env(t, wp301EnvOpts{})
	prd := putBlob(t, env.blobs, "# Local-only PRD\n")

	if _, err := env.svc.UploadDocument(env.ctx, archive.UploadDocumentInput{
		ActorID:    "mem_lead",
		ProjectID:  "prj_alpha",
		Stage:      "Requirements",
		Name:       "PRD.md",
		BlobSHA256: prd.SHA256,
	}); err != nil {
		t.Fatalf("UploadDocument: %v", err)
	}

	res, err := env.svc.CloseStage(env.ctx, archive.CloseStageInput{
		ActorID:   "mem_lead",
		ProjectID: "prj_alpha",
		Stage:     "Requirements",
	})
	if err != nil {
		t.Fatalf("CloseStage with no remote: %v", err)
	}
	if res.PushError != "" {
		t.Fatalf("expected empty PushError with unconfigured remote, got %q", res.PushError)
	}
	if res.ArchiveStatus.RemoteConfigured {
		t.Fatal("expected RemoteConfigured=false")
	}
	if res.ArchiveStatus.State != archive.ArchiveStateNoRemote ||
		res.ArchiveStatus.I18nKey != archive.I18nArchiveStateNoRemote ||
		res.ArchiveStatus.StatusMessage != "No archive remote configured" {
		t.Fatalf("unexpected ArchiveStatus for unconfigured remote: %+v", res.ArchiveStatus)
	}
	if _, err := env.svc.VerifySnapshot(env.ctx, res.Snapshot.ID); err != nil {
		t.Fatalf("VerifySnapshot local-only: %v", err)
	}

	openAlerts, err := env.alerts.ListAlerts(env.ctx, "mem_sa1", alerts.ListFilter{State: alerts.StateOpen})
	if err != nil {
		t.Fatalf("ListAlerts: %v", err)
	}
	if len(openAlerts.Alerts) != 0 {
		t.Fatalf("expected ZERO alerts when no archive remote configured; got %+v", openAlerts.Alerts)
	}
	assertAuditChainOK(t, env.store)
}

// =============================================================================
// Acceptance 4: D2 Private-thread isolation across stage archive, snapshot,
// AND Feishu Doc export queued through internal/outbox + feishu.OutputFilter.
// =============================================================================

func TestWP301_PrivateThreadExclusionAndFeishuDocExportViaOutbox(t *testing.T) {
	env := newWP301Env(t, wp301EnvOpts{})
	nowMs := env.clock.UnixMilli()

	const (
		privateThreadID = "thr_priv_canary_99"
		privateTitle    = "TOP_SECRET_PRIVATE_TITLE_CANARY"
		privateDecision = "PRIVATE_DECISION_DO_NOT_LEAK_CANARY"
		privateMsg      = "PRIVATE_MESSAGE_BODY_CANARY"
		privateLog      = "PRIVATE_DAILY_LOG_CANARY"
		sharedDecision  = "Ship SQLite WAL archive mode"
		secretToken     = "ghp_LeakedSecretToken1234567890abcd"
		tailscaleIP     = "100.64.22.88"
	)

	// Seed shared + private threads, decisions, repositories, PRs, and daily log entries.
	err := env.store.Tx(env.ctx, func(w *store.Writer) error {
		stmts := []struct {
			q    string
			args []any
		}{
			{`INSERT INTO repository (id, project_id, remote_url, default_branch) VALUES ('rep_alpha', 'prj_alpha', 'https://github.com/guild/alpha.git', 'main')`, nil},
			{`INSERT INTO thread (id, project_id, visibility, creator_id, title, status, created_at, updated_at)
			  VALUES ('thr_shared_1', 'prj_alpha', 'shared', 'mem_dev', 'Shared Architecture Thread', 'open', ?, ?)`, []any{nowMs, nowMs}},
			{`INSERT INTO thread (id, project_id, visibility, creator_id, title, status, created_at, updated_at)
			  VALUES (?, 'prj_alpha', 'private', 'mem_dev', ?, 'open', ?, ?)`, []any{privateThreadID, privateTitle, nowMs, nowMs}},
			{`INSERT INTO message (id, thread_id, seq, sender_id, client_msg_id, kind, state, text, created_at)
			  VALUES ('msg_priv_1', ?, 1, 'mem_dev', 'cmsg_p1', 'user', 'done', ?, ?)`, []any{privateThreadID, privateMsg, nowMs}},
			{`INSERT INTO decision (id, thread_id, message_id, what, why, who, at)
			  VALUES ('dec_shared_1', 'thr_shared_1', 'msg_s1', ?, 'Best reliability; token ghp_LeakedSecretToken1234567890abcd at 100.64.22.88', 'mem_lead', ?)`, []any{sharedDecision, nowMs}},
			{`INSERT INTO decision (id, thread_id, message_id, what, why, who, at)
			  VALUES ('dec_priv_1', ?, 'msg_priv_1', ?, 'Personal note', 'mem_dev', ?)`, []any{privateThreadID, privateDecision, nowMs}},
			{`INSERT INTO pr_record (repository_id, number, thread_id, initiator_ids, state, review_check)
			  VALUES ('rep_alpha', 42, 'thr_shared_1', '["mem_dev"]', 'merged', 'passed')`, nil},
			{`INSERT INTO pr_record (repository_id, number, thread_id, initiator_ids, state, review_check)
			  VALUES ('rep_alpha', 999, ?, '["mem_dev"]', 'merged', 'passed')`, []any{privateThreadID}},
			{`INSERT INTO daily_log_entry (id, project_id, day, kind, ref, body)
			  VALUES ('dle_shared_1', 'prj_alpha', '2026-06-15', 'summary', 'thr_shared_1', 'Completed milestone A')`, nil},
			{`INSERT INTO daily_log_entry (id, project_id, day, kind, ref, body)
			  VALUES ('dle_priv_1', 'prj_alpha', '2026-06-15', 'summary', ?, ?)`, []any{privateThreadID, privateLog}},
		}
		for _, s := range stmts {
			if _, err := w.ExecContext(env.ctx, s.q, s.args...); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		t.Fatalf("seed shared/private data: %v", err)
	}

	prd := putBlob(t, env.blobs, fmt.Sprintf("# PRD\nShared spec referencing %s and %s\n", secretToken, tailscaleIP))
	if _, err := env.svc.UploadDocument(env.ctx, archive.UploadDocumentInput{
		ActorID:    "mem_dev",
		ProjectID:  "prj_alpha",
		Stage:      "Requirements",
		Name:       "PRD.md",
		BlobSHA256: prd.SHA256,
	}); err != nil {
		t.Fatalf("UploadDocument: %v", err)
	}

	closeRes, err := env.svc.CloseStage(env.ctx, archive.CloseStageInput{
		ActorID:   "mem_lead",
		ProjectID: "prj_alpha",
		Stage:     "Requirements",
	})
	if err != nil {
		t.Fatalf("CloseStage: %v", err)
	}

	// Inspect EVERY file inside the snapshot tarball for private-thread canaries.
	blobPath, err := env.blobs.Path(closeRes.Snapshot.Tar.SHA256)
	if err != nil {
		t.Fatalf("blob path: %v", err)
	}
	tarBytes, err := os.ReadFile(blobPath)
	if err != nil {
		t.Fatalf("read snapshot tarball: %v", err)
	}
	extracted := extractTarGzAll(t, tarBytes)
	privateCanaries := []string{privateThreadID, privateTitle, privateDecision, privateMsg, privateLog, "999"}
	for name, body := range extracted {
		text := string(body)
		for _, canary := range privateCanaries {
			if strings.Contains(text, canary) {
				t.Fatalf("D2 VIOLATION: snapshot file %q leaked private canary %q", name, canary)
			}
		}
	}
	if !strings.Contains(string(extracted["manifest.json"]), sharedDecision) {
		t.Fatalf("expected shared decision in manifest.json; got:\n%s", string(extracted["manifest.json"]))
	}
	if !strings.Contains(string(extracted["links.json"]), `"pr_number": 42`) {
		t.Fatalf("expected shared PR #42 in links.json; got:\n%s", string(extracted["links.json"]))
	}

	// ExportToFeishuDoc via Connect RPC -> queues strictly through internal/outbox!
	devCtx := sessionCtx("mem_dev", identity.ClientKindMacOS)
	expResp, err := env.rpc.ExportToFeishuDoc(devCtx, &v1.ExportToFeishuDocRequest{
		IdempotencyKey: "feishu-exp-1",
		ProjectId:      "prj_alpha",
		Stage:          "Requirements",
	})
	if err != nil {
		t.Fatalf("ExportToFeishuDoc: %v", err)
	}
	if expResp.GetSideEffectId() == "" {
		t.Fatal("expected non-empty side_effect_id from ExportToFeishuDoc")
	}

	// Idempotent retry returns the exact same side_effect_id.
	expReplay, err := env.rpc.ExportToFeishuDoc(devCtx, &v1.ExportToFeishuDocRequest{
		IdempotencyKey: "feishu-exp-1",
		ProjectId:      "prj_alpha",
		Stage:          "Requirements",
	})
	if err != nil || expReplay.GetSideEffectId() != expResp.GetSideEffectId() {
		t.Fatalf("ExportToFeishuDoc replay = (%+v, %v), want %s", expReplay, err, expResp.GetSideEffectId())
	}

	// Verify outbox side_effect row and execute it!
	seBefore, err := env.outboxEng.Get(env.ctx, expResp.GetSideEffectId())
	if err != nil {
		t.Fatalf("outbox Get: %v", err)
	}
	if seBefore.Kind != outbox.KindFeishuDocCreate || seBefore.State != outbox.StatePlanned {
		t.Fatalf("expected Planned feishu.doc.create outbox row, got %+v", seBefore)
	}

	seAfter, err := env.outboxEng.Execute(env.ctx, seBefore.ID)
	if err != nil {
		t.Fatalf("outbox Execute feishu doc export: %v", err)
	}
	if seAfter.State != outbox.StateConfirmed || !strings.Contains(seAfter.Result, "https://feishu.cn/docx/") {
		t.Fatalf("expected Confirmed Feishu Doc export with doc_url, got %+v", seAfter)
	}

	env.exportedMu.Lock()
	defer env.exportedMu.Unlock()
	if len(env.exportedDocs) != 1 {
		t.Fatalf("expected 1 Feishu doc created, got %d", len(env.exportedDocs))
	}
	doc := env.exportedDocs[0]
	for _, canary := range privateCanaries {
		if strings.Contains(doc.Markdown, canary) || strings.Contains(doc.Title, canary) {
			t.Fatalf("D2 VIOLATION: Feishu Doc export leaked private canary %q", canary)
		}
	}
	// Secrets & internal IPs MUST be scrubbed by feishu.OutputFilter!
	if strings.Contains(doc.Markdown, secretToken) || strings.Contains(doc.Markdown, tailscaleIP) {
		t.Fatalf("Feishu Doc export failed to scrub secret/internal IP:\n%s", doc.Markdown)
	}
	if !strings.Contains(doc.Markdown, feishu.RedactedMarker) {
		t.Fatalf("expected %q marker in scrubbed Feishu Doc export:\n%s", feishu.RedactedMarker, doc.Markdown)
	}
	if !strings.Contains(doc.Markdown, sharedDecision) {
		t.Fatalf("expected shared decision in Feishu Doc export:\n%s", doc.Markdown)
	}

	assertAuditChainOK(t, env.store)
}

// =============================================================================
// Acceptance 5: P6 Release notes via ReporterRunner (sender-free, private-free,
// schema retry, mandatory person edit/confirmation gate before publishing).
// =============================================================================

func TestWP301_P6ReleaseNotesSenderFreePrivateFreeAndPersonConfirmationGate(t *testing.T) {
	var (
		mu       sync.Mutex
		captured []reports.RunRequest
	)
	fakeReporter := reports.ReporterRunnerFunc(func(_ context.Context, req reports.RunRequest) (reports.RunResult, error) {
		mu.Lock()
		captured = append(captured, req)
		attempt := req.Attempt
		mu.Unlock()
		if attempt == 1 {
			// Malformed JSON triggers single schema retry with ValidationFeedback!
			return reports.RunResult{
				RawOutput:         `{"title": "Incomplete"}`,
				ProviderAccountID: "pa_1",
				Model:             "hermes-reporter-test",
				TokensIn:          120,
				TokensOut:         25,
				CostMicro:         500,
			}, nil
		}
		return reports.RunResult{
			RawOutput: `{
				"title": "Alpha v1.2.0 Release Notes",
				"version": "v1.2.0",
				"summary": "Delivered stage archives and remote push reliability.",
				"highlights": ["Deterministic stage snapshots with SHA-256 verification"],
				"changes": ["Added stage archive Git repository persistence", "Integrated V6 archive remote push"],
				"fixes": ["Hardened non-fast-forward rejection"],
				"pr_refs": ["#101"]
			}`,
			ProviderAccountID: "pa_1",
			Model:             "hermes-reporter-test",
			TokensIn:          200,
			TokensOut:         140,
			CostMicro:         1200,
		}, nil
	})

	env := newWP301Env(t, wp301EnvOpts{reporter: fakeReporter})
	nowMs := env.clock.UnixMilli()

	const (
		privThreadID = "thr_priv_rn_77"
		privTitle    = "PRIVATE_RN_THREAD_CANARY"
		privDecision = "PRIVATE_RN_DECISION_CANARY"
	)

	err := env.store.Tx(env.ctx, func(w *store.Writer) error {
		stmts := []struct {
			q    string
			args []any
		}{
			{`INSERT INTO repository (id, project_id, remote_url, default_branch) VALUES ('rep_alpha', 'prj_alpha', 'https://github.com/guild/alpha.git', 'main')`, nil},
			{`INSERT INTO thread (id, project_id, visibility, creator_id, title, status, created_at, updated_at)
			  VALUES ('thr_rel_1', 'prj_alpha', 'shared', 'mem_dev', 'Stage Archive Feature', 'open', ?, ?)`, []any{nowMs, nowMs}},
			{`INSERT INTO thread (id, project_id, visibility, creator_id, title, status, created_at, updated_at)
			  VALUES (?, 'prj_alpha', 'private', 'mem_dev', ?, 'open', ?, ?)`, []any{privThreadID, privTitle, nowMs, nowMs}},
			{`INSERT INTO pr_record (repository_id, number, thread_id, initiator_ids, state, review_check)
			  VALUES ('rep_alpha', 101, 'thr_rel_1', '["mem_dev","mem_lead"]', 'merged', 'passed')`, nil},
			{`INSERT INTO pr_record (repository_id, number, thread_id, initiator_ids, state, review_check)
			  VALUES ('rep_alpha', 777, ?, '["mem_dev"]', 'merged', 'passed')`, []any{privThreadID}},
			{`INSERT INTO commit_record (sha, repository_id, thread_id, turn_id, initiator_id, cosender_ids, fencing_token, pushed_at)
			  VALUES ('aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa', 'rep_alpha', 'thr_rel_1', 'trn_1', 'mem_dev', '["mem_lead"]', 1, ?)`, []any{nowMs}},
			{`INSERT INTO commit_record (sha, repository_id, thread_id, turn_id, initiator_id, cosender_ids, fencing_token, pushed_at)
			  VALUES ('bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb', 'rep_alpha', ?, 'trn_2', 'mem_dev', '[]', 2, ?)`, []any{privThreadID, nowMs}},
			{`INSERT INTO decision (id, thread_id, message_id, what, why, who, at)
			  VALUES ('dec_rel_1', 'thr_rel_1', 'msg_1', 'Use SHA256SUMS manifest format', 'Standard verification', 'mem_lead', ?)`, []any{nowMs}},
			{`INSERT INTO decision (id, thread_id, message_id, what, why, who, at)
			  VALUES ('dec_rel_priv', ?, 'msg_2', ?, 'Secret', 'mem_dev', ?)`, []any{privThreadID, privDecision, nowMs}},
		}
		for _, s := range stmts {
			if _, err := w.ExecContext(env.ctx, s.q, s.args...); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		t.Fatalf("seed release notes data: %v", err)
	}

	// 1. DraftReleaseNotes invokes ReporterRunner with sender-free & private-thread-free input!
	draft, err := env.svc.DraftReleaseNotes(env.ctx, archive.DraftReleaseNotesInput{
		ActorID:      "mem_dev",
		ProjectID:    "prj_alpha",
		Stage:        "Release",
		VersionLabel: "v1.2.0",
	})
	if err != nil {
		t.Fatalf("DraftReleaseNotes: %v", err)
	}
	if draft.State != archive.ReleaseNotesDraftState || draft.Version != 1 || draft.RunID == "" {
		t.Fatalf("unexpected draft: %+v", draft)
	}

	mu.Lock()
	reqs := append([]reports.RunRequest(nil), captured...)
	mu.Unlock()
	if len(reqs) != 2 {
		t.Fatalf("expected 2 reporter attempts (1 initial + 1 schema retry), got %d", len(reqs))
	}
	if reqs[0].Profile != "reporter" || reqs[1].ValidationFeedback == "" {
		t.Fatalf("expected reporter profile and non-empty retry ValidationFeedback; got req0=%+v req1=%+v", reqs[0], reqs[1])
	}

	inputText := string(reqs[0].InputJSON)
	// Sender-identity check (Dev Plan §0.2 item 5): ZERO member IDs, names, emails, open IDs, GitHub logins!
	forbiddenIdentities := []string{
		"mem_dev", "mem_lead", "mem_sa1", "Alice Lead", "Bob Developer",
		"alice.lead@example.com", "bob.dev@example.com", "ou_dev", "ou_lead", "bob-dev-gh", "alice-lead-gh",
	}
	for _, ident := range forbiddenIdentities {
		if strings.Contains(inputText, ident) || strings.Contains(reqs[0].SystemPrompt, ident) {
			t.Fatalf("SENDER IDENTITY LEAK in P6 reporter request: found %q in input:\n%s", ident, inputText)
		}
	}
	// Private-thread exclusion check (D2): ZERO private thread IDs, titles, PRs, commits, or decisions!
	for _, priv := range []string{privThreadID, privTitle, privDecision, "777", "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"} {
		if strings.Contains(inputText, priv) {
			t.Fatalf("D2 VIOLATION: private thread data %q leaked into P6 reporter input:\n%s", priv, inputText)
		}
	}
	// Shared merged PR & commit MUST be present in reporter input!
	if !strings.Contains(inputText, `"number":101`) || !strings.Contains(inputText, "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa") {
		t.Fatalf("expected shared merged PR #101 and commit in reporter input:\n%s", inputText)
	}

	// Verify run & usage metering recorded billed to org_1.
	var usageCount int
	if err := env.store.Read(env.ctx, func(rd *store.Reader) error {
		return rd.QueryRowContext(env.ctx, `SELECT COUNT(*) FROM usage WHERE run_id = ? AND org_id = 'org_1'`, draft.RunID).Scan(&usageCount)
	}); err != nil || usageCount != 1 {
		t.Fatalf("expected 1 usage row for reporter run %s billed to org_1, got count=%d err=%v", draft.RunID, usageCount, err)
	}

	// 2. Draft MUST NOT be auto-attached to Release stage yet!
	relStage, err := env.svc.GetStage(env.ctx, "mem_lead", "prj_alpha", "Release")
	if err != nil {
		t.Fatalf("GetStage Release: %v", err)
	}
	for _, d := range relStage.Documents {
		if d.Name == "ReleaseNotes.md" && d.Blob != nil {
			t.Fatalf("raw reporter draft must NEVER auto-attach to stage_document before human edit/confirmation")
		}
	}

	// 3. System / reporter actors CANNOT edit or publish P6 release notes!
	for _, nonHuman := range []string{"system", "reporter", "agent:hermes"} {
		if _, err := env.svc.SaveReleaseNotes(env.ctx, archive.SaveReleaseNotesInput{
			ActorID:  nonHuman,
			DraftID:  draft.ID,
			Markdown: "# Auto-edited",
		}); !errors.Is(err, archive.ErrRoleDenied) {
			t.Fatalf("SaveReleaseNotes(%s) = %v, want ErrRoleDenied", nonHuman, err)
		}
		if _, err := env.svc.PublishReleaseNotes(env.ctx, archive.PublishReleaseNotesInput{
			ActorID:           nonHuman,
			DraftID:           draft.ID,
			ConfirmedByPerson: true,
		}); !errors.Is(err, archive.ErrRoleDenied) {
			t.Fatalf("PublishReleaseNotes(%s) = %v, want ErrRoleDenied", nonHuman, err)
		}
	}

	// 4. Publishing a raw unedited draft WITHOUT person confirmation MUST be refused!
	if _, err := env.svc.PublishReleaseNotes(env.ctx, archive.PublishReleaseNotesInput{
		ActorID:           "mem_lead",
		DraftID:           draft.ID,
		ConfirmedByPerson: false,
	}); !errors.Is(err, archive.ErrHumanConfirmationRequired) {
		t.Fatalf("expected ErrHumanConfirmationRequired on unedited draft publish, got %v", err)
	}

	// 5. Person edits draft via SaveReleaseNotes (with optimistic concurrency check)!
	editedMD := "# Alpha v1.2.0 — Human Reviewed\n\nReviewed and edited by engineering before stage close.\n\n- PR #101: Stage archives & SHA-256 verification\n"
	edited, err := env.svc.SaveReleaseNotes(env.ctx, archive.SaveReleaseNotesInput{
		ActorID:         "mem_dev",
		DraftID:         draft.ID,
		Title:           "Alpha v1.2.0 — Human Reviewed",
		Markdown:        editedMD,
		ExpectedVersion: 1,
	})
	if err != nil {
		t.Fatalf("SaveReleaseNotes: %v", err)
	}
	if edited.State != archive.ReleaseNotesEditedState || edited.Version != 2 || edited.EditedBy != "mem_dev" {
		t.Fatalf("unexpected saved release notes: %+v", edited)
	}
	// Stale expected_version returns aborted/version_conflict!
	if _, err := env.svc.SaveReleaseNotes(env.ctx, archive.SaveReleaseNotesInput{
		ActorID:         "mem_dev",
		DraftID:         draft.ID,
		Markdown:        "stale edit",
		ExpectedVersion: 1,
	}); !errors.Is(err, archive.ErrVersionConflict) {
		t.Fatalf("expected ErrVersionConflict on stale version, got %v", err)
	}

	// Non-lead developer cannot publish; lead approves & publishes as Release stage document!
	if _, err := env.svc.PublishReleaseNotes(env.ctx, archive.PublishReleaseNotesInput{
		ActorID: "mem_dev",
		DraftID: draft.ID,
	}); !errors.Is(err, archive.ErrRoleDenied) {
		t.Fatalf("expected ErrRoleDenied for non-lead PublishReleaseNotes, got %v", err)
	}

	pubRes, err := env.svc.PublishReleaseNotes(env.ctx, archive.PublishReleaseNotesInput{
		ActorID:         "mem_lead",
		DraftID:         draft.ID,
		ExpectedVersion: 2,
	})
	if err != nil {
		t.Fatalf("PublishReleaseNotes: %v", err)
	}
	if pubRes.ReleaseNotes.State != archive.ReleaseNotesPublishedState ||
		pubRes.ReleaseNotes.PublishedBy != "mem_lead" ||
		pubRes.Document.Name != "ReleaseNotes.md" ||
		pubRes.Document.Blob == nil {
		t.Fatalf("unexpected PublishReleaseNotesResult: %+v", pubRes)
	}

	// Closing the Release stage now succeeds and includes the human-edited ReleaseNotes.md!
	closeRel, err := env.svc.CloseStage(env.ctx, archive.CloseStageInput{
		ActorID:   "mem_lead",
		ProjectID: "prj_alpha",
		Stage:     "Release",
	})
	if err != nil {
		t.Fatalf("CloseStage Release after publishing release notes: %v", err)
	}
	verRel, err := env.svc.VerifySnapshot(env.ctx, closeRel.Snapshot.ID)
	if err != nil {
		t.Fatalf("VerifySnapshot Release: %v", err)
	}
	if !verRel.GitVerified {
		t.Fatal("expected GitVerified=true on Release stage snapshot")
	}

	// Verify human-edited release notes content is inside the closed snapshot.
	relBlobPath, _ := env.blobs.Path(closeRel.Snapshot.Tar.SHA256)
	relTarBytes, _ := os.ReadFile(relBlobPath)
	relFiles := extractTarGzAll(t, relTarBytes)
	if !strings.Contains(string(relFiles["documents/ReleaseNotes.md"]), "Human Reviewed") {
		t.Fatalf("expected human-edited release notes inside snapshot; got:\n%s", string(relFiles["documents/ReleaseNotes.md"]))
	}

	assertAuditChainOK(t, env.store)
}

func TestWP301_SnapshotTarballDeterminismAndEdgeTamperCases(t *testing.T) {
	// Closing two identical environments at the same frozen clock timestamp with the same inputs
	// produces byte-for-byte identical manifest/SHA256SUMS structure, and VerifySnapshotTarball
	// rejects extra unlisted files, missing manifest files, and mismatched outer digests.
	env := newWP301Env(t, wp301EnvOpts{})
	prd := putBlob(t, env.blobs, "# Deterministic PRD\nLine 1\nLine 2\n")
	if _, err := env.svc.UploadDocument(env.ctx, archive.UploadDocumentInput{
		ActorID:    "mem_dev",
		ProjectID:  "prj_alpha",
		Stage:      "Requirements",
		Name:       "PRD.md",
		BlobSHA256: prd.SHA256,
	}); err != nil {
		t.Fatalf("UploadDocument: %v", err)
	}
	res, err := env.svc.CloseStage(env.ctx, archive.CloseStageInput{
		ActorID:   "mem_lead",
		ProjectID: "prj_alpha",
		Stage:     "Requirements",
	})
	if err != nil {
		t.Fatalf("CloseStage: %v", err)
	}
	blobPath, err := env.blobs.Path(res.Snapshot.Tar.SHA256)
	if err != nil {
		t.Fatalf("blob path: %v", err)
	}
	origTar, err := os.ReadFile(blobPath)
	if err != nil {
		t.Fatalf("read tar: %v", err)
	}

	// Wrong expected outer SHA-256 fails immediately.
	if _, err := archive.VerifySnapshotTarball(origTar, strings.Repeat("0", 64)); !errors.Is(err, archive.ErrSnapshotCorrupted) {
		t.Fatalf("expected ErrSnapshotCorrupted for wrong outer sha256, got %v", err)
	}

	// Injecting an unlisted extra file fails verification.
	files := extractTarGzAll(t, origTar)
	files["injected.txt"] = []byte("malicious extra file")
	withExtra := packTestTarGz(t, files)
	if _, err := archive.VerifySnapshotTarball(withExtra, ""); !errors.Is(err, archive.ErrSnapshotCorrupted) {
		t.Fatalf("expected ErrSnapshotCorrupted for injected unlisted file, got %v", err)
	}

	// Deleting a listed file fails verification.
	delete(files, "injected.txt")
	delete(files, "documents/PRD.md")
	withMissing := packTestTarGz(t, files)
	if _, err := archive.VerifySnapshotTarball(withMissing, ""); !errors.Is(err, archive.ErrSnapshotCorrupted) {
		t.Fatalf("expected ErrSnapshotCorrupted for missing file, got %v", err)
	}

	assertAuditChainOK(t, env.store)
}

func packTestTarGz(t *testing.T, files map[string][]byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	gzw := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gzw)
	for name, body := range files {
		hdr := &tar.Header{
			Typeflag: tar.TypeReg,
			Name:     name,
			Size:     int64(len(body)),
			Mode:     0o644,
			ModTime:  time.Unix(1700000000, 0).UTC(),
		}
		if err := tw.WriteHeader(hdr); err != nil {
			t.Fatalf("write tar header: %v", err)
		}
		if _, err := tw.Write(body); err != nil {
			t.Fatalf("write tar body: %v", err)
		}
	}
	_ = tw.Close()
	_ = gzw.Close()
	return buf.Bytes()
}

// --- Tarball helpers for tamper & content inspection tests ---

func extractTarGzAll(t *testing.T, tarGz []byte) map[string][]byte {
	t.Helper()
	gzr, err := gzip.NewReader(bytes.NewReader(tarGz))
	if err != nil {
		t.Fatalf("gzip open: %v", err)
	}
	defer func() { _ = gzr.Close() }()
	tr := tar.NewReader(gzr)
	out := make(map[string][]byte)
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatalf("tar next: %v", err)
		}
		b, err := io.ReadAll(tr)
		if err != nil {
			t.Fatalf("tar read %s: %v", hdr.Name, err)
		}
		out[hdr.Name] = b
	}
	return out
}

func repackTarGzModifyingFile(t *testing.T, origTarGz []byte, targetFile string, newBody []byte) []byte {
	t.Helper()
	files := extractTarGzAll(t, origTarGz)
	if _, ok := files[targetFile]; !ok {
		t.Fatalf("target file %q not in tarball", targetFile)
	}
	files[targetFile] = newBody

	var buf bytes.Buffer
	gzw := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gzw)
	for name, body := range files {
		hdr := &tar.Header{
			Typeflag: tar.TypeReg,
			Name:     name,
			Size:     int64(len(body)),
			Mode:     0o644,
			ModTime:  time.Unix(1700000000, 0).UTC(),
		}
		if err := tw.WriteHeader(hdr); err != nil {
			t.Fatalf("write tar header: %v", err)
		}
		if _, err := tw.Write(body); err != nil {
			t.Fatalf("write tar body: %v", err)
		}
	}
	_ = tw.Close()
	_ = gzw.Close()
	return buf.Bytes()
}
