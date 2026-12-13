package evals

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/oklog/ulid/v2"

	"github.com/CodeByVoid/guildhall/backend/internal/audit"
	"github.com/CodeByVoid/guildhall/backend/internal/store"
)

// StagingRunner executes a golden task against the Hermes `coordinator-staging` profile
// (or `coder` for Model B). guildd NEVER calls models directly (Dev Plan §0.2 rule 2).
type StagingRunner interface {
	RunStagingTask(ctx context.Context, profile string, binding ModelBindingRef, task GoldenTask) (TaskExecutionResult, error)
}

// BindingSaver commits an approved Model A or Model B rebinding in C8 provider registry.
type BindingSaver interface {
	SaveModelBinding(ctx context.Context, actorID string, binding ModelBindingRef) error
}

// AuditSink records eval completion and rebinding confirmation events.
type AuditSink interface {
	Record(ctx context.Context, actor, action, target string, details map[string]any) error
}

type auditAdapter struct {
	log *audit.Log
}

// NewAuditAdapter wraps *audit.Log onto AuditSink.
func NewAuditAdapter(l *audit.Log) AuditSink {
	if l == nil {
		return nil
	}
	return auditAdapter{log: l}
}

func (a auditAdapter) Record(ctx context.Context, actor, action, target string, details map[string]any) error {
	_, err := a.log.Record(ctx, actor, action, target, details)
	return err
}

// Deps bundles dependencies for Evaluator.
type Deps struct {
	OpsEvalsRoot string
	Store        *store.Store
	Runner       StagingRunner
	Saver        BindingSaver
	Audit        AuditSink
	Now          func() time.Time
}

// Evaluator runs WP-508 golden suites against `coordinator-staging`, persists `eval_run` records,
// generates side-by-side baseline vs candidate ComparisonReports, and gates Model A/B Save behind
// an explicit pre-save evaluation preview.
type Evaluator struct {
	deps Deps
	now  func() time.Time

	mu          sync.RWMutex
	schemaReady bool
	previews    map[string]*RebindPreview
}

// NewEvaluator constructs a WP-508 Evaluator.
func NewEvaluator(deps Deps) (*Evaluator, error) {
	if strings.TrimSpace(deps.OpsEvalsRoot) == "" {
		return nil, errors.New("evals: OpsEvalsRoot is required")
	}
	if deps.Runner == nil {
		return nil, errors.New("evals: StagingRunner is required")
	}
	nowFn := deps.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	return &Evaluator{
		deps:     deps,
		now:      nowFn,
		previews: make(map[string]*RebindPreview),
	}, nil
}

// EnsureSchema creates the idempotent `eval_run` SQLite table (Master Plan Part 23.8).
func (e *Evaluator) EnsureSchema(ctx context.Context) error {
	if e.deps.Store == nil {
		return nil
	}
	err := e.deps.Store.Tx(ctx, func(w *store.Writer) error {
		_, err := w.ExecContext(ctx, `
			CREATE TABLE IF NOT EXISTS eval_run (
				id TEXT PRIMARY KEY,
				suite_run_id TEXT NOT NULL,
				binding_version TEXT NOT NULL,
				type TEXT NOT NULL,
				task_id TEXT NOT NULL,
				passed INTEGER NOT NULL,
				cost_micro INTEGER NOT NULL,
				duration_ms INTEGER NOT NULL,
				failure_reason TEXT NOT NULL DEFAULT '',
				at INTEGER NOT NULL
			)`)
		if err != nil {
			return fmt.Errorf("evals: create eval_run table: %w", err)
		}
		_, err = w.ExecContext(ctx, `
			CREATE INDEX IF NOT EXISTS eval_run_binding ON eval_run(binding_version, type, at)`)
		return err
	})
	if err != nil {
		return err
	}
	e.mu.Lock()
	e.schemaReady = true
	e.mu.Unlock()
	return nil
}

// PrepareRebind runs baseline and candidate evaluations against `coordinator-staging` across
// the requested project types, persists all `eval_run` rows, and returns a side-by-side
// ComparisonReport wrapped in a RebindPreview BEFORE SaveModelBinding is called.
func (e *Evaluator) PrepareRebind(ctx context.Context, in PrepareRebindInput) (*RebindPreview, error) {
	if strings.TrimSpace(in.Baseline.BindingVersion) == "" || strings.TrimSpace(in.Candidate.BindingVersion) == "" {
		return nil, errors.New("evals: baseline and candidate binding_version are required")
	}
	ptypes := in.ProjectTypes
	if len(ptypes) == 0 {
		ptypes = append([]ProjectType(nil), CanonicalProjectTypes...)
	}

	var tasks []GoldenTask
	for _, pt := range ptypes {
		suite, err := LoadSuite(e.deps.OpsEvalsRoot, pt)
		if err != nil {
			return nil, err
		}
		tasks = append(tasks, suite...)
	}

	suiteRunID := "evr_" + ulid.Make().String()
	baseEvals, baseMetrics, err := e.runTasks(ctx, suiteRunID, in.Baseline, tasks)
	if err != nil {
		return nil, fmt.Errorf("evals: baseline run: %w", err)
	}
	candEvals, candMetrics, err := e.runTasks(ctx, suiteRunID, in.Candidate, tasks)
	if err != nil {
		return nil, fmt.Errorf("evals: candidate run: %w", err)
	}

	report := buildComparisonReport(suiteRunID, ptypes, baseMetrics, candMetrics, baseEvals, candEvals, e.now().UTC().UnixMilli())
	preview := &RebindPreview{
		PreviewID:     "evp_" + ulid.Make().String(),
		PresentedAtMs: e.now().UTC().UnixMilli(),
		Baseline:      in.Baseline,
		Candidate:     in.Candidate,
		Report:        report,
		Saved:         false,
	}

	e.mu.Lock()
	e.previews[preview.PreviewID] = preview
	e.mu.Unlock()

	if e.deps.Audit != nil {
		_ = e.deps.Audit.Record(ctx, nonEmpty(in.ActorID, "admin"), AuditActionEvalCompleted, preview.PreviewID, map[string]any{
			"suite_run_id":        suiteRunID,
			"baseline_version":    in.Baseline.BindingVersion,
			"candidate_version":   in.Candidate.BindingVersion,
			"baseline_pass_rate":  report.Baseline.PassRate,
			"candidate_pass_rate": report.Candidate.PassRate,
			"regressions":         len(report.Regressions),
			"improvements":        len(report.Improvements),
			"recommendation":      report.Recommendation,
		})
	}
	return preview, nil
}

// ConfirmSaveRebind verifies that an evaluation preview was generated and shown for the candidate
// binding before committing SaveModelBinding (Dev Plan §22.8 WP-508 Acceptance).
func (e *Evaluator) ConfirmSaveRebind(ctx context.Context, in ConfirmSaveInput) (*RebindSaveResult, error) {
	if e.deps.Saver == nil {
		return nil, errors.New("evals: BindingSaver is not configured")
	}
	if strings.TrimSpace(in.PreviewID) == "" {
		return nil, ErrPreviewRequired
	}
	e.mu.RLock()
	preview, ok := e.previews[in.PreviewID]
	e.mu.RUnlock()
	if !ok || preview == nil {
		return nil, ErrPreviewRequired
	}
	if preview.Candidate.BindingVersion != in.Candidate.BindingVersion ||
		preview.Candidate.ModelName != in.Candidate.ModelName ||
		preview.Candidate.Role != in.Candidate.Role {
		return nil, ErrPreviewMismatch
	}
	// Per Master Plan Part 23.8: the harness informs, it does not block — once shown to admin,
	// saving proceeds (and logs if regressions were acknowledged).
	if err := e.deps.Saver.SaveModelBinding(ctx, in.ActorID, in.Candidate); err != nil {
		return nil, fmt.Errorf("evals: SaveModelBinding: %w", err)
	}

	e.mu.Lock()
	preview.Saved = true
	e.mu.Unlock()

	if e.deps.Audit != nil {
		_ = e.deps.Audit.Record(ctx, nonEmpty(in.ActorID, "admin"), AuditActionRebindConfirmed, in.PreviewID, map[string]any{
			"candidate_version":       in.Candidate.BindingVersion,
			"candidate_model":         in.Candidate.ModelName,
			"role":                    in.Candidate.Role,
			"regressions_count":       len(preview.Report.Regressions),
			"acknowledge_regressions": in.AcknowledgeRegressions,
		})
	}
	return &RebindSaveResult{
		PreviewID: in.PreviewID,
		Saved:     true,
		Candidate: in.Candidate,
		Report:    preview.Report,
	}, nil
}

// CountPersistedRuns returns how many `eval_run` rows are stored in SQLite for bindingVersion.
func (e *Evaluator) CountPersistedRuns(ctx context.Context, bindingVersion string) (int, error) {
	if e.deps.Store == nil {
		return 0, errors.New("evals: store not configured")
	}
	var count int
	err := e.deps.Store.Read(ctx, func(r *store.Reader) error {
		return r.QueryRowContext(ctx, `SELECT COUNT(*) FROM eval_run WHERE binding_version = ?`, bindingVersion).Scan(&count)
	})
	return count, err
}

func (e *Evaluator) runTasks(
	ctx context.Context,
	suiteRunID string,
	binding ModelBindingRef,
	tasks []GoldenTask,
) ([]TaskEvaluation, BindingMetrics, error) {
	evalsOut := make([]TaskEvaluation, 0, len(tasks))
	var (
		passedCount   int
		totalCost     int64
		totalDuration int64
	)

	for _, task := range tasks {
		execRes, err := e.deps.Runner.RunStagingTask(ctx, StagingProfileCoordinator, binding, task)
		passed := false
		failReason := ""
		if err != nil {
			failReason = err.Error()
		} else {
			passed, failReason = EvaluateCriteria(task, execRes)
		}
		if passed {
			passedCount++
		}
		totalCost += execRes.CostMicro
		totalDuration += execRes.DurationMs

		ev := TaskEvaluation{
			RunRowID:       "evx_" + ulid.Make().String(),
			SuiteRunID:     suiteRunID,
			BindingVersion: binding.BindingVersion,
			ProjectType:    task.ProjectType,
			TaskID:         task.ID,
			Passed:         passed,
			CostMicro:      execRes.CostMicro,
			DurationMs:     execRes.DurationMs,
			FailureReason:  failReason,
			AtMs:           e.now().UTC().UnixMilli(),
		}
		evalsOut = append(evalsOut, ev)
	}

	// Persist batch in SQLite eval_run if Store + schemaReady.
	e.mu.RLock()
	persist := e.deps.Store != nil && e.schemaReady
	e.mu.RUnlock()
	if persist {
		if err := e.deps.Store.Tx(ctx, func(w *store.Writer) error {
			for _, ev := range evalsOut {
				passedInt := 0
				if ev.Passed {
					passedInt = 1
				}
				if _, err := w.ExecContext(ctx, `
					INSERT INTO eval_run (id, suite_run_id, binding_version, type, task_id, passed, cost_micro, duration_ms, failure_reason, at)
					VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
					ev.RunRowID, ev.SuiteRunID, ev.BindingVersion, string(ev.ProjectType),
					ev.TaskID, passedInt, ev.CostMicro, ev.DurationMs, ev.FailureReason, ev.AtMs); err != nil {
					return fmt.Errorf("evals: insert eval_run %s: %w", ev.RunRowID, err)
				}
			}
			return nil
		}); err != nil {
			return nil, BindingMetrics{}, err
		}
	}

	n := len(tasks)
	var passRate float64
	var avgCost, avgDur int64
	if n > 0 {
		passRate = float64(passedCount) / float64(n)
		avgCost = totalCost / int64(n)
		avgDur = totalDuration / int64(n)
	}
	metrics := BindingMetrics{
		Binding:        binding,
		TotalTasks:     n,
		PassedTasks:    passedCount,
		FailedTasks:    n - passedCount,
		PassRate:       passRate,
		TotalCostMicro: totalCost,
		AvgCostMicro:   avgCost,
		AvgDurationMs:  avgDur,
	}
	return evalsOut, metrics, nil
}

func buildComparisonReport(
	suiteRunID string,
	ptypes []ProjectType,
	baseMetrics, candMetrics BindingMetrics,
	baseEvals, candEvals []TaskEvaluation,
	generatedAtMs int64,
) ComparisonReport {
	baseByID := make(map[string]TaskEvaluation, len(baseEvals))
	for _, b := range baseEvals {
		baseByID[b.TaskID] = b
	}

	diffs := make([]TaskDiff, 0, len(candEvals))
	var regressions, improvements []TaskDiff
	for _, c := range candEvals {
		b := baseByID[c.TaskID]
		status := "unchanged_pass"
		switch {
		case b.Passed && !c.Passed:
			status = "regression"
		case !b.Passed && c.Passed:
			status = "improvement"
		case !b.Passed && !c.Passed:
			status = "unchanged_fail"
		}
		d := TaskDiff{
			TaskID:            c.TaskID,
			ProjectType:       c.ProjectType,
			BaselinePassed:    b.Passed,
			CandidatePassed:   c.Passed,
			BaselineCost:      b.CostMicro,
			CandidateCost:     c.CostMicro,
			BaselineDuration:  b.DurationMs,
			CandidateDuration: c.DurationMs,
			CandidateFailure:  c.FailureReason,
			Status:            status,
		}
		diffs = append(diffs, d)
		switch status {
		case "regression":
			regressions = append(regressions, d)
		case "improvement":
			improvements = append(improvements, d)
		}
	}

	rec := "approve"
	if len(regressions) > 0 {
		rec = "regression_detected"
	} else if candMetrics.AvgCostMicro > baseMetrics.AvgCostMicro*2 && baseMetrics.AvgCostMicro > 0 {
		rec = "caution"
	}

	return ComparisonReport{
		SuiteRunID:     suiteRunID,
		StagingProfile: StagingProfileCoordinator,
		ProjectTypes:   append([]ProjectType(nil), ptypes...),
		Baseline:       baseMetrics,
		Candidate:      candMetrics,
		PassRateDelta:  candMetrics.PassRate - baseMetrics.PassRate,
		AvgCostDelta:   candMetrics.AvgCostMicro - baseMetrics.AvgCostMicro,
		AvgDurDeltaMs:  candMetrics.AvgDurationMs - baseMetrics.AvgDurationMs,
		Regressions:    regressions,
		Improvements:   improvements,
		TaskDiffs:      diffs,
		Recommendation: rec,
		GeneratedAtMs:  generatedAtMs,
	}
}

func nonEmpty(s, fallback string) string {
	if strings.TrimSpace(s) != "" {
		return s
	}
	return fallback
}
