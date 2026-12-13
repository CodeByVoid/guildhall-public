package reports

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/oklog/ulid/v2"

	"github.com/CodeByVoid/guildhall/backend/internal/feishu"
	"github.com/CodeByVoid/guildhall/backend/internal/outbox"
	"github.com/CodeByVoid/guildhall/backend/internal/scheduler"
	"github.com/CodeByVoid/guildhall/backend/internal/store"
)

// BriefProjectSummary summarizes one project's shared activity for the 08:30 morning brief.
type BriefProjectSummary struct {
	ProjectID      string `json:"project_id"`
	Name           string `json:"name"`
	Stage          string `json:"stage"`
	ActiveThreads  int    `json:"active_threads"`
	StalledThreads int    `json:"stalled_threads"`
	BuildsPassed   int    `json:"builds_passed"`
	BuildsFailed   int    `json:"builds_failed"`
}

// BriefBuildQueueSummary summarizes build queue activity, nodes, and cloud runners for the brief.
type BriefBuildQueueSummary struct {
	Passed        int      `json:"passed"`
	Failed        int      `json:"failed"`
	Queued        int      `json:"queued"`
	Running       int      `json:"running"`
	WaitingWindow int      `json:"waiting_window"`
	OnlineNodes   []string `json:"online_nodes,omitempty"`
	OfflineNodes  []string `json:"offline_nodes,omitempty"`
	CloudRunners  []string `json:"cloud_runners,omitempty"` // `cloud: <runner name>`
}

// BriefApprovalItem summarizes one pending red-line approval without requester identity.
type BriefApprovalItem struct {
	ApprovalID string `json:"approval_id"`
	Category   string `json:"category"`
	Deadline   int64  `json:"deadline,omitempty"`
}

// BriefMissedScheduleItem summarizes one currently missed schedule_run entry.
type BriefMissedScheduleItem struct {
	Job   string `json:"job"`
	DueAt int64  `json:"due_at"`
}

// BriefAlertCounts summarizes open alerts by severity (read-only SELECT from `alert`).
type BriefAlertCounts struct {
	Open     int      `json:"open"`
	Critical int      `json:"critical"`
	Warning  int      `json:"warning"`
	Info     int      `json:"info"`
	Kinds    []string `json:"kinds,omitempty"`
}

// MorningBriefInput is the deterministic, sender-free, private-thread-excluded input JSON passed
// to the 08:30 Hermes `reporter` run (Master Plan 16.1, C26, WP-201).
type MorningBriefInput struct {
	ReportKind       ReportKind                `json:"report_kind"`
	Date             string                    `json:"date"`
	LookbackFromDay  string                    `json:"lookback_from_day"`
	Projects         []BriefProjectSummary     `json:"projects"`
	ActiveThreads    []ThreadInputMeta         `json:"active_threads"`
	StalledThreads   []ThreadInputMeta         `json:"stalled_threads"`
	BuildQueue       BriefBuildQueueSummary    `json:"build_queue"`
	BuildJobs        []BuildJobInputItem       `json:"build_jobs"`
	PullRequests     []PRInputItem             `json:"pull_requests"`
	Decisions        []DecisionInputItem       `json:"decisions"`
	DailyLog         []DailyLogInputItem       `json:"daily_log"`
	PendingApprovals []BriefApprovalItem       `json:"pending_approvals"`
	MissedSchedules  []BriefMissedScheduleItem `json:"missed_schedules"`
	StaleWork        []StaleWorkItem           `json:"stale_work,omitempty"`
	OpenAlerts       BriefAlertCounts          `json:"open_alerts"`
	Truncated        bool                      `json:"truncated,omitempty"`
}

// MorningBriefHandler returns a scheduler.Handler wired onto `scheduler.JobMorningBrief`
// (08:30 hub local time on workdays, Master Plan 16.1, C20, WP-201).
func (s *Service) MorningBriefHandler() scheduler.Handler {
	return func(ctx context.Context, rc scheduler.RunContext) error {
		at := rc.DueAt
		if at.IsZero() {
			at = s.clock.Now()
		}
		_, err := s.RunMorningBrief(ctx, at, RunOptions{
			WaitForGate: !rc.Manual,
			DueAt:       at.UTC().UnixMilli(),
			Force:       rc.Manual,
		})
		return err
	}
}

// RunMorningBrief builds deterministic shared-only input for the workday morning brief, runs the
// `morning_brief` reporter job with strict JSON schema validation + single retry, persists the
// brief in `report`, emits stream events, and queues a bilingual Feishu brief card via outbox.
func (s *Service) RunMorningBrief(ctx context.Context, at time.Time, opts RunOptions) (MorningBriefResult, error) {
	if at.IsZero() {
		at = s.clock.Now()
	}
	day := at.In(s.cfg.Location).Format("2006-01-02")

	// C26 idempotency rule: one published morning brief per day unless forced.
	if !opts.Force {
		existing, err := s.GetReport(ctx, KindMorningBrief, "team", day)
		if err == nil && existing.State == StateReady {
			s.metrics.IncRun(KindMorningBrief, ResultSkipped)
			return MorningBriefResult{
				Report:     existing,
				Skipped:    true,
				SkipReason: "already_published_today",
			}, nil
		}
	}

	tmpl, err := s.templates.Get(KindMorningBrief, s.cfg.TokenCaps[KindMorningBrief])
	if err != nil {
		return MorningBriefResult{}, err
	}

	in, meta, err := s.builder.BuildMorningBriefInput(ctx, day, at, tmpl.InputTokenBudget)
	if err != nil {
		return MorningBriefResult{}, err
	}

	execRes, err := s.executeReportRun(ctx, in, opts)
	if err != nil {
		return MorningBriefResult{}, err
	}

	nowMs := s.clock.Now().UTC().UnixMilli()
	reportID := "rpt_" + ulid.Make().String()
	draft := *execRes.Draft.MorningBrief

	env := StoredReportEnvelope{
		SchemaID:        execRes.Draft.SchemaID,
		TemplateVersion: execRes.Template.Version,
		UpdatedAt:       nowMs,
		UpdatedBy:       ReporterActorID,
		Structured:      execRes.Draft.CanonicalJSON,
		RenderedText:    execRes.Draft.RenderedText,
		Attempts:        execRes.Attempts,
	}
	envJSON, err := json.Marshal(env)
	if err != nil {
		return MorningBriefResult{}, fmt.Errorf("reports: marshal morning_brief envelope: %w", err)
	}

	cardHighlights := make([]string, 0, len(draft.Highlights)+1)
	if strings.TrimSpace(draft.Headline) != "" {
		cardHighlights = append(cardHighlights, s.filter.FilterText(draft.Headline))
	}
	cardHighlights = append(cardHighlights, draft.Highlights...)

	waitingItems := append([]string(nil), draft.Blockers...)
	if len(meta.MissedSchedules) > 0 {
		jobs := make([]string, 0, len(meta.MissedSchedules))
		for _, m := range meta.MissedSchedules {
			jobs = append(jobs, m.Job)
		}
		waitingItems = append(waitingItems, fmt.Sprintf("Missed schedules: %s", strings.Join(jobs, ", ")))
	}
	if len(meta.PendingApprovals) > 0 {
		waitingItems = append(waitingItems, fmt.Sprintf("Pending approvals: %d", len(meta.PendingApprovals)))
	}

	briefCard := feishu.RenderBriefCard(s.cfg.CardLocale, s.cfg.DeepLinks, feishu.BriefCardData{
		Date:           day,
		ActiveProjects: meta.ActiveProjects,
		LiveThreads:    meta.LiveThreads,
		Highlights:     cardHighlights,
		WaitingItems:   waitingItems,
	})

	chatTargets := s.resolveBriefChatTargets(ctx)
	activeMembers, _ := s.listActiveMemberIDs(ctx)

	var outboxIDs []string
	err = s.store.Tx(ctx, func(w *store.Writer) error {
		if _, err := w.ExecContext(ctx,
			`INSERT INTO report (id, kind, scope, day, state, body, run_id) VALUES (?, ?, ?, ?, ?, ?, ?)`,
			reportID, string(KindMorningBrief), "team", day, string(StateReady), string(envJSON), execRes.RunID,
		); err != nil {
			return fmt.Errorf("reports: insert morning_brief report: %w", err)
		}

		if err := appendTeamChangedTx(ctx, w, day, ""); err != nil {
			return err
		}

		for _, mid := range activeMembers {
			if err := appendNotificationTx(
				ctx, w, mid,
				"morning_brief", reportID, "brief.date",
				"brief/"+day,
				map[string]string{"date": day},
				nowMs,
			); err != nil {
				return err
			}
		}

		if s.deps.Outbox != nil {
			for _, chatID := range chatTargets {
				idemKey := fmt.Sprintf("morning_brief:team:%s:%s", day, chatID)
				if opts.Force {
					idemKey += ":" + reportID
				}
				seID, perr := s.planFeishuCardTx(ctx, w, reportID, "chat_id", chatID, briefCard, s.cfg.CardLocale, idemKey)
				if perr != nil {
					return fmt.Errorf("reports: plan morning_brief card outbox: %w", perr)
				}
				outboxIDs = append(outboxIDs, seID)
			}
		}

		return s.recordAuditTx(ctx, w, AuditEvent{
			Actor:  SystemActorID,
			Action: "report.published",
			Target: reportID,
			Details: map[string]any{
				"kind":            string(KindMorningBrief),
				"scope":           "team",
				"day":             day,
				"run_id":          execRes.RunID,
				"outbox_ids":      outboxIDs,
				"active_projects": meta.ActiveProjects,
				"live_threads":    meta.LiveThreads,
				"attempts":        execRes.Attempts,
			},
		})
	})
	if err != nil {
		return MorningBriefResult{}, err
	}

	return MorningBriefResult{
		Report: ReportRecord{
			ID:          reportID,
			Kind:        KindMorningBrief,
			Scope:       "team",
			Day:         day,
			State:       StateReady,
			Body:        string(envJSON),
			Markdown:    execRes.Draft.RenderedText,
			RunID:       execRes.RunID,
			GeneratedAt: nowMs,
		},
		Draft:       &draft,
		OutboxIDs:   outboxIDs,
		ActiveProjs: meta.ActiveProjects,
		LiveThreads: meta.LiveThreads,
	}, nil
}

// GetMorningBrief returns the morning brief for `day` (YYYY-MM-DD in hub local time; empty = today).
// If no report row exists yet but `schedule_run` recorded `morning_brief` as `missed` for that day
// (for example, hub offline during 08:00–09:00), returns a synthetic StateMissed ReportRecord so
// P23 clients show "Missed" with the "Run now" action.
func (s *Service) GetMorningBrief(ctx context.Context, day string) (ReportRecord, error) {
	normDay, err := s.normalizeDay(day)
	if err != nil {
		return ReportRecord{}, err
	}

	rec, err := s.GetReport(ctx, KindMorningBrief, "team", normDay)
	if err == nil {
		if rec.State == StateMissed && !strings.Contains(strings.ToLower(rec.Markdown), "run now") {
			if rec.Markdown == "" {
				rec.Markdown = "Morning brief missed. Use Run now to generate."
			} else {
				rec.Markdown = strings.TrimSpace(rec.Markdown) + " Use Run now to generate."
			}
		}
		return rec, nil
	}
	if !errors.Is(err, ErrNotFound) {
		return ReportRecord{}, err
	}

	// Surface scheduler-recorded missed morning brief with "Run now" prompt.
	if dueAtMs, missed, merr := s.findMissedScheduleForDay(ctx, scheduler.JobMorningBrief, normDay); merr == nil && missed {
		return ReportRecord{
			ID:       fmt.Sprintf("missed:%s:%d", scheduler.JobMorningBrief, dueAtMs),
			Kind:     KindMorningBrief,
			Scope:    "team",
			Day:      normDay,
			State:    StateMissed,
			Markdown: "Morning brief missed while the hub was offline. Use Run now to generate.",
		}, nil
	}
	return ReportRecord{}, errNotFound("brief")
}

// RunMorningBriefNow triggers immediate generation of a missed (or missing/failed) morning brief
// ("Run now" / BriefService.GenerateNow). If a Ready brief already exists for `day`, returns it
// cleanly without duplicate delivery. When wired with *scheduler.Scheduler and a matching missed
// `schedule_run` row exists, runs through `scheduler.RunMissedJob` so `schedule_run` transitions
// to `done`, `schedule.run_now` is audited, and the `missed_schedule` alert clears cleanly.
func (s *Service) RunMorningBriefNow(ctx context.Context, actorID, day, _ string) (ReportRecord, error) {
	actorID = strings.TrimSpace(actorID)
	if actorID == "" {
		return ReportRecord{}, errUnauthenticated("authentication required")
	}
	normDay, err := s.normalizeDay(day)
	if err != nil {
		return ReportRecord{}, err
	}

	// If a Ready morning brief already exists for this day, return it idempotently.
	if existing, gerr := s.GetReport(ctx, KindMorningBrief, "team", normDay); gerr == nil && existing.State == StateReady {
		return existing, nil
	}

	// Check if scheduler recorded a missed morning_brief run on this day.
	dueAtMs, hasMissedSched, merr := s.findMissedScheduleForDay(ctx, scheduler.JobMorningBrief, normDay)
	if merr != nil {
		return ReportRecord{}, merr
	}

	if hasMissedSched && s.deps.Scheduler != nil {
		if _, rerr := s.deps.Scheduler.RunMissedJob(ctx, actorID, scheduler.JobMorningBrief, dueAtMs); rerr == nil {
			return s.GetMorningBrief(ctx, normDay)
		} else if !errors.Is(rerr, scheduler.ErrNoHandler) {
			return ReportRecord{}, rerr
		}
	}

	// Direct execution (e.g., missed via C26 2-hour MaxDelay pause or standalone without scheduler).
	dayStart, err := time.ParseInLocation("2006-01-02", normDay, s.cfg.Location)
	if err != nil {
		return ReportRecord{}, errInvalidArgument(fmt.Sprintf("invalid date %q", normDay))
	}
	runAt := time.Date(dayStart.Year(), dayStart.Month(), dayStart.Day(), 8, 30, 0, 0, s.cfg.Location)

	res, err := s.RunMorningBrief(ctx, runAt, RunOptions{
		WaitForGate: false,
		DueAt:       runAt.UTC().UnixMilli(),
		Force:       true,
	})
	if err != nil {
		return ReportRecord{}, err
	}

	s.recordAuditStandalone(ctx, AuditEvent{
		Actor:  actorID,
		Action: "brief.generated_now",
		Target: res.Report.ID,
		Details: map[string]any{
			"day":              normDay,
			"had_missed_sched": hasMissedSched,
		},
	})
	return res.Report, nil
}

// ListBriefs returns recent morning brief reports (newest first).
func (s *Service) ListBriefs(ctx context.Context, limit int) ([]ReportRecord, error) {
	return s.ListReports(ctx, KindMorningBrief, "team", limit)
}

type briefBuildMeta struct {
	ActiveProjects   int
	LiveThreads      int
	MissedSchedules  []BriefMissedScheduleItem
	PendingApprovals []BriefApprovalItem
}

// BuildMorningBriefInput computes the deterministic, sender-free, private-thread-excluded input
// JSON for the 08:30 morning brief directly from SQLite (ZERO model calls).
func (b *InputBuilder) BuildMorningBriefInput(
	ctx context.Context,
	day string,
	asOf time.Time,
	inputTokenBudget int,
) (BuiltInput, briefBuildMeta, error) {
	fromDay, err := previousWorkday(day, b.loc)
	if err != nil {
		return BuiltInput{}, briefBuildMeta{}, err
	}
	fromStartMs, _, err := b.dayBoundsMs(fromDay)
	if err != nil {
		return BuiltInput{}, briefBuildMeta{}, err
	}
	_, dayEndMs, err := b.dayBoundsMs(day)
	if err != nil {
		return BuiltInput{}, briefBuildMeta{}, err
	}
	if asOf.IsZero() {
		asOf = time.UnixMilli(dayEndMs).UTC()
	}
	staleCutoffMs := asOf.UTC().Add(-24 * time.Hour).UnixMilli()

	payload := MorningBriefInput{
		ReportKind:       KindMorningBrief,
		Date:             day,
		LookbackFromDay:  fromDay,
		Projects:         []BriefProjectSummary{},
		ActiveThreads:    []ThreadInputMeta{},
		StalledThreads:   []ThreadInputMeta{},
		BuildJobs:        []BuildJobInputItem{},
		PullRequests:     []PRInputItem{},
		Decisions:        []DecisionInputItem{},
		DailyLog:         []DailyLogInputItem{},
		PendingApprovals: []BriefApprovalItem{},
		MissedSchedules:  []BriefMissedScheduleItem{},
	}
	var meta briefBuildMeta
	var defaultOrgID string

	err = b.store.Read(ctx, func(r *store.Reader) error {
		// 1. Projects.
		projMap := make(map[string]*BriefProjectSummary)
		pRows, err := r.QueryContext(ctx, `SELECT id, org_id, name, stage FROM project ORDER BY id ASC`)
		if err != nil {
			return fmt.Errorf("reports: query projects for brief: %w", err)
		}
		defer func() { _ = pRows.Close() }()
		for pRows.Next() {
			var p BriefProjectSummary
			var org string
			if err := pRows.Scan(&p.ProjectID, &org, &p.Name, &p.Stage); err != nil {
				return err
			}
			p.Name = b.filter.FilterText(p.Name)
			if defaultOrgID == "" && org != "" {
				defaultOrgID = org
			}
			cp := p
			projMap[p.ProjectID] = &cp
		}
		if err := pRows.Err(); err != nil {
			return err
		}

		// 2. Shared threads ONLY (strict D2: visibility = 'shared').
		thRows, err := r.QueryContext(ctx, `
			SELECT t.id, COALESCE(t.project_id, ''), COALESCE(p.name, ''),
			       COALESCE(t.title, ''), t.status, COALESCE(t.branch, ''),
			       COALESCE(t.repository_id, ''), t.last_seq, COALESCE(t.updated_at, 0)
			FROM thread t
			LEFT JOIN project p ON p.id = t.project_id
			WHERE t.visibility = 'shared'
			  AND LOWER(t.status) NOT IN ('done', 'archived')
			ORDER BY t.updated_at DESC, t.id ASC`)
		if err != nil {
			return fmt.Errorf("reports: query shared threads for brief: %w", err)
		}
		defer func() { _ = thRows.Close() }()
		for thRows.Next() {
			var tm ThreadInputMeta
			if err := thRows.Scan(&tm.ThreadID, &tm.ProjectID, &tm.ProjectName,
				&tm.Title, &tm.Status, &tm.Branch, &tm.RepositoryID, &tm.LastSeq, &tm.UpdatedAt); err != nil {
				return err
			}
			tm.ProjectName = b.filter.FilterText(tm.ProjectName)
			tm.Title = b.filter.FilterText(tm.Title)
			tm.Branch = b.filter.FilterText(tm.Branch)

			stLow := strings.ToLower(strings.TrimSpace(tm.Status))
			isStalled := stLow == "blocked" || stLow == "needs_input" || stLow == "waiting_approval" ||
				stLow == "interrupted" || (tm.UpdatedAt > 0 && tm.UpdatedAt < staleCutoffMs)
			if isStalled {
				payload.StalledThreads = append(payload.StalledThreads, tm)
				if ps, ok := projMap[tm.ProjectID]; ok {
					ps.StalledThreads++
				}
			}
			payload.ActiveThreads = append(payload.ActiveThreads, tm)
			meta.LiveThreads++
			if ps, ok := projMap[tm.ProjectID]; ok {
				ps.ActiveThreads++
			}
		}
		if err := thRows.Err(); err != nil {
			return err
		}

		// 3. Build jobs in lookback window + current queue state (excluding private threads).
		nodeNames, runnerNames, err := loadRouteDisplayMaps(ctx, r)
		if err != nil {
			return err
		}
		bjRows, err := r.QueryContext(ctx, `
			SELECT bj.id, COALESCE(bj.project_id, ''), bj.kind, bj.state,
			       COALESCE(bj.resource_class, 'standard'), COALESCE(bj.route, ''),
			       bj.exit_code, COALESCE(bj.summary, ''), COALESCE(bj.end_reason, ''),
			       COALESCE(bj.wait_reason, ''), bj.enqueued_at, COALESCE(bj.ended_at, 0)
			FROM build_job bj
			LEFT JOIN thread t ON t.id = bj.thread_id
			WHERE (bj.thread_id IS NULL OR bj.thread_id = '' OR t.visibility = 'shared')
			  AND (bj.enqueued_at >= ? OR LOWER(bj.state) IN ('queued', 'running', 'held'))
			  AND bj.enqueued_at < ?
			ORDER BY bj.enqueued_at ASC, bj.id ASC`, fromStartMs, dayEndMs)
		if err != nil {
			return fmt.Errorf("reports: query build jobs for brief: %w", err)
		}
		defer func() { _ = bjRows.Close() }()
		for bjRows.Next() {
			var item BuildJobInputItem
			var projID, waitReason string
			var exitCode sql.NullInt64
			if err := bjRows.Scan(&item.JobID, &projID, &item.Kind, &item.State, &item.ResourceClass,
				&item.Route, &exitCode, &item.Summary, &item.EndReason, &waitReason, &item.EnqueuedAt, &item.EndedAt); err != nil {
				return err
			}
			if exitCode.Valid {
				v := int(exitCode.Int64)
				item.ExitCode = &v
			}
			item.Route = formatRouteDisplay(item.Route, "", nodeNames, runnerNames)
			item.Summary = b.filter.FilterText(item.Summary)
			payload.BuildJobs = append(payload.BuildJobs, item)

			switch strings.ToLower(strings.TrimSpace(item.State)) {
			case "passed", "succeeded":
				payload.BuildQueue.Passed++
				if ps, ok := projMap[projID]; ok {
					ps.BuildsPassed++
				}
			case "failed":
				payload.BuildQueue.Failed++
				if ps, ok := projMap[projID]; ok {
					ps.BuildsFailed++
				}
			case "running":
				payload.BuildQueue.Running++
			case "queued", "held":
				payload.BuildQueue.Queued++
				if waitReason == "heavy_window" || item.Route == "window" {
					payload.BuildQueue.WaitingWindow++
				}
			}
		}
		if err := bjRows.Err(); err != nil {
			return err
		}

		// 4. Build nodes & enabled cloud runners (route label `cloud: <runner name>`).
		nRows, err := r.QueryContext(ctx, `SELECT name, state FROM build_nodes WHERE state != 'revoked' ORDER BY name ASC`)
		if err != nil {
			return fmt.Errorf("reports: query build_nodes for brief: %w", err)
		}
		defer func() { _ = nRows.Close() }()
		for nRows.Next() {
			var name, st string
			if err := nRows.Scan(&name, &st); err != nil {
				return err
			}
			switch st {
			case "online":
				payload.BuildQueue.OnlineNodes = append(payload.BuildQueue.OnlineNodes, "node: "+b.filter.FilterText(name))
			case "offline", "draining":
				payload.BuildQueue.OfflineNodes = append(payload.BuildQueue.OfflineNodes, "node: "+b.filter.FilterText(name))
			}
		}
		if err := nRows.Err(); err != nil {
			return err
		}

		crRows, err := r.QueryContext(ctx, `SELECT name FROM cloud_runner WHERE enabled != 0 ORDER BY name ASC`)
		if err != nil {
			return fmt.Errorf("reports: query cloud_runner for brief: %w", err)
		}
		defer func() { _ = crRows.Close() }()
		for crRows.Next() {
			var name string
			if err := crRows.Scan(&name); err != nil {
				return err
			}
			payload.BuildQueue.CloudRunners = append(payload.BuildQueue.CloudRunners, "cloud: "+b.filter.FilterText(name))
		}
		if err := crRows.Err(); err != nil {
			return err
		}

		// 5. Pending approvals (excluding any linked to private threads).
		apRows, err := r.QueryContext(ctx, `
			SELECT a.id, COALESCE(a.category, ''), COALESCE(a.deadline, 0)
			FROM approval_ref a
			LEFT JOIN thread t ON t.id = a.origin_id
			WHERE LOWER(COALESCE(a.state, '')) = 'pending'
			  AND (t.id IS NULL OR t.visibility = 'shared')
			ORDER BY COALESCE(a.deadline, 0) ASC, a.id ASC`)
		if err != nil {
			return fmt.Errorf("reports: query pending approvals for brief: %w", err)
		}
		defer func() { _ = apRows.Close() }()
		for apRows.Next() {
			var item BriefApprovalItem
			if err := apRows.Scan(&item.ApprovalID, &item.Category, &item.Deadline); err != nil {
				return err
			}
			payload.PendingApprovals = append(payload.PendingApprovals, item)
		}
		if err := apRows.Err(); err != nil {
			return err
		}
		meta.PendingApprovals = append([]BriefApprovalItem(nil), payload.PendingApprovals...)

		// 6. Missed schedules.
		msRows, err := r.QueryContext(ctx, `
			SELECT job, due_at
			FROM schedule_run
			WHERE state = 'missed' AND job <> '_scheduler_watermark'
			ORDER BY due_at ASC, job ASC`)
		if err != nil {
			return fmt.Errorf("reports: query missed schedules for brief: %w", err)
		}
		defer func() { _ = msRows.Close() }()
		for msRows.Next() {
			var item BriefMissedScheduleItem
			if err := msRows.Scan(&item.Job, &item.DueAt); err != nil {
				return err
			}
			payload.MissedSchedules = append(payload.MissedSchedules, item)
		}
		if err := msRows.Err(); err != nil {
			return err
		}
		meta.MissedSchedules = append([]BriefMissedScheduleItem(nil), payload.MissedSchedules...)

		// 7. Open alerts (read-only SELECT from table `alert`).
		alRows, err := r.QueryContext(ctx, `
			SELECT severity, kind
			FROM alert
			WHERE resolved_at IS NULL
			ORDER BY created_at DESC, id ASC`)
		if err != nil {
			return fmt.Errorf("reports: query open alerts for brief: %w", err)
		}
		defer func() { _ = alRows.Close() }()
		kindSeen := make(map[string]struct{})
		for alRows.Next() {
			var sev, kind string
			if err := alRows.Scan(&sev, &kind); err != nil {
				return err
			}
			payload.OpenAlerts.Open++
			switch sev {
			case "critical":
				payload.OpenAlerts.Critical++
			case "warning":
				payload.OpenAlerts.Warning++
			default:
				payload.OpenAlerts.Info++
			}
			if _, ok := kindSeen[kind]; !ok {
				kindSeen[kind] = struct{}{}
				payload.OpenAlerts.Kinds = append(payload.OpenAlerts.Kinds, kind)
			}
		}
		if err := alRows.Err(); err != nil {
			return err
		}

		// 8. Pull requests on shared threads.
		prRows, err := r.QueryContext(ctx, `
			SELECT COALESCE(pr.repository_id, ''), COALESCE(pr.number, 0), COALESCE(pr.thread_id, ''),
			       COALESCE(pr.state, ''), COALESCE(pr.review_check, '')
			FROM pr_record pr
			INNER JOIN thread t ON t.id = pr.thread_id
			WHERE t.visibility = 'shared'
			ORDER BY pr.repository_id ASC, pr.number ASC`)
		if err != nil {
			return fmt.Errorf("reports: query shared PRs for brief: %w", err)
		}
		defer func() { _ = prRows.Close() }()
		for prRows.Next() {
			var item PRInputItem
			if err := prRows.Scan(&item.RepositoryID, &item.Number, &item.ThreadID, &item.State, &item.ReviewCheck); err != nil {
				return err
			}
			payload.PullRequests = append(payload.PullRequests, item)
		}
		if err := prRows.Err(); err != nil {
			return err
		}

		// 9. Decisions on shared threads in lookback window (NO `who`).
		decRows, err := r.QueryContext(ctx, `
			SELECT d.id, COALESCE(d.thread_id, ''), COALESCE(d.what, ''), COALESCE(d.why, ''), COALESCE(d.at, 0)
			FROM decision d
			INNER JOIN thread t ON t.id = d.thread_id
			WHERE t.visibility = 'shared' AND d.at >= ? AND d.at < ?
			ORDER BY d.at ASC, d.id ASC`, fromStartMs, dayEndMs)
		if err != nil {
			return fmt.Errorf("reports: query shared decisions for brief: %w", err)
		}
		defer func() { _ = decRows.Close() }()
		for decRows.Next() {
			var item DecisionInputItem
			if err := decRows.Scan(&item.DecisionID, &item.ThreadID, &item.What, &item.Why, &item.At); err != nil {
				return err
			}
			item.What = b.filter.FilterText(item.What)
			item.Why = b.filter.FilterText(item.Why)
			payload.Decisions = append(payload.Decisions, item)
		}
		if err := decRows.Err(); err != nil {
			return err
		}

		// 10. Daily log entries in [fromDay, day].
		dlRows, err := r.QueryContext(ctx, `
			SELECT id, COALESCE(day, ''), COALESCE(kind, ''), COALESCE(ref, ''), COALESCE(body, '')
			FROM daily_log_entry
			WHERE day >= ? AND day <= ?
			ORDER BY day ASC, id ASC`, fromDay, day)
		if err != nil {
			return fmt.Errorf("reports: query daily_log_entry for brief: %w", err)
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

		// 11. P4 deterministic stale-work items (shared threads, PRs, work orders; zero model calls).
		staleItems, err := queryStaleWorkSQL(ctx, r, asOf, DefaultStaleThreshold, "", b.filter)
		if err != nil {
			return err
		}
		payload.StaleWork = staleItems

		// Assemble sorted project summaries.
		projIDs := make([]string, 0, len(projMap))
		for id := range projMap {
			projIDs = append(projIDs, id)
		}
		sort.Strings(projIDs)
		for _, id := range projIDs {
			ps := *projMap[id]
			payload.Projects = append(payload.Projects, ps)
			if ps.ActiveThreads > 0 || ps.BuildsPassed > 0 || ps.BuildsFailed > 0 {
				meta.ActiveProjects++
			}
		}
		if meta.ActiveProjects == 0 {
			meta.ActiveProjects = len(payload.Projects)
		}
		return nil
	})
	if err != nil {
		return BuiltInput{}, briefBuildMeta{}, err
	}

	raw, truncated, err := marshalMorningBriefWithinBudget(&payload, inputTokenBudget)
	if err != nil {
		return BuiltInput{}, briefBuildMeta{}, fmt.Errorf("reports: marshal morning_brief input: %w", err)
	}

	return BuiltInput{
		Kind:      KindMorningBrief,
		Scope:     "team",
		OrgID:     defaultOrgID,
		Day:       day,
		Truncated: truncated,
		JSON:      raw,
	}, meta, nil
}

func marshalMorningBriefWithinBudget(in *MorningBriefInput, inputTokenBudget int) (json.RawMessage, bool, error) {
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

func (s *Service) resolveBriefChatTargets(ctx context.Context) []string {
	if chatID := firstNonEmpty(s.cfg.BriefFeishuChatID, s.cfg.DefaultFeishuChatID); chatID != "" {
		return []string{chatID}
	}
	var out []string
	_ = s.store.Read(ctx, func(r *store.Reader) error {
		rows, err := r.QueryContext(ctx,
			`SELECT DISTINCT feishu_group_id FROM project WHERE feishu_group_id IS NOT NULL AND feishu_group_id != '' ORDER BY feishu_group_id ASC`,
		)
		if err != nil {
			return err
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			var fg string
			if err := rows.Scan(&fg); err == nil && strings.TrimSpace(fg) != "" {
				out = append(out, strings.TrimSpace(fg))
			}
		}
		return rows.Err()
	})
	return out
}

func (s *Service) planFeishuCardTx(
	ctx context.Context,
	w *store.Writer,
	originID, receiveIDType, receiveID string,
	card feishu.Card,
	locale feishu.Locale,
	idemKey string,
) (string, error) {
	// Re-filter card JSON through OutputFilter so no secret/token/internal host ever leaves guildd.
	cleanCardJSON, err := card.MarshalFilteredJSON(s.filter)
	if err != nil {
		return "", err
	}
	var cleanCard feishu.Card
	if err := json.Unmarshal(cleanCardJSON, &cleanCard); err != nil {
		return "", fmt.Errorf("reports: decode filtered feishu card: %w", err)
	}
	payload, err := json.Marshal(feishu.OutboxMessagePayload{
		ReceiveIDType: receiveIDType,
		ReceiveID:     receiveID,
		MsgType:       "interactive",
		Card:          &cleanCard,
		Locale:        feishu.NormalizeLocale(string(locale)),
	})
	if err != nil {
		return "", fmt.Errorf("reports: marshal feishu card payload: %w", err)
	}
	targetPrefix := "chat:"
	if receiveIDType == "open_id" || receiveIDType == "union_id" || receiveIDType == "user_id" {
		targetPrefix = "user:"
	}
	se, err := s.deps.Outbox.PlanTx(ctx, w, outbox.PlanRequest{
		OriginKind:  "report",
		OriginID:    originID,
		InitiatorID: SystemActorID,
		Kind:        outbox.KindFeishuMessagePost,
		Target:      targetPrefix + receiveID,
		IdemKey:     idemKey,
		Payload:     payload,
		Notice:      true,
	})
	if err != nil {
		return "", err
	}
	return se.ID, nil
}

func loadRouteDisplayMaps(ctx context.Context, r *store.Reader) (nodeNames map[string]string, runnerNames map[string]string, err error) {
	nodeNames = make(map[string]string)
	runnerNames = make(map[string]string)

	nRows, err := r.QueryContext(ctx, `SELECT id, name FROM build_nodes`)
	if err != nil {
		return nil, nil, fmt.Errorf("reports: load build_nodes names: %w", err)
	}
	defer func() { _ = nRows.Close() }()
	for nRows.Next() {
		var id, name string
		if err := nRows.Scan(&id, &name); err != nil {
			return nil, nil, err
		}
		nodeNames[id] = name
		nodeNames[name] = name
	}
	if err := nRows.Err(); err != nil {
		return nil, nil, err
	}

	cRows, err := r.QueryContext(ctx, `SELECT id, name FROM cloud_runner`)
	if err != nil {
		return nil, nil, fmt.Errorf("reports: load cloud_runner names: %w", err)
	}
	defer func() { _ = cRows.Close() }()
	for cRows.Next() {
		var id, name string
		if err := cRows.Scan(&id, &name); err != nil {
			return nil, nil, err
		}
		runnerNames[id] = name
		runnerNames[name] = name
	}
	if err := cRows.Err(); err != nil {
		return nil, nil, err
	}
	return nodeNames, runnerNames, nil
}

// formatRouteDisplay normalizes stored build_job.route / node_id into canonical display labels:
// "hub", "window", "node: <name>", and V6 "cloud: <runner name>".
func formatRouteDisplay(route, nodeID string, nodeNames, runnerNames map[string]string) string {
	r := strings.TrimSpace(route)
	if r == "" {
		if strings.TrimSpace(nodeID) != "" {
			r = "node:" + strings.TrimSpace(nodeID)
		} else {
			return "hub"
		}
	}
	low := strings.ToLower(r)
	switch {
	case low == "hub":
		return "hub"
	case low == "window":
		return "window"
	case strings.HasPrefix(low, "cloud:"):
		rawRef := strings.TrimSpace(r[len("cloud:"):])
		if name, ok := runnerNames[rawRef]; ok && name != "" {
			return "cloud: " + name
		}
		return "cloud: " + rawRef
	case strings.HasPrefix(low, "node:"):
		rawRef := strings.TrimSpace(r[len("node:"):])
		if name, ok := nodeNames[rawRef]; ok && name != "" {
			return "node: " + name
		}
		return "node: " + rawRef
	default:
		return r
	}
}
