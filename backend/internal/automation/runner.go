package automation

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/CodeByVoid/guildhall/backend/internal/alerts"
	"github.com/CodeByVoid/guildhall/backend/internal/buildq"
	"github.com/CodeByVoid/guildhall/backend/internal/ledger"
	"github.com/CodeByVoid/guildhall/backend/internal/policy"
	"github.com/CodeByVoid/guildhall/backend/internal/store"
)

// ManualTriggerInput starts a manual execution of an active automation.
type ManualTriggerInput struct {
	ActorID      string
	AutomationID string
	Variables    map[string]string
	PayloadText  string
	SourceRef    string
}

type runOptions struct {
	InitiatorID string
	TriggerKind string
	Test        bool
	Variables   map[string]string
	PayloadText string
	SourceRef   string
}

// TriggerManual runs a published (active) automation manually after checking authorization,
// P13 kill switch, owner eligibility, and nullable budgets.
func (s *Service) TriggerManual(ctx context.Context, in ManualTriggerInput) (AutomationRun, error) {
	actor, err := s.requireActiveActor(ctx, in.ActorID)
	if err != nil {
		return AutomationRun{}, err
	}
	autID := strings.TrimSpace(in.AutomationID)
	if autID == "" {
		return AutomationRun{}, newError(ErrInvalidArgument, "automation_id is required", nil)
	}
	aut, err := s.loadAutomation(ctx, autID)
	if err != nil {
		return AutomationRun{}, err
	}
	if err := s.authorizeOperateOrManage(ctx, actor, aut.ProjectID); err != nil {
		return AutomationRun{}, err
	}
	if aut.State != StateActive {
		return AutomationRun{}, newError(ErrInvalidTransition, fmt.Sprintf("automation %q is in state %q (must be active to trigger)", aut.ID, aut.State), nil)
	}
	if paused, scope, reason := s.isKillSwitchPaused(ctx, aut.ProjectID, aut.OwnerID, aut.ID); paused {
		return AutomationRun{}, newError(ErrKillSwitch, fmt.Sprintf("kill switch active for %s (%s)", scope, reason), nil)
	}
	if err := s.verifyOwnerEligible(ctx, aut.OwnerID, aut.ProjectID); err != nil {
		return AutomationRun{}, err
	}

	return s.executeRun(ctx, aut, runOptions{
		InitiatorID: aut.OwnerID,
		TriggerKind: TriggerManual,
		Test:        false,
		Variables:   in.Variables,
		PayloadText: in.PayloadText,
		SourceRef:   in.SourceRef,
	})
}

// DispatchEvent fans out an incoming webhook, Feishu event, or Git/PR event to all matching
// active automations in the event's project, respecting P13 kill switch, owner eligibility,
// and nullable budgets.
func (s *Service) DispatchEvent(ctx context.Context, ev TriggerEvent) ([]AutomationRun, error) {
	ev.Kind = strings.ToLower(strings.TrimSpace(ev.Kind))
	ev.EventType = strings.TrimSpace(ev.EventType)
	ev.ProjectID = strings.TrimSpace(ev.ProjectID)
	if ev.Kind == "" || ev.EventType == "" {
		return nil, newError(ErrInvalidArgument, "event kind and event_type are required", nil)
	}

	// Fast-path hub/project kill-switch check before querying automations.
	if paused, scope, reason := s.isKillSwitchPaused(ctx, ev.ProjectID, "", ""); paused {
		return nil, newError(ErrKillSwitch, fmt.Sprintf("kill switch active for %s (%s)", scope, reason), nil)
	}

	active, err := s.listActiveAutomations(ctx, ev.ProjectID)
	if err != nil {
		return nil, err
	}

	vars := make(map[string]string, len(ev.Attributes)+4)
	for k, v := range ev.Attributes {
		vars[k] = v
	}
	if ev.EventType != "" {
		vars["event_type"] = ev.EventType
	}
	if ev.RepositoryID != "" {
		vars["repository_id"] = ev.RepositoryID
	}
	if ev.Branch != "" {
		vars["branch"] = ev.Branch
	}
	if ev.SourceRef != "" {
		vars["source_ref"] = ev.SourceRef
	}
	if ev.PayloadText != "" {
		vars["payload_text"] = ev.PayloadText
	}

	var runs []AutomationRun
	for _, aut := range active {
		matched := false
		for _, tr := range aut.Definition.Triggers {
			if matchesEvent(tr, ev) {
				matched = true
				break
			}
		}
		if !matched {
			continue
		}
		if paused, _, _ := s.isKillSwitchPaused(ctx, aut.ProjectID, aut.OwnerID, aut.ID); paused {
			continue
		}
		if err := s.verifyOwnerEligible(ctx, aut.OwnerID, aut.ProjectID); err != nil {
			continue
		}
		run, rerr := s.executeRun(ctx, aut, runOptions{
			InitiatorID: aut.OwnerID,
			TriggerKind: ev.Kind,
			Test:        false,
			Variables:   vars,
			PayloadText: ev.PayloadText,
			SourceRef:   ev.SourceRef,
		})
		if rerr != nil {
			if errors.Is(rerr, ErrKillSwitch) {
				return runs, rerr
			}
			// Keep dispatching other matching automations if one hits budget or fails.
			runs = append(runs, run)
			continue
		}
		runs = append(runs, run)
	}
	return runs, nil
}

// TickSchedules evaluates all active scheduled automations whose `next_run_at <= now`, executes
// each due automation (respecting P13 kill switch, owner eligibility, and budgets), and advances
// `next_run_at` to the following schedule slot.
func (s *Service) TickSchedules(ctx context.Context) ([]AutomationRun, error) {
	now := s.now().UTC()
	nowMs := now.UnixMilli()

	active, err := s.listActiveAutomations(ctx, "")
	if err != nil {
		return nil, err
	}

	var runs []AutomationRun
	for _, aut := range active {
		if aut.NextRunAt == nil || *aut.NextRunAt > nowMs {
			continue
		}
		if paused, _, _ := s.isKillSwitchPaused(ctx, aut.ProjectID, aut.OwnerID, aut.ID); paused {
			continue
		}
		if err := s.verifyOwnerEligible(ctx, aut.OwnerID, aut.ProjectID); err != nil {
			continue
		}
		run, rerr := s.executeRun(ctx, aut, runOptions{
			InitiatorID: aut.OwnerID,
			TriggerKind: TriggerSchedule,
			Test:        false,
		})
		// Advance next_run_at regardless of run outcome so a failing automation does not spin.
		if nextRunAt, nerr := NextRunAfter(aut.Definition, now, s.loc); nerr == nil {
			_ = s.updateRunTimestamps(ctx, aut.ID, nowMs, nextRunAt)
		}
		if rerr != nil && run.ID == "" {
			continue
		}
		runs = append(runs, run)
	}
	return runs, nil
}

func (s *Service) listActiveAutomations(ctx context.Context, projectID string) ([]*Automation, error) {
	var out []*Automation
	err := s.store.Read(ctx, func(r *store.Reader) error {
		q := `
			SELECT a.id, COALESCE(a.project_id, ''), COALESCE(a.owner_id, ''),
			       COALESCE(m.name, ''), COALESCE(a.version, 1),
			       COALESCE(a.autonomy, 'L0'), COALESCE(a.definition, ''), COALESCE(a.state, '')
			FROM automation a
			LEFT JOIN member m ON m.id = a.owner_id
			WHERE LOWER(COALESCE(a.state, '')) = 'active'`
		var args []any
		if projectID != "" {
			q += ` AND a.project_id = ?`
			args = append(args, projectID)
		}
		q += ` ORDER BY a.id ASC`
		rows, qerr := r.QueryContext(ctx, q, args...)
		if qerr != nil {
			return fmt.Errorf("automation: list active: %w", qerr)
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			aut, serr := scanAutomationRow(rows)
			if serr != nil {
				return serr
			}
			out = append(out, aut)
		}
		return rows.Err()
	})
	return out, err
}

func (s *Service) executeRun(ctx context.Context, aut *Automation, opts runOptions) (AutomationRun, error) {
	// Pre-flight P13 kill switch check.
	if paused, scope, reason := s.isKillSwitchPaused(ctx, aut.ProjectID, aut.OwnerID, aut.ID); paused {
		return AutomationRun{}, newError(ErrKillSwitch, fmt.Sprintf("kill switch active for %s (%s)", scope, reason), nil)
	}

	// Pre-flight V6 nullable budget evaluation (R50 / Q6):
	// nil budget cap ALWAYS allows with ZERO warnings and ZERO stops!
	budgetWarnings, err := s.checkAutomationBudget(ctx, aut)
	if err != nil {
		return AutomationRun{}, err
	}

	runCtx, cancel := context.WithCancel(ctx)
	runID := s.newPrefixedULID("run_")
	startedAt := s.now().UTC().UnixMilli()

	handle := &activeRunHandle{
		runID:        runID,
		automationID: aut.ID,
		projectID:    aut.ProjectID,
		ownerID:      aut.OwnerID,
		cancel:       cancel,
	}
	s.runsMu.Lock()
	s.activeRuns[runID] = handle
	s.runsMu.Unlock()
	defer func() {
		cancel()
		s.runsMu.Lock()
		delete(s.activeRuns, runID)
		s.runsMu.Unlock()
	}()

	initID := strings.TrimSpace(opts.InitiatorID)
	if initID == "" {
		initID = aut.OwnerID
	}

	run := AutomationRun{
		ID:             runID,
		AutomationID:   aut.ID,
		ProjectID:      aut.ProjectID,
		Version:        aut.Version,
		InitiatorID:    initID,
		TriggerKind:    opts.TriggerKind,
		State:          RunStateRunning,
		StartedAt:      startedAt,
		Test:           opts.Test,
		Summary:        "running",
		RunID:          runID,
		BudgetWarnings: budgetWarnings,
	}

	// Persist initial running row in SQLite `run` table.
	if err := s.persistRunRow(ctx, run); err != nil {
		return AutomationRun{}, fmt.Errorf("automation: persist initial run: %w", err)
	}

	// Build template variable map without EVER adding sender/owner identity (Dev Plan §0.2 item 5).
	vars := make(map[string]string, len(aut.Definition.Variables)+len(opts.Variables)+4)
	for k, v := range aut.Definition.Variables {
		vars[k] = v
	}
	for k, v := range opts.Variables {
		vars[k] = v
	}
	vars["project_id"] = aut.ProjectID
	vars["automation_id"] = aut.ID
	vars["automation_name"] = aut.Name
	if opts.SourceRef != "" {
		vars["source_ref"] = opts.SourceRef
	}

	var (
		finalState   = RunStateCompleted
		finalSummary = fmt.Sprintf("completed %d step(s)", len(aut.Definition.Steps))
		retErr       error
	)

	for _, step := range aut.Definition.Steps {
		// Re-check P13 kill switch & context cancellation BEFORE every step!
		if runCtx.Err() != nil {
			finalState = RunStatePaused
			finalSummary = "paused: run cancelled"
			if paused, scope, _ := s.isKillSwitchPaused(ctx, aut.ProjectID, aut.OwnerID, aut.ID); paused {
				finalSummary = "paused by kill switch (" + scope + ")"
				retErr = newError(ErrKillSwitch, finalSummary, runCtx.Err())
			} else {
				retErr = runCtx.Err()
			}
			break
		}
		if paused, scope, reason := s.isKillSwitchPaused(ctx, aut.ProjectID, aut.OwnerID, aut.ID); paused {
			finalState = RunStatePaused
			finalSummary = fmt.Sprintf("paused by kill switch (%s: %s)", scope, reason)
			retErr = newError(ErrKillSwitch, finalSummary, nil)
			break
		}

		// Re-check V6 budget before each step (still zero warnings/stops when cap is nil!).
		stepWarnings, berr := s.checkAutomationBudget(ctx, aut)
		if berr != nil {
			finalState = RunStateStopped
			finalSummary = "budget_cap"
			retErr = berr
			break
		}
		if len(stepWarnings) > 0 {
			run.BudgetWarnings = appendUniqueStrings(run.BudgetWarnings, stepWarnings...)
		}

		sr, serr := s.executeStep(runCtx, aut, runID, step, vars, opts)
		run.Steps = append(run.Steps, sr)
		run.TotalTokensIn += sr.TokensIn
		run.TotalTokensOut += sr.TokensOut
		run.TotalCostMicro += sr.CostMicro
		if sr.Output != "" {
			vars["step."+step.ID+".output"] = sr.Output
		}
		if sr.BuildJobID != "" {
			vars["step."+step.ID+".build_job_id"] = sr.BuildJobID
		}

		if serr != nil {
			if errors.Is(serr, ErrKillSwitch) || errors.Is(serr, context.Canceled) {
				finalState = RunStatePaused
				finalSummary = "paused by kill switch"
				if !errors.Is(serr, ErrKillSwitch) {
					if paused, scope, _ := s.isKillSwitchPaused(ctx, aut.ProjectID, aut.OwnerID, aut.ID); paused {
						serr = newError(ErrKillSwitch, "paused by kill switch ("+scope+")", serr)
					}
				}
				retErr = serr
				break
			}
			if errors.Is(serr, ErrBudgetCap) {
				finalState = RunStateStopped
				finalSummary = "budget_cap"
				retErr = serr
				break
			}
			finalState = RunStateFailed
			finalSummary = fmt.Sprintf("step %s failed: %v", step.ID, serr)
			retErr = serr
			break
		}

		if sr.State == RunStateAwaitingApproval {
			finalState = RunStateAwaitingApproval
			finalSummary = fmt.Sprintf("step %s awaiting approval (%s)", step.ID, sr.ApprovalRefID)
			break
		}
	}

	endedAt := s.now().UTC().UnixMilli()
	run.State = finalState
	run.EndedAt = &endedAt
	run.Summary = finalSummary

	// Persist terminal state on `run` table (use background ctx if runCtx was cancelled by kill switch).
	persistCtx := context.Background()
	if ctx.Err() == nil {
		persistCtx = ctx
	}
	if perr := s.updateRunRow(persistCtx, run); perr != nil {
		s.logger.Warn("automation: persist terminal run failed", "run_id", runID, "error", perr)
	}
	if !opts.Test {
		var nextRunAt *int64
		if aut.State == StateActive {
			if n, nerr := NextRunAfter(aut.Definition, s.now().UTC(), s.loc); nerr == nil {
				nextRunAt = n
			}
		}
		_ = s.updateRunTimestamps(persistCtx, aut.ID, endedAt, nextRunAt)
	}
	if s.audit != nil {
		_ = s.audit.Record(persistCtx, AuditEvent{
			Actor:  initID,
			Action: "automation.run_finished",
			Target: aut.ID,
			Details: map[string]any{
				"run_id":       run.ID,
				"project_id":   aut.ProjectID,
				"version":      aut.Version,
				"state":        run.State,
				"test":         run.Test,
				"trigger_kind": run.TriggerKind,
				"tokens_in":    run.TotalTokensIn,
				"tokens_out":   run.TotalTokensOut,
				"cost_micro":   run.TotalCostMicro,
			},
		})
	}
	return run, retErr
}

func (s *Service) executeStep(
	ctx context.Context,
	aut *Automation,
	runID string,
	step StepSpec,
	vars map[string]string,
	opts runOptions,
) (StepResult, error) {
	sr := StepResult{
		StepID:   step.ID,
		StepName: step.Name,
		Kind:     step.Kind,
	}

	switch step.Kind {
	case StepKindHermes:
		if s.deps.Hermes == nil {
			sr.State = RunStateFailed
			sr.Error = ErrBackendDown.Message
			return sr, newError(ErrBackendDown, "Hermes runner is not configured", nil)
		}
		renderedPrompt := renderTemplate(step.Prompt, vars)
		// Red-line check on rendered prompt text before invoking Hermes!
		if s.deps.Policy != nil {
			if rl := s.deps.Policy.ClassifyRedLine(renderedPrompt); rl.Matched {
				sr.State = RunStateFailed
				sr.Error = fmt.Sprintf("red_line:%s", rl.HighestCategory)
				return sr, newError(ErrRedLine, fmt.Sprintf("step %q rendered prompt matched red line (%s)", step.ID, rl.HighestCategory), nil)
			}
		}
		dc := policy.DataClass(step.DataClass)
		if dc == "" {
			dc = policy.DataClassInternal
		}
		// Never include sender/owner identity in Prompt or SystemContext (Dev Plan §0.2 item 5).
		sysCtx := fmt.Sprintf("automation_id=%s step_id=%s autonomy=%s test=%t", aut.ID, step.ID, aut.Autonomy, opts.Test)
		res, err := s.deps.Hermes.RunStep(ctx, HermesRunRequest{
			RunID:         runID,
			AutomationID:  aut.ID,
			StepID:        step.ID,
			ProjectID:     aut.ProjectID,
			Profile:       step.Profile,
			Prompt:        renderedPrompt,
			SystemContext: sysCtx,
			Skills:        append([]string(nil), step.Skills...),
			DataClass:     dc,
			Test:          opts.Test,
		})
		sr.TokensIn = res.TokensIn
		sr.TokensOut = res.TokensOut
		sr.CostMicro = res.CostMicro
		if res.TokensIn > 0 || res.TokensOut > 0 || res.CostMicro > 0 {
			_ = s.recordStepUsage(context.Background(), runID, aut.ProjectID, res)
		}
		if err != nil {
			sr.State = RunStateFailed
			sr.Error = err.Error()
			return sr, err
		}
		sr.Output = res.Output
		sr.State = RunStateCompleted
		return sr, nil

	case StepKindBuild:
		// Build steps MUST submit strictly through buildq (Dev Plan §0.2, WP-302).
		if s.deps.BuildQueue == nil {
			sr.State = RunStateFailed
			sr.Error = "build queue is not configured"
			return sr, newError(ErrBackendDown, "build queue is not configured", nil)
		}
		if s.deps.KillSwitch != nil && s.deps.KillSwitch.IsBuildIntakePaused(ctx, aut.ProjectID) {
			sr.State = RunStatePaused
			sr.Error = ReasonKillSwitch
			return sr, newError(ErrKillSwitch, "kill switch paused build intake", nil)
		}
		renderedCmd := renderTemplate(step.Cmd, vars)
		if s.deps.Policy != nil {
			if rl := s.deps.Policy.ClassifyRedLine(renderedCmd); rl.Matched {
				sr.State = RunStateFailed
				sr.Error = fmt.Sprintf("red_line:%s", rl.HighestCategory)
				return sr, newError(ErrRedLine, fmt.Sprintf("build step %q command matched red line (%s)", step.ID, rl.HighestCategory), nil)
			}
		}
		// Under L0 (draft only), build steps only produce a dry-run plan in non-test or test mode unless explicitly allowed?
		// Wait: build test/compile steps are read-only verification in the build queue, so submitting
		// non-signing compile/test jobs to buildq works across L0-L2 while signing/release/upload are blocked at L0!
		bKind := buildq.NormalizeKind(buildq.Kind(step.BuildKind))
		if !bKind.Valid() {
			bKind = buildq.KindTest
		}
		if aut.Autonomy == policy.AutonomyL0 && bKind.RequiresSignOff() {
			sr.State = "draft_only"
			sr.Output = fmt.Sprintf("draft_only: L0 automation cannot submit %s build job", bKind)
			return sr, nil
		}
		prio := buildq.Priority(step.Priority)
		if !prio.Valid() {
			prio = buildq.PriorityBackground
		}
		if opts.Test {
			prio = buildq.PriorityBackground
		}
		job, err := s.deps.BuildQueue.Submit(ctx, buildq.SubmitSpec{
			IdempotencyKey: fmt.Sprintf("aut_%s_%s", runID, step.ID),
			Kind:           bKind,
			ProjectID:      aut.ProjectID,
			TurnID:         runID,
			InitiatorID:    aut.OwnerID,
			RepositoryID:   step.RepositoryID,
			Branch:         renderTemplate(step.Branch, vars),
			Cmd:            renderedCmd,
			CwdRel:         step.CwdRel,
			Toolchain:      step.Toolchain,
			Priority:       prio,
			TimeoutS:       step.TimeoutS,
			Title:          fmt.Sprintf("Automation %s · %s", aut.Name, step.Name),
			NoCoalesce:     opts.Test,
		})
		if err != nil {
			sr.State = RunStateFailed
			sr.Error = err.Error()
			return sr, err
		}
		sr.BuildJobID = job.ID
		sr.Output = fmt.Sprintf("build_job=%s state=%s route=%s", job.ID, job.State, job.Route)

		if s.cfg.WaitForBuildSteps && !job.State.IsTerminal() {
			finalJob, werr := s.waitForBuildJob(ctx, job.ID)
			if werr != nil {
				sr.State = RunStateFailed
				sr.Error = werr.Error()
				return sr, werr
			}
			sr.Output = fmt.Sprintf("build_job=%s state=%s route=%s", finalJob.ID, finalJob.State, finalJob.Route)
			if finalJob.State != buildq.StateSucceeded {
				sr.State = RunStateFailed
				sr.Error = fmt.Sprintf("build job %s ended in state %s", finalJob.ID, finalJob.State)
				return sr, fmt.Errorf("automation: %s", sr.Error)
			}
		}
		sr.State = RunStateCompleted
		return sr, nil

	case StepKindMeetingNotes:
		// P8 meeting notes proposals ALWAYS require a person to review/confirm before applying!
		notesText := opts.PayloadText
		if notesText == "" {
			notesText = renderTemplate(step.Prompt, vars)
		}
		batch, err := s.IngestMeetingNotes(ctx, IngestMeetingNotesInput{
			ProjectID:   aut.ProjectID,
			Title:       fmt.Sprintf("%s (%s)", aut.Name, step.Name),
			SourceRef:   opts.SourceRef,
			NotesText:   notesText,
			TriggeredBy: aut.OwnerID,
		})
		if err != nil {
			sr.State = RunStateFailed
			sr.Error = err.Error()
			return sr, err
		}
		sr.ProposalBatch = batch.ID
		sr.Output = fmt.Sprintf("created %d pending meeting-notes proposal(s) in batch %s (human confirmation required)", len(batch.Proposals), batch.ID)
		sr.State = RunStateCompleted
		return sr, nil

	case StepKindSideEffect:
		// Governance strictly by autonomy level L0 / L1 / L2 / L3:
		// - Test mode: dry-run only, never performs external mutation.
		// - L0: draft only (never executes side effects).
		// - L1: approval-gated side effects (creates pending approval_ref; pauses run until approved).
		// - L2: auto-execute within policy & red lines.
		// - L3: red line required.
		renderedPayload := make(map[string]any, len(step.EffectPayload))
		for k, v := range step.EffectPayload {
			if str, ok := v.(string); ok {
				renderedPayload[k] = renderTemplate(str, vars)
			} else {
				renderedPayload[k] = v
			}
		}
		if s.deps.Policy != nil {
			if raw, merr := json.Marshal(renderedPayload); merr == nil {
				if rl := s.deps.Policy.ClassifyRedLine(string(raw)); rl.Matched {
					sr.State = RunStateFailed
					sr.Error = fmt.Sprintf("red_line:%s", rl.HighestCategory)
					return sr, newError(ErrRedLine, fmt.Sprintf("side effect step %q matched red line (%s)", step.ID, rl.HighestCategory), nil)
				}
			}
		}
		if opts.Test {
			sr.State = "draft_only"
			sr.Output = fmt.Sprintf("test dry-run: %s -> %s", step.EffectKind, step.EffectTarget)
			return sr, nil
		}
		switch aut.Autonomy {
		case policy.AutonomyL0:
			sr.State = "draft_only"
			sr.Output = fmt.Sprintf("draft_only (L0): proposed %s -> %s", step.EffectKind, step.EffectTarget)
			return sr, nil
		case policy.AutonomyL1:
			aprID := s.newPrefixedULID("apr_")
			deadline := s.now().UTC().Add(72 * time.Hour).UnixMilli()
			if err := s.store.Tx(ctx, func(w *store.Writer) error {
				_, execErr := w.ExecContext(ctx, `
					INSERT INTO approval_ref (id, feishu_instance, category, origin_id, state, deadline)
					VALUES (?, '', ?, ?, 'pending', ?)`,
					aprID, "automation_l1_side_effect:"+step.EffectKind, runID, deadline,
				)
				return execErr
			}); err != nil {
				sr.State = RunStateFailed
				sr.Error = err.Error()
				return sr, err
			}
			sr.ApprovalRefID = aprID
			sr.State = RunStateAwaitingApproval
			sr.Output = fmt.Sprintf("awaiting approval (%s) for L1 side effect %s -> %s", aprID, step.EffectKind, step.EffectTarget)
			return sr, nil
		case policy.AutonomyL2:
			if s.deps.SideEffects == nil {
				sr.State = RunStateCompleted
				sr.Output = fmt.Sprintf("recorded L2 side effect %s -> %s", step.EffectKind, step.EffectTarget)
				return sr, nil
			}
			res, err := s.deps.SideEffects.ExecuteSideEffect(ctx, SideEffectRequest{
				AutomationID:   aut.ID,
				RunID:          runID,
				StepID:         step.ID,
				ProjectID:      aut.ProjectID,
				OwnerID:        aut.OwnerID,
				IdempotencyKey: fmt.Sprintf("aut_sfx_%s_%s", runID, step.ID),
				Kind:           step.EffectKind,
				Target:         renderTemplate(step.EffectTarget, vars),
				Payload:        renderedPayload,
			})
			if err != nil {
				sr.State = RunStateFailed
				sr.Error = err.Error()
				return sr, err
			}
			sr.State = RunStateCompleted
			sr.Output = res.Summary
			if sr.Output == "" {
				sr.Output = res.ExternalRef
			}
			return sr, nil
		default:
			sr.State = RunStateFailed
			sr.Error = ReasonRedLine
			return sr, newError(ErrRedLine, "L3 side effect requires Chairman Feishu approval", nil)
		}
	default:
		sr.State = RunStateFailed
		sr.Error = fmt.Sprintf("unsupported step kind %q", step.Kind)
		return sr, newError(ErrInvalidArgument, sr.Error, nil)
	}
}

func (s *Service) waitForBuildJob(ctx context.Context, jobID string) (*buildq.Job, error) {
	deadline := time.NewTimer(s.cfg.BuildStepWaitTimeout)
	defer deadline.Stop()
	ticker := time.NewTicker(25 * time.Millisecond)
	defer ticker.Stop()

	for {
		job, err := s.deps.BuildQueue.GetJob(ctx, jobID)
		if err != nil {
			return nil, err
		}
		if job.State.IsTerminal() {
			return job, nil
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-deadline.C:
			return nil, fmt.Errorf("automation: timed out waiting for build job %s", jobID)
		case <-ticker.C:
		}
	}
}

// checkAutomationBudget enforces V6 Unlimited-by-default budgets (R50, Q6).
// When automation.BudgetCapMicro is nil (and no project/member cap is set), this ALWAYS succeeds
// with ZERO warnings and ZERO alerts regardless of cumulative spend!
func (s *Service) checkAutomationBudget(ctx context.Context, aut *Automation) ([]string, error) {
	var warnings []string

	// 1. Check automation's own nullable budget_cap_micro (R50).
	if aut.BudgetCapMicro != nil {
		spent, err := s.readAutomationSpentMicro(ctx, aut.ID)
		if err != nil {
			return nil, err
		}
		capVal := *aut.BudgetCapMicro
		dec := policy.EvaluateBudget(&policy.BudgetState{
			ExtraScopes: []policy.BudgetScope{{
				ScopeKind:  "automation",
				ScopeID:    aut.ID,
				CapMicro:   &capVal,
				SpentMicro: spent,
			}},
		})
		if !dec.Allowed {
			// Raise operational budget alert ONLY when an explicit cap is set (R50, WP-182).
			_ = s.alerts.Raise(ctx, AlertInput{
				Kind:       alerts.KindBudgetThreshold,
				Severity:   alerts.SeverityWarning,
				Source:     "automation",
				SubjectRef: aut.ID,
				TitleKey:   "alert.kind.budget_threshold",
				DedupeKey:  "budget_threshold:automation:" + aut.ID + ":100",
				Detail: map[string]any{
					"scope_kind":  "automation",
					"scope_id":    aut.ID,
					"project_id":  aut.ProjectID,
					"cap_micro":   capVal,
					"spent_micro": spent,
					"level":       100,
				},
			})
			return nil, newError(ErrBudgetCap, dec.Message, nil)
		}
		for _, w := range dec.Warnings {
			warnings = append(warnings, fmt.Sprintf("automation budget %d%% used (%d/%d micro)", w.Percent, w.SpentMicro, w.CapMicro))
			_ = s.alerts.Raise(ctx, AlertInput{
				Kind:       alerts.KindBudgetThreshold,
				Severity:   alerts.SeverityInfo,
				Source:     "automation",
				SubjectRef: aut.ID,
				TitleKey:   "alert.kind.budget_threshold",
				DedupeKey:  fmt.Sprintf("budget_threshold:automation:%s:%d", aut.ID, policy.BudgetWarnThresholdPercent),
				Detail: map[string]any{
					"scope_kind":  "automation",
					"scope_id":    aut.ID,
					"project_id":  aut.ProjectID,
					"cap_micro":   w.CapMicro,
					"spent_micro": w.SpentMicro,
					"level":       policy.BudgetWarnThresholdPercent,
				},
			})
		}
	}

	// 2. Check optional project/member caps via ledger BudgetEvaluator (also Unlimited by default).
	if s.deps.Budgets != nil {
		dec, err := s.deps.Budgets.EvaluateBudgets(ctx, ledger.EvaluateBudgetInput{
			ProjectID: aut.ProjectID,
			MemberID:  aut.OwnerID,
			Period:    "month",
		})
		if err != nil {
			return nil, fmt.Errorf("automation: evaluate budgets: %w", err)
		}
		if !dec.Allowed {
			return nil, newError(ErrBudgetCap, dec.Message, nil)
		}
		if !dec.Unlimited {
			for _, w := range dec.Warnings {
				warnings = append(warnings, fmt.Sprintf("%s budget %d%% used", w.ScopeKind, w.Percent))
			}
		}
	}

	return warnings, nil
}

func (s *Service) readAutomationSpentMicro(ctx context.Context, automationID string) (int64, error) {
	var spent int64
	err := s.store.Read(ctx, func(r *store.Reader) error {
		return r.QueryRowContext(ctx, `
			SELECT COALESCE(SUM(COALESCE(u.cost_micro, 0)), 0)
			FROM usage u
			INNER JOIN run rn ON rn.id = u.run_id
			WHERE rn.kind = 'automation' AND rn.ref_id = ?`, automationID).Scan(&spent)
	})
	if err != nil {
		return 0, fmt.Errorf("automation: read spent_micro for %s: %w", automationID, err)
	}
	return spent, nil
}

func (s *Service) recordStepUsage(ctx context.Context, runID, projectID string, res HermesRunResult) error {
	orgID := s.lookupProjectOrgID(ctx, projectID)
	if s.deps.Usage != nil {
		_, err := s.deps.Usage.RecordUsage(ctx, ledger.UsageInput{
			RunID:             runID,
			OrgID:             orgID,
			ProviderAccountID: res.ProviderAccountID,
			Model:             res.Model,
			TokensIn:          res.TokensIn,
			TokensOut:         res.TokensOut,
			CostMicro:         res.CostMicro,
			At:                s.now(),
		})
		return err
	}
	id := s.newPrefixedULID("usg_")
	atMs := s.now().UTC().UnixMilli()
	return s.store.Tx(ctx, func(w *store.Writer) error {
		_, err := w.ExecContext(ctx, `
			INSERT INTO usage (id, turn_id, run_id, org_id, provider_account_id, model, tokens_in, tokens_out, cost_micro, at)
			VALUES (?, NULL, ?, ?, ?, ?, ?, ?, ?, ?)`,
			id, runID, nullIfEmpty(orgID), nullIfEmpty(res.ProviderAccountID),
			nullIfEmpty(res.Model), res.TokensIn, res.TokensOut, res.CostMicro, atMs,
		)
		return err
	})
}

func (s *Service) lookupProjectOrgID(ctx context.Context, projectID string) string {
	if projectID == "" {
		return ""
	}
	var orgID string
	_ = s.store.Read(ctx, func(r *store.Reader) error {
		var s sql.NullString
		if err := r.QueryRowContext(ctx, `SELECT org_id FROM project WHERE id = ?`, projectID).Scan(&s); err == nil && s.Valid {
			orgID = s.String
		}
		return nil
	})
	return orgID
}

func (s *Service) persistRunRow(ctx context.Context, run AutomationRun) error {
	summary := encodeRunSummary(runSummaryEnvelope{
		ProjectID:      run.ProjectID,
		Version:        run.Version,
		Test:           run.Test,
		TriggerKind:    run.TriggerKind,
		Summary:        run.Summary,
		Steps:          run.Steps,
		BudgetWarnings: run.BudgetWarnings,
		TotalTokensIn:  run.TotalTokensIn,
		TotalTokensOut: run.TotalTokensOut,
		TotalCostMicro: run.TotalCostMicro,
	})
	return s.store.Tx(ctx, func(w *store.Writer) error {
		_, err := w.ExecContext(ctx, `
			INSERT INTO run (id, kind, ref_id, initiator_id, state, started_at, ended_at, summary)
			VALUES (?, 'automation', ?, ?, ?, ?, ?, ?)`,
			run.ID, run.AutomationID, run.InitiatorID, run.State, run.StartedAt, nullableInt64(run.EndedAt), summary,
		)
		return err
	})
}

func (s *Service) updateRunRow(ctx context.Context, run AutomationRun) error {
	summary := encodeRunSummary(runSummaryEnvelope{
		ProjectID:      run.ProjectID,
		Version:        run.Version,
		Test:           run.Test,
		TriggerKind:    run.TriggerKind,
		Summary:        run.Summary,
		Steps:          run.Steps,
		BudgetWarnings: run.BudgetWarnings,
		TotalTokensIn:  run.TotalTokensIn,
		TotalTokensOut: run.TotalTokensOut,
		TotalCostMicro: run.TotalCostMicro,
	})
	return s.store.Tx(ctx, func(w *store.Writer) error {
		_, err := w.ExecContext(ctx, `
			UPDATE run SET state = ?, ended_at = ?, summary = ? WHERE id = ?`,
			run.State, nullableInt64(run.EndedAt), summary, run.ID,
		)
		return err
	})
}

func (s *Service) updateRunTimestamps(ctx context.Context, automationID string, lastRunAt int64, nextRunAt *int64) error {
	return s.store.Tx(ctx, func(w *store.Writer) error {
		var rawDef string
		if err := w.QueryRowContext(ctx, `SELECT COALESCE(definition, '') FROM automation WHERE id = ?`, automationID).Scan(&rawDef); err != nil {
			return err
		}
		env := decodeDefinitionEnvelope(rawDef)
		env.LastRunAt = &lastRunAt
		if nextRunAt != nil {
			env.NextRunAt = cloneInt64Ptr(nextRunAt)
		}
		env.UpdatedAt = lastRunAt
		enc, err := encodeDefinitionEnvelope(env)
		if err != nil {
			return err
		}
		_, err = w.ExecContext(ctx, `UPDATE automation SET definition = ? WHERE id = ?`, enc, automationID)
		return err
	})
}

func renderTemplate(tmpl string, vars map[string]string) string {
	out := tmpl
	for k, v := range vars {
		out = strings.ReplaceAll(out, "{{"+k+"}}", v)
	}
	return out
}

func appendUniqueStrings(dst []string, items ...string) []string {
	seen := make(map[string]struct{}, len(dst))
	for _, s := range dst {
		seen[s] = struct{}{}
	}
	for _, it := range items {
		if _, ok := seen[it]; !ok {
			seen[it] = struct{}{}
			dst = append(dst, it)
		}
	}
	return dst
}

func nullIfEmpty(s string) any {
	if strings.TrimSpace(s) == "" {
		return nil
	}
	return s
}

func nullableInt64(p *int64) any {
	if p == nil {
		return nil
	}
	return *p
}
