package reports

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"sort"
	"strings"
	"time"

	"github.com/oklog/ulid/v2"

	"github.com/CodeByVoid/guildhall/backend/internal/feishu"
	"github.com/CodeByVoid/guildhall/backend/internal/scheduler"
	"github.com/CodeByVoid/guildhall/backend/internal/store"
)

// WeeklyReportInput is the deterministic, sender-free, private-thread-excluded input JSON
// passed to the Friday 17:00 Hermes `reporter` run (`KindWeeklySummary`, Master Plan 16.1, C26, WP-201).
type WeeklyReportInput struct {
	ReportKind    ReportKind          `json:"report_kind"`
	Week          string              `json:"week"`
	FromDay       string              `json:"from_day"`
	ToDay         string              `json:"to_day"`
	ProjectID     string              `json:"project_id,omitempty"`
	ProjectName   string              `json:"project_name,omitempty"`
	SharedThreads []ThreadInputMeta   `json:"shared_threads"`
	BuildJobs     []BuildJobInputItem `json:"build_jobs"`
	PullRequests  []PRInputItem       `json:"pull_requests"`
	Decisions     []DecisionInputItem `json:"decisions"`
	DailyLog      []DailyLogInputItem `json:"daily_log"`
	OpsSummary    WeeklyOpsSummary    `json:"ops_summary"`
	Truncated     bool                `json:"truncated,omitempty"`
}

// WeeklyReportHandler returns a scheduler.Handler wired onto `scheduler.JobWeeklyReport`
// (Friday 17:00 hub local time, Master Plan 16.1, 2.1 P5, C20, WP-201).
func (s *Service) WeeklyReportHandler() scheduler.Handler {
	return func(ctx context.Context, rc scheduler.RunContext) error {
		at := rc.DueAt
		if at.IsZero() {
			at = s.clock.Now()
		}
		_, err := s.RunWeeklyReport(ctx, at, "", RunOptions{
			WaitForGate: !rc.Manual,
			DueAt:       at.UTC().UnixMilli(),
			Force:       rc.Manual,
		})
		return err
	}
}

// RunWeeklyReport executes the Friday 17:00 P5 weekly report (V5 + V6 complete):
//   - Computes all V5 + V6 operational metrics deterministically from SQLite without a model:
//     queue wait p50/p95, per-route counts (`hub`, `node: <name>`, `cloud: <runner name>`, `window`),
//     nodes used, heavy-window runs with dynamically configured exclusive-window times (never hardcoded),
//     swap-wear warnings, 30-day credential expiries, alerts by severity + median ack time +
//     escalated-to-all-admins count, on-duty roster summary, backup target & restore drill status,
//     archive remote status & lag, cloud runner minutes/spend, and crash counts by platform.
//   - Strictly enforces V6 Q6/R50: omits ALL budget lines when every budget is Unlimited (`nil`),
//     and includes budget lines ONLY when an admin has explicitly configured a budget cap.
//   - Strictly excludes private threads (D2) and sender identities from reporter InputJSON.
//   - Persists `weekly_summary`, emits `team.changed`, queues bilingual Feishu report card via outbox,
//     and audits `report.published`.
func (s *Service) RunWeeklyReport(
	ctx context.Context,
	at time.Time,
	projectID string,
	opts RunOptions,
) (WeeklyReportResult, error) {
	if at.IsZero() {
		at = s.clock.Now()
	}
	projectID = strings.TrimSpace(projectID)
	localAt := at.In(s.cfg.Location)
	toDay := localAt.Format("2006-01-02")
	fromDay := weekStartMonday(localAt).Format("2006-01-02")

	scope := "team"
	if projectID != "" {
		scope = "project:" + projectID
	}

	if !opts.Force {
		existing, err := s.GetReport(ctx, KindWeeklySummary, scope, toDay)
		if err == nil && existing.State == StateReady {
			ops, _ := s.ComputeWeeklyOpsSummary(ctx, projectID, fromDay, toDay, localAt)
			s.metrics.IncRun(KindWeeklySummary, ResultSkipped)
			return WeeklyReportResult{
				Report:     existing,
				Ops:        ops,
				Skipped:    true,
				SkipReason: "already_published_this_week",
			}, nil
		}
	}

	tmpl, err := s.templates.Get(KindWeeklySummary, s.cfg.TokenCaps[KindWeeklySummary])
	if err != nil {
		return WeeklyReportResult{}, err
	}

	ops, err := s.ComputeWeeklyOpsSummary(ctx, projectID, fromDay, toDay, localAt)
	if err != nil {
		return WeeklyReportResult{}, err
	}

	in, err := s.builder.BuildWeeklyReportInput(ctx, projectID, fromDay, toDay, ops, tmpl.InputTokenBudget)
	if err != nil {
		return WeeklyReportResult{}, err
	}

	execRes, err := s.executeReportRun(ctx, in, opts)
	if err != nil {
		return WeeklyReportResult{}, err
	}

	nowMs := s.clock.Now().UTC().UnixMilli()
	reportID := "rpt_" + ulid.Make().String()
	draft := *execRes.Draft.WeeklySummary

	// V6 Q6/R50 defense-in-depth: if NO budget cap is configured (Unlimited), strip any
	// hallucinated budget keys from the model's ops_summary so zero budget lines ever ship.
	if len(ops.ConfiguredBudgets) == 0 && draft.OpsSummary != nil {
		for k := range draft.OpsSummary {
			if strings.Contains(strings.ToLower(k), "budget") {
				delete(draft.OpsSummary, k)
			}
		}
	}

	// Render deterministic Markdown combining model prose with guildd's exact V5+V6 ops block
	// (Master Plan C26: "These lines are computed by guildd ... the model only writes prose around them").
	renderedMarkdown := RenderWeeklyReportWithOpsMarkdown(draft, ops)
	canonDraft, err := json.Marshal(draft)
	if err != nil {
		return WeeklyReportResult{}, fmt.Errorf("reports: marshal weekly_summary draft: %w", err)
	}

	env := StoredReportEnvelope{
		SchemaID:        execRes.Draft.SchemaID,
		TemplateVersion: execRes.Template.Version,
		UpdatedAt:       nowMs,
		UpdatedBy:       ReporterActorID,
		ProjectID:       projectID,
		Structured:      canonDraft,
		RenderedText:    renderedMarkdown,
		Attempts:        execRes.Attempts,
	}
	envJSON, err := json.Marshal(env)
	if err != nil {
		return WeeklyReportResult{}, fmt.Errorf("reports: marshal weekly_summary envelope: %w", err)
	}

	scopeLabel := firstNonEmpty(in.ProjectName, "Team")
	cardMetrics := RenderWeeklyOpsCardLines(ops)
	card := feishu.RenderReportCard(s.cfg.CardLocale, s.cfg.DeepLinks, feishu.ReportCardData{
		ReportID:     reportID,
		Kind:         "weekly",
		Scope:        scopeLabel,
		Period:       ops.WeekLabel,
		Summary:      draft.Summary,
		MetricsLines: cardMetrics,
	})

	var chatTargets []string
	if projectID != "" {
		if c := firstNonEmpty(in.FeishuGroupID, s.cfg.BriefFeishuChatID, s.cfg.DefaultFeishuChatID); c != "" {
			chatTargets = []string{c}
		}
	} else {
		chatTargets = s.resolveBriefChatTargets(ctx)
	}

	var outboxIDs []string
	err = s.store.Tx(ctx, func(w *store.Writer) error {
		if _, err := w.ExecContext(ctx,
			`INSERT INTO report (id, kind, scope, day, state, body, run_id) VALUES (?, ?, ?, ?, ?, ?, ?)`,
			reportID, string(KindWeeklySummary), scope, toDay, string(StateReady), string(envJSON), execRes.RunID,
		); err != nil {
			return fmt.Errorf("reports: insert weekly_summary report: %w", err)
		}

		if err := appendTeamChangedTx(ctx, w, toDay, ""); err != nil {
			return err
		}

		if s.deps.Outbox != nil {
			for _, chatID := range chatTargets {
				idemKey := fmt.Sprintf("weekly_summary:%s:%s:%s", scope, toDay, chatID)
				if opts.Force {
					idemKey += ":" + reportID
				}
				seID, perr := s.planFeishuCardTx(ctx, w, reportID, "chat_id", chatID, card, s.cfg.CardLocale, idemKey)
				if perr != nil {
					return fmt.Errorf("reports: plan weekly_summary card outbox: %w", perr)
				}
				outboxIDs = append(outboxIDs, seID)
			}
		}

		return s.recordAuditTx(ctx, w, AuditEvent{
			Actor:  SystemActorID,
			Action: "report.published",
			Target: reportID,
			Details: map[string]any{
				"kind":              string(KindWeeklySummary),
				"scope":             scope,
				"project_id":        projectID,
				"day":               toDay,
				"week":              ops.WeekLabel,
				"run_id":            execRes.RunID,
				"outbox_ids":        outboxIDs,
				"has_budget_caps":   len(ops.ConfiguredBudgets) > 0,
				"total_builds":      ops.TotalBuilds,
				"heavy_window_runs": ops.HeavyWindowRuns,
				"attempts":          execRes.Attempts,
			},
		})
	})
	if err != nil {
		return WeeklyReportResult{}, err
	}

	return WeeklyReportResult{
		Report: ReportRecord{
			ID:          reportID,
			Kind:        KindWeeklySummary,
			Scope:       scope,
			Day:         toDay,
			State:       StateReady,
			Body:        string(envJSON),
			Markdown:    renderedMarkdown,
			RunID:       execRes.RunID,
			GeneratedAt: nowMs,
		},
		Draft:     &draft,
		Ops:       ops,
		OutboxIDs: outboxIDs,
	}, nil
}

// ComputeWeeklyOpsSummary deterministically computes every V5 + V6 operational metric from SQLite
// without invoking any model. Never reads `hub_setting` or `role_grant` directly (AGENTS.md §4),
// never writes to `alert`, and omits `ConfiguredBudgets` completely when all budgets are Unlimited.
func (s *Service) ComputeWeeklyOpsSummary(
	ctx context.Context,
	projectID, fromDay, toDay string,
	asOf time.Time,
) (WeeklyOpsSummary, error) {
	fromStartMs, _, err := s.builder.dayBoundsMs(fromDay)
	if err != nil {
		return WeeklyOpsSummary{}, err
	}
	_, toEndMs, err := s.builder.dayBoundsMs(toDay)
	if err != nil {
		return WeeklyOpsSummary{}, err
	}
	if asOf.IsZero() {
		asOf = s.clock.Now().In(s.cfg.Location)
	}
	asOfMs := asOf.UTC().UnixMilli()
	isoYear, isoWeek := asOf.In(s.cfg.Location).ISOWeek()

	ops := WeeklyOpsSummary{
		FromDay:           fromDay,
		ToDay:             toDay,
		WeekLabel:         fmt.Sprintf("%04d-W%02d (%s..%s)", isoYear, isoWeek, fromDay, toDay),
		HubProfile:        string(s.cfg.Caps.Name()),
		DiskClass:         string(s.cfg.Caps.DiskClass()),
		Routes:            []WeeklyRouteStat{},
		NodesUsed:         []string{},
		Expiries30d:       []WeeklyExpiryItem{},
		CrashCountsByPlat: map[string]int{},
	}

	// Read exclusive window dynamically via internal/settings (never hardcode default window times!).
	if win, ok := s.readExclusiveWindow(ctx); ok && win.Start != "" && win.End != "" {
		ops.HeavyWindowConfigured = win.Enabled
		ops.HeavyWindowStart = win.Start
		ops.HeavyWindowEnd = win.End
	}

	swapThreshold := int64(s.cfg.Caps.SwapWearDailyBytes()) //nolint:gosec // bounded byte threshold
	ops.SwapWear.ThresholdBytes = swapThreshold

	err = s.store.Read(ctx, func(r *store.Reader) error {
		// 1. Latest hub profile history (if present).
		var prof, diskCls string
		if qerr := r.QueryRowContext(ctx,
			`SELECT profile, disk_class FROM hub_profile_history ORDER BY at DESC LIMIT 1`,
		).Scan(&prof, &diskCls); qerr == nil {
			if prof != "" {
				ops.HubProfile = prof
			}
			if diskCls != "" {
				ops.DiskClass = diskCls
			}
		}

		// 2. Build jobs (excluding private threads), queue wait p50/p95, route labels, nodes used, heavy-window runs.
		nodeNames, runnerNames, err := loadRouteDisplayMaps(ctx, r)
		if err != nil {
			return err
		}

		runnerCostNotes := make(map[string]string)
		cnRows, err := r.QueryContext(ctx, `SELECT id, name, COALESCE(cost_per_minute_note, '') FROM cloud_runner`)
		if err != nil {
			return fmt.Errorf("reports: query cloud_runner notes: %w", err)
		}
		for cnRows.Next() {
			var id, name, note string
			if err := cnRows.Scan(&id, &name, &note); err != nil {
				_ = cnRows.Close()
				return err
			}
			if note != "" {
				runnerCostNotes["cloud: "+name] = note
			}
		}
		if err := cnRows.Close(); err != nil {
			return err
		}
		if err := cnRows.Err(); err != nil {
			return err
		}

		bjQ := `
			SELECT bj.state, COALESCE(bj.route, ''), COALESCE(bj.node_id, ''),
			       bj.enqueued_at, bj.started_at, bj.manual_window_by
			FROM build_job bj
			LEFT JOIN thread t ON t.id = bj.thread_id
			WHERE (bj.thread_id IS NULL OR bj.thread_id = '' OR t.visibility = 'shared')
			  AND bj.enqueued_at >= ? AND bj.enqueued_at < ?`
		bjArgs := []any{fromStartMs, toEndMs}
		if projectID != "" {
			bjQ += ` AND bj.project_id = ?`
			bjArgs = append(bjArgs, projectID)
		}
		bjRows, err := r.QueryContext(ctx, bjQ, bjArgs...)
		if err != nil {
			return fmt.Errorf("reports: query weekly build jobs: %w", err)
		}
		defer func() { _ = bjRows.Close() }()

		type routeAcc struct {
			stat  WeeklyRouteStat
			waits []int64
		}
		byRoute := make(map[string]*routeAcc)
		getRoute := func(label, kind string) *routeAcc {
			a, ok := byRoute[label]
			if !ok {
				a = &routeAcc{stat: WeeklyRouteStat{Route: label, Kind: kind}}
				byRoute[label] = a
			}
			return a
		}

		var allWaits []int64
		nodeSet := make(map[string]struct{})
		cloudSet := make(map[string]struct{})

		for bjRows.Next() {
			var state, route, nodeID string
			var enqueuedAt int64
			var startedAt sql.NullInt64
			var manualBy sql.NullString
			if err := bjRows.Scan(&state, &route, &nodeID, &enqueuedAt, &startedAt, &manualBy); err != nil {
				return err
			}
			ops.TotalBuilds++
			isFailed := strings.EqualFold(strings.TrimSpace(state), "failed")
			if isFailed {
				ops.FailedBuilds++
			}

			label := formatRouteDisplay(route, nodeID, nodeNames, runnerNames)
			rKind := classifyRouteKind(label)
			if rKind == "window" || (manualBy.Valid && strings.TrimSpace(manualBy.String) != "") {
				ops.HeavyWindowRuns++
			}
			if rKind == "node" {
				nodeSet[label] = struct{}{}
			}
			if rKind == "cloud" {
				cloudSet[label] = struct{}{}
			}

			acc := getRoute(label, rKind)
			acc.stat.Jobs++
			if isFailed {
				acc.stat.FailedJobs++
			}
			if note, ok := runnerCostNotes[label]; ok {
				acc.stat.CostNote = note
			}
			if startedAt.Valid && startedAt.Int64 >= enqueuedAt {
				w := startedAt.Int64 - enqueuedAt
				allWaits = append(allWaits, w)
				acc.waits = append(acc.waits, w)
			}
		}
		if err := bjRows.Err(); err != nil {
			return err
		}

		// 3. Cloud runner minutes & spend from `usage` (`model LIKE 'cloud_minutes:%'`, C26).
		crUsageRows, err := r.QueryContext(ctx, `
			SELECT model, COALESCE(SUM(COALESCE(tokens_in, 0)), 0), COALESCE(SUM(COALESCE(cost_micro, 0)), 0)
			FROM usage
			WHERE model LIKE 'cloud_minutes:%' AND at >= ? AND at < ?
			GROUP BY model`, fromStartMs, toEndMs)
		if err != nil {
			return fmt.Errorf("reports: query cloud_minutes usage: %w", err)
		}
		defer func() { _ = crUsageRows.Close() }()
		for crUsageRows.Next() {
			var model string
			var mins, cost int64
			if err := crUsageRows.Scan(&model, &mins, &cost); err != nil {
				return err
			}
			rawRef := strings.TrimPrefix(model, "cloud_minutes:")
			label := formatRouteDisplay("cloud:"+rawRef, "", nodeNames, runnerNames)
			cloudSet[label] = struct{}{}
			acc := getRoute(label, "cloud")
			acc.stat.CloudMinutes += mins
			acc.stat.CloudCostMic += cost
			if note, ok := runnerCostNotes[label]; ok {
				acc.stat.CostNote = note
			}
		}
		if err := crUsageRows.Err(); err != nil {
			return err
		}

		// Finalize overall & per-route queue wait p50/p95.
		sort.Slice(allWaits, func(i, j int) bool { return allWaits[i] < allWaits[j] })
		ops.QueueWaitP50Ms = percentileInt64(allWaits, 50)
		ops.QueueWaitP95Ms = percentileInt64(allWaits, 95)

		routeKeys := make([]string, 0, len(byRoute))
		for k := range byRoute {
			routeKeys = append(routeKeys, k)
		}
		sort.Strings(routeKeys)
		for _, k := range routeKeys {
			acc := byRoute[k]
			sort.Slice(acc.waits, func(i, j int) bool { return acc.waits[i] < acc.waits[j] })
			acc.stat.QueueP50Ms = percentileInt64(acc.waits, 50)
			acc.stat.QueueP95Ms = percentileInt64(acc.waits, 95)
			ops.Routes = append(ops.Routes, acc.stat)
		}
		for n := range nodeSet {
			ops.NodesUsed = append(ops.NodesUsed, n)
		}
		sort.Strings(ops.NodesUsed)
		for c := range cloudSet {
			ops.CloudRunnersUsed = append(ops.CloudRunnersUsed, c)
		}
		sort.Strings(ops.CloudRunnersUsed)

		// 4. Swap-wear warnings (`metrics_daily` + read-only `alert` + `audit`).
		swRows, err := r.QueryContext(ctx, `
			SELECT day, COALESCE(swapout_bytes, 0), COALESCE(peak_swap_used, 0)
			FROM metrics_daily
			WHERE day >= ? AND day <= ?
			ORDER BY day ASC`, fromDay, toDay)
		if err != nil {
			return fmt.Errorf("reports: query metrics_daily for weekly report: %w", err)
		}
		defer func() { _ = swRows.Close() }()
		for swRows.Next() {
			var d string
			var swapOut, peakSwap int64
			if err := swRows.Scan(&d, &swapOut, &peakSwap); err != nil {
				return err
			}
			if swapOut > ops.SwapWear.PeakSwapOutBytes {
				ops.SwapWear.PeakSwapOutBytes = swapOut
			}
			if peakSwap > ops.SwapWear.PeakSwapUsedBytes {
				ops.SwapWear.PeakSwapUsedBytes = peakSwap
			}
			if swapThreshold > 0 && swapOut >= swapThreshold {
				ops.SwapWear.WarningDays++
				ops.SwapWear.WarningDates = append(ops.SwapWear.WarningDates, d)
			}
		}
		if err := swRows.Err(); err != nil {
			return err
		}

		var swapAlertCnt int
		_ = r.QueryRowContext(ctx, `
			SELECT COUNT(*)
			FROM alert
			WHERE created_at >= ? AND created_at < ?
			  AND (kind = 'swap_wear' OR (kind = 'hub_memory_pressure' AND dedupe_key LIKE '%swap_wear%'))`,
			fromStartMs, toEndMs,
		).Scan(&swapAlertCnt)
		ops.SwapWear.AlertCount = swapAlertCnt

		// 5. Credential expiries within the next 30 days (including already expired).
		expiryHorizonMs := asOfMs + int64(30*24*time.Hour/time.Millisecond)
		exRows, err := r.QueryContext(ctx, `
			SELECT id, kind, path, expires_at
			FROM credential_expiries
			WHERE expires_at IS NOT NULL AND expires_at <= ?
			ORDER BY expires_at ASC, id ASC`, expiryHorizonMs)
		if err != nil {
			return fmt.Errorf("reports: query credential_expiries for weekly report: %w", err)
		}
		defer func() { _ = exRows.Close() }()
		for exRows.Next() {
			var id, kind, path string
			var expMs int64
			if err := exRows.Scan(&id, &kind, &path, &expMs); err != nil {
				return err
			}
			expTime := time.UnixMilli(expMs).In(s.cfg.Location)
			daysLeft := int(math.Ceil(float64(expMs-asOfMs) / float64((24 * time.Hour).Milliseconds())))
			ops.Expiries30d = append(ops.Expiries30d, WeeklyExpiryItem{
				ID:         id,
				Kind:       kind,
				Path:       s.filter.FilterText(path),
				ExpiresDay: expTime.Format("2006-01-02"),
				DaysLeft:   daysLeft,
				Expired:    expMs <= asOfMs,
			})
		}
		if err := exRows.Err(); err != nil {
			return err
		}

		// 6. Alerts by severity, median ack latency, and escalations to all admins (read-only SELECT).
		alRows, err := r.QueryContext(ctx, `
			SELECT severity, created_at, acked_at, escalation_level
			FROM alert
			WHERE created_at >= ? AND created_at < ?`, fromStartMs, toEndMs)
		if err != nil {
			return fmt.Errorf("reports: query alerts for weekly report: %w", err)
		}
		defer func() { _ = alRows.Close() }()
		var ackDurs []int64
		for alRows.Next() {
			var sev string
			var createdAt int64
			var ackedAt sql.NullInt64
			var escLevel int
			if err := alRows.Scan(&sev, &createdAt, &ackedAt, &escLevel); err != nil {
				return err
			}
			ops.Alerts.Total++
			switch sev {
			case "critical":
				ops.Alerts.Critical++
			case "warning":
				ops.Alerts.Warning++
			default:
				ops.Alerts.Info++
			}
			if ackedAt.Valid && ackedAt.Int64 >= createdAt {
				ops.Alerts.AckedCount++
				ackDurs = append(ackDurs, ackedAt.Int64-createdAt)
			}
			if escLevel >= 2 {
				ops.Alerts.EscalatedAllAdmin++
			}
		}
		if err := alRows.Err(); err != nil {
			return err
		}
		sort.Slice(ackDurs, func(i, j int) bool { return ackDurs[i] < ackDurs[j] })
		ops.Alerts.MedianAckMs = percentileInt64(ackDurs, 50)

		// 7. On-duty people of the week (V6; names rendered by guildd only, omitted from reporter InputJSON).
		odRows, err := r.QueryContext(ctx, `
			SELECT s.member_id, COALESCE(m.name, s.member_id), s.kind, s.starts_at, s.ends_at
			FROM on_duty_slot s
			LEFT JOIN member m ON m.id = s.member_id
			WHERE s.starts_at < ? AND s.ends_at > ?
			ORDER BY s.starts_at ASC, s.kind ASC`, toEndMs, fromStartMs)
		if err != nil {
			return fmt.Errorf("reports: query on_duty_slot for weekly report: %w", err)
		}
		defer func() { _ = odRows.Close() }()
		for odRows.Next() {
			var slot WeeklyOnDutySlot
			var stMs, enMs int64
			if err := odRows.Scan(&slot.MemberID, &slot.MemberName, &slot.Kind, &stMs, &enMs); err != nil {
				return err
			}
			slot.StartsDay = time.UnixMilli(stMs).In(s.cfg.Location).Format("2006-01-02")
			slot.EndsDay = time.UnixMilli(enMs).In(s.cfg.Location).Format("2006-01-02")
			ops.OnDutyPeople = append(ops.OnDutyPeople, slot)
		}
		if err := odRows.Err(); err != nil {
			return err
		}
		ops.OnDutyCoverageSlots = len(ops.OnDutyPeople)

		// 8. Backup targets & last restore drill status (V5 + V6).
		btRows, err := r.QueryContext(ctx, `
			SELECT name, kind, enabled, last_backup_at, last_restore_test_at, COALESCE(last_restore_test_result, '')
			FROM backup_target
			ORDER BY name ASC`)
		if err != nil {
			return fmt.Errorf("reports: query backup_target for weekly report: %w", err)
		}
		defer func() { _ = btRows.Close() }()
		for btRows.Next() {
			var bt WeeklyBackupStatus
			var enabledInt int
			var lastBk, lastRest sql.NullInt64
			if err := btRows.Scan(&bt.Name, &bt.Kind, &enabledInt, &lastBk, &lastRest, &bt.LastRestoreResult); err != nil {
				return err
			}
			bt.Name = s.filter.FilterText(bt.Name)
			bt.Enabled = enabledInt != 0
			if lastBk.Valid && lastBk.Int64 > 0 {
				bt.LastBackupDay = time.UnixMilli(lastBk.Int64).In(s.cfg.Location).Format("2006-01-02")
			}
			if lastRest.Valid && lastRest.Int64 > 0 {
				bt.LastRestoreDay = time.UnixMilli(lastRest.Int64).In(s.cfg.Location).Format("2006-01-02")
			}
			ops.BackupTargets = append(ops.BackupTargets, bt)
		}
		if err := btRows.Err(); err != nil {
			return err
		}

		var drillState string
		var drillRan sql.NullInt64
		if qerr := r.QueryRowContext(ctx, `
			SELECT state, ran_at FROM schedule_run
			WHERE job = ? ORDER BY due_at DESC LIMIT 1`, scheduler.JobRestoreDrill,
		).Scan(&drillState, &drillRan); qerr == nil {
			if drillRan.Valid && drillRan.Int64 > 0 {
				ops.LastRestoreDrill = fmt.Sprintf("%s (%s)", drillState, time.UnixMilli(drillRan.Int64).In(s.cfg.Location).Format("2006-01-02"))
			} else {
				ops.LastRestoreDrill = drillState
			}
		}

		// 9. Archive remote status & lag (V6).
		var arStatus string
		var arLastPush, arLag sql.NullInt64
		if qerr := r.QueryRowContext(ctx, `
			SELECT status, last_push_at, lag_seconds FROM archive_remote WHERE id = 1`,
		).Scan(&arStatus, &arLastPush, &arLag); qerr == nil {
			ops.ArchiveRemote.Configured = arStatus != "" && arStatus != "unconfigured"
			ops.ArchiveRemote.Status = arStatus
			if arLag.Valid {
				ops.ArchiveRemote.LagSeconds = arLag.Int64
			}
			if arLastPush.Valid && arLastPush.Int64 > 0 {
				ops.ArchiveRemote.LastPush = time.UnixMilli(arLastPush.Int64).In(s.cfg.Location).Format("2006-01-02 15:04")
			}
		}

		// 10. Client crash report counts by platform (V6).
		ceRows, err := r.QueryContext(ctx, `
			SELECT platform, COUNT(*)
			FROM client_error
			WHERE created_at >= ? AND created_at < ?
			GROUP BY platform
			ORDER BY platform ASC`, fromStartMs, toEndMs)
		if err != nil {
			return fmt.Errorf("reports: query client_error for weekly report: %w", err)
		}
		defer func() { _ = ceRows.Close() }()
		for ceRows.Next() {
			var plat string
			var cnt int
			if err := ceRows.Scan(&plat, &cnt); err != nil {
				return err
			}
			ops.CrashCountsByPlat[plat] = cnt
		}
		if err := ceRows.Err(); err != nil {
			return err
		}

		// 11. Total metered spend for the week (excluding private-thread turns; always metered per Q6).
		spQ := `
			SELECT COALESCE(SUM(COALESCE(u.cost_micro, 0)), 0)
			FROM usage u
			LEFT JOIN turn tr ON tr.id = u.turn_id
			LEFT JOIN thread t ON t.id = tr.thread_id
			WHERE (tr.id IS NULL OR t.visibility = 'shared')
			  AND u.at >= ? AND u.at < ?`
		spArgs := []any{fromStartMs, toEndMs}
		if projectID != "" {
			spQ += ` AND t.project_id = ?`
			spArgs = append(spArgs, projectID)
		}
		if err := r.QueryRowContext(ctx, spQ, spArgs...).Scan(&ops.TotalSpendMicro); err != nil {
			return fmt.Errorf("reports: sum weekly spend: %w", err)
		}

		// 12. V6 Q6 / R50: Explicitly configured budget caps ONLY (nil/empty when all budgets Unlimited!).
		budgets, err := loadConfiguredBudgetsRead(ctx, r, projectID, fromStartMs, toEndMs, asOf)
		if err != nil {
			return err
		}
		if len(budgets) > 0 {
			ops.ConfiguredBudgets = budgets
		}
		return nil
	})
	if err != nil {
		return WeeklyOpsSummary{}, err
	}
	return ops, nil
}

// BuildWeeklyReportInput constructs the deterministic, sender-free, private-thread-excluded
// InputJSON for `weekly_summary` (Friday 17:00).
func (b *InputBuilder) BuildWeeklyReportInput(
	ctx context.Context,
	projectID, fromDay, toDay string,
	ops WeeklyOpsSummary,
	inputTokenBudget int,
) (BuiltInput, error) {
	projBuilt, err := b.BuildProjectReportInput(ctx, KindWeeklySummary, projectID, fromDay, toDay, 0)
	if err != nil {
		return BuiltInput{}, err
	}
	var base ProjectReportInput
	if err := json.Unmarshal(projBuilt.JSON, &base); err != nil {
		return BuiltInput{}, fmt.Errorf("reports: decode base project report input: %w", err)
	}

	// Normalize build job route labels to canonical display names (including `cloud: <runner name>`).
	_ = b.store.Read(ctx, func(r *store.Reader) error {
		nodeNames, runnerNames, err := loadRouteDisplayMaps(ctx, r)
		if err != nil {
			return err
		}
		for i := range base.BuildJobs {
			base.BuildJobs[i].Route = formatRouteDisplay(base.BuildJobs[i].Route, "", nodeNames, runnerNames)
		}
		return nil
	})

	payload := WeeklyReportInput{
		ReportKind:    KindWeeklySummary,
		Week:          ops.WeekLabel,
		FromDay:       fromDay,
		ToDay:         toDay,
		ProjectID:     base.ProjectID,
		ProjectName:   base.ProjectName,
		SharedThreads: base.SharedThreads,
		BuildJobs:     base.BuildJobs,
		PullRequests:  base.PullRequests,
		Decisions:     base.Decisions,
		DailyLog:      base.DailyLog,
		OpsSummary:    ops,
	}

	raw, truncated, err := marshalWeeklyWithinBudget(&payload, inputTokenBudget)
	if err != nil {
		return BuiltInput{}, fmt.Errorf("reports: marshal weekly_summary input: %w", err)
	}

	projBuilt.JSON = raw
	projBuilt.Truncated = truncated
	return projBuilt, nil
}

func marshalWeeklyWithinBudget(in *WeeklyReportInput, inputTokenBudget int) (json.RawMessage, bool, error) {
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

// RenderWeeklyReportWithOpsMarkdown combines the validated WeeklySummaryDraft prose with guildd's
// authoritative V5+V6 operational metrics section (Master Plan C26).
// Strictly omits ANY budget line when len(ops.ConfiguredBudgets) == 0 (Q6/R50).
func RenderWeeklyReportWithOpsMarkdown(d WeeklySummaryDraft, ops WeeklyOpsSummary) string {
	var b strings.Builder
	weekHeading := d.Week
	if strings.TrimSpace(weekHeading) == "" {
		weekHeading = ops.WeekLabel
	}
	fmt.Fprintf(&b, "### Weekly Report (%s)\n\n%s\n", weekHeading, d.Summary)
	writeMarkdownList(&b, "Shipped", d.Shipped, true)
	writeMarkdownList(&b, "In Progress", d.InProgress, true)
	writeMarkdownList(&b, "Risks", d.Risks, true)

	b.WriteString("\n**Operations & Infrastructure (Computed by Hub)**\n")
	for _, line := range RenderWeeklyOpsCardLines(ops) {
		fmt.Fprintf(&b, "- %s\n", line)
	}

	// Render explicit per-route breakdown (preserving `cloud: <runner name>` and `node: <name>`).
	if len(ops.Routes) > 0 {
		b.WriteString("\n**Build Queue Routes**\n")
		for _, rt := range ops.Routes {
			line := fmt.Sprintf("- %s: %d jobs (%d failed), queue wait p50 %s / p95 %s",
				rt.Route, rt.Jobs, rt.FailedJobs,
				formatDurationMillis(rt.QueueP50Ms), formatDurationMillis(rt.QueueP95Ms))
			if rt.Kind == "cloud" && (rt.CloudMinutes > 0 || rt.CloudCostMic > 0 || rt.CostNote != "") {
				extra := fmt.Sprintf(" · %d min", rt.CloudMinutes)
				if rt.CloudCostMic > 0 {
					extra += fmt.Sprintf(" (~%s)", formatMicroUSD(rt.CloudCostMic))
				}
				if rt.CostNote != "" {
					extra += fmt.Sprintf(" [%s]", rt.CostNote)
				}
				line += extra
			}
			b.WriteString(line + "\n")
		}
	}

	// Render credential expiries within the next 30 days.
	b.WriteString("\n**Credential Expiries (Next 30 Days)**\n")
	if len(ops.Expiries30d) == 0 {
		b.WriteString("- None expiring in the next 30 days\n")
	} else {
		for _, ex := range ops.Expiries30d {
			if ex.Expired {
				fmt.Fprintf(&b, "- %s (%s): EXPIRED (%s)\n", ex.Path, ex.Kind, ex.ExpiresDay)
			} else {
				fmt.Fprintf(&b, "- %s (%s): expires %s (%d days left)\n", ex.Path, ex.Kind, ex.ExpiresDay, ex.DaysLeft)
			}
		}
	}

	// Render on-duty people of the week (V6).
	if len(ops.OnDutyPeople) > 0 {
		b.WriteString("\n**On-Duty Rotation**\n")
		for _, od := range ops.OnDutyPeople {
			fmt.Fprintf(&b, "- %s (%s): %s to %s\n", od.MemberName, od.Kind, od.StartsDay, od.EndsDay)
		}
	}

	// Render backup targets & archive remote status (V5 + V6).
	if len(ops.BackupTargets) > 0 || ops.LastRestoreDrill != "" || ops.ArchiveRemote.Configured {
		b.WriteString("\n**Backups & Stage Archive**\n")
		for _, bt := range ops.BackupTargets {
			st := "enabled"
			if !bt.Enabled {
				st = "disabled"
			}
			fmt.Fprintf(&b, "- Backup target %s (%s, %s): last backup %s, restore test %s (%s)\n",
				bt.Name, bt.Kind, st,
				firstNonEmpty(bt.LastBackupDay, "none"),
				firstNonEmpty(bt.LastRestoreDay, "none"),
				firstNonEmpty(bt.LastRestoreResult, "n/a"),
			)
		}
		if ops.LastRestoreDrill != "" {
			fmt.Fprintf(&b, "- Last restore drill: %s\n", ops.LastRestoreDrill)
		}
		if ops.ArchiveRemote.Configured {
			fmt.Fprintf(&b, "- Archive remote: %s (last push %s, lag %ds)\n",
				ops.ArchiveRemote.Status,
				firstNonEmpty(ops.ArchiveRemote.LastPush, "none"),
				ops.ArchiveRemote.LagSeconds,
			)
		}
	}

	// V6 Q6 / R50: ONLY emit a Budgets section when an admin has explicitly configured a cap!
	if len(ops.ConfiguredBudgets) > 0 {
		b.WriteString("\n**Budgets**\n")
		for _, bg := range ops.ConfiguredBudgets {
			periodPart := ""
			if bg.Period != "" {
				periodPart = ", " + bg.Period
			}
			fmt.Fprintf(&b, "- Budget (%s:%s%s): %s / %s (%.1f%%)\n",
				bg.ScopeKind, bg.ScopeID, periodPart,
				formatMicroUSD(bg.SpentMicro), formatMicroUSD(bg.CapMicro), bg.PercentUsed,
			)
		}
	}

	writeMarkdownList(&b, "Next Week", d.NextWeek, true)
	return strings.TrimSpace(b.String())
}

// RenderWeeklyOpsCardLines builds concise V5+V6 metrics lines for the Feishu weekly report card
// and the Markdown operations summary block. Strictly omits any budget line when Unlimited (Q6/R50)
// and NEVER hardcodes exclusive-window clock times.
func RenderWeeklyOpsCardLines(ops WeeklyOpsSummary) []string {
	lines := []string{
		fmt.Sprintf("Hub profile: %s (%s disk)", firstNonEmpty(ops.HubProfile, "lean"), firstNonEmpty(ops.DiskClass, "normal")),
		fmt.Sprintf("Build queue wait: p50 %s · p95 %s (%d jobs, %d failed)",
			formatDurationMillis(ops.QueueWaitP50Ms), formatDurationMillis(ops.QueueWaitP95Ms), ops.TotalBuilds, ops.FailedBuilds),
	}

	if len(ops.NodesUsed) > 0 {
		lines = append(lines, fmt.Sprintf("Nodes used: %s", strings.Join(ops.NodesUsed, ", ")))
	} else {
		lines = append(lines, "Nodes used: none")
	}

	if len(ops.CloudRunnersUsed) > 0 {
		parts := make([]string, 0, len(ops.CloudRunnersUsed))
		for _, name := range ops.CloudRunnersUsed {
			// Preserve exact `cloud: <runner name>` label with queue p95 & minutes.
			entry := name
			for _, rt := range ops.Routes {
				if rt.Route == name {
					entry = fmt.Sprintf("%s (%d jobs, p95 %s", rt.Route, rt.Jobs, formatDurationMillis(rt.QueueP95Ms))
					if rt.CloudMinutes > 0 {
						entry += fmt.Sprintf(", %d min", rt.CloudMinutes)
					}
					if rt.CloudCostMic > 0 {
						entry += fmt.Sprintf(", ~%s", formatMicroUSD(rt.CloudCostMic))
					}
					entry += ")"
					break
				}
			}
			parts = append(parts, entry)
		}
		lines = append(lines, fmt.Sprintf("Cloud-runner routes: %s", strings.Join(parts, "; ")))
	}

	// Dynamic exclusive-window label (never hardcoded default window times).
	if ops.HeavyWindowStart != "" && ops.HeavyWindowEnd != "" {
		lines = append(lines, fmt.Sprintf("Heavy-window runs (%s–%s): %d",
			ops.HeavyWindowStart, ops.HeavyWindowEnd, ops.HeavyWindowRuns))
	} else {
		lines = append(lines, fmt.Sprintf("Heavy-window runs: %d", ops.HeavyWindowRuns))
	}

	// Swap-wear warnings.
	if ops.SwapWear.WarningDays > 0 || ops.SwapWear.AlertCount > 0 {
		datesPart := ""
		if len(ops.SwapWear.WarningDates) > 0 {
			datesPart = fmt.Sprintf(" (%s)", strings.Join(ops.SwapWear.WarningDates, ", "))
		}
		lines = append(lines, fmt.Sprintf("Swap-wear warnings: %d day(s)%s, %d alert(s), peak swapout %s",
			ops.SwapWear.WarningDays,
			datesPart,
			ops.SwapWear.AlertCount,
			formatBytesBinary(ops.SwapWear.PeakSwapOutBytes),
		))
	} else {
		lines = append(lines, fmt.Sprintf("Swap-wear warnings: 0 (peak swapout %s)",
			formatBytesBinary(ops.SwapWear.PeakSwapOutBytes)))
	}

	// Credential expiries in the next 30 days.
	if len(ops.Expiries30d) > 0 {
		items := make([]string, 0, len(ops.Expiries30d))
		for _, ex := range ops.Expiries30d {
			if ex.Expired {
				items = append(items, fmt.Sprintf("%s (expired)", ex.Path))
			} else {
				items = append(items, fmt.Sprintf("%s (%dd)", ex.Path, ex.DaysLeft))
			}
		}
		lines = append(lines, fmt.Sprintf("Credential expiries (next 30d): %d — %s", len(ops.Expiries30d), strings.Join(items, ", ")))
	} else {
		lines = append(lines, "Credential expiries (next 30d): 0")
	}

	// V6 alerts summary.
	ackPart := "n/a"
	if ops.Alerts.AckedCount > 0 {
		ackPart = formatDurationMillis(ops.Alerts.MedianAckMs)
	}
	lines = append(lines, fmt.Sprintf("Alerts: %d total (%d critical, %d warning, %d info) · median ack %s · %d escalated to all admins",
		ops.Alerts.Total, ops.Alerts.Critical, ops.Alerts.Warning, ops.Alerts.Info, ackPart, ops.Alerts.EscalatedAllAdmin))

	// V6 crash counts by platform.
	if len(ops.CrashCountsByPlat) > 0 {
		plats := make([]string, 0, len(ops.CrashCountsByPlat))
		for p := range ops.CrashCountsByPlat {
			plats = append(plats, p)
		}
		sort.Strings(plats)
		parts := make([]string, 0, len(plats))
		for _, p := range plats {
			parts = append(parts, fmt.Sprintf("%s: %d", p, ops.CrashCountsByPlat[p]))
		}
		lines = append(lines, fmt.Sprintf("Crash reports: %s", strings.Join(parts, ", ")))
	}

	// Metered usage spend (note: always shown, never uses the word "budget").
	lines = append(lines, fmt.Sprintf("Metered model spend: %s", formatMicroUSD(ops.TotalSpendMicro)))

	// V6 Q6 / R50: Include budget line(s) ONLY when an admin has explicitly set a cap.
	for _, bg := range ops.ConfiguredBudgets {
		periodPart := ""
		if bg.Period != "" {
			periodPart = ", " + bg.Period
		}
		lines = append(lines, fmt.Sprintf("Budget (%s:%s%s): %s / %s (%.1f%%)",
			bg.ScopeKind, bg.ScopeID, periodPart,
			formatMicroUSD(bg.SpentMicro), formatMicroUSD(bg.CapMicro), bg.PercentUsed,
		))
	}
	return lines
}

func loadConfiguredBudgetsRead(
	ctx context.Context,
	r *store.Reader,
	projectID string,
	weekStartMs, weekEndMs int64,
	asOf time.Time,
) ([]WeeklyBudgetLine, error) {
	var out []WeeklyBudgetLine

	// 1. Table `budget` (only rows with non-null positive cap_micro).
	bq := `SELECT scope_kind, scope_id, period, cap_micro
	       FROM budget
	       WHERE cap_micro IS NOT NULL AND cap_micro > 0`
	var bArgs []any
	if projectID != "" {
		bq += ` AND (scope_kind != 'project' OR scope_id = ?)`
		bArgs = append(bArgs, projectID)
	}
	bq += ` ORDER BY scope_kind ASC, scope_id ASC, period ASC`
	rows, err := r.QueryContext(ctx, bq, bArgs...)
	if err != nil {
		return nil, fmt.Errorf("reports: query configured budgets: %w", err)
	}
	type rawB struct {
		kind, id, period string
		capMicro         int64
	}
	var rawBudgets []rawB
	for rows.Next() {
		var rb rawB
		if err := rows.Scan(&rb.kind, &rb.id, &rb.period, &rb.capMicro); err != nil {
			_ = rows.Close()
			return nil, err
		}
		rawBudgets = append(rawBudgets, rb)
	}
	if err := rows.Close(); err != nil {
		return nil, err
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}

	for _, rb := range rawBudgets {
		spent := readSharedBudgetSpend(ctx, r, rb.kind, rb.id, rb.period, asOf)
		pct := 0.0
		if rb.capMicro > 0 {
			pct = float64(spent) * 100.0 / float64(rb.capMicro)
		}
		out = append(out, WeeklyBudgetLine{
			ScopeKind:   rb.kind,
			ScopeID:     rb.id,
			Period:      rb.period,
			CapMicro:    rb.capMicro,
			SpentMicro:  spent,
			PercentUsed: pct,
		})
	}

	// 2. Shared threads with an explicit per-thread budget cap (P10). Private threads strictly excluded.
	tq := `SELECT id, budget_cap_micro FROM thread WHERE visibility = 'shared' AND budget_cap_micro IS NOT NULL AND budget_cap_micro > 0`
	var tArgs []any
	if projectID != "" {
		tq += ` AND project_id = ?`
		tArgs = append(tArgs, projectID)
	}
	tq += ` ORDER BY id ASC`
	tRows, err := r.QueryContext(ctx, tq, tArgs...)
	if err != nil {
		return nil, fmt.Errorf("reports: query thread budgets: %w", err)
	}
	var threadCaps []struct {
		id  string
		cap int64
	}
	for tRows.Next() {
		var tc struct {
			id  string
			cap int64
		}
		if err := tRows.Scan(&tc.id, &tc.cap); err != nil {
			_ = tRows.Close()
			return nil, err
		}
		threadCaps = append(threadCaps, tc)
	}
	if err := tRows.Close(); err != nil {
		return nil, err
	}
	if err := tRows.Err(); err != nil {
		return nil, err
	}
	for _, tc := range threadCaps {
		spent := readSharedBudgetSpend(ctx, r, "thread", tc.id, "", asOf)
		pct := float64(spent) * 100.0 / float64(tc.cap)
		out = append(out, WeeklyBudgetLine{
			ScopeKind:   "thread",
			ScopeID:     tc.id,
			CapMicro:    tc.cap,
			SpentMicro:  spent,
			PercentUsed: pct,
		})
	}

	// 3. Cloud runners with an explicit spend_cap_micro (V6-9).
	cRows, err := r.QueryContext(ctx, `
		SELECT id, name, spend_cap_micro
		FROM cloud_runner
		WHERE spend_cap_micro IS NOT NULL AND spend_cap_micro > 0
		ORDER BY name ASC`)
	if err != nil {
		return nil, fmt.Errorf("reports: query cloud_runner spend caps: %w", err)
	}
	defer func() { _ = cRows.Close() }()
	for cRows.Next() {
		var id, name string
		var capMicro int64
		if err := cRows.Scan(&id, &name, &capMicro); err != nil {
			return nil, err
		}
		var spent int64
		_ = r.QueryRowContext(ctx, `
			SELECT COALESCE(SUM(COALESCE(cost_micro, 0)), 0)
			FROM usage
			WHERE model = ? AND at >= ? AND at < ?`,
			"cloud_minutes:"+id, weekStartMs, weekEndMs,
		).Scan(&spent)
		pct := float64(spent) * 100.0 / float64(capMicro)
		out = append(out, WeeklyBudgetLine{
			ScopeKind:   "cloud_runner",
			ScopeID:     "cloud: " + name,
			Period:      "month",
			CapMicro:    capMicro,
			SpentMicro:  spent,
			PercentUsed: pct,
		})
	}
	if err := cRows.Err(); err != nil {
		return nil, err
	}
	return out, nil
}

func readSharedBudgetSpend(ctx context.Context, r *store.Reader, scopeKind, scopeID, period string, now time.Time) int64 {
	sinceMs := budgetPeriodStartMs(now, period)
	var spent int64
	switch scopeKind {
	case "thread":
		_ = r.QueryRowContext(ctx, `
			SELECT COALESCE(SUM(COALESCE(u.cost_micro, 0)), 0)
			FROM usage u
			INNER JOIN turn tr ON tr.id = u.turn_id
			INNER JOIN thread t ON t.id = tr.thread_id
			WHERE t.id = ? AND t.visibility = 'shared'`, scopeID,
		).Scan(&spent)
	case "project":
		_ = r.QueryRowContext(ctx, `
			SELECT COALESCE(SUM(COALESCE(u.cost_micro, 0)), 0)
			FROM usage u
			INNER JOIN turn tr ON tr.id = u.turn_id
			INNER JOIN thread t ON t.id = tr.thread_id
			WHERE t.project_id = ? AND t.visibility = 'shared' AND u.at >= ?`, scopeID, sinceMs,
		).Scan(&spent)
	case "org", "organization":
		_ = r.QueryRowContext(ctx, `
			SELECT COALESCE(SUM(COALESCE(u.cost_micro, 0)), 0)
			FROM usage u
			LEFT JOIN turn tr ON tr.id = u.turn_id
			LEFT JOIN thread t ON t.id = tr.thread_id
			WHERE u.org_id = ? AND (tr.id IS NULL OR t.visibility = 'shared') AND u.at >= ?`, scopeID, sinceMs,
		).Scan(&spent)
	case "member":
		_ = r.QueryRowContext(ctx, `
			SELECT COALESCE(SUM(COALESCE(u.cost_micro, 0)), 0)
			FROM usage u
			LEFT JOIN turn tr ON tr.id = u.turn_id
			LEFT JOIN thread t ON t.id = tr.thread_id
			LEFT JOIN run rn ON rn.id = u.run_id
			WHERE ((tr.initiator_id = ? AND t.visibility = 'shared') OR rn.initiator_id = ?) AND u.at >= ?`,
			scopeID, scopeID, sinceMs,
		).Scan(&spent)
	}
	return spent
}

func budgetPeriodStartMs(now time.Time, period string) int64 {
	u := now.UTC()
	switch strings.ToLower(strings.TrimSpace(period)) {
	case "day", "daily":
		return time.Date(u.Year(), u.Month(), u.Day(), 0, 0, 0, 0, time.UTC).UnixMilli()
	case "week", "weekly":
		mon := weekStartMonday(u)
		return time.Date(mon.Year(), mon.Month(), mon.Day(), 0, 0, 0, 0, time.UTC).UnixMilli()
	case "month", "monthly":
		return time.Date(u.Year(), u.Month(), 1, 0, 0, 0, 0, time.UTC).UnixMilli()
	default:
		return 0
	}
}

func weekStartMonday(t time.Time) time.Time {
	wd := int(t.Weekday())
	if wd == 0 {
		wd = 7 // Sunday -> 6 days after Monday
	}
	mon := t.AddDate(0, 0, -(wd - 1))
	return time.Date(mon.Year(), mon.Month(), mon.Day(), 0, 0, 0, 0, t.Location())
}

func classifyRouteKind(displayLabel string) string {
	low := strings.ToLower(strings.TrimSpace(displayLabel))
	switch {
	case low == "" || low == "hub":
		return "hub"
	case low == "window":
		return "window"
	case strings.HasPrefix(low, "cloud:"):
		return "cloud"
	case strings.HasPrefix(low, "node:"):
		return "node"
	default:
		return "hub"
	}
}

func percentileInt64(sorted []int64, p float64) int64 {
	n := len(sorted)
	if n == 0 {
		return 0
	}
	idx := int(math.Ceil(p/100.0*float64(n))) - 1
	if idx < 0 {
		idx = 0
	}
	if idx >= n {
		idx = n - 1
	}
	return sorted[idx]
}

func formatDurationMillis(ms int64) string {
	if ms <= 0 {
		return "0ms"
	}
	if ms < 1000 {
		return fmt.Sprintf("%dms", ms)
	}
	secs := float64(ms) / 1000.0
	if secs < 60 {
		return fmt.Sprintf("%.1fs", secs)
	}
	totalSec := int64(math.Round(secs))
	m := totalSec / 60
	s := totalSec % 60
	if s == 0 {
		return fmt.Sprintf("%dm", m)
	}
	return fmt.Sprintf("%dm %ds", m, s)
}

func formatMicroUSD(micro int64) string {
	dollars := float64(micro) / 1_000_000.0
	return fmt.Sprintf("$%.2f", dollars)
}

func formatBytesBinary(b int64) string {
	const (
		kib = 1024
		mib = 1024 * kib
		gib = 1024 * mib
	)
	switch {
	case b >= gib:
		return fmt.Sprintf("%.1f GiB", float64(b)/float64(gib))
	case b >= mib:
		return fmt.Sprintf("%.1f MiB", float64(b)/float64(mib))
	case b >= kib:
		return fmt.Sprintf("%.1f KiB", float64(b)/float64(kib))
	default:
		return fmt.Sprintf("%d B", b)
	}
}

// GetWeeklyReport fetches the weekly report for `date` (or the latest weekly report in `scope`
// when `date` is empty).
func (s *Service) GetWeeklyReport(ctx context.Context, scope, date string) (ReportRecord, error) {
	scope = strings.TrimSpace(scope)
	if scope == "" {
		scope = "team"
	}
	if strings.TrimSpace(date) != "" {
		normDay, err := s.normalizeDay(date)
		if err != nil {
			return ReportRecord{}, err
		}
		rec, err := s.GetReport(ctx, KindWeeklySummary, scope, normDay)
		if err == nil {
			return rec, nil
		}
		if !errors.Is(err, ErrNotFound) {
			return ReportRecord{}, err
		}
		if dueAtMs, missed, merr := s.findMissedScheduleForDay(ctx, scheduler.JobWeeklyReport, normDay); merr == nil && missed {
			return ReportRecord{
				ID:       fmt.Sprintf("missed:%s:%d", scheduler.JobWeeklyReport, dueAtMs),
				Kind:     KindWeeklySummary,
				Scope:    scope,
				Day:      normDay,
				State:    StateMissed,
				Markdown: "Weekly report missed while the hub was offline.",
			}, nil
		}
		return ReportRecord{}, errNotFound("report")
	}

	list, err := s.ListReports(ctx, KindWeeklySummary, scope, 1)
	if err != nil {
		return ReportRecord{}, err
	}
	if len(list) == 0 {
		return ReportRecord{}, errNotFound("report")
	}
	return list[0], nil
}
