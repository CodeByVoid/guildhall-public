package relay_test

import (
	"context"
	"path/filepath"
	"sync"
	"testing"
	"time"

	connect "connectrpc.com/connect/v2"
	"google.golang.org/protobuf/proto"

	v1 "github.com/CodeByVoid/guildhall/backend/gen/guildhall/v1"
	"github.com/CodeByVoid/guildhall/backend/internal/api"
	"github.com/CodeByVoid/guildhall/backend/internal/audit"
	"github.com/CodeByVoid/guildhall/backend/internal/blob"
	"github.com/CodeByVoid/guildhall/backend/internal/identity"
	"github.com/CodeByVoid/guildhall/backend/internal/limits"
	"github.com/CodeByVoid/guildhall/backend/internal/metrics"
	"github.com/CodeByVoid/guildhall/backend/internal/outbox"
	"github.com/CodeByVoid/guildhall/backend/internal/policy"
	"github.com/CodeByVoid/guildhall/backend/internal/relay"
	"github.com/CodeByVoid/guildhall/backend/internal/store"
	"github.com/CodeByVoid/guildhall/backend/internal/stream"
	"github.com/CodeByVoid/guildhall/backend/internal/stream/reducers"
)

const (
	testOrgID     = "org_01TEST000000000000000001"
	testProjA     = "prj_01TEST00000000000000000A"
	testProjB     = "prj_01TEST00000000000000000B"
	testRepoA     = "rep_01TEST00000000000000000A"
	memAlice      = "mem_01TEST000000000000ALICE1"
	memBob        = "mem_01TEST00000000000000BOB1"
	memLead       = "mem_01TEST0000000000000LEAD1"
	memAdmin      = "mem_01TEST000000000000ADMIN1"
	memSuperAdmin = "mem_01TEST00000000000SUPER1"
	memOwner      = "mem_01TEST00000000000OWNER1"
	memExec       = "mem_01TEST000000000000EXEC1"
	memRM         = "mem_01TEST00000000000000RM1"
	memOutsider   = "mem_01TEST00000000000OUTSD1"
	memDeact      = "mem_01TEST00000000000DEACT1"
)

type fakeTurnScheduler struct {
	mu           sync.Mutex
	offers       []relay.OfferRequest
	steers       []relay.SteerMessage
	stops        []stopCall
	resumes      []resumeCall
	activeTurns  map[string]relay.ActiveTurnInfo
	offerResult  relay.OfferResult
	steerErr     error
	stopErr      error
	resumeTurnID string
}

type stopCall struct {
	threadID, turnID, by string
}

type resumeCall struct {
	threadID string
	mode     relay.ResumeMode
	by, note string
}

func newFakeTurnScheduler() *fakeTurnScheduler {
	return &fakeTurnScheduler{
		activeTurns:  make(map[string]relay.ActiveTurnInfo),
		resumeTurnID: "trn_resumed_01",
	}
}

func (f *fakeTurnScheduler) Offer(_ context.Context, req relay.OfferRequest) (relay.OfferResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.offers = append(f.offers, req)
	return f.offerResult, nil
}

func (f *fakeTurnScheduler) Steer(_ context.Context, _ string, msg relay.SteerMessage) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.steerErr != nil {
		return f.steerErr
	}
	f.steers = append(f.steers, msg)
	return nil
}

func (f *fakeTurnScheduler) Stop(_ context.Context, threadID, turnID, by string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.stopErr != nil {
		return f.stopErr
	}
	f.stops = append(f.stops, stopCall{threadID: threadID, turnID: turnID, by: by})
	delete(f.activeTurns, threadID)
	return nil
}

func (f *fakeTurnScheduler) Resume(_ context.Context, threadID string, mode relay.ResumeMode, by, note string) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.resumes = append(f.resumes, resumeCall{threadID: threadID, mode: mode, by: by, note: note})
	return f.resumeTurnID, nil
}

func (f *fakeTurnScheduler) ActiveTurn(_ context.Context, threadID string) (relay.ActiveTurnInfo, bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	info, ok := f.activeTurns[threadID]
	return info, ok, nil
}

func (f *fakeTurnScheduler) setActiveTurn(info relay.ActiveTurnInfo) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.activeTurns[info.ThreadID] = info
}

func (f *fakeTurnScheduler) offerCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.offers)
}

func (f *fakeTurnScheduler) lastOffer() (relay.OfferRequest, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.offers) == 0 {
		return relay.OfferRequest{}, false
	}
	return f.offers[len(f.offers)-1], true
}

type spyBudgetChecker struct {
	mu          sync.Mutex
	hasCapCalls int
	checkCalls  int
	hasCap      bool
	checkRes    relay.BudgetCheckResult
}

func (s *spyBudgetChecker) HasAnyCap(_ context.Context, _ []relay.BudgetScope) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.hasCapCalls++
	return s.hasCap, nil
}

func (s *spyBudgetChecker) CheckBudget(_ context.Context, _ []relay.BudgetScope) (relay.BudgetCheckResult, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.checkCalls++
	return s.checkRes, nil
}

type relayTestEnv struct {
	t       *testing.T
	ctx     context.Context
	store   *store.Store
	policy  *policy.Engine
	audit   *audit.Log
	blobs   *blob.Store
	outbox  *outbox.Engine
	turns   *fakeTurnScheduler
	metrics *metrics.Registry
	svc     *relay.Service
	nowMu   sync.Mutex
	nowTime time.Time
}

func (e *relayTestEnv) now() time.Time {
	e.nowMu.Lock()
	defer e.nowMu.Unlock()
	return e.nowTime
}

type envOpts struct {
	cfg        relay.Config
	budgets    relay.BudgetChecker
	killSwitch relay.KillSwitchChecker
	withOutbox bool
	withBlobs  bool
}

func newTestEnv(t *testing.T, opts ...envOpts) *relayTestEnv {
	t.Helper()
	ctx := context.Background()
	var o envOpts
	if len(opts) > 0 {
		o = opts[0]
	}

	dir := t.TempDir()
	baseNow := time.Date(2026, 12, 13, 10, 0, 0, 0, time.UTC)
	env := &relayTestEnv{
		t:       t,
		ctx:     ctx,
		nowTime: baseNow,
	}

	sizes, err := store.SizesForProfile(string(limits.Lean))
	if err != nil {
		t.Fatalf("sizes: %v", err)
	}
	stOpts := store.Options{
		Path:        filepath.Join(dir, "guildhall.db"),
		BatchWindow: time.Millisecond,
		Now:         env.now,
	}.WithSizes(sizes)
	st, err := store.Open(ctx, stOpts)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	env.store = st

	aud, err := audit.Open(st, audit.Options{Now: env.now})
	if err != nil {
		t.Fatalf("open audit: %v", err)
	}
	env.audit = aud

	pol, err := policy.New(ctx, policy.Options{
		Store: st,
		Now:   env.now,
	})
	if err != nil {
		t.Fatalf("init policy: %v", err)
	}
	env.policy = pol

	reg := metrics.NewRegistry(metrics.Options{})
	rm, err := relay.RegisterMetrics(reg)
	if err != nil {
		t.Fatalf("register relay metrics: %v", err)
	}
	env.metrics = reg

	if o.withBlobs {
		bs, err := blob.Open(st, blob.Config{
			Root: filepath.Join(dir, "blobs"),
			Now:  env.now,
		})
		if err != nil {
			t.Fatalf("open blob store: %v", err)
		}
		env.blobs = bs
	}

	if o.withOutbox {
		ob, err := outbox.New(st, outbox.Config{
			Caps:     limits.For(limits.Lean, limits.DiskNormal),
			Registry: outbox.DefaultRegistry(),
			Audit:    outbox.NewAuditSink(aud),
			Now:      env.now,
		})
		if err != nil {
			t.Fatalf("init outbox: %v", err)
		}
		env.outbox = ob
	}

	env.turns = newFakeTurnScheduler()
	seedBaseEntities(t, ctx, st, baseNow.UnixMilli())

	deps := relay.Deps{
		Store:      st,
		Policy:     pol,
		Turns:      env.turns,
		Budgets:    o.budgets,
		Audit:      aud,
		KillSwitch: o.killSwitch,
		Metrics:    rm,
		Now:        env.now,
	}
	if env.blobs != nil {
		deps.Blobs = env.blobs
	}
	if env.outbox != nil {
		deps.Outbox = env.outbox
	}
	svc, err := relay.New(ctx, o.cfg, deps)
	if err != nil {
		t.Fatalf("relay.New: %v", err)
	}
	env.svc = svc
	return env
}

func seedBaseEntities(t *testing.T, ctx context.Context, st *store.Store, nowMs int64) {
	t.Helper()
	err := st.Tx(ctx, func(w *store.Writer) error {
		stmts := []struct {
			q    string
			args []any
		}{
			{`INSERT INTO organization (id, name, kind, created_at) VALUES (?, 'Example Studio', 'company', ?)`, []any{testOrgID, nowMs}},
			{`INSERT INTO project (id, org_id, name, stage, default_backend, created_at) VALUES (?, ?, 'Alpha', 'build', 'hermes', ?)`, []any{testProjA, testOrgID, nowMs}},
			{`INSERT INTO project (id, org_id, name, stage, default_backend, created_at) VALUES (?, ?, 'Beta', 'build', 'hermes', ?)`, []any{testProjB, testOrgID, nowMs}},
			{`INSERT INTO repository (id, project_id, remote_url, default_branch) VALUES (?, ?, 'https://github.com/org/alpha.git', 'main')`, []any{testRepoA, testProjA}},
		}
		for _, s := range stmts {
			if _, err := w.ExecContext(ctx, s.q, s.args...); err != nil {
				return err
			}
		}

		members := []struct {
			id, openID, name, status string
		}{
			{memAlice, "ou_alice", "Alice", "active"},
			{memBob, "ou_bob", "Bob", "active"},
			{memLead, "ou_lead", "Lead", "active"},
			{memAdmin, "ou_admin", "Admin", "active"},
			{memSuperAdmin, "ou_super", "SuperAdmin", "active"},
			{memOwner, "ou_owner", "Owner", "active"},
			{memExec, "ou_exec", "Executive", "active"},
			{memRM, "ou_rm", "ReleaseMgr", "active"},
			{memOutsider, "ou_outsider", "Outsider", "active"},
			{memDeact, "ou_deact", "Deactivated", "deactivated"},
		}
		for _, m := range members {
			if _, err := w.ExecContext(ctx,
				`INSERT INTO member (id, feishu_open_id, name, language, status) VALUES (?, ?, ?, 'en', ?)`,
				m.id, m.openID, m.name, m.status); err != nil {
				return err
			}
		}

		grants := []struct {
			mid, role, scope string
		}{
			{memAlice, "member", "all"},
			{memBob, "member", "all"},
			{memLead, "member", "all"},
			{memLead, "lead", "project:" + testProjA},
			{memAdmin, "member", "all"},
			{memAdmin, "admin", "all"},
			{memSuperAdmin, "member", "all"},
			{memSuperAdmin, "super_admin", "all"},
			{memOwner, "member", "all"},
			{memOwner, "super_admin", "all"},
			{memExec, "member", "all"},
			{memExec, "executive", "all"},
			{memRM, "member", "all"},
			{memRM, "release_manager", "all"},
			{memOutsider, "member", "all"},
		}
		for _, g := range grants {
			if _, err := w.ExecContext(ctx,
				`INSERT INTO role_grant (member_id, role, scope, granted_by, at, reason) VALUES (?, ?, ?, 'seed', ?, 'test seed')`,
				g.mid, g.role, g.scope, nowMs); err != nil {
				return err
			}
		}

		if _, err := w.ExecContext(ctx,
			`INSERT INTO hub_owner (id, member_id, since, transferred_from) VALUES (1, ?, ?, NULL)`,
			memOwner, nowMs); err != nil {
			return err
		}

		pms := []struct{ proj, mid string }{
			{testProjA, memAlice},
			{testProjA, memBob},
			{testProjA, memLead},
			{testProjA, memRM},
			{testProjB, memOutsider},
		}
		for _, pm := range pms {
			if _, err := w.ExecContext(ctx,
				`INSERT INTO project_member (project_id, member_id) VALUES (?, ?)`,
				pm.proj, pm.mid); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		t.Fatalf("seed base entities: %v", err)
	}
}

func ctxAs(memberID string) context.Context {
	return identity.WithSession(context.Background(), identity.Session{
		MemberID:   memberID,
		DeviceID:   "dev_" + memberID,
		ClientKind: identity.ClientKindMacOS,
	})
}

func assertWireError(t *testing.T, err error, wantCode connect.Code, wantReason string) *v1.ErrorDetail {
	t.Helper()
	if err == nil {
		t.Fatalf("expected error %s/%s, got nil", wantCode, wantReason)
	}
	var ce *connect.Error
	if !asConnectError(err, &ce) {
		t.Fatalf("expected *connect.Error, got %T: %v", err, err)
	}
	if ce.Code() != wantCode {
		t.Fatalf("connect code = %s, want %s (err=%v)", ce.Code(), wantCode, err)
	}
	det, ok := api.ExtractErrorDetail(ce)
	if !ok {
		t.Fatalf("missing guildhall.v1.ErrorDetail on %v", err)
	}
	if det.GetReason() != wantReason {
		t.Fatalf("error reason = %q, want %q (code=%s msg=%q)", det.GetReason(), wantReason, ce.Code(), det.GetMessage())
	}
	if !api.IsCanonicalReason(wantCode, wantReason) {
		t.Fatalf("(%s, %q) is NOT canonical in api.IsCanonicalReason", wantCode, wantReason)
	}
	// Verify error survives api.NormalizeError cleanly without being scrubbed to Internal.
	norm, meta := api.NormalizeError(err, "req_test")
	if norm.Code() != wantCode || meta.Reason != wantReason || meta.Internal {
		t.Fatalf("api.NormalizeError scrubbed error: got code=%s reason=%q internal=%v (want %s/%q)",
			norm.Code(), meta.Reason, meta.Internal, wantCode, wantReason)
	}
	return det
}

func asConnectError(err error, dst **connect.Error) bool {
	if ce, ok := err.(*connect.Error); ok {
		*dst = ce
		return true
	}
	return false
}

// replayThreadThroughReducer reads all persisted events for `thread:<threadID>` from SQLite,
// decodes each with stream.DecodeCommittedEvent, and feeds them through reducers.ReduceThread
// asserting gapless sequential application with zero resyncs.
func replayThreadThroughReducer(t *testing.T, st *store.Store, initialThread *v1.Thread) (reducers.ThreadState, []*v1.Event) {
	t.Helper()
	topic := "thread:" + initialThread.GetId()
	var committed []store.CommittedEvent
	if err := st.Read(context.Background(), func(r *store.Reader) error {
		rows, err := r.QueryContext(context.Background(),
			`SELECT topic, seq, type, payload, at FROM event WHERE topic = ? ORDER BY seq ASC`, topic)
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
		t.Fatalf("read thread events: %v", err)
	}

	initCopy := proto.Clone(initialThread).(*v1.Thread)
	initCopy.LastSeq = 0
	initCopy.QueuedMessages = 0
	state := reducers.ReduceThread(reducers.NewThreadState(topic), &v1.ServerFrame{
		Frame: &v1.ServerFrame_Snapshot{
			Snapshot: &v1.Snapshot{
				Topic: topic,
				Seq:   0,
				State: &v1.Snapshot_Thread{
					Thread: &v1.ThreadSnapshot{Thread: initCopy},
				},
			},
		},
	})
	if state.LastOutcome != reducers.OutcomeSnapshot {
		t.Fatalf("initial snapshot outcome = %q, want snapshot", state.LastOutcome)
	}

	events := make([]*v1.Event, 0, len(committed))
	for i, ce := range committed {
		wantSeq := int64(i + 1)
		if ce.Seq != wantSeq {
			t.Fatalf("event gap on %s: idx %d has seq %d, want %d", topic, i, ce.Seq, wantSeq)
		}
		ev := stream.DecodeCommittedEvent(topic, ce)
		if ev.GetPayload() == nil {
			t.Fatalf("failed to decode event %s seq=%d type=%q (payload nil)", topic, ce.Seq, ce.Type)
		}
		events = append(events, ev)
		state = reducers.ReduceThread(state, &v1.ServerFrame{
			Frame: &v1.ServerFrame_Event{Event: ev},
		})
		if state.LastOutcome != reducers.OutcomeApplied {
			t.Fatalf("ReduceThread(%s seq=%d type=%q) outcome = %q, want applied",
				topic, ce.Seq, ce.Type, state.LastOutcome)
		}
		if state.NeedsResync {
			t.Fatalf("ReduceThread(%s seq=%d) unexpectedly triggered NeedsResync (%q)", topic, ce.Seq, state.ResyncReason)
		}
	}
	return state, events
}
