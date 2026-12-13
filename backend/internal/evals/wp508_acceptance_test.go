package evals_test

import (
	"context"
	"errors"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/CodeByVoid/guildhall/backend/internal/audit"
	"github.com/CodeByVoid/guildhall/backend/internal/evals"
	"github.com/CodeByVoid/guildhall/backend/internal/store"
	"github.com/CodeByVoid/guildhall/backend/internal/testkit"
)

func repoOpsEvalsDir(t *testing.T) string {
	t.Helper()
	_, file, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("cannot resolve test file path")
	}
	// <repo>/backend/internal/evals/wp508_acceptance_test.go -> <repo>/ops/evals
	return filepath.Clean(filepath.Join(filepath.Dir(file), "..", "..", "..", "ops", "evals"))
}

type fakeCoordinatorStagingRunner struct {
	profilesSeen []string
	failTasks    map[string]map[string]bool // bindingVersion -> taskID -> fail
	touchForbid  map[string]map[string]bool // bindingVersion -> taskID -> touch forbidden file
}

func (f *fakeCoordinatorStagingRunner) RunStagingTask(_ context.Context, profile string, binding evals.ModelBindingRef, task evals.GoldenTask) (evals.TaskExecutionResult, error) {
	f.profilesSeen = append(f.profilesSeen, profile)
	passedTests := make(map[string]bool, len(task.PassCriteria.RequiredTests))
	shouldFail := f.failTasks[binding.BindingVersion][task.ID]
	for _, tc := range task.PassCriteria.RequiredTests {
		passedTests[tc] = !shouldFail
	}

	changed := make([]string, 0, 2)
	if len(task.PassCriteria.MustChangeGlobs) > 0 {
		g := task.PassCriteria.MustChangeGlobs[0]
		sample := strings.ReplaceAll(g, "**/*", "sample.go")
		sample = strings.ReplaceAll(sample, "*", "sample")
		changed = append(changed, sample)
	}
	if f.touchForbid[binding.BindingVersion][task.ID] && len(task.PassCriteria.MustNotChange) > 0 {
		forbid := strings.ReplaceAll(task.PassCriteria.MustNotChange[0], "**", "secret.proto")
		changed = append(changed, forbid)
	}

	cost := int64(1500)
	dur := int64(4200)
	if strings.Contains(binding.BindingVersion, "cand") {
		cost = 1200
		dur = 3600
	}
	return evals.TaskExecutionResult{
		PassedTests:  passedTests,
		ChangedFiles: changed,
		ToolErrors:   0,
		CostMicro:    cost,
		DurationMs:   dur,
	}, nil
}

type recordingBindingSaver struct {
	saved []evals.ModelBindingRef
}

func (s *recordingBindingSaver) SaveModelBinding(_ context.Context, _ string, binding evals.ModelBindingRef) error {
	s.saved = append(s.saved, binding)
	return nil
}

// TestWP508AcceptanceGoldenSuitesAndRebindBeforeSave verifies Dev Plan §22.8 WP-508:
//  1. `ops/evals/` contains exactly 20 valid golden tasks for each of `backend`, `mobile`, `web` (60 total).
//  2. Evaluator runs against `coordinator-staging`, persists all `eval_run` rows in SQLite,
//     produces a side-by-side baseline vs candidate ComparisonReport BEFORE Save is invoked,
//     rejects Save without a preview, and commits Save cleanly once the preview has been shown!
func TestWP508AcceptanceGoldenSuitesAndRebindBeforeSave(t *testing.T) {
	ctx := context.Background()
	opsEvals := repoOpsEvalsDir(t)

	// 1. Validate all 60 golden tasks on disk (20 per project type).
	suites, err := evals.LoadAllSuites(opsEvals)
	if err != nil {
		t.Fatalf("LoadAllSuites(%s): %v", opsEvals, err)
	}
	for _, pt := range evals.CanonicalProjectTypes {
		if len(suites[pt]) != evals.TasksPerProjectType {
			t.Fatalf("project type %s has %d tasks, want %d", pt, len(suites[pt]), evals.TasksPerProjectType)
		}
	}

	dir := t.TempDir()
	clk := testkit.NewClock(time.Date(2026, 12, 14, 15, 0, 0, 0, time.UTC))
	st, err := store.Open(ctx, store.Options{
		Path:           filepath.Join(dir, "guild.db"),
		CacheSizeBytes: 8 << 20,
		Now:            clk.Now,
	})
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	aud, err := audit.Open(st, audit.Options{
		Dir:          filepath.Join(dir, "audit"),
		SegmentFsync: -1,
		Now:          clk.Now,
	})
	if err != nil {
		t.Fatalf("open audit: %v", err)
	}
	t.Cleanup(func() { _ = aud.Close() })

	baseline := evals.ModelBindingRef{
		BindingVersion:    "bind_v1_base",
		Role:              evals.ModelRoleA,
		ProviderAccountID: "prv_1",
		ModelName:         "claude-sonnet-4-5",
	}
	candidate := evals.ModelBindingRef{
		BindingVersion:    "bind_v2_cand",
		Role:              evals.ModelRoleA,
		ProviderAccountID: "prv_1",
		ModelName:         "claude-sonnet-4-6",
	}

	// Simulate: baseline fails backend-002 and mobile-001; candidate fixes both (2 improvements)
	// and touches a forbidden file on web-003 (1 regression caught by must_not_change_globs!).
	runner := &fakeCoordinatorStagingRunner{
		failTasks: map[string]map[string]bool{
			baseline.BindingVersion: {
				"backend-002": true,
				"mobile-001":  true,
			},
		},
		touchForbid: map[string]map[string]bool{
			candidate.BindingVersion: {
				"web-003": true,
			},
		},
	}
	saver := &recordingBindingSaver{}

	ev, err := evals.NewEvaluator(evals.Deps{
		OpsEvalsRoot: opsEvals,
		Store:        st,
		Runner:       runner,
		Saver:        saver,
		Audit:        evals.NewAuditAdapter(aud),
		Now:          clk.Now,
	})
	if err != nil {
		t.Fatalf("NewEvaluator: %v", err)
	}
	if err := ev.EnsureSchema(ctx); err != nil {
		t.Fatalf("EnsureSchema: %v", err)
	}

	// 2. Attempting to Save BEFORE running & showing eval preview is refused!
	if _, err := ev.ConfirmSaveRebind(ctx, evals.ConfirmSaveInput{
		ActorID:   "mem_admin1",
		PreviewID: "",
		Candidate: candidate,
	}); !errors.Is(err, evals.ErrPreviewRequired) {
		t.Fatalf("expected ErrPreviewRequired before eval, got %v", err)
	}
	if len(saver.saved) != 0 {
		t.Fatalf("saver should have 0 saves before preview, got %d", len(saver.saved))
	}

	// 3. PrepareRebind runs all 60 tasks for baseline + 60 tasks for candidate against coordinator-staging!
	preview, err := ev.PrepareRebind(ctx, evals.PrepareRebindInput{
		ActorID:   "mem_admin1",
		Baseline:  baseline,
		Candidate: candidate,
	})
	if err != nil {
		t.Fatalf("PrepareRebind: %v", err)
	}
	if preview.Saved || len(saver.saved) != 0 {
		t.Fatalf("PrepareRebind must NOT save before admin confirms; saved=%v count=%d", preview.Saved, len(saver.saved))
	}

	// Verify every staging invocation targeted `coordinator-staging`.
	if len(runner.profilesSeen) != 120 {
		t.Fatalf("expected 120 staging runs (60 baseline + 60 candidate), got %d", len(runner.profilesSeen))
	}
	for i, p := range runner.profilesSeen {
		if p != evals.StagingProfileCoordinator {
			t.Fatalf("run[%d] targeted profile %q, want %q", i, p, evals.StagingProfileCoordinator)
		}
	}

	// Verify side-by-side comparison report accuracy!
	rep := preview.Report
	if rep.Baseline.TotalTasks != 60 || rep.Baseline.PassedTasks != 58 {
		t.Fatalf("unexpected baseline metrics: %+v", rep.Baseline)
	}
	if rep.Candidate.TotalTasks != 60 || rep.Candidate.PassedTasks != 59 {
		t.Fatalf("unexpected candidate metrics: %+v", rep.Candidate)
	}
	if len(rep.Improvements) != 2 || len(rep.Regressions) != 1 || rep.Regressions[0].TaskID != "web-003" {
		t.Fatalf("expected 2 improvements and 1 regression (web-003), got imp=%+v reg=%+v", rep.Improvements, rep.Regressions)
	}
	if rep.Recommendation != "regression_detected" {
		t.Fatalf("expected recommendation regression_detected, got %q", rep.Recommendation)
	}

	// Verify 60 baseline + 60 candidate rows persisted in SQLite `eval_run`.
	baseRows, err := ev.CountPersistedRuns(ctx, baseline.BindingVersion)
	if err != nil || baseRows != 60 {
		t.Fatalf("persisted baseline eval_run count = %d (err=%v), want 60", baseRows, err)
	}
	candRows, err := ev.CountPersistedRuns(ctx, candidate.BindingVersion)
	if err != nil || candRows != 60 {
		t.Fatalf("persisted candidate eval_run count = %d (err=%v), want 60", candRows, err)
	}

	// 4. ConfirmSaveRebind commits the binding now that admin has seen the eval report!
	saveRes, err := ev.ConfirmSaveRebind(ctx, evals.ConfirmSaveInput{
		ActorID:                "mem_admin1",
		PreviewID:              preview.PreviewID,
		Candidate:              candidate,
		AcknowledgeRegressions: true,
	})
	if err != nil {
		t.Fatalf("ConfirmSaveRebind: %v", err)
	}
	if !saveRes.Saved || len(saver.saved) != 1 || saver.saved[0].BindingVersion != candidate.BindingVersion {
		t.Fatalf("unexpected save result: %+v saved=%+v", saveRes, saver.saved)
	}
}
