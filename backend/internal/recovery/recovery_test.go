package recovery

import (
	"context"
	"errors"
	"os/exec"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/CodeByVoid/guildhall/backend/internal/limits"
	"github.com/CodeByVoid/guildhall/backend/internal/locks"
	"github.com/CodeByVoid/guildhall/backend/internal/store"
)

type fakeTerminator struct {
	alivePIDs map[int]bool
	calls     []int
	failPID   int
}

func (f *fakeTerminator) Terminate(_ context.Context, pid int, _ string) (bool, error) {
	f.calls = append(f.calls, pid)
	if f.failPID != 0 && pid == f.failPID {
		return false, errors.New("permission denied")
	}
	if f.alivePIDs[pid] {
		delete(f.alivePIDs, pid)
		return true, nil
	}
	return false, nil
}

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

func seedRecoveryDB(t *testing.T, st *store.Store, oldBoot string) {
	t.Helper()
	ctx := context.Background()
	err := st.Tx(ctx, func(w *store.Writer) error {
		stmts := []string{
			`INSERT INTO organization (id, name, kind, created_at) VALUES ('org_1', 'Team', 'company', 1000)`,
			`INSERT INTO member (id, feishu_open_id, name, language, status) VALUES ('mem_1', 'ou_1', 'Alice', 'zh-Hans', 'active')`,
			`INSERT INTO project (id, org_id, name, stage, created_at) VALUES ('prj_1', 'org_1', 'App', 'build', 1000)`,
			`INSERT INTO thread (id, project_id, visibility, creator_id, status, created_at, updated_at) VALUES
				('thr_start', 'prj_1', 'shared', 'mem_1', 'Running', 1000, 1000),
				('thr_run',   'prj_1', 'shared', 'mem_1', 'Running', 1000, 1000),
				('thr_steer', 'prj_1', 'shared', 'mem_1', 'Running', 1000, 1000),
				('thr_done',  'prj_1', 'shared', 'mem_1', 'Idle',    1000, 1000)`,
			`INSERT INTO turn (id, thread_id, initiator_id, state, boot_id, executor_pid, started_at) VALUES
				('trn_start', 'thr_start', 'mem_1', 'Starting',  '` + oldBoot + `', 41001, 1001),
				('trn_run',   'thr_run',   'mem_1', 'Running',   '` + oldBoot + `', 41002, 1002),
				('trn_steer', 'thr_steer', 'mem_1', 'Steering',  '` + oldBoot + `', 41003, 1003),
				('trn_done',  'thr_done',  'mem_1', 'Completed', '` + oldBoot + `', 41004, 1004),
				('trn_pend',  'thr_done',  'mem_1', 'Pending',   '` + oldBoot + `', NULL,  1005)`,
		}
		for _, q := range stmts {
			if _, err := w.ExecContext(ctx, q); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		t.Fatalf("seedRecoveryDB: %v", err)
	}
}

func TestRecoverySteps1To3And9BeforeListeners(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t)
	seedRecoveryDB(t, st, "boot-prev")

	// Seed two locks from the previous boot.
	oldLocks, err := locks.New(st, "boot-prev", locks.Options{})
	if err != nil {
		t.Fatalf("old locks.New: %v", err)
	}
	if _, err := oldLocks.Acquire(ctx, locks.BranchResource("repo_1", "main"), locks.Holder{TurnID: "trn_run", PID: 41002}); err != nil {
		t.Fatalf("old Acquire 1: %v", err)
	}
	if _, err := oldLocks.Acquire(ctx, locks.RepoResource("repo_1"), locks.Holder{TurnID: "trn_steer", PID: 41003}); err != nil {
		t.Fatalf("old Acquire 2: %v", err)
	}

	// New boot starts recovery before opening HTTP/WS listeners.
	newLocks, err := locks.New(st, "boot-curr", locks.Options{})
	if err != nil {
		t.Fatalf("new locks.New: %v", err)
	}
	term := &fakeTerminator{alivePIDs: map[int]bool{41002: true, 41003: true}}
	var readyCalled bool
	var recoveringDuringReady bool

	var runner *Runner
	runner, err = NewRunner(Config{
		BootID:     "boot-curr",
		Store:      st,
		Locks:      newLocks,
		Terminator: term,
		OnReady: func(_ context.Context, _ Report) error {
			readyCalled = true
			recoveringDuringReady = runner.Recovering()
			return nil
		},
	})
	if err != nil {
		t.Fatalf("NewRunner: %v", err)
	}
	// While recovery has not run yet, Recovering() must be true.
	if !runner.Recovering() {
		t.Fatal("Recovering() = false before Run, want true")
	}

	// Register WP-111 extension hooks in slots 4 and 8 to prove clean step ordering.
	var stepOrder []int
	if err := runner.Register(Step{
		Number: StepBuildJobs,
		Name:   "test_build_jobs",
		Run: func(_ context.Context, state *State) error {
			stepOrder = append(stepOrder, StepBuildJobs)
			if !runner.Recovering() {
				t.Error("Recovering() became false before step 9")
			}
			state.Report.InterruptedJobs = 2
			return nil
		},
	}); err != nil {
		t.Fatalf("Register step 4: %v", err)
	}
	if err := runner.Register(Step{
		Number: StepAuditAndAlert,
		Name:   "test_audit_alert",
		Run: func(_ context.Context, state *State) error {
			stepOrder = append(stepOrder, StepAuditAndAlert)
			// Step 8 can read counts from steps 1–4.
			if state.Report.ExpiredLocks != 2 || len(state.Report.InterruptedTurns) != 3 || state.Report.InterruptedJobs != 2 {
				t.Errorf("unexpected counts at step 8: %+v", state.Report)
			}
			return nil
		},
	}); err != nil {
		t.Fatalf("Register step 8: %v", err)
	}

	report, err := runner.Run(ctx)
	if err != nil {
		t.Fatalf("runner.Run: %v", err)
	}
	if runner.Recovering() {
		t.Fatal("Recovering() = true after step 9, want false")
	}
	if !readyCalled || recoveringDuringReady {
		t.Fatalf("readyCalled=%v, want true", readyCalled)
	}
	if !report.IntegrityOK {
		t.Fatal("IntegrityOK = false, want true")
	}
	if report.ExpiredLocks != 2 {
		t.Fatalf("ExpiredLocks = %d, want 2", report.ExpiredLocks)
	}
	if len(report.InterruptedTurns) != 3 {
		t.Fatalf("InterruptedTurns = %d, want 3", len(report.InterruptedTurns))
	}
	if !slices.Equal(report.TerminatedPIDs, []int{41002, 41003}) {
		t.Fatalf("TerminatedPIDs = %v, want [41002 41003]", report.TerminatedPIDs)
	}
	if !slices.Equal(stepOrder, []int{StepBuildJobs, StepAuditAndAlert}) {
		t.Fatalf("extension step order = %v, want [4 8]", stepOrder)
	}

	// Verify exact step order in report: all 9 Master Plan 11.4 steps (1..9).
	var gotSteps []int
	for _, s := range report.Steps {
		gotSteps = append(gotSteps, s.Number)
	}
	if !slices.Equal(gotSteps, []int{1, 2, 3, 4, 5, 6, 7, 8, 9}) {
		t.Fatalf("executed steps = %v, want [1 2 3 4 5 6 7 8 9]", gotSteps)
	}
	// Duplicate registration on an already-overridden extension slot must fail.
	if err := runner.Register(Step{Number: StepBuildJobs, Name: "dup", Run: func(context.Context, *State) error { return nil }}); err == nil {
		t.Fatal("duplicate Register(StepBuildJobs) succeeded, want error")
	}

	// Verify DB state: live turns are Interrupted, Completed and Pending untouched, threads Interrupted, events written.
	err = st.Read(ctx, func(rd *store.Reader) error {
		checkTurn := func(id, wantState string) {
			t.Helper()
			var state string
			if err := rd.QueryRowContext(ctx, `SELECT state FROM turn WHERE id = ?`, id).Scan(&state); err != nil {
				t.Fatalf("read turn %s: %v", id, err)
			}
			if state != wantState {
				t.Errorf("turn %s state = %q, want %q", id, state, wantState)
			}
		}
		checkTurn("trn_start", "Interrupted")
		checkTurn("trn_run", "Interrupted")
		checkTurn("trn_steer", "Interrupted")
		checkTurn("trn_done", "Completed")
		checkTurn("trn_pend", "Pending")

		for _, tid := range []string{"thr_start", "thr_run", "thr_steer"} {
			var status string
			if err := rd.QueryRowContext(ctx, `SELECT status FROM thread WHERE id = ?`, tid).Scan(&status); err != nil {
				t.Fatalf("read thread %s: %v", tid, err)
			}
			if status != "Interrupted" {
				t.Errorf("thread %s status = %q, want Interrupted", tid, status)
			}
			var evCount int
			if err := rd.QueryRowContext(ctx, `SELECT COUNT(*) FROM event WHERE topic = ? AND type = 'thread.interrupted'`, "thread:"+tid).Scan(&evCount); err != nil {
				t.Fatalf("read event %s: %v", tid, err)
			}
			if evCount != 1 {
				t.Errorf("thread %s thread.interrupted events = %d, want 1", tid, evCount)
			}
		}
		var doneStatus string
		if err := rd.QueryRowContext(ctx, `SELECT status FROM thread WHERE id = 'thr_done'`).Scan(&doneStatus); err != nil {
			t.Fatalf("read thr_done: %v", err)
		}
		if doneStatus != "Idle" {
			t.Errorf("thr_done status = %q, want Idle", doneStatus)
		}
		return nil
	})
	if err != nil {
		t.Fatalf("verify DB: %v", err)
	}

	// Locks from previous boot must all be released.
	held, err := newLocks.List(ctx)
	if err != nil || len(held) != 0 {
		t.Fatalf("locks after recovery = %+v, err=%v; want empty", held, err)
	}
}

func TestRecoveryFailureKeepsRecoveringTrue(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t)
	seedRecoveryDB(t, st, "boot-prev")
	lks, err := locks.New(st, "boot-curr", locks.Options{})
	if err != nil {
		t.Fatalf("locks.New: %v", err)
	}
	term := &fakeTerminator{alivePIDs: map[int]bool{41002: true}, failPID: 41002}
	runner, err := NewRunner(Config{
		BootID:     "boot-curr",
		Store:      st,
		Locks:      lks,
		Terminator: term,
	})
	if err != nil {
		t.Fatalf("NewRunner: %v", err)
	}
	if _, err := runner.Run(ctx); err == nil {
		t.Fatal("Run succeeded despite terminator failure, want error")
	}
	if !runner.Recovering() {
		t.Fatal("Recovering() = false after failed Run, want true")
	}
}

func TestOSProcessTerminatorKillsRealSubprocess(t *testing.T) {
	ctx := context.Background()
	cmd := exec.Command("sleep", "30")
	if err := cmd.Start(); err != nil {
		t.Fatalf("start sleep subprocess: %v", err)
	}
	pid := cmd.Process.Pid
	waitDone := make(chan error, 1)
	go func() { waitDone <- cmd.Wait() }()

	term := NewOSProcessTerminator(500 * time.Millisecond)
	killed, err := term.Terminate(ctx, pid, "boot-prev")
	if err != nil {
		t.Fatalf("Terminate live subprocess %d: %v", pid, err)
	}
	if !killed {
		t.Fatalf("Terminate reported killed=false for live subprocess %d", pid)
	}
	<-waitDone

	// Terminating an already-exited PID returns (false, nil).
	killedAgain, err := term.Terminate(ctx, pid, "boot-prev")
	if err != nil || killedAgain {
		t.Fatalf("Terminate exited pid = (%v, %v), want (false, nil)", killedAgain, err)
	}
}
