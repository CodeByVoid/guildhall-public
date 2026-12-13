package reports

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/oklog/ulid/v2"

	"github.com/CodeByVoid/guildhall/backend/internal/feishu"
	"github.com/CodeByVoid/guildhall/backend/internal/scheduler"
	"github.com/CodeByVoid/guildhall/backend/internal/store"
)

// DefaultStaleThreshold is the default idle threshold for P4 stale-work detection (WP-202).
const DefaultStaleThreshold = 24 * time.Hour

// StaleWorkKind classifies a P4 stale-work item (Master Plan 2.1 P4, WP-202).
type StaleWorkKind string

const (
	StaleKindThread      StaleWorkKind = "thread"
	StaleKindPullRequest StaleWorkKind = "pull_request"
	StaleKindWorkOrder   StaleWorkKind = "work_order"
)

// StaleWorkItem is one deterministic, sender-free, secret-scrubbed stale item emitted by P4
// for P23 Morning brief and 18:00 lead digest consumption. Private threads NEVER appear here (D2).
type StaleWorkItem struct {
	Kind           StaleWorkKind `json:"kind"`
	ID             string        `json:"id"`
	ProjectID      string        `json:"project_id,omitempty"`
	ProjectName    string        `json:"project_name,omitempty"`
	ThreadID       string        `json:"thread_id,omitempty"`
	Title          string        `json:"title,omitempty"`
	Status         string        `json:"status"`
	IdleHours      int           `json:"idle_hours"`
	LastActivityAt int64         `json:"last_activity_at"`
	Reason         string        `json:"reason"`
}

// StaleWorkOptions customizes a P4 stale-work detection pass.
type StaleWorkOptions struct {
	AsOf      time.Time
	Threshold time.Duration // <= 0 uses Service.cfg.StaleThreshold (default 24h)
	ProjectID string        // optional single-project filter
}

// StaleWorkReport is the persisted deterministic output of one P4 stale-work detector run
// (scheduled at 07:45 hub local time; strictly ZERO model calls!).
type StaleWorkReport struct {
	ReportID       string          `json:"report_id,omitempty"`
	Day            string          `json:"day"`
	GeneratedAt    int64           `json:"generated_at"`
	ThresholdHours int             `json:"threshold_hours"`
	Items          []StaleWorkItem `json:"items"`
	ThreadCount    int             `json:"thread_count"`
	PRCount        int             `json:"pr_count"`
	WorkOrderCount int             `json:"work_order_count"`
	Markdown       string          `json:"markdown"`
}

// StaleDetectorHandler returns a scheduler.Handler wired onto `scheduler.JobStaleDetector`
// (07:45 hub local time on workdays, Master Plan 2.1 P4, WP-202). Makes ZERO model calls.
func (s *Service) StaleDetectorHandler() scheduler.Handler {
	return func(ctx context.Context, rc scheduler.RunContext) error {
		at := rc.DueAt
		if at.IsZero() {
			at = s.clock.Now()
		}
		_, err := s.RunStaleWorkDetector(ctx, StaleWorkOptions{
			AsOf:      at,
			Threshold: s.cfg.StaleThreshold,
		})
		return err
	}
}

// DetectStaleWork executes the deterministic P4 SQL rule detecting shared threads, open PRs,
// and active work orders idle beyond opts.Threshold without persisting a report row.
// Strictly excludes private threads (D2) and makes ZERO model calls.
func (s *Service) DetectStaleWork(ctx context.Context, opts StaleWorkOptions) (StaleWorkReport, error) {
	asOf := opts.AsOf
	if asOf.IsZero() {
		asOf = s.clock.Now()
	}
	threshold := opts.Threshold
	if threshold <= 0 {
		threshold = s.cfg.StaleThreshold
	}
	if threshold <= 0 {
		threshold = DefaultStaleThreshold
	}

	var items []StaleWorkItem
	err := s.store.Read(ctx, func(r *store.Reader) error {
		var qerr error
		items, qerr = queryStaleWorkSQL(ctx, r, asOf, threshold, strings.TrimSpace(opts.ProjectID), s.filter)
		return qerr
	})
	if err != nil {
		return StaleWorkReport{}, err
	}

	return buildStaleWorkReport("", asOf.In(s.cfg.Location).Format("2006-01-02"), asOf.UTC().UnixMilli(), threshold, items), nil
}

// RunStaleWorkDetector runs the P4 deterministic rule (07:45 hub local time, ZERO model calls),
// persists the snapshot into SQLite table `report` (`kind = 'stale_work'`, `run_id = NULL`),
// and writes a `report.stale_work_detected` audit record.
func (s *Service) RunStaleWorkDetector(ctx context.Context, opts StaleWorkOptions) (StaleWorkReport, error) {
	rep, err := s.DetectStaleWork(ctx, opts)
	if err != nil {
		return StaleWorkReport{}, err
	}

	scope := "team"
	if pid := strings.TrimSpace(opts.ProjectID); pid != "" {
		scope = "project:" + pid
	}

	reportID := "rpt_" + ulid.Make().String()
	rep.ReportID = reportID
	rawBody, err := json.Marshal(rep)
	if err != nil {
		return StaleWorkReport{}, fmt.Errorf("reports: marshal stale_work report: %w", err)
	}

	err = s.store.Tx(ctx, func(w *store.Writer) error {
		if _, err := w.ExecContext(ctx,
			`INSERT INTO report (id, kind, scope, day, state, body, run_id) VALUES (?, ?, ?, ?, ?, ?, NULL)`,
			reportID, string(KindStaleWork), scope, rep.Day, string(StateReady), string(rawBody),
		); err != nil {
			return fmt.Errorf("reports: insert stale_work report: %w", err)
		}
		return s.recordAuditTx(ctx, w, AuditEvent{
			Actor:  SystemActorID,
			Action: "report.stale_work_detected",
			Target: reportID,
			Details: map[string]any{
				"day":              rep.Day,
				"scope":            scope,
				"threshold_hours":  rep.ThresholdHours,
				"total_items":      len(rep.Items),
				"thread_count":     rep.ThreadCount,
				"pr_count":         rep.PRCount,
				"work_order_count": rep.WorkOrderCount,
				"model_calls":      0,
			},
		})
	})
	if err != nil {
		return StaleWorkReport{}, err
	}
	return rep, nil
}

// GetStaleWork loads the latest persisted P4 stale-work report for day (defaults to today).
func (s *Service) GetStaleWork(ctx context.Context, day string) (StaleWorkReport, error) {
	normDay, err := s.normalizeDay(day)
	if err != nil {
		return StaleWorkReport{}, err
	}
	rec, err := s.GetReport(ctx, KindStaleWork, "team", normDay)
	if err != nil {
		return StaleWorkReport{}, err
	}
	var rep StaleWorkReport
	if err := json.Unmarshal([]byte(rec.Body), &rep); err != nil {
		return StaleWorkReport{}, fmt.Errorf("reports: decode stale_work report %s: %w", rec.ID, err)
	}
	if rep.ReportID == "" {
		rep.ReportID = rec.ID
	}
	return rep, nil
}

// queryStaleWorkSQL executes the deterministic P4 SQL queries over threads, PRs, and work orders.
// Strictly excludes ALL private threads (`t.visibility = 'shared'`).
func queryStaleWorkSQL(
	ctx context.Context,
	r *store.Reader,
	asOf time.Time,
	threshold time.Duration,
	projectID string,
	filter *feishu.OutputFilter,
) ([]StaleWorkItem, error) {
	if threshold <= 0 {
		threshold = DefaultStaleThreshold
	}
	if filter == nil {
		filter = feishu.NewOutputFilter(nil)
	}
	nowMs := asOf.UTC().UnixMilli()
	cutoffMs := asOf.UTC().Add(-threshold).UnixMilli()
	items := make([]StaleWorkItem, 0)

	// 1. Stale shared threads (NEVER private threads!).
	thQuery := `
		SELECT t.id, COALESCE(t.project_id, ''), COALESCE(p.name, ''),
		       COALESCE(t.title, ''), t.status, COALESCE(t.updated_at, COALESCE(t.created_at, 0))
		FROM thread t
		LEFT JOIN project p ON p.id = t.project_id
		WHERE t.visibility = 'shared'
		  AND LOWER(t.status) NOT IN ('done', 'archived')
		  AND COALESCE(t.updated_at, COALESCE(t.created_at, 0)) > 0
		  AND COALESCE(t.updated_at, COALESCE(t.created_at, 0)) <= ?`
	thArgs := []any{cutoffMs}
	if projectID != "" {
		thQuery += ` AND t.project_id = ?`
		thArgs = append(thArgs, projectID)
	}
	thQuery += ` ORDER BY COALESCE(t.updated_at, COALESCE(t.created_at, 0)) ASC, t.id ASC`

	thRows, err := r.QueryContext(ctx, thQuery, thArgs...)
	if err != nil {
		return nil, fmt.Errorf("reports: p4 query stale threads: %w", err)
	}
	for thRows.Next() {
		var id, pid, pname, title, status string
		var updatedAt int64
		if serr := thRows.Scan(&id, &pid, &pname, &title, &status, &updatedAt); serr != nil {
			_ = thRows.Close()
			return nil, serr
		}
		idleHrs := max(int((nowMs-updatedAt)/(60*60*1000)), 1)
		items = append(items, StaleWorkItem{
			Kind:           StaleKindThread,
			ID:             id,
			ProjectID:      pid,
			ProjectName:    filter.FilterText(pname),
			ThreadID:       id,
			Title:          filter.FilterText(title),
			Status:         status,
			IdleHours:      idleHrs,
			LastActivityAt: updatedAt,
			Reason:         fmt.Sprintf("thread idle for %dh (status: %s)", idleHrs, status),
		})
	}
	if err := thRows.Close(); err != nil {
		return nil, err
	}
	if err := thRows.Err(); err != nil {
		return nil, err
	}

	// 2. Stale open pull requests (excluding any PR tied to a private thread!).
	prQuery := `
		SELECT pr.repository_id, pr.number, COALESCE(pr.thread_id, ''),
		       COALESCE(t.project_id, COALESCE(repo.project_id, '')),
		       COALESCE(p.name, ''),
		       COALESCE(t.title, ''),
		       COALESCE(pr.state, ''), COALESCE(pr.review_check, ''),
		       COALESCE(
		           (SELECT MAX(cr.pushed_at) FROM commit_record cr WHERE cr.repository_id = pr.repository_id AND cr.thread_id = pr.thread_id),
		           t.updated_at,
		           t.created_at,
		           0
		       ) AS last_at
		FROM pr_record pr
		LEFT JOIN thread t ON t.id = pr.thread_id
		LEFT JOIN repository repo ON repo.id = pr.repository_id
		LEFT JOIN project p ON p.id = COALESCE(t.project_id, repo.project_id)
		WHERE LOWER(COALESCE(pr.state, '')) = 'open'
		  AND (pr.thread_id IS NULL OR pr.thread_id = '' OR t.visibility = 'shared')`
	var prArgs []any
	if projectID != "" {
		prQuery += ` AND COALESCE(t.project_id, COALESCE(repo.project_id, '')) = ?`
		prArgs = append(prArgs, projectID)
	}
	prQuery += ` ORDER BY pr.repository_id ASC, pr.number ASC`

	prRows, err := r.QueryContext(ctx, prQuery, prArgs...)
	if err != nil {
		return nil, fmt.Errorf("reports: p4 query stale PRs: %w", err)
	}
	for prRows.Next() {
		var repoID, threadID, pid, pname, title, state, reviewCheck string
		var num int
		var lastAt int64
		if serr := prRows.Scan(&repoID, &num, &threadID, &pid, &pname, &title, &state, &reviewCheck, &lastAt); serr != nil {
			_ = prRows.Close()
			return nil, serr
		}
		if lastAt <= 0 || lastAt > cutoffMs {
			continue
		}
		idleHrs := max(int((nowMs-lastAt)/(60*60*1000)), 1)
		prTitle := fmt.Sprintf("PR #%d (%s)", num, repoID)
		if title != "" {
			prTitle = fmt.Sprintf("PR #%d: %s", num, filter.FilterText(title))
		}
		reason := fmt.Sprintf("open PR idle for %dh", idleHrs)
		if reviewCheck != "" {
			reason += fmt.Sprintf(" (review_check: %s)", reviewCheck)
		}
		items = append(items, StaleWorkItem{
			Kind:           StaleKindPullRequest,
			ID:             fmt.Sprintf("%s#%d", repoID, num),
			ProjectID:      pid,
			ProjectName:    filter.FilterText(pname),
			ThreadID:       threadID,
			Title:          prTitle,
			Status:         state,
			IdleHours:      idleHrs,
			LastActivityAt: lastAt,
			Reason:         reason,
		})
	}
	if err := prRows.Close(); err != nil {
		return nil, err
	}
	if err := prRows.Err(); err != nil {
		return nil, err
	}

	// 3. Stale non-terminal work orders (strictly shared threads only!).
	woQuery := `
		SELECT wo.id, COALESCE(wo.kanban_ref, ''), COALESCE(wo.state, ''),
		       t.id, COALESCE(t.project_id, ''), COALESCE(p.name, ''), COALESCE(t.title, ''),
		       COALESCE(tr.ended_at, tr.started_at, t.updated_at, t.created_at, 0) AS last_at
		FROM work_order wo
		INNER JOIN turn tr ON tr.id = wo.turn_id
		INNER JOIN thread t ON t.id = tr.thread_id
		LEFT JOIN project p ON p.id = t.project_id
		WHERE t.visibility = 'shared'
		  AND LOWER(COALESCE(wo.state, '')) NOT IN ('done', 'completed', 'closed', 'cancelled')`
	var woArgs []any
	if projectID != "" {
		woQuery += ` AND t.project_id = ?`
		woArgs = append(woArgs, projectID)
	}
	woQuery += ` ORDER BY last_at ASC, wo.id ASC`

	woRows, err := r.QueryContext(ctx, woQuery, woArgs...)
	if err != nil {
		return nil, fmt.Errorf("reports: p4 query stale work orders: %w", err)
	}
	for woRows.Next() {
		var woID, kanbanRef, woState, threadID, pid, pname, title string
		var lastAt int64
		if serr := woRows.Scan(&woID, &kanbanRef, &woState, &threadID, &pid, &pname, &title, &lastAt); serr != nil {
			_ = woRows.Close()
			return nil, serr
		}
		if lastAt <= 0 || lastAt > cutoffMs {
			continue
		}
		idleHrs := max(int((nowMs-lastAt)/(60*60*1000)), 1)
		woTitle := filter.FilterText(firstNonEmpty(kanbanRef, title, woID))
		items = append(items, StaleWorkItem{
			Kind:           StaleKindWorkOrder,
			ID:             woID,
			ProjectID:      pid,
			ProjectName:    filter.FilterText(pname),
			ThreadID:       threadID,
			Title:          woTitle,
			Status:         woState,
			IdleHours:      idleHrs,
			LastActivityAt: lastAt,
			Reason:         fmt.Sprintf("work order idle for %dh (state: %s)", idleHrs, woState),
		})
	}
	if err := woRows.Close(); err != nil {
		return nil, err
	}
	if err := woRows.Err(); err != nil {
		return nil, err
	}

	sort.Slice(items, func(i, j int) bool {
		if items[i].IdleHours != items[j].IdleHours {
			return items[i].IdleHours > items[j].IdleHours
		}
		if items[i].Kind != items[j].Kind {
			return items[i].Kind < items[j].Kind
		}
		return items[i].ID < items[j].ID
	})
	return items, nil
}

func buildStaleWorkReport(reportID, day string, generatedAt int64, threshold time.Duration, items []StaleWorkItem) StaleWorkReport {
	rep := StaleWorkReport{
		ReportID:       reportID,
		Day:            day,
		GeneratedAt:    generatedAt,
		ThresholdHours: max(int(threshold/time.Hour), 1),
		Items:          items,
	}
	for _, it := range items {
		switch it.Kind {
		case StaleKindThread:
			rep.ThreadCount++
		case StaleKindPullRequest:
			rep.PRCount++
		case StaleKindWorkOrder:
			rep.WorkOrderCount++
		}
	}
	var sb strings.Builder
	fmt.Fprintf(&sb, "## Stale Work (%s · threshold %dh)\n\n", day, rep.ThresholdHours)
	if len(items) == 0 {
		sb.WriteString("No stale threads, pull requests, or work orders detected.\n")
	} else {
		for _, it := range items {
			fmt.Fprintf(&sb, "- [%s] **%s** (`%s`): %s\n", it.Kind, it.Title, it.ID, it.Reason)
		}
	}
	rep.Markdown = sb.String()
	return rep
}
