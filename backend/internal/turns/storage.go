package turns

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/oklog/ulid/v2"
	"google.golang.org/protobuf/proto"

	v1 "github.com/CodeByVoid/guildhall/backend/gen/guildhall/v1"
	"github.com/CodeByVoid/guildhall/backend/internal/adapters"
	"github.com/CodeByVoid/guildhall/backend/internal/audit"
	"github.com/CodeByVoid/guildhall/backend/internal/relay"
	"github.com/CodeByVoid/guildhall/backend/internal/store"
	"github.com/CodeByVoid/guildhall/backend/internal/stream"
)

type queryRower interface {
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

type threadRecord struct {
	id              string
	projectID       string
	orgID           string
	defaultBackend  string
	visibility      string
	creatorID       string
	title           string
	status          string
	backendOverride string
	repositoryID    string
	branch          string
	worktreePath    string
	executorSession string
	budgetCapMicro  *int64
}

func (t threadRecord) isCodeThread() bool {
	return strings.TrimSpace(t.repositoryID) != "" && strings.TrimSpace(t.branch) != ""
}

func (t threadRecord) budgetScopes(initiatorID string) []BudgetScope {
	scopes := []BudgetScope{
		{ScopeKind: "thread", ScopeID: t.id, Period: "month"},
	}
	if initiatorID != "" && initiatorID != "system" {
		scopes = append(scopes, BudgetScope{ScopeKind: "member", ScopeID: initiatorID, Period: "month"})
	}
	if t.projectID != "" {
		scopes = append(scopes, BudgetScope{ScopeKind: "project", ScopeID: t.projectID, Period: "month"})
	}
	if t.orgID != "" {
		scopes = append(scopes, BudgetScope{ScopeKind: "organization", ScopeID: t.orgID, Period: "month"})
	}
	return scopes
}

func queryThreadRecord(ctx context.Context, q queryRower, threadID string) (threadRecord, bool, error) {
	var (
		tr              threadRecord
		projectID       sql.NullString
		orgID           sql.NullString
		defaultBackend  sql.NullString
		title           sql.NullString
		backendOverride sql.NullString
		repoID          sql.NullString
		branch          sql.NullString
		worktreePath    sql.NullString
		execSession     sql.NullString
		budgetCap       sql.NullInt64
	)
	err := q.QueryRowContext(ctx, `
		SELECT t.id, t.project_id, p.org_id, p.default_backend, t.visibility, t.creator_id,
		       t.title, t.status, t.backend_override, t.repository_id, t.branch,
		       t.worktree_path, t.executor_session, t.budget_cap_micro
		FROM thread t
		LEFT JOIN project p ON p.id = t.project_id
		WHERE t.id = ?`, threadID).Scan(
		&tr.id, &projectID, &orgID, &defaultBackend, &tr.visibility, &tr.creatorID,
		&title, &tr.status, &backendOverride, &repoID, &branch,
		&worktreePath, &execSession, &budgetCap,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return threadRecord{}, false, nil
	}
	if err != nil {
		return threadRecord{}, false, fmt.Errorf("turns: load thread %s: %w", threadID, err)
	}
	tr.projectID = projectID.String
	tr.orgID = orgID.String
	tr.defaultBackend = defaultBackend.String
	tr.title = title.String
	tr.backendOverride = backendOverride.String
	tr.repositoryID = repoID.String
	tr.branch = branch.String
	tr.worktreePath = worktreePath.String
	tr.executorSession = execSession.String
	if budgetCap.Valid {
		v := budgetCap.Int64
		tr.budgetCapMicro = &v
	}
	return tr, true, nil
}

type queuedMessageMeta struct {
	id          string
	seq         int64
	senderID    string
	clientMsgID string
	text        string
	attachments string
	createdAt   int64
	redLine     bool
}

type relayAttachmentEnvelope struct {
	V1          bool `json:"__relay_v1"`
	RedLine     bool `json:"red_line"`
	Attachments []struct {
		SHA256        string `json:"sha256"`
		SizeBytes     int64  `json:"size_bytes,omitempty"`
		ContentType   string `json:"content_type,omitempty"`
		Name          string `json:"name,omitempty"`
		PreviewSHA256 string `json:"preview_sha256,omitempty"`
	} `json:"attachments,omitempty"`
}

func decodeAttachmentsAndRedLine(raw string) ([]*v1.Attachment, bool) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || trimmed == "[]" || trimmed == "{}" {
		return nil, false
	}
	if strings.HasPrefix(trimmed, "[") {
		var list []struct {
			SHA256        string `json:"sha256"`
			SizeBytes     int64  `json:"size_bytes,omitempty"`
			ContentType   string `json:"content_type,omitempty"`
			Name          string `json:"name,omitempty"`
			PreviewSHA256 string `json:"preview_sha256,omitempty"`
		}
		if err := json.Unmarshal([]byte(trimmed), &list); err != nil {
			return nil, false
		}
		out := make([]*v1.Attachment, 0, len(list))
		for _, a := range list {
			out = append(out, &v1.Attachment{
				Blob: &v1.BlobRef{
					Sha256:      a.SHA256,
					SizeBytes:   a.SizeBytes,
					ContentType: a.ContentType,
					Name:        a.Name,
				},
				PreviewSha256: a.PreviewSHA256,
			})
		}
		return out, false
	}
	var env relayAttachmentEnvelope
	if err := json.Unmarshal([]byte(trimmed), &env); err != nil || !env.V1 {
		return nil, false
	}
	out := make([]*v1.Attachment, 0, len(env.Attachments))
	for _, a := range env.Attachments {
		out = append(out, &v1.Attachment{
			Blob: &v1.BlobRef{
				Sha256:      a.SHA256,
				SizeBytes:   a.SizeBytes,
				ContentType: a.ContentType,
				Name:        a.Name,
			},
			PreviewSha256: a.PreviewSHA256,
		})
	}
	return out, env.RedLine
}

func queryHeadQueuedMessage(ctx context.Context, q queryRower, threadID string) (queuedMessageMeta, bool, error) {
	var (
		m      queuedMessageMeta
		text   sql.NullString
		atts   sql.NullString
		atNull sql.NullInt64
	)
	err := q.QueryRowContext(ctx, `
		SELECT id, seq, sender_id, client_msg_id, text, attachments, created_at
		FROM message
		WHERE thread_id = ? AND LOWER(state) = 'queued'
		ORDER BY seq ASC
		LIMIT 1`, threadID).Scan(&m.id, &m.seq, &m.senderID, &m.clientMsgID, &text, &atts, &atNull)
	if errors.Is(err, sql.ErrNoRows) {
		return queuedMessageMeta{}, false, nil
	}
	if err != nil {
		return queuedMessageMeta{}, false, fmt.Errorf("turns: read head queued message for %s: %w", threadID, err)
	}
	m.text = text.String
	m.attachments = atts.String
	m.createdAt = atNull.Int64
	_, m.redLine = decodeAttachmentsAndRedLine(m.attachments)
	return m, true, nil
}

// claimQueuedBatchSQL is the built-in SQLite fallback used when Deps.BatchClaimer (*relay.Service)
// is not injected. It matches relay.Service.ClaimQueuedBatch semantics (R49 merge, red-line hold,
// PII-free conflict hint) in the same writer transaction as turn insertion.
func (s *Scheduler) claimQueuedBatchSQL(ctx context.Context, w *store.Writer, threadID, turnID string) (relay.TurnBatch, bool, error) {
	tr, found, err := queryThreadRecord(ctx, w, threadID)
	if err != nil {
		return relay.TurnBatch{}, false, err
	}
	if !found {
		return relay.TurnBatch{}, false, ErrThreadNotFound
	}
	stLower := strings.ToLower(strings.TrimSpace(tr.status))
	if stLower == "interrupted" || stLower == "archived" {
		return relay.TurnBatch{}, false, nil
	}

	rows, err := w.QueryContext(ctx, `
		SELECT id, seq, sender_id, client_msg_id, text, attachments, created_at
		FROM message
		WHERE thread_id = ? AND LOWER(state) = 'queued'
		ORDER BY seq ASC`, threadID)
	if err != nil {
		return relay.TurnBatch{}, false, fmt.Errorf("turns: query queued messages for %s: %w", threadID, err)
	}
	var queued []queuedMessageMeta
	for rows.Next() {
		var (
			m      queuedMessageMeta
			text   sql.NullString
			atts   sql.NullString
			atNull sql.NullInt64
		)
		if serr := rows.Scan(&m.id, &m.seq, &m.senderID, &m.clientMsgID, &text, &atts, &atNull); serr != nil {
			_ = rows.Close()
			return relay.TurnBatch{}, false, fmt.Errorf("turns: scan queued message: %w", serr)
		}
		m.text = text.String
		m.attachments = atts.String
		m.createdAt = atNull.Int64
		_, m.redLine = decodeAttachmentsAndRedLine(m.attachments)
		queued = append(queued, m)
	}
	if rerr := rows.Err(); rerr != nil {
		_ = rows.Close()
		return relay.TurnBatch{}, false, rerr
	}
	_ = rows.Close()

	if len(queued) == 0 || queued[0].redLine {
		return relay.TurnBatch{}, false, nil
	}

	mergeOn := s.deps.Policy != nil && s.deps.Policy.MergeSameSender(ctx)
	claimed := []queuedMessageMeta{queued[0]}
	combinedLen := len(queued[0].text)
	if mergeOn {
		for _, m := range queued[1:] {
			if m.senderID != queued[0].senderID || m.redLine {
				break
			}
			if len(claimed) >= relay.DefaultMergeMaxMessages {
				break
			}
			nextLen := combinedLen + 2 + len(m.text)
			if nextLen > relay.DefaultMaxTextBytes {
				break
			}
			claimed = append(claimed, m)
			combinedLen = nextLen
		}
	}

	remaining := queued[len(claimed):]
	seqs := make([]int64, 0, len(claimed))
	texts := make([]string, 0, len(claimed))
	protoMsgs := make([]*v1.Message, 0, len(claimed))
	var combinedAtts []*v1.Attachment

	for _, m := range claimed {
		res, err := w.ExecContext(ctx,
			`UPDATE message SET state = 'in_turn', turn_id = ? WHERE id = ? AND LOWER(state) = 'queued'`,
			turnID, m.id)
		if err != nil {
			return relay.TurnBatch{}, false, fmt.Errorf("turns: claim queued message %s: %w", m.id, err)
		}
		if n, _ := res.RowsAffected(); n == 0 {
			return relay.TurnBatch{}, false, fmt.Errorf("turns: queued message %s changed concurrently", m.id)
		}
		atts, _ := decodeAttachmentsAndRedLine(m.attachments)
		seqs = append(seqs, m.seq)
		if m.text != "" {
			texts = append(texts, m.text)
		}
		combinedAtts = append(combinedAtts, atts...)
		protoMsgs = append(protoMsgs, &v1.Message{
			Id:          m.id,
			ThreadId:    threadID,
			Seq:         m.seq,
			SenderId:    m.senderID,
			ClientMsgId: m.clientMsgID,
			Kind:        v1.MessageKind_MESSAGE_KIND_PROMPT,
			Mode:        v1.MessageMode_MESSAGE_MODE_QUEUE,
			State:       v1.MessageState_MESSAGE_STATE_IN_TURN,
			Text:        m.text,
			Attachments: atts,
			TurnId:      turnID,
			CreatedAt:   m.createdAt,
		})
	}

	// PII-free conflict hint when multiple senders have queued requests (§0.2 item 5).
	var conflictHint string
	if len(remaining) > 0 {
		senders := map[string]struct{}{claimed[0].senderID: {}}
		for _, r := range remaining {
			if r.senderID != "" {
				senders[r.senderID] = struct{}{}
			}
		}
		if len(senders) >= 2 {
			if len(remaining) == 1 {
				conflictHint = "1 queued request from another person follows; if they conflict, ask one question before acting."
			} else {
				conflictHint = fmt.Sprintf("%d queued requests from different people follow; if they conflict, ask one question before acting.", len(remaining))
			}
		}
	}

	return relay.TurnBatch{
		ThreadID:          threadID,
		InitiatorID:       claimed[0].senderID,
		Messages:          protoMsgs,
		MergedMessageSeqs: seqs,
		CombinedText:      strings.Join(texts, "\n\n"),
		Attachments:       combinedAtts,
		ConflictHint:      conflictHint,
		RemainingQueued:   len(remaining),
	}, true, nil
}

func nextTopicSeqTx(ctx context.Context, w *store.Writer, topic string) (int64, error) {
	var last int64
	err := w.QueryRowContext(ctx, `SELECT last_seq FROM topic_seq WHERE topic = ?`, topic).Scan(&last)
	if errors.Is(err, sql.ErrNoRows) {
		return 1, nil
	}
	if err != nil {
		return 0, fmt.Errorf("turns: read topic_seq for %s: %w", topic, err)
	}
	return last + 1, nil
}

func appendTypedEventTx(ctx context.Context, w *store.Writer, topic, evType string, payload proto.Message) (int64, error) {
	raw, err := stream.EncodePayload(evType, payload, "")
	if err != nil {
		return 0, fmt.Errorf("turns: encode %s: %w", evType, err)
	}
	seq, err := w.AppendEvent(ctx, topic, evType, raw)
	if err != nil {
		return 0, fmt.Errorf("turns: append %s on %s: %w", evType, topic, err)
	}
	return seq, nil
}

func (s *Scheduler) auditTx(ctx context.Context, w *store.Writer, actor, action, target string, details map[string]any) error {
	if s.deps.TxAudit != nil {
		if actor == "" {
			actor = "system"
		}
		_, err := s.deps.TxAudit.AppendTx(ctx, w, audit.Entry{
			Actor:   actor,
			Action:  action,
			Target:  target,
			Details: details,
		})
		return err
	}
	if s.deps.Audit != nil {
		a := actor
		act := action
		tgt := target
		det := details
		w.AfterCommit(func() {
			_ = s.deps.Audit.Record(context.Background(), a, act, tgt, det)
		})
	}
	return nil
}

func (s *Scheduler) auditStandalone(ctx context.Context, actor, action, target string, details map[string]any) {
	if s.deps.Audit == nil {
		return
	}
	if actor == "" {
		actor = "system"
	}
	_ = s.deps.Audit.Record(ctx, actor, action, target, details)
}

func attachmentsToAdapterRefs(atts []*v1.Attachment) []adapters.AttachmentRef {
	if len(atts) == 0 {
		return nil
	}
	out := make([]adapters.AttachmentRef, 0, len(atts))
	for _, a := range atts {
		if a == nil || a.GetBlob() == nil {
			continue
		}
		out = append(out, adapters.AttachmentRef{
			SHA256:   a.GetBlob().GetSha256(),
			Filename: a.GetBlob().GetName(),
			MimeType: a.GetBlob().GetContentType(),
			Size:     a.GetBlob().GetSizeBytes(),
		})
	}
	return out
}

func encodeCosenderIDs(ids []string) string {
	if len(ids) == 0 {
		return "[]"
	}
	b, err := json.Marshal(ids)
	if err != nil {
		return "[]"
	}
	return string(b)
}

func newTurnID() string { return "trn_" + ulid.Make().String() }
func newRunID() string  { return "run_" + ulid.Make().String() }
func newMsgID() string  { return "msg_" + ulid.Make().String() }
func newUsgID() string  { return "usg_" + ulid.Make().String() }

func nullIfEmpty(s string) any {
	if strings.TrimSpace(s) == "" {
		return nil
	}
	return s
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if strings.TrimSpace(v) != "" {
			return v
		}
	}
	return ""
}
