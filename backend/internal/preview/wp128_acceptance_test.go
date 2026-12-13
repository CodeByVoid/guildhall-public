package preview_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	connect "connectrpc.com/connect/v2"

	"github.com/CodeByVoid/guildhall/backend/internal/api"
	"github.com/CodeByVoid/guildhall/backend/internal/audit"
	"github.com/CodeByVoid/guildhall/backend/internal/blob"
	"github.com/CodeByVoid/guildhall/backend/internal/buildq"
	"github.com/CodeByVoid/guildhall/backend/internal/identity"
	"github.com/CodeByVoid/guildhall/backend/internal/limits"
	"github.com/CodeByVoid/guildhall/backend/internal/preview"
	"github.com/CodeByVoid/guildhall/backend/internal/store"
	"github.com/CodeByVoid/guildhall/backend/internal/testkit"
)

type stubTokenVerifier struct {
	tokens map[string]identity.Session
}

func (v stubTokenVerifier) VerifyAccessToken(_ context.Context, rawToken string) (identity.Session, error) {
	if sess, ok := v.tokens[rawToken]; ok {
		return sess, nil
	}
	return identity.Session{}, &identity.Error{
		Code:    identity.CodeUnauthenticated,
		Reason:  identity.ReasonTokenExpired,
		Message: "invalid token",
	}
}

type fakeBranches struct {
	mu     sync.RWMutex
	states map[string]preview.BranchState
}

func newFakeBranches() *fakeBranches {
	return &fakeBranches{states: make(map[string]preview.BranchState)}
}

func (b *fakeBranches) Set(threadID string, st preview.BranchState) {
	b.mu.Lock()
	b.states[threadID] = st
	b.mu.Unlock()
}

func (b *fakeBranches) BranchState(_ context.Context, threadID, _ string) (preview.BranchState, error) {
	b.mu.RLock()
	st, ok := b.states[threadID]
	b.mu.RUnlock()
	if !ok {
		return preview.BranchState{Known: false}, nil
	}
	return st, nil
}

type previewHarness struct {
	t        *testing.T
	ctx      context.Context
	clock    *testkit.FakeClock
	store    *store.Store
	blobs    *blob.Store
	audit    *audit.Log
	queue    *buildq.Queue
	branches *fakeBranches
	verifier stubTokenVerifier
	svc      *preview.Service
	httpH    *preview.HTTPHandler
	rpcH     *preview.RPCHandler
}

func newPreviewHarness(t *testing.T, diskClass limits.DiskClass) *previewHarness {
	t.Helper()
	ctx := context.Background()
	start := time.Date(2026, 12, 13, 10, 0, 0, 0, time.UTC)
	clk := testkit.NewClock(start)

	tmp := t.TempDir()
	sizes, err := store.SizesForProfile(string(limits.Lean))
	if err != nil {
		t.Fatalf("SizesForProfile: %v", err)
	}
	st, err := store.Open(ctx, store.Options{
		Path: filepath.Join(tmp, "preview.sqlite"),
		Now:  clk.Now,
	}.WithSizes(sizes))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	blobSt, err := blob.Open(st, blob.Config{
		Root: filepath.Join(tmp, "blobs"),
		Now:  clk.Now,
	})
	if err != nil {
		t.Fatalf("open blob store: %v", err)
	}

	auditLog, err := audit.Open(st, audit.Options{
		Dir:          filepath.Join(tmp, "audit"),
		SegmentFsync: -1,
		Now:          clk.Now,
	})
	if err != nil {
		t.Fatalf("open audit log: %v", err)
	}
	t.Cleanup(func() { _ = auditLog.Close() })

	caps := limits.For(limits.Lean, diskClass)
	q, err := buildq.New(ctx, buildq.Config{
		Caps:   caps,
		LogDir: filepath.Join(tmp, "build-logs"),
		BootID: "boot_wp128",
	}, buildq.Deps{
		Store: st,
		Blobs: blobSt,
		Now:   clk.Now,
	})
	if err != nil {
		t.Fatalf("new buildq: %v", err)
	}
	t.Cleanup(func() { _ = q.Close() })

	br := newFakeBranches()
	verifier := stubTokenVerifier{
		tokens: map[string]identity.Session{
			"tok_alice": {MemberID: "mem_alice", DeviceID: "dev_alice"},
			"tok_bob":   {MemberID: "mem_bob", DeviceID: "dev_bob"},
			"tok_owner": {MemberID: "mem_owner", DeviceID: "dev_owner"},
		},
	}

	svc, err := preview.New(preview.Config{
		Caps: caps,
	}, preview.Deps{
		Store:      st,
		Blobs:      blobSt,
		BuildQueue: q,
		Branches:   br,
		Audit:      preview.NewAuditSink(auditLog),
		Now:        clk.Now,
	})
	if err != nil {
		t.Fatalf("new preview service: %v", err)
	}
	httpH, err := preview.NewHTTPHandler(svc, preview.HTTPConfig{
		Verifier: verifier,
	})
	if err != nil {
		t.Fatalf("new preview http handler: %v", err)
	}
	rpcH := preview.NewRPCHandler(svc, verifier)

	h := &previewHarness{
		t:        t,
		ctx:      ctx,
		clock:    clk,
		store:    st,
		blobs:    blobSt,
		audit:    auditLog,
		queue:    q,
		branches: br,
		verifier: verifier,
		svc:      svc,
		httpH:    httpH,
		rpcH:     rpcH,
	}
	h.seedFixtures()
	return h
}

func (h *previewHarness) seedFixtures() {
	h.t.Helper()
	nowMs := h.clock.Now().UTC().UnixMilli()
	err := h.store.Tx(h.ctx, func(w *store.Writer) error {
		stmts := []struct {
			q    string
			args []any
		}{
			{`INSERT INTO organization (id, name, kind, created_at) VALUES ('org_1', 'Guild Org', 'company', ?)`, []any{nowMs}},
			{`INSERT INTO member (id, feishu_open_id, name, language, status) VALUES ('mem_alice', 'ou_alice', 'Alice', 'en', 'active')`, nil},
			{`INSERT INTO member (id, feishu_open_id, name, language, status) VALUES ('mem_bob', 'ou_bob', 'Bob', 'en', 'active')`, nil},
			{`INSERT INTO member (id, feishu_open_id, name, language, status) VALUES ('mem_owner', 'ou_owner', 'Owner', 'en', 'active')`, nil},
			{`INSERT INTO role_grant (member_id, role, scope, granted_by, at) VALUES ('mem_owner', 'super_admin', 'all', 'system', ?)`, []any{nowMs}},
			{`INSERT INTO project (id, org_id, name, stage, default_backend, created_at) VALUES ('prj_web', 'org_1', 'Web Portal', 'Development', 'hermes', ?)`, []any{nowMs}},
			{`INSERT INTO thread (id, project_id, visibility, creator_id, title, status, branch, last_seq, created_at, updated_at)
			  VALUES ('thr_shared', 'prj_web', 'shared', 'mem_alice', 'Landing page redesign', 'idle', 'feat/landing', 1, ?, ?)`, []any{nowMs, nowMs}},
			{`INSERT INTO thread (id, project_id, visibility, creator_id, title, status, branch, last_seq, created_at, updated_at)
			  VALUES ('thr_private', NULL, 'private', 'mem_alice', 'Private scratch prototype', 'idle', 'scratch/private', 1, ?, ?)`, []any{nowMs, nowMs}},
		}
		for _, s := range stmts {
			if _, err := w.ExecContext(h.ctx, s.q, s.args...); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		h.t.Fatalf("seed fixtures: %v", err)
	}
}

func (h *previewHarness) blobRefs(sha string) int64 {
	h.t.Helper()
	var refs int64
	if err := h.store.Read(h.ctx, func(r *store.Reader) error {
		return r.QueryRowContext(h.ctx, `SELECT refs FROM blob WHERE sha256 = ?`, sha).Scan(&refs)
	}); err != nil {
		h.t.Fatalf("query blob refs %s: %v", sha, err)
	}
	return refs
}

func TestWP128_PreviewBuildServeAuthAndPrivateThreadIsolation(t *testing.T) {
	h := newPreviewHarness(t, limits.DiskNormal)

	// 1. Submit `package-preview` job via real buildq at `background` priority.
	job, err := h.svc.SubmitPreviewBuild(h.ctx, preview.SubmitPreviewInput{
		IdempotencyKey: "prev-build-1",
		ActorID:        "mem_alice",
		ThreadID:       "thr_shared",
		ProjectID:      "prj_web",
		Branch:         "feat/landing",
		CommitSHA:      "abc1234deadbeef",
		Cmd:            "pnpm build:preview",
	})
	if err != nil {
		t.Fatalf("SubmitPreviewBuild: %v", err)
	}
	if job.Kind != buildq.KindPackagePreview {
		t.Fatalf("job.Kind = %q, want %q", job.Kind, buildq.KindPackagePreview)
	}
	if job.Priority != buildq.PriorityBackground {
		t.Fatalf("job.Priority = %q, want %q", job.Priority, buildq.PriorityBackground)
	}

	// While job is queued/building, GetPreview reports StatusBuilding.
	aliceCtx := identity.WithSession(h.ctx, identity.Session{MemberID: "mem_alice", DeviceID: "dev_alice"})
	buildingResp, err := h.rpcH.GetPreview(aliceCtx, &preview.GetPreviewRequest{ThreadID: "thr_shared"})
	if err != nil {
		t.Fatalf("GetPreview while building: %v", err)
	}
	if buildingResp.Status != preview.StatusBuilding || buildingResp.JobID != job.ID {
		t.Fatalf("GetPreview building = %+v, want building/%s", buildingResp, job.ID)
	}

	// Simulate runner completing the build and publishing static web artifacts into internal/blob.
	claimed, err := h.queue.TryClaimHub(h.ctx, "hub-runner-1")
	if err != nil || claimed == nil || claimed.JobID != job.ID {
		t.Fatalf("TryClaimHub = (%+v, %v), want %s", claimed, err, job.ID)
	}
	if _, err := h.queue.Finish(h.ctx, job.ID, buildq.FinishReport{
		State:    buildq.StateSucceeded,
		ExitCode: 0,
		Summary:  "vite build succeeded",
	}); err != nil {
		t.Fatalf("Finish build job: %v", err)
	}

	htmlBody := `<!doctype html><html><head><link rel="stylesheet" href="styles.css"></head><body><h1>Guild Preview</h1><script src="assets/app.js"></script></body></html>`
	jsBody := `console.log("hello preview");`
	cssBody := `body { color: #111; }`

	pubInfo, err := h.svc.PublishFiles(h.ctx, preview.PublishPreviewInput{
		ThreadID:  "thr_shared",
		ProjectID: "prj_web",
		JobID:     job.ID,
		ActorID:   "mem_alice",
		Branch:    "feat/landing",
		CommitSHA: "abc1234deadbeef",
		Files: []preview.PublishFile{
			{Path: "index.html", Data: []byte(htmlBody)},
			{Path: "assets/app.js", Data: []byte(jsBody)},
			{Path: "styles.css", Data: []byte(cssBody)},
		},
	})
	if err != nil {
		t.Fatalf("PublishFiles: %v", err)
	}
	if pubInfo.Status != preview.StatusReady || pubInfo.URL != "/preview/thr_shared/" || pubInfo.FileCount != 3 {
		t.Fatalf("PublishFiles info = %+v", pubInfo)
	}
	if pubInfo.ExpiresAt != nil {
		t.Fatalf("open branch preview should have nil ExpiresAt, got %v", *pubInfo.ExpiresAt)
	}

	// 2. Connect RPC GetPreview via both direct handler and HTTP Connect JSON endpoint.
	bobCtx := identity.WithSession(h.ctx, identity.Session{MemberID: "mem_bob", DeviceID: "dev_bob"})
	rpcResp, err := h.rpcH.GetPreview(bobCtx, &preview.GetPreviewRequest{ThreadID: "thr_shared"})
	if err != nil {
		t.Fatalf("GetPreview RPC: %v", err)
	}
	if rpcResp.URL != "/preview/thr_shared/" || rpcResp.CommitSHA != "abc1234deadbeef" ||
		rpcResp.Status != preview.StatusReady || rpcResp.ExpiresAt != nil || rpcResp.RetentionDays != 7 {
		t.Fatalf("GetPreview RPC mismatch: %+v", rpcResp)
	}

	procPath, rpcHTTP := h.rpcH.Handler()
	if procPath != preview.ProcedureGetPreview {
		t.Fatalf("procedure path = %q, want %q", procPath, preview.ProcedureGetPreview)
	}
	rpcReq := httptest.NewRequest(http.MethodPost, procPath, bytes.NewBufferString(`{"thread_id":"thr_shared"}`))
	rpcReq.Header.Set("Authorization", "Bearer tok_bob")
	rpcReq.Header.Set("Content-Type", "application/json")
	rpcRec := httptest.NewRecorder()
	rpcHTTP.ServeHTTP(rpcRec, rpcReq)
	if rpcRec.Code != http.StatusOK {
		t.Fatalf("Connect HTTP GetPreview status=%d body=%s", rpcRec.Code, rpcRec.Body.String())
	}
	var decodedRPC preview.GetPreviewResponse
	if err := json.Unmarshal(rpcRec.Body.Bytes(), &decodedRPC); err != nil {
		t.Fatalf("decode GetPreview response: %v", err)
	}
	if decodedRPC.URL != "/preview/thr_shared/" || decodedRPC.CommitSHA != "abc1234deadbeef" || decodedRPC.Status != preview.StatusReady {
		t.Fatalf("Connect HTTP GetPreview decoded=%+v", decodedRPC)
	}

	// 3. Authenticated member opens `/preview/<thread>/`, `/preview/<thread>/index.html`, and nested assets.
	for _, tc := range []struct {
		url      string
		wantBody string
		wantCT   string
	}{
		{"/preview/thr_shared/", htmlBody, "text/html"},
		{"/preview/thr_shared/index.html", htmlBody, "text/html"},
		{"/preview/thr_shared/assets/app.js", jsBody, "text/javascript"},
		{"/preview/thr_shared/styles.css", cssBody, "text/css"},
	} {
		req := httptest.NewRequest(http.MethodGet, tc.url, nil)
		req.Header.Set("Authorization", "Bearer tok_bob")
		rec := httptest.NewRecorder()
		h.httpH.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("GET %s status=%d body=%s", tc.url, rec.Code, rec.Body.String())
		}
		if rec.Body.String() != tc.wantBody {
			t.Fatalf("GET %s body=%q, want %q", tc.url, rec.Body.String(), tc.wantBody)
		}
		if !strings.Contains(rec.Header().Get("Content-Type"), tc.wantCT) {
			t.Fatalf("GET %s Content-Type=%q, want substring %q", tc.url, rec.Header().Get("Content-Type"), tc.wantCT)
		}
		csp := rec.Header().Get("Content-Security-Policy")
		if !strings.Contains(csp, "sandbox") || !strings.Contains(csp, "connect-src 'none'") {
			t.Fatalf("GET %s missing strict sandbox CSP header: %q", tc.url, csp)
		}
		if rec.Header().Get("X-Content-Type-Options") != "nosniff" {
			t.Fatalf("GET %s missing nosniff header", tc.url)
		}
		if rec.Header().Get("ETag") == "" {
			t.Fatalf("GET %s missing ETag header", tc.url)
		}
	}

	// Missing trailing slash redirects cleanly to `/preview/<thread>/`.
	redirReq := httptest.NewRequest(http.MethodGet, "/preview/thr_shared", nil)
	redirReq.Header.Set("Authorization", "Bearer tok_bob")
	redirRec := httptest.NewRecorder()
	h.httpH.ServeHTTP(redirRec, redirReq)
	if redirRec.Code != http.StatusTemporaryRedirect || redirRec.Header().Get("Location") != "/preview/thr_shared/" {
		t.Fatalf("GET /preview/thr_shared = %d loc=%q, want 307 /preview/thr_shared/", redirRec.Code, redirRec.Header().Get("Location"))
	}

	// 4. Unauthenticated request is refused (401).
	unauthReq := httptest.NewRequest(http.MethodGet, "/preview/thr_shared/index.html", nil)
	unauthRec := httptest.NewRecorder()
	h.httpH.ServeHTTP(unauthRec, unauthReq)
	if unauthRec.Code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated GET status=%d, want 401", unauthRec.Code)
	}

	// 5. Path traversal attempts are strictly rejected.
	for _, badURL := range []string{
		"/preview/thr_shared/../secret.txt",
		"/preview/thr_shared/%2e%2e/etc/passwd",
		"/preview/thr_shared/assets/../../etc/passwd",
		"/preview/thr_shared/assets/%2e%2e/%2e%2e/secret",
		`/preview/thr_shared/assets%5capp.js`,
	} {
		req := httptest.NewRequest(http.MethodGet, badURL, nil)
		req.Header.Set("Authorization", "Bearer tok_bob")
		rec := httptest.NewRecorder()
		h.httpH.ServeHTTP(rec, req)
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("traversal URL %q status=%d body=%s, want 400", badURL, rec.Code, rec.Body.String())
		}
	}

	// 6. Private thread preview: creator-only (even super_admin / owner is strictly refused!).
	privDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(privDir, "index.html"), []byte("<h1>Secret Private Preview</h1>"), 0o600); err != nil {
		t.Fatalf("write private index.html: %v", err)
	}
	if _, err := h.svc.PublishDir(h.ctx, preview.PublishDirInput{
		ThreadID:  "thr_private",
		ActorID:   "mem_alice",
		Branch:    "scratch/private",
		CommitSHA: "priv999",
		RootDir:   privDir,
	}); err != nil {
		t.Fatalf("PublishDir private thread: %v", err)
	}

	// Creator (Alice) succeeds on HTTP and RPC.
	privOKReq := httptest.NewRequest(http.MethodGet, "/preview/thr_private/index.html", nil)
	privOKReq.Header.Set("Authorization", "Bearer tok_alice")
	privOKRec := httptest.NewRecorder()
	h.httpH.ServeHTTP(privOKRec, privOKReq)
	if privOKRec.Code != http.StatusOK || !strings.Contains(privOKRec.Body.String(), "Secret Private Preview") {
		t.Fatalf("creator private preview GET = %d body=%s", privOKRec.Code, privOKRec.Body.String())
	}

	// Bob AND Owner/super_admin are BOTH refused on HTTP and RPC with `private_thread`!
	for _, tc := range []struct {
		name     string
		tok      string
		memberID string
	}{
		{"other member Bob", "tok_bob", "mem_bob"},
		{"super_admin Owner", "tok_owner", "mem_owner"},
	} {
		req := httptest.NewRequest(http.MethodGet, "/preview/thr_private/index.html", nil)
		req.Header.Set("Authorization", "Bearer "+tc.tok)
		rec := httptest.NewRecorder()
		h.httpH.ServeHTTP(rec, req)
		if rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), "private_thread") {
			t.Fatalf("%s HTTP private preview = %d body=%s, want 403/private_thread", tc.name, rec.Code, rec.Body.String())
		}

		rpcCtx := identity.WithSession(h.ctx, identity.Session{MemberID: tc.memberID})
		_, rerr := h.rpcH.GetPreview(rpcCtx, &preview.GetPreviewRequest{ThreadID: "thr_private"})
		var ce *connect.Error
		if !errors.As(rerr, &ce) || ce.Code() != connect.CodePermissionDenied {
			t.Fatalf("%s RPC private preview err = %v, want permission_denied", tc.name, rerr)
		}
		det, ok := api.ExtractErrorDetail(ce)
		if !ok || det.GetReason() != preview.ReasonPrivateThread {
			t.Fatalf("%s RPC private preview detail = (%+v, ok=%v), want reason %q", tc.name, det, ok, preview.ReasonPrivateThread)
		}
	}

	// Verify hash-chained audit integrity.
	if vres, err := audit.Verify(h.ctx, h.store); err != nil || !vres.OK {
		t.Fatalf("audit.Verify = (%+v, %v), want OK", vres, err)
	}
}

func TestWP128_RetentionDiskSmall3dVsDiskNormal7d(t *testing.T) {
	cases := []struct {
		name      string
		diskClass limits.DiskClass
		wantDays  int
	}{
		{"disk-small retains 3 days after branch close", limits.DiskSmall, 3},
		{"disk-normal retains 7 days after branch close", limits.DiskNormal, 7},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := newPreviewHarness(t, tc.diskClass)
			if h.svc.RetentionDays() != tc.wantDays {
				t.Fatalf("RetentionDays(%s) = %d, want %d", tc.diskClass, h.svc.RetentionDays(), tc.wantDays)
			}

			// Publish preview for shared thread while branch is OPEN.
			h.branches.Set("thr_shared", preview.BranchState{Known: true, Open: true})
			_, err := h.svc.PublishFiles(h.ctx, preview.PublishPreviewInput{
				ThreadID:  "thr_shared",
				ProjectID: "prj_web",
				ActorID:   "mem_alice",
				Branch:    "feat/landing",
				CommitSHA: "commit111",
				Files: []preview.PublishFile{
					{Path: "index.html", Data: []byte("<h1>Retention Test</h1>")},
					{Path: "app.js", Data: []byte("window.ok = true;")},
				},
			})
			if err != nil {
				t.Fatalf("PublishFiles: %v", err)
			}

			// Collect stored ClassPreview blob SHAs to verify refcount release on expiry.
			var previewSHAs []string
			if err := h.store.Read(h.ctx, func(r *store.Reader) error {
				rows, qerr := r.QueryContext(h.ctx, `SELECT sha256 FROM blob WHERE class = ?`, blob.ClassPreview)
				if qerr != nil {
					return qerr
				}
				defer func() { _ = rows.Close() }()
				for rows.Next() {
					var sha string
					if err := rows.Scan(&sha); err != nil {
						return err
					}
					previewSHAs = append(previewSHAs, sha)
				}
				return rows.Err()
			}); err != nil {
				t.Fatalf("list preview blobs: %v", err)
			}
			if len(previewSHAs) < 3 { // index.html + app.js + manifest
				t.Fatalf("expected >= 3 ClassPreview blobs, got %d", len(previewSHAs))
			}
			for _, sha := range previewSHAs {
				if refs := h.blobRefs(sha); refs != 1 {
					t.Fatalf("blob %s initial refs = %d, want 1", sha, refs)
				}
			}

			// 1. Even after 30 days while branch stays OPEN, sweeper keeps the preview alive!
			h.clock.Advance(30 * 24 * time.Hour)
			swOpen, err := h.svc.SweepRetention(h.ctx)
			if err != nil {
				t.Fatalf("SweepRetention (open): %v", err)
			}
			if swOpen.KeptOpen != 1 || swOpen.Expired != 0 {
				t.Fatalf("open branch sweep = %+v, want KeptOpen=1 Expired=0", swOpen)
			}

			// 2. Close/merge the branch at T_close.
			closedAt := h.clock.Now().UTC()
			h.branches.Set("thr_shared", preview.BranchState{Known: true, Open: false, ClosedAt: &closedAt})

			// Advance to (wantDays - 1) days + 23 hours: still within retention grace window!
			h.clock.Advance(time.Duration(tc.wantDays)*24*time.Hour - time.Hour)
			swGrace, err := h.svc.SweepRetention(h.ctx)
			if err != nil {
				t.Fatalf("SweepRetention (within grace): %v", err)
			}
			if swGrace.KeptWithinGrace != 1 || swGrace.Expired != 0 {
				t.Fatalf("within-grace sweep = %+v, want KeptWithinGrace=1 Expired=0", swGrace)
			}
			aliceCtx := identity.WithSession(h.ctx, identity.Session{MemberID: "mem_alice"})
			infoGrace, err := h.rpcH.GetPreview(aliceCtx, &preview.GetPreviewRequest{ThreadID: "thr_shared"})
			if err != nil || infoGrace.Status != preview.StatusReady || infoGrace.ExpiresAt == nil {
				t.Fatalf("GetPreview within grace = (%+v, %v), want ready with non-nil expires_at", infoGrace, err)
			}
			wantExp := closedAt.Add(time.Duration(tc.wantDays) * 24 * time.Hour).UnixMilli()
			if *infoGrace.ExpiresAt != wantExp {
				t.Fatalf("ExpiresAt = %d, want %d", *infoGrace.ExpiresAt, wantExp)
			}

			// 3. Advance 2 hours past expiry -> SweepRetention expires preview and releases all blob refs to 0 for GC!
			h.clock.Advance(2 * time.Hour)
			swExp, err := h.svc.SweepRetention(h.ctx)
			if err != nil {
				t.Fatalf("SweepRetention (expired): %v", err)
			}
			if swExp.Expired != 1 || swExp.ReleasedBlobs != len(previewSHAs) {
				t.Fatalf("expired sweep = %+v, want Expired=1 ReleasedBlobs=%d", swExp, len(previewSHAs))
			}
			for _, sha := range previewSHAs {
				if refs := h.blobRefs(sha); refs != 0 {
					t.Fatalf("expired preview blob %s refs = %d, want 0 (ready for cleanup blob GC)", sha, refs)
				}
			}

			// GetPreview now returns StatusExpired, and HTTP returns 410 Gone.
			infoExp, err := h.rpcH.GetPreview(aliceCtx, &preview.GetPreviewRequest{ThreadID: "thr_shared"})
			if err != nil || infoExp.Status != preview.StatusExpired {
				t.Fatalf("GetPreview after expiry = (%+v, %v), want expired", infoExp, err)
			}
			req := httptest.NewRequest(http.MethodGet, "/preview/thr_shared/index.html", nil)
			req.Header.Set("Authorization", "Bearer tok_alice")
			rec := httptest.NewRecorder()
			h.httpH.ServeHTTP(rec, req)
			if rec.Code != http.StatusGone {
				t.Fatalf("GET expired preview status=%d body=%s, want 410 Gone", rec.Code, rec.Body.String())
			}

			if vres, err := audit.Verify(h.ctx, h.store); err != nil || !vres.OK {
				t.Fatalf("audit.Verify = (%+v, %v), want OK", vres, err)
			}
		})
	}
}

func TestWP128_SupersedeRebuildAndDoneThreadFallback(t *testing.T) {
	h := newPreviewHarness(t, limits.DiskSmall)

	sharedCSS := []byte("body { font-family: sans-serif; }")
	v1HTML := []byte("<h1>Version 1</h1>")
	v2HTML := []byte("<h1>Version 2</h1>")

	if _, err := h.svc.PublishFiles(h.ctx, preview.PublishPreviewInput{
		ThreadID:  "thr_shared",
		ProjectID: "prj_web",
		ActorID:   "mem_alice",
		CommitSHA: "sha_v1",
		Files: []preview.PublishFile{
			{Path: "index.html", Data: v1HTML},
			{Path: "shared.css", Data: sharedCSS},
		},
	}); err != nil {
		t.Fatalf("publish v1: %v", err)
	}

	v1Meta, err := h.blobs.Put(h.ctx, bytes.NewReader(v1HTML), blob.PutOptions{Class: blob.ClassPreview})
	if err != nil {
		t.Fatalf("stat v1 html: %v", err)
	}
	cssMeta, err := h.blobs.Put(h.ctx, bytes.NewReader(sharedCSS), blob.PutOptions{Class: blob.ClassPreview})
	if err != nil {
		t.Fatalf("stat css: %v", err)
	}

	// Publish v2 sharing shared.css while replacing index.html.
	if _, err := h.svc.PublishFiles(h.ctx, preview.PublishPreviewInput{
		ThreadID:  "thr_shared",
		ProjectID: "prj_web",
		ActorID:   "mem_alice",
		CommitSHA: "sha_v2",
		Files: []preview.PublishFile{
			{Path: "index.html", Data: v2HTML},
			{Path: "shared.css", Data: sharedCSS},
		},
	}); err != nil {
		t.Fatalf("publish v2: %v", err)
	}

	if got := h.blobRefs(v1Meta.SHA256); got != 0 {
		t.Fatalf("superseded v1 index.html refs = %d, want 0", got)
	}
	if got := h.blobRefs(cssMeta.SHA256); got != 1 {
		t.Fatalf("shared.css refs after rebuild = %d, want 1", got)
	}

	// Serve v2 HTML.
	req := httptest.NewRequest(http.MethodGet, "/preview/thr_shared/index.html", nil)
	req.Header.Set("Authorization", "Bearer tok_bob")
	rec := httptest.NewRecorder()
	h.httpH.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || rec.Body.String() != string(v2HTML) {
		t.Fatalf("GET v2 preview = %d body=%q", rec.Code, rec.Body.String())
	}

	// Mark thread `done` without explicit BranchStateProvider override -> SQLite fallback detects closed branch!
	closedMs := h.clock.Now().UTC().UnixMilli()
	if err := h.store.Tx(h.ctx, func(w *store.Writer) error {
		_, err := w.ExecContext(h.ctx, `UPDATE thread SET status = 'done', updated_at = ? WHERE id = 'thr_shared'`, closedMs)
		return err
	}); err != nil {
		t.Fatalf("mark thread done: %v", err)
	}
	h.clock.Advance(3*24*time.Hour + time.Minute)
	sw, err := h.svc.SweepRetention(h.ctx)
	if err != nil || sw.Expired != 1 {
		t.Fatalf("done-thread fallback SweepRetention = (%+v, %v), want Expired=1", sw, err)
	}
}
