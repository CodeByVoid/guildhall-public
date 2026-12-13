package archive

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/oklog/ulid/v2"

	"github.com/CodeByVoid/guildhall/backend/internal/blob"
	"github.com/CodeByVoid/guildhall/backend/internal/reports"
	"github.com/CodeByVoid/guildhall/backend/internal/store"
)

const releaseNotesSystemPrompt = `You are Guild Hall's control-plane reporter drafting P6 release notes from merged pull requests, commits, shared decisions, and project daily logs.
Rules:
1. Return ONLY a single valid JSON object matching schema "release_notes.v1" with keys:
   {"title": string, "version": string, "summary": string, "highlights": string[], "changes": string[], "fixes": string[], "breaking_changes": string[], "pr_refs": string[]}.
2. Do NOT include any sender names, member IDs, emails, secrets, tokens, or internal IP addresses.
3. Base the draft strictly on the supplied JSON input. A human will review and edit your draft before it becomes a stage document.`

const maxReleaseNotesSchemaAttempts = 2

// BuildReleaseNotesInput deterministically builds a sender-identity-free, private-thread-free,
// secret-scrubbed JSON input payload for P6 release notes generation (Master Plan 2.1 P6, 16.1;
// Dev Plan §0.2 item 5, D2).
func (s *Service) BuildReleaseNotesInput(
	ctx context.Context,
	projectID, stageName, versionLabel string,
) (input ReleaseNotesInput, orgID string, err error) {
	projectID = strings.TrimSpace(projectID)
	stageName = NormalizeStageName(stageName)
	if stageName == "" {
		stageName = StageRelease
	}
	if projectID == "" {
		return ReleaseNotesInput{}, "", newError(ErrInvalidArgument, "project_id is required", nil)
	}

	input = ReleaseNotesInput{
		ReportKind:   ReleaseNotesReportKind,
		ProjectID:    projectID,
		Stage:        stageName,
		VersionLabel: s.filter.FilterText(strings.TrimSpace(versionLabel)),
		MergedPRs:    []ReleaseNotesPRInput{},
		Commits:      []ReleaseNotesCommitInput{},
		Decisions:    []ReleaseNotesDecInput{},
		DailyLog:     []ReleaseNotesLogInput{},
	}

	var found bool
	err = s.store.Read(ctx, func(rd *store.Reader) error {
		var projName string
		qerr := rd.QueryRowContext(ctx, `
			SELECT COALESCE(name, ''), COALESCE(org_id, '')
			  FROM project
			 WHERE id = ?`, projectID).Scan(&projName, &orgID)
		if errors.Is(qerr, sql.ErrNoRows) {
			return nil
		}
		if qerr != nil {
			return qerr
		}
		found = true
		input.ProjectName = s.filter.FilterText(projName)

		// 1. Merged PRs strictly from SHARED threads or repo-level PRs (NO initiator_ids, NO private threads).
		prRows, err := rd.QueryContext(ctx, `
			SELECT p.repository_id, p.number, COALESCE(p.thread_id, ''), COALESCE(t.title, ''), COALESCE(p.state, '')
			  FROM pr_record p
			  INNER JOIN repository r ON r.id = p.repository_id
			  LEFT JOIN thread t ON t.id = p.thread_id
			 WHERE r.project_id = ?
			   AND LOWER(COALESCE(p.state, '')) = 'merged'
			   AND (p.thread_id IS NULL OR p.thread_id = '' OR t.visibility = 'shared')
			 ORDER BY p.repository_id ASC, p.number ASC`, projectID)
		if err != nil {
			return fmt.Errorf("archive: query merged PRs for release notes: %w", err)
		}
		defer func() { _ = prRows.Close() }()
		for prRows.Next() {
			var item ReleaseNotesPRInput
			if serr := prRows.Scan(&item.RepositoryID, &item.Number, &item.ThreadID, &item.ThreadTitle, &item.State); serr != nil {
				return serr
			}
			item.ThreadTitle = s.filter.FilterText(item.ThreadTitle)
			input.MergedPRs = append(input.MergedPRs, item)
		}
		if err := prRows.Err(); err != nil {
			return err
		}
		_ = prRows.Close()

		// 2. Commits strictly from SHARED threads or repo-level commits (NO initiator_id / cosender_ids).
		cRows, err := rd.QueryContext(ctx, `
			SELECT c.sha, c.repository_id, COALESCE(c.thread_id, ''), COALESCE(c.pushed_at, 0)
			  FROM commit_record c
			  INNER JOIN repository r ON r.id = c.repository_id
			  LEFT JOIN thread t ON t.id = c.thread_id
			 WHERE r.project_id = ?
			   AND (c.thread_id IS NULL OR c.thread_id = '' OR t.visibility = 'shared')
			 ORDER BY COALESCE(c.pushed_at, 0) ASC, c.sha ASC`, projectID)
		if err != nil {
			return fmt.Errorf("archive: query commits for release notes: %w", err)
		}
		defer func() { _ = cRows.Close() }()
		for cRows.Next() {
			var item ReleaseNotesCommitInput
			if serr := cRows.Scan(&item.SHA, &item.RepositoryID, &item.ThreadID, &item.PushedAt); serr != nil {
				return serr
			}
			input.Commits = append(input.Commits, item)
		}
		if err := cRows.Err(); err != nil {
			return err
		}
		_ = cRows.Close()

		// 3. Shared-thread pinned decisions WITHOUT `who` member identity (D2 + §0.2 item 5).
		dRows, err := rd.QueryContext(ctx, `
			SELECT d.id, COALESCE(d.what, ''), COALESCE(d.why, ''), COALESCE(d.at, 0)
			  FROM decision d
			  INNER JOIN thread t ON t.id = d.thread_id
			 WHERE t.project_id = ? AND t.visibility = 'shared'
			 ORDER BY COALESCE(d.at, 0) ASC, d.id ASC`, projectID)
		if err != nil {
			return fmt.Errorf("archive: query decisions for release notes: %w", err)
		}
		defer func() { _ = dRows.Close() }()
		for dRows.Next() {
			var item ReleaseNotesDecInput
			if serr := dRows.Scan(&item.ID, &item.What, &item.Why, &item.At); serr != nil {
				return serr
			}
			item.What = s.filter.FilterText(item.What)
			item.Why = s.filter.FilterText(item.Why)
			input.Decisions = append(input.Decisions, item)
		}
		if err := dRows.Err(); err != nil {
			return err
		}
		_ = dRows.Close()

		// 4. Daily log entries strictly excluding any ref pointing to a private thread (D2).
		lRows, err := rd.QueryContext(ctx, `
			SELECT COALESCE(dle.day, ''), COALESCE(dle.kind, ''), COALESCE(dle.body, '')
			  FROM daily_log_entry dle
			 WHERE dle.project_id = ?
			   AND NOT EXISTS (
			       SELECT 1 FROM thread t
			        WHERE t.visibility = 'private'
			          AND (t.id = dle.ref OR dle.ref = 'thread:' || t.id)
			   )
			 ORDER BY COALESCE(dle.day, '') ASC, dle.id ASC`, projectID)
		if err != nil {
			return fmt.Errorf("archive: query daily log for release notes: %w", err)
		}
		defer func() { _ = lRows.Close() }()
		for lRows.Next() {
			var item ReleaseNotesLogInput
			if serr := lRows.Scan(&item.Day, &item.Kind, &item.Body); serr != nil {
				return serr
			}
			item.Body = s.filter.FilterText(item.Body)
			input.DailyLog = append(input.DailyLog, item)
		}
		return lRows.Err()
	})
	if err != nil {
		return ReleaseNotesInput{}, "", err
	}
	if !found {
		return ReleaseNotesInput{}, "", newError(ErrNotFound, fmt.Sprintf("project %s not found", projectID), nil)
	}
	return input, orgID, nil
}

// DraftReleaseNotes runs the Hermes `reporter` profile via `reports.ReporterRunner` over a strictly
// sender-free, private-thread-free input built from merged PRs, commits, shared decisions, and daily
// logs, validates the output JSON schema (with one retry on schema invalid), meters usage to the
// project's organization, and stores the draft in state `"draft"` awaiting human review and edit.
//
// Invariant P6: a reporter draft NEVER attaches itself as a stage document automatically.
func (s *Service) DraftReleaseNotes(ctx context.Context, in DraftReleaseNotesInput) (ReleaseNotesDraft, error) {
	projectID := strings.TrimSpace(in.ProjectID)
	stageName := NormalizeStageName(in.Stage)
	if stageName == "" {
		stageName = StageRelease
	}
	docName := strings.TrimSpace(in.DocumentName)
	if docName == "" {
		docName = "ReleaseNotes.md"
	}
	docName, err := sanitizeDocumentName(docName)
	if err != nil {
		return ReleaseNotesDraft{}, err
	}
	if projectID == "" {
		return ReleaseNotesDraft{}, newError(ErrInvalidArgument, "project_id is required", nil)
	}
	if err := s.requireProjectContributor(ctx, in.ActorID, projectID); err != nil {
		return ReleaseNotesDraft{}, err
	}
	if s.reporter == nil {
		return ReleaseNotesDraft{}, newError(ErrReporterUnavailable, "reporter runner is required for P6 release notes", nil)
	}
	if err := s.ensureProjectStages(ctx, projectID); err != nil {
		return ReleaseNotesDraft{}, err
	}

	rnInput, orgID, err := s.BuildReleaseNotesInput(ctx, projectID, stageName, in.VersionLabel)
	if err != nil {
		return ReleaseNotesDraft{}, err
	}
	inputJSON, err := json.Marshal(rnInput)
	if err != nil {
		return ReleaseNotesDraft{}, fmt.Errorf("archive: marshal release notes input: %w", err)
	}

	nowTime := s.now().UTC()
	nowMs := nowTime.UnixMilli()
	day := nowTime.Format("2006-01-02")
	scope := fmt.Sprintf("project:%s:stage:%s", projectID, stageName)
	runID := "run_" + ulid.Make().String()

	if err := s.store.Tx(ctx, func(w *store.Writer) error {
		_, ierr := w.ExecContext(ctx, `
			INSERT INTO run (id, kind, ref_id, initiator_id, state, started_at, ended_at, summary)
			VALUES (?, ?, ?, 'system', 'running', ?, NULL, NULL)`,
			runID, "reporter:"+ReleaseNotesReportKind, scope, nowMs)
		return ierr
	}); err != nil {
		return ReleaseNotesDraft{}, fmt.Errorf("archive: insert reporter run %s: %w", runID, err)
	}

	var (
		validated *ReleaseNotesStructured
		feedback  string
		totalIn   int64
		totalOut  int64
		totalCost int64
		lastModel string
		lastAcct  string
		lastErr   error
	)

	for attempt := 1; attempt <= maxReleaseNotesSchemaAttempts; attempt++ {
		req := reports.RunRequest{
			RunID:              runID,
			Attempt:            attempt,
			Kind:               reports.ReportKind(ReleaseNotesReportKind),
			Scope:              scope,
			ProjectID:          projectID,
			OrgID:              orgID,
			Day:                day,
			Profile:            reports.DefaultReporterProfileName,
			TemplateID:         ReleaseNotesReportKind,
			TemplateVersion:    1,
			SystemPrompt:       releaseNotesSystemPrompt,
			InputJSON:          inputJSON,
			ValidationFeedback: feedback,
			TokenCap:           s.releaseNotesTokenCap,
			SchemaID:           "release_notes.v1",
		}
		res, rerr := s.reporter.Run(ctx, req)
		totalIn += res.TokensIn
		totalOut += res.TokensOut
		totalCost += res.CostMicro
		if res.Model != "" {
			lastModel = res.Model
		}
		if res.ProviderAccountID != "" {
			lastAcct = res.ProviderAccountID
		}
		if rerr != nil {
			lastErr = newError(ErrReporterUnavailable, fmt.Sprintf("reporter run failed: %v", rerr), rerr)
			break
		}
		parsed, verr := validateReleaseNotesJSON(res.RawOutput, s.releaseNotesTokenCap, s.filter)
		if verr == nil {
			validated = &parsed
			lastErr = nil
			break
		}
		lastErr = verr
		feedback = verr.Error()
	}

	endedMs := s.now().UTC().UnixMilli()
	if validated == nil {
		errSummary := "release notes draft failed"
		if lastErr != nil {
			errSummary = lastErr.Error()
		}
		_ = s.store.Tx(ctx, func(w *store.Writer) error {
			_, _ = w.ExecContext(ctx, `UPDATE run SET state = 'failed', ended_at = ?, summary = ? WHERE id = ?`,
				endedMs, errSummary, runID)
			return nil
		})
		if lastErr != nil {
			return ReleaseNotesDraft{}, lastErr
		}
		return ReleaseNotesDraft{}, newError(ErrReporterUnavailable, errSummary, nil)
	}

	markdown := s.filter.FilterText(renderReleaseNotesMarkdown(*validated))
	draftID := "rnt_" + ulid.Make().String()
	draft := ReleaseNotesDraft{
		ID:            draftID,
		ProjectID:     projectID,
		Stage:         stageName,
		DocumentName:  docName,
		Version:       1,
		State:         ReleaseNotesDraftState,
		Title:         validated.Title,
		DraftMarkdown: markdown,
		Markdown:      markdown,
		Structured:    validated,
		RunID:         runID,
		CreatedBy:     in.ActorID,
		CreatedAt:     endedMs,
	}
	bodyBytes, err := json.Marshal(draft)
	if err != nil {
		return ReleaseNotesDraft{}, fmt.Errorf("archive: marshal release notes draft: %w", err)
	}

	err = s.store.Tx(ctx, func(w *store.Writer) error {
		if _, err := w.ExecContext(ctx, `
			UPDATE run SET state = 'completed', ended_at = ?, summary = ? WHERE id = ?`,
			endedMs, "drafted release notes "+draftID, runID); err != nil {
			return err
		}
		if totalIn > 0 || totalOut > 0 || totalCost > 0 {
			usageID := "usg_" + ulid.Make().String()
			if _, err := w.ExecContext(ctx, `
				INSERT INTO usage (id, turn_id, run_id, org_id, provider_account_id, model, tokens_in, tokens_out, cost_micro, at)
				VALUES (?, NULL, ?, ?, ?, ?, ?, ?, ?, ?)`,
				usageID, runID, orgID, lastAcct, lastModel, totalIn, totalOut, totalCost, endedMs); err != nil {
				return err
			}
		}
		if _, err := w.ExecContext(ctx, `
			INSERT INTO report (id, kind, scope, day, state, body, run_id)
			VALUES (?, ?, ?, ?, ?, ?, ?)`,
			draftID, ReleaseNotesReportKind, scope, day, string(draft.State), string(bodyBytes), runID); err != nil {
			return fmt.Errorf("archive: store release notes draft %s: %w", draftID, err)
		}
		return s.recordAuditTx(ctx, w, AuditEvent{
			Actor:  in.ActorID,
			Action: AuditReleaseNotesDrafted,
			Target: draftID,
			Details: map[string]any{
				"project_id": projectID,
				"stage":      stageName,
				"run_id":     runID,
				"pr_count":   len(rnInput.MergedPRs),
			},
		})
	})
	if err != nil {
		return ReleaseNotesDraft{}, err
	}

	s.recordAuditNonTx(ctx, AuditEvent{
		Actor:  in.ActorID,
		Action: AuditReleaseNotesDrafted,
		Target: draftID,
		Details: map[string]any{
			"project_id": projectID,
			"stage":      stageName,
			"run_id":     runID,
		},
	})
	return draft, nil
}

// GetReleaseNotes returns one persisted P6 release notes record by ID.
func (s *Service) GetReleaseNotes(ctx context.Context, actorID, draftID string) (ReleaseNotesDraft, error) {
	draft, err := s.loadReleaseNotes(ctx, draftID)
	if err != nil {
		return ReleaseNotesDraft{}, err
	}
	if err := s.requireProjectRead(ctx, actorID, draft.ProjectID); err != nil {
		return ReleaseNotesDraft{}, err
	}
	return draft, nil
}

// ListReleaseNotes lists P6 release notes drafts/published records for projectID (optionally filtered by stage).
func (s *Service) ListReleaseNotes(ctx context.Context, actorID, projectID, stageName string) ([]ReleaseNotesDraft, error) {
	projectID = strings.TrimSpace(projectID)
	if projectID == "" {
		return nil, newError(ErrInvalidArgument, "project_id is required", nil)
	}
	if err := s.requireProjectRead(ctx, actorID, projectID); err != nil {
		return nil, err
	}

	scopePrefix := "project:" + projectID + ":stage:"
	if trimmed := NormalizeStageName(stageName); trimmed != "" {
		scopePrefix += trimmed
	}

	var out []ReleaseNotesDraft
	err := s.store.Read(ctx, func(rd *store.Reader) error {
		rows, qerr := rd.QueryContext(ctx, `
			SELECT body FROM report
			 WHERE kind = ? AND scope LIKE ?
			 ORDER BY id DESC`, ReleaseNotesReportKind, scopePrefix+"%")
		if qerr != nil {
			return qerr
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			var body string
			if serr := rows.Scan(&body); serr != nil {
				return serr
			}
			var d ReleaseNotesDraft
			if uerr := json.Unmarshal([]byte(body), &d); uerr == nil {
				out = append(out, d)
			}
		}
		return rows.Err()
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// SaveReleaseNotes records an explicit person edit to a P6 release notes draft, enforcing
// optimistic concurrency (`ExpectedVersion`) and moving the draft to state `"edited"`.
func (s *Service) SaveReleaseNotes(ctx context.Context, in SaveReleaseNotesInput) (ReleaseNotesDraft, error) {
	if err := s.requireHumanMember(ctx, in.ActorID); err != nil {
		return ReleaseNotesDraft{}, err
	}
	draft, err := s.loadReleaseNotes(ctx, in.DraftID)
	if err != nil {
		return ReleaseNotesDraft{}, err
	}
	if err := s.requireProjectContributor(ctx, in.ActorID, draft.ProjectID); err != nil {
		return ReleaseNotesDraft{}, err
	}
	if draft.State == ReleaseNotesPublishedState {
		return ReleaseNotesDraft{}, newError(ErrAlreadyClosed, "release notes are already published and immutable", nil)
	}
	if in.ExpectedVersion > 0 && in.ExpectedVersion != draft.Version {
		return ReleaseNotesDraft{}, newVersionConflictError(
			fmt.Sprintf("release notes %s version conflict: expected %d current %d", draft.ID, in.ExpectedVersion, draft.Version))
	}
	markdown := strings.TrimSpace(in.Markdown)
	if markdown == "" {
		return ReleaseNotesDraft{}, newError(ErrInvalidArgument, "markdown content is required", nil)
	}

	nowMs := s.now().UTC().UnixMilli()
	if t := strings.TrimSpace(in.Title); t != "" {
		draft.Title = t
	}
	draft.Markdown = markdown
	draft.Version++
	draft.State = ReleaseNotesEditedState
	draft.EditedBy = in.ActorID
	draft.EditedAt = &nowMs

	encoded, err := json.Marshal(draft)
	if err != nil {
		return ReleaseNotesDraft{}, fmt.Errorf("archive: marshal saved release notes: %w", err)
	}

	err = s.store.Tx(ctx, func(w *store.Writer) error {
		if _, err := w.ExecContext(ctx, `
			UPDATE report SET state = ?, body = ? WHERE id = ? AND kind = ?`,
			string(draft.State), string(encoded), draft.ID, ReleaseNotesReportKind); err != nil {
			return fmt.Errorf("archive: update release notes %s: %w", draft.ID, err)
		}
		return s.recordAuditTx(ctx, w, AuditEvent{
			Actor:  in.ActorID,
			Action: AuditReleaseNotesSaved,
			Target: draft.ID,
			Details: map[string]any{
				"project_id": draft.ProjectID,
				"stage":      draft.Stage,
				"version":    draft.Version,
				"edited_by":  in.ActorID,
			},
		})
	})
	if err != nil {
		return ReleaseNotesDraft{}, err
	}

	s.recordAuditNonTx(ctx, AuditEvent{
		Actor:  in.ActorID,
		Action: AuditReleaseNotesSaved,
		Target: draft.ID,
		Details: map[string]any{
			"project_id": draft.ProjectID,
			"stage":      draft.Stage,
			"version":    draft.Version,
		},
	})
	return draft, nil
}

// PublishReleaseNotes approves and publishes a human-edited (or explicitly human-confirmed) P6
// release notes draft as an official stage document (`ReleaseNotes.md` on the target stage).
//
// Invariants (Master Plan 2.1 P6, Dev Plan WP-301):
//   - Actor MUST be a real active human member with lead/admin permission (never `"system"` / `"reporter"`).
//   - A raw unedited reporter draft CANNOT be published without prior `SaveReleaseNotes` OR
//     explicit `ConfirmedByPerson: true`.
func (s *Service) PublishReleaseNotes(ctx context.Context, in PublishReleaseNotesInput) (PublishReleaseNotesResult, error) {
	if err := s.requireHumanMember(ctx, in.ActorID); err != nil {
		return PublishReleaseNotesResult{}, err
	}
	draft, err := s.loadReleaseNotes(ctx, in.DraftID)
	if err != nil {
		return PublishReleaseNotesResult{}, err
	}
	if err := s.requireProjectLead(ctx, in.ActorID, draft.ProjectID); err != nil {
		return PublishReleaseNotesResult{}, err
	}
	if draft.State == ReleaseNotesPublishedState {
		return PublishReleaseNotesResult{}, newError(ErrAlreadyClosed, "release notes are already published", nil)
	}
	if in.ExpectedVersion > 0 && in.ExpectedVersion != draft.Version {
		return PublishReleaseNotesResult{}, newVersionConflictError(
			fmt.Sprintf("release notes %s version conflict: expected %d current %d", draft.ID, in.ExpectedVersion, draft.Version))
	}

	nowMs := s.now().UTC().UnixMilli()
	if editedMD := strings.TrimSpace(in.Markdown); editedMD != "" {
		if !in.ConfirmedByPerson {
			return PublishReleaseNotesResult{}, newError(ErrHumanConfirmationRequired,
				"inline edit during PublishReleaseNotes requires ConfirmedByPerson=true", nil)
		}
		draft.Markdown = editedMD
		draft.EditedBy = in.ActorID
		draft.EditedAt = &nowMs
	}
	if editedTitle := strings.TrimSpace(in.Title); editedTitle != "" {
		draft.Title = editedTitle
	}

	// Enforce mandatory human review/edit/confirmation before any reporter draft becomes a stage document.
	if draft.State == ReleaseNotesDraftState && draft.EditedBy == "" && !in.ConfirmedByPerson {
		return PublishReleaseNotesResult{}, newError(ErrHumanConfirmationRequired,
			"raw reporter release notes draft must be edited via SaveReleaseNotes or explicitly confirmed by a person before publishing", nil)
	}
	if strings.TrimSpace(draft.Markdown) == "" {
		return PublishReleaseNotesResult{}, newError(ErrInvalidArgument, "release notes markdown cannot be empty", nil)
	}

	if err := s.ensureProjectStages(ctx, draft.ProjectID); err != nil {
		return PublishReleaseNotesResult{}, err
	}

	docBytes := []byte(strings.TrimSpace(draft.Markdown) + "\n")
	blobMeta, err := s.blobs.Put(ctx, bytes.NewReader(docBytes), blob.PutOptions{
		Class: blob.ClassAttachment,
	})
	if err != nil {
		return PublishReleaseNotesResult{}, fmt.Errorf("archive: store release notes blob: %w", err)
	}

	var docID string
	var isRequired bool
	err = s.store.Tx(ctx, func(w *store.Writer) error {
		var stateStr, reqRaw string
		if err := w.QueryRowContext(ctx, `
			SELECT COALESCE(state, 'open'), COALESCE(required_docs, '')
			  FROM stage
			 WHERE project_id = ? AND stage = ?`, draft.ProjectID, draft.Stage).Scan(&stateStr, &reqRaw); err != nil {
			return err
		}
		if StageState(stateStr) == StageStateClosed {
			return newError(ErrAlreadyClosed, fmt.Sprintf("stage %q is closed; reopen before publishing release notes", draft.Stage), nil)
		}

		smeta := parseStageMeta(reqRaw)
		if smeta.DocMeta == nil {
			smeta.DocMeta = make(map[string]stageDocMeta)
		}
		for _, rd := range smeta.Docs {
			if rd == draft.DocumentName {
				isRequired = true
				break
			}
		}

		var existingID string
		var oldBlob sql.NullString
		qerr := w.QueryRowContext(ctx, `
			SELECT id, blob FROM stage_document
			 WHERE project_id = ? AND stage = ? AND name = ?`,
			draft.ProjectID, draft.Stage, draft.DocumentName).Scan(&existingID, &oldBlob)
		switch {
		case errors.Is(qerr, sql.ErrNoRows):
			docID = "doc_" + ulid.Make().String()
			if _, ierr := w.ExecContext(ctx, `
				INSERT INTO stage_document (id, project_id, stage, name, blob, sha256, waived_by)
				VALUES (?, ?, ?, ?, ?, ?, NULL)`,
				docID, draft.ProjectID, draft.Stage, draft.DocumentName, blobMeta.SHA256, blobMeta.SHA256); ierr != nil {
				return fmt.Errorf("archive: insert release notes stage_document: %w", ierr)
			}
		case qerr != nil:
			return qerr
		default:
			docID = existingID
			if _, uerr := w.ExecContext(ctx, `
				UPDATE stage_document SET blob = ?, sha256 = ?, waived_by = NULL WHERE id = ?`,
				blobMeta.SHA256, blobMeta.SHA256, docID); uerr != nil {
				return fmt.Errorf("archive: update release notes stage_document: %w", uerr)
			}
			if oldBlob.Valid && oldBlob.String != "" && oldBlob.String != blobMeta.SHA256 {
				_ = s.blobs.ReleaseRef(ctx, w, oldBlob.String)
			}
		}

		if err := s.blobs.AddRef(ctx, w, blobMeta.SHA256); err != nil {
			return fmt.Errorf("archive: pin release notes blob ref: %w", err)
		}

		smeta.DocMeta[docID] = stageDocMeta{
			ContentType: "text/markdown",
			UploadedBy:  in.ActorID,
			UploadedAt:  nowMs,
		}
		encodedMeta, err := marshalStageMeta(smeta)
		if err != nil {
			return err
		}
		if _, err := w.ExecContext(ctx, `
			UPDATE stage SET required_docs = ? WHERE project_id = ? AND stage = ?`,
			encodedMeta, draft.ProjectID, draft.Stage); err != nil {
			return err
		}

		draft.Version++
		draft.State = ReleaseNotesPublishedState
		draft.PublishedBy = in.ActorID
		draft.PublishedAt = &nowMs
		draft.DocumentID = docID
		draft.BlobSHA256 = blobMeta.SHA256

		encodedDraft, err := json.Marshal(draft)
		if err != nil {
			return err
		}
		if _, err := w.ExecContext(ctx, `
			UPDATE report SET state = ?, body = ? WHERE id = ? AND kind = ?`,
			string(draft.State), string(encodedDraft), draft.ID, ReleaseNotesReportKind); err != nil {
			return err
		}

		if err := s.recordAuditTx(ctx, w, AuditEvent{
			Actor:  in.ActorID,
			Action: AuditReleaseNotesPublished,
			Target: draft.ID,
			Details: map[string]any{
				"project_id":          draft.ProjectID,
				"stage":               draft.Stage,
				"document_id":         docID,
				"document_name":       draft.DocumentName,
				"blob_sha256":         blobMeta.SHA256,
				"edited_by":           draft.EditedBy,
				"published_by":        in.ActorID,
				"confirmed_by_person": in.ConfirmedByPerson || draft.EditedBy != "",
			},
		}); err != nil {
			return err
		}

		return appendProjectJSONEvent(ctx, w, draft.ProjectID, EventReleaseNotesPublished, map[string]any{
			"project_id":       draft.ProjectID,
			"stage":            draft.Stage,
			"release_notes_id": draft.ID,
			"document_id":      docID,
			"blob_sha256":      blobMeta.SHA256,
		})
	})
	if err != nil {
		return PublishReleaseNotesResult{}, err
	}

	s.recordAuditNonTx(ctx, AuditEvent{
		Actor:  in.ActorID,
		Action: AuditReleaseNotesPublished,
		Target: draft.ID,
		Details: map[string]any{
			"project_id":   draft.ProjectID,
			"stage":        draft.Stage,
			"document_id":  docID,
			"blob_sha256":  blobMeta.SHA256,
			"published_by": in.ActorID,
		},
	})

	return PublishReleaseNotesResult{
		ReleaseNotes: draft,
		Document: StageDocument{
			ID:        docID,
			ProjectID: draft.ProjectID,
			Stage:     draft.Stage,
			Name:      draft.DocumentName,
			Required:  isRequired,
			Blob: &BlobRef{
				SHA256:      blobMeta.SHA256,
				SizeBytes:   blobMeta.Size,
				ContentType: "text/markdown",
				Name:        draft.DocumentName,
			},
		},
	}, nil
}

func (s *Service) loadReleaseNotes(ctx context.Context, draftID string) (ReleaseNotesDraft, error) {
	draftID = strings.TrimSpace(draftID)
	if draftID == "" {
		return ReleaseNotesDraft{}, newError(ErrInvalidArgument, "draft_id is required", nil)
	}
	var body string
	var found bool
	err := s.store.Read(ctx, func(rd *store.Reader) error {
		qerr := rd.QueryRowContext(ctx, `
			SELECT body FROM report WHERE id = ? AND kind = ?`,
			draftID, ReleaseNotesReportKind).Scan(&body)
		if errors.Is(qerr, sql.ErrNoRows) {
			return nil
		}
		if qerr != nil {
			return qerr
		}
		found = true
		return nil
	})
	if err != nil {
		return ReleaseNotesDraft{}, err
	}
	if !found {
		return ReleaseNotesDraft{}, newError(ErrNotFound, fmt.Sprintf("release notes draft %s not found", draftID), nil)
	}
	var draft ReleaseNotesDraft
	if err := json.Unmarshal([]byte(body), &draft); err != nil {
		return ReleaseNotesDraft{}, fmt.Errorf("archive: decode release notes %s: %w", draftID, err)
	}
	return draft, nil
}

func (s *Service) requireHumanMember(ctx context.Context, actorID string) error {
	trimmed := strings.TrimSpace(actorID)
	if trimmed == "" || trimmed == "system" || trimmed == "reporter" || strings.HasPrefix(trimmed, "agent:") {
		return newError(ErrRoleDenied, "only a human member may edit or publish P6 release notes", nil)
	}
	var status string
	var found bool
	err := s.store.Read(ctx, func(rd *store.Reader) error {
		qerr := rd.QueryRowContext(ctx, `SELECT COALESCE(status, '') FROM member WHERE id = ?`, trimmed).Scan(&status)
		if errors.Is(qerr, sql.ErrNoRows) {
			return nil
		}
		if qerr != nil {
			return qerr
		}
		found = true
		return nil
	})
	if err != nil {
		return err
	}
	if !found {
		return newError(ErrRoleDenied, fmt.Sprintf("actor %q is not a provisioned human member", trimmed), nil)
	}
	if status == "deactivated" {
		return newError(ErrMemberDeactivated, "deactivated member cannot edit or publish release notes", nil)
	}
	if status != "active" {
		return newError(ErrRoleDenied, fmt.Sprintf("member %q status %q is not active", trimmed, status), nil)
	}
	return nil
}

func validateReleaseNotesJSON(raw string, tokenCap int, filter interface{ FilterText(string) string }) (ReleaseNotesStructured, error) {
	cleaned := stripMarkdownCodeFence(strings.TrimSpace(raw))
	if cleaned == "" {
		return ReleaseNotesStructured{}, newError(ErrInvalidArgument, "reporter returned empty release notes draft", nil)
	}
	// Approximate 4 chars/token ceiling matching internal/reports schema validation.
	if tokenCap > 0 && len(cleaned) > tokenCap*8 {
		return ReleaseNotesStructured{}, newError(ErrInvalidArgument,
			fmt.Sprintf("release notes draft exceeds token cap (%d chars > %d)", len(cleaned), tokenCap*8), nil)
	}

	dec := json.NewDecoder(strings.NewReader(cleaned))
	dec.DisallowUnknownFields()
	var parsed ReleaseNotesStructured
	if err := dec.Decode(&parsed); err != nil {
		return ReleaseNotesStructured{}, newError(ErrInvalidArgument, fmt.Sprintf("invalid release_notes.v1 JSON: %v", err), err)
	}
	if strings.TrimSpace(parsed.Title) == "" {
		return ReleaseNotesStructured{}, newError(ErrInvalidArgument, "release_notes.v1 missing required field: title", nil)
	}
	if strings.TrimSpace(parsed.Summary) == "" {
		return ReleaseNotesStructured{}, newError(ErrInvalidArgument, "release_notes.v1 missing required field: summary", nil)
	}
	if parsed.Highlights == nil {
		return ReleaseNotesStructured{}, newError(ErrInvalidArgument, "release_notes.v1 missing required array field: highlights", nil)
	}
	if parsed.Changes == nil {
		return ReleaseNotesStructured{}, newError(ErrInvalidArgument, "release_notes.v1 missing required array field: changes", nil)
	}

	if filter != nil {
		parsed.Title = filter.FilterText(strings.TrimSpace(parsed.Title))
		parsed.Version = filter.FilterText(strings.TrimSpace(parsed.Version))
		parsed.Summary = filter.FilterText(strings.TrimSpace(parsed.Summary))
		parsed.Highlights = filterStringSlice(parsed.Highlights, filter)
		parsed.Changes = filterStringSlice(parsed.Changes, filter)
		parsed.Fixes = filterStringSlice(parsed.Fixes, filter)
		parsed.BreakingChanges = filterStringSlice(parsed.BreakingChanges, filter)
		parsed.PRRefs = filterStringSlice(parsed.PRRefs, filter)
	}
	return parsed, nil
}

func filterStringSlice(in []string, filter interface{ FilterText(string) string }) []string {
	if in == nil {
		return nil
	}
	out := make([]string, 0, len(in))
	for _, s := range in {
		if trimmed := strings.TrimSpace(filter.FilterText(s)); trimmed != "" {
			out = append(out, trimmed)
		}
	}
	return out
}

func stripMarkdownCodeFence(s string) string {
	if !strings.HasPrefix(s, "```") {
		return s
	}
	if nl := strings.IndexByte(s, '\n'); nl >= 0 {
		s = s[nl+1:]
	}
	if end := strings.LastIndex(s, "```"); end >= 0 {
		s = s[:end]
	}
	return strings.TrimSpace(s)
}

func renderReleaseNotesMarkdown(rn ReleaseNotesStructured) string {
	var b strings.Builder
	title := rn.Title
	if rn.Version != "" && !strings.Contains(title, rn.Version) {
		title = fmt.Sprintf("%s (%s)", title, rn.Version)
	}
	fmt.Fprintf(&b, "# %s\n\n%s\n", title, rn.Summary)

	writeSection := func(heading string, items []string) {
		if len(items) == 0 {
			return
		}
		fmt.Fprintf(&b, "\n## %s\n\n", heading)
		for _, item := range items {
			fmt.Fprintf(&b, "- %s\n", item)
		}
	}
	writeSection("Highlights", rn.Highlights)
	writeSection("Changes", rn.Changes)
	writeSection("Fixes", rn.Fixes)
	writeSection("Breaking Changes", rn.BreakingChanges)
	writeSection("Pull Requests", rn.PRRefs)
	return b.String()
}
