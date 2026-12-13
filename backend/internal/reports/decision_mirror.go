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

	"github.com/CodeByVoid/guildhall/backend/internal/outbox"
	"github.com/CodeByVoid/guildhall/backend/internal/store"
)

// DecisionRecord represents one pinned decision row (`decision` table) and its optional P7 Feishu
// Wiki mirror outbox intent ID (Master Plan 2.1 P7, WP-202).
type DecisionRecord struct {
	ID         string `json:"id"`
	ThreadID   string `json:"thread_id"`
	ProjectID  string `json:"project_id,omitempty"`
	MessageID  string `json:"message_id,omitempty"`
	What       string `json:"what"`
	Why        string `json:"why,omitempty"`
	Who        string `json:"who"`
	At         int64  `json:"at"`
	WikiTarget string `json:"wiki_target,omitempty"`
	OutboxID   string `json:"outbox_id,omitempty"`
}

// DecisionWikiPayload is the secret-scrubbed JSON payload stored in `side_effect` for
// `outbox.KindFeishuDocUpdate` when mirroring a shared-thread decision to Feishu Wiki (P7).
type DecisionWikiPayload struct {
	WikiTarget  string `json:"wiki_target"`
	DecisionID  string `json:"decision_id"`
	ThreadID    string `json:"thread_id"`
	ProjectID   string `json:"project_id,omitempty"`
	ProjectName string `json:"project_name,omitempty"`
	ThreadTitle string `json:"thread_title,omitempty"`
	MessageID   string `json:"message_id,omitempty"`
	What        string `json:"what"`
	Why         string `json:"why,omitempty"`
	At          int64  `json:"at"`
	Markdown    string `json:"markdown"`
}

// PinDecisionInput creates a `decision` row and plans a Feishu Wiki mirror side-effect intent via outbox.
type PinDecisionInput struct {
	ActorID    string
	ThreadID   string
	MessageID  string
	What       string
	Why        string
	WikiTarget string // optional; falls back to Config.DecisionWikiTarget or "project:<id>:decisions"
}

// MirrorDecisionInput queues a Feishu Wiki mirror outbox intent for an already-pinned decision.
type MirrorDecisionInput struct {
	ActorID    string
	DecisionID string
	WikiTarget string
}

// DecisionFilter filters ListSharedDecisions.
type DecisionFilter struct {
	ProjectID string
	ThreadID  string
	Limit     int
}

// PinAndMirrorDecision records a pinned decision in SQLite table `decision` and atomically plans a
// Feishu Wiki mirror intent strictly through `internal/outbox` (`outbox.KindFeishuDocUpdate`) with
// every text field scrubbed through `feishu.OutputFilter` (Master Plan 2.1 P7, WP-202).
//
// Strictly refuses private threads with ErrPrivateThread (D2: private thread decisions are NEVER
// mirrored to Feishu Wiki!).
func (s *Service) PinAndMirrorDecision(ctx context.Context, in PinDecisionInput) (DecisionRecord, error) {
	actorID := strings.TrimSpace(in.ActorID)
	threadID := strings.TrimSpace(in.ThreadID)
	what := strings.TrimSpace(in.What)
	why := strings.TrimSpace(in.Why)
	msgID := strings.TrimSpace(in.MessageID)

	if actorID == "" {
		return DecisionRecord{}, errUnauthenticated("actor_id is required")
	}
	if threadID == "" {
		return DecisionRecord{}, errInvalidArgument("thread_id is required")
	}
	if what == "" {
		return DecisionRecord{}, errInvalidArgument("what is required")
	}
	if s.deps.Outbox == nil {
		return DecisionRecord{}, errInvalidArgument("outbox is required to mirror decisions to Feishu Wiki")
	}

	tr, err := s.loadSharedThreadForDecision(ctx, threadID)
	if err != nil {
		return DecisionRecord{}, err
	}

	wikiTarget := resolveDecisionWikiTarget(in.WikiTarget, s.cfg.DecisionWikiTarget, tr.projectID)
	decID := "dec_" + ulid.Make().String()
	nowMs := s.clock.Now().UTC().UnixMilli()

	payload := buildScrubbedDecisionWikiPayload(s.filter, wikiTarget, decID, tr, msgID, what, why, nowMs)
	payloadJSON, err := json.Marshal(payload)
	if err != nil {
		return DecisionRecord{}, fmt.Errorf("reports: marshal decision wiki payload: %w", err)
	}

	var outboxID string
	err = s.store.Tx(ctx, func(w *store.Writer) error {
		if _, err := w.ExecContext(ctx, `
			INSERT INTO decision (id, thread_id, message_id, what, why, who, at)
			VALUES (?, ?, ?, ?, ?, ?, ?)`,
			decID, threadID, nullIfEmptyStr(msgID), what, nullIfEmptyStr(why), actorID, nowMs,
		); err != nil {
			return fmt.Errorf("reports: insert decision: %w", err)
		}

		se, perr := s.deps.Outbox.PlanTx(ctx, w, outbox.PlanRequest{
			OriginKind:  "decision",
			OriginID:    decID,
			ThreadID:    threadID,
			InitiatorID: actorID,
			Kind:        outbox.KindFeishuDocUpdate,
			Target:      "feishu:wiki:" + wikiTarget,
			IdemKey:     "decision_wiki:" + decID,
			Payload:     payloadJSON,
		})
		if perr != nil {
			return fmt.Errorf("reports: plan decision wiki mirror intent: %w", perr)
		}
		outboxID = se.ID

		return s.recordAuditTx(ctx, w, AuditEvent{
			Actor:  actorID,
			Action: "decision.wiki_mirrored",
			Target: decID,
			Details: map[string]any{
				"decision_id": decID,
				"thread_id":   threadID,
				"project_id":  tr.projectID,
				"wiki_target": wikiTarget,
				"outbox_id":   outboxID,
			},
		})
	})
	if err != nil {
		return DecisionRecord{}, err
	}

	return DecisionRecord{
		ID:         decID,
		ThreadID:   threadID,
		ProjectID:  tr.projectID,
		MessageID:  msgID,
		What:       what,
		Why:        why,
		Who:        actorID,
		At:         nowMs,
		WikiTarget: wikiTarget,
		OutboxID:   outboxID,
	}, nil
}

// MirrorDecisionToWiki queues an idempotent Feishu Wiki mirror outbox intent for an existing
// `decision` row (for example one pinned via `ThreadService.PinDecision`).
// Strictly refuses private threads with ErrPrivateThread (D2) and scrubs all text through OutputFilter.
func (s *Service) MirrorDecisionToWiki(ctx context.Context, in MirrorDecisionInput) (DecisionRecord, error) {
	decID := strings.TrimSpace(in.DecisionID)
	if decID == "" {
		return DecisionRecord{}, errInvalidArgument("decision_id is required")
	}
	if s.deps.Outbox == nil {
		return DecisionRecord{}, errInvalidArgument("outbox is required to mirror decisions to Feishu Wiki")
	}

	var (
		rec   DecisionRecord
		found bool
	)
	err := s.store.Read(ctx, func(r *store.Reader) error {
		var msgID, why sql.NullString
		qerr := r.QueryRowContext(ctx, `
			SELECT id, COALESCE(thread_id, ''), message_id, COALESCE(what, ''), why, COALESCE(who, ''), COALESCE(at, 0)
			FROM decision WHERE id = ?`, decID,
		).Scan(&rec.ID, &rec.ThreadID, &msgID, &rec.What, &why, &rec.Who, &rec.At)
		if errors.Is(qerr, sql.ErrNoRows) {
			return nil
		}
		if qerr != nil {
			return fmt.Errorf("reports: load decision %s: %w", decID, qerr)
		}
		rec.MessageID = msgID.String
		rec.Why = why.String
		found = true
		return nil
	})
	if err != nil {
		return DecisionRecord{}, err
	}
	if !found {
		return DecisionRecord{}, errNotFound("decision")
	}

	tr, err := s.loadSharedThreadForDecision(ctx, rec.ThreadID)
	if err != nil {
		return DecisionRecord{}, err
	}

	actorID := firstNonEmpty(strings.TrimSpace(in.ActorID), rec.Who, SystemActorID)
	wikiTarget := resolveDecisionWikiTarget(in.WikiTarget, s.cfg.DecisionWikiTarget, tr.projectID)
	payload := buildScrubbedDecisionWikiPayload(s.filter, wikiTarget, rec.ID, tr, rec.MessageID, rec.What, rec.Why, rec.At)
	payloadJSON, err := json.Marshal(payload)
	if err != nil {
		return DecisionRecord{}, fmt.Errorf("reports: marshal decision wiki payload: %w", err)
	}

	var outboxID string
	err = s.store.Tx(ctx, func(w *store.Writer) error {
		se, perr := s.deps.Outbox.PlanTx(ctx, w, outbox.PlanRequest{
			OriginKind:  "decision",
			OriginID:    rec.ID,
			ThreadID:    rec.ThreadID,
			InitiatorID: actorID,
			Kind:        outbox.KindFeishuDocUpdate,
			Target:      "feishu:wiki:" + wikiTarget,
			IdemKey:     "decision_wiki:" + rec.ID,
			Payload:     payloadJSON,
		})
		if perr != nil {
			if errors.Is(perr, outbox.ErrDuplicateIdemKey) {
				// Already planned for this decision -> look up existing outbox ID idempotently.
				_ = w.QueryRowContext(ctx, `SELECT id FROM side_effect WHERE idem_key = ?`, "decision_wiki:"+rec.ID).Scan(&outboxID)
				return nil
			}
			return fmt.Errorf("reports: plan decision wiki mirror intent: %w", perr)
		}
		outboxID = se.ID

		return s.recordAuditTx(ctx, w, AuditEvent{
			Actor:  actorID,
			Action: "decision.wiki_mirrored",
			Target: rec.ID,
			Details: map[string]any{
				"decision_id": rec.ID,
				"thread_id":   rec.ThreadID,
				"project_id":  tr.projectID,
				"wiki_target": wikiTarget,
				"outbox_id":   outboxID,
			},
		})
	})
	if err != nil {
		return DecisionRecord{}, err
	}

	rec.ProjectID = tr.projectID
	rec.WikiTarget = wikiTarget
	rec.OutboxID = outboxID
	return rec, nil
}

// ListSharedDecisions returns decisions strictly on shared threads (`visibility = 'shared'`).
func (s *Service) ListSharedDecisions(ctx context.Context, filter DecisionFilter) ([]DecisionRecord, error) {
	limit := filter.Limit
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	var out []DecisionRecord
	err := s.store.Read(ctx, func(r *store.Reader) error {
		q := `
			SELECT d.id, d.thread_id, COALESCE(t.project_id, ''), COALESCE(d.message_id, ''),
			       COALESCE(d.what, ''), COALESCE(d.why, ''), COALESCE(d.who, ''), COALESCE(d.at, 0)
			FROM decision d
			INNER JOIN thread t ON t.id = d.thread_id
			WHERE t.visibility = 'shared'`
		var args []any
		if pid := strings.TrimSpace(filter.ProjectID); pid != "" {
			q += ` AND t.project_id = ?`
			args = append(args, pid)
		}
		if tid := strings.TrimSpace(filter.ThreadID); tid != "" {
			q += ` AND d.thread_id = ?`
			args = append(args, tid)
		}
		q += ` ORDER BY d.at DESC, d.id DESC LIMIT ?`
		args = append(args, limit)

		rows, err := r.QueryContext(ctx, q, args...)
		if err != nil {
			return fmt.Errorf("reports: list shared decisions: %w", err)
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			var d DecisionRecord
			if serr := rows.Scan(&d.ID, &d.ThreadID, &d.ProjectID, &d.MessageID, &d.What, &d.Why, &d.Who, &d.At); serr != nil {
				return serr
			}
			out = append(out, d)
		}
		return rows.Err()
	})
	return out, err
}

func (s *Service) loadSharedThreadForDecision(ctx context.Context, threadID string) (threadMetaRow, error) {
	var (
		tr    threadMetaRow
		found bool
	)
	err := s.store.Read(ctx, func(r *store.Reader) error {
		var qerr error
		tr, found, qerr = queryThreadMeta(ctx, r, threadID)
		return qerr
	})
	if err != nil {
		return threadMetaRow{}, err
	}
	if !found {
		return threadMetaRow{}, errNotFound("thread")
	}
	// Hard D2 invariant: private thread decisions are NEVER mirrored to Feishu Wiki!
	if !strings.EqualFold(tr.visibility, "shared") {
		return threadMetaRow{}, errPrivateThread()
	}
	return tr, nil
}

func resolveDecisionWikiTarget(explicit, defaultTarget, projectID string) string {
	if t := strings.TrimSpace(explicit); t != "" {
		return t
	}
	if t := strings.TrimSpace(defaultTarget); t != "" {
		return t
	}
	if projectID != "" {
		return "project:" + projectID + ":decisions"
	}
	return "team:decisions"
}

func buildScrubbedDecisionWikiPayload(
	filter interface{ FilterText(string) string },
	wikiTarget, decID string,
	tr threadMetaRow,
	msgID, what, why string,
	atMs int64,
) DecisionWikiPayload {
	cleanWhat := filter.FilterText(what)
	cleanWhy := filter.FilterText(why)
	cleanTitle := filter.FilterText(tr.title)
	cleanProj := filter.FilterText(tr.projectName)

	ts := time.UnixMilli(atMs).UTC().Format("2006-01-02 15:04 UTC")
	var sb strings.Builder
	fmt.Fprintf(&sb, "### Decision %s (%s)\n\n", decID, ts)
	if cleanProj != "" {
		fmt.Fprintf(&sb, "- **Project**: %s (`%s`)\n", cleanProj, tr.projectID)
	}
	if cleanTitle != "" {
		fmt.Fprintf(&sb, "- **Thread**: %s (`%s`)\n", cleanTitle, tr.id)
	}
	fmt.Fprintf(&sb, "- **What**: %s\n", cleanWhat)
	if cleanWhy != "" {
		fmt.Fprintf(&sb, "- **Why**: %s\n", cleanWhy)
	}

	return DecisionWikiPayload{
		WikiTarget:  wikiTarget,
		DecisionID:  decID,
		ThreadID:    tr.id,
		ProjectID:   tr.projectID,
		ProjectName: cleanProj,
		ThreadTitle: cleanTitle,
		MessageID:   msgID,
		What:        cleanWhat,
		Why:         cleanWhy,
		At:          atMs,
		Markdown:    filter.FilterText(sb.String()),
	}
}

func nullIfEmptyStr(s string) any {
	if s == "" {
		return nil
	}
	return s
}
