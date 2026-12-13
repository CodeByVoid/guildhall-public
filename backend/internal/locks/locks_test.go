package locks

import (
	"context"
	"errors"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/CodeByVoid/guildhall/backend/internal/limits"
	"github.com/CodeByVoid/guildhall/backend/internal/store"
)

type fakeClock struct {
	mu   sync.Mutex
	wall time.Time
	mono time.Duration
}

func newFakeClock() *fakeClock {
	return &fakeClock{wall: time.Date(2026, 12, 12, 10, 0, 0, 0, time.UTC)}
}

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.wall
}

func (c *fakeClock) Monotonic() time.Duration {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.mono
}

func (c *fakeClock) Advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.wall = c.wall.Add(d)
	c.mono += d
}

func (c *fakeClock) SkewWall(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.wall = c.wall.Add(d)
}

type fakeAudit struct {
	mu     sync.Mutex
	events []AuditEvent
}

func (a *fakeAudit) Record(_ context.Context, ev AuditEvent) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.events = append(a.events, ev)
	return nil
}

func (a *fakeAudit) list() []AuditEvent {
	a.mu.Lock()
	defer a.mu.Unlock()
	return append([]AuditEvent(nil), a.events...)
}

type fakeMetrics struct {
	mu          sync.Mutex
	held        int
	expired     int
	staleTokens int
	waits       []time.Duration
}

func (m *fakeMetrics) SetLocksHeld(n int) { m.mu.Lock(); m.held = n; m.mu.Unlock() }
func (m *fakeMetrics) ObserveWait(d time.Duration) {
	m.mu.Lock()
	m.waits = append(m.waits, d)
	m.mu.Unlock()
}
func (m *fakeMetrics) IncExpired()    { m.mu.Lock(); m.expired++; m.mu.Unlock() }
func (m *fakeMetrics) IncStaleToken() { m.mu.Lock(); m.staleTokens++; m.mu.Unlock() }

func openTestStore(t *testing.T) *store.Store {
	t.Helper()
	sizes, err := store.SizesForProfile(string(limits.Lean))
	if err != nil {
		t.Fatalf("SizesForProfile: %v", err)
	}
	dir := t.TempDir()
	st, err := store.Open(context.Background(), store.Options{
		Path:      filepath.Join(dir, "db", "guild.db"),
		BackupDir: filepath.Join(dir, "backups"),
	}.WithSizes(sizes))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() {
		if err := st.Close(); err != nil {
			t.Errorf("store.Close: %v", err)
		}
	})
	return st
}

func TestAcquireHeartbeatReleaseAndMonotonicTokens(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t)
	clk := newFakeClock()
	aud := &fakeAudit{}
	met := &fakeMetrics{}

	mgr, err := New(st, "boot-1", Options{Clock: clk, Audit: aud, Metrics: met})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if mgr.Lease() != 60*time.Second || mgr.HeartbeatInterval() != 15*time.Second {
		t.Fatalf("defaults: lease=%s hb=%s, want 60s/15s", mgr.Lease(), mgr.HeartbeatInterval())
	}

	res := BranchResource("repo_1", "main")
	tok1, err := mgr.Acquire(ctx, res, Holder{TurnID: "trn_1", PID: 1001})
	if err != nil {
		t.Fatalf("Acquire 1: %v", err)
	}
	if tok1 != 1 {
		t.Fatalf("first fencing token = %d, want 1", tok1)
	}
	if err := mgr.Check(ctx, res, tok1); err != nil {
		t.Fatalf("Check active token: %v", err)
	}

	// Second caller cannot steal an active lock.
	_, err = mgr.Acquire(ctx, res, Holder{TurnID: "trn_2", PID: 1002})
	if !errors.Is(err, ErrLockHeld) || Reason(err) != ReasonLockHeld {
		t.Fatalf("contended Acquire err = %v (reason %q), want ErrLockHeld", err, Reason(err))
	}
	var heldErr *HeldError
	if !errors.As(err, &heldErr) || heldErr.HolderTurnID != "trn_1" || heldErr.FencingToken != 1 {
		t.Fatalf("HeldError = %+v, want trn_1 token 1", heldErr)
	}

	// Heartbeat at 45s extends lease to 105s.
	clk.Advance(45 * time.Second)
	if err := mgr.Heartbeat(ctx, res, tok1); err != nil {
		t.Fatalf("Heartbeat at 45s: %v", err)
	}
	clk.Advance(45 * time.Second) // t=90s; would be expired without heartbeat
	if err := mgr.Check(ctx, res, tok1); err != nil {
		t.Fatalf("Check after heartbeat renewal: %v", err)
	}

	// Release frees the lock while keeping the fencing token watermark.
	if err := mgr.Release(ctx, res, tok1); err != nil {
		t.Fatalf("Release: %v", err)
	}
	if err := mgr.Check(ctx, res, tok1); !errors.Is(err, ErrStaleFencingToken) {
		t.Fatalf("Check released token err = %v, want ErrStaleFencingToken", err)
	}

	// Next acquisition strictly increments fencing token.
	tok2, err := mgr.Acquire(ctx, res, Holder{TurnID: "trn_2", PID: 1002})
	if err != nil {
		t.Fatalf("Acquire 2: %v", err)
	}
	if tok2 != 2 {
		t.Fatalf("second fencing token = %d, want 2", tok2)
	}
}

func TestLeaseExpiryAndStaleFencingTokenRefused(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t)
	clk := newFakeClock()
	aud := &fakeAudit{}
	met := &fakeMetrics{}

	mgr, err := New(st, "boot-1", Options{Clock: clk, Audit: aud, Metrics: met})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	res := RepoResource("repo_1")
	tok1, err := mgr.Acquire(ctx, res, Holder{TurnID: "trn_1", PID: 111})
	if err != nil {
		t.Fatalf("Acquire: %v", err)
	}

	// Advance past the 60 s lease without a heartbeat.
	clk.Advance(61 * time.Second)

	// Expired token is refused by Check, Heartbeat, and Release.
	if err := mgr.Check(ctx, res, tok1); !errors.Is(err, ErrStaleFencingToken) || Reason(err) != ReasonStaleFencingToken {
		t.Fatalf("Check expired token err = %v (reason %q), want stale_fencing_token", err, Reason(err))
	}
	if err := mgr.Heartbeat(ctx, res, tok1); !errors.Is(err, ErrStaleFencingToken) {
		t.Fatalf("Heartbeat expired token err = %v, want stale_fencing_token", err)
	}
	if err := mgr.Release(ctx, res, tok1); !errors.Is(err, ErrStaleFencingToken) {
		t.Fatalf("Release expired token err = %v, want stale_fencing_token", err)
	}

	// List reports the unreleased lock as expired.
	list, err := mgr.List(ctx)
	if err != nil || len(list) != 1 || !list[0].Expired {
		t.Fatalf("List = %+v, err=%v; want 1 expired lock", list, err)
	}

	// Next holder can acquire immediately with fencing_token+1.
	tok2, err := mgr.Acquire(ctx, res, Holder{TurnID: "trn_2", PID: 222})
	if err != nil {
		t.Fatalf("Acquire after expiry: %v", err)
	}
	if tok2 != tok1+1 {
		t.Fatalf("tok2 = %d, want %d", tok2, tok1+1)
	}
	// Old holder's token remains refused against the new holder.
	if err := mgr.Check(ctx, res, tok1); !errors.Is(err, ErrStaleFencingToken) {
		t.Fatalf("Check superseded token err = %v, want stale_fencing_token", err)
	}
	if err := mgr.Check(ctx, res, tok2); err != nil {
		t.Fatalf("Check new token: %v", err)
	}

	// Audit and metrics saw the stale token rejections.
	if met.staleTokens < 2 || met.expired != 1 {
		t.Fatalf("metrics stale=%d expired=%d, want >=2 and 1", met.staleTokens, met.expired)
	}
	evs := aud.list()
	if len(evs) < 2 || evs[0].Action != "lock.stale_token" {
		t.Fatalf("audit events = %+v, want lock.stale_token", evs)
	}
}

func TestClockSkewImmunity(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t)
	clk := newFakeClock()
	mgr, err := New(st, "boot-1", Options{Clock: clk})
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	res := ArchiveResource("prj_1")
	tok, err := mgr.Acquire(ctx, res, Holder{TurnID: "job_1"})
	if err != nil {
		t.Fatalf("Acquire: %v", err)
	}

	// Wall clock jumps forward +10 minutes (NTP step), monotonic clock only moves 10 s.
	clk.SkewWall(10 * time.Minute)
	clk.Advance(10 * time.Second)
	if err := mgr.Check(ctx, res, tok); err != nil {
		t.Fatalf("forward wall-clock skew falsely expired lease: %v", err)
	}

	// Wall clock jumps backward -20 minutes, monotonic moves another 51 s (total 61 s > 60 s).
	clk.SkewWall(-20 * time.Minute)
	clk.Advance(51 * time.Second)
	if err := mgr.Check(ctx, res, tok); !errors.Is(err, ErrStaleFencingToken) {
		t.Fatalf("backward wall-clock skew hid lease expiry: err = %v", err)
	}
}

func TestBootIDChangeExpiresStaleLocks(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t)
	clk := newFakeClock()

	boot1, err := New(st, "boot-old", Options{Clock: clk})
	if err != nil {
		t.Fatalf("New boot1: %v", err)
	}
	resA := BranchResource("repo_1", "feat/a")
	resB := DevinfoResource("default")
	tokA1, err := boot1.Acquire(ctx, resA, Holder{TurnID: "trn_old_a", PID: 500})
	if err != nil {
		t.Fatalf("Acquire A: %v", err)
	}
	if _, err := boot1.Acquire(ctx, resB, Holder{TurnID: "job_old_b", PID: 501}); err != nil {
		t.Fatalf("Acquire B: %v", err)
	}

	// Simulate guildd restart with a new boot ID while leases are still well within 60 s.
	clk.Advance(5 * time.Second)
	boot2, err := New(st, "boot-new", Options{Clock: clk})
	if err != nil {
		t.Fatalf("New boot2: %v", err)
	}

	// Even before ExpireBootLocks runs, old boot's token is invalid in boot2.
	if err := boot2.Check(ctx, resA, tokA1); !errors.Is(err, ErrStaleFencingToken) {
		t.Fatalf("Check old boot token = %v, want stale_fencing_token", err)
	}

	n, err := boot2.ExpireBootLocks(ctx)
	if err != nil {
		t.Fatalf("ExpireBootLocks: %v", err)
	}
	if n != 2 {
		t.Fatalf("ExpireBootLocks freed %d locks, want 2", n)
	}
	list, err := boot2.List(ctx)
	if err != nil || len(list) != 0 {
		t.Fatalf("List after ExpireBootLocks = %+v, err=%v; want empty", list, err)
	}

	// Re-acquiring after boot expiry advances fencing_token to 2 (never resets to 1).
	tokA2, err := boot2.Acquire(ctx, resA, Holder{TurnID: "trn_new_a", PID: 600})
	if err != nil {
		t.Fatalf("Acquire A in boot2: %v", err)
	}
	if tokA2 != tokA1+1 {
		t.Fatalf("tokA2 = %d, want %d", tokA2, tokA1+1)
	}
}

func TestReleaseExpiredRefusesLiveLockAndFreesExpiredLock(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t)
	clk := newFakeClock()
	aud := &fakeAudit{}
	mgr, err := New(st, "boot-1", Options{Clock: clk, Audit: aud})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	res := BranchResource("repo_1", "release")
	tok, err := mgr.Acquire(ctx, res, Holder{TurnID: "trn_live", PID: 777})
	if err != nil {
		t.Fatalf("Acquire: %v", err)
	}

	// Live lock cannot be force-released (Master Plan 11.2, C18).
	if err := mgr.ReleaseExpired(ctx, "mem_admin", res, tok); !errors.Is(err, ErrLockHeld) {
		t.Fatalf("ReleaseExpired on live lock = %v, want ErrLockHeld", err)
	}

	// After lease expiry, admin can release it and audit records lock.force_released.
	clk.Advance(61 * time.Second)
	if err := mgr.ReleaseExpired(ctx, "mem_admin", res, tok); err != nil {
		t.Fatalf("ReleaseExpired on expired lock: %v", err)
	}
	evs := aud.list()
	if len(evs) != 1 || evs[0].Action != "lock.force_released" || evs[0].Actor != "mem_admin" {
		t.Fatalf("audit = %+v, want lock.force_released by mem_admin", evs)
	}
}

func TestWaitAcquireFIFOHandoffAndConcurrentAcquire(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t)
	mgr, err := New(st, "boot-1", Options{
		Lease:     200 * time.Millisecond,
		Heartbeat: 50 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	res := BranchResource("repo_1", "concurrent")
	tok1, err := mgr.Acquire(ctx, res, Holder{TurnID: "trn_first"})
	if err != nil {
		t.Fatalf("Acquire 1: %v", err)
	}

	waitingCh := make(chan HeldError, 1)
	doneCh := make(chan int64, 1)
	errCh := make(chan error, 1)
	go func() {
		tok, err := mgr.WaitAcquire(ctx, res, Holder{TurnID: "trn_second"}, func(h HeldError) {
			select {
			case waitingCh <- h:
			default:
			}
		})
		if err != nil {
			errCh <- err
			return
		}
		doneCh <- tok
	}()

	select {
	case held := <-waitingCh:
		if held.HolderTurnID != "trn_first" {
			t.Fatalf("onWaiting holder = %q, want trn_first", held.HolderTurnID)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for waiter callback")
	}

	if err := mgr.Release(ctx, res, tok1); err != nil {
		t.Fatalf("Release 1: %v", err)
	}
	select {
	case tok2 := <-doneCh:
		if tok2 != 2 {
			t.Fatalf("waiter acquired token %d, want 2", tok2)
		}
	case err := <-errCh:
		t.Fatalf("WaitAcquire failed: %v", err)
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for handoff")
	}

	// Concurrent Acquire race test: exactly one goroutine wins on a free resource.
	resRace := BranchResource("repo_2", "race")
	const n = 10
	var wg sync.WaitGroup
	wins := make(chan int64, n)
	for i := range n {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			tok, err := mgr.Acquire(ctx, resRace, Holder{TurnID: "trn_race", PID: id})
			if err == nil {
				wins <- tok
			} else if !errors.Is(err, ErrLockHeld) {
				t.Errorf("unexpected error: %v", err)
			}
		}(i)
	}
	wg.Wait()
	close(wins)
	count := 0
	for range wins {
		count++
	}
	if count != 1 {
		t.Fatalf("concurrent winners = %d, want 1", count)
	}
}

func TestRunHeartbeatMaintainsLeaseAndStopsOnLoss(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	st := openTestStore(t)
	mgr, err := New(st, "boot-1", Options{
		Lease:     120 * time.Millisecond,
		Heartbeat: 30 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	res := BranchResource("repo_1", "hb")
	tok, err := mgr.Acquire(ctx, res, Holder{TurnID: "trn_hb"})
	if err != nil {
		t.Fatalf("Acquire: %v", err)
	}

	lost := make(chan error, 1)
	go mgr.RunHeartbeat(ctx, res, tok, func(err error) { lost <- err })

	// Stay alive past the original 120ms lease via heartbeats.
	time.Sleep(180 * time.Millisecond)
	if err := mgr.Check(ctx, res, tok); err != nil {
		t.Fatalf("lease expired despite RunHeartbeat: %v", err)
	}

	// Releasing externally causes the next heartbeat to see stale_fencing_token and invoke onLost.
	if err := mgr.Release(ctx, res, tok); err != nil {
		t.Fatalf("Release: %v", err)
	}
	select {
	case err := <-lost:
		if !errors.Is(err, ErrStaleFencingToken) {
			t.Fatalf("onLost err = %v, want ErrStaleFencingToken", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for RunHeartbeat onLost")
	}
}
