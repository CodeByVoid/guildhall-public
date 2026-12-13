package ledger

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/CodeByVoid/guildhall/backend/internal/store"
)

const reportKindPRTestReport = "pr_test_report"

// BuildAndRecordPRTestReport builds and persists a structured P3 test report per merged PR
// (Master Plan 2.1 P3, WP-127 step 3):
//   - Gathers explicit Suites and/or SQLite `build_job` rows matching BuildJobIDs / ThreadID / MergeCommitSHA.
//   - Computes total pass/fail/skip counts, total duration, log blob refs, and artifact refs.
//   - Persists the structured report in table `report` (`kind = 'pr_test_report'`, `scope = 'pr:<repo>#<num>'`).
//   - Atomically appends a linked `daily_log_entry` for the project & merge day.
func (s *Service) BuildAndRecordPRTestReport(ctx context.Context, in PRTestReportInput) (PRTestReport, error) {
	projectID := strings.TrimSpace(in.ProjectID)
	repoID := strings.TrimSpace(in.RepositoryID)
	if projectID == "" {
		return PRTestReport{}, newError(ErrInvalidArgument, "project_id is required", nil)
	}
	if repoID == "" || in.PRNumber <= 0 {
		return PRTestReport{}, newError(ErrInvalidArgument, "repository_id and positive pr_number are required", nil)
	}

	mergedAt := in.MergedAt
	if mergedAt.IsZero() {
		mergedAt = s.now()
	}
	mergedAt = mergedAt.UTC()
	day := mergedAt.Format("2006-01-02")

	// Collect any matching build_job records from SQLite to enrich suites, durations, logs, and artifacts.
	suites := append([]PRTestSuiteResult(nil), in.Suites...)
	jobIDSet := make(map[string]bool)
	for _, id := range in.BuildJobIDs {
		if id = strings.TrimSpace(id); id != "" {
			jobIDSet[id] = true
		}
	}
	for _, su := range suites {
		if su.BuildJobID != "" {
			jobIDSet[su.BuildJobID] = true
		}
	}

	var dbSuites []PRTestSuiteResult
	if err := s.store.Read(ctx, func(r *store.Reader) error {
		var err error
		dbSuites, err = loadPRBuildJobs(ctx, r, in.BuildJobIDs, in.ThreadID, in.MergeCommitSHA)
		return err
	}); err != nil {
		return PRTestReport{}, fmt.Errorf("ledger: load PR build jobs: %w", err)
	}

	// Merge DB build_job metadata into existing suites or append new suites for jobs not explicitly provided.
	suiteByJob := make(map[string]int, len(suites))
	for idx, su := range suites {
		if su.BuildJobID != "" {
			suiteByJob[su.BuildJobID] = idx
		}
	}
	for _, dbSu := range dbSuites {
		jobIDSet[dbSu.BuildJobID] = true
		if idx, exists := suiteByJob[dbSu.BuildJobID]; exists {
			if suites[idx].DurationMs == 0 {
				suites[idx].DurationMs = dbSu.DurationMs
			}
			if suites[idx].LogBlob == "" {
				suites[idx].LogBlob = dbSu.LogBlob
			}
			if len(suites[idx].ArtifactRefs) == 0 && len(dbSu.ArtifactRefs) > 0 {
				suites[idx].ArtifactRefs = dbSu.ArtifactRefs
			}
			if suites[idx].Kind == "" {
				suites[idx].Kind = dbSu.Kind
			}
			if suites[idx].Summary == "" {
				suites[idx].Summary = dbSu.Summary
			}
		} else {
			suites = append(suites, dbSu)
		}
	}

	var (
		totalPassed  int
		totalFailed  int
		totalSkipped int
		totalDurMs   int64
		logBlobs     []string
		artifactRefs []string
		anyNonZero   bool
	)
	seenLogs := make(map[string]bool)
	seenArtifacts := make(map[string]bool)

	for _, su := range suites {
		totalPassed += su.Passed
		totalFailed += su.Failed
		totalSkipped += su.Skipped
		totalDurMs += su.DurationMs
		if su.ExitCode != 0 {
			anyNonZero = true
		}
		if su.LogBlob != "" && !seenLogs[su.LogBlob] {
			seenLogs[su.LogBlob] = true
			logBlobs = append(logBlobs, su.LogBlob)
		}
		for _, a := range su.ArtifactRefs {
			a = strings.TrimSpace(a)
			if a != "" && !seenArtifacts[a] {
				seenArtifacts[a] = true
				artifactRefs = append(artifactRefs, a)
			}
		}
	}

	buildJobIDs := make([]string, 0, len(jobIDSet))
	for id := range jobIDSet {
		buildJobIDs = append(buildJobIDs, id)
	}
	slices.Sort(buildJobIDs)

	allPassed := totalFailed == 0 && !anyNonZero
	reportID := s.newPrefixedULID("rpt_", mergedAt)
	prRef := fmt.Sprintf("%s#%d", repoID, in.PRNumber)
	scope := "pr:" + prRef

	rep := PRTestReport{
		ID:             reportID,
		ProjectID:      projectID,
		RepositoryID:   repoID,
		PRNumber:       in.PRNumber,
		PRTitle:        strings.TrimSpace(in.PRTitle),
		ThreadID:       strings.TrimSpace(in.ThreadID),
		MergeCommitSHA: strings.TrimSpace(in.MergeCommitSHA),
		MergedAt:       mergedAt.UnixMilli(),
		Day:            day,
		Passed:         totalPassed,
		Failed:         totalFailed,
		Skipped:        totalSkipped,
		Total:          totalPassed + totalFailed + totalSkipped,
		DurationMs:     totalDurMs,
		AllPassed:      allPassed,
		BuildJobIDs:    buildJobIDs,
		LogBlobs:       logBlobs,
		ArtifactRefs:   artifactRefs,
		Suites:         suites,
	}

	state := "passed"
	if !allPassed {
		state = "failed"
	}
	var primaryJobID string
	if len(buildJobIDs) > 0 {
		primaryJobID = buildJobIDs[0]
	}

	err := s.store.Tx(ctx, func(w *store.Writer) error {
		// Append linked daily_log_entry first so its ID is embedded in the persisted report JSON.
		logBody := fmt.Sprintf(
			"PR #%d test report (%s): %d passed, %d failed, %d skipped (%s) [report:%s]",
			in.PRNumber, state, rep.Passed, rep.Failed, rep.Skipped, formatDurationMs(rep.DurationMs), reportID,
		)
		if rep.PRTitle != "" {
			logBody = fmt.Sprintf(
				"PR #%d (%s) test report (%s): %d passed, %d failed, %d skipped (%s) [report:%s]",
				in.PRNumber, rep.PRTitle, state, rep.Passed, rep.Failed, rep.Skipped, formatDurationMs(rep.DurationMs), reportID,
			)
		}
		dlEntry, err := s.appendDailyLogTx(ctx, w, DailyLogInput{
			ProjectID: projectID,
			Day:       day,
			Kind:      DailyLogKindPR,
			Ref:       prRef,
			Body:      logBody,
			At:        mergedAt,
		})
		if err != nil {
			return err
		}
		rep.DailyLogID = dlEntry.ID

		bodyBytes, err := json.Marshal(rep)
		if err != nil {
			return fmt.Errorf("ledger: marshal PR test report: %w", err)
		}
		if _, err := w.ExecContext(ctx,
			`INSERT INTO report (id, kind, scope, day, state, body, run_id) VALUES (?, ?, ?, ?, ?, ?, ?)`,
			reportID, reportKindPRTestReport, scope, day, state, string(bodyBytes), nullIfEmpty(primaryJobID),
		); err != nil {
			return fmt.Errorf("ledger: insert PR test report: %w", err)
		}

		// Ensure pr_record exists or is marked merged so PR counts stay consistent.
		if _, err := w.ExecContext(ctx, `
			INSERT INTO pr_record (repository_id, number, thread_id, initiator_ids, state, review_check)
			VALUES (?, ?, ?, '[]', 'merged', ?)
			ON CONFLICT(repository_id, number) DO UPDATE SET
				state = 'merged',
				review_check = COALESCE(NULLIF(pr_record.review_check, ''), excluded.review_check)`,
			repoID, in.PRNumber, nullIfEmpty(rep.ThreadID), "report:"+reportID,
		); err != nil {
			return fmt.Errorf("ledger: link pr_record: %w", err)
		}
		return nil
	})
	if err != nil {
		return PRTestReport{}, err
	}
	return rep, nil
}

// GetPRTestReport loads the latest persisted P3 test report for (repositoryID, prNumber).
func (s *Service) GetPRTestReport(ctx context.Context, repositoryID string, prNumber int) (PRTestReport, error) {
	repositoryID = strings.TrimSpace(repositoryID)
	if repositoryID == "" || prNumber <= 0 {
		return PRTestReport{}, newError(ErrInvalidArgument, "repository_id and positive pr_number are required", nil)
	}
	scope := fmt.Sprintf("pr:%s#%d", repositoryID, prNumber)
	var body string
	err := s.store.Read(ctx, func(r *store.Reader) error {
		qerr := r.QueryRowContext(ctx,
			`SELECT body FROM report WHERE kind = ? AND scope = ? ORDER BY id DESC LIMIT 1`,
			reportKindPRTestReport, scope,
		).Scan(&body)
		if errors.Is(qerr, sql.ErrNoRows) {
			return newError(ErrNotFound, fmt.Sprintf("PR test report for %s not found", scope), nil)
		}
		return qerr
	})
	if err != nil {
		return PRTestReport{}, err
	}
	var rep PRTestReport
	if err := json.Unmarshal([]byte(body), &rep); err != nil {
		return PRTestReport{}, fmt.Errorf("ledger: decode PR test report: %w", err)
	}
	return rep, nil
}

// ListPRTestReports lists P3 test reports filtered optionally by projectID and day range.
func (s *Service) ListPRTestReports(ctx context.Context, projectID, fromDay, toDay string) ([]PRTestReport, error) {
	var out []PRTestReport
	err := s.store.Read(ctx, func(r *store.Reader) error {
		q := `SELECT body FROM report WHERE kind = ?`
		args := []any{reportKindPRTestReport}
		if fromDay != "" {
			q += ` AND day >= ?`
			args = append(args, fromDay)
		}
		if toDay != "" {
			q += ` AND day <= ?`
			args = append(args, toDay)
		}
		q += ` ORDER BY day DESC, id DESC`
		rows, err := r.QueryContext(ctx, q, args...)
		if err != nil {
			return err
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			var raw string
			if err := rows.Scan(&raw); err != nil {
				return err
			}
			var rep PRTestReport
			if err := json.Unmarshal([]byte(raw), &rep); err != nil {
				return err
			}
			if projectID != "" && rep.ProjectID != projectID {
				continue
			}
			out = append(out, rep)
		}
		return rows.Err()
	})
	if err != nil {
		return nil, fmt.Errorf("ledger: list PR test reports: %w", err)
	}
	return out, nil
}

func loadPRBuildJobs(ctx context.Context, r *store.Reader, jobIDs []string, threadID, commitSHA string) ([]PRTestSuiteResult, error) {
	var q string
	var args []any
	switch {
	case len(jobIDs) > 0:
		ph := make([]string, 0, len(jobIDs))
		for _, id := range jobIDs {
			id = strings.TrimSpace(id)
			if id == "" {
				continue
			}
			ph = append(ph, "?")
			args = append(args, id)
		}
		if len(ph) == 0 {
			return nil, nil
		}
		q = `SELECT id, kind, state, COALESCE(started_at, 0), COALESCE(ended_at, 0),
		            COALESCE(exit_code, 0), COALESCE(log_blob, ''), COALESCE(summary, ''), COALESCE(artifacts, '')
		     FROM build_job WHERE id IN (` + strings.Join(ph, ",") + `) ORDER BY enqueued_at ASC`
	case strings.TrimSpace(threadID) != "" || strings.TrimSpace(commitSHA) != "":
		q = `SELECT id, kind, state, COALESCE(started_at, 0), COALESCE(ended_at, 0),
		            COALESCE(exit_code, 0), COALESCE(log_blob, ''), COALESCE(summary, ''), COALESCE(artifacts, '')
		     FROM build_job WHERE kind IN ('test', 'ui-test', 'compile')`
		if strings.TrimSpace(threadID) != "" && strings.TrimSpace(commitSHA) != "" {
			q += ` AND (thread_id = ? OR src_commit = ?)`
			args = append(args, strings.TrimSpace(threadID), strings.TrimSpace(commitSHA))
		} else if strings.TrimSpace(threadID) != "" {
			q += ` AND thread_id = ?`
			args = append(args, strings.TrimSpace(threadID))
		} else {
			q += ` AND src_commit = ?`
			args = append(args, strings.TrimSpace(commitSHA))
		}
		q += ` ORDER BY enqueued_at ASC`
	default:
		return nil, nil
	}

	rows, err := r.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	var out []PRTestSuiteResult
	for rows.Next() {
		var id, kind, state, logBlob, summary, artifactsRaw string
		var startedAt, endedAt int64
		var exitCode int
		if err := rows.Scan(&id, &kind, &state, &startedAt, &endedAt, &exitCode, &logBlob, &summary, &artifactsRaw); err != nil {
			return nil, err
		}
		dur := int64(0)
		if endedAt > startedAt && startedAt > 0 {
			dur = endedAt - startedAt
		}
		su := PRTestSuiteResult{
			Name:         kind + ":" + id,
			BuildJobID:   id,
			Kind:         kind,
			DurationMs:   dur,
			ExitCode:     exitCode,
			LogBlob:      logBlob,
			ArtifactRefs: parseArtifactRefs(artifactsRaw),
			Summary:      summary,
		}
		// Extract structured counts if summary is JSON with passed/failed/skipped; else infer 1 pass/fail from exit code/state.
		var parsed struct {
			Passed  *int `json:"passed"`
			Failed  *int `json:"failed"`
			Skipped *int `json:"skipped"`
		}
		if summary != "" && json.Unmarshal([]byte(summary), &parsed) == nil && (parsed.Passed != nil || parsed.Failed != nil || parsed.Skipped != nil) {
			if parsed.Passed != nil {
				su.Passed = *parsed.Passed
			}
			if parsed.Failed != nil {
				su.Failed = *parsed.Failed
			}
			if parsed.Skipped != nil {
				su.Skipped = *parsed.Skipped
			}
		} else if exitCode == 0 && (state == "succeeded" || state == "Succeeded" || state == "passed" || state == "") {
			su.Passed = 1
		} else {
			su.Failed = 1
		}
		out = append(out, su)
	}
	return out, rows.Err()
}

func parseArtifactRefs(raw string) []string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil
	}
	var list []string
	if err := json.Unmarshal([]byte(raw), &list); err == nil {
		return list
	}
	var objs []struct {
		SHA256 string `json:"sha256"`
		Name   string `json:"name"`
		Ref    string `json:"ref"`
	}
	if err := json.Unmarshal([]byte(raw), &objs); err == nil && len(objs) > 0 {
		out := make([]string, 0, len(objs))
		for _, o := range objs {
			switch {
			case o.SHA256 != "":
				out = append(out, o.SHA256)
			case o.Ref != "":
				out = append(out, o.Ref)
			case o.Name != "":
				out = append(out, o.Name)
			}
		}
		return out
	}
	return []string{raw}
}
