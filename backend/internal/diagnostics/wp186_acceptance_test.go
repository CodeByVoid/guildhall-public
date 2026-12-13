package diagnostics_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	connect "connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connecthttp"
	"google.golang.org/protobuf/proto"

	v1 "github.com/CodeByVoid/guildhall/backend/gen/guildhall/v1"
	"github.com/CodeByVoid/guildhall/backend/gen/guildhall/v1/guildhallv1connect"
	"github.com/CodeByVoid/guildhall/backend/internal/api"
	"github.com/CodeByVoid/guildhall/backend/internal/audit"
	"github.com/CodeByVoid/guildhall/backend/internal/blob"
	"github.com/CodeByVoid/guildhall/backend/internal/diagnostics"
	"github.com/CodeByVoid/guildhall/backend/internal/feishu"
	"github.com/CodeByVoid/guildhall/backend/internal/identity"
	"github.com/CodeByVoid/guildhall/backend/internal/limits"
	"github.com/CodeByVoid/guildhall/backend/internal/settings"
	"github.com/CodeByVoid/guildhall/backend/internal/store"
	"github.com/CodeByVoid/guildhall/backend/internal/testkit"
)

// ---------- Test harness wiring real SQLite, audit, settings, blob, feishu.OutputFilter, api.Server ----------

type recordedAlert struct {
	occ diagnostics.AlertOccurrence
}

type spyAlertRaiser struct {
	mu     sync.Mutex
	alerts []recordedAlert
}

func (s *spyAlertRaiser) Raise(_ context.Context, occ diagnostics.AlertOccurrence) error {
	s.mu.Lock()
	s.alerts = append(s.alerts, recordedAlert{occ: occ})
	s.mu.Unlock()
	return nil
}

func (s *spyAlertRaiser) list() []diagnostics.AlertOccurrence {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]diagnostics.AlertOccurrence, len(s.alerts))
	for i, a := range s.alerts {
		out[i] = a.occ
	}
	return out
}

type publishedEvent struct {
	topic   string
	event   string
	payload any
}

type spyPublisher struct {
	mu     sync.Mutex
	events []publishedEvent
}

func (p *spyPublisher) Publish(_ context.Context, topic, event string, payload any) error {
	p.mu.Lock()
	p.events = append(p.events, publishedEvent{topic: topic, event: event, payload: payload})
	p.mu.Unlock()
	return nil
}

func (p *spyPublisher) count(topic, event string) int {
	p.mu.Lock()
	defer p.mu.Unlock()
	n := 0
	for _, ev := range p.events {
		if ev.topic == topic && ev.event == event {
			n++
		}
	}
	return n
}

type staticRoleResolver struct {
	mu     sync.RWMutex
	grants map[string][]identity.RoleGrant
}

func (r *staticRoleResolver) set(memberID string, roles ...identity.Role) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.grants == nil {
		r.grants = make(map[string][]identity.RoleGrant)
	}
	var list []identity.RoleGrant
	for _, role := range roles {
		list = append(list, identity.RoleGrant{
			MemberID: memberID,
			Role:     role,
			Scope:    identity.ScopeAll,
		})
	}
	r.grants[memberID] = list
}

func (r *staticRoleResolver) RolesOf(_ context.Context, memberID string) ([]identity.RoleGrant, error) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return append([]identity.RoleGrant(nil), r.grants[memberID]...), nil
}

func (r *staticRoleResolver) HasRole(ctx context.Context, memberID string, role identity.Role, scope string) (bool, error) {
	grants, err := r.RolesOf(ctx, memberID)
	if err != nil {
		return false, err
	}
	for _, g := range grants {
		if g.Scope == scope && (g.Role == role || (role == identity.RoleAdmin && g.Role == identity.RoleSuperAdmin)) {
			return true, nil
		}
	}
	return false, nil
}

type staticTokenVerifier struct {
	mu       sync.RWMutex
	sessions map[string]identity.Session
}

func (v *staticTokenVerifier) add(token string, sess identity.Session) {
	v.mu.Lock()
	defer v.mu.Unlock()
	if v.sessions == nil {
		v.sessions = make(map[string]identity.Session)
	}
	v.sessions[token] = sess
}

func (v *staticTokenVerifier) VerifyAccessToken(_ context.Context, rawToken string) (identity.Session, error) {
	v.mu.RLock()
	defer v.mu.RUnlock()
	sess, ok := v.sessions[rawToken]
	if !ok {
		return identity.Session{}, identity.ErrTokenExpired
	}
	return sess, nil
}

type compositeAdminHandler struct {
	guildhallv1connect.UnimplementedAdminServiceHandler
	diag *diagnostics.AdminHandler
}

func (c *compositeAdminHandler) GetDiagnosticsPolicy(ctx context.Context, req *v1.GetDiagnosticsPolicyRequest) (*v1.GetDiagnosticsPolicyResponse, error) {
	return c.diag.GetDiagnosticsPolicy(ctx, req)
}
func (c *compositeAdminHandler) SetDiagnosticsPolicy(ctx context.Context, req *v1.SetDiagnosticsPolicyRequest) (*v1.SetDiagnosticsPolicyResponse, error) {
	return c.diag.SetDiagnosticsPolicy(ctx, req)
}
func (c *compositeAdminHandler) ListClientErrors(ctx context.Context, req *v1.ListClientErrorsRequest) (*v1.ListClientErrorsResponse, error) {
	return c.diag.ListClientErrors(ctx, req)
}

type compositeMeHandler struct {
	guildhallv1connect.UnimplementedMeServiceHandler
	diag *diagnostics.MeHandler
}

func (c *compositeMeHandler) SetMyCrashReporting(ctx context.Context, req *v1.SetMyCrashReportingRequest) (*v1.SetMyCrashReportingResponse, error) {
	return c.diag.SetMyCrashReporting(ctx, req)
}
func (c *compositeMeHandler) ListMyDiagnostics(ctx context.Context, req *v1.ListMyDiagnosticsRequest) (*v1.ListMyDiagnosticsResponse, error) {
	return c.diag.ListMyDiagnostics(ctx, req)
}
func (c *compositeMeHandler) DeleteMyDiagnostic(ctx context.Context, req *v1.DeleteMyDiagnosticRequest) (*v1.DeleteMyDiagnosticResponse, error) {
	return c.diag.DeleteMyDiagnostic(ctx, req)
}
func (c *compositeMeHandler) DeleteAllMyDiagnostics(ctx context.Context, req *v1.DeleteAllMyDiagnosticsRequest) (*v1.DeleteAllMyDiagnosticsResponse, error) {
	return c.diag.DeleteAllMyDiagnostics(ctx, req)
}

type wp186Harness struct {
	t        *testing.T
	clock    *testkit.FakeClock
	st       *store.Store
	auditLog *audit.Log
	blobs    *blob.Store
	settings *settings.Registry
	filter   *feishu.OutputFilter
	roles    *staticRoleResolver
	tokens   *staticTokenVerifier
	alerts   *spyAlertRaiser
	pub      *spyPublisher
	symbols  *diagnostics.MemorySymbolStore
	svc      *diagnostics.Service
	apiSrv   *api.Server
	httpSrv  *httptest.Server

	adminToken    string
	adminMobToken string
	aliceToken    string
	bobToken      string
	charlieToken  string
	danaToken     string
	eveToken      string
}

func newWP186Harness(t *testing.T, extraOpts ...func(*diagnostics.Options)) *wp186Harness {
	t.Helper()
	ctx := context.Background()
	tmp := t.TempDir()
	clock := testkit.NewClock(time.Date(2026, 12, 13, 10, 0, 0, 0, time.UTC))

	sizes, err := store.SizesForProfile("lean")
	if err != nil {
		t.Fatalf("SizesForProfile: %v", err)
	}
	st, err := store.Open(ctx, store.Options{Path: filepath.Join(tmp, "hub.db"), Now: clock.Now}.WithSizes(sizes))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	auditLog, err := audit.Open(st, audit.Options{Now: clock.Now})
	if err != nil {
		t.Fatalf("open audit: %v", err)
	}

	blobStore, err := blob.Open(st, blob.Config{Root: filepath.Join(tmp, "blobs"), Now: clock.Now})
	if err != nil {
		t.Fatalf("open blob store: %v", err)
	}

	roles := &staticRoleResolver{}
	tokens := &staticTokenVerifier{}
	pub := &spyPublisher{}
	alerts := &spyAlertRaiser{}
	symbols := diagnostics.NewMemorySymbolStore()
	filter := feishu.NewOutputFilter(nil)

	reg, err := settings.New(st, settings.Options{
		AuditLog:  auditLog,
		Publisher: pub,
		Roles:     roles,
		Verifier:  tokens,
		Now:       clock.Now,
	})
	if err != nil {
		t.Fatalf("open settings: %v", err)
	}

	// Seed active members (migration 0003 sets member.crash_reports DEFAULT 1 = true).
	seedMembers := []struct {
		id     string
		openID string
		name   string
	}{
		{"mem_admin", "ou_admin", "Admin"},
		{"mem_alice", "ou_alice", "Alice"},
		{"mem_bob", "ou_bob", "Bob"},
		{"mem_charlie", "ou_charlie", "Charlie"},
		{"mem_dana", "ou_dana", "Dana"},
		{"mem_eve", "ou_eve", "Eve"},
	}
	if err := st.Tx(ctx, func(w *store.Writer) error {
		for _, m := range seedMembers {
			if _, err := w.ExecContext(ctx, `
				INSERT INTO member (id, feishu_open_id, name, language, status)
				VALUES (?, ?, ?, 'en', 'active')`,
				m.id, m.openID, m.name,
			); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatalf("seed members: %v", err)
	}

	roles.set("mem_admin", identity.RoleMember, identity.RoleAdmin)
	roles.set("mem_alice", identity.RoleMember)
	roles.set("mem_bob", identity.RoleMember)
	roles.set("mem_charlie", identity.RoleMember)
	roles.set("mem_dana", identity.RoleMember)
	roles.set("mem_eve", identity.RoleMember)

	h := &wp186Harness{
		t:             t,
		clock:         clock,
		st:            st,
		auditLog:      auditLog,
		blobs:         blobStore,
		settings:      reg,
		filter:        filter,
		roles:         roles,
		tokens:        tokens,
		alerts:        alerts,
		pub:           pub,
		symbols:       symbols,
		adminToken:    "tok_admin_desktop",
		adminMobToken: "tok_admin_ios",
		aliceToken:    "tok_alice",
		bobToken:      "tok_bob",
		charlieToken:  "tok_charlie",
		danaToken:     "tok_dana",
		eveToken:      "tok_eve",
	}

	exp := clock.Now().Add(24 * time.Hour)
	tokens.add(h.adminToken, identity.Session{MemberID: "mem_admin", DeviceID: "dev_admin_mac", ClientKind: identity.ClientKindMacOS, ExpiresAt: exp})
	tokens.add(h.adminMobToken, identity.Session{MemberID: "mem_admin", DeviceID: "dev_admin_ios", ClientKind: identity.ClientKindIOS, ExpiresAt: exp})
	tokens.add(h.aliceToken, identity.Session{MemberID: "mem_alice", DeviceID: "dev_alice_mac", ClientKind: identity.ClientKindMacOS, ExpiresAt: exp})
	tokens.add(h.bobToken, identity.Session{MemberID: "mem_bob", DeviceID: "dev_bob_win", ClientKind: identity.ClientKindWindows, ExpiresAt: exp})
	tokens.add(h.charlieToken, identity.Session{MemberID: "mem_charlie", DeviceID: "dev_charlie_and", ClientKind: identity.ClientKindAndroid, ExpiresAt: exp})
	tokens.add(h.danaToken, identity.Session{MemberID: "mem_dana", DeviceID: "dev_dana_h5", ClientKind: identity.ClientKindH5, ExpiresAt: exp})
	tokens.add(h.eveToken, identity.Session{MemberID: "mem_eve", DeviceID: "dev_eve_ios", ClientKind: identity.ClientKindIOS, ExpiresAt: exp})

	opts := diagnostics.Options{
		Settings: reg,
		Roles:    roles,
		Verifier: tokens,
		AuditLog: auditLog,
		Pub:      pub,
		Alerts:   alerts,
		Symbols:  symbols,
		Blobs:    blobStore,
		Filter:   filter,
		Now:      clock.Now,
	}
	for _, fn := range extraOpts {
		fn(&opts)
	}

	svc, err := diagnostics.NewService(st, opts)
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}
	h.svc = svc

	apiSrv, err := api.NewServer(api.Config{
		Profile: limits.Lean,
		RateLimit: api.RateLimitConfig{
			MemberRPC: api.LimitRule{Limit: 1000, Window: 10 * time.Second},
		},
	}, api.Deps{
		Store:  st,
		Tokens: tokens,
		Roles:  roles,
		Now:    clock.Now,
	})
	if err != nil {
		t.Fatalf("api.NewServer: %v", err)
	}
	h.apiSrv = apiSrv
	apiSrv.Register(func(cs *connect.Server) {
		guildhallv1connect.RegisterDiagnosticsServiceHandler(cs, diagnostics.NewDiagnosticsHandler(svc))
		guildhallv1connect.RegisterMeServiceHandler(cs, &compositeMeHandler{diag: diagnostics.NewMeHandler(svc)})
		guildhallv1connect.RegisterAdminServiceHandler(cs, &compositeAdminHandler{diag: diagnostics.NewAdminHandler(svc)})
	})

	crashHandler, err := diagnostics.NewHTTPHandler(svc, diagnostics.HTTPConfig{
		Verifier: tokens,
	})
	if err != nil {
		t.Fatalf("NewHTTPHandler: %v", err)
	}

	mux := http.NewServeMux()
	mux.Handle("/crash", crashHandler)
	mux.Handle("/v1/diagnostics/report", crashHandler)
	mux.Handle("/", apiSrv.Handler())

	h.httpSrv = httptest.NewServer(mux)
	t.Cleanup(h.httpSrv.Close)
	return h
}

func (h *wp186Harness) connectClient(token string) *connect.Client {
	transport := &bearerRoundTripper{
		base:  h.httpSrv.Client().Transport,
		token: token,
	}
	return connect.NewClient(
		connecthttp.NewTransport(&http.Client{Transport: transport}, h.httpSrv.URL+"/rpc"),
	)
}

func (h *wp186Harness) diagClient(token string) guildhallv1connect.DiagnosticsServiceClient {
	return guildhallv1connect.NewDiagnosticsServiceClient(h.connectClient(token))
}

func (h *wp186Harness) meClient(token string) guildhallv1connect.MeServiceClient {
	return guildhallv1connect.NewMeServiceClient(h.connectClient(token))
}

func (h *wp186Harness) adminClient(token string) guildhallv1connect.AdminServiceClient {
	return guildhallv1connect.NewAdminServiceClient(h.connectClient(token))
}

func (h *wp186Harness) postCrash(path, token string, body []byte) (*http.Response, []byte) {
	h.t.Helper()
	req, err := http.NewRequest(http.MethodPost, h.httpSrv.URL+path, bytes.NewReader(body))
	if err != nil {
		h.t.Fatalf("new request: %v", err)
	}
	req.Header.Set("Content-Type", "application/json")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := h.httpSrv.Client().Do(req)
	if err != nil {
		h.t.Fatalf("POST %s: %v", path, err)
	}
	raw, err := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if err != nil {
		h.t.Fatalf("read response: %v", err)
	}
	return resp, raw
}

func (h *wp186Harness) countClientErrors() int {
	h.t.Helper()
	var n int
	if err := h.st.Read(context.Background(), func(rd *store.Reader) error {
		return rd.QueryRowContext(context.Background(), `SELECT COUNT(*) FROM client_error`).Scan(&n)
	}); err != nil {
		h.t.Fatalf("count client_error: %v", err)
	}
	return n
}

type auditRow struct {
	Actor   string
	Action  string
	Target  string
	Details string
}

func (h *wp186Harness) queryAudit(action string) []auditRow {
	h.t.Helper()
	var out []auditRow
	if err := h.st.Read(context.Background(), func(rd *store.Reader) error {
		rows, err := rd.QueryContext(context.Background(),
			`SELECT actor, action, target, details FROM audit WHERE action = ? ORDER BY seq ASC`, action)
		if err != nil {
			return err
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			var r auditRow
			if err := rows.Scan(&r.Actor, &r.Action, &r.Target, &r.Details); err != nil {
				return err
			}
			out = append(out, r)
		}
		return rows.Err()
	}); err != nil {
		h.t.Fatalf("query audit: %v", err)
	}
	return out
}

type bearerRoundTripper struct {
	base  http.RoundTripper
	token string
}

func (rt *bearerRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	cp := req.Clone(req.Context())
	if rt.token != "" {
		cp.Header.Set("Authorization", "Bearer "+rt.token)
	}
	base := rt.base
	if base == nil {
		base = http.DefaultTransport
	}
	return base.RoundTrip(cp)
}

func assertConnectErrorReason(t *testing.T, err error, wantCode connect.Code, wantReason string) {
	t.Helper()
	if err == nil {
		t.Fatalf("expected error (%s/%s), got nil", wantCode, wantReason)
	}
	var ce *connect.Error
	if !errors.As(err, &ce) {
		t.Fatalf("expected *connect.Error, got %T: %v", err, err)
	}
	if ce.Code() != wantCode {
		t.Fatalf("connect code = %s, want %s (err=%v)", ce.Code(), wantCode, err)
	}
	if wantReason != "" {
		det, ok := api.ExtractErrorDetail(err)
		if !ok {
			t.Fatalf("expected guildhall.v1.ErrorDetail with reason %q, got none", wantReason)
		}
		if det.GetReason() != wantReason {
			t.Fatalf("wire reason = %q, want %q (msg=%q)", det.GetReason(), wantReason, det.GetMessage())
		}
	}
}

// ---------- Acceptance Test 1: Fresh Hub Defaults, Policy & Effective State ----------

func TestWP186_FreshHubDefaultsAndPolicy(t *testing.T) {
	h := newWP186Harness(t)
	ctx := context.Background()

	// Fresh hub: admin master switch is ON, retention is 90, member switch is ON, effective is ON.
	polResp, err := h.adminClient(h.adminToken).GetDiagnosticsPolicy(ctx, &v1.GetDiagnosticsPolicyRequest{})
	if err != nil {
		t.Fatalf("GetDiagnosticsPolicy: %v", err)
	}
	pol := polResp.GetPolicy()
	if !pol.GetCrashReportsEnabled() {
		t.Fatalf("fresh hub: expected crash_reports_enabled = true")
	}
	if pol.GetRetentionDays() != 90 {
		t.Fatalf("fresh hub: expected retention_days = 90, got %d", pol.GetRetentionDays())
	}
	if pol.GetVersion() <= 0 {
		t.Fatalf("fresh hub: expected positive policy version, got %d", pol.GetVersion())
	}

	eff, err := h.svc.EffectiveEnabled(ctx, "mem_alice")
	if err != nil {
		t.Fatalf("EffectiveEnabled: %v", err)
	}
	if !eff {
		t.Fatalf("fresh hub: expected EffectiveEnabled(mem_alice) = true")
	}

	// Non-admin is refused GetDiagnosticsPolicy, SetDiagnosticsPolicy, and ListClientErrors.
	_, err = h.adminClient(h.aliceToken).GetDiagnosticsPolicy(ctx, &v1.GetDiagnosticsPolicyRequest{})
	assertConnectErrorReason(t, err, connect.CodePermissionDenied, diagnostics.ReasonRole)

	_, err = h.adminClient(h.aliceToken).SetDiagnosticsPolicy(ctx, &v1.SetDiagnosticsPolicyRequest{
		CrashReportsEnabled: false,
		RetentionDays:       30,
	})
	assertConnectErrorReason(t, err, connect.CodePermissionDenied, diagnostics.ReasonRole)

	_, err = h.adminClient(h.aliceToken).ListClientErrors(ctx, &v1.ListClientErrorsRequest{})
	assertConnectErrorReason(t, err, connect.CodePermissionDenied, diagnostics.ReasonRole)

	// Mobile admin cannot mutate diagnostics policy (R36 desktop_required).
	_, err = h.adminClient(h.adminMobToken).SetDiagnosticsPolicy(ctx, &v1.SetDiagnosticsPolicyRequest{
		CrashReportsEnabled: false,
		RetentionDays:       30,
	})
	assertConnectErrorReason(t, err, connect.CodePermissionDenied, diagnostics.ReasonDesktopRequired)

	// Invalid retention_days (< 7 or > 365) is rejected without half-updating crash_reports_enabled.
	_, err = h.adminClient(h.adminToken).SetDiagnosticsPolicy(ctx, &v1.SetDiagnosticsPolicyRequest{
		CrashReportsEnabled: false,
		RetentionDays:       5,
		ExpectedVersion:     pol.GetVersion(),
	})
	assertConnectErrorReason(t, err, connect.CodeInvalidArgument, "setting_invalid:diagnostics.retention_days")

	_, err = h.adminClient(h.adminToken).SetDiagnosticsPolicy(ctx, &v1.SetDiagnosticsPolicyRequest{
		CrashReportsEnabled: false,
		RetentionDays:       400,
		ExpectedVersion:     pol.GetVersion(),
	})
	assertConnectErrorReason(t, err, connect.CodeInvalidArgument, "setting_invalid:diagnostics.retention_days")

	// Confirm crash_reports_enabled remained true after invalid retention_days attempts.
	if !h.svc.CrashReportsAdminEnabled(ctx) {
		t.Fatalf("invalid SetDiagnosticsPolicy must not mutate crash_reports_enabled")
	}

	// Stale expected_version returns aborted/version_conflict with serialized current policy.
	_, err = h.adminClient(h.adminToken).SetDiagnosticsPolicy(ctx, &v1.SetDiagnosticsPolicyRequest{
		CrashReportsEnabled: false,
		RetentionDays:       30,
		ExpectedVersion:     pol.GetVersion() + 99,
	})
	assertConnectErrorReason(t, err, connect.CodeAborted, diagnostics.ReasonVersionConflict)
	if det, ok := api.ExtractErrorDetail(err); ok {
		var cur v1.DiagnosticsPolicy
		if uerr := proto.Unmarshal(det.GetCurrentEntity(), &cur); uerr != nil {
			t.Fatalf("unmarshal conflict current entity: %v", uerr)
		}
		if cur.GetRetentionDays() != 90 || !cur.GetCrashReportsEnabled() {
			t.Fatalf("unexpected conflict current policy: %+v", &cur)
		}
	}

	// Valid SetDiagnosticsPolicy updates both keys and audits `setting.changed` for both.
	setResp, err := h.adminClient(h.adminToken).SetDiagnosticsPolicy(ctx, &v1.SetDiagnosticsPolicyRequest{
		CrashReportsEnabled: false,
		RetentionDays:       30,
		ExpectedVersion:     pol.GetVersion(),
	})
	if err != nil {
		t.Fatalf("SetDiagnosticsPolicy: %v", err)
	}
	if setResp.GetPolicy().GetCrashReportsEnabled() || setResp.GetPolicy().GetRetentionDays() != 30 {
		t.Fatalf("unexpected updated policy: %+v", setResp.GetPolicy())
	}
	if setResp.GetPolicy().GetVersion() <= pol.GetVersion() {
		t.Fatalf("expected policy version to advance: old=%d new=%d", pol.GetVersion(), setResp.GetPolicy().GetVersion())
	}

	// EffectiveEnabled is now false even though member switch is still ON.
	eff, err = h.svc.EffectiveEnabled(ctx, "mem_alice")
	if err != nil || eff {
		t.Fatalf("admin OFF + member ON: expected effective=false, got eff=%v err=%v", eff, err)
	}

	// Member toggles me.crash_reports OFF while admin is OFF.
	myResp, err := h.meClient(h.aliceToken).SetMyCrashReporting(ctx, &v1.SetMyCrashReportingRequest{Enabled: false})
	if err != nil {
		t.Fatalf("SetMyCrashReporting(false): %v", err)
	}
	if myResp.GetEnabled() || myResp.GetAdminEnabled() {
		t.Fatalf("expected enabled=false admin_enabled=false, got %+v", myResp)
	}

	// Turn admin switch back ON: Alice is still OFF, Bob is ON.
	_, err = h.adminClient(h.adminToken).SetDiagnosticsPolicy(ctx, &v1.SetDiagnosticsPolicyRequest{
		CrashReportsEnabled: true,
		RetentionDays:       30,
		ExpectedVersion:     setResp.GetPolicy().GetVersion(),
	})
	if err != nil {
		t.Fatalf("re-enable admin policy: %v", err)
	}
	if effAlice, err := h.svc.EffectiveEnabled(ctx, "mem_alice"); err != nil || effAlice {
		t.Fatalf("admin ON + Alice OFF: expected effective=false, got %v err=%v", effAlice, err)
	}
	if effBob, err := h.svc.EffectiveEnabled(ctx, "mem_bob"); err != nil || !effBob {
		t.Fatalf("admin ON + Bob ON: expected effective=true, got %v err=%v", effBob, err)
	}

	// Verify `setting.changed` audit rows exist for all 3 keys and audit hash chain verifies.
	rows := h.queryAudit("setting.changed")
	seenKeys := make(map[string]bool)
	for _, r := range rows {
		seenKeys[r.Target] = true
	}
	for _, want := range []string{
		settings.KeyCrashReportsEnabled,
		settings.KeyDiagnosticsRetentionDays,
		settings.KeyMeCrashReports,
	} {
		if !seenKeys[want] {
			t.Fatalf("missing setting.changed audit row for key %q (have %v)", want, seenKeys)
		}
	}
	rep, err := audit.Verify(ctx, h.st)
	if err != nil || !rep.OK {
		t.Fatalf("audit chain verify failed: ok=%v err=%v", rep.OK, err)
	}
}

// ---------- Acceptance Test 2: POST /crash Scrubbing, Symbolication, Allowlist & Size Cap ----------

func TestWP186_PostCrashScrubbingSymbolicationAndValidation(t *testing.T) {
	h := newWP186Harness(t)
	ctx := context.Background()

	// Register a Layer-2 signing secret fingerprint on OutputFilter too.
	signingSecret := "super-secret-cert-passphrase-9911"
	h.filter.AddSecretValue("job_sign_1", signingSecret)

	// Register local symbol maps for macOS (dSYM), Android (R8), and Windows (PDB).
	h.symbols.Add(diagnostics.SymbolArtifact{
		Platform: diagnostics.PlatformMacOS,
		Build:    "205",
		Format:   diagnostics.SymbolFormatDSYM,
		Name:     "GuildHallMac.dsym.json",
		Data: []byte(`{
			"image": "GuildHallMac",
			"base_address": "0x100000000",
			"symbols": [
				{"address": "0x10002b100", "size": 256, "name": "SessionActor.refreshToken()", "file": "SessionActor.swift", "line": 142}
			]
		}`),
	})
	h.symbols.Add(diagnostics.SymbolArtifact{
		Platform: diagnostics.PlatformAndroid,
		Build:    "305",
		Format:   diagnostics.SymbolFormatProGuard,
		Name:     "mapping.txt",
		Data:     []byte("com.guildhall.state.ThreadReducer -> a.b.c:\n    10:25:void apply(com.guildhall.Event):140:155 -> a\n"),
	})
	h.symbols.Add(diagnostics.SymbolArtifact{
		Platform: diagnostics.PlatformWindows,
		Build:    "405",
		Format:   diagnostics.SymbolFormatPDB,
		Name:     "GuildHall.pdb.json",
		Data:     []byte(`{"module":"GuildHall.exe","symbols":[{"rva":"0x1200","size":256,"name":"GuildHall::Session::Connect","file":"src\\session.cpp","line":88}]}`),
	})

	// 1. Unauthenticated POST /crash is rejected with HTTP 401.
	resp, _ := h.postCrash("/crash", "", []byte(`{"platform":"macos","app_version":"1.0","build":"205","stack":"boom"}`))
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("unauthenticated POST /crash: status=%d want=401", resp.StatusCode)
	}
	if h.countClientErrors() != 0 {
		t.Fatalf("unauthenticated request stored rows")
	}

	// 2. Extra field ("message": "secret prompt", "prompt", "token", "file_content", "member_id")
	//    MUST be rejected with HTTP 400 invalid_argument and 0 rows stored!
	disallowedPayloads := []string{
		`{"platform":"macos","app_version":"1.0","build":"205","stack":"frame 0","message":"secret user prompt"}`,
		`{"platform":"macos","app_version":"1.0","build":"205","stack":"frame 0","prompt":"private prompt"}`,
		`{"platform":"macos","app_version":"1.0","build":"205","stack":"frame 0","token":"gh1.abc"}`,
		`{"platform":"macos","app_version":"1.0","build":"205","stack":"frame 0","file_content":"confidential"}`,
		`{"platform":"macos","app_version":"1.0","build":"205","stack":"frame 0","member_id":"mem_bob"}`,
	}
	for _, payload := range disallowedPayloads {
		resp, body := h.postCrash("/crash", h.aliceToken, []byte(payload))
		if resp.StatusCode != http.StatusBadRequest {
			t.Fatalf("extra field payload %s: status=%d want=400 body=%s", payload, resp.StatusCode, string(body))
		}
		if !strings.Contains(string(body), `"invalid_argument"`) {
			t.Fatalf("expected invalid_argument error body, got %s", string(body))
		}
	}
	if h.countClientErrors() != 0 {
		t.Fatalf("disallowed extra-field payloads stored %d rows, want 0", h.countClientErrors())
	}

	// 3. Oversized payload (> 256 KiB) MUST be rejected with HTTP 413 and 0 rows stored!
	bigStack := strings.Repeat("A", int(diagnostics.MaxCrashBodyBytes)+1024)
	bigBody, _ := json.Marshal(map[string]any{
		"platform":    "macos",
		"app_version": "1.0.0",
		"build":       "205",
		"stack":       bigStack,
	})
	resp, body := h.postCrash("/crash", h.aliceToken, bigBody)
	if resp.StatusCode != http.StatusRequestEntityTooLarge {
		t.Fatalf("oversized POST /crash: status=%d want=413 body=%s", resp.StatusCode, string(body))
	}
	if h.countClientErrors() != 0 {
		t.Fatalf("oversized POST /crash stored rows")
	}

	// Also reject oversized Connect SubmitCrashReport (> 256 KiB).
	_, err := h.diagClient(h.aliceToken).SubmitCrashReport(ctx, &v1.SubmitCrashReportRequest{
		Platform:    v1.ClientKind_CLIENT_KIND_MACOS,
		AppVersion:  "1.0.0",
		BuildNumber: "205",
		Stack:       bigStack,
	})
	assertConnectErrorReason(t, err, connect.CodeInvalidArgument, "")
	if h.countClientErrors() != 0 {
		t.Fatalf("oversized SubmitCrashReport stored rows")
	}

	// 4. Valid POST /crash with planted API keys, tokens, signing secret, internal IPs, and unsymbolicated dSYM frame.
	plantedAPIKey := "sk-ant-api03-PlantedSecretKey1234567890"
	plantedGH := "ghp_1234567890abcdef1234567890"
	plantedAWS := "AKIAIOSFODNN7EXAMPLE"
	plantedIP := "100.64.22.10:8443"
	plantedHost := "guild-hub.tailnet.ts.net"

	macPayload, _ := json.Marshal(map[string]any{
		"platform":     "macos",
		"app_version":  "1.2.0",
		"build":        "205",
		"os_version":   "10.0.1.2", // dotted version must NOT be clobbered by IPv4 masking
		"device_class": "Mac",
		"kind":         "crash",
		"error_code":   "ERR_AUTH key=" + plantedAPIKey,
		"stack": strings.Join([]string{
			"0   GuildHallMac   0x0000000104a2b140 0x104a00000 + 176448",
			"1   GuildHallMac   0x0000000104a2c010 token=" + plantedGH + " aws=" + plantedAWS + " host=" + plantedHost + " ip=" + plantedIP,
			"2   GuildHallMac   0x0000000104a2d000 cert=" + signingSecret,
		}, "\n"),
		"occurred_at": h.clock.UnixMilli(),
	})
	resp, body = h.postCrash("/crash", h.aliceToken, macPayload)
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("valid POST /crash: status=%d want=201 body=%s", resp.StatusCode, string(body))
	}
	var created struct {
		ID           string `json:"id"`
		StackHash    string `json:"stack_hash"`
		Symbolicated bool   `json:"symbolicated"`
	}
	if err := json.Unmarshal(body, &created); err != nil {
		t.Fatalf("decode 201 response: %v", err)
	}
	if !strings.HasPrefix(created.ID, "cer_") || len(created.StackHash) != 64 || !created.Symbolicated {
		t.Fatalf("unexpected 201 response: %+v", created)
	}

	// Verify alias path /v1/diagnostics/report and alias fields (stack_trace, build_number, time RFC3339) work with Android R8!
	androidPayload := `{
		"platform": "android",
		"app_version": "1.2.0",
		"build_number": "305",
		"os_version": "Android 15",
		"device_class": "AndroidPhone",
		"kind": "unhandled_error",
		"error_code": "NPE",
		"stack_trace": "java.lang.NullPointerException\n    at a.b.c.a(SourceFile:15)",
		"time": "2026-12-13T10:00:00Z"
	}`
	resp, body = h.postCrash("/v1/diagnostics/report", h.aliceToken, []byte(androidPayload))
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("POST /v1/diagnostics/report: status=%d body=%s", resp.StatusCode, string(body))
	}

	// Verify Windows PDB via Connect SubmitCrashReport!
	winResp, err := h.diagClient(h.bobToken).SubmitCrashReport(ctx, &v1.SubmitCrashReportRequest{
		Platform:    v1.ClientKind_CLIENT_KIND_WINDOWS,
		AppVersion:  "1.2.0",
		BuildNumber: "405",
		OsVersion:   "11 23H2",
		DeviceClass: "PC",
		Kind:        v1.ClientErrorKind_CLIENT_ERROR_KIND_CRASH,
		ErrorCode:   "ACCESS_VIOLATION",
		Stack:       "   at GuildHall.exe!0x12a0",
		OccurredAt:  h.clock.UnixMilli(),
	})
	if err != nil {
		t.Fatalf("Connect SubmitCrashReport (Windows): %v", err)
	}
	if !strings.HasPrefix(winResp.GetId(), "cer_") {
		t.Fatalf("expected cer_ id, got %q", winResp.GetId())
	}

	// Verify caller's ListMyDiagnostics surfaces scrubbed & symbolicated macOS + Android reports for Alice ONLY.
	myResp, err := h.meClient(h.aliceToken).ListMyDiagnostics(ctx, &v1.ListMyDiagnosticsRequest{})
	if err != nil {
		t.Fatalf("ListMyDiagnostics(alice): %v", err)
	}
	if len(myResp.GetReports()) != 2 {
		t.Fatalf("alice expected 2 reports, got %d", len(myResp.GetReports()))
	}
	var foundMac, foundAndroid bool
	for _, r := range myResp.GetReports() {
		if r.GetMemberId() != "mem_alice" {
			t.Fatalf("ListMyDiagnostics leaked row for %s", r.GetMemberId())
		}
		for _, leaked := range []string{plantedAPIKey, plantedGH, plantedAWS, plantedIP, plantedHost, signingSecret} {
			if strings.Contains(r.GetStack(), leaked) || strings.Contains(r.GetErrorCode(), leaked) {
				t.Fatalf("planted secret %q leaked into stored diagnostic report: %+v", leaked, r)
			}
		}
		if r.GetPlatform() == v1.ClientKind_CLIENT_KIND_MACOS {
			foundMac = true
			if !r.GetSymbolicated() || !strings.Contains(r.GetStack(), "SessionActor.refreshToken() + 64 (SessionActor.swift:142)") {
				t.Fatalf("expected symbolicated macOS stack, got sym=%v stack=%q", r.GetSymbolicated(), r.GetStack())
			}
			if !strings.Contains(r.GetStack(), feishu.RedactedMarker) || !strings.Contains(r.GetStack(), feishu.SigningRedactedMarker) {
				t.Fatalf("expected redaction markers in macOS stack, got %q", r.GetStack())
			}
			if r.GetOsVersion() != "10.0.1.2" {
				t.Fatalf("dotted os_version should not be clobbered, got %q", r.GetOsVersion())
			}
		}
		if r.GetPlatform() == v1.ClientKind_CLIENT_KIND_ANDROID {
			foundAndroid = true
			if !r.GetSymbolicated() || !strings.Contains(r.GetStack(), "com.guildhall.state.ThreadReducer.apply(ThreadReducer.java:145)") {
				t.Fatalf("expected symbolicated R8 stack, got sym=%v stack=%q", r.GetSymbolicated(), r.GetStack())
			}
		}
	}
	if !foundMac || !foundAndroid {
		t.Fatalf("expected both macOS and Android reports in Alice's My diagnostics")
	}

	// Verify admin ListClientErrors surfaces all 3 symbolicated groups (macOS, Android, Windows) with zero leaked secrets.
	adminResp, err := h.adminClient(h.adminToken).ListClientErrors(ctx, &v1.ListClientErrorsRequest{})
	if err != nil {
		t.Fatalf("ListClientErrors: %v", err)
	}
	if len(adminResp.GetGroups()) != 3 {
		t.Fatalf("expected 3 error groups, got %d", len(adminResp.GetGroups()))
	}
	var foundWin bool
	for _, g := range adminResp.GetGroups() {
		sample := g.GetSample()
		if sample.GetPlatform() == v1.ClientKind_CLIENT_KIND_WINDOWS {
			foundWin = true
			if !sample.GetSymbolicated() || !strings.Contains(sample.GetStack(), "GuildHall.exe!GuildHall::Session::Connect+0xa0") {
				t.Fatalf("expected symbolicated Windows PDB sample, got sym=%v stack=%q", sample.GetSymbolicated(), sample.GetStack())
			}
		}
		for _, leaked := range []string{plantedAPIKey, plantedGH, plantedAWS, plantedIP, plantedHost, signingSecret} {
			if strings.Contains(sample.GetStack(), leaked) || strings.Contains(sample.GetErrorCode(), leaked) {
				t.Fatalf("planted secret %q leaked into admin ListClientErrors", leaked)
			}
		}
	}
	if !foundWin {
		t.Fatalf("expected Windows PDB crash in admin ListClientErrors")
	}

	// Verify diagnostics.changed was published on me:mem_alice and me:mem_bob.
	if h.pub.count("me:mem_alice", "diagnostics.changed") < 2 {
		t.Fatalf("expected diagnostics.changed events for Alice")
	}
	if h.pub.count("me:mem_bob", "diagnostics.changed") < 1 {
		t.Fatalf("expected diagnostics.changed events for Bob")
	}
}

// ---------- Acceptance Test 3: Admin Switch OFF & Member Opt-Out -> crash_reports_off ----------

func TestWP186_SwitchOffReturnsCrashReportsOff(t *testing.T) {
	h := newWP186Harness(t)
	ctx := context.Background()

	// 1. Member opts out: Alice's intake returns crash_reports_off and stores 0 rows; Bob still succeeds.
	if _, err := h.meClient(h.aliceToken).SetMyCrashReporting(ctx, &v1.SetMyCrashReportingRequest{Enabled: false}); err != nil {
		t.Fatalf("SetMyCrashReporting(alice, false): %v", err)
	}
	payload := []byte(`{"platform":"macos","app_version":"1.0","build":"1","stack":"frame 0"}`)
	resp, body := h.postCrash("/crash", h.aliceToken, payload)
	if resp.StatusCode != http.StatusPreconditionFailed {
		t.Fatalf("opted-out member POST /crash: status=%d want=412 body=%s", resp.StatusCode, string(body))
	}
	if !strings.Contains(string(body), `"crash_reports_off"`) {
		t.Fatalf("expected crash_reports_off in HTTP body, got %s", string(body))
	}
	_, err := h.diagClient(h.aliceToken).SubmitCrashReport(ctx, &v1.SubmitCrashReportRequest{
		Platform:    v1.ClientKind_CLIENT_KIND_MACOS,
		AppVersion:  "1.0",
		BuildNumber: "1",
		Stack:       "frame 0",
	})
	assertConnectErrorReason(t, err, connect.CodeFailedPrecondition, diagnostics.ReasonCrashReportsOff)

	if h.countClientErrors() != 0 {
		t.Fatalf("opted-out member stored rows")
	}

	// Bob is still opted in -> succeeds.
	resp, body = h.postCrash("/crash", h.bobToken, payload)
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("opted-in member Bob POST /crash failed: status=%d body=%s", resp.StatusCode, string(body))
	}

	// 2. Admin turns master switch OFF: EffectiveEnabled=false for everyone, POST /crash & Connect return crash_reports_off, 0 new rows stored.
	pol, err := h.adminClient(h.adminToken).GetDiagnosticsPolicy(ctx, &v1.GetDiagnosticsPolicyRequest{})
	if err != nil {
		t.Fatalf("GetDiagnosticsPolicy: %v", err)
	}
	if _, err := h.adminClient(h.adminToken).SetDiagnosticsPolicy(ctx, &v1.SetDiagnosticsPolicyRequest{
		CrashReportsEnabled: false,
		RetentionDays:       90,
		ExpectedVersion:     pol.GetPolicy().GetVersion(),
	}); err != nil {
		t.Fatalf("SetDiagnosticsPolicy(off): %v", err)
	}

	if eff, err := h.svc.EffectiveEnabled(ctx, "mem_bob"); err != nil || eff {
		t.Fatalf("admin OFF: expected EffectiveEnabled(mem_bob)=false, got %v err=%v", eff, err)
	}

	beforeCount := h.countClientErrors()
	resp, body = h.postCrash("/crash", h.bobToken, payload)
	if resp.StatusCode != http.StatusPreconditionFailed {
		t.Fatalf("admin OFF POST /crash: status=%d want=412 body=%s", resp.StatusCode, string(body))
	}
	if !strings.Contains(string(body), `"crash_reports_off"`) {
		t.Fatalf("expected crash_reports_off in HTTP body, got %s", string(body))
	}
	_, err = h.diagClient(h.bobToken).SubmitCrashReport(ctx, &v1.SubmitCrashReportRequest{
		Platform:    v1.ClientKind_CLIENT_KIND_WINDOWS,
		AppVersion:  "1.0",
		BuildNumber: "1",
		Stack:       "frame 0",
	})
	assertConnectErrorReason(t, err, connect.CodeFailedPrecondition, diagnostics.ReasonCrashReportsOff)

	_, err = h.diagClient(h.bobToken).SubmitDiagnostics(ctx, &v1.SubmitDiagnosticsRequest{
		Blob:       strings.Repeat("a", 64),
		Platform:   v1.ClientKind_CLIENT_KIND_WINDOWS,
		AppVersion: "1.0",
	})
	assertConnectErrorReason(t, err, connect.CodeFailedPrecondition, diagnostics.ReasonCrashReportsOff)

	if h.countClientErrors() != beforeCount {
		t.Fatalf("admin OFF stored %d new rows, want 0", h.countClientErrors()-beforeCount)
	}
}

// ---------- Acceptance Test 4: Retention Sweeper with Fake Clock ----------

func TestWP186_RetentionSweeperWithFakeClock(t *testing.T) {
	h := newWP186Harness(t)
	ctx := context.Background()

	// Day 0: insert row A.
	rowA, err := h.svc.SubmitCrashReport(ctx, diagnostics.CrashReportInput{
		MemberID:   "mem_alice",
		Platform:   diagnostics.PlatformMacOS,
		AppVersion: "1.0.0",
		Build:      "10",
		Stack:      "crash A",
	})
	if err != nil {
		t.Fatalf("submit row A: %v", err)
	}

	// Day 50: insert row B.
	h.clock.Advance(50 * 24 * time.Hour)
	rowB, err := h.svc.SubmitCrashReport(ctx, diagnostics.CrashReportInput{
		MemberID:   "mem_alice",
		Platform:   diagnostics.PlatformMacOS,
		AppVersion: "1.0.1",
		Build:      "11",
		Stack:      "crash B",
	})
	if err != nil {
		t.Fatalf("submit row B: %v", err)
	}

	// Day 91: row A is 91 days old (> 90d default), row B is 41 days old (< 90d).
	h.clock.Advance(41 * 24 * time.Hour)
	res, err := h.svc.PruneExpired(ctx)
	if err != nil {
		t.Fatalf("PruneExpired(90d): %v", err)
	}
	if res.Deleted != 1 || res.RetentionDays != 90 {
		t.Fatalf("PruneExpired(90d): deleted=%d days=%d, want deleted=1 days=90", res.Deleted, res.RetentionDays)
	}

	mine, err := h.svc.ListMyDiagnostics(ctx, "mem_alice", "", 50)
	if err != nil {
		t.Fatalf("ListMyDiagnostics: %v", err)
	}
	if len(mine.Reports) != 1 || mine.Reports[0].ID != rowB.ID || mine.Reports[0].ID == rowA.ID {
		t.Fatalf("expected only row B (%s) to remain, got %+v", rowB.ID, mine.Reports)
	}

	// Insert row C today, shorten retention to 7 days, and run DailyRetentionJob: row B (41d) deleted, row C (0d) kept!
	rowC, err := h.svc.SubmitCrashReport(ctx, diagnostics.CrashReportInput{
		MemberID:   "mem_alice",
		Platform:   diagnostics.PlatformMacOS,
		AppVersion: "1.0.2",
		Build:      "12",
		Stack:      "crash C",
	})
	if err != nil {
		t.Fatalf("submit row C: %v", err)
	}
	pol, err := h.svc.GetDiagnosticsPolicy(ctx, "mem_admin")
	if err != nil {
		t.Fatalf("GetDiagnosticsPolicy: %v", err)
	}
	if _, err := h.svc.SetDiagnosticsPolicy(ctx, diagnostics.SetPolicyInput{
		ActorID:             "mem_admin",
		ClientKind:          identity.ClientKindMacOS,
		CrashReportsEnabled: true,
		RetentionDays:       7,
		ExpectedVersion:     pol.Version,
	}); err != nil {
		t.Fatalf("SetDiagnosticsPolicy(7d): %v", err)
	}

	if err := h.svc.DailyRetentionJob(ctx); err != nil {
		t.Fatalf("DailyRetentionJob(7d): %v", err)
	}
	mine, err = h.svc.ListMyDiagnostics(ctx, "mem_alice", "", 50)
	if err != nil {
		t.Fatalf("ListMyDiagnostics after 7d prune: %v", err)
	}
	if len(mine.Reports) != 1 || mine.Reports[0].ID != rowC.ID || mine.RetentionDays != 7 {
		t.Fatalf("expected only row C (%s) with retention=7, got %+v", rowC.ID, mine)
	}
}

// ---------- Acceptance Test 5: My Diagnostics Isolation & Deletion ----------

func TestWP186_MyDiagnosticsIsolationAndDeletion(t *testing.T) {
	h := newWP186Harness(t)
	ctx := context.Background()

	// Alice submits 3 reports, Bob submits 2 reports.
	var aliceIDs, bobIDs []string
	for i := 0; i < 3; i++ {
		h.clock.Advance(time.Minute)
		r, err := h.svc.SubmitCrashReport(ctx, diagnostics.CrashReportInput{
			MemberID:   "mem_alice",
			Platform:   diagnostics.PlatformMacOS,
			AppVersion: "1.0.0",
			Build:      "1",
			Stack:      "alice secret stack frame " + string(rune('A'+i)),
		})
		if err != nil {
			t.Fatalf("alice submit %d: %v", i, err)
		}
		aliceIDs = append(aliceIDs, r.ID)
	}
	for i := 0; i < 2; i++ {
		h.clock.Advance(time.Minute)
		r, err := h.svc.SubmitCrashReport(ctx, diagnostics.CrashReportInput{
			MemberID:   "mem_bob",
			Platform:   diagnostics.PlatformWindows,
			AppVersion: "1.0.0",
			Build:      "1",
			Stack:      "bob stack frame " + string(rune('X'+i)),
		})
		if err != nil {
			t.Fatalf("bob submit %d: %v", i, err)
		}
		bobIDs = append(bobIDs, r.ID)
	}

	// Pagination check on Alice's diagnostics (pageSize=2 -> 2 then 1).
	p1, err := h.svc.ListMyDiagnostics(ctx, "mem_alice", "", 2)
	if err != nil || len(p1.Reports) != 2 || p1.NextPageToken == "" {
		t.Fatalf("alice page 1: len=%d next=%q err=%v", len(p1.Reports), p1.NextPageToken, err)
	}
	p2, err := h.svc.ListMyDiagnostics(ctx, "mem_alice", p1.NextPageToken, 2)
	if err != nil || len(p2.Reports) != 1 || p2.NextPageToken != "" {
		t.Fatalf("alice page 2: len=%d next=%q err=%v", len(p2.Reports), p2.NextPageToken, err)
	}
	// Newest-first ordering check.
	if p1.Reports[0].ID != aliceIDs[2] || p1.Reports[1].ID != aliceIDs[1] || p2.Reports[0].ID != aliceIDs[0] {
		t.Fatalf("expected newest-first order %v, got [%s %s %s]", aliceIDs, p1.Reports[0].ID, p1.Reports[1].ID, p2.Reports[0].ID)
	}

	// Alice tries to delete Bob's diagnostic -> REFUSED! Bob's rows remain untouched.
	_, err = h.meClient(h.aliceToken).DeleteMyDiagnostic(ctx, &v1.DeleteMyDiagnosticRequest{Id: bobIDs[0]})
	assertConnectErrorReason(t, err, connect.CodePermissionDenied, diagnostics.ReasonRole)

	// Even an admin calling DeleteMyDiagnostic cannot delete Bob's row via MeService!
	_, err = h.meClient(h.adminToken).DeleteMyDiagnostic(ctx, &v1.DeleteMyDiagnosticRequest{Id: bobIDs[0]})
	assertConnectErrorReason(t, err, connect.CodePermissionDenied, diagnostics.ReasonRole)

	// Nonexistent ID -> not_found.
	_, err = h.meClient(h.aliceToken).DeleteMyDiagnostic(ctx, &v1.DeleteMyDiagnosticRequest{Id: "cer_nonexistent"})
	assertConnectErrorReason(t, err, connect.CodeNotFound, "")

	// Alice deletes one of her own diagnostics -> succeeds.
	if _, err := h.meClient(h.aliceToken).DeleteMyDiagnostic(ctx, &v1.DeleteMyDiagnosticRequest{Id: aliceIDs[0]}); err != nil {
		t.Fatalf("DeleteMyDiagnostic(alice own): %v", err)
	}

	// DeleteAllMyDiagnostics requires confirm=true.
	_, err = h.meClient(h.aliceToken).DeleteAllMyDiagnostics(ctx, &v1.DeleteAllMyDiagnosticsRequest{Confirm: false})
	assertConnectErrorReason(t, err, connect.CodeInvalidArgument, "")

	// Alice deletes all of her remaining diagnostics (2 left).
	delAllResp, err := h.meClient(h.aliceToken).DeleteAllMyDiagnostics(ctx, &v1.DeleteAllMyDiagnosticsRequest{Confirm: true})
	if err != nil {
		t.Fatalf("DeleteAllMyDiagnostics(alice): %v", err)
	}
	if delAllResp.GetDeleted() != 2 {
		t.Fatalf("DeleteAllMyDiagnostics deleted=%d, want 2", delAllResp.GetDeleted())
	}

	// Alice now has 0 rows; Bob STILL has both of his rows untouched!
	aliceList, err := h.meClient(h.aliceToken).ListMyDiagnostics(ctx, &v1.ListMyDiagnosticsRequest{})
	if err != nil || len(aliceList.GetReports()) != 0 {
		t.Fatalf("expected 0 reports for Alice, got %d err=%v", len(aliceList.GetReports()), err)
	}
	bobList, err := h.meClient(h.bobToken).ListMyDiagnostics(ctx, &v1.ListMyDiagnosticsRequest{})
	if err != nil || len(bobList.GetReports()) != 2 {
		t.Fatalf("expected Bob's 2 reports untouched, got %d err=%v", len(bobList.GetReports()), err)
	}

	// Audit log recorded diagnostics.deleted with counts and ZERO stack content.
	delAudits := h.queryAudit("diagnostics.deleted")
	if len(delAudits) != 2 {
		t.Fatalf("expected 2 diagnostics.deleted audit rows, got %d", len(delAudits))
	}
	for _, row := range delAudits {
		if strings.Contains(row.Details, "alice secret stack") {
			t.Fatalf("diagnostics.deleted audit row must never contain stack content: %s", row.Details)
		}
	}
	rep, err := audit.Verify(ctx, h.st)
	if err != nil || !rep.OK {
		t.Fatalf("audit verify failed: ok=%v err=%v", rep.OK, err)
	}
}

// ---------- Acceptance Test 6: Spike Detection (20 in 1h AND >3 Members in 1h) ----------

func TestWP186_SpikeAlertCountAndMembers(t *testing.T) {
	t.Run("20_reports_within_1h_raises_exactly_one_warning_alert", func(t *testing.T) {
		h := newWP186Harness(t)
		ctx := context.Background()

		// Submit 19 reports of one stack_hash (with varying ASLR addresses so normalization is exercised too!).
		for i := 0; i < 19; i++ {
			h.clock.Advance(time.Minute)
			_, err := h.svc.SubmitCrashReport(ctx, diagnostics.CrashReportInput{
				MemberID:   "mem_alice",
				Platform:   diagnostics.PlatformMacOS,
				AppVersion: "1.5.0",
				Build:      "500",
				Stack:      "0   GuildHallMac   0x0000000104a2b1" + hexByte(i) + " SessionActor.refresh() + " + string(rune('1'+(i%9))),
			})
			if err != nil {
				t.Fatalf("submit %d: %v", i, err)
			}
		}
		if got := len(h.alerts.list()); got != 0 {
			t.Fatalf("19 reports must not raise spike alert yet, got %d", got)
		}

		// 20th report within 1 hour raises EXACTLY ONE client_error_spike warning alert!
		h.clock.Advance(time.Minute)
		stored20, err := h.svc.SubmitCrashReport(ctx, diagnostics.CrashReportInput{
			MemberID:   "mem_alice",
			Platform:   diagnostics.PlatformMacOS,
			AppVersion: "1.5.0",
			Build:      "500",
			Stack:      "0   GuildHallMac   0x0000000109ff2200 SessionActor.refresh() + 99",
		})
		if err != nil {
			t.Fatalf("submit 20th: %v", err)
		}

		// Reports 21..25 within the same hour MUST NOT emit duplicate alerts!
		for i := 20; i < 25; i++ {
			h.clock.Advance(time.Minute)
			if _, err := h.svc.SubmitCrashReport(ctx, diagnostics.CrashReportInput{
				MemberID:   "mem_alice",
				Platform:   diagnostics.PlatformMacOS,
				AppVersion: "1.5.0",
				Build:      "500",
				Stack:      "0   GuildHallMac   0x0000000109ff33" + hexByte(i) + " SessionActor.refresh() + 42",
			}); err != nil {
				t.Fatalf("submit %d: %v", i, err)
			}
		}

		raised := h.alerts.list()
		if len(raised) != 1 {
			t.Fatalf("expected EXACTLY 1 client_error_spike alert for 25 reports in 1h, got %d", len(raised))
		}
		a := raised[0]
		if a.Kind != diagnostics.AlertKindClientErrorSpike || a.Severity != diagnostics.AlertSeverityWarning {
			t.Fatalf("unexpected alert kind/severity: %+v", a)
		}
		if a.Source != diagnostics.AlertSourceDiagnostics || a.TitleKey != diagnostics.AlertTitleKeyClientErrorSpike {
			t.Fatalf("unexpected alert source/title_key: %+v", a)
		}
		if a.DedupeKey != "client_error_spike:"+stored20.StackHash {
			t.Fatalf("unexpected dedupe_key %q, want client_error_spike:%s", a.DedupeKey, stored20.StackHash)
		}
		if a.Detail["count"] != 20 {
			t.Fatalf("expected detail count=20, got %v", a.Detail["count"])
		}
		if _, hasStack := a.Detail["stack"]; hasStack {
			t.Fatalf("alert detail must never contain stack text")
		}
	})

	t.Run("rolling_1h_window_does_not_fire_across_expired_hour", func(t *testing.T) {
		h := newWP186Harness(t)
		ctx := context.Background()

		// 15 reports at T0, then 61 minutes later 15 more reports -> never 20 in any 1h window -> 0 alerts!
		for i := 0; i < 15; i++ {
			if _, err := h.svc.SubmitCrashReport(ctx, diagnostics.CrashReportInput{
				MemberID:   "mem_alice",
				Platform:   diagnostics.PlatformH5,
				AppVersion: "1.0",
				Build:      "1",
				Stack:      "TypeError: rolling window check",
			}); err != nil {
				t.Fatalf("batch1 %d: %v", i, err)
			}
		}
		h.clock.Advance(61 * time.Minute)
		for i := 0; i < 15; i++ {
			if _, err := h.svc.SubmitCrashReport(ctx, diagnostics.CrashReportInput{
				MemberID:   "mem_alice",
				Platform:   diagnostics.PlatformH5,
				AppVersion: "1.0",
				Build:      "1",
				Stack:      "TypeError: rolling window check",
			}); err != nil {
				t.Fatalf("batch2 %d: %v", i, err)
			}
		}
		if got := len(h.alerts.list()); got != 0 {
			t.Fatalf("expected 0 alerts when 15+15 reports are >1h apart, got %d", got)
		}
	})

	t.Run("more_than_3_distinct_members_in_1h_raises_exactly_one_warning_alert", func(t *testing.T) {
		h := newWP186Harness(t)
		ctx := context.Background()

		sharedStack := "FatalError: shared crash across devices"
		// 3 distinct members -> NOT > 3 yet -> 0 alerts.
		for _, mid := range []string{"mem_alice", "mem_bob", "mem_charlie"} {
			h.clock.Advance(time.Minute)
			if _, err := h.svc.SubmitCrashReport(ctx, diagnostics.CrashReportInput{
				MemberID:   mid,
				Platform:   diagnostics.PlatformIOS,
				AppVersion: "1.0",
				Build:      "77",
				Stack:      sharedStack,
			}); err != nil {
				t.Fatalf("submit %s: %v", mid, err)
			}
		}
		if got := len(h.alerts.list()); got != 0 {
			t.Fatalf("3 distinct members must not raise alert (>3 required), got %d", got)
		}

		// 4th distinct member (> 3) -> raises EXACTLY ONE warning alert!
		h.clock.Advance(time.Minute)
		if _, err := h.svc.SubmitCrashReport(ctx, diagnostics.CrashReportInput{
			MemberID:   "mem_dana",
			Platform:   diagnostics.PlatformIOS,
			AppVersion: "1.0",
			Build:      "77",
			Stack:      sharedStack,
		}); err != nil {
			t.Fatalf("submit dana: %v", err)
		}

		// 5th distinct member in same hour -> deduplicated, STILL exactly 1 alert!
		h.clock.Advance(time.Minute)
		if _, err := h.svc.SubmitCrashReport(ctx, diagnostics.CrashReportInput{
			MemberID:   "mem_eve",
			Platform:   diagnostics.PlatformIOS,
			AppVersion: "1.0",
			Build:      "77",
			Stack:      sharedStack,
		}); err != nil {
			t.Fatalf("submit eve: %v", err)
		}

		raised := h.alerts.list()
		if len(raised) != 1 {
			t.Fatalf("expected EXACTLY 1 spike alert for 5 members in 1h, got %d", len(raised))
		}
		if raised[0].Kind != diagnostics.AlertKindClientErrorSpike || raised[0].Severity != diagnostics.AlertSeverityWarning {
			t.Fatalf("unexpected alert: %+v", raised[0])
		}
		if raised[0].Detail["member_count"] != 4 || raised[0].Detail["trigger"] != "members" {
			t.Fatalf("unexpected member spike detail: %+v", raised[0].Detail)
		}
	})
}

// ---------- Acceptance Test 7: Admin ListClientErrors Filters, Grouping, SubmitDiagnostics, Rate Limit ----------

func TestWP186_AdminFilteringManualBundleAndRateLimit(t *testing.T) {
	t.Run("admin_list_filters_and_grouping", func(t *testing.T) {
		h := newWP186Harness(t)
		ctx := context.Background()

		t1 := h.clock.UnixMilli()
		r1, err := h.svc.SubmitCrashReport(ctx, diagnostics.CrashReportInput{
			MemberID:   "mem_alice",
			Platform:   diagnostics.PlatformMacOS,
			AppVersion: "1.0.0",
			Build:      "10",
			Kind:       diagnostics.KindCrash,
			Stack:      "SharedCrash.run() + 10",
		})
		if err != nil {
			t.Fatalf("submit r1: %v", err)
		}
		h.clock.Advance(5 * time.Minute)
		t2 := h.clock.UnixMilli()
		_, err = h.svc.SubmitCrashReport(ctx, diagnostics.CrashReportInput{
			MemberID:   "mem_bob",
			Platform:   diagnostics.PlatformWindows,
			AppVersion: "1.1.0",
			Build:      "12",
			Kind:       diagnostics.KindCrash,
			Stack:      "SharedCrash.run() + 24",
		})
		if err != nil {
			t.Fatalf("submit r2: %v", err)
		}
		h.clock.Advance(5 * time.Minute)
		_, err = h.svc.SubmitCrashReport(ctx, diagnostics.CrashReportInput{
			MemberID:   "mem_charlie",
			Platform:   diagnostics.PlatformAndroid,
			AppVersion: "1.1.0",
			Build:      "15",
			Kind:       diagnostics.KindHang,
			Stack:      "MainThreadHang.wait()",
		})
		if err != nil {
			t.Fatalf("submit r3: %v", err)
		}

		// Go Service returns both Rows and Groups.
		allRes, err := h.svc.ListClientErrors(ctx, diagnostics.ListClientErrorsFilter{ActorID: "mem_admin"})
		if err != nil {
			t.Fatalf("ListClientErrors(all): %v", err)
		}
		if len(allRes.Rows) != 3 || len(allRes.Groups) != 2 {
			t.Fatalf("expected 3 rows and 2 groups, got rows=%d groups=%d", len(allRes.Rows), len(allRes.Groups))
		}

		// Filter by stack_hash of SharedCrash: count=2, platforms=[macos, windows], versions=[1.0.0, 1.1.0], members=2.
		byHash, err := h.adminClient(h.adminToken).ListClientErrors(ctx, &v1.ListClientErrorsRequest{
			StackHash: r1.StackHash,
		})
		if err != nil {
			t.Fatalf("ListClientErrors(stack_hash): %v", err)
		}
		if len(byHash.GetGroups()) != 1 {
			t.Fatalf("expected 1 group, got %d", len(byHash.GetGroups()))
		}
		g := byHash.GetGroups()[0]
		if g.GetCount() != 2 || g.GetMemberCount() != 2 || g.GetFirstSeen() != t1 || g.GetLastSeen() != t2 {
			t.Fatalf("unexpected group summary: %+v", g)
		}
		if len(g.GetPlatforms()) != 2 || len(g.GetAppVersions()) != 2 {
			t.Fatalf("expected 2 platforms & 2 versions, got %+v", g)
		}

		// Filter by kind=hang.
		byKind, err := h.adminClient(h.adminToken).ListClientErrors(ctx, &v1.ListClientErrorsRequest{
			Kind: v1.ClientErrorKind_CLIENT_ERROR_KIND_HANG,
		})
		if err != nil || len(byKind.GetGroups()) != 1 || byKind.GetGroups()[0].GetSample().GetKind() != v1.ClientErrorKind_CLIENT_ERROR_KIND_HANG {
			t.Fatalf("filter by kind=hang failed: resp=%+v err=%v", byKind, err)
		}

		// Filter by platform=macos & app_version=1.0.0.
		byPlatVer, err := h.adminClient(h.adminToken).ListClientErrors(ctx, &v1.ListClientErrorsRequest{
			Platform:   v1.ClientKind_CLIENT_KIND_MACOS,
			AppVersion: "1.0.0",
		})
		if err != nil || len(byPlatVer.GetGroups()) != 1 || byPlatVer.GetGroups()[0].GetCount() != 1 {
			t.Fatalf("filter by platform+version failed: resp=%+v err=%v", byPlatVer, err)
		}

		// Filter by since=t2 excludes r1.
		bySince, err := h.adminClient(h.adminToken).ListClientErrors(ctx, &v1.ListClientErrorsRequest{
			Since: proto.Int64(t2),
		})
		if err != nil {
			t.Fatalf("filter by since: %v", err)
		}
		total := int32(0)
		for _, grp := range bySince.GetGroups() {
			total += grp.GetCount()
		}
		if total != 2 {
			t.Fatalf("filter by since=t2 expected 2 errors, got %d", total)
		}
	})

	t.Run("submit_diagnostics_bundle_pins_blob_and_scrubs_note", func(t *testing.T) {
		h := newWP186Harness(t)
		ctx := context.Background()

		meta, err := h.blobs.Put(ctx, strings.NewReader("diagnostic-log-bundle"), blob.PutOptions{Class: blob.ClassDiagnostics})
		if err != nil {
			t.Fatalf("put blob: %v", err)
		}
		resp, err := h.diagClient(h.aliceToken).SubmitDiagnostics(ctx, &v1.SubmitDiagnosticsRequest{
			Blob:       meta.SHA256,
			Platform:   v1.ClientKind_CLIENT_KIND_MACOS,
			AppVersion: "1.2.0",
			Note:       "manual bundle token=sk-ant-api03-SecretBundleToken99999",
		})
		if err != nil {
			t.Fatalf("SubmitDiagnostics: %v", err)
		}
		if !strings.HasPrefix(resp.GetId(), "cer_") {
			t.Fatalf("expected cer_ id, got %q", resp.GetId())
		}

		stMeta, err := h.blobs.Stat(ctx, meta.SHA256)
		if err != nil || stMeta.Refs != 1 {
			t.Fatalf("expected blob ref count 1, got refs=%d err=%v", stMeta.Refs, err)
		}
		mine, err := h.meClient(h.aliceToken).ListMyDiagnostics(ctx, &v1.ListMyDiagnosticsRequest{})
		if err != nil || len(mine.GetReports()) != 1 {
			t.Fatalf("expected 1 report in My diagnostics, got %d err=%v", len(mine.GetReports()), err)
		}
		if strings.Contains(mine.GetReports()[0].GetStack(), "SecretBundleToken") {
			t.Fatalf("bundle note secret leaked: %q", mine.GetReports()[0].GetStack())
		}

		// Unknown blob sha256 returns not_found.
		_, err = h.diagClient(h.aliceToken).SubmitDiagnostics(ctx, &v1.SubmitDiagnosticsRequest{
			Blob:       strings.Repeat("f", 64),
			Platform:   v1.ClientKind_CLIENT_KIND_MACOS,
			AppVersion: "1.2.0",
		})
		assertConnectErrorReason(t, err, connect.CodeNotFound, "")
	})

	t.Run("optional_per_device_hourly_rate_limit", func(t *testing.T) {
		h := newWP186Harness(t, func(opts *diagnostics.Options) {
			opts.MaxReportsPerDevicePerHour = 10
		})
		payload := []byte(`{"platform":"macos","app_version":"1.0","build":"1","stack":"rate limit test"}`)
		for i := 0; i < 10; i++ {
			resp, body := h.postCrash("/crash", h.aliceToken, payload)
			if resp.StatusCode != http.StatusCreated {
				t.Fatalf("report %d failed unexpectedly: status=%d body=%s", i, resp.StatusCode, string(body))
			}
		}
		// 11th report from same device within 1 hour -> HTTP 429 rate_limit.
		resp, body := h.postCrash("/crash", h.aliceToken, payload)
		if resp.StatusCode != http.StatusTooManyRequests || !strings.Contains(string(body), `"rate_limit"`) {
			t.Fatalf("expected 429 rate_limit on 11th report, got status=%d body=%s", resp.StatusCode, string(body))
		}
		// Advancing fake clock 1h + 1s resets the sliding window.
		h.clock.Advance(time.Hour + time.Second)
		resp, body = h.postCrash("/crash", h.aliceToken, payload)
		if resp.StatusCode != http.StatusCreated {
			t.Fatalf("expected 201 after 1h window elapsed, got status=%d body=%s", resp.StatusCode, string(body))
		}
	})
}

func hexByte(n int) string {
	const digits = "0123456789abcdef"
	return string([]byte{digits[(n>>4)&0xf], digits[n&0xf]})
}

type staticPrivacyChecker bool

func (p staticPrivacyChecker) NeedsPrivacyAck(context.Context, string) (bool, error) {
	return bool(p), nil
}

func TestWP186_ConcurrentSpikeAndHTTPEdgeCases(t *testing.T) {
	t.Run("concurrent_burst_raises_exactly_one_spike_alert", func(t *testing.T) {
		h := newWP186Harness(t)
		ctx := context.Background()

		const workers = 24
		var wg sync.WaitGroup
		errCh := make(chan error, workers)
		for i := 0; i < workers; i++ {
			wg.Add(1)
			go func(idx int) {
				defer wg.Done()
				_, err := h.svc.SubmitCrashReport(ctx, diagnostics.CrashReportInput{
					MemberID:   "mem_alice",
					Platform:   diagnostics.PlatformMacOS,
					AppVersion: "2.0.0",
					Build:      "888",
					Stack:      "0   GuildHallMac   0x0000000104a200" + hexByte(idx) + " ConcurrentCrash.boom() + 12",
				})
				if err != nil {
					errCh <- err
				}
			}(i)
		}
		wg.Wait()
		close(errCh)
		for err := range errCh {
			t.Fatalf("concurrent submit failed: %v", err)
		}
		if got := len(h.alerts.list()); got != 1 {
			t.Fatalf("expected exactly 1 spike alert under %d concurrent submits, got %d", workers, got)
		}
	})

	t.Run("http_method_path_trailing_json_conflicts_privacy_and_recovering", func(t *testing.T) {
		h := newWP186Harness(t)

		// Wrong HTTP method -> 405.
		req, _ := http.NewRequest(http.MethodGet, h.httpSrv.URL+"/crash", nil)
		req.Header.Set("Authorization", "Bearer "+h.aliceToken)
		resp, err := h.httpSrv.Client().Do(req)
		if err != nil {
			t.Fatalf("GET /crash: %v", err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusMethodNotAllowed {
			t.Fatalf("GET /crash: status=%d want=405", resp.StatusCode)
		}

		// Trailing JSON object -> 400 invalid_argument.
		resp, _ = h.postCrash("/crash", h.aliceToken, []byte(`{"platform":"macos","app_version":"1.0","build":"1","stack":"x"}{"extra":true}`))
		if resp.StatusCode != http.StatusBadRequest {
			t.Fatalf("trailing JSON: status=%d want=400", resp.StatusCode)
		}

		// Conflicting build vs build_number -> 400 invalid_argument.
		resp, _ = h.postCrash("/crash", h.aliceToken, []byte(`{"platform":"macos","app_version":"1.0","build":"1","build_number":"2","stack":"x"}`))
		if resp.StatusCode != http.StatusBadRequest {
			t.Fatalf("conflicting build: status=%d want=400", resp.StatusCode)
		}

		// Privacy gate + recovering gate on standalone HTTPHandler.
		privHandler, err := diagnostics.NewHTTPHandler(h.svc, diagnostics.HTTPConfig{
			Verifier: h.tokens,
			Privacy:  staticPrivacyChecker(true),
		})
		if err != nil {
			t.Fatalf("NewHTTPHandler(privacy): %v", err)
		}
		rec := httptest.NewRecorder()
		postReq := httptest.NewRequest(http.MethodPost, "/crash", strings.NewReader(`{"platform":"macos","app_version":"1.0","build":"1","stack":"x"}`))
		postReq.Header.Set("Authorization", "Bearer "+h.aliceToken)
		privHandler.ServeHTTP(rec, postReq)
		if rec.Code != http.StatusPreconditionFailed || !strings.Contains(rec.Body.String(), `"privacy_ack_required"`) {
			t.Fatalf("privacy gate: status=%d body=%s", rec.Code, rec.Body.String())
		}

		recovHandler, err := diagnostics.NewHTTPHandler(h.svc, diagnostics.HTTPConfig{
			Verifier:   h.tokens,
			Recovering: func() bool { return true },
		})
		if err != nil {
			t.Fatalf("NewHTTPHandler(recovering): %v", err)
		}
		rec = httptest.NewRecorder()
		recovHandler.ServeHTTP(rec, postReq)
		if rec.Code != http.StatusServiceUnavailable || !strings.Contains(rec.Body.String(), `"hub_recovering"`) {
			t.Fatalf("recovering gate: status=%d body=%s", rec.Code, rec.Body.String())
		}

		// Unknown path -> 404.
		rec = httptest.NewRecorder()
		badPathReq := httptest.NewRequest(http.MethodPost, "/crash/unknown", strings.NewReader(`{}`))
		privHandler.ServeHTTP(rec, badPathReq)
		if rec.Code != http.StatusNotFound {
			t.Fatalf("unknown path: status=%d want=404", rec.Code)
		}

		if h.countClientErrors() != 0 {
			t.Fatalf("rejected HTTP edge-case requests stored %d rows, want 0", h.countClientErrors())
		}
	})

	t.Run("admin_list_client_errors_pagination", func(t *testing.T) {
		h := newWP186Harness(t)
		ctx := context.Background()

		for i := 0; i < 4; i++ {
			h.clock.Advance(time.Minute)
			if _, err := h.svc.SubmitCrashReport(ctx, diagnostics.CrashReportInput{
				MemberID:   "mem_alice",
				Platform:   diagnostics.PlatformMacOS,
				AppVersion: "1.0.0",
				Build:      "1",
				Stack:      "UniqueCrashFunc_" + string(rune('A'+i)) + "()",
			}); err != nil {
				t.Fatalf("submit %d: %v", i, err)
			}
		}

		p1, err := h.svc.ListClientErrors(ctx, diagnostics.ListClientErrorsFilter{ActorID: "mem_admin", PageSize: 2})
		if err != nil || len(p1.Groups) != 2 || p1.NextPageToken == "" {
			t.Fatalf("admin page 1: len=%d next=%q err=%v", len(p1.Groups), p1.NextPageToken, err)
		}
		p2, err := h.svc.ListClientErrors(ctx, diagnostics.ListClientErrorsFilter{ActorID: "mem_admin", PageSize: 2, PageToken: p1.NextPageToken})
		if err != nil || len(p2.Groups) != 2 || p2.NextPageToken != "" {
			t.Fatalf("admin page 2: len=%d next=%q err=%v", len(p2.Groups), p2.NextPageToken, err)
		}
		if p1.Groups[0].StackHash == p2.Groups[0].StackHash {
			t.Fatalf("pagination returned duplicate group across pages")
		}
	})
}
