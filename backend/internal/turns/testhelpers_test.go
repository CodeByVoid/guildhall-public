package turns_test

import (
	"context"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/oklog/ulid/v2"

	v1 "github.com/CodeByVoid/guildhall/backend/gen/guildhall/v1"
	"github.com/CodeByVoid/guildhall/backend/internal/adapters"
	"github.com/CodeByVoid/guildhall/backend/internal/locks"
	"github.com/CodeByVoid/guildhall/backend/internal/store"
	"github.com/CodeByVoid/guildhall/backend/internal/stream"
	"github.com/CodeByVoid/guildhall/backend/internal/testkit"
	"github.com/CodeByVoid/guildhall/backend/internal/turns"
)

func openTestStore(t *testing.T) *store.Store {
	t.Helper()
	dbPath := filepath.Join(t.TempDir(), "turns_test.db")
	sizes, err := store.SizesForProfile("lean")
	if err != nil {
		t.Fatalf("store.SizesForProfile: %v", err)
	}
	st, err := store.Open(context.Background(), store.Options{
		Path:    dbPath,
		Readers: 4,
	}.WithSizes(sizes))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() {
		_ = st.Close()
	})
	return st
}

func seedOrg(t *testing.T, st *store.Store, orgID, name string) {
	t.Helper()
	err := st.Tx(context.Background(), func(w *store.Writer) error {
		_, err := w.ExecContext(context.Background(),
			`INSERT INTO organization (id, name, kind, created_at) VALUES (?, ?, 'company', ?)`,
			orgID, name, time.Now().UTC().UnixMilli())
		return err
	})
	if err != nil {
		t.Fatalf("seedOrg %s: %v", orgID, err)
	}
}

func seedMember(t *testing.T, st *store.Store, memberID, name string) {
	t.Helper()
	err := st.Tx(context.Background(), func(w *store.Writer) error {
		_, err := w.ExecContext(context.Background(),
			`INSERT INTO member (id, feishu_open_id, name, language, status) VALUES (?, ?, ?, 'en', 'active')`,
			memberID, "ou_"+memberID, name)
		return err
	})
	if err != nil {
		t.Fatalf("seedMember %s: %v", memberID, err)
	}
}

func seedRoleGrant(t *testing.T, st *store.Store, memberID, role, scope string) {
	t.Helper()
	err := st.Tx(context.Background(), func(w *store.Writer) error {
		_, err := w.ExecContext(context.Background(),
			`INSERT INTO role_grant (member_id, role, scope, granted_by, at) VALUES (?, ?, ?, 'system', ?)`,
			memberID, role, scope, time.Now().UTC().UnixMilli())
		return err
	})
	if err != nil {
		t.Fatalf("seedRoleGrant %s %s %s: %v", memberID, role, scope, err)
	}
}

func seedProject(t *testing.T, st *store.Store, projectID, orgID, name, defaultBackend string) {
	t.Helper()
	if defaultBackend == "" {
		defaultBackend = adapters.KindHermes
	}
	err := st.Tx(context.Background(), func(w *store.Writer) error {
		_, err := w.ExecContext(context.Background(),
			`INSERT INTO project (id, org_id, name, stage, default_backend, created_at) VALUES (?, ?, ?, 'active', ?, ?)`,
			projectID, orgID, name, defaultBackend, time.Now().UTC().UnixMilli())
		return err
	})
	if err != nil {
		t.Fatalf("seedProject %s: %v", projectID, err)
	}
}

func seedProjectMember(t *testing.T, st *store.Store, projectID, memberID string) {
	t.Helper()
	err := st.Tx(context.Background(), func(w *store.Writer) error {
		_, err := w.ExecContext(context.Background(),
			`INSERT INTO project_member (project_id, member_id) VALUES (?, ?)`,
			projectID, memberID)
		return err
	})
	if err != nil {
		t.Fatalf("seedProjectMember %s %s: %v", projectID, memberID, err)
	}
}

type threadSeedOpts struct {
	ID              string
	ProjectID       string
	CreatorID       string
	Visibility      string
	BackendOverride string
	RepositoryID    string
	Branch          string
	WorktreePath    string
	BudgetCapMicro  *int64
	Status          string
}

func seedThread(t *testing.T, st *store.Store, opts threadSeedOpts) string {
	t.Helper()
	if opts.ID == "" {
		opts.ID = "thr_" + ulid.Make().String()
	}
	if opts.Visibility == "" {
		opts.Visibility = "shared"
	}
	if opts.Status == "" {
		opts.Status = "idle"
	}
	nowMs := time.Now().UTC().UnixMilli()
	err := st.Tx(context.Background(), func(w *store.Writer) error {
		var capArg any
		if opts.BudgetCapMicro != nil {
			capArg = *opts.BudgetCapMicro
		}
		var projArg any
		if opts.ProjectID != "" {
			projArg = opts.ProjectID
		}
		_, err := w.ExecContext(context.Background(), `
			INSERT INTO thread (
				id, project_id, visibility, creator_id, title, status,
				backend_override, repository_id, branch, worktree_path,
				budget_cap_micro, last_seq, created_at, updated_at
			) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, 0, ?, ?)`,
			opts.ID, projArg, opts.Visibility, opts.CreatorID, "Thread "+opts.ID, opts.Status,
			opts.BackendOverride, opts.RepositoryID, opts.Branch, opts.WorktreePath,
			capArg, nowMs, nowMs)
		return err
	})
	if err != nil {
		t.Fatalf("seedThread %s: %v", opts.ID, err)
	}
	return opts.ID
}

func seedQueuedMessage(t *testing.T, st *store.Store, threadID, senderID, text string, atMs int64) string {
	t.Helper()
	msgID := "msg_" + ulid.Make().String()
	clientMsgID := "cmsg_" + ulid.Make().String()
	if atMs == 0 {
		atMs = time.Now().UTC().UnixMilli()
	}
	topic := "thread:" + threadID
	err := st.Tx(context.Background(), func(w *store.Writer) error {
		var seq int64
		_ = w.QueryRowContext(context.Background(), `SELECT COALESCE(MAX(last_seq), 0) FROM topic_seq WHERE topic = ?`, topic).Scan(&seq)
		var msgSeq int64
		_ = w.QueryRowContext(context.Background(), `SELECT COALESCE(MAX(seq), 0) FROM message WHERE thread_id = ?`, threadID).Scan(&msgSeq)
		nextSeq := max(seq, msgSeq) + 1
		if _, err := w.ExecContext(context.Background(), `
			INSERT INTO message (id, thread_id, seq, sender_id, client_msg_id, kind, mode, state, text, attachments, turn_id, created_at)
			VALUES (?, ?, ?, ?, ?, 'prompt', 'queue', 'queued', ?, '[]', NULL, ?)`,
			msgID, threadID, nextSeq, senderID, clientMsgID, text, atMs); err != nil {
			return err
		}
		raw, err := stream.EncodePayload("message.added", &v1.MessagePayload{
			Message: &v1.Message{
				Id:          msgID,
				ThreadId:    threadID,
				Seq:         nextSeq,
				SenderId:    senderID,
				ClientMsgId: clientMsgID,
				Kind:        v1.MessageKind_MESSAGE_KIND_PROMPT,
				Mode:        v1.MessageMode_MESSAGE_MODE_QUEUE,
				State:       v1.MessageState_MESSAGE_STATE_QUEUED,
				Text:        text,
				CreatedAt:   atMs,
			},
			By: senderID,
		}, clientMsgID)
		if err != nil {
			return err
		}
		evSeq, err := w.AppendEvent(context.Background(), topic, "message.added", raw)
		if err != nil {
			return err
		}
		_, err = w.ExecContext(context.Background(), `UPDATE thread SET last_seq = ?, updated_at = ? WHERE id = ?`, evSeq, atMs, threadID)
		return err
	})
	if err != nil {
		t.Fatalf("seedQueuedMessage %s: %v", threadID, err)
	}
	return msgID
}

func readThreadEvents(t *testing.T, st *store.Store, threadID string) []*v1.Event {
	t.Helper()
	topic := "thread:" + threadID
	var out []*v1.Event
	err := st.Read(context.Background(), func(r *store.Reader) error {
		rows, err := r.QueryContext(context.Background(),
			`SELECT seq, type, payload, at FROM event WHERE topic = ? ORDER BY seq ASC`, topic)
		if err != nil {
			return err
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			var ce store.CommittedEvent
			ce.Topic = topic
			if err := rows.Scan(&ce.Seq, &ce.Type, &ce.Payload, &ce.At); err != nil {
				return err
			}
			out = append(out, stream.DecodeCommittedEvent(topic, ce))
		}
		return rows.Err()
	})
	if err != nil {
		t.Fatalf("readThreadEvents %s: %v", threadID, err)
	}
	return out
}

func waitForCondition(t *testing.T, timeout time.Duration, desc string, fn func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if fn() {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("timed out after %s waiting for: %s", timeout, desc)
}

// ---------- Scriptable Fake Adapter ----------

type fakeTurnHandle struct {
	turnID      string
	threadID    string
	spec        adapters.SessionSpec
	input       adapters.TurnInput
	events      chan adapters.AdapterEvent
	steers      []string
	interrupted bool
	mu          sync.Mutex
	closed      bool
}

func (f *fakeTurnHandle) Send(ev adapters.AdapterEvent) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.closed {
		return
	}
	f.events <- ev
}

func (f *fakeTurnHandle) Complete(text string) {
	f.Send(adapters.AdapterEvent{
		Kind: "agent.text.delta",
		Payload: &v1.AgentText{
			TurnId: f.turnID,
			ItemId: "txt_1",
			Text:   text,
		},
	})
	f.Send(adapters.AdapterEvent{
		Kind: "turn.ended",
		Payload: &v1.TurnPayload{
			Turn: &v1.Turn{
				Id:    f.turnID,
				State: v1.TurnState_TURN_STATE_COMPLETED,
			},
		},
		Outcome: &adapters.TurnOutcome{State: "completed"},
	})
	f.Close()
}

func (f *fakeTurnHandle) Close() {
	f.mu.Lock()
	if !f.closed {
		f.closed = true
		close(f.events)
	}
	f.mu.Unlock()
}

func (f *fakeTurnHandle) WasInterrupted() bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.interrupted
}

func (f *fakeTurnHandle) Steers() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.steers)
}

type fakeAdapter struct {
	kind       string
	steerOK    bool
	autoFinish bool
	onStart    func(ft *fakeTurnHandle)

	mu            sync.Mutex
	specs         []adapters.SessionSpec
	inputs        []adapters.TurnInput
	steers        []string
	turnsByID     map[string]*fakeTurnHandle
	turnsByThread map[string][]*fakeTurnHandle
	startOrder    []string
	startedCh     chan *fakeTurnHandle
	activeCount   atomic.Int32
	peakActive    atomic.Int32
}

var _ adapters.Adapter = (*fakeAdapter)(nil)

func newFakeAdapter(kind string, steerOK bool) *fakeAdapter {
	return &fakeAdapter{
		kind:          kind,
		steerOK:       steerOK,
		turnsByID:     make(map[string]*fakeTurnHandle),
		turnsByThread: make(map[string][]*fakeTurnHandle),
		startedCh:     make(chan *fakeTurnHandle, 256),
	}
}

func (a *fakeAdapter) Kind() string { return a.kind }

func (a *fakeAdapter) Capabilities() adapters.Caps {
	return adapters.Caps{
		Steer:          a.steerOK,
		Resume:         true,
		RunsPerProcess: 6,
		ProcessScope:   adapters.ProcessScopeSession,
	}
}

func (a *fakeAdapter) EnsureSession(_ context.Context, spec adapters.SessionSpec) (adapters.SessionRef, error) {
	a.mu.Lock()
	a.specs = append(a.specs, spec)
	a.mu.Unlock()
	return adapters.SessionRef{
		ID:       "sess_" + spec.ThreadID,
		ThreadID: spec.ThreadID,
		OrgID:    spec.OrgID,
		Profile:  spec.Profile,
		Model:    spec.Model,
	}, nil
}

func (a *fakeAdapter) StartTurn(_ context.Context, ref adapters.SessionRef, input adapters.TurnInput) (adapters.TurnHandle, error) {
	ft := &fakeTurnHandle{
		turnID:   input.TurnID,
		threadID: ref.ThreadID,
		input:    input,
		events:   make(chan adapters.AdapterEvent, 128),
	}

	cur := a.activeCount.Add(1)
	for {
		peak := a.peakActive.Load()
		if cur <= peak || a.peakActive.CompareAndSwap(peak, cur) {
			break
		}
	}

	a.mu.Lock()
	for i := len(a.specs) - 1; i >= 0; i-- {
		if a.specs[i].ThreadID == ref.ThreadID {
			ft.spec = a.specs[i]
			break
		}
	}
	a.inputs = append(a.inputs, input)
	a.turnsByID[input.TurnID] = ft
	a.turnsByThread[ref.ThreadID] = append(a.turnsByThread[ref.ThreadID], ft)
	a.startOrder = append(a.startOrder, ref.ThreadID)
	onStart := a.onStart
	autoFinish := a.autoFinish
	a.mu.Unlock()

	select {
	case a.startedCh <- ft:
	default:
	}

	if onStart != nil {
		go func() {
			defer a.activeCount.Add(-1)
			onStart(ft)
		}()
	} else if autoFinish {
		go func() {
			defer a.activeCount.Add(-1)
			ft.Complete("ok from " + a.kind)
		}()
	}

	return adapters.TurnHandle{
		TurnID:  input.TurnID,
		RunID:   "run_" + input.TurnID,
		Session: ref,
	}, nil
}

func (a *fakeAdapter) Steer(_ context.Context, h adapters.TurnHandle, text string) error {
	if !a.steerOK {
		return adapters.ErrSteerUnsupported
	}
	a.mu.Lock()
	ft := a.turnsByID[h.TurnID]
	a.steers = append(a.steers, text)
	a.mu.Unlock()
	if ft == nil {
		return adapters.ErrTurnNotFound
	}
	ft.mu.Lock()
	ft.steers = append(ft.steers, text)
	ft.mu.Unlock()
	return nil
}

func (a *fakeAdapter) Interrupt(_ context.Context, h adapters.TurnHandle) error {
	a.mu.Lock()
	ft := a.turnsByID[h.TurnID]
	a.mu.Unlock()
	if ft == nil {
		return adapters.ErrTurnNotFound
	}
	ft.mu.Lock()
	ft.interrupted = true
	closed := ft.closed
	if !closed {
		ft.closed = true
		ft.events <- adapters.AdapterEvent{
			Kind: "turn.ended",
			Payload: &v1.TurnPayload{
				Turn: &v1.Turn{
					Id:    ft.turnID,
					State: v1.TurnState_TURN_STATE_STOPPED,
				},
			},
			Outcome: &adapters.TurnOutcome{State: "stopped"},
		}
		close(ft.events)
	}
	ft.mu.Unlock()
	return nil
}

func (a *fakeAdapter) Events(h adapters.TurnHandle) <-chan adapters.AdapterEvent {
	a.mu.Lock()
	ft := a.turnsByID[h.TurnID]
	a.mu.Unlock()
	if ft == nil {
		ch := make(chan adapters.AdapterEvent)
		close(ch)
		return ch
	}
	return ft.events
}

func (a *fakeAdapter) Hibernate(context.Context, adapters.SessionRef) error { return nil }
func (a *fakeAdapter) Close(context.Context, adapters.SessionRef) error     { return nil }
func (a *fakeAdapter) StopIdle(context.Context, time.Duration) int          { return 0 }

func (a *fakeAdapter) TurnForThread(threadID string) *fakeTurnHandle {
	a.mu.Lock()
	defer a.mu.Unlock()
	list := a.turnsByThread[threadID]
	if len(list) == 0 {
		return nil
	}
	return list[len(list)-1]
}

func (a *fakeAdapter) StartOrder() []string {
	a.mu.Lock()
	defer a.mu.Unlock()
	return slices.Clone(a.startOrder)
}

func (a *fakeAdapter) AllPayloadsContain(substr string) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	for _, s := range a.specs {
		if strings.Contains(s.SystemPrompt, substr) || strings.Contains(s.WorkDir, substr) {
			return true
		}
		for k, v := range s.Env {
			if strings.Contains(k, substr) || strings.Contains(v, substr) {
				return true
			}
		}
	}
	for _, in := range a.inputs {
		if strings.Contains(in.Text, substr) || strings.Contains(in.SystemContext, substr) {
			return true
		}
	}
	for _, st := range a.steers {
		if strings.Contains(st, substr) {
			return true
		}
	}
	return false
}

// ---------- Counting Budget Checker ----------

type countingBudgetChecker struct {
	inner            turns.BudgetChecker
	hasAnyCapCalls   atomic.Int64
	checkBudgetCalls atomic.Int64
}

func (c *countingBudgetChecker) HasAnyCap(ctx context.Context, scopes []turns.BudgetScope) (bool, error) {
	c.hasAnyCapCalls.Add(1)
	return c.inner.HasAnyCap(ctx, scopes)
}

func (c *countingBudgetChecker) CheckBudget(ctx context.Context, req turns.BudgetCheckRequest) (turns.BudgetCheckResult, error) {
	c.checkBudgetCalls.Add(1)
	return c.inner.CheckBudget(ctx, req)
}

// ---------- Fake Lock Clock Aligned With testkit.FakeClock ----------

type alignedLockClock struct {
	fc    *testkit.FakeClock
	start time.Time
}

var _ locks.Clock = (*alignedLockClock)(nil)

func newAlignedLockClock(fc *testkit.FakeClock) *alignedLockClock {
	return &alignedLockClock{fc: fc, start: fc.Now()}
}

func (c *alignedLockClock) Now() time.Time { return c.fc.Now() }

func (c *alignedLockClock) Monotonic() time.Duration {
	return c.fc.Now().Sub(c.start)
}

// ---------- Fake Audit Recorder ----------

type recordedAudit struct {
	Actor   string
	Action  string
	Target  string
	Details map[string]any
}

type fakeAuditSink struct {
	mu      sync.Mutex
	entries []recordedAudit
}

func (f *fakeAuditSink) Record(_ context.Context, actor, action, target string, details map[string]any) error {
	f.mu.Lock()
	f.entries = append(f.entries, recordedAudit{Actor: actor, Action: action, Target: target, Details: details})
	f.mu.Unlock()
	return nil
}

func (f *fakeAuditSink) FindAction(action string) []recordedAudit {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []recordedAudit
	for _, e := range f.entries {
		if e.Action == action {
			out = append(out, e)
		}
	}
	return out
}

// ---------- Fake BuildQueue Port ----------

type fakeBuildQueue struct {
	mu        sync.Mutex
	pending   map[string]int
	cancelled []string
}

func newFakeBuildQueue() *fakeBuildQueue {
	return &fakeBuildQueue{pending: make(map[string]int)}
}

func (b *fakeBuildQueue) SetPending(turnID string, n int) {
	b.mu.Lock()
	b.pending[turnID] = n
	b.mu.Unlock()
}

func (b *fakeBuildQueue) PendingFor(_ context.Context, turnID string) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.pending[turnID], nil
}

func (b *fakeBuildQueue) CancelTurnJobs(_ context.Context, turnID string) error {
	b.mu.Lock()
	b.cancelled = append(b.cancelled, turnID)
	delete(b.pending, turnID)
	b.mu.Unlock()
	return nil
}

func (b *fakeBuildQueue) Cancelled() []string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return slices.Clone(b.cancelled)
}

func int64Ptr(v int64) *int64 { return &v }

func mustNewScheduler(t *testing.T, cfg turns.Config, deps turns.Deps) *turns.Scheduler {
	t.Helper()
	sched, err := turns.New(cfg, deps)
	if err != nil {
		t.Fatalf("turns.New: %v", err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = sched.Close(ctx)
	})
	return sched
}

func seedBasicWorkspace(t *testing.T, st *store.Store) (orgID, prjID string, members []string) {
	t.Helper()
	orgID = "org_test_1"
	prjID = "prj_test_1"
	seedOrg(t, st, orgID, "Example Studio Test")
	seedProject(t, st, prjID, orgID, "Guild Hall", adapters.KindHermes)
	for i := 1; i <= 10; i++ {
		mid := fmt.Sprintf("mem_%02d", i)
		seedMember(t, st, mid, fmt.Sprintf("Member %02d", i))
		seedProjectMember(t, st, prjID, mid)
		seedRoleGrant(t, st, mid, "developer", "project:"+prjID)
		members = append(members, mid)
	}
	return orgID, prjID, members
}
