package reports

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/oklog/ulid/v2"

	"github.com/CodeByVoid/guildhall/backend/internal/store"
)

type executedReportRun struct {
	RunID         string
	Template      PromptTemplate
	Draft         ValidatedDraft
	Attempts      int
	TotalTokensIn int64
	TotalTokOut   int64
	TotalCost     int64
	Model         string
	AccountID     string
}

// executeReportRun runs one control-plane report job through the full WP-129 pipeline:
//  1. Template resolution (prompt + output token cap).
//  2. Concurrency cap (limits.Caps) & guard / window / member-turn / kill-switch gate.
//  3. SQLite `run` record (`kind = "reporter:<job>"`, `initiator_id = "system"`).
//  4. ReporterRunner invocation (Hermes `reporter` profile, zero sender identity).
//  5. Strict JSON schema validation + token cap check; on schema failure, retry EXACTLY ONCE
//     with concrete ValidationFeedback.
//  6. Usage metering billed to the project's organization with system initiator (Master Plan 16.1).
//  7. Run completion/failure persistence, audit, metrics, and optional schedule_failed alert.
func (s *Service) executeReportRun(
	ctx context.Context,
	in BuiltInput,
	opts RunOptions,
) (executedReportRun, error) {
	if s.deps.Runner == nil {
		return executedReportRun{}, errBackendUnavailable("reporter runner is not configured", ErrRunnerUnavailable)
	}

	tokenCapOverride := s.cfg.TokenCaps[in.Kind]
	if tokenCapOverride <= 0 {
		tokenCapOverride = s.cfg.TokenCaps[in.Kind.TemplateKind()]
	}
	tmpl, err := s.templates.Get(in.Kind, tokenCapOverride)
	if err != nil {
		return executedReportRun{}, err
	}

	release, err := s.acquireGateSlot(ctx, in.ProjectID, opts)
	if err != nil {
		if errors.Is(err, ErrMissed) {
			s.metrics.IncRun(in.Kind, ResultMissed)
			_ = s.recordMissedReport(ctx, in, "exceeded max_delay_h while paused by hub guard/window")
			return executedReportRun{}, err
		}
		if isGateBlockError(err) {
			s.metrics.IncRun(in.Kind, ResultBlocked)
			s.recordAuditStandalone(ctx, AuditEvent{
				Actor:  SystemActorID,
				Action: "report.blocked",
				Target: in.Scope,
				Details: map[string]any{
					"kind":       string(in.Kind),
					"scope":      in.Scope,
					"project_id": in.ProjectID,
					"reason":     err.Error(),
				},
			})
		}
		return executedReportRun{}, err
	}
	defer release()

	runID := "run_" + ulid.Make().String()
	startedMs := s.clock.Now().UTC().UnixMilli()
	runKind := "reporter:" + string(in.Kind)

	if err := s.insertRunRow(ctx, runID, runKind, in.Scope, startedMs); err != nil {
		return executedReportRun{}, err
	}

	var (
		totalIn   int64
		totalOut  int64
		totalCost int64
		lastModel string
		lastAcct  string
		feedback  string
		lastErr   error
	)

	// Strip member identity from RunRequest.Scope so ReporterRunner never receives sender/member IDs (Dev Plan §0.2 item 5).
	runnerScope := in.Scope
	if strings.HasPrefix(runnerScope, "member:") {
		runnerScope = string(in.Kind) + ":" + in.Day
	}

	for attempt := 1; attempt <= DefaultMaxSchemaAttempts; attempt++ {
		req := RunRequest{
			RunID:              runID,
			Attempt:            attempt,
			Kind:               in.Kind,
			Scope:              runnerScope,
			ProjectID:          in.ProjectID,
			OrgID:              in.OrgID,
			ThreadID:           in.ThreadID,
			Day:                in.Day,
			Profile:            DefaultReporterProfileName,
			TemplateID:         string(tmpl.ID),
			TemplateVersion:    tmpl.Version,
			SystemPrompt:       tmpl.Body,
			InputJSON:          in.JSON,
			ValidationFeedback: feedback,
			TokenCap:           tmpl.TokenCap,
			SchemaID:           tmpl.SchemaID,
		}

		res, runErr := s.deps.Runner.Run(ctx, req)
		totalIn += res.TokensIn
		totalOut += res.TokensOut
		totalCost += res.CostMicro
		if res.Model != "" {
			lastModel = res.Model
		}
		if res.ProviderAccountID != "" {
			lastAcct = res.ProviderAccountID
		}

		if runErr != nil {
			lastErr = errBackendUnavailable(fmt.Sprintf("reporter run failed: %v", runErr), runErr)
			s.finishFailedRun(ctx, in, runID, attempt, totalIn, totalOut, totalCost, lastAcct, lastModel, lastErr, true)
			return executedReportRun{}, lastErr
		}

		validated, valErr := ValidateDraft(in.Kind, res.RawOutput, tmpl.TokenCap, s.filter, in.ThreadTitle, in.Day)
		if valErr == nil {
			endedMs := s.clock.Now().UTC().UnixMilli()
			summary := fmt.Sprintf("validated %s draft (attempt %d/%d)", in.Kind, attempt, DefaultMaxSchemaAttempts)
			_ = s.updateRunRow(ctx, runID, "completed", endedMs, summary)
			_ = s.recordUsage(ctx, UsageEntry{
				RunID:             runID,
				OrgID:             firstNonEmpty(in.OrgID, s.cfg.DefaultOrgID),
				ProjectID:         in.ProjectID,
				ThreadID:          in.ThreadID,
				ProviderAccountID: lastAcct,
				Model:             lastModel,
				TokensIn:          totalIn,
				TokensOut:         totalOut,
				CostMicro:         totalCost,
				At:                endedMs,
			})
			if attempt > 1 {
				s.metrics.IncRun(in.Kind, ResultRetriedSucceeded)
			} else {
				s.metrics.IncRun(in.Kind, ResultSucceeded)
			}
			return executedReportRun{
				RunID:         runID,
				Template:      tmpl,
				Draft:         validated,
				Attempts:      attempt,
				TotalTokensIn: totalIn,
				TotalTokOut:   totalOut,
				TotalCost:     totalCost,
				Model:         lastModel,
				AccountID:     lastAcct,
			}, nil
		}

		lastErr = valErr
		var schemaErr *SchemaValidationError
		if errors.As(valErr, &schemaErr) && attempt < DefaultMaxSchemaAttempts {
			feedback = schemaErr.Feedback()
			s.logger.Warn("reporter draft failed schema validation; retrying once with feedback",
				"run_id", runID,
				"kind", string(in.Kind),
				"scope", in.Scope,
				"attempt", attempt,
				"violations", schemaErr.Violations,
			)
			s.recordAuditStandalone(ctx, AuditEvent{
				Actor:  SystemActorID,
				Action: "report.schema_retry",
				Target: runID,
				Details: map[string]any{
					"kind":       string(in.Kind),
					"scope":      in.Scope,
					"attempt":    attempt,
					"violations": schemaErr.Violations,
				},
			})
			continue
		}

		// Both attempts failed schema validation (or non-retryable validation failure).
		s.finishFailedRun(ctx, in, runID, attempt, totalIn, totalOut, totalCost, lastAcct, lastModel, lastErr, false)
		return executedReportRun{}, lastErr
	}

	s.finishFailedRun(ctx, in, runID, DefaultMaxSchemaAttempts, totalIn, totalOut, totalCost, lastAcct, lastModel, lastErr, false)
	return executedReportRun{}, lastErr
}

func (s *Service) finishFailedRun(
	ctx context.Context,
	in BuiltInput,
	runID string,
	attempts int,
	tokensIn, tokensOut, costMicro int64,
	accountID, model string,
	cause error,
	runnerDown bool,
) {
	endedMs := s.clock.Now().UTC().UnixMilli()
	safeReason := s.filter.FilterText(cause.Error())
	_ = s.updateRunRow(ctx, runID, "failed", endedMs, safeReason)

	if tokensIn > 0 || tokensOut > 0 || costMicro > 0 {
		_ = s.recordUsage(ctx, UsageEntry{
			RunID:             runID,
			OrgID:             firstNonEmpty(in.OrgID, s.cfg.DefaultOrgID),
			ProjectID:         in.ProjectID,
			ThreadID:          in.ThreadID,
			ProviderAccountID: accountID,
			Model:             model,
			TokensIn:          tokensIn,
			TokensOut:         tokensOut,
			CostMicro:         costMicro,
			At:                endedMs,
		})
	}

	// Record a failed report row without touching any existing valid CatchUpCard on the thread.
	reportID := "rpt_" + ulid.Make().String()
	_ = s.store.Tx(ctx, func(w *store.Writer) error {
		if _, err := w.ExecContext(ctx,
			`INSERT INTO report (id, kind, scope, day, state, body, run_id) VALUES (?, ?, ?, ?, ?, ?, ?)`,
			reportID, string(in.Kind), in.Scope, in.Day, string(StateFailed), safeReason, runID,
		); err != nil {
			return err
		}
		return s.recordAuditTx(ctx, w, AuditEvent{
			Actor:  SystemActorID,
			Action: "report.failed",
			Target: reportID,
			Details: map[string]any{
				"kind":        string(in.Kind),
				"scope":       in.Scope,
				"project_id":  in.ProjectID,
				"thread_id":   in.ThreadID,
				"run_id":      runID,
				"attempts":    attempts,
				"runner_down": runnerDown,
				"error":       safeReason,
			},
		})
	})

	s.metrics.IncRun(in.Kind, ResultFailed)

	// Per Master Plan C26 Failure modes: raise `schedule_failed` warning alert when Hermes reporter is down
	// or a scheduled report fails.
	if s.deps.Alerts != nil && (runnerDown || in.Kind != KindCatchUpCard) {
		_ = s.deps.Alerts.Raise(ctx, Alert{
			Kind:       "schedule_failed",
			Severity:   "warning",
			Source:     "reports",
			SubjectRef: string(in.Kind) + ":" + in.Scope,
			DedupeKey:  "schedule_failed:" + string(in.Kind) + ":" + in.Scope,
			Detail: map[string]any{
				"kind":       string(in.Kind),
				"scope":      in.Scope,
				"run_id":     runID,
				"report_id":  reportID,
				"attempts":   attempts,
				"error":      safeReason,
				"project_id": in.ProjectID,
			},
		})
	}
}

func (s *Service) recordMissedReport(ctx context.Context, in BuiltInput, reason string) error {
	reportID := "rpt_" + ulid.Make().String()
	safeReason := s.filter.FilterText(reason)
	return s.store.Tx(ctx, func(w *store.Writer) error {
		if _, err := w.ExecContext(ctx,
			`INSERT INTO report (id, kind, scope, day, state, body, run_id) VALUES (?, ?, ?, ?, ?, ?, NULL)`,
			reportID, string(in.Kind), in.Scope, in.Day, string(StateMissed), safeReason,
		); err != nil {
			return fmt.Errorf("reports: insert missed report: %w", err)
		}
		return s.recordAuditTx(ctx, w, AuditEvent{
			Actor:  SystemActorID,
			Action: "report.missed",
			Target: reportID,
			Details: map[string]any{
				"kind":       string(in.Kind),
				"scope":      in.Scope,
				"day":        in.Day,
				"project_id": in.ProjectID,
				"reason":     safeReason,
			},
		})
	})
}

func (s *Service) insertRunRow(ctx context.Context, runID, kind, refID string, startedMs int64) error {
	return s.store.Tx(ctx, func(w *store.Writer) error {
		_, err := w.ExecContext(ctx,
			`INSERT INTO run (id, kind, ref_id, initiator_id, state, started_at) VALUES (?, ?, ?, ?, 'running', ?)`,
			runID, kind, refID, SystemActorID, startedMs,
		)
		if err != nil {
			return fmt.Errorf("reports: insert run %s: %w", runID, err)
		}
		return nil
	})
}

func (s *Service) updateRunRow(ctx context.Context, runID, state string, endedMs int64, summary string) error {
	return s.store.Tx(ctx, func(w *store.Writer) error {
		_, err := w.ExecContext(ctx,
			`UPDATE run SET state = ?, ended_at = ?, summary = ? WHERE id = ?`,
			state, endedMs, summary, runID,
		)
		if err != nil {
			return fmt.Errorf("reports: update run %s: %w", runID, err)
		}
		return nil
	})
}

func (s *Service) recordUsage(ctx context.Context, entry UsageEntry) error {
	if s.deps.Usage != nil {
		return s.deps.Usage.RecordUsage(ctx, entry)
	}
	if entry.TokensIn == 0 && entry.TokensOut == 0 && entry.CostMicro == 0 {
		return nil
	}
	usageID := "usg_" + ulid.Make().String()
	return s.store.Tx(ctx, func(w *store.Writer) error {
		_, err := w.ExecContext(ctx, `
			INSERT INTO usage (id, turn_id, run_id, org_id, provider_account_id, model, tokens_in, tokens_out, cost_micro, at)
			VALUES (?, NULL, ?, ?, ?, ?, ?, ?, ?, ?)`,
			usageID,
			entry.RunID,
			nullEmpty(entry.OrgID),
			nullEmpty(entry.ProviderAccountID),
			nullEmpty(entry.Model),
			entry.TokensIn,
			entry.TokensOut,
			entry.CostMicro,
			entry.At,
		)
		if err != nil {
			return fmt.Errorf("reports: insert usage for %s: %w", entry.RunID, err)
		}
		return nil
	})
}

func (s *Service) recordAuditTx(ctx context.Context, w *store.Writer, ev AuditEvent) error {
	if s.deps.Audit == nil {
		return nil
	}
	if txSink, ok := s.deps.Audit.(TxAuditSink); ok {
		return txSink.RecordTx(ctx, w, ev)
	}
	w.AfterCommit(func() {
		_ = s.deps.Audit.Record(context.Background(), ev)
	})
	return nil
}

func (s *Service) recordAuditStandalone(ctx context.Context, ev AuditEvent) {
	if s.deps.Audit == nil {
		return
	}
	_ = s.deps.Audit.Record(ctx, ev)
}

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if strings.TrimSpace(v) != "" {
			return strings.TrimSpace(v)
		}
	}
	return ""
}

func nullEmpty(s string) any {
	if strings.TrimSpace(s) == "" {
		return nil
	}
	return strings.TrimSpace(s)
}
