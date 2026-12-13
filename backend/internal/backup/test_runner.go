package backup

import (
	"context"
	"fmt"
	"strings"
	"sync"

	"github.com/oklog/ulid/v2"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"

	v1 "github.com/CodeByVoid/guildhall/backend/gen/guildhall/v1"
	"github.com/CodeByVoid/guildhall/backend/internal/backup/targets"
	"github.com/CodeByVoid/guildhall/backend/internal/identity"
	"github.com/CodeByVoid/guildhall/backend/internal/store"
)

// AsyncTestState captures the live or final state of an async RunBackupTest or RunRestoreTest run.
type AsyncTestState struct {
	TestID      string
	Kind        string // "backup_test" | "restore_test"
	TargetID    string
	Result      *v1.TestResult
	DrillReport *DrillReport
	Done        bool
}

type asyncTestEntry struct {
	state AsyncTestState
	done  chan struct{}
}

type asyncTestTracker struct {
	mu      sync.RWMutex
	active  map[string]string          // "<kind>:<targetID>" -> testID
	entries map[string]*asyncTestEntry // testID -> entry
	wg      sync.WaitGroup
}

func newAsyncTestTracker() *asyncTestTracker {
	return &asyncTestTracker{
		active:  make(map[string]string),
		entries: make(map[string]*asyncTestEntry),
	}
}

func (t *asyncTestTracker) start(kind, targetID, testID string, startedAt int64) (*asyncTestEntry, bool) {
	key := kind + ":" + targetID
	t.mu.Lock()
	defer t.mu.Unlock()
	if _, running := t.active[key]; running {
		return nil, false
	}
	e := &asyncTestEntry{
		state: AsyncTestState{
			TestID:   testID,
			Kind:     kind,
			TargetID: targetID,
			Result: &v1.TestResult{
				TestId:    testID,
				State:     v1.TestState_TEST_STATE_RUNNING,
				StartedAt: startedAt,
				Summary:   "running",
			},
		},
		done: make(chan struct{}),
	}
	t.active[key] = testID
	t.entries[testID] = e
	t.wg.Add(1)
	return e, true
}

func (t *asyncTestTracker) complete(kind, targetID, testID string, res *v1.TestResult, rep *DrillReport) {
	key := kind + ":" + targetID
	t.mu.Lock()
	delete(t.active, key)
	e := t.entries[testID]
	if e != nil {
		e.state.Result = res
		e.state.DrillReport = rep
		e.state.Done = true
		close(e.done)
	}
	t.mu.Unlock()
	t.wg.Done()
}

func (t *asyncTestTracker) get(testID string) (AsyncTestState, bool) {
	t.mu.RLock()
	defer t.mu.RUnlock()
	e, ok := t.entries[testID]
	if !ok {
		return AsyncTestState{}, false
	}
	cp := e.state
	if cp.Result != nil {
		cp.Result = proto.Clone(cp.Result).(*v1.TestResult)
	}
	return cp, true
}

func (t *asyncTestTracker) wait(ctx context.Context, testID string) (AsyncTestState, error) {
	t.mu.RLock()
	e, ok := t.entries[testID]
	t.mu.RUnlock()
	if !ok {
		return AsyncTestState{}, fmt.Errorf("%w: test %q", ErrNotFound, testID)
	}
	select {
	case <-e.done:
		st, _ := t.get(testID)
		return st, nil
	case <-ctx.Done():
		return AsyncTestState{}, ctx.Err()
	}
}

func (t *asyncTestTracker) waitAll(ctx context.Context) error {
	ch := make(chan struct{})
	go func() {
		t.wg.Wait()
		close(ch)
	}()
	select {
	case <-ch:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// StartBackupTestAsync authorizes and launches RunBackupTest asynchronously (AdminService.RunBackupTest),
// publishing `test.progress` and `test.completed` events on topic `hub` and returning a `tst_<ulid>` ID.
func (m *Manager) StartBackupTestAsync(ctx context.Context, targetID, actorID string, clientKind identity.ClientKind) (string, error) {
	if isMobileOrH5Client(clientKind) {
		return "", newWireErr(ErrDesktopRequired, "running a backup test requires a desktop client", nil)
	}
	if err := m.requireManageActor(ctx, actorID); err != nil {
		return "", err
	}
	targetID = strings.TrimSpace(targetID)
	if targetID == "" {
		return "", newWireErr(ErrInvalidArgument, "target_id is required", nil)
	}
	if _, err := m.GetTarget(ctx, targetID); err != nil {
		return "", err
	}

	testID := "tst_" + ulid.Make().String()
	startedAt := m.now().UTC().UnixMilli()
	entry, ok := m.asyncTests.start("backup_test", targetID, testID, startedAt)
	if !ok {
		return "", newWireErr(ErrTestRunning, fmt.Sprintf("a backup test for target %s is already running", targetID), nil)
	}
	m.publishTestEventBestEffort(ctx, "test.progress", &v1.TestPayload{
		TestId:    testID,
		Kind:      "backup_test",
		SubjectId: targetID,
		Result:    proto.Clone(entry.state.Result).(*v1.TestResult),
	})

	runCtx := context.WithoutCancel(ctx)
	go func() {
		res, err := m.RunBackupTest(runCtx, targetID, actorID)
		endedAt := m.now().UTC().UnixMilli()
		var protoRes *v1.TestResult
		if err != nil {
			protoRes = &v1.TestResult{
				TestId:    testID,
				State:     v1.TestState_TEST_STATE_FAILED,
				StartedAt: startedAt,
				EndedAt:   proto.Int64(endedAt),
				Summary:   err.Error(),
				Checks: []*v1.TestCheck{{
					Key:       "backup_test",
					State:     v1.CheckState_CHECK_STATE_FAIL,
					ErrorText: err.Error(),
				}},
			}
		} else {
			protoRes = TargetTestResultToProto(testID, startedAt, res)
		}
		m.asyncTests.complete("backup_test", targetID, testID, protoRes, nil)
		m.publishTestEventBestEffort(runCtx, "test.completed", &v1.TestPayload{
			TestId:    testID,
			Kind:      "backup_test",
			SubjectId: targetID,
			Result:    protoRes,
		})
	}()
	return testID, nil
}

// StartRestoreTestAsync authorizes and launches RunRestoreTest asynchronously (AdminService.RunRestoreTest),
// publishing `test.progress` and `test.completed` events on topic `hub` and returning a `tst_<ulid>` ID.
func (m *Manager) StartRestoreTestAsync(ctx context.Context, targetID, setID, actorID string, clientKind identity.ClientKind) (string, error) {
	if isMobileOrH5Client(clientKind) {
		return "", newWireErr(ErrDesktopRequired, "running a restore test requires a desktop client", nil)
	}
	if err := m.requireManageActor(ctx, actorID); err != nil {
		return "", err
	}
	targetID = strings.TrimSpace(targetID)
	if targetID == "" {
		return "", newWireErr(ErrInvalidArgument, "target_id is required", nil)
	}
	if _, err := m.GetTarget(ctx, targetID); err != nil {
		return "", err
	}

	testID := "tst_" + ulid.Make().String()
	startedAt := m.now().UTC().UnixMilli()
	entry, ok := m.asyncTests.start("restore_test", targetID, testID, startedAt)
	if !ok {
		return "", newWireErr(ErrTestRunning, fmt.Sprintf("a restore test for target %s is already running", targetID), nil)
	}
	m.publishTestEventBestEffort(ctx, "test.progress", &v1.TestPayload{
		TestId:    testID,
		Kind:      "restore_test",
		SubjectId: targetID,
		Result:    proto.Clone(entry.state.Result).(*v1.TestResult),
	})

	runCtx := context.WithoutCancel(ctx)
	go func() {
		rep, err := m.RunRestoreTest(runCtx, targetID, strings.TrimSpace(setID), actorID)
		endedAt := m.now().UTC().UnixMilli()
		var (
			protoRes *v1.TestResult
			repPtr   *DrillReport
		)
		if err != nil {
			protoRes = &v1.TestResult{
				TestId:    testID,
				State:     v1.TestState_TEST_STATE_FAILED,
				StartedAt: startedAt,
				EndedAt:   proto.Int64(endedAt),
				Summary:   err.Error(),
				Checks: []*v1.TestCheck{{
					Key:       "restore_test",
					State:     v1.CheckState_CHECK_STATE_FAIL,
					ErrorText: err.Error(),
				}},
			}
		} else {
			repCopy := rep
			repPtr = &repCopy
			protoRes = DrillReportToTestResultProto(testID, rep)
		}
		m.asyncTests.complete("restore_test", targetID, testID, protoRes, repPtr)
		m.publishTestEventBestEffort(runCtx, "test.completed", &v1.TestPayload{
			TestId:    testID,
			Kind:      "restore_test",
			SubjectId: targetID,
			Result:    protoRes,
		})
	}()
	return testID, nil
}

// GetAsyncTest returns the current state of an async backup or restore test by testID.
func (m *Manager) GetAsyncTest(testID string) (AsyncTestState, bool) {
	if m.asyncTests == nil {
		return AsyncTestState{}, false
	}
	return m.asyncTests.get(testID)
}

// WaitAsyncTest blocks until the async test identified by testID finishes or ctx is cancelled.
func (m *Manager) WaitAsyncTest(ctx context.Context, testID string) (AsyncTestState, error) {
	if m.asyncTests == nil {
		return AsyncTestState{}, fmt.Errorf("%w: test %q", ErrNotFound, testID)
	}
	return m.asyncTests.wait(ctx, testID)
}

// WaitAllAsyncTests waits for all background backup/restore test goroutines to finish.
func (m *Manager) WaitAllAsyncTests(ctx context.Context) error {
	if m.asyncTests == nil {
		return nil
	}
	return m.asyncTests.waitAll(ctx)
}

func (m *Manager) publishTestEventBestEffort(ctx context.Context, eventType string, payload *v1.TestPayload) {
	if m.store == nil || payload == nil {
		return
	}
	raw, err := protojson.Marshal(payload)
	if err != nil {
		return
	}
	_ = m.store.Tx(ctx, func(w *store.Writer) error {
		_, aerr := w.AppendEvent(ctx, "hub", eventType, raw)
		return aerr
	})
}

// TargetTestResultToProto converts a targets.TestResult to *guildhallv1.TestResult.
func TargetTestResultToProto(testID string, startedAt int64, res targets.TestResult) *v1.TestResult {
	if startedAt == 0 {
		startedAt = res.CheckedAt
	}
	state := v1.TestState_TEST_STATE_FAILED
	if res.OK {
		state = v1.TestState_TEST_STATE_PASSED
	}
	checks := make([]*v1.TestCheck, 0, len(res.Checks))
	for _, c := range res.Checks {
		errText := ""
		if c.Status == targets.CheckFail || c.Status == targets.CheckWarn {
			errText = c.Detail
			if errText == "" {
				errText = c.Message
			}
		}
		var facts map[string]string
		if c.Message != "" {
			facts = map[string]string{"message": c.Message}
		}
		checks = append(checks, &v1.TestCheck{
			Key:        c.Check,
			State:      targetCheckStatusToProto(c.Status),
			ErrorText:  errText,
			DurationMs: c.DurationMs,
			Facts:      facts,
		})
	}
	ended := res.CheckedAt
	if ended == 0 {
		ended = startedAt
	}
	return &v1.TestResult{
		TestId:    testID,
		State:     state,
		Checks:    checks,
		StartedAt: startedAt,
		EndedAt:   proto.Int64(ended),
		Summary:   res.Summary,
	}
}

// DrillReportToTestResultProto converts a DrillReport to *guildhallv1.TestResult.
func DrillReportToTestResultProto(testID string, rep DrillReport) *v1.TestResult {
	state := v1.TestState_TEST_STATE_FAILED
	if rep.Result == "ok" {
		state = v1.TestState_TEST_STATE_PASSED
	}
	checks := make([]*v1.TestCheck, 0, len(rep.Checks))
	for _, c := range rep.Checks {
		errText := ""
		if c.Status == targets.CheckFail || c.Status == targets.CheckWarn {
			errText = c.Detail
			if errText == "" {
				errText = c.Message
			}
		}
		var facts map[string]string
		if c.Message != "" {
			facts = map[string]string{"message": c.Message}
		}
		checks = append(checks, &v1.TestCheck{
			Key:        c.Check,
			State:      targetCheckStatusToProto(c.Status),
			ErrorText:  errText,
			DurationMs: c.DurationMs,
			Facts:      facts,
		})
	}
	summary := rep.Result
	if rep.Error != "" {
		summary = rep.Error
	}
	return &v1.TestResult{
		TestId:    testID,
		State:     state,
		Checks:    checks,
		StartedAt: rep.StartedAt,
		EndedAt:   proto.Int64(rep.EndedAt),
		Summary:   summary,
	}
}

func targetCheckStatusToProto(st targets.CheckStatus) v1.CheckState {
	switch st {
	case targets.CheckPass:
		return v1.CheckState_CHECK_STATE_PASS
	case targets.CheckWarn:
		return v1.CheckState_CHECK_STATE_WARN
	case targets.CheckFail:
		return v1.CheckState_CHECK_STATE_FAIL
	case targets.CheckSkipped:
		return v1.CheckState_CHECK_STATE_SKIPPED
	default:
		return v1.CheckState_CHECK_STATE_UNSPECIFIED
	}
}
