package automation

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/CodeByVoid/guildhall/backend/internal/policy"
	"github.com/CodeByVoid/guildhall/backend/internal/store"
)

const (
	runKindMeetingNotes = "meeting_notes_proposal"
)

// IngestMeetingNotesInput supplies meeting notes or Feishu minutes to extract P8 proposals from.
type IngestMeetingNotesInput struct {
	ProjectID      string
	Title          string
	SourceRef      string // e.g. Feishu minute_token / doc_token
	SourceThreadID string // optional; MUST NOT be a private thread (D2)
	NotesText      string
	TriggeredBy    string // member ID or "feishu_minutes"
}

// ReviewMeetingProposalInput records a person's explicit decision to approve (apply) or reject
// one pending P8 meeting-notes proposal.
type ReviewMeetingProposalInput struct {
	ActorID           string // MUST be an active human member (never system/agent)
	BatchID           string
	ProposalID        string
	Approve           bool
	EditedTitle       string // optional edit before applying
	EditedDescription string // optional edit before applying
	Note              string
}

type rawMeetingProposalsPayload struct {
	Proposals []rawMeetingProposal `json:"proposals"`
}

type rawMeetingProposal struct {
	Kind           string `json:"kind"`
	Title          string `json:"title"`
	Description    string `json:"description"`
	SuggestedOwner string `json:"suggested_owner,omitempty"`
	Priority       string `json:"priority,omitempty"`
}

var (
	reSecretValue = regexp.MustCompile(`(?i)(sk-[a-z0-9_-]{12,}|ghp_[a-z0-9]{20,}|-----BEGIN [A-Z ]*PRIVATE KEY-----[\s\S]*?-----END [A-Z ]*PRIVATE KEY-----)`)
	reActionLine  = regexp.MustCompile(`(?im)^\s*(?:[-*]|\d+[.)])\s*(?:\[\s*\]\s*)?(?:(TODO|ACTION|BACKLOG|DECISION|THREAD)\s*[:：]\s*)?(.+)$`)
)

// IngestMeetingNotes implements P8 meeting notes to backlog/action/thread proposals
// (Master Plan 2.1 P8, 3.4, WP-302).
//
// Invariants:
//   - Private threads (D2) are strictly refused (`permission_denied/private_thread`).
//   - Respects P13 kill switch for the project/hub scope.
//   - Uses Hermes `reporter` profile (never direct vendor calls, never passes sender identity in prompt).
//   - Proposals ALWAYS persist in state `pending` with a pending `approval_ref` row; nothing is
//     applied to backlog, threads, or decisions until an active person calls ReviewMeetingProposal.
func (s *Service) IngestMeetingNotes(ctx context.Context, in IngestMeetingNotesInput) (MeetingNotesBatch, error) {
	projectID := strings.TrimSpace(in.ProjectID)
	if projectID == "" {
		return MeetingNotesBatch{}, newError(ErrInvalidArgument, "project_id is required", nil)
	}
	notesText := strings.TrimSpace(in.NotesText)
	if notesText == "" {
		return MeetingNotesBatch{}, newError(ErrInvalidArgument, "notes_text is required", nil)
	}

	// D2 privacy guard: NEVER ingest a private thread into shared meeting-notes proposals!
	if tid := strings.TrimSpace(in.SourceThreadID); tid != "" {
		if err := s.ensureNotPrivateThread(ctx, tid); err != nil {
			return MeetingNotesBatch{}, err
		}
	}

	// P13 kill switch guard.
	if paused, scope, reason := s.isKillSwitchPaused(ctx, projectID, in.TriggeredBy, ""); paused {
		return MeetingNotesBatch{}, newError(ErrKillSwitch, fmt.Sprintf("kill switch active for %s (%s)", scope, reason), nil)
	}

	// Scrub any accidental secret patterns before handing text to Hermes or storing proposals.
	scrubbedNotes := reSecretValue.ReplaceAllString(notesText, "[redacted]")
	title := strings.TrimSpace(in.Title)
	if title == "" {
		title = "Meeting notes proposals"
	}

	batchID := s.newPrefixedULID("mnp_")
	var parsedProposals []rawMeetingProposal
	var usageRes HermesRunResult

	if s.deps.Hermes != nil {
		// Never include sender identity in prompt text or system context (Dev Plan §0.2 item 5).
		prompt := fmt.Sprintf(
			"Extract concrete action items, backlog items, follow-up threads, and decisions from the following meeting notes.\n"+
				"Return ONLY JSON matching {\"proposals\":[{\"kind\":\"backlog_item|action_item|thread|decision\",\"title\":\"...\",\"description\":\"...\",\"suggested_owner\":\"...\",\"priority\":\"P0|P1|P2\"}]}.\n\n"+
				"Title: %s\n\nNotes:\n%s",
			title, scrubbedNotes,
		)
		res, err := s.deps.Hermes.RunStep(ctx, HermesRunRequest{
			RunID:         batchID,
			AutomationID:  "p8_meeting_notes",
			StepID:        "extract_proposals",
			ProjectID:     projectID,
			Profile:       "reporter",
			Prompt:        prompt,
			SystemContext: "proposal=P8 mode=meeting_notes_proposals auto_apply=false",
			DataClass:     policy.DataClassInternal,
		})
		if err != nil {
			return MeetingNotesBatch{}, fmt.Errorf("automation: P8 hermes extraction failed: %w", err)
		}
		usageRes = res
		parsedProposals = parseMeetingProposalsJSON(res.Output)
	}

	// Deterministic fallback parser if Hermes returned plain bullet lines or wasn't configured.
	if len(parsedProposals) == 0 {
		parsedProposals = extractDeterministicMeetingProposals(scrubbedNotes)
	}
	if len(parsedProposals) == 0 {
		return MeetingNotesBatch{}, newError(ErrInvalidArgument, "no actionable proposals could be extracted from meeting notes", nil)
	}

	now := s.now().UTC()
	nowMs := now.UnixMilli()
	deadline := now.Add(7 * 24 * time.Hour).UnixMilli()

	proposals := make([]MeetingProposal, 0, len(parsedProposals))
	for _, rp := range parsedProposals {
		pTitle := strings.TrimSpace(reSecretValue.ReplaceAllString(rp.Title, "[redacted]"))
		if pTitle == "" {
			continue
		}
		pDesc := strings.TrimSpace(reSecretValue.ReplaceAllString(rp.Description, "[redacted]"))
		kind := normalizeProposalKind(rp.Kind)
		proposals = append(proposals, MeetingProposal{
			ID:             s.newPrefixedULID("mpr_"),
			ApprovalRefID:  s.newPrefixedULID("apr_"),
			Kind:           kind,
			Title:          pTitle,
			Description:    pDesc,
			SuggestedOwner: strings.TrimSpace(rp.SuggestedOwner),
			Priority:       strings.TrimSpace(rp.Priority),
			State:          ProposalStatePending, // ALWAYS pending until a person confirms!
		})
	}
	if len(proposals) == 0 {
		return MeetingNotesBatch{}, newError(ErrInvalidArgument, "extracted proposals had empty titles", nil)
	}

	triggeredBy := strings.TrimSpace(in.TriggeredBy)
	if triggeredBy == "" {
		triggeredBy = "feishu_minutes"
	}

	batch := MeetingNotesBatch{
		ID:          batchID,
		ProjectID:   projectID,
		Title:       title,
		SourceRef:   strings.TrimSpace(in.SourceRef),
		TriggeredBy: triggeredBy,
		State:       MeetingBatchStatePendingReview,
		Proposals:   proposals,
		CreatedAt:   nowMs,
		UpdatedAt:   nowMs,
	}

	payloadJSON, err := json.Marshal(batch)
	if err != nil {
		return MeetingNotesBatch{}, fmt.Errorf("automation: marshal meeting notes batch: %w", err)
	}

	err = s.store.Tx(ctx, func(w *store.Writer) error {
		if _, execErr := w.ExecContext(ctx, `
			INSERT INTO run (id, kind, ref_id, initiator_id, state, started_at, ended_at, summary)
			VALUES (?, ?, ?, ?, ?, ?, NULL, ?)`,
			batch.ID, runKindMeetingNotes, batch.ProjectID, batch.TriggeredBy,
			batch.State, nowMs, string(payloadJSON),
		); execErr != nil {
			return fmt.Errorf("automation: insert meeting_notes_proposal run: %w", execErr)
		}
		for _, p := range batch.Proposals {
			if _, aerr := w.ExecContext(ctx, `
				INSERT INTO approval_ref (id, feishu_instance, category, origin_id, state, deadline)
				VALUES (?, '', 'meeting_notes_proposal', ?, 'pending', ?)`,
				p.ApprovalRefID, batch.ID, deadline,
			); aerr != nil {
				return fmt.Errorf("automation: insert proposal approval_ref: %w", aerr)
			}
		}
		return s.recordAuditTx(ctx, w, AuditEvent{
			Actor:  triggeredBy,
			Action: "meeting_notes.proposals_created",
			Target: batch.ID,
			Details: map[string]any{
				"project_id":     batch.ProjectID,
				"source_ref":     batch.SourceRef,
				"proposal_count": len(batch.Proposals),
			},
		})
	})
	if err != nil {
		return MeetingNotesBatch{}, err
	}

	if usageRes.TokensIn > 0 || usageRes.TokensOut > 0 || usageRes.CostMicro > 0 {
		_ = s.recordStepUsage(ctx, batch.ID, projectID, usageRes)
	}
	return batch, nil
}

// ReviewMeetingProposal applies or rejects one pending P8 proposal.
// Strictly requires a real active human member (never system, agent, or deactivated user).
func (s *Service) ReviewMeetingProposal(ctx context.Context, in ReviewMeetingProposalInput) (MeetingNotesBatch, MeetingProposal, error) {
	actorID := strings.TrimSpace(in.ActorID)
	if actorID == "" || strings.EqualFold(actorID, "system") || strings.EqualFold(actorID, "hermes") ||
		strings.EqualFold(actorID, "agent") || strings.EqualFold(actorID, "feishu_minutes") {
		return MeetingNotesBatch{}, MeetingProposal{}, newError(ErrRoleDenied, "P8 meeting-notes proposals require confirmation by a real person", nil)
	}
	actor, err := s.requireActiveActor(ctx, actorID)
	if err != nil {
		return MeetingNotesBatch{}, MeetingProposal{}, err
	}

	batchID := strings.TrimSpace(in.BatchID)
	proposalID := strings.TrimSpace(in.ProposalID)
	if batchID == "" || proposalID == "" {
		return MeetingNotesBatch{}, MeetingProposal{}, newError(ErrInvalidArgument, "batch_id and proposal_id are required", nil)
	}

	batch, err := s.loadMeetingBatch(ctx, batchID)
	if err != nil {
		return MeetingNotesBatch{}, MeetingProposal{}, err
	}

	// Verify caller is an active member authorized in this project.
	if err := s.requireProjectRead(ctx, actor, batch.ProjectID); err != nil {
		return MeetingNotesBatch{}, MeetingProposal{}, err
	}
	// Verify caller is a real member row in SQLite (cannot be a synthetic agent identity).
	if err := s.ensureHumanMemberExists(ctx, actor.MemberID); err != nil {
		return MeetingNotesBatch{}, MeetingProposal{}, err
	}

	idx := -1
	for i := range batch.Proposals {
		if batch.Proposals[i].ID == proposalID {
			idx = i
			break
		}
	}
	if idx < 0 {
		return MeetingNotesBatch{}, MeetingProposal{}, newError(ErrNotFound, fmt.Sprintf("proposal %q not found in batch %q", proposalID, batchID), nil)
	}
	prop := &batch.Proposals[idx]
	if prop.State != ProposalStatePending {
		return MeetingNotesBatch{}, MeetingProposal{}, newError(ErrAlreadyReviewed, fmt.Sprintf("proposal %q is already %s", proposalID, prop.State), nil)
	}

	if edited := strings.TrimSpace(in.EditedTitle); edited != "" {
		prop.Title = edited
	}
	if edited := strings.TrimSpace(in.EditedDescription); edited != "" {
		prop.Description = edited
	}

	nowMs := s.now().UTC().UnixMilli()
	prop.ReviewedBy = actor.MemberID
	prop.ReviewedAt = &nowMs
	prop.ReviewNote = strings.TrimSpace(in.Note)

	var appliedRef string
	var approvalState string
	var auditAction string

	if !in.Approve {
		prop.State = ProposalStateRejected
		approvalState = "rejected"
		auditAction = "meeting_notes.proposal_rejected"
	} else {
		var applyErr error
		appliedRef, applyErr = s.applyConfirmedProposal(ctx, actor.MemberID, batch.ProjectID, *prop)
		if applyErr != nil {
			return MeetingNotesBatch{}, MeetingProposal{}, applyErr
		}
		prop.State = ProposalStateApplied
		prop.AppliedRef = appliedRef
		approvalState = "approved"
		auditAction = "meeting_notes.proposal_applied"
	}

	batch.State = computeBatchState(batch.Proposals)
	batch.UpdatedAt = nowMs

	var endedAt any
	if batch.State == MeetingBatchStateApplied || batch.State == MeetingBatchStateDismissed {
		endedAt = nowMs
	}
	rawBatch, err := json.Marshal(batch)
	if err != nil {
		return MeetingNotesBatch{}, MeetingProposal{}, fmt.Errorf("automation: marshal updated batch: %w", err)
	}

	err = s.store.Tx(ctx, func(w *store.Writer) error {
		if _, uerr := w.ExecContext(ctx, `
			UPDATE run SET state = ?, ended_at = ?, summary = ? WHERE id = ?`,
			batch.State, endedAt, string(rawBatch), batch.ID,
		); uerr != nil {
			return fmt.Errorf("automation: update meeting batch: %w", uerr)
		}
		if prop.ApprovalRefID != "" {
			if _, aerr := w.ExecContext(ctx, `
				UPDATE approval_ref SET state = ? WHERE id = ?`, approvalState, prop.ApprovalRefID); aerr != nil {
				return fmt.Errorf("automation: update proposal approval_ref: %w", aerr)
			}
		}
		return s.recordAuditTx(ctx, w, AuditEvent{
			Actor:  actor.MemberID,
			Action: auditAction,
			Target: prop.ID,
			Details: map[string]any{
				"batch_id":    batch.ID,
				"project_id":  batch.ProjectID,
				"kind":        prop.Kind,
				"applied_ref": appliedRef,
				"note":        prop.ReviewNote,
			},
		})
	})
	if err != nil {
		return MeetingNotesBatch{}, MeetingProposal{}, err
	}
	return batch, *prop, nil
}

// GetMeetingProposalBatch loads one P8 meeting-notes proposal batch for an authorized member.
func (s *Service) GetMeetingProposalBatch(ctx context.Context, actorID, batchID string) (MeetingNotesBatch, error) {
	actor, err := s.requireActiveActor(ctx, actorID)
	if err != nil {
		return MeetingNotesBatch{}, err
	}
	batch, err := s.loadMeetingBatch(ctx, strings.TrimSpace(batchID))
	if err != nil {
		return MeetingNotesBatch{}, err
	}
	if err := s.requireProjectRead(ctx, actor, batch.ProjectID); err != nil {
		return MeetingNotesBatch{}, err
	}
	return batch, nil
}

// ListMeetingProposals lists P8 meeting-notes proposal batches for a project.
func (s *Service) ListMeetingProposals(ctx context.Context, actorID, projectID string) ([]MeetingNotesBatch, error) {
	actor, err := s.requireActiveActor(ctx, actorID)
	if err != nil {
		return nil, err
	}
	projectID = strings.TrimSpace(projectID)
	if projectID == "" {
		return nil, newError(ErrInvalidArgument, "project_id is required", nil)
	}
	if err := s.requireProjectRead(ctx, actor, projectID); err != nil {
		return nil, err
	}

	var out []MeetingNotesBatch
	err = s.store.Read(ctx, func(r *store.Reader) error {
		rows, qerr := r.QueryContext(ctx, `
			SELECT COALESCE(summary, '')
			FROM run
			WHERE kind = ? AND ref_id = ?
			ORDER BY started_at DESC, id DESC`, runKindMeetingNotes, projectID)
		if qerr != nil {
			return fmt.Errorf("automation: list meeting proposals: %w", qerr)
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			var raw string
			if serr := rows.Scan(&raw); serr != nil {
				return serr
			}
			var b MeetingNotesBatch
			if uerr := json.Unmarshal([]byte(raw), &b); uerr == nil && b.ID != "" {
				out = append(out, b)
			}
		}
		return rows.Err()
	})
	return out, err
}

func (s *Service) applyConfirmedProposal(ctx context.Context, actorID, projectID string, prop MeetingProposal) (string, error) {
	switch prop.Kind {
	case ProposalKindBacklogItem, ProposalKindActionItem:
		if s.deps.Backlog != nil {
			return s.deps.Backlog.CreateBacklogItem(ctx, BacklogProposalInput{
				ActorID:        actorID,
				ProjectID:      projectID,
				Title:          prop.Title,
				Description:    prop.Description,
				SuggestedOwner: prop.SuggestedOwner,
				Priority:       prop.Priority,
				IdempotencyKey: "p8_" + prop.ID,
			})
		}
		itemID := s.newPrefixedULID("bkl_")
		nowMs := s.now().UTC().UnixMilli()
		fieldsJSON, _ := json.Marshal(map[string]any{
			"title":           prop.Title,
			"description":     prop.Description,
			"suggested_owner": prop.SuggestedOwner,
			"priority":        prop.Priority,
			"source":          "meeting_notes_p8",
		})
		err := s.store.Tx(ctx, func(w *store.Writer) error {
			if _, execErr := w.ExecContext(ctx, `
				INSERT INTO backlog_item (id, project_id, key, version, fields, sync_state, updated_by, updated_at)
				VALUES (?, ?, ?, 1, ?, 'local_only', ?, ?)`,
				itemID, projectID, "P8-"+prop.ID[len(prop.ID)-4:], string(fieldsJSON), actorID, nowMs,
			); execErr != nil {
				return fmt.Errorf("automation: insert P8 backlog_item: %w", execErr)
			}
			_, execErr := w.ExecContext(ctx, `
				INSERT INTO board_card (backlog_item_id, column_key, sort_key, version)
				VALUES (?, 'todo', ?, 1)`, itemID, fmt.Sprintf("%016d", nowMs))
			return execErr
		})
		return itemID, err

	case ProposalKindThread:
		if s.deps.Threads != nil {
			return s.deps.Threads.CreateSharedThread(ctx, ThreadProposalInput{
				ActorID:     actorID,
				ProjectID:   projectID,
				Title:       prop.Title,
				Description: prop.Description,
			})
		}
		threadID := s.newPrefixedULID("thr_")
		nowMs := s.now().UTC().UnixMilli()
		err := s.store.Tx(ctx, func(w *store.Writer) error {
			_, execErr := w.ExecContext(ctx, `
				INSERT INTO thread (id, project_id, visibility, creator_id, title, status, last_seq, created_at, updated_at)
				VALUES (?, ?, 'shared', ?, ?, 'open', 0, ?, ?)`,
				threadID, projectID, actorID, prop.Title, nowMs, nowMs,
			)
			return execErr
		})
		return threadID, err

	case ProposalKindDecision:
		decID := s.newPrefixedULID("dec_")
		nowMs := s.now().UTC().UnixMilli()
		err := s.store.Tx(ctx, func(w *store.Writer) error {
			_, execErr := w.ExecContext(ctx, `
				INSERT INTO decision (id, thread_id, message_id, what, why, who, at)
				VALUES (?, '', '', ?, ?, ?, ?)`,
				decID, prop.Title, prop.Description, actorID, nowMs,
			)
			return execErr
		})
		return decID, err

	default:
		return "", newError(ErrInvalidArgument, fmt.Sprintf("unsupported proposal kind %q", prop.Kind), nil)
	}
}

func (s *Service) loadMeetingBatch(ctx context.Context, batchID string) (MeetingNotesBatch, error) {
	var batch MeetingNotesBatch
	err := s.store.Read(ctx, func(r *store.Reader) error {
		var raw string
		qerr := r.QueryRowContext(ctx, `
			SELECT COALESCE(summary, '')
			FROM run
			WHERE id = ? AND kind = ?`, batchID, runKindMeetingNotes).Scan(&raw)
		if errors.Is(qerr, sql.ErrNoRows) {
			return newError(ErrNotFound, fmt.Sprintf("meeting notes batch %q not found", batchID), qerr)
		}
		if qerr != nil {
			return fmt.Errorf("automation: load meeting batch %s: %w", batchID, qerr)
		}
		if uerr := json.Unmarshal([]byte(raw), &batch); uerr != nil {
			return fmt.Errorf("automation: decode meeting batch %s: %w", batchID, uerr)
		}
		return nil
	})
	return batch, err
}

func (s *Service) ensureNotPrivateThread(ctx context.Context, threadID string) error {
	var vis string
	err := s.store.Read(ctx, func(r *store.Reader) error {
		qerr := r.QueryRowContext(ctx, `SELECT visibility FROM thread WHERE id = ?`, threadID).Scan(&vis)
		if errors.Is(qerr, sql.ErrNoRows) {
			return nil
		}
		return qerr
	})
	if err != nil {
		return fmt.Errorf("automation: check thread visibility %s: %w", threadID, err)
	}
	if strings.EqualFold(vis, "private") {
		return newError(ErrPrivateThread, "private thread content cannot be ingested into P8 meeting-notes proposals", nil)
	}
	return nil
}

func (s *Service) ensureHumanMemberExists(ctx context.Context, memberID string) error {
	var status string
	err := s.store.Read(ctx, func(r *store.Reader) error {
		qerr := r.QueryRowContext(ctx, `SELECT status FROM member WHERE id = ?`, memberID).Scan(&status)
		if errors.Is(qerr, sql.ErrNoRows) {
			return newError(ErrRoleDenied, fmt.Sprintf("reviewer %q is not a provisioned member", memberID), qerr)
		}
		return qerr
	})
	if err != nil {
		return err
	}
	if status != policy.MemberStatusActive {
		return newError(ErrMemberDeactivated, fmt.Sprintf("reviewer %q is %s", memberID, status), nil)
	}
	return nil
}

func parseMeetingProposalsJSON(raw string) []rawMeetingProposal {
	s := strings.TrimSpace(raw)
	if s == "" {
		return nil
	}
	// Strip markdown ```json ... ``` fences if present.
	if start := strings.Index(s, "{"); start >= 0 {
		if end := strings.LastIndex(s, "}"); end > start {
			s = s[start : end+1]
		}
	}
	var payload rawMeetingProposalsPayload
	if err := json.Unmarshal([]byte(s), &payload); err == nil && len(payload.Proposals) > 0 {
		return payload.Proposals
	}
	// Also tolerate bare JSON array of proposals.
	var arr []rawMeetingProposal
	if err := json.Unmarshal([]byte(strings.TrimSpace(raw)), &arr); err == nil && len(arr) > 0 {
		return arr
	}
	return nil
}

func extractDeterministicMeetingProposals(notes string) []rawMeetingProposal {
	matches := reActionLine.FindAllStringSubmatch(notes, -1)
	var out []rawMeetingProposal
	for _, m := range matches {
		tag := strings.ToUpper(strings.TrimSpace(m[1]))
		text := strings.TrimSpace(m[2])
		if text == "" {
			continue
		}
		kind := ProposalKindActionItem
		switch tag {
		case "BACKLOG":
			kind = ProposalKindBacklogItem
		case "DECISION":
			kind = ProposalKindDecision
		case "THREAD":
			kind = ProposalKindThread
		default:
			if strings.Contains(strings.ToLower(text), "backlog") || strings.Contains(strings.ToLower(text), "implement") {
				kind = ProposalKindBacklogItem
			}
		}
		out = append(out, rawMeetingProposal{
			Kind:        kind,
			Title:       text,
			Description: text,
		})
	}
	return out
}

func normalizeProposalKind(k string) string {
	switch strings.ToLower(strings.TrimSpace(k)) {
	case ProposalKindBacklogItem, "backlog":
		return ProposalKindBacklogItem
	case ProposalKindActionItem, "action":
		return ProposalKindActionItem
	case ProposalKindThread:
		return ProposalKindThread
	case ProposalKindDecision:
		return ProposalKindDecision
	default:
		return ProposalKindActionItem
	}
}

func computeBatchState(proposals []MeetingProposal) string {
	pending, applied, rejected := 0, 0, 0
	for _, p := range proposals {
		switch p.State {
		case ProposalStatePending:
			pending++
		case ProposalStateApplied:
			applied++
		case ProposalStateRejected:
			rejected++
		}
	}
	if pending > 0 {
		if applied > 0 || rejected > 0 {
			return MeetingBatchStatePartiallyApplied
		}
		return MeetingBatchStatePendingReview
	}
	if applied > 0 {
		return MeetingBatchStateApplied
	}
	return MeetingBatchStateDismissed
}
