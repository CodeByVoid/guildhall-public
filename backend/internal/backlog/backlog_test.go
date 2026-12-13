package backlog_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/rand/v2"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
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
	"github.com/CodeByVoid/guildhall/backend/internal/backlog"
	"github.com/CodeByVoid/guildhall/backend/internal/feishu"
	"github.com/CodeByVoid/guildhall/backend/internal/identity"
	"github.com/CodeByVoid/guildhall/backend/internal/larkcli"
	"github.com/CodeByVoid/guildhall/backend/internal/limits"
	"github.com/CodeByVoid/guildhall/backend/internal/outbox"
	"github.com/CodeByVoid/guildhall/backend/internal/secrets"
	"github.com/CodeByVoid/guildhall/backend/internal/store"
	"github.com/CodeByVoid/guildhall/backend/internal/stream"
	"github.com/CodeByVoid/guildhall/backend/internal/stream/reducers"
	"github.com/CodeByVoid/guildhall/backend/internal/testkit"
	"github.com/CodeByVoid/guildhall/backend/internal/tokens"
)

// ---------- Shared Test Harness ----------

type testUserTokens struct {
	mu     sync.Mutex
	tokens map[string]string
}

func (u *testUserTokens) GetFeishuUserToken(_ context.Context, memberID string) (tokens.FeishuHandout, error) {
	u.mu.Lock()
	defer u.mu.Unlock()
	raw, ok := u.tokens[memberID]
	if !ok {
		return tokens.FeishuHandout{}, fmt.Errorf("missing token for %s", memberID)
	}
	return tokens.FeishuHandout{
		MemberID: memberID,
		Token:    secrets.NewSecret(raw),
	}, nil
}

type recordedAlert struct {
	subjectRef string
	dedupeKey  string
	detail     string
}

type backlogTestEnv struct {
	t         *testing.T
	clock     *testkit.FakeClock
	store     *store.Store
	auditLog  *audit.Log
	outboxReg *outbox.Registry
	outboxEng *outbox.Engine
	fakeBase  *larkcli.FakeBaseServer
	larkCLI   *larkcli.Client
	filter    *feishu.OutputFilter
	svc       *backlog.Service
	handler   *backlog.Handler

	alertsMu sync.Mutex
	alerts   []recordedAlert
}

type harnessOpts struct {
	fakeBase    *larkcli.FakeBaseServer
	startOutbox bool
	baseApp     string // if empty, project has no feishu_base_app (local_only)
}

func newBacklogTestEnv(t *testing.T, opts harnessOpts) *backlogTestEnv {
	t.Helper()
	clk := testkit.NewClock(time.Date(2026, 12, 13, 9, 0, 0, 0, time.UTC))
	dbPath := filepath.Join(t.TempDir(), "guildhall.db")
	caps := limits.For(limits.Lean, limits.DiskNormal)
	st, err := store.Open(context.Background(), store.Options{
		Path:           dbPath,
		CacheSizeBytes: int64(caps.SQLiteCacheBytes()),
		MmapSizeBytes:  int64(caps.SQLiteMmapBytes()),
		Readers:        caps.SQLiteReaders(),
		Now:            clk.Now,
	})
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	auditLog, err := audit.Open(st, audit.Options{Now: clk.Now})
	if err != nil {
		t.Fatalf("audit.Open: %v", err)
	}

	fakeBase := opts.fakeBase
	if fakeBase == nil {
		fakeBase = larkcli.NewFakeBaseServer(clk.Now)
	}
	flt := feishu.NewOutputFilter(nil)
	userToks := &testUserTokens{
		tokens: map[string]string{
			"mem_alice": "u-gAliceUserToken1234567890abcdef",
			"mem_bob":   "u-gBobUserToken0987654321fedcba",
		},
	}
	cli, err := larkcli.New(larkcli.Config{
		APIBase:           "https://open.feishu.cn",
		Domain:            "feishu",
		StrictChinaTenant: true,
		Profile:           limits.Standard,
		Runner:            fakeBase,
		UserTokens:        userToks,
		BotTokens:         larkcli.StaticBotToken(secrets.NewSecret("t-gBotTenantToken1234567890abcdef")),
		RateLimiter: feishu.NewRateLimiter(feishu.RateLimiterOptions{
			Limits: map[feishu.APIFamily]feishu.FamilyLimit{
				feishu.FamilyBitable: {RatePerSec: 1000, Burst: 1000},
				feishu.FamilyDoc:     {RatePerSec: 1000, Burst: 1000},
				feishu.FamilyIM:      {RatePerSec: 1000, Burst: 1000},
			},
			Now: clk.Now,
			Sleep: func(_ context.Context, d time.Duration) error {
				clk.Advance(d)
				return nil
			},
		}),
		Filter: flt,
		Now:    clk.Now,
		Sleep: func(_ context.Context, d time.Duration) error {
			clk.Advance(d)
			return nil
		},
	})
	if err != nil {
		t.Fatalf("larkcli.New: %v", err)
	}

	reg := outbox.DefaultRegistry()
	eng, err := outbox.New(st, outbox.Config{
		Registry: reg,
		Workers:  2,
		Audit:    outbox.NewAuditSink(auditLog),
		Now:      clk.Now,
	})
	if err != nil {
		t.Fatalf("outbox.New: %v", err)
	}

	env := &backlogTestEnv{
		t:         t,
		clock:     clk,
		store:     st,
		auditLog:  auditLog,
		outboxReg: reg,
		outboxEng: eng,
		fakeBase:  fakeBase,
		larkCLI:   cli,
		filter:    flt,
	}

	svc, err := backlog.NewService(backlog.Deps{
		Store:   st,
		Outbox:  eng,
		LarkCLI: cli,
		Audit:   auditLog,
		Filter:  flt,
		Now:     clk.Now,
		Alerts: backlog.AlertSinkFunc(func(_ context.Context, subjectRef, dedupeKey, detail string) error {
			env.alertsMu.Lock()
			env.alerts = append(env.alerts, recordedAlert{subjectRef: subjectRef, dedupeKey: dedupeKey, detail: detail})
			env.alertsMu.Unlock()
			return nil
		}),
	})
	if err != nil {
		t.Fatalf("backlog.NewService: %v", err)
	}
	if err := svc.RegisterOutbox(reg); err != nil {
		t.Fatalf("svc.RegisterOutbox: %v", err)
	}
	env.svc = svc
	env.handler = backlog.NewHandler(svc, nil)

	// Seed organization, members, and project in SQLite.
	if err := st.Tx(context.Background(), func(w *store.Writer) error {
		if _, err := w.ExecContext(context.Background(),
			`INSERT INTO organization (id, name, kind, created_at) VALUES ('org_1', 'Guild Org', 'company', 1000)`); err != nil {
			return err
		}
		if _, err := w.ExecContext(context.Background(),
			`INSERT INTO member (id, feishu_open_id, name, language, status) VALUES
			 ('mem_alice', 'ou_alice', 'Alice', 'en', 'active'),
			 ('mem_bob', 'ou_bob', 'Bob', 'zh-Hans', 'active')`); err != nil {
			return err
		}
		_, err := w.ExecContext(context.Background(),
			`INSERT INTO project (id, org_id, name, stage, default_backend, feishu_base_app, created_at)
			 VALUES ('prj_alpha', 'org_1', 'Alpha', 'build', 'hermes', ?, 1000)`,
			opts.baseApp)
		return err
	}); err != nil {
		t.Fatalf("seed project: %v", err)
	}

	if opts.startOutbox {
		outboxCtx, cancel := context.WithCancel(context.Background())
		if err := eng.Start(outboxCtx); err != nil {
			cancel()
			t.Fatalf("outbox.Start: %v", err)
		}
		t.Cleanup(func() {
			cancel()
			eng.Stop()
		})
	}
	return env
}

func (e *backlogTestEnv) drainOutbox(ctx context.Context) {
	e.t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		planned, err := e.outboxEng.List(ctx, outbox.ListFilter{
			Kinds:  []outbox.Kind{outbox.KindFeishuBaseWrite},
			States: []outbox.State{outbox.StatePlanned, outbox.StateExecuting},
			Limit:  500,
		})
		if err != nil {
			e.t.Fatalf("outbox.List: %v", err)
		}
		if len(planned) == 0 {
			return
		}
		// If worker pool is not running, execute synchronously in order.
		for _, se := range planned {
			if se.State == outbox.StatePlanned {
				if _, err := e.outboxEng.Execute(ctx, se.ID); err != nil {
					// Ignore errors for tests that intentionally inject failures or wait for async pool.
					continue
				}
			}
		}
		time.Sleep(5 * time.Millisecond)
	}
	e.t.Fatalf("timed out waiting for outbox to drain")
}

func (e *backlogTestEnv) waitOutboxEmpty(ctx context.Context) {
	e.t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		open, err := e.outboxEng.List(ctx, outbox.ListFilter{
			Kinds:  []outbox.Kind{outbox.KindFeishuBaseWrite},
			States: []outbox.State{outbox.StatePlanned, outbox.StateExecuting},
			Limit:  500,
		})
		if err != nil {
			e.t.Fatalf("outbox.List: %v", err)
		}
		if len(open) == 0 {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	e.t.Fatalf("timed out waiting for background outbox pool to finish")
}

func ctxAsMember(memberID string) context.Context {
	return identity.WithSession(context.Background(), identity.Session{
		MemberID:   memberID,
		DeviceID:   "dev_test",
		ClientKind: identity.ClientKindMacOS,
	})
}

// ---------- Unit Tests ----------

func TestSortKeyOrderingAndRebalance(t *testing.T) {
	// 1. 200 sequential appends stay strictly ascending and compact.
	var keys []string
	prev := ""
	for range 200 {
		k := backlog.SortKeyAfter(prev)
		if prev != "" && prev >= k {
			t.Fatalf("SortKeyAfter(%q) = %q not strictly greater", prev, k)
		}
		if strings.HasSuffix(k, "0") {
			t.Fatalf("SortKeyAfter produced trailing '0': %q", k)
		}
		keys = append(keys, k)
		prev = k
	}

	// 2. 200 sequential prepends stay strictly descending (so reversed list is strictly ascending).
	next := keys[0]
	for range 200 {
		k, ok := backlog.SortKeyBefore(next)
		if !ok || k >= next {
			t.Fatalf("SortKeyBefore(%q) = (%q, %v) invalid", next, k, ok)
		}
		if strings.HasSuffix(k, "0") {
			t.Fatalf("SortKeyBefore produced trailing '0': %q", k)
		}
		next = k
	}

	// 3. 500 random midpoint insertions maintain strict monotonicity.
	rng := rand.New(rand.NewPCG(42, 99))
	ordered := []string{backlog.SortKeyInitial()}
	for i := range 500 {
		pos := rng.IntN(len(ordered) + 1)
		var lo, hi string
		if pos > 0 {
			lo = ordered[pos-1]
		}
		if pos < len(ordered) {
			hi = ordered[pos]
		}
		mid, ok := backlog.SortKeyBetween(lo, hi)
		if !ok {
			t.Fatalf("iter %d: SortKeyBetween(%q, %q) failed", i, lo, hi)
		}
		if strings.HasSuffix(mid, "0") {
			t.Fatalf("iter %d: key ends with '0': %q", i, mid)
		}
		if lo != "" && lo >= mid {
			t.Fatalf("iter %d: %q not < %q", i, lo, mid)
		}
		if hi != "" && mid >= hi {
			t.Fatalf("iter %d: %q not < %q", i, mid, hi)
		}
		ordered = slices.Insert(ordered, pos, mid)
	}
	for i := 1; i < len(ordered); i++ {
		if ordered[i-1] >= ordered[i] {
			t.Fatalf("monotonicity broken at %d: %q >= %q", i, ordered[i-1], ordered[i])
		}
	}

	// 4. Legacy collision ("a", "a0") returns ok=false, and RebalanceSortKeys produces strictly ascending keys.
	if _, ok := backlog.SortKeyBetween("a", "a0"); ok {
		t.Fatalf("expected legacy adjacent (\"a\", \"a0\") to trigger rebalance")
	}
	rebal := backlog.RebalanceSortKeys(50)
	if len(rebal) != 50 {
		t.Fatalf("rebalanced len = %d, want 50", len(rebal))
	}
	for i := range rebal {
		if strings.HasSuffix(rebal[i], "0") {
			t.Fatalf("rebalanced key %d ends in '0': %q", i, rebal[i])
		}
		if i > 0 && rebal[i-1] >= rebal[i] {
			t.Fatalf("rebalanced keys not strictly ascending at %d: %q >= %q", i, rebal[i-1], rebal[i])
		}
	}
}

func TestThreeWayDiffCases(t *testing.T) {
	base := map[string]any{
		"title":       "Original title",
		"priority":    "P2",
		"description": "Original desc",
		"assignee":    "alice",
		"points":      float64(3),
	}
	local := map[string]any{
		"title":       "Local title",        // conflicts with remote
		"priority":    "P1",                 // convergent with remote
		"description": "Original desc",      // unchanged locally, remote changed -> fast-forward
		"assignee":    "bob",                // local-only change -> keep for push
		"points":      int64(3),             // semantically equal to float64(3) -> unchanged
		"local_extra": "only added locally", // local-only addition
	}
	remote := map[string]any{
		"title":        "Remote title",       // conflicts with local
		"priority":     "P1",                 // convergent with local
		"description":  "Remote desc",        // remote-only -> fast-forward
		"assignee":     "alice",              // unchanged remotely
		"points":       float64(3),           // unchanged
		"remote_extra": "only added in Base", // remote-only addition -> fast-forward
	}

	diff := backlog.ComputeThreeWayDiff(base, local, remote)
	if len(diff.Conflicts) != 1 || diff.Conflicts[0].Field != "title" {
		t.Fatalf("expected single conflict on title, got %+v", diff.Conflicts)
	}
	c := diff.Conflicts[0]
	if c.LocalJSON != `"Local title"` || c.RemoteJSON != `"Remote title"` || c.BaseJSON != `"Original title"` {
		t.Fatalf("unexpected conflict payload: %+v", c)
	}
	if diff.Merged["description"] != "Remote desc" || diff.Merged["remote_extra"] != "only added in Base" {
		t.Fatalf("remote-only fields not fast-forwarded: %+v", diff.Merged)
	}
	if diff.Merged["assignee"] != "bob" || diff.Merged["local_extra"] != "only added locally" {
		t.Fatalf("local-only fields not preserved: %+v", diff.Merged)
	}
	if diff.Merged["title"] != "Local title" {
		t.Fatalf("conflicting field should preserve local value until resolved: %+v", diff.Merged["title"])
	}
	if diff.NewBase["priority"] != "P1" {
		t.Fatalf("convergent field should advance base: %+v", diff.NewBase["priority"])
	}
	if !slices.Contains(diff.LocalOnlyFields, "assignee") || !slices.Contains(diff.RemoteChangedFields, "description") {
		t.Fatalf("unexpected change lists: local=%v remote=%v", diff.LocalOnlyFields, diff.RemoteChangedFields)
	}
}

func TestOptimisticLockingVersionConflict(t *testing.T) {
	env := newBacklogTestEnv(t, harnessOpts{baseApp: "app_lock_test"})
	ctx := ctxAsMember("mem_alice")

	// Create item via Connect handler.
	createdResp, err := env.handler.CreateItem(ctx, &v1.CreateItemRequest{
		ProjectId: "prj_alpha",
		Title:     "Optimistic locking test",
		Column:    "todo",
	})
	if err != nil {
		t.Fatalf("CreateItem: %v", err)
	}
	item := createdResp.GetItem()
	if item.GetVersion() != 1 || item.GetCard().GetVersion() != 1 {
		t.Fatalf("expected version=1 and card.version=1, got %d / %d", item.GetVersion(), item.GetCard().GetVersion())
	}

	// Update with valid expected_version=1 -> bumps to 2.
	updResp, err := env.handler.UpdateItem(ctx, &v1.UpdateItemRequest{
		Id:              item.GetId(),
		ExpectedVersion: 1,
		PatchJson:       `{"title":"Updated title v2","priority":"P0"}`,
	})
	if err != nil {
		t.Fatalf("UpdateItem v1: %v", err)
	}
	if updResp.GetItem().GetVersion() != 2 {
		t.Fatalf("version = %d, want 2", updResp.GetItem().GetVersion())
	}

	// Update with STALE expected_version=1 -> MUST return aborted/version_conflict with current entity!
	_, err = env.handler.UpdateItem(ctx, &v1.UpdateItemRequest{
		Id:              item.GetId(),
		ExpectedVersion: 1,
		PatchJson:       `{"title":"Stale write"}`,
	})
	if err == nil {
		t.Fatalf("expected version_conflict error on stale UpdateItem")
	}
	var ce *connect.Error
	if !errors.As(err, &ce) || ce.Code() != connect.CodeAborted {
		t.Fatalf("stale UpdateItem code = %v, want CodeAborted (err=%v)", ce, err)
	}
	det, ok := api.ExtractErrorDetail(err)
	if !ok || det.GetReason() != api.ReasonVersionConflict {
		t.Fatalf("expected ErrorDetail reason=%q, got %+v", api.ReasonVersionConflict, det)
	}
	if det.GetCurrentEntityType() != "guildhall.v1.BacklogItem" || len(det.GetCurrentEntity()) == 0 {
		t.Fatalf("expected serialized current BacklogItem entity in ErrorDetail, got type=%q len=%d",
			det.GetCurrentEntityType(), len(det.GetCurrentEntity()))
	}
	var curEntity v1.BacklogItem
	if err := proto.Unmarshal(det.GetCurrentEntity(), &curEntity); err != nil {
		t.Fatalf("unmarshal CurrentEntity BacklogItem: %v", err)
	}
	if curEntity.GetVersion() != 2 || curEntity.GetTitle() != "Updated title v2" {
		t.Fatalf("CurrentEntity mismatch: version=%d title=%q", curEntity.GetVersion(), curEntity.GetTitle())
	}

	// MoveCard with valid expected_version=1 -> bumps card version to 2.
	moveResp, err := env.handler.MoveCard(ctx, &v1.MoveCardRequest{
		Id:              item.GetId(),
		Column:          "in_progress",
		ExpectedVersion: 1,
	})
	if err != nil {
		t.Fatalf("MoveCard v1: %v", err)
	}
	if moveResp.GetCard().GetVersion() != 2 || moveResp.GetCard().GetColumn() != "in_progress" {
		t.Fatalf("unexpected moved card: %+v", moveResp.GetCard())
	}

	// MoveCard with STALE expected_version=1 -> MUST return aborted/version_conflict with current BoardCard!
	_, err = env.handler.MoveCard(ctx, &v1.MoveCardRequest{
		Id:              item.GetId(),
		Column:          "done",
		ExpectedVersion: 1,
	})
	if err == nil {
		t.Fatalf("expected version_conflict on stale MoveCard")
	}
	det, ok = api.ExtractErrorDetail(err)
	if !ok || det.GetReason() != api.ReasonVersionConflict || det.GetCurrentEntityType() != "guildhall.v1.BoardCard" {
		t.Fatalf("stale MoveCard ErrorDetail = %+v", det)
	}
	var curCard v1.BoardCard
	if err := proto.Unmarshal(det.GetCurrentEntity(), &curCard); err != nil {
		t.Fatalf("unmarshal CurrentEntity BoardCard: %v", err)
	}
	if curCard.GetVersion() != 2 || curCard.GetColumn() != "in_progress" {
		t.Fatalf("CurrentEntity BoardCard mismatch: %+v", &curCard)
	}
}

func TestBacklogServiceOverAPIServerWithIdempotency(t *testing.T) {
	env := newBacklogTestEnv(t, harnessOpts{baseApp: "app_rpc"})

	authVerifier := staticTokenVerifier{
		tok: "tok_alice",
		sess: identity.Session{
			MemberID:   "mem_alice",
			DeviceID:   "dev_mac_1",
			ClientKind: identity.ClientKindMacOS,
		},
	}

	apiSrv, err := api.NewServer(api.Config{}, api.Deps{
		Store:  env.store,
		Tokens: authVerifier,
		Audit:  api.NewAuditLogSink(env.auditLog),
		Now:    env.clock.Now,
	})
	if err != nil {
		t.Fatalf("api.NewServer: %v", err)
	}
	apiSrv.Register(func(cs *connect.Server) {
		guildhallv1connect.RegisterBacklogServiceHandler(cs, env.handler)
	})

	httpSrv := httptest.NewServer(apiSrv.Handler())
	defer httpSrv.Close()

	hc := &http.Client{
		Transport: roundTripperFunc(func(req *http.Request) (*http.Response, error) {
			r := req.Clone(req.Context())
			r.Header.Set("Authorization", "Bearer tok_alice")
			return http.DefaultTransport.RoundTrip(r)
		}),
	}
	cc := connect.NewClient(connecthttp.NewTransport(hc, httpSrv.URL+"/rpc"))
	client := guildhallv1connect.NewBacklogServiceClient(cc)
	ctx := context.Background()

	// CreateItem with idempotency key: calling twice MUST return the exact same item ID without duplicating.
	createReq := &v1.CreateItemRequest{
		IdempotencyKey: "idem_create_rpc_1",
		ProjectId:      "prj_alpha",
		Title:          "Ship Feishu sync",
		FieldsJson:     `{"priority":"P1","labels":["backend","feishu"]}`,
		Column:         "todo",
	}
	r1, err := client.CreateItem(ctx, createReq)
	if err != nil {
		t.Fatalf("CreateItem #1: %v", err)
	}
	r2, err := client.CreateItem(ctx, createReq)
	if err != nil {
		t.Fatalf("CreateItem #2 (replay): %v", err)
	}
	if r1.GetItem().GetId() != r2.GetItem().GetId() {
		t.Fatalf("idempotency replay created duplicate item: %q vs %q", r1.GetItem().GetId(), r2.GetItem().GetId())
	}

	// GetItem and ListItems with query & column filters.
	got, err := client.GetItem(ctx, &v1.GetItemRequest{Id: r1.GetItem().GetId()})
	if err != nil {
		t.Fatalf("GetItem: %v", err)
	}
	if got.GetItem().GetTitle() != "Ship Feishu sync" {
		t.Fatalf("GetItem title = %q", got.GetItem().GetTitle())
	}
	listResp, err := client.ListItems(ctx, &v1.ListItemsRequest{
		ProjectId: "prj_alpha",
		Column:    "todo",
		Query:     "feishu",
	})
	if err != nil {
		t.Fatalf("ListItems: %v", err)
	}
	if len(listResp.GetItems()) != 1 {
		t.Fatalf("ListItems count = %d, want 1", len(listResp.GetItems()))
	}
}

func TestBaseTables9To14MirrorsOutboxPrivacyAndScrubbing(t *testing.T) {
	env := newBacklogTestEnv(t, harnessOpts{baseApp: "app_mirrors", startOutbox: false})
	ctx := context.Background()

	// Verify all 6 mirror table schemas (9–14) are defined.
	schemas := backlog.AllMirrorSchemas()
	if len(schemas) != 6 {
		t.Fatalf("AllMirrorSchemas len = %d, want 6 (Tables 9–14)", len(schemas))
	}

	// Private threads MUST be refused on Tables 10, 11, 12 with zero outbox rows created.
	if _, err := env.svc.PlanTable10RunThreadMirror(ctx, backlog.RunThreadMirrorRow{
		EntityID:   "thr_private_1",
		ProjectID:  "prj_alpha",
		Visibility: "private",
		Title:      "Secret private chat",
	}, "idem_priv_10"); !errors.Is(err, backlog.ErrPrivateThread) {
		t.Fatalf("Table 10 private thread err = %v, want ErrPrivateThread", err)
	}
	if _, err := env.svc.PlanTable11BuildReleaseMirror(ctx, backlog.BuildReleaseMirrorRow{
		JobID:      "job_priv_1",
		ProjectID:  "prj_alpha",
		Visibility: "private",
		Kind:       "test",
	}, "idem_priv_11"); !errors.Is(err, backlog.ErrPrivateThread) {
		t.Fatalf("Table 11 private thread build err = %v, want ErrPrivateThread", err)
	}
	if _, err := env.svc.PlanTable12DecisionMirror(ctx, backlog.DecisionMirrorRow{
		DecisionID: "dec_priv_1",
		ProjectID:  "prj_alpha",
		Visibility: "private",
		Title:      "Private note",
	}, "idem_priv_12"); !errors.Is(err, backlog.ErrPrivateThread) {
		t.Fatalf("Table 12 private decision err = %v, want ErrPrivateThread", err)
	}

	// Table 9: Backlog item (human create -> --as user, bot progress update -> --as bot) with secret scrubbing.
	it, err := env.svc.CreateItem(ctx, backlog.CreateItemInput{
		ActorID:   "mem_alice",
		ProjectID: "prj_alpha",
		Title:     "Fix API on guildhall.team.ts.net",
		Fields: map[string]any{
			"notes": "leaked sk-ant-SuperSecretAPIKey1234567890 ip 10.0.1.5",
		},
		Column: "todo",
	})
	if err != nil {
		t.Fatalf("CreateItem Table 9: %v", err)
	}
	env.drainOutbox(ctx)

	if _, err := env.svc.UpdateProgressFields(ctx, it.ID, map[string]any{
		backlog.FieldGHProgress:     "in_progress",
		backlog.FieldGHBuildStatus:  "passed",
		backlog.FieldGHThreadStatus: "active",
	}, "idem_bot_prog_1"); err != nil {
		t.Fatalf("UpdateProgressFields: %v", err)
	}

	// Table 10: Shared Run/Thread + Audit Summary (--as bot).
	se10a, err := env.svc.PlanTable10RunThreadMirror(ctx, backlog.RunThreadMirrorRow{
		EntityID:   "thr_shared_1",
		RecordKind: "thread",
		ProjectID:  "prj_alpha",
		Visibility: "shared",
		Title:      "Implement WP-126",
		Status:     "running",
		Backend:    "hermes",
		Summary:    "Running on 192.168.10.2 with Bearer eyJhbGciOiJIUzI1NiJ9.abc.def",
	}, "idem_t10_thread")
	if err != nil {
		t.Fatalf("PlanTable10RunThreadMirror: %v", err)
	}
	if _, err := env.svc.PlanTable10AuditSummaryMirror(ctx, backlog.AuditSummaryMirrorRow{
		BatchID:      "aud_batch_1",
		ProjectID:    "prj_alpha",
		FromSeq:      1,
		ToSeq:        42,
		RecordCount:  42,
		ChainHeadHex: "deadbeef",
		Summary:      "Hourly audit batch ok",
	}, "idem_t10_audit"); err != nil {
		t.Fatalf("PlanTable10AuditSummaryMirror: %v", err)
	}

	// Table 11: Builds / Releases (--as bot).
	if _, err := env.svc.PlanTable11BuildReleaseMirror(ctx, backlog.BuildReleaseMirrorRow{
		JobID:          "job_rel_1",
		ProjectID:      "prj_alpha",
		ThreadID:       "thr_shared_1",
		Visibility:     "shared",
		Kind:           "release",
		State:          "succeeded",
		Route:          "hub",
		RanOn:          "hub-lean",
		BuildNumber:    108,
		SigningSummary: "Signed with guild-hall",
		TestsPassed:    412,
	}, "idem_t11_build"); err != nil {
		t.Fatalf("PlanTable11BuildReleaseMirror: %v", err)
	}

	// Table 12: Decisions (human decided -> --as user).
	if _, err := env.svc.PlanTable12DecisionMirror(ctx, backlog.DecisionMirrorRow{
		DecisionID: "dec_1",
		ProjectID:  "prj_alpha",
		ThreadID:   "thr_shared_1",
		Visibility: "shared",
		Title:      "Adopt 3-way merge base envelope",
		Summary:    "Store conflicts in sync_base without migration changes",
		DecidedBy:  "mem_alice",
		Status:     "accepted",
	}, "idem_t12_dec"); err != nil {
		t.Fatalf("PlanTable12DecisionMirror: %v", err)
	}

	// Table 13: Daily Log / Reports (--as bot).
	if _, err := env.svc.PlanTable13DailyLogReportMirror(ctx, backlog.DailyLogReportMirrorRow{
		EntryID:   "rep_daily_1",
		ProjectID: "prj_alpha",
		Day:       "2026-12-13",
		Kind:      "morning_brief",
		Title:     "Morning brief 2026-12-13",
		Summary:   "5 PRs merged, 0 open critical alerts",
	}, "idem_t13_rep"); err != nil {
		t.Fatalf("PlanTable13DailyLogReportMirror: %v", err)
	}

	// Table 14: Risks / Approvals (--as bot).
	if _, err := env.svc.PlanTable14RiskApprovalMirror(ctx, backlog.RiskApprovalMirrorRow{
		ApprovalID:     "apr_1",
		ProjectID:      "prj_alpha",
		OriginID:       "msg_1",
		Category:       "red_line_budget",
		FeishuInstance: "inst_feishu_99",
		Severity:       "high",
		State:          "requested",
		Title:          "Approve production budget change",
		Summary:        "Waiting for Chairman in Feishu",
	}, "idem_t14_apr"); err != nil {
		t.Fatalf("PlanTable14RiskApprovalMirror: %v", err)
	}

	env.drainOutbox(ctx)

	// Assert every table 9..14 received its records in FakeBaseServer.
	wantCounts := map[backlog.MirrorTableNumber]int{
		backlog.Table9Backlog:          1,
		backlog.Table10RunsThreads:     2,
		backlog.Table11BuildsReleases:  1,
		backlog.Table12Decisions:       1,
		backlog.Table13DailyLogReports: 1,
		backlog.Table14RisksApprovals:  1,
	}
	for tbl, want := range wantCounts {
		recs := env.fakeBase.RemoteListRecords("app_mirrors", backlog.DefaultTableID(tbl))
		if len(recs) != want {
			t.Fatalf("Table %d (%s) record count = %d, want %d", tbl, backlog.DefaultTableID(tbl), len(recs), want)
		}
		// Verify zero leaked secrets/internal hosts/IPs across all mirrored tables.
		raw, _ := json.Marshal(recs)
		for _, forbidden := range []string{"sk-ant-SuperSecret", "guildhall.team.ts.net", "10.0.1.5", "192.168.10.2", "eyJhbGciOiJIUzI1NiJ9"} {
			if strings.Contains(string(raw), forbidden) {
				t.Fatalf("Table %d leaked %q in Feishu Base: %s", tbl, forbidden, string(raw))
			}
		}
	}

	// Assert identity routing: human Table 9 create & Table 12 decision ran `--as user`,
	// while bot progress update & Tables 10/11/13/14 ran `--as bot`!
	var sawUserCreate, sawBotProgressUpdate, sawUserDecision, sawBotTable11 bool
	for _, inv := range env.fakeBase.Invocations() {
		argsJoined := strings.Join(inv.Args, " ")
		if inv.Command == larkcli.CmdBaseRecordCreate && strings.Contains(argsJoined, backlog.DefaultTable9ID) && inv.Mode == larkcli.IdentityUser {
			sawUserCreate = true
		}
		if inv.Command == larkcli.CmdBaseRecordUpdate && strings.Contains(argsJoined, backlog.DefaultTable9ID) && inv.Mode == larkcli.IdentityBot {
			sawBotProgressUpdate = true
		}
		if inv.Command == larkcli.CmdBaseRecordCreate && strings.Contains(argsJoined, backlog.DefaultTable12ID) && inv.Mode == larkcli.IdentityUser {
			sawUserDecision = true
		}
		if inv.Command == larkcli.CmdBaseRecordCreate && strings.Contains(argsJoined, backlog.DefaultTable11ID) && inv.Mode == larkcli.IdentityBot {
			sawBotTable11 = true
		}
	}
	if !sawUserCreate || !sawBotProgressUpdate || !sawUserDecision || !sawBotTable11 {
		t.Fatalf("identity routing check failed: userCreate=%v botProgress=%v userDecision=%v botTable11=%v",
			sawUserCreate, sawBotProgressUpdate, sawUserDecision, sawBotTable11)
	}

	// Verify read-only Checker finds synced Table 9 record via CheckSideEffect.
	seList, err := env.outboxEng.List(ctx, outbox.ListFilter{OriginID: it.ID, Limit: 5})
	if err != nil || len(seList) == 0 {
		t.Fatalf("expected outbox row for item %s", it.ID)
	}
	chk, err := env.outboxEng.CheckSideEffect(ctx, seList[0].ID)
	if err != nil || !chk.Found {
		t.Fatalf("CheckSideEffect(Table 9) = (%+v, %v), want Found=true", chk, err)
	}
	_ = se10a
}

func TestSyncFailureRaisesFeishuSyncFailedAlertAfter3Failures(t *testing.T) {
	env := newBacklogTestEnv(t, harnessOpts{baseApp: "app_fail", startOutbox: false})
	ctx := context.Background()

	// Make Feishu Base reject record creation permanently (400) for 3 separate attempts.
	env.fakeBase.InjectFailure(larkcli.SimulatedFailure{
		Command:    larkcli.CmdBaseRecordCreate,
		HTTPStatus: 400,
		FeishuCode: 1254001,
		Msg:        "invalid base table schema at 10.0.0.99",
		Remaining:  10,
	})

	it, err := env.svc.CreateItem(ctx, backlog.CreateItemInput{
		ActorID:   "mem_alice",
		ProjectID: "prj_alpha",
		Title:     "Will fail sync 3 times",
	})
	if err != nil {
		t.Fatalf("CreateItem: %v", err)
	}
	// Execute attempt 1 (Planned -> Failed).
	ses, _ := env.outboxEng.List(ctx, outbox.ListFilter{OriginID: it.ID, Limit: 10})
	if len(ses) != 1 {
		t.Fatalf("expected 1 outbox row, got %d", len(ses))
	}
	_, _ = env.outboxEng.Execute(ctx, ses[0].ID)

	// Trigger attempts 2 and 3 via local edits planning new intents.
	for v := int64(1); v <= 2; v++ {
		_, err := env.svc.UpdateItem(ctx, backlog.UpdateItemInput{
			ActorID:         "mem_alice",
			ID:              it.ID,
			ExpectedVersion: v,
			Patch:           map[string]any{"attempt": v + 1},
		})
		if err != nil {
			t.Fatalf("UpdateItem v%d: %v", v, err)
		}
		planned, _ := env.outboxEng.List(ctx, outbox.ListFilter{OriginID: it.ID, States: []outbox.State{outbox.StatePlanned}, Limit: 10})
		for _, se := range planned {
			_, _ = env.outboxEng.Execute(ctx, se.ID)
		}
	}

	env.alertsMu.Lock()
	alerts := append([]recordedAlert(nil), env.alerts...)
	env.alertsMu.Unlock()
	if len(alerts) == 0 {
		t.Fatalf("expected feishu_sync_failed alert after 3 consecutive sync failures")
	}
	if strings.Contains(alerts[0].detail, "10.0.0.99") {
		t.Fatalf("alert detail leaked internal IP: %s", alerts[0].detail)
	}
}

func TestStreamEventReducerConformance(t *testing.T) {
	env := newBacklogTestEnv(t, harnessOpts{baseApp: "app_stream", startOutbox: false})
	ctx := context.Background()

	it, err := env.svc.CreateItem(ctx, backlog.CreateItemInput{
		ActorID:        "mem_alice",
		ProjectID:      "prj_alpha",
		Title:          "Stream conformance item",
		Column:         "todo",
		IdempotencyKey: "idem_ev_1",
	})
	if err != nil {
		t.Fatalf("CreateItem: %v", err)
	}
	if _, err := env.svc.UpdateItem(ctx, backlog.UpdateItemInput{
		ActorID:         "mem_alice",
		ID:              it.ID,
		ExpectedVersion: 1,
		Patch:           map[string]any{"title": "Stream conformance v2"},
		IdempotencyKey:  "idem_ev_2",
	}); err != nil {
		t.Fatalf("UpdateItem: %v", err)
	}
	if _, err := env.svc.MoveCard(ctx, backlog.MoveCardInput{
		ActorID:         "mem_alice",
		ID:              it.ID,
		Column:          "in_progress",
		ExpectedVersion: 1,
		IdempotencyKey:  "idem_ev_3",
	}); err != nil {
		t.Fatalf("MoveCard: %v", err)
	}

	// Read committed events for topic `project:prj_alpha` directly from SQLite and reduce through
	// stream.DecodeCommittedEvent + reducers.ReduceProject!
	var committed []store.CommittedEvent
	if err := env.store.Read(ctx, func(r *store.Reader) error {
		rows, err := r.QueryContext(ctx, `SELECT topic, seq, type, payload, at FROM event WHERE topic = 'project:prj_alpha' ORDER BY seq ASC`)
		if err != nil {
			return err
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			var ce store.CommittedEvent
			if err := rows.Scan(&ce.Topic, &ce.Seq, &ce.Type, &ce.Payload, &ce.At); err != nil {
				return err
			}
			committed = append(committed, ce)
		}
		return rows.Err()
	}); err != nil {
		t.Fatalf("query events: %v", err)
	}

	wantTypes := []string{backlog.EventItemCreated, backlog.EventItemUpdated, backlog.EventCardMoved}
	if len(committed) != len(wantTypes) {
		t.Fatalf("got %d events, want %d", len(committed), len(wantTypes))
	}

	state := reducers.NewProjectState("project:prj_alpha")
	for i, ce := range committed {
		if ce.Type != wantTypes[i] {
			t.Fatalf("event[%d].Type = %q, want %q", i, ce.Type, wantTypes[i])
		}
		wireEv := stream.DecodeCommittedEvent(ce.Topic, ce)
		state = reducers.ReduceProject(state, &v1.ServerFrame{
			Frame: &v1.ServerFrame_Event{Event: wireEv},
		})
		if state.LastOutcome != reducers.OutcomeApplied {
			t.Fatalf("event[%d] (%s) reducer outcome = %q, want applied", i, ce.Type, state.LastOutcome)
		}
	}

	if len(state.Backlog) != 1 {
		t.Fatalf("reduced ProjectState.Backlog len = %d, want 1", len(state.Backlog))
	}
	got := state.Backlog[0]
	if got.ID != it.ID || got.Title != "Stream conformance v2" || got.Card == nil || got.Card.Column != "in_progress" {
		t.Fatalf("reduced backlog item mismatch: %+v", got)
	}
}

type staticTokenVerifier struct {
	tok  string
	sess identity.Session
}

func (v staticTokenVerifier) VerifyAccessToken(_ context.Context, rawToken string) (identity.Session, error) {
	if rawToken == v.tok {
		return v.sess, nil
	}
	return identity.Session{}, identity.ErrTokenExpired
}

type roundTripperFunc func(*http.Request) (*http.Response, error)

func (f roundTripperFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }
