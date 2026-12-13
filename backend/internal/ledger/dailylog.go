package ledger

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/CodeByVoid/guildhall/backend/internal/store"
)

const (
	defaultDailyLogPageSize = 50
	maxDailyLogPageSize     = 200
)

// AppendDailyLog inserts one entry into `daily_log_entry` and returns the created record.
func (s *Service) AppendDailyLog(ctx context.Context, in DailyLogInput) (DailyLogEntry, error) {
	var entry DailyLogEntry
	err := s.store.Tx(ctx, func(w *store.Writer) error {
		var err error
		entry, err = s.appendDailyLogTx(ctx, w, in)
		return err
	})
	return entry, err
}

func (s *Service) appendDailyLogTx(ctx context.Context, w *store.Writer, in DailyLogInput) (DailyLogEntry, error) {
	projectID := strings.TrimSpace(in.ProjectID)
	if projectID == "" {
		return DailyLogEntry{}, newError(ErrInvalidArgument, "project_id is required", nil)
	}
	kind := strings.TrimSpace(in.Kind)
	if !ValidDailyLogKind(kind) {
		return DailyLogEntry{}, newError(ErrInvalidArgument, fmt.Sprintf("invalid daily log kind %q", kind), nil)
	}
	at := in.At
	if at.IsZero() {
		at = s.now()
	}
	at = at.UTC()
	day := strings.TrimSpace(in.Day)
	if day == "" {
		day = at.Format("2006-01-02")
	} else if _, err := time.Parse("2006-01-02", day); err != nil {
		return DailyLogEntry{}, newError(ErrInvalidArgument, fmt.Sprintf("invalid day %q (want YYYY-MM-DD)", day), err)
	}

	id := s.newPrefixedULID("dlg_", at)
	ref := strings.TrimSpace(in.Ref)
	body := strings.TrimSpace(in.Body)

	if _, err := w.ExecContext(ctx,
		`INSERT INTO daily_log_entry (id, project_id, day, kind, ref, body) VALUES (?, ?, ?, ?, ?, ?)`,
		id, projectID, day, kind, ref, body,
	); err != nil {
		return DailyLogEntry{}, fmt.Errorf("ledger: insert daily_log_entry: %w", err)
	}
	return DailyLogEntry{
		ID:        id,
		ProjectID: projectID,
		Day:       day,
		Kind:      kind,
		Ref:       ref,
		Body:      body,
		At:        at.UnixMilli(),
	}, nil
}

// RecordRunDailyLog records a completed/notable run into `daily_log_entry` (WP-127 step 1).
func (s *Service) RecordRunDailyLog(ctx context.Context, in RunDailyLogInput) (DailyLogEntry, error) {
	if strings.TrimSpace(in.RunID) == "" {
		return DailyLogEntry{}, newError(ErrInvalidArgument, "run_id is required", nil)
	}
	body := strings.TrimSpace(in.Summary)
	if body == "" {
		body = fmt.Sprintf("Run %s (%s): %s", in.RunID, strings.TrimSpace(in.Kind), strings.TrimSpace(in.State))
	} else if in.State != "" {
		body = fmt.Sprintf("[%s] %s", strings.TrimSpace(in.State), body)
	}
	return s.AppendDailyLog(ctx, DailyLogInput{
		ProjectID: in.ProjectID,
		Kind:      DailyLogKindRun,
		Ref:       in.RunID,
		Body:      body,
		At:        in.At,
	})
}

// RecordPRDailyLog records a PR milestone (opened/merged/closed) into `daily_log_entry` (WP-127 step 1).
func (s *Service) RecordPRDailyLog(ctx context.Context, in PRDailyLogInput) (DailyLogEntry, error) {
	if strings.TrimSpace(in.RepositoryID) == "" || in.PRNumber <= 0 {
		return DailyLogEntry{}, newError(ErrInvalidArgument, "repository_id and positive pr_number are required", nil)
	}
	state := strings.TrimSpace(in.State)
	if state == "" {
		state = "merged"
	}
	ref := fmt.Sprintf("%s#%d", strings.TrimSpace(in.RepositoryID), in.PRNumber)
	var parts []string
	if title := strings.TrimSpace(in.Title); title != "" {
		parts = append(parts, fmt.Sprintf("PR #%d %s: %s", in.PRNumber, state, title))
	} else {
		parts = append(parts, fmt.Sprintf("PR #%d %s", in.PRNumber, state))
	}
	if sha := strings.TrimSpace(in.MergeSHA); sha != "" {
		short := sha
		if len(short) > 12 {
			short = short[:12]
		}
		parts = append(parts, "commit "+short)
	}
	return s.AppendDailyLog(ctx, DailyLogInput{
		ProjectID: in.ProjectID,
		Kind:      DailyLogKindPR,
		Ref:       ref,
		Body:      strings.Join(parts, " · "),
		At:        in.At,
	})
}

// RecordBuildDailyLog records a build job outcome into `daily_log_entry` (WP-127 step 1).
func (s *Service) RecordBuildDailyLog(ctx context.Context, in BuildDailyLogInput) (DailyLogEntry, error) {
	if strings.TrimSpace(in.JobID) == "" {
		return DailyLogEntry{}, newError(ErrInvalidArgument, "job_id is required", nil)
	}
	var parts []string
	kind := strings.TrimSpace(in.Kind)
	if kind == "" {
		kind = "build"
	}
	state := strings.TrimSpace(in.State)
	if state == "" {
		state = "succeeded"
	}
	parts = append(parts, fmt.Sprintf("Build %s (%s): %s", in.JobID, kind, state))
	if route := strings.TrimSpace(in.Route); route != "" {
		parts = append(parts, "on "+route)
	}
	if in.DurationMs > 0 {
		parts = append(parts, formatDurationMs(in.DurationMs))
	}
	if summary := strings.TrimSpace(in.Summary); summary != "" {
		parts = append(parts, summary)
	}
	return s.AppendDailyLog(ctx, DailyLogInput{
		ProjectID: in.ProjectID,
		Kind:      DailyLogKindBuild,
		Ref:       in.JobID,
		Body:      strings.Join(parts, " · "),
		At:        in.At,
	})
}

// GetDailyLog returns all daily log entries for projectID on date (`YYYY-MM-DD`),
// together with any published reporter summary stored in table `report`.
func (s *Service) GetDailyLog(ctx context.Context, projectID, date string) (DailyLogResult, error) {
	projectID = strings.TrimSpace(projectID)
	date = strings.TrimSpace(date)
	if projectID == "" {
		return DailyLogResult{}, newError(ErrInvalidArgument, "project is required", nil)
	}
	if date == "" {
		date = s.now().UTC().Format("2006-01-02")
	} else if _, err := time.Parse("2006-01-02", date); err != nil {
		return DailyLogResult{}, newError(ErrInvalidArgument, fmt.Sprintf("invalid date %q (want YYYY-MM-DD)", date), err)
	}

	var res DailyLogResult
	err := s.store.Read(ctx, func(r *store.Reader) error {
		rows, err := r.QueryContext(ctx,
			`SELECT id, project_id, day, kind, ref, body
			 FROM daily_log_entry
			 WHERE project_id = ? AND day = ?
			 ORDER BY id ASC`,
			projectID, date,
		)
		if err != nil {
			return err
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			e, err := scanDailyLogRow(rows)
			if err != nil {
				return err
			}
			res.Entries = append(res.Entries, e)
		}
		if err := rows.Err(); err != nil {
			return err
		}

		var summary sql.NullString
		qerr := r.QueryRowContext(ctx,
			`SELECT body FROM report
			 WHERE kind = 'daily_log' AND scope = ? AND day = ? AND state = 'published'
			 ORDER BY id DESC LIMIT 1`,
			projectID, date,
		).Scan(&summary)
		if qerr != nil && !errors.Is(qerr, sql.ErrNoRows) {
			return qerr
		}
		res.Summary = summary.String
		return nil
	})
	if err != nil {
		return DailyLogResult{}, fmt.Errorf("ledger: get daily log %s/%s: %w", projectID, date, err)
	}
	return res, nil
}

// ListDailyLogEntries lists entries for a project across dates with optional kind filters and cursor pagination.
func (s *Service) ListDailyLogEntries(ctx context.Context, in ListDailyLogInput) (ListDailyLogResult, error) {
	projectID := strings.TrimSpace(in.ProjectID)
	if projectID == "" {
		return ListDailyLogResult{}, newError(ErrInvalidArgument, "project is required", nil)
	}
	fromDate := strings.TrimSpace(in.FromDate)
	if fromDate != "" {
		if _, err := time.Parse("2006-01-02", fromDate); err != nil {
			return ListDailyLogResult{}, newError(ErrInvalidArgument, fmt.Sprintf("invalid from_date %q", fromDate), err)
		}
	}
	toDate := strings.TrimSpace(in.ToDate)
	if toDate != "" {
		if _, err := time.Parse("2006-01-02", toDate); err != nil {
			return ListDailyLogResult{}, newError(ErrInvalidArgument, fmt.Sprintf("invalid to_date %q", toDate), err)
		}
	}
	limit := in.PageSize
	if limit <= 0 {
		limit = defaultDailyLogPageSize
	}
	if limit > maxDailyLogPageSize {
		limit = maxDailyLogPageSize
	}

	var res ListDailyLogResult
	err := s.store.Read(ctx, func(r *store.Reader) error {
		q := `SELECT id, project_id, day, kind, ref, body FROM daily_log_entry WHERE project_id = ?`
		args := []any{projectID}
		if fromDate != "" {
			q += ` AND day >= ?`
			args = append(args, fromDate)
		}
		if toDate != "" {
			q += ` AND day <= ?`
			args = append(args, toDate)
		}
		if len(in.Kinds) > 0 {
			placeholders := make([]string, 0, len(in.Kinds))
			for _, k := range in.Kinds {
				k = strings.TrimSpace(k)
				if k == "" {
					continue
				}
				placeholders = append(placeholders, "?")
				args = append(args, k)
			}
			if len(placeholders) > 0 {
				q += ` AND kind IN (` + strings.Join(placeholders, ",") + `)`
			}
		}
		if tok := strings.TrimSpace(in.PageToken); tok != "" {
			if curDay, curID, ok := strings.Cut(tok, "|"); ok && curDay != "" && curID != "" {
				q += ` AND (day < ? OR (day = ? AND id < ?))`
				args = append(args, curDay, curDay, curID)
			} else {
				q += ` AND id < ?`
				args = append(args, tok)
			}
		}
		q += ` ORDER BY day DESC, id DESC LIMIT ?`
		args = append(args, limit+1)

		rows, err := r.QueryContext(ctx, q, args...)
		if err != nil {
			return err
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			e, err := scanDailyLogRow(rows)
			if err != nil {
				return err
			}
			res.Entries = append(res.Entries, e)
		}
		return rows.Err()
	})
	if err != nil {
		return ListDailyLogResult{}, fmt.Errorf("ledger: list daily log entries: %w", err)
	}
	if len(res.Entries) > limit {
		res.Entries = res.Entries[:limit]
		last := res.Entries[limit-1]
		res.NextPageToken = last.Day + "|" + last.ID
	}
	return res, nil
}

func scanDailyLogRow(rows *sql.Rows) (DailyLogEntry, error) {
	var e DailyLogEntry
	var proj, day, kind, ref, body sql.NullString
	if err := rows.Scan(&e.ID, &proj, &day, &kind, &ref, &body); err != nil {
		return DailyLogEntry{}, err
	}
	e.ProjectID = proj.String
	e.Day = day.String
	e.Kind = kind.String
	e.Ref = ref.String
	e.Body = body.String
	e.At = parseULIDTimestampMs(e.ID, "dlg_", e.Day)
	return e, nil
}

func formatDurationMs(ms int64) string {
	if ms < 1000 {
		return fmt.Sprintf("%dms", ms)
	}
	return fmt.Sprintf("%.1fs", float64(ms)/1000.0)
}
