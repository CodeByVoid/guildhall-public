package reports

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/oklog/ulid/v2"

	"github.com/CodeByVoid/guildhall/backend/internal/feishu"
	"github.com/CodeByVoid/guildhall/backend/internal/policy"
	"github.com/CodeByVoid/guildhall/backend/internal/scheduler"
	"github.com/CodeByVoid/guildhall/backend/internal/store"
)

// LeadReportProjectRollup summarizes one project's shared-only activity for the 18:00 lead report.
type LeadReportProjectRollup struct {
	ProjectID     string `json:"project_id"`
	Name          string `json:"name"`
	Stage         string `json:"stage"`
	ActiveThreads int    `json:"active_threads"`
	TurnsToday    int    `json:"turns_today"`
	BuildsPassed  int    `json:"builds_passed"`
	BuildsFailed  int    `json:"builds_failed"`
	OpenPRs       int    `json:"open_prs"`
	MergedPRs     int    `json:"merged_prs"`
	SpendMicro    int64  `json:"spend_micro"`
}

// LeadReportDepartmentRollup summarizes one department's shared-only rollup without member identities.
type LeadReportDepartmentRollup struct {
	DepartmentID  string   `json:"department_id"`
	ActiveMembers int      `json:"active_members"`
	ProjectIDs    []string `json:"project_ids"`
	TurnsToday    int      `json:"turns_today"`
	BuildsToday   int      `json:"builds_today"`
	FailedBuilds  int      `json:"failed_builds"`
}

// DailyLeadReportInput is the deterministic, sender-free, private-thread-excluded input JSON for
// the 18:00 workday lead report (Master Plan 16.1, WP-201).
type DailyLeadReportInput struct {
	ReportKind   ReportKind                   `json:"report_kind"`
	Date         string                       `json:"date"`
	Scope        string                       `json:"scope"`
	ProjectID    string                       `json:"project_id,omitempty"`
	ProjectName  string                       `json:"project_name,omitempty"`
	DepartmentID string                       `json:"department_id,omitempty"`
	Projects     []LeadReportProjectRollup    `json:"projects"`
	Departments  []LeadReportDepartmentRollup `json:"departments,omitempty"`
	Threads      []ThreadInputMeta            `json:"shared_threads"`
	BuildJobs    []BuildJobInputItem          `json:"build_jobs"`
	PullRequests []PRInputItem                `json:"pull_requests"`
	Decisions    []DecisionInputItem          `json:"decisions"`
	DailyLog     []DailyLogInputItem          `json:"daily_log"`
	Truncated    bool                         `json:"truncated,omitempty"`
}

// DailyLeadReportHandler returns a scheduler.Handler for the 18:00 daily lead report.
func (s *Service) DailyLeadReportHandler() scheduler.Handler {
	return func(ctx context.Context, rc scheduler.RunContext) error {
		at := rc.DueAt
		if at.IsZero() {
			at = s.clock.Now()
		}
		res, err := s.RunDailyLeadReport(ctx, at, RunOptions{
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

// Report1800Handler returns the combined Master Plan 16.1 `scheduler.JobReport1800` handler:
// executes BOTH P1 evening handoff thread notes on active shared threads (WP-129) AND the 18:00
// daily lead report rollups (WP-201).
func (s *Service) Report1800Handler() scheduler.Handler {
	return func(ctx context.Context, rc scheduler.RunContext) error {
		at := rc.DueAt
		if at.IsZero() {
			at = s.clock.Now()
		}
		opts := RunOptions{
			WaitForGate: !rc.Manual,
			DueAt:       at.UTC().UnixMilli(),
			Force:       rc.Manual,
		}
		var firstErr error
		handoffRes, herr := s.RunEveningHandoff(ctx, at, opts)
		if herr != nil {
			firstErr = herr
		} else {
			for _, it := range handoffRes.Items {
				if it.Err != nil && firstErr == nil {
					firstErr = it.Err
				}
			}
		}

		leadRes, lerr := s.RunDailyLeadReport(ctx, at, opts)
		if lerr != nil && firstErr == nil {
			firstErr = lerr
		} else {
			for _, it := range leadRes.Items {
				if it.Err != nil && firstErr == nil {
					firstErr = it.Err
				}
			}
		}
		return firstErr
	}
}

// RegisterSchedulerHandlers wires all WP-201 & WP-202 scheduled report handlers onto sched:
//   - `scheduler.JobStaleDetector` (07:45 workdays) -> StaleDetectorHandler (P4, zero model calls)
//   - `scheduler.JobDailyUpdates`  (08:05 workdays) -> DailyUpdatesHandler
//   - `scheduler.JobMorningBrief`  (08:30 workdays) -> MorningBriefHandler
//   - `scheduler.JobReport1800`    (18:00 workdays) -> Report1800Handler (P1 handoff + 18:00 lead report)
//   - `scheduler.JobWeeklyReport`  (Friday 17:00)   -> WeeklyReportHandler
func (s *Service) RegisterSchedulerHandlers(sched *scheduler.Scheduler) error {
	if sched == nil {
		return errInvalidArgument("scheduler is required")
	}
	if err := sched.RegisterHandler(scheduler.JobStaleDetector, s.StaleDetectorHandler()); err != nil {
		return fmt.Errorf("reports: register %s: %w", scheduler.JobStaleDetector, err)
	}
	if err := sched.RegisterHandler(scheduler.JobDailyUpdates, s.DailyUpdatesHandler()); err != nil {
		return fmt.Errorf("reports: register %s: %w", scheduler.JobDailyUpdates, err)
	}
	if err := sched.RegisterHandler(scheduler.JobMorningBrief, s.MorningBriefHandler()); err != nil {
		return fmt.Errorf("reports: register %s: %w", scheduler.JobMorningBrief, err)
	}
	if err := sched.RegisterHandler(scheduler.JobReport1800, s.Report1800Handler()); err != nil {
		return fmt.Errorf("reports: register %s: %w", scheduler.JobReport1800, err)
	}
	if err := sched.RegisterHandler(scheduler.JobWeeklyReport, s.WeeklyReportHandler()); err != nil {
		return fmt.Errorf("reports: register %s: %w", scheduler.JobWeeklyReport, err)
	}
	s.deps.Scheduler = sched
	return nil
}

// RunDailyLeadReport generates the 18:00 daily project/department/team rollup reports for leads,
// department leads, executives, and admins. Strictly excludes private threads and sender identity
// from reporter inputs; persists `daily_summary` rows, emits stream notifications to eligible leads
// (resolved via policy.Engine), and plans bilingual Feishu report cards via outbox.
func (s *Service) RunDailyLeadReport(ctx context.Context, at time.Time, opts RunOptions) (DailyLeadReportBatchResult, error) {
	if at.IsZero() {
		at = s.clock.Now()
	}
	day := at.In(s.cfg.Location).Format("2006-01-02")
	batch := DailyLeadReportBatchResult{
		Day:       day,
		Triggered: at.UTC().UnixMilli(),
	}

	if s.deps.KillSwitch != nil && s.deps.KillSwitch(ctx, "") {
		err := errKillSwitch("all")
		s.metrics.IncRun(KindDailySummary, ResultBlocked)
		s.recordAuditStandalone(ctx, AuditEvent{
			Actor:  SystemActorID,
			Action: "report.blocked",
			Target: "daily_lead_report:" + day,
			Details: map[string]any{
				"kind":   string(KindDailySummary),
				"day":    day,
				"reason": err.Error(),
			},
		})
		return batch, err
	}

	tmpl, err := s.templates.Get(KindDailySummary, s.cfg.TokenCaps[KindDailySummary])
	if err != nil {
		return batch, err
	}

	// Build target scopes: org-wide "team" rollup + one per active project.
	type reportTarget struct {
		scope        string
		projectID    string
		departmentID string
	}
	targets := []reportTarget{{scope: "team"}}

	projIDs, err := s.listProjectIDs(ctx)
	if err != nil {
		return batch, err
	}
	for _, pid := range projIDs {
		targets = append(targets, reportTarget{
			scope:     "project:" + pid,
			projectID: pid,
		})
	}

	batch.Items = make([]DailyLeadReportItem, 0, len(targets))
	for _, tgt := range targets {
		item := s.runDailyLeadReportForScope(ctx, tgt.scope, tgt.projectID, tgt.departmentID, day, tmpl.InputTokenBudget, opts)
		batch.Items = append(batch.Items, item)
	}
	return batch, nil
}

func (s *Service) runDailyLeadReportForScope(
	ctx context.Context,
	scope, projectID, departmentID, day string,
	inputTokenBudget int,
	opts RunOptions,
) DailyLeadReportItem {
	item := DailyLeadReportItem{
		Scope:        scope,
		ProjectID:    projectID,
		DepartmentID: departmentID,
	}

	if !opts.Force {
		existing, err := s.GetReport(ctx, KindDailySummary, scope, day)
		if err == nil && existing.State == StateReady {
			item.Report = existing
			item.Skipped = true
			item.SkipReason = "already_published_today"
			s.metrics.IncRun(KindDailySummary, ResultSkipped)
			return item
		}
	}

	in, metricsLines, err := s.builder.BuildDailyLeadReportInput(ctx, projectID, departmentID, day, inputTokenBudget)
	if err != nil {
		item.Err = err
		return item
	}

	execRes, err := s.executeReportRun(ctx, in, opts)
	if err != nil {
		item.Err = err
		return item
	}

	nowMs := s.clock.Now().UTC().UnixMilli()
	reportID := "rpt_" + ulid.Make().String()
	draft := *execRes.Draft.DailySummary

	env := StoredReportEnvelope{
		SchemaID:        execRes.Draft.SchemaID,
		TemplateVersion: execRes.Template.Version,
		UpdatedAt:       nowMs,
		UpdatedBy:       ReporterActorID,
		ProjectID:       projectID,
		DepartmentID:    departmentID,
		Structured:      execRes.Draft.CanonicalJSON,
		RenderedText:    execRes.Draft.RenderedText,
		Attempts:        execRes.Attempts,
	}
	envJSON, err := json.Marshal(env)
	if err != nil {
		item.Err = fmt.Errorf("reports: marshal daily_summary envelope: %w", err)
		return item
	}

	scopeLabel := firstNonEmpty(in.ProjectName, departmentID, "Team")
	card := feishu.RenderReportCard(s.cfg.CardLocale, s.cfg.DeepLinks, feishu.ReportCardData{
		ReportID:     reportID,
		Kind:         "daily",
		Scope:        scopeLabel,
		Period:       day,
		Summary:      draft.Summary,
		MetricsLines: metricsLines,
	})

	var chatID string
	if projectID != "" {
		chatID = firstNonEmpty(in.FeishuGroupID, s.cfg.LeadFeishuChatID, s.cfg.DefaultFeishuChatID)
	} else {
		chatID = firstNonEmpty(s.cfg.LeadFeishuChatID, s.cfg.DefaultFeishuChatID)
	}

	leadRecipients := s.resolveLeadNotificationRecipients(ctx, projectID, departmentID)
	var outboxID string

	err = s.store.Tx(ctx, func(w *store.Writer) error {
		if _, err := w.ExecContext(ctx,
			`INSERT INTO report (id, kind, scope, day, state, body, run_id) VALUES (?, ?, ?, ?, ?, ?, ?)`,
			reportID, string(KindDailySummary), scope, day, string(StateReady), string(envJSON), execRes.RunID,
		); err != nil {
			return fmt.Errorf("reports: insert daily_summary report: %w", err)
		}

		if err := appendTeamChangedTx(ctx, w, day, ""); err != nil {
			return err
		}

		for _, mid := range leadRecipients {
			if err := appendNotificationTx(
				ctx, w, mid,
				"daily_report", reportID, "report.kind.daily",
				"report/"+reportID,
				map[string]string{"date": day, "scope": scope},
				nowMs,
			); err != nil {
				return err
			}
		}

		if s.deps.Outbox != nil && chatID != "" {
			idemKey := fmt.Sprintf("daily_summary:%s:%s", scope, day)
			if opts.Force {
				idemKey += ":" + reportID
			}
			seID, perr := s.planFeishuCardTx(ctx, w, reportID, "chat_id", chatID, card, s.cfg.CardLocale, idemKey)
			if perr != nil {
				return fmt.Errorf("reports: plan daily_summary card outbox: %w", perr)
			}
			outboxID = seID
		}

		return s.recordAuditTx(ctx, w, AuditEvent{
			Actor:  SystemActorID,
			Action: "report.published",
			Target: reportID,
			Details: map[string]any{
				"kind":          string(KindDailySummary),
				"scope":         scope,
				"project_id":    projectID,
				"department_id": departmentID,
				"day":           day,
				"run_id":        execRes.RunID,
				"outbox_id":     outboxID,
				"recipients":    len(leadRecipients),
				"attempts":      execRes.Attempts,
			},
		})
	})
	if err != nil {
		item.Err = err
		return item
	}

	item.Report = ReportRecord{
		ID:          reportID,
		Kind:        KindDailySummary,
		Scope:       scope,
		Day:         day,
		State:       StateReady,
		Body:        string(envJSON),
		Markdown:    execRes.Draft.RenderedText,
		RunID:       execRes.RunID,
		GeneratedAt: nowMs,
	}
	item.Draft = &draft
	item.OutboxID = outboxID
	return item
}

// BuildDailyLeadReportInput builds the deterministic, sender-free, private-thread-excluded input
// JSON for an 18:00 lead rollup report.
func (b *InputBuilder) BuildDailyLeadReportInput(
	ctx context.Context,
	projectID, departmentID, day string,
	inputTokenBudget int,
) (BuiltInput, []string, error) {
	projectID = strings.TrimSpace(projectID)
	departmentID = strings.TrimSpace(departmentID)
	dayStartMs, dayEndMs, err := b.dayBoundsMs(day)
	if err != nil {
		return BuiltInput{}, nil, err
	}

	scope := "team"
	if projectID != "" {
		scope = "project:" + projectID
	} else if departmentID != "" {
		scope = "department:" + departmentID
	}

	payload := DailyLeadReportInput{
		ReportKind:   KindDailySummary,
		Date:         day,
		Scope:        scope,
		ProjectID:    projectID,
		DepartmentID: departmentID,
		Projects:     []LeadReportProjectRollup{},
		Threads:      []ThreadInputMeta{},
		BuildJobs:    []BuildJobInputItem{},
		PullRequests: []PRInputItem{},
		Decisions:    []DecisionInputItem{},
		DailyLog:     []DailyLogInputItem{},
	}

	var (
		orgID         string
		projectName   string
		feishuGroupID string
		metricsLines  []string
	)

	err = b.store.Read(ctx, func(r *store.Reader) error {
		// 1. Projects in scope.
		projRollups := make(map[string]*LeadReportProjectRollup)
		pQ := `SELECT id, org_id, name, stage, COALESCE(feishu_group_id, '') FROM project`
		var pArgs []any
		if projectID != "" {
			pQ += ` WHERE id = ?`
			pArgs = append(pArgs, projectID)
		}
		pQ += ` ORDER BY id ASC`
		pRows, err := r.QueryContext(ctx, pQ, pArgs...)
		if err != nil {
			return fmt.Errorf("reports: query projects for lead report: %w", err)
		}
		defer func() { _ = pRows.Close() }()
		for pRows.Next() {
			var pr LeadReportProjectRollup
			var org, fg string
			if err := pRows.Scan(&pr.ProjectID, &org, &pr.Name, &pr.Stage, &fg); err != nil {
				return err
			}
			pr.Name = b.filter.FilterText(pr.Name)
			if orgID == "" && org != "" {
				orgID = org
			}
			if projectID != "" && pr.ProjectID == projectID {
				projectName = pr.Name
				feishuGroupID = fg
				payload.ProjectName = projectName
			}
			cp := pr
			projRollups[pr.ProjectID] = &cp
		}
		if err := pRows.Err(); err != nil {
			return err
		}

		// 2. Shared threads ONLY (visibility = 'shared') active today.
		thQ := `
			SELECT t.id, COALESCE(t.project_id, ''), COALESCE(p.name, ''),
			       COALESCE(t.title, ''), t.status, COALESCE(t.branch, ''),
			       COALESCE(t.repository_id, ''), t.last_seq, COALESCE(t.updated_at, 0)
			FROM thread t
			LEFT JOIN project p ON p.id = t.project_id
			WHERE t.visibility = 'shared'
			  AND (
			      (t.updated_at >= ? AND t.updated_at < ?)
			      OR EXISTS (
			          SELECT 1 FROM turn tr WHERE tr.thread_id = t.id
			            AND ((tr.started_at >= ? AND tr.started_at < ?) OR (tr.ended_at >= ? AND tr.ended_at < ?))
			      )
			  )`
		thArgs := []any{dayStartMs, dayEndMs, dayStartMs, dayEndMs, dayStartMs, dayEndMs}
		if projectID != "" {
			thQ += ` AND t.project_id = ?`
			thArgs = append(thArgs, projectID)
		}
		thQ += ` ORDER BY t.updated_at DESC, t.id ASC`
		thRows, err := r.QueryContext(ctx, thQ, thArgs...)
		if err != nil {
			return fmt.Errorf("reports: query shared threads for lead report: %w", err)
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
			payload.Threads = append(payload.Threads, tm)
			if pr, ok := projRollups[tm.ProjectID]; ok {
				pr.ActiveThreads++
			}
		}
		if err := thRows.Err(); err != nil {
			return err
		}

		// 3. Shared-thread turn counts per project today.
		trQ := `
			SELECT COALESCE(t.project_id, ''), COUNT(*)
			FROM turn tr
			INNER JOIN thread t ON t.id = tr.thread_id
			WHERE t.visibility = 'shared'
			  AND tr.started_at >= ? AND tr.started_at < ?`
		trArgs := []any{dayStartMs, dayEndMs}
		if projectID != "" {
			trQ += ` AND t.project_id = ?`
			trArgs = append(trArgs, projectID)
		}
		trQ += ` GROUP BY t.project_id`
		trRows, err := r.QueryContext(ctx, trQ, trArgs...)
		if err != nil {
			return fmt.Errorf("reports: count turns for lead report: %w", err)
		}
		defer func() { _ = trRows.Close() }()
		totalTurns := 0
		for trRows.Next() {
			var pid string
			var cnt int
			if err := trRows.Scan(&pid, &cnt); err != nil {
				return err
			}
			totalTurns += cnt
			if pr, ok := projRollups[pid]; ok {
				pr.TurnsToday += cnt
			}
		}
		if err := trRows.Err(); err != nil {
			return err
		}

		// 4. Shared/project build jobs today.
		nodeNames, runnerNames, err := loadRouteDisplayMaps(ctx, r)
		if err != nil {
			return err
		}
		bjQ := `
			SELECT bj.id, COALESCE(bj.project_id, ''), bj.kind, bj.state,
			       COALESCE(bj.resource_class, 'standard'), COALESCE(bj.route, ''),
			       bj.exit_code, COALESCE(bj.summary, ''), COALESCE(bj.end_reason, ''),
			       bj.enqueued_at, COALESCE(bj.ended_at, 0)
			FROM build_job bj
			LEFT JOIN thread t ON t.id = bj.thread_id
			WHERE (bj.thread_id IS NULL OR bj.thread_id = '' OR t.visibility = 'shared')
			  AND bj.enqueued_at >= ? AND bj.enqueued_at < ?`
		bjArgs := []any{dayStartMs, dayEndMs}
		if projectID != "" {
			bjQ += ` AND bj.project_id = ?`
			bjArgs = append(bjArgs, projectID)
		}
		bjQ += ` ORDER BY bj.enqueued_at ASC, bj.id ASC`
		bjRows, err := r.QueryContext(ctx, bjQ, bjArgs...)
		if err != nil {
			return fmt.Errorf("reports: query build jobs for lead report: %w", err)
		}
		defer func() { _ = bjRows.Close() }()
		totalPassed, totalFailed := 0, 0
		for bjRows.Next() {
			var item BuildJobInputItem
			var pid string
			var exitCode sql.NullInt64
			if err := bjRows.Scan(&item.JobID, &pid, &item.Kind, &item.State, &item.ResourceClass,
				&item.Route, &exitCode, &item.Summary, &item.EndReason, &item.EnqueuedAt, &item.EndedAt); err != nil {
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
				totalPassed++
				if pr, ok := projRollups[pid]; ok {
					pr.BuildsPassed++
				}
			case "failed":
				totalFailed++
				if pr, ok := projRollups[pid]; ok {
					pr.BuildsFailed++
				}
			}
		}
		if err := bjRows.Err(); err != nil {
			return err
		}

		// 5. Shared-thread spend per project today (never private threads).
		spQ := `
			SELECT COALESCE(t.project_id, ''), COALESCE(SUM(COALESCE(u.cost_micro, 0)), 0)
			FROM usage u
			INNER JOIN turn tr ON tr.id = u.turn_id
			INNER JOIN thread t ON t.id = tr.thread_id
			WHERE t.visibility = 'shared' AND u.at >= ? AND u.at < ?`
		spArgs := []any{dayStartMs, dayEndMs}
		if projectID != "" {
			spQ += ` AND t.project_id = ?`
			spArgs = append(spArgs, projectID)
		}
		spQ += ` GROUP BY t.project_id`
		spRows, err := r.QueryContext(ctx, spQ, spArgs...)
		if err != nil {
			return fmt.Errorf("reports: query spend for lead report: %w", err)
		}
		defer func() { _ = spRows.Close() }()
		for spRows.Next() {
			var pid string
			var spend int64
			if err := spRows.Scan(&pid, &spend); err != nil {
				return err
			}
			if pr, ok := projRollups[pid]; ok {
				pr.SpendMicro += spend
			}
		}
		if err := spRows.Err(); err != nil {
			return err
		}

		// 6. PRs on shared threads.
		prQ := `
			SELECT COALESCE(pr.repository_id, ''), COALESCE(pr.number, 0), COALESCE(pr.thread_id, ''),
			       COALESCE(t.project_id, ''), COALESCE(pr.state, ''), COALESCE(pr.review_check, '')
			FROM pr_record pr
			INNER JOIN thread t ON t.id = pr.thread_id
			WHERE t.visibility = 'shared'`
		var prArgs []any
		if projectID != "" {
			prQ += ` AND t.project_id = ?`
			prArgs = append(prArgs, projectID)
		}
		prQ += ` ORDER BY pr.repository_id ASC, pr.number ASC`
		prRows, err := r.QueryContext(ctx, prQ, prArgs...)
		if err != nil {
			return fmt.Errorf("reports: query PRs for lead report: %w", err)
		}
		defer func() { _ = prRows.Close() }()
		for prRows.Next() {
			var item PRInputItem
			var pid string
			if err := prRows.Scan(&item.RepositoryID, &item.Number, &item.ThreadID, &pid, &item.State, &item.ReviewCheck); err != nil {
				return err
			}
			payload.PullRequests = append(payload.PullRequests, item)
			if r, ok := projRollups[pid]; ok {
				switch strings.ToLower(strings.TrimSpace(item.State)) {
				case "open":
					r.OpenPRs++
				case "merged":
					r.MergedPRs++
				}
			}
		}
		if err := prRows.Err(); err != nil {
			return err
		}

		// 7. Decisions pinned on shared threads today (NO `who`).
		decQ := `
			SELECT d.id, COALESCE(d.thread_id, ''), COALESCE(d.what, ''), COALESCE(d.why, ''), COALESCE(d.at, 0)
			FROM decision d
			INNER JOIN thread t ON t.id = d.thread_id
			WHERE t.visibility = 'shared' AND d.at >= ? AND d.at < ?`
		decArgs := []any{dayStartMs, dayEndMs}
		if projectID != "" {
			decQ += ` AND t.project_id = ?`
			decArgs = append(decArgs, projectID)
		}
		decQ += ` ORDER BY d.at ASC, d.id ASC`
		dRows, err := r.QueryContext(ctx, decQ, decArgs...)
		if err != nil {
			return fmt.Errorf("reports: query decisions for lead report: %w", err)
		}
		defer func() { _ = dRows.Close() }()
		for dRows.Next() {
			var item DecisionInputItem
			if err := dRows.Scan(&item.DecisionID, &item.ThreadID, &item.What, &item.Why, &item.At); err != nil {
				return err
			}
			item.What = b.filter.FilterText(item.What)
			item.Why = b.filter.FilterText(item.Why)
			payload.Decisions = append(payload.Decisions, item)
		}
		if err := dRows.Err(); err != nil {
			return err
		}

		// 8. Daily log entries for today.
		dlQ := `SELECT id, COALESCE(day, ''), COALESCE(kind, ''), COALESCE(ref, ''), COALESCE(body, '')
		        FROM daily_log_entry WHERE day = ?`
		dlArgs := []any{day}
		if projectID != "" {
			dlQ += ` AND project_id = ?`
			dlArgs = append(dlArgs, projectID)
		}
		dlQ += ` ORDER BY id ASC`
		dlRows, err := r.QueryContext(ctx, dlQ, dlArgs...)
		if err != nil {
			return fmt.Errorf("reports: query daily_log_entry for lead report: %w", err)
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

		// 9. Department rollups (team scope; sender-free counts only!).
		if projectID == "" {
			deptRows, derr := r.QueryContext(ctx, `
				SELECT COALESCE(m.department_id, ''), COUNT(DISTINCT m.id)
				FROM member m
				WHERE m.status = 'active' AND COALESCE(m.department_id, '') != ''
				GROUP BY m.department_id
				ORDER BY m.department_id ASC`)
			if derr != nil {
				return fmt.Errorf("reports: query department rollups: %w", derr)
			}
			defer func() { _ = deptRows.Close() }()
			for deptRows.Next() {
				var dr LeadReportDepartmentRollup
				if err := deptRows.Scan(&dr.DepartmentID, &dr.ActiveMembers); err != nil {
					return err
				}
				if departmentID != "" && dr.DepartmentID != departmentID {
					continue
				}
				// Shared-only turns & builds initiated by members in this department.
				_ = r.QueryRowContext(ctx, `
					SELECT COUNT(*)
					FROM turn tr
					INNER JOIN thread t ON t.id = tr.thread_id
					INNER JOIN member m ON m.id = tr.initiator_id
					WHERE t.visibility = 'shared' AND m.department_id = ?
					  AND tr.started_at >= ? AND tr.started_at < ?`,
					dr.DepartmentID, dayStartMs, dayEndMs,
				).Scan(&dr.TurnsToday)
				_ = r.QueryRowContext(ctx, `
					SELECT COUNT(*), COALESCE(SUM(CASE WHEN LOWER(bj.state) = 'failed' THEN 1 ELSE 0 END), 0)
					FROM build_job bj
					LEFT JOIN thread t ON t.id = bj.thread_id
					INNER JOIN member m ON m.id = bj.initiator_id
					WHERE (bj.thread_id IS NULL OR bj.thread_id = '' OR t.visibility = 'shared')
					  AND m.department_id = ? AND bj.enqueued_at >= ? AND bj.enqueued_at < ?`,
					dr.DepartmentID, dayStartMs, dayEndMs,
				).Scan(&dr.BuildsToday, &dr.FailedBuilds)

				dpRows, _ := r.QueryContext(ctx, `
					SELECT DISTINCT pm.project_id
					FROM project_member pm
					INNER JOIN member m ON m.id = pm.member_id
					WHERE m.department_id = ?
					ORDER BY pm.project_id ASC`, dr.DepartmentID)
				if dpRows != nil {
					for dpRows.Next() {
						var pid string
						if dpRows.Scan(&pid) == nil {
							dr.ProjectIDs = append(dr.ProjectIDs, pid)
						}
					}
					_ = dpRows.Close()
				}
				payload.Departments = append(payload.Departments, dr)
			}
			if err := deptRows.Err(); err != nil {
				return err
			}
		}

		pIDs := make([]string, 0, len(projRollups))
		for id := range projRollups {
			pIDs = append(pIDs, id)
		}
		sort.Strings(pIDs)
		for _, id := range pIDs {
			payload.Projects = append(payload.Projects, *projRollups[id])
		}

		metricsLines = []string{
			fmt.Sprintf("Shared threads active: %d", len(payload.Threads)),
			fmt.Sprintf("Turns: %d", totalTurns),
			fmt.Sprintf("Builds: %d passed · %d failed", totalPassed, totalFailed),
		}
		if len(payload.Departments) > 0 {
			metricsLines = append(metricsLines, fmt.Sprintf("Departments reported: %d", len(payload.Departments)))
		}
		return nil
	})
	if err != nil {
		return BuiltInput{}, nil, err
	}

	raw, truncated, err := marshalDailyLeadWithinBudget(&payload, inputTokenBudget)
	if err != nil {
		return BuiltInput{}, nil, fmt.Errorf("reports: marshal daily_lead input: %w", err)
	}

	return BuiltInput{
		Kind:          KindDailySummary,
		Scope:         scope,
		ProjectID:     projectID,
		ProjectName:   projectName,
		OrgID:         orgID,
		FeishuGroupID: feishuGroupID,
		Day:           day,
		Truncated:     truncated,
		JSON:          raw,
	}, metricsLines, nil
}

func marshalDailyLeadWithinBudget(in *DailyLeadReportInput, inputTokenBudget int) (json.RawMessage, bool, error) {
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

func (s *Service) listProjectIDs(ctx context.Context) ([]string, error) {
	var ids []string
	err := s.store.Read(ctx, func(r *store.Reader) error {
		rows, err := r.QueryContext(ctx, `SELECT id FROM project ORDER BY id ASC`)
		if err != nil {
			return fmt.Errorf("reports: list projects: %w", err)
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

// resolveLeadNotificationRecipients finds active leads/dept_leads/executives/admins authorized
// for the report's scope strictly via policy.Engine (NEVER reading `role_grant` directly, AGENTS.md §4).
func (s *Service) resolveLeadNotificationRecipients(ctx context.Context, projectID, departmentID string) []string {
	if s.deps.Policy == nil {
		return nil
	}
	activeIDs, err := s.listActiveMemberIDs(ctx)
	if err != nil {
		return nil
	}
	target := policy.Target{Scope: policy.ScopeAll}
	if projectID != "" {
		target = policy.Target{Scope: "project:" + projectID, ProjectID: projectID}
	} else if departmentID != "" {
		target = policy.Target{Scope: "department:" + departmentID, DepartmentID: departmentID}
	}

	var out []string
	for _, mid := range activeIDs {
		actor, lerr := s.deps.Policy.LoadActor(ctx, mid)
		if lerr != nil {
			continue
		}
		dec := s.deps.Policy.Evaluate(ctx, policy.Request{
			Actors: []policy.Actor{actor},
			Action: "dashboard.team",
			Target: target,
		})
		if policyAllowsTeamRead(dec) {
			out = append(out, mid)
		}
	}
	return out
}
