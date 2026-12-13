package reports

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/oklog/ulid/v2"
	"google.golang.org/protobuf/proto"

	v1 "github.com/CodeByVoid/guildhall/backend/gen/guildhall/v1"
	"github.com/CodeByVoid/guildhall/backend/internal/feishu"
	"github.com/CodeByVoid/guildhall/backend/internal/outbox"
	"github.com/CodeByVoid/guildhall/backend/internal/scheduler"
	"github.com/CodeByVoid/guildhall/backend/internal/settings"
	"github.com/CodeByVoid/guildhall/backend/internal/store"
	"github.com/CodeByVoid/guildhall/backend/internal/stream"
)

// CommitInputItem carries commit metadata without member/sender identity (Dev Plan §0.2 item 5).
type CommitInputItem struct {
	SHA          string `json:"sha"`
	RepositoryID string `json:"repository_id,omitempty"`
	ThreadID     string `json:"thread_id,omitempty"`
	PushedAt     int64  `json:"pushed_at,omitempty"`
}

// DailyUpdateActivityCounts summarizes shared-scope numeric activity without sender identity.
type DailyUpdateActivityCounts struct {
	ActiveMinutes int `json:"active_minutes,omitempty"`
	Prompts       int `json:"prompts"`
	Turns         int `json:"turns"`
	Builds        int `json:"builds"`
	Commits       int `json:"commits"`
}

// DailyUpdateInput is the deterministic, sender-free, private-thread-excluded input payload for
// a 08:05 personal daily update run (`KindDailyUpdate`, backed by `daily_summary.md`).
// Notice: NO member ID, name, Feishu ID, or sender identity fields exist anywhere in this struct.
type DailyUpdateInput struct {
	ReportKind    ReportKind                `json:"report_kind"`
	Day           string                    `json:"day"`
	FromDay       string                    `json:"from_day"`
	ToDay         string                    `json:"to_day"`
	ProjectID     string                    `json:"project_id,omitempty"`
	ProjectName   string                    `json:"project_name,omitempty"`
	SharedThreads []ThreadInputMeta         `json:"shared_threads"`
	Turns         []TurnInputItem           `json:"turns"`
	BuildJobs     []BuildJobInputItem       `json:"build_jobs"`
	Commits       []CommitInputItem         `json:"commits"`
	PullRequests  []PRInputItem             `json:"pull_requests"`
	Decisions     []DecisionInputItem       `json:"decisions"`
	DailyLog      []DailyLogInputItem       `json:"daily_log"`
	Counts        DailyUpdateActivityCounts `json:"counts"`
	Truncated     bool                      `json:"truncated,omitempty"`
}

// DailyUpdatesHandler returns a scheduler.Handler wired onto `scheduler.JobDailyUpdates`
// (08:05 hub local time on workdays, Master Plan 16.1, C20, WP-201).
func (s *Service) DailyUpdatesHandler() scheduler.Handler {
	return func(ctx context.Context, rc scheduler.RunContext) error {
		at := rc.DueAt
		if at.IsZero() {
			at = s.clock.Now()
		}
		res, err := s.RunDailyUpdates(ctx, at, RunOptions{
			WaitForGate: !rc.Manual,
			DueAt:       at.UTC().UnixMilli(),
			Force:       rc.Manual,
		})
		if err != nil {
			return err
		}
		for _, item := range res.Items {
			if item.Err != nil {
				return item.Err
			}
		}
		return nil
	}
}

// RunDailyUpdates executes the 08:05 personal daily update draft generation for every active member
// with shared-scope activity or project memberships. Private threads are strictly excluded.
func (s *Service) RunDailyUpdates(ctx context.Context, at time.Time, opts RunOptions) (DailyUpdateBatchResult, error) {
	if at.IsZero() {
		at = s.clock.Now()
	}
	day := at.In(s.cfg.Location).Format("2006-01-02")
	batch := DailyUpdateBatchResult{
		Day:       day,
		Triggered: at.UTC().UnixMilli(),
	}

	if s.deps.KillSwitch != nil && s.deps.KillSwitch(ctx, "") {
		err := errKillSwitch("all")
		s.metrics.IncRun(KindDailyUpdate, ResultBlocked)
		s.recordAuditStandalone(ctx, AuditEvent{
			Actor:  SystemActorID,
			Action: "report.blocked",
			Target: "daily_updates:" + day,
			Details: map[string]any{
				"kind":   string(KindDailyUpdate),
				"day":    day,
				"reason": err.Error(),
			},
		})
		return batch, err
	}

	memberIDs, err := s.listActiveMemberIDs(ctx)
	if err != nil {
		return batch, err
	}

	batch.Items = make([]DailyUpdateBatchItem, 0, len(memberIDs))
	for _, memberID := range memberIDs {
		item := DailyUpdateBatchItem{MemberID: memberID}
		scope := dailyUpdateScope(memberID, "")
		if !opts.Force {
			already, cerr := s.hasReadyReport(ctx, KindDailyUpdate, scope, day)
			if cerr != nil {
				item.Err = cerr
				batch.Items = append(batch.Items, item)
				continue
			}
			if already {
				item.Skipped = true
				item.SkipReason = "already_drafted_today"
				s.metrics.IncRun(KindDailyUpdate, ResultSkipped)
				batch.Items = append(batch.Items, item)
				continue
			}
		}

		rec, derr := s.DraftDailyUpdate(ctx, memberID, day, "", opts)
		if derr != nil {
			item.Err = derr
		} else {
			recCopy := rec
			item.ReportID = rec.Report.ID
			item.RunID = rec.Report.RunID
			item.Record = &recCopy
		}
		batch.Items = append(batch.Items, item)
	}
	return batch, nil
}

// DraftDailyUpdate computes a deterministic, sender-free, private-thread-excluded activity summary
// for memberID (optionally scoped to projectID), executes the Hermes `reporter` run, persists the
// unconfirmed draft in `report` (`kind = 'daily_update'`), and emits a `notification.added` event.
func (s *Service) DraftDailyUpdate(
	ctx context.Context,
	memberID, day, projectID string,
	opts RunOptions,
) (DailyUpdateRecord, error) {
	memberID = strings.TrimSpace(memberID)
	projectID = strings.TrimSpace(projectID)
	if memberID == "" {
		return DailyUpdateRecord{}, errInvalidArgument("member_id is required")
	}
	normDay, err := s.normalizeDay(day)
	if err != nil {
		return DailyUpdateRecord{}, err
	}

	tokenCapOverride := s.cfg.TokenCaps[KindDailyUpdate]
	if tokenCapOverride <= 0 {
		tokenCapOverride = s.cfg.TokenCaps[KindDailySummary]
	}
	tmpl, err := s.templates.Get(KindDailyUpdate, tokenCapOverride)
	if err != nil {
		return DailyUpdateRecord{}, err
	}

	activeEnabled := s.readActiveTimeEnabled(ctx)
	in, primaryProjectID, err := s.builder.BuildDailyUpdateInput(
		ctx, memberID, normDay, projectID, activeEnabled, s.cfg.BucketMinutes, tmpl.InputTokenBudget,
	)
	if err != nil {
		return DailyUpdateRecord{}, err
	}

	execRes, err := s.executeReportRun(ctx, in, opts)
	if err != nil {
		return DailyUpdateRecord{}, err
	}

	nowMs := s.clock.Now().UTC().UnixMilli()
	reportID := "rpt_" + ulid.Make().String()
	targetProjectID := firstNonEmpty(projectID, primaryProjectID)
	draftCopy := *execRes.Draft.DailySummary

	env := StoredReportEnvelope{
		SchemaID:        execRes.Draft.SchemaID,
		TemplateVersion: execRes.Template.Version,
		UpdatedAt:       nowMs,
		UpdatedBy:       ReporterActorID,
		Confirmed:       false,
		ProjectID:       targetProjectID,
		Structured:      execRes.Draft.CanonicalJSON,
		RenderedText:    execRes.Draft.RenderedText,
		Attempts:        execRes.Attempts,
	}
	envJSON, err := json.Marshal(env)
	if err != nil {
		return DailyUpdateRecord{}, fmt.Errorf("reports: marshal daily_update envelope: %w", err)
	}

	err = s.store.Tx(ctx, func(w *store.Writer) error {
		if _, err := w.ExecContext(ctx,
			`INSERT INTO report (id, kind, scope, day, state, body, run_id) VALUES (?, ?, ?, ?, ?, ?, ?)`,
			reportID, string(KindDailyUpdate), in.Scope, normDay, string(StateReady), string(envJSON), execRes.RunID,
		); err != nil {
			return fmt.Errorf("reports: insert daily_update report: %w", err)
		}

		if err := appendNotificationTx(
			ctx, w, memberID,
			"daily_update", reportID, "daily_update.draft_ready",
			"daily-update/"+normDay,
			map[string]string{"date": normDay},
			nowMs,
		); err != nil {
			return err
		}

		return s.recordAuditTx(ctx, w, AuditEvent{
			Actor:  SystemActorID,
			Action: "daily_update.drafted",
			Target: reportID,
			Details: map[string]any{
				"kind":       string(KindDailyUpdate),
				"scope":      in.Scope,
				"member_id":  memberID,
				"project_id": targetProjectID,
				"day":        normDay,
				"run_id":     execRes.RunID,
				"attempts":   execRes.Attempts,
			},
		})
	})
	if err != nil {
		return DailyUpdateRecord{}, err
	}

	return DailyUpdateRecord{
		Report: ReportRecord{
			ID:          reportID,
			Kind:        KindDailyUpdate,
			Scope:       in.Scope,
			Day:         normDay,
			State:       StateReady,
			Body:        string(envJSON),
			Markdown:    execRes.Draft.RenderedText,
			RunID:       execRes.RunID,
			GeneratedAt: nowMs,
		},
		MemberID:  memberID,
		ProjectID: targetProjectID,
		Confirmed: false,
		Draft:     &draftCopy,
	}, nil
}

// GetDailyUpdate returns the caller's personal daily update for (memberID, day, projectID).
// If no row exists in `report`, checks whether `daily_updates` was missed on `day` and surfaces
// StateMissed cleanly.
func (s *Service) GetDailyUpdate(ctx context.Context, memberID, day, projectID string) (DailyUpdateRecord, error) {
	memberID = strings.TrimSpace(memberID)
	projectID = strings.TrimSpace(projectID)
	if memberID == "" {
		return DailyUpdateRecord{}, errUnauthenticated("authentication required")
	}
	normDay, err := s.normalizeDay(day)
	if err != nil {
		return DailyUpdateRecord{}, err
	}
	scope := dailyUpdateScope(memberID, projectID)

	rec, err := s.GetReport(ctx, KindDailyUpdate, scope, normDay)
	if err == nil {
		return buildDailyUpdateRecord(rec, memberID, projectID), nil
	}
	if !errors.Is(err, ErrNotFound) {
		return DailyUpdateRecord{}, err
	}

	// Check if scheduler recorded a missed 08:05 daily_updates job for this day.
	if _, missed, merr := s.findMissedScheduleForDay(ctx, scheduler.JobDailyUpdates, normDay); merr == nil && missed {
		return DailyUpdateRecord{
			Report: ReportRecord{
				ID:       "missed:" + scheduler.JobDailyUpdates + ":" + normDay,
				Kind:     KindDailyUpdate,
				Scope:    scope,
				Day:      normDay,
				State:    StateMissed,
				Markdown: "Missed: 08:05 daily update did not run. Generate a draft when ready.",
			},
			MemberID:  memberID,
			ProjectID: projectID,
			Confirmed: false,
		}, nil
	}
	return DailyUpdateRecord{}, errNotFound("daily_update")
}

// ConfirmDailyUpdate lets a member optionally edit and confirm their personal daily update draft
// (P25 / BriefService.ConfirmDailyUpdate). Strictly verifies ownership, updates `report`, writes a
// `daily_log_entry` + `dailylog.added` + `team.changed` stream event, optionally queues a Feishu
// post via outbox, and records an atomic `daily_update.confirmed` audit entry.
func (s *Service) ConfirmDailyUpdate(ctx context.Context, in ConfirmDailyUpdateInput) (DailyUpdateRecord, error) {
	actorID := strings.TrimSpace(in.ActorID)
	reportID := strings.TrimSpace(in.ReportID)
	if actorID == "" {
		return DailyUpdateRecord{}, errUnauthenticated("authentication required")
	}
	if reportID == "" {
		return DailyUpdateRecord{}, errInvalidArgument("report_id is required")
	}
	if len(in.BodyMarkdown) > s.cfg.MaxTextBytes {
		return DailyUpdateRecord{}, errBodyTooLarge(s.cfg.MaxTextBytes)
	}

	editedText := strings.TrimSpace(in.BodyMarkdown)
	if editedText != "" {
		editedText = s.filter.FilterText(editedText)
	}

	nowMs := s.clock.Now().UTC().UnixMilli()
	var (
		updated  DailyUpdateRecord
		outboxID string
	)

	err := s.store.Tx(ctx, func(w *store.Writer) error {
		var (
			rec   ReportRecord
			k, st string
			runID sql.NullString
		)
		qerr := w.QueryRowContext(ctx, `
			SELECT id, kind, COALESCE(scope, ''), COALESCE(day, ''), COALESCE(state, ''), COALESCE(body, ''), run_id
			FROM report
			WHERE id = ?`, reportID,
		).Scan(&rec.ID, &k, &rec.Scope, &rec.Day, &st, &rec.Body, &runID)
		if errors.Is(qerr, sql.ErrNoRows) {
			return errNotFound("daily_update")
		}
		if qerr != nil {
			return fmt.Errorf("reports: load daily_update %s: %w", reportID, qerr)
		}
		rec.Kind = ReportKind(k)
		rec.State = ReportState(st)
		rec.RunID = runID.String
		if rec.Kind != KindDailyUpdate {
			return errInvalidArgument("report is not a personal daily_update")
		}

		ownerID, scopeProjectID := parseDailyUpdateScope(rec.Scope)
		if ownerID == "" || ownerID != actorID {
			return errRoleDenied("only the owner of a personal daily update may confirm it")
		}

		var env StoredReportEnvelope
		if rec.Body != "" {
			_ = json.Unmarshal([]byte(rec.Body), &env)
		}
		if env.SchemaID == "" {
			env.SchemaID = "guildhall.reports.daily_summary.v1"
		}

		finalMarkdown := env.RenderedText
		if finalMarkdown == "" {
			finalMarkdown = rec.Body
		}
		if env.Confirmed && (editedText == "" || editedText == finalMarkdown) {
			rec.Markdown = finalMarkdown
			rec.GeneratedAt = env.UpdatedAt
			updated = buildDailyUpdateRecord(rec, actorID, firstNonEmpty(scopeProjectID, env.ProjectID))
			return nil
		}
		edited := false
		if editedText != "" {
			finalMarkdown = editedText
			edited = true
		}

		targetProjectID := firstNonEmpty(scopeProjectID, env.ProjectID)
		if targetProjectID == "" {
			// Fall back to the member's first project membership (if any) for daily_log_entry.
			var pid sql.NullString
			if perr := w.QueryRowContext(ctx,
				`SELECT project_id FROM project_member WHERE member_id = ? ORDER BY project_id ASC LIMIT 1`,
				actorID,
			).Scan(&pid); perr == nil {
				targetProjectID = pid.String
			}
		}

		env.RenderedText = finalMarkdown
		env.Confirmed = true
		env.ConfirmedAt = nowMs
		env.ConfirmedBy = actorID
		env.Edited = edited || env.Edited
		env.UpdatedAt = nowMs
		env.UpdatedBy = actorID
		env.ProjectID = targetProjectID

		newBody, merr := json.Marshal(env)
		if merr != nil {
			return fmt.Errorf("reports: marshal confirmed daily_update: %w", merr)
		}

		if _, err := w.ExecContext(ctx,
			`UPDATE report SET state = ?, body = ? WHERE id = ?`,
			string(StateReady), string(newBody), reportID,
		); err != nil {
			return fmt.Errorf("reports: update confirmed daily_update: %w", err)
		}

		// Record in project daily_log_entry (kind `note` per dailylog.proto / ledger.DailyLogKindNote)
		// and emit `dailylog.added` stream event.
		if targetProjectID != "" {
			if err := appendDailyLogTx(ctx, w, targetProjectID, rec.Day, "note", reportID, finalMarkdown, nowMs, in.IdempotencyKey); err != nil {
				return err
			}

			// Optionally queue non-blocking Feishu delivery when project has a group chat.
			if s.deps.Outbox != nil {
				var fg sql.NullString
				_ = w.QueryRowContext(ctx, `SELECT COALESCE(feishu_group_id, '') FROM project WHERE id = ?`, targetProjectID).Scan(&fg)
				chatID := firstNonEmpty(fg.String, s.cfg.DefaultFeishuChatID)
				if chatID != "" {
					feishuPayload, perr := json.Marshal(feishu.OutboxMessagePayload{
						ReceiveIDType: "chat_id",
						ReceiveID:     chatID,
						MsgType:       "text",
						Text:          s.filter.FilterText(finalMarkdown),
					})
					if perr != nil {
						return fmt.Errorf("reports: marshal daily_update outbox payload: %w", perr)
					}
					se, oerr := s.deps.Outbox.PlanTx(ctx, w, outbox.PlanRequest{
						OriginKind:  "report",
						OriginID:    reportID,
						InitiatorID: actorID,
						Kind:        outbox.KindFeishuMessagePost,
						Target:      "chat:" + chatID,
						IdemKey:     "daily_update:confirmed:" + reportID,
						Payload:     feishuPayload,
						Notice:      true,
					})
					if oerr != nil {
						return fmt.Errorf("reports: plan daily_update outbox intent: %w", oerr)
					}
					outboxID = se.ID
				}
			}
		}

		// Notify team subscribers that today's team updates changed.
		if err := appendTeamChangedTx(ctx, w, rec.Day, in.IdempotencyKey); err != nil {
			return err
		}

		if err := s.recordAuditTx(ctx, w, AuditEvent{
			Actor:  actorID,
			Action: "daily_update.confirmed",
			Target: reportID,
			Details: map[string]any{
				"kind":       string(KindDailyUpdate),
				"scope":      rec.Scope,
				"day":        rec.Day,
				"project_id": targetProjectID,
				"edited":     edited,
				"outbox_id":  outboxID,
			},
		}); err != nil {
			return err
		}

		rec.State = StateReady
		rec.Body = string(newBody)
		rec.Markdown = finalMarkdown
		rec.GeneratedAt = nowMs
		updated = buildDailyUpdateRecord(rec, actorID, targetProjectID)
		return nil
	})
	if err != nil {
		return DailyUpdateRecord{}, err
	}
	return updated, nil
}

// BuildDailyUpdateInput builds deterministic, sender-free, private-thread-excluded input JSON
// summarizing memberID's shared-scope work for `day` (looking back to the previous workday).
func (b *InputBuilder) BuildDailyUpdateInput(
	ctx context.Context,
	memberID, day, projectID string,
	activeTimeEnabled bool,
	bucketMinutes int,
	inputTokenBudget int,
) (BuiltInput, string, error) {
	memberID = strings.TrimSpace(memberID)
	projectID = strings.TrimSpace(projectID)
	if memberID == "" {
		return BuiltInput{}, "", errInvalidArgument("member_id is required")
	}
	fromDay, err := previousWorkday(day, b.loc)
	if err != nil {
		return BuiltInput{}, "", err
	}
	fromStartMs, _, err := b.dayBoundsMs(fromDay)
	if err != nil {
		return BuiltInput{}, "", err
	}
	_, toEndMs, err := b.dayBoundsMs(day)
	if err != nil {
		return BuiltInput{}, "", err
	}
	if bucketMinutes <= 0 {
		bucketMinutes = DefaultLedgerBucketMinutes
	}

	payload := DailyUpdateInput{
		ReportKind:    KindDailySummary,
		Day:           day,
		FromDay:       fromDay,
		ToDay:         day,
		ProjectID:     projectID,
		SharedThreads: []ThreadInputMeta{},
		Turns:         []TurnInputItem{},
		BuildJobs:     []BuildJobInputItem{},
		Commits:       []CommitInputItem{},
		PullRequests:  []PRInputItem{},
		Decisions:     []DecisionInputItem{},
		DailyLog:      []DailyLogInputItem{},
	}

	var (
		orgID            string
		projectName      string
		feishuGroupID    string
		primaryProjectID = projectID
	)

	err = b.store.Read(ctx, func(r *store.Reader) error {
		// Verify member exists and is active.
		var status string
		if qerr := r.QueryRowContext(ctx, `SELECT status FROM member WHERE id = ?`, memberID).Scan(&status); qerr != nil {
			if errors.Is(qerr, sql.ErrNoRows) {
				return errNotFound("member")
			}
			return fmt.Errorf("reports: load member %s: %w", memberID, qerr)
		}
		if status == "deactivated" {
			return errMemberDeactivated()
		}

		if projectID != "" {
			var nm, org, fg sql.NullString
			qerr := r.QueryRowContext(ctx,
				`SELECT name, org_id, COALESCE(feishu_group_id, '') FROM project WHERE id = ?`,
				projectID,
			).Scan(&nm, &org, &fg)
			if qerr != nil && !errors.Is(qerr, sql.ErrNoRows) {
				return fmt.Errorf("reports: query project %s: %w", projectID, qerr)
			}
			projectName = b.filter.FilterText(nm.String)
			orgID = org.String
			feishuGroupID = fg.String
			payload.ProjectName = projectName
		}

		// 1. Shared threads ONLY where member participated in [fromStartMs, toEndMs) (strict D2!).
		thQuery := `
			SELECT DISTINCT t.id, COALESCE(t.project_id, ''), COALESCE(p.name, ''), COALESCE(p.org_id, ''),
			       COALESCE(t.title, ''), t.status, COALESCE(t.branch, ''), COALESCE(t.repository_id, ''),
			       t.last_seq, COALESCE(t.updated_at, 0)
			FROM thread t
			LEFT JOIN project p ON p.id = t.project_id
			WHERE t.visibility = 'shared'
			  AND (
			      EXISTS (
			          SELECT 1 FROM message m
			          WHERE m.thread_id = t.id AND m.sender_id = ?
			            AND LOWER(m.state) != 'withdrawn'
			            AND m.created_at >= ? AND m.created_at < ?
			      )
			      OR EXISTS (
			          SELECT 1 FROM turn tr
			          WHERE tr.thread_id = t.id AND tr.initiator_id = ?
			            AND ((tr.started_at >= ? AND tr.started_at < ?) OR (tr.ended_at >= ? AND tr.ended_at < ?))
			      )
			      OR EXISTS (
			          SELECT 1 FROM build_job bj
			          WHERE bj.thread_id = t.id AND bj.initiator_id = ?
			            AND bj.enqueued_at >= ? AND bj.enqueued_at < ?
			      )
			      OR EXISTS (
			          SELECT 1 FROM commit_record cr
			          WHERE cr.thread_id = t.id AND cr.initiator_id = ?
			            AND cr.pushed_at >= ? AND cr.pushed_at < ?
			      )
			  )`
		thArgs := []any{
			memberID, fromStartMs, toEndMs,
			memberID, fromStartMs, toEndMs, fromStartMs, toEndMs,
			memberID, fromStartMs, toEndMs,
			memberID, fromStartMs, toEndMs,
		}
		if projectID != "" {
			thQuery += ` AND t.project_id = ?`
			thArgs = append(thArgs, projectID)
		}
		thQuery += ` ORDER BY t.updated_at ASC, t.id ASC`

		thRows, err := r.QueryContext(ctx, thQuery, thArgs...)
		if err != nil {
			return fmt.Errorf("reports: query member shared threads: %w", err)
		}
		defer func() { _ = thRows.Close() }()
		threadIDSet := make(map[string]struct{})
		projectIDsSeen := make(map[string]struct{})
		for thRows.Next() {
			var tm ThreadInputMeta
			var thOrg string
			if err := thRows.Scan(&tm.ThreadID, &tm.ProjectID, &tm.ProjectName, &thOrg,
				&tm.Title, &tm.Status, &tm.Branch, &tm.RepositoryID, &tm.LastSeq, &tm.UpdatedAt); err != nil {
				return err
			}
			tm.ProjectName = b.filter.FilterText(tm.ProjectName)
			tm.Title = b.filter.FilterText(tm.Title)
			tm.Branch = b.filter.FilterText(tm.Branch)
			payload.SharedThreads = append(payload.SharedThreads, tm)
			threadIDSet[tm.ThreadID] = struct{}{}
			if tm.ProjectID != "" {
				projectIDsSeen[tm.ProjectID] = struct{}{}
				if primaryProjectID == "" {
					primaryProjectID = tm.ProjectID
				}
			}
			if orgID == "" && thOrg != "" {
				orgID = thOrg
			}
		}
		if err := thRows.Err(); err != nil {
			return err
		}

		// 2. Shared-thread turns initiated by member (NO initiator_id in output!).
		turnQuery := `
			SELECT tr.id, tr.state, COALESCE(tr.backend, ''), COALESCE(tr.model, ''),
			       COALESCE(tr.started_at, 0), COALESCE(tr.ended_at, 0),
			       COALESCE(tr.tokens_in, 0), COALESCE(tr.tokens_out, 0), COALESCE(tr.end_reason, '')
			FROM turn tr
			INNER JOIN thread t ON t.id = tr.thread_id
			WHERE t.visibility = 'shared'
			  AND tr.initiator_id = ?
			  AND ((tr.started_at >= ? AND tr.started_at < ?) OR (tr.ended_at >= ? AND tr.ended_at < ?))`
		turnArgs := []any{memberID, fromStartMs, toEndMs, fromStartMs, toEndMs}
		if projectID != "" {
			turnQuery += ` AND t.project_id = ?`
			turnArgs = append(turnArgs, projectID)
		}
		turnQuery += ` ORDER BY tr.started_at ASC, tr.id ASC`
		tRows, err := r.QueryContext(ctx, turnQuery, turnArgs...)
		if err != nil {
			return fmt.Errorf("reports: query member shared turns: %w", err)
		}
		defer func() { _ = tRows.Close() }()
		for tRows.Next() {
			var item TurnInputItem
			if err := tRows.Scan(&item.TurnID, &item.State, &item.Backend, &item.Model,
				&item.StartedAt, &item.EndedAt, &item.TokensIn, &item.TokensOut, &item.EndReason); err != nil {
				return err
			}
			payload.Turns = append(payload.Turns, item)
		}
		if err := tRows.Err(); err != nil {
			return err
		}

		// 3. Shared/project-level build jobs initiated by member (strictly excluding private threads).
		bjQuery := `
			SELECT bj.id, bj.kind, bj.state, COALESCE(bj.resource_class, 'standard'),
			       COALESCE(bj.route, ''), bj.exit_code, COALESCE(bj.summary, ''),
			       COALESCE(bj.end_reason, ''), bj.enqueued_at, COALESCE(bj.ended_at, 0)
			FROM build_job bj
			LEFT JOIN thread t ON t.id = bj.thread_id
			WHERE bj.initiator_id = ?
			  AND (bj.thread_id IS NULL OR bj.thread_id = '' OR t.visibility = 'shared')
			  AND bj.enqueued_at >= ? AND bj.enqueued_at < ?`
		bjArgs := []any{memberID, fromStartMs, toEndMs}
		if projectID != "" {
			bjQuery += ` AND bj.project_id = ?`
			bjArgs = append(bjArgs, projectID)
		}
		bjQuery += ` ORDER BY bj.enqueued_at ASC, bj.id ASC`
		bjRows, err := r.QueryContext(ctx, bjQuery, bjArgs...)
		if err != nil {
			return fmt.Errorf("reports: query member build jobs: %w", err)
		}
		defer func() { _ = bjRows.Close() }()
		for bjRows.Next() {
			var item BuildJobInputItem
			var exitCode sql.NullInt64
			if err := bjRows.Scan(&item.JobID, &item.Kind, &item.State, &item.ResourceClass, &item.Route,
				&exitCode, &item.Summary, &item.EndReason, &item.EnqueuedAt, &item.EndedAt); err != nil {
				return err
			}
			if exitCode.Valid {
				v := int(exitCode.Int64)
				item.ExitCode = &v
			}
			item.Summary = b.filter.FilterText(item.Summary)
			payload.BuildJobs = append(payload.BuildJobs, item)
		}
		if err := bjRows.Err(); err != nil {
			return err
		}

		// 4. Commits on shared threads initiated by member (NO initiator_id in output!).
		cmQuery := `
			SELECT cr.sha, COALESCE(cr.repository_id, ''), COALESCE(cr.thread_id, ''), COALESCE(cr.pushed_at, 0)
			FROM commit_record cr
			INNER JOIN thread t ON t.id = cr.thread_id
			WHERE t.visibility = 'shared'
			  AND cr.initiator_id = ?
			  AND cr.pushed_at >= ? AND cr.pushed_at < ?`
		cmArgs := []any{memberID, fromStartMs, toEndMs}
		if projectID != "" {
			cmQuery += ` AND t.project_id = ?`
			cmArgs = append(cmArgs, projectID)
		}
		cmQuery += ` ORDER BY cr.pushed_at ASC, cr.sha ASC`
		cRows, err := r.QueryContext(ctx, cmQuery, cmArgs...)
		if err != nil {
			return fmt.Errorf("reports: query member commits: %w", err)
		}
		defer func() { _ = cRows.Close() }()
		for cRows.Next() {
			var item CommitInputItem
			if err := cRows.Scan(&item.SHA, &item.RepositoryID, &item.ThreadID, &item.PushedAt); err != nil {
				return err
			}
			payload.Commits = append(payload.Commits, item)
		}
		if err := cRows.Err(); err != nil {
			return err
		}

		// 5. PRs linked to those shared threads (NO initiator_ids in output!).
		if len(threadIDSet) > 0 {
			prQuery := `
				SELECT COALESCE(pr.repository_id, ''), COALESCE(pr.number, 0), COALESCE(pr.thread_id, ''),
				       COALESCE(pr.state, ''), COALESCE(pr.review_check, '')
				FROM pr_record pr
				INNER JOIN thread t ON t.id = pr.thread_id
				WHERE t.visibility = 'shared'`
			var prArgs []any
			if projectID != "" {
				prQuery += ` AND t.project_id = ?`
				prArgs = append(prArgs, projectID)
			}
			prQuery += ` ORDER BY pr.repository_id ASC, pr.number ASC`
			pRows, err := r.QueryContext(ctx, prQuery, prArgs...)
			if err != nil {
				return fmt.Errorf("reports: query member shared PRs: %w", err)
			}
			defer func() { _ = pRows.Close() }()
			for pRows.Next() {
				var item PRInputItem
				if err := pRows.Scan(&item.RepositoryID, &item.Number, &item.ThreadID, &item.State, &item.ReviewCheck); err != nil {
					return err
				}
				if _, ok := threadIDSet[item.ThreadID]; ok {
					payload.PullRequests = append(payload.PullRequests, item)
				}
			}
			if err := pRows.Err(); err != nil {
				return err
			}
		}

		// 6. Decisions pinned on shared threads (NO `who` in output!).
		decQuery := `
			SELECT d.id, COALESCE(d.thread_id, ''), COALESCE(d.what, ''), COALESCE(d.why, ''), COALESCE(d.at, 0)
			FROM decision d
			INNER JOIN thread t ON t.id = d.thread_id
			WHERE t.visibility = 'shared' AND d.at >= ? AND d.at < ?`
		decArgs := []any{fromStartMs, toEndMs}
		if projectID != "" {
			decQuery += ` AND t.project_id = ?`
			decArgs = append(decArgs, projectID)
		}
		decQuery += ` ORDER BY d.at ASC, d.id ASC`
		dRows, err := r.QueryContext(ctx, decQuery, decArgs...)
		if err != nil {
			return fmt.Errorf("reports: query shared decisions for daily update: %w", err)
		}
		defer func() { _ = dRows.Close() }()
		for dRows.Next() {
			var item DecisionInputItem
			if err := dRows.Scan(&item.DecisionID, &item.ThreadID, &item.What, &item.Why, &item.At); err != nil {
				return err
			}
			if len(threadIDSet) == 0 || hasKey(threadIDSet, item.ThreadID) {
				item.What = b.filter.FilterText(item.What)
				item.Why = b.filter.FilterText(item.Why)
				payload.Decisions = append(payload.Decisions, item)
			}
		}
		if err := dRows.Err(); err != nil {
			return err
		}

		// 7. Daily log entries for the member's projects in [fromDay, day].
		dlQuery := `SELECT id, COALESCE(day, ''), COALESCE(kind, ''), COALESCE(ref, ''), COALESCE(body, '')
		            FROM daily_log_entry WHERE day >= ? AND day <= ?`
		dlArgs := []any{fromDay, day}
		if projectID != "" {
			dlQuery += ` AND project_id = ?`
			dlArgs = append(dlArgs, projectID)
		} else {
			dlQuery += ` AND project_id IN (SELECT project_id FROM project_member WHERE member_id = ?)`
			dlArgs = append(dlArgs, memberID)
		}
		dlQuery += ` ORDER BY day ASC, id ASC`
		dlRows, err := r.QueryContext(ctx, dlQuery, dlArgs...)
		if err != nil {
			return fmt.Errorf("reports: query daily_log_entry for daily update: %w", err)
		}
		defer func() { _ = dlRows.Close() }()
		for dlRows.Next() {
			var item DailyLogInputItem
			if err := dlRows.Scan(&item.ID, &item.Day, &item.Kind, &item.Ref, &item.Body); err != nil {
				return err
			}
			item.Body = b.filter.FilterText(item.Body)
			payload.DailyLog = append(payload.DailyLog, item)
		}
		if err := dlRows.Err(); err != nil {
			return err
		}

		// 8. Shared-only prompt count & active time buckets.
		var sharedPrompts int
		pQ := `SELECT COUNT(*) FROM message m INNER JOIN thread t ON t.id = m.thread_id
		       WHERE t.visibility = 'shared' AND m.sender_id = ? AND m.kind = 'prompt'
		         AND LOWER(m.state) != 'withdrawn' AND m.created_at >= ? AND m.created_at < ?`
		pArgs := []any{memberID, fromStartMs, toEndMs}
		if projectID != "" {
			pQ += ` AND t.project_id = ?`
			pArgs = append(pArgs, projectID)
		}
		if err := r.QueryRowContext(ctx, pQ, pArgs...).Scan(&sharedPrompts); err != nil {
			return fmt.Errorf("reports: count shared prompts for daily update: %w", err)
		}

		var activeBuckets int
		if activeTimeEnabled {
			_ = r.QueryRowContext(ctx, `
				SELECT COALESCE(SUM(CASE WHEN active > 0 THEN 1 ELSE 0 END), 0)
				FROM ledger_bucket
				WHERE member_id = ? AND bucket_start >= ? AND bucket_start < ?`,
				memberID, fromStartMs, toEndMs,
			).Scan(&activeBuckets)
		}

		payload.Counts = DailyUpdateActivityCounts{
			ActiveMinutes: activeBuckets * bucketMinutes,
			Prompts:       sharedPrompts,
			Turns:         len(payload.Turns),
			Builds:        len(payload.BuildJobs),
			Commits:       len(payload.Commits),
		}

		if primaryProjectID == "" {
			var pid, pOrg sql.NullString
			if qerr := r.QueryRowContext(ctx, `
				SELECT pm.project_id, COALESCE(p.org_id, '')
				FROM project_member pm
				LEFT JOIN project p ON p.id = pm.project_id
				WHERE pm.member_id = ?
				ORDER BY pm.project_id ASC
				LIMIT 1`, memberID,
			).Scan(&pid, &pOrg); qerr == nil {
				primaryProjectID = pid.String
				if orgID == "" {
					orgID = pOrg.String
				}
			}
		}
		return nil
	})
	if err != nil {
		return BuiltInput{}, "", err
	}

	raw, truncated, err := marshalDailyUpdateWithinBudget(&payload, inputTokenBudget)
	if err != nil {
		return BuiltInput{}, "", fmt.Errorf("reports: marshal daily_update input: %w", err)
	}

	return BuiltInput{
		Kind:          KindDailyUpdate,
		Scope:         dailyUpdateScope(memberID, projectID),
		ProjectID:     primaryProjectID,
		ProjectName:   projectName,
		OrgID:         orgID,
		FeishuGroupID: feishuGroupID,
		Day:           day,
		Truncated:     truncated,
		JSON:          raw,
	}, primaryProjectID, nil
}

func marshalDailyUpdateWithinBudget(in *DailyUpdateInput, inputTokenBudget int) (json.RawMessage, bool, error) {
	raw, err := json.Marshal(in)
	if err != nil {
		return nil, false, err
	}
	if inputTokenBudget <= 0 || EstimateTokens(string(raw)) <= inputTokenBudget {
		return raw, false, nil
	}
	in.Truncated = true
	for len(in.DailyLog) > 1 {
		in.DailyLog = in.DailyLog[1:]
		raw, err = json.Marshal(in)
		if err != nil {
			return nil, true, err
		}
		if EstimateTokens(string(raw)) <= inputTokenBudget {
			return raw, true, nil
		}
	}
	for len(in.Turns) > 1 {
		in.Turns = in.Turns[1:]
		raw, err = json.Marshal(in)
		if err != nil {
			return nil, true, err
		}
		if EstimateTokens(string(raw)) <= inputTokenBudget {
			return raw, true, nil
		}
	}
	for len(in.BuildJobs) > 1 {
		in.BuildJobs = in.BuildJobs[1:]
		raw, err = json.Marshal(in)
		if err != nil {
			return nil, true, err
		}
		if EstimateTokens(string(raw)) <= inputTokenBudget {
			return raw, true, nil
		}
	}
	return raw, true, nil
}

func dailyUpdateScope(memberID, projectID string) string {
	if projectID != "" {
		return "member:" + memberID + ":project:" + projectID
	}
	return "member:" + memberID
}

func parseDailyUpdateScope(scope string) (memberID, projectID string) {
	rest, ok := strings.CutPrefix(strings.TrimSpace(scope), "member:")
	if !ok || rest == "" {
		return "", ""
	}
	if m, p, hasProj := strings.Cut(rest, ":project:"); hasProj {
		return m, p
	}
	return rest, ""
}

func buildDailyUpdateRecord(rec ReportRecord, fallbackMemberID, fallbackProjectID string) DailyUpdateRecord {
	ownerID, scopeProj := parseDailyUpdateScope(rec.Scope)
	if ownerID == "" {
		ownerID = fallbackMemberID
	}
	out := DailyUpdateRecord{
		Report:    rec,
		MemberID:  ownerID,
		ProjectID: firstNonEmpty(scopeProj, fallbackProjectID),
	}
	if rec.Body != "" {
		var env StoredReportEnvelope
		if json.Unmarshal([]byte(rec.Body), &env) == nil {
			out.Confirmed = env.Confirmed
			out.ConfirmedAt = env.ConfirmedAt
			out.ConfirmedBy = env.ConfirmedBy
			out.Edited = env.Edited
			if env.ProjectID != "" && out.ProjectID == "" {
				out.ProjectID = env.ProjectID
			}
			if len(env.Structured) > 0 {
				var d DailySummaryDraft
				if json.Unmarshal(env.Structured, &d) == nil {
					out.Draft = &d
				}
			}
		}
	}
	return out
}

// ---------- shared WP-201 helpers ----------

func (s *Service) normalizeDay(day string) (string, error) {
	d := strings.TrimSpace(day)
	if d == "" {
		return s.clock.Now().In(s.cfg.Location).Format("2006-01-02"), nil
	}
	if _, err := time.ParseInLocation("2006-01-02", d, s.cfg.Location); err != nil {
		return "", errInvalidArgument(fmt.Sprintf("invalid date %q (want YYYY-MM-DD)", day))
	}
	return d, nil
}

func previousWorkday(day string, loc *time.Location) (string, error) {
	if loc == nil {
		loc = time.Local
	}
	t, err := time.ParseInLocation("2006-01-02", strings.TrimSpace(day), loc)
	if err != nil {
		return "", errInvalidArgument(fmt.Sprintf("invalid date %q (want YYYY-MM-DD)", day))
	}
	prev := t.AddDate(0, 0, -1)
	for prev.Weekday() == time.Saturday || prev.Weekday() == time.Sunday {
		prev = prev.AddDate(0, 0, -1)
	}
	return prev.Format("2006-01-02"), nil
}

func (s *Service) readActiveTimeEnabled(ctx context.Context) bool {
	if s.deps.Settings == nil {
		return true
	}
	v, err := settings.Get[bool](ctx, s.deps.Settings, settings.KeyActiveTimeEnabled)
	if err != nil {
		return true
	}
	return v
}

func (s *Service) readExclusiveWindow(ctx context.Context) (settings.ExclusiveWindow, bool) {
	if s.deps.Settings == nil {
		return settings.ExclusiveWindow{}, false
	}
	win, err := s.deps.Settings.ExclusiveWindow(ctx)
	if err != nil {
		return settings.ExclusiveWindow{}, false
	}
	return win, true
}

func (s *Service) listActiveMemberIDs(ctx context.Context) ([]string, error) {
	var ids []string
	err := s.store.Read(ctx, func(r *store.Reader) error {
		rows, err := r.QueryContext(ctx, `SELECT id FROM member WHERE status = 'active' ORDER BY id ASC`)
		if err != nil {
			return fmt.Errorf("reports: list active members: %w", err)
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			var id string
			if err := rows.Scan(&id); err != nil {
				return err
			}
			ids = append(ids, id)
		}
		return rows.Err()
	})
	return ids, err
}

func (s *Service) findMissedScheduleForDay(ctx context.Context, job, day string) (int64, bool, error) {
	startMs, endMs, err := s.builder.dayBoundsMs(day)
	if err != nil {
		return 0, false, err
	}
	var dueAtMs int64
	var found bool
	err = s.store.Read(ctx, func(r *store.Reader) error {
		qerr := r.QueryRowContext(ctx, `
			SELECT due_at
			FROM schedule_run
			WHERE job = ? AND state = 'missed' AND due_at >= ? AND due_at < ?
			ORDER BY due_at DESC
			LIMIT 1`, job, startMs, endMs,
		).Scan(&dueAtMs)
		if errors.Is(qerr, sql.ErrNoRows) {
			return nil
		}
		if qerr != nil {
			return fmt.Errorf("reports: check missed schedule_run %s/%s: %w", job, day, qerr)
		}
		found = true
		return nil
	})
	return dueAtMs, found, err
}

func appendTeamChangedTx(ctx context.Context, w *store.Writer, day, idemKey string) error {
	raw, err := stream.EncodePayload("team.changed", &v1.TeamChanged{Date: day}, idemKey)
	if err != nil {
		return fmt.Errorf("reports: encode team.changed: %w", err)
	}
	if _, err := w.AppendEvent(ctx, "team", "team.changed", raw); err != nil {
		return fmt.Errorf("reports: append team.changed: %w", err)
	}
	return nil
}

func appendDailyLogTx(
	ctx context.Context,
	w *store.Writer,
	projectID, day, kind, ref, body string,
	nowMs int64,
	idemKey string,
) error {
	id := "dlg_" + ulid.Make().String()
	if _, err := w.ExecContext(ctx,
		`INSERT INTO daily_log_entry (id, project_id, day, kind, ref, body) VALUES (?, ?, ?, ?, ?, ?)`,
		id, projectID, day, kind, ref, body,
	); err != nil {
		return fmt.Errorf("reports: insert daily_log_entry: %w", err)
	}
	entryProto := &v1.DailyLogEntry{
		Id:        id,
		ProjectId: projectID,
		Day:       day,
		Kind:      kind,
		Ref:       ref,
		Body:      body,
		At:        nowMs,
	}
	raw, err := stream.EncodePayload("dailylog.added", &v1.DailyLogPayload{Entry: entryProto}, idemKey)
	if err != nil {
		return fmt.Errorf("reports: encode dailylog.added: %w", err)
	}
	if _, err := w.AppendEvent(ctx, "project:"+projectID, "dailylog.added", raw); err != nil {
		return fmt.Errorf("reports: append dailylog.added: %w", err)
	}
	return nil
}

func appendNotificationTx(
	ctx context.Context,
	w *store.Writer,
	memberID, kind, ref, titleKey, link string,
	params map[string]string,
	nowMs int64,
) error {
	ntfID := "ntf_" + ulid.Make().String()
	state := "unread"
	protoState := v1.NotificationState_NOTIFICATION_STATE_UNREAD
	var heldUntil sql.NullInt64
	_ = w.QueryRowContext(ctx, `SELECT focus_until FROM member WHERE id = ?`, memberID).Scan(&heldUntil)

	var heldArg any
	var heldProto *int64
	if heldUntil.Valid && heldUntil.Int64 > nowMs {
		state = "held"
		protoState = v1.NotificationState_NOTIFICATION_STATE_HELD
		heldArg = heldUntil.Int64
		heldProto = proto.Int64(heldUntil.Int64)
	}

	if _, err := w.ExecContext(ctx, `
		INSERT INTO notification (id, member_id, kind, ref, state, held_until, at)
		VALUES (?, ?, ?, ?, ?, ?, ?)`,
		ntfID, memberID, kind, ref, state, heldArg, nowMs,
	); err != nil {
		return fmt.Errorf("reports: insert notification for %s: %w", memberID, err)
	}

	ntfProto := &v1.Notification{
		Id:        ntfID,
		Kind:      kind,
		Ref:       ref,
		State:     protoState,
		HeldUntil: heldProto,
		At:        nowMs,
		TitleKey:  titleKey,
		Params:    params,
		Link:      link,
	}
	raw, err := stream.EncodePayload("notification.added", &v1.NotificationPayload{Notification: ntfProto}, "")
	if err != nil {
		return fmt.Errorf("reports: encode notification.added: %w", err)
	}
	if _, err := w.AppendEvent(ctx, "me:"+memberID, "notification.added", raw); err != nil {
		return fmt.Errorf("reports: append notification.added: %w", err)
	}
	return nil
}

func hasKey(m map[string]struct{}, k string) bool {
	_, ok := m[k]
	return ok
}
