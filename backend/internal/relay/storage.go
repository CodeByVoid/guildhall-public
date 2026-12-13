package relay

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"google.golang.org/protobuf/proto"

	v1 "github.com/CodeByVoid/guildhall/backend/gen/guildhall/v1"
	"github.com/CodeByVoid/guildhall/backend/internal/outbox"
	"github.com/CodeByVoid/guildhall/backend/internal/store"
	"github.com/CodeByVoid/guildhall/backend/internal/stream"
)

// queryRower is implemented by both *store.Reader and *store.Writer so read helpers work inside
// both read-only snapshots and write transactions.
type queryRower interface {
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

type threadRow struct {
	id              string
	projectID       string
	orgID           string
	visibility      string
	creatorID       string
	title           string
	status          string
	backendOverride string
	repositoryID    string
	branch          string
	parentThreadID  string
	parentSeq       int64
	budgetCapMicro  *int64
	lastSeq         int64
	catchUpCardID   string
	createdAt       int64
	updatedAt       int64
}

type storedAttachment struct {
	SHA256        string `json:"sha256"`
	SizeBytes     int64  `json:"size_bytes,omitempty"`
	ContentType   string `json:"content_type,omitempty"`
	Name          string `json:"name,omitempty"`
	PreviewSHA256 string `json:"preview_sha256,omitempty"`
}

type storedReaction struct {
	Emoji     string   `json:"emoji"`
	MemberIDs []string `json:"member_ids"`
}

// messageMetaEnvelope is stored in `message.attachments` (0001_init.sql) when metadata beyond plain
// attachment refs is present (reactions, reply_to_id, red_line flags, withdraw_reason, device/lang).
// Plain JSON arrays (`[...]`) written by other packages (e.g. hermes) decode seamlessly as
// Attachments-only metadata with zero schema migrations (ADR 0120).
type messageMetaEnvelope struct {
	V1              bool               `json:"__relay_v1"`
	Attachments     []storedAttachment `json:"attachments,omitempty"`
	Reactions       []storedReaction   `json:"reactions,omitempty"`
	ReplyToID       string             `json:"reply_to_id,omitempty"`
	RedLine         bool               `json:"red_line,omitempty"`
	RedLineCategory string             `json:"red_line_category,omitempty"`
	ApprovalID      string             `json:"approval_id,omitempty"`
	WithdrawReason  string             `json:"withdraw_reason,omitempty"`
	DeviceID        string             `json:"device_id,omitempty"`
	Language        string             `json:"language,omitempty"`
}

type messageRow struct {
	id          string
	threadID    string
	seq         int64
	senderID    string
	clientMsgID string
	kind        string
	mode        string
	state       string
	text        string
	meta        messageMetaEnvelope
	turnID      string
	createdAt   int64
}

func decodeMessageMeta(raw string) messageMetaEnvelope {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || trimmed == "[]" || trimmed == "{}" {
		return messageMetaEnvelope{}
	}
	if strings.HasPrefix(trimmed, "[") {
		var atts []storedAttachment
		if err := json.Unmarshal([]byte(trimmed), &atts); err == nil {
			return messageMetaEnvelope{Attachments: atts}
		}
		return messageMetaEnvelope{}
	}
	var env messageMetaEnvelope
	if err := json.Unmarshal([]byte(trimmed), &env); err == nil && env.V1 {
		return env
	}
	return messageMetaEnvelope{}
}

func encodeMessageMeta(meta messageMetaEnvelope) (string, error) {
	hasExtra := len(meta.Reactions) > 0 ||
		meta.ReplyToID != "" ||
		meta.RedLine ||
		meta.RedLineCategory != "" ||
		meta.ApprovalID != "" ||
		meta.WithdrawReason != "" ||
		meta.DeviceID != "" ||
		meta.Language != ""
	if !hasExtra {
		if len(meta.Attachments) == 0 {
			return "[]", nil
		}
		b, err := json.Marshal(meta.Attachments)
		if err != nil {
			return "", fmt.Errorf("relay: encode attachments: %w", err)
		}
		return string(b), nil
	}
	meta.V1 = true
	b, err := json.Marshal(meta)
	if err != nil {
		return "", fmt.Errorf("relay: encode message metadata: %w", err)
	}
	return string(b), nil
}

func attachmentsToProto(list []storedAttachment) []*v1.Attachment {
	if len(list) == 0 {
		return nil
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
	return out
}

func reactionsToProto(list []storedReaction) []*v1.Reaction {
	if len(list) == 0 {
		return nil
	}
	out := make([]*v1.Reaction, 0, len(list))
	for _, r := range list {
		out = append(out, &v1.Reaction{
			Emoji:     r.Emoji,
			MemberIds: slices.Clone(r.MemberIDs),
		})
	}
	return out
}

func (m messageRow) toProto() *v1.Message {
	return &v1.Message{
		Id:          m.id,
		ThreadId:    m.threadID,
		Seq:         m.seq,
		SenderId:    m.senderID,
		ClientMsgId: m.clientMsgID,
		Kind:        messageKindToProto(m.kind),
		Mode:        messageModeToProto(m.mode),
		State:       messageStateToProto(m.state),
		Text:        m.text,
		Attachments: attachmentsToProto(m.meta.Attachments),
		TurnId:      m.turnID,
		CreatedAt:   m.createdAt,
		Reactions:   reactionsToProto(m.meta.Reactions),
		ReplyToId:   m.meta.ReplyToID,
	}
}

func (t threadRow) toProto(queuedCount int32) *v1.Thread {
	th := &v1.Thread{
		Id:              t.id,
		ProjectId:       t.projectID,
		Visibility:      threadVisibilityToProto(t.visibility),
		CreatorId:       t.creatorID,
		Title:           t.title,
		Status:          threadStatusToProto(t.status),
		BackendOverride: t.backendOverride,
		RepositoryId:    t.repositoryID,
		Branch:          t.branch,
		ParentThreadId:  t.parentThreadID,
		ParentSeq:       t.parentSeq,
		LastSeq:         t.lastSeq,
		CreatedAt:       t.createdAt,
		UpdatedAt:       t.updatedAt,
		QueuedMessages:  queuedCount,
	}
	// R50: only populate optional BudgetCapMicro when a non-null cap is explicitly set.
	if t.budgetCapMicro != nil {
		th.BudgetCapMicro = proto.Int64(*t.budgetCapMicro)
	}
	return th
}

func threadVisibilityToProto(v string) v1.ThreadVisibility {
	switch strings.ToLower(strings.TrimSpace(v)) {
	case "shared":
		return v1.ThreadVisibility_THREAD_VISIBILITY_SHARED
	case "private":
		return v1.ThreadVisibility_THREAD_VISIBILITY_PRIVATE
	default:
		return v1.ThreadVisibility_THREAD_VISIBILITY_UNSPECIFIED
	}
}

func threadStatusToProto(s string) v1.ThreadStatus {
	switch normalizeState(s) {
	case "idle":
		return v1.ThreadStatus_THREAD_STATUS_IDLE
	case "running":
		return v1.ThreadStatus_THREAD_STATUS_RUNNING
	case "needs_input", "needsinput":
		return v1.ThreadStatus_THREAD_STATUS_NEEDS_INPUT
	case "waiting":
		return v1.ThreadStatus_THREAD_STATUS_WAITING
	case "interrupted":
		return v1.ThreadStatus_THREAD_STATUS_INTERRUPTED
	case "stopped":
		return v1.ThreadStatus_THREAD_STATUS_STOPPED
	case "done":
		return v1.ThreadStatus_THREAD_STATUS_DONE
	case "archived":
		return v1.ThreadStatus_THREAD_STATUS_ARCHIVED
	default:
		return v1.ThreadStatus_THREAD_STATUS_UNSPECIFIED
	}
}

func threadStatusToDB(s v1.ThreadStatus) (string, bool) {
	switch s {
	case v1.ThreadStatus_THREAD_STATUS_IDLE:
		return "idle", true
	case v1.ThreadStatus_THREAD_STATUS_RUNNING:
		return "running", true
	case v1.ThreadStatus_THREAD_STATUS_NEEDS_INPUT:
		return "needs_input", true
	case v1.ThreadStatus_THREAD_STATUS_WAITING:
		return "waiting", true
	case v1.ThreadStatus_THREAD_STATUS_INTERRUPTED:
		return "interrupted", true
	case v1.ThreadStatus_THREAD_STATUS_STOPPED:
		return "stopped", true
	case v1.ThreadStatus_THREAD_STATUS_DONE:
		return "done", true
	case v1.ThreadStatus_THREAD_STATUS_ARCHIVED:
		return "archived", true
	default:
		return "", false
	}
}

func messageKindToProto(k string) v1.MessageKind {
	switch strings.ToLower(strings.TrimSpace(k)) {
	case "prompt":
		return v1.MessageKind_MESSAGE_KIND_PROMPT
	case "comment":
		return v1.MessageKind_MESSAGE_KIND_COMMENT
	case "system":
		return v1.MessageKind_MESSAGE_KIND_SYSTEM
	case "agent":
		return v1.MessageKind_MESSAGE_KIND_AGENT
	default:
		return v1.MessageKind_MESSAGE_KIND_UNSPECIFIED
	}
}

func messageModeToProto(m string) v1.MessageMode {
	switch strings.ToLower(strings.TrimSpace(m)) {
	case "queue":
		return v1.MessageMode_MESSAGE_MODE_QUEUE
	case "steer":
		return v1.MessageMode_MESSAGE_MODE_STEER
	default:
		return v1.MessageMode_MESSAGE_MODE_UNSPECIFIED
	}
}

func messageStateToProto(s string) v1.MessageState {
	switch normalizeState(s) {
	case "queued":
		return v1.MessageState_MESSAGE_STATE_QUEUED
	case "in_turn", "inturn":
		return v1.MessageState_MESSAGE_STATE_IN_TURN
	case "answered":
		return v1.MessageState_MESSAGE_STATE_ANSWERED
	case "withdrawn":
		return v1.MessageState_MESSAGE_STATE_WITHDRAWN
	case "posted":
		return v1.MessageState_MESSAGE_STATE_POSTED
	default:
		return v1.MessageState_MESSAGE_STATE_UNSPECIFIED
	}
}

func normalizeState(s string) string {
	s = strings.ToLower(strings.TrimSpace(s))
	s = strings.ReplaceAll(s, " ", "_")
	return s
}

func isQueuedState(s string) bool {
	return normalizeState(s) == "queued"
}

func isInterruptedStatus(s string) bool {
	return normalizeState(s) == "interrupted"
}

func isArchivedStatus(s string) bool {
	return normalizeState(s) == "archived"
}

func nullIfEmpty(s string) any {
	if s == "" {
		return nil
	}
	return s
}

func queryThreadByID(ctx context.Context, q queryRower, threadID string) (threadRow, bool, error) {
	var (
		tr              threadRow
		projectID       sql.NullString
		orgID           sql.NullString
		title           sql.NullString
		backendOverride sql.NullString
		repoID          sql.NullString
		branch          sql.NullString
		parentThreadID  sql.NullString
		parentSeq       sql.NullInt64
		budgetCap       sql.NullInt64
		catchUpID       sql.NullString
		createdAt       sql.NullInt64
		updatedAt       sql.NullInt64
	)
	err := q.QueryRowContext(ctx, `
		SELECT t.id, t.project_id, p.org_id, t.visibility, t.creator_id,
		       t.title, t.status, t.backend_override, t.repository_id, t.branch,
		       t.parent_thread_id, t.parent_seq, t.budget_cap_micro, t.last_seq,
		       t.catch_up_card_id, t.created_at, t.updated_at
		FROM thread t
		LEFT JOIN project p ON p.id = t.project_id
		WHERE t.id = ?`, threadID).Scan(
		&tr.id, &projectID, &orgID, &tr.visibility, &tr.creatorID,
		&title, &tr.status, &backendOverride, &repoID, &branch,
		&parentThreadID, &parentSeq, &budgetCap, &tr.lastSeq,
		&catchUpID, &createdAt, &updatedAt,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return threadRow{}, false, nil
	}
	if err != nil {
		return threadRow{}, false, fmt.Errorf("relay: read thread %s: %w", threadID, err)
	}
	tr.projectID = projectID.String
	tr.orgID = orgID.String
	tr.title = title.String
	tr.backendOverride = backendOverride.String
	tr.repositoryID = repoID.String
	tr.branch = branch.String
	tr.parentThreadID = parentThreadID.String
	tr.parentSeq = parentSeq.Int64
	if budgetCap.Valid {
		v := budgetCap.Int64
		tr.budgetCapMicro = &v
	}
	tr.catchUpCardID = catchUpID.String
	tr.createdAt = createdAt.Int64
	tr.updatedAt = updatedAt.Int64
	return tr, true, nil
}

func scanMessageRow(scanner interface{ Scan(...any) error }) (messageRow, error) {
	var (
		m           messageRow
		mode        sql.NullString
		text        sql.NullString
		attachments sql.NullString
		turnID      sql.NullString
		createdAt   sql.NullInt64
	)
	if err := scanner.Scan(
		&m.id, &m.threadID, &m.seq, &m.senderID, &m.clientMsgID,
		&m.kind, &mode, &m.state, &text, &attachments, &turnID, &createdAt,
	); err != nil {
		return messageRow{}, err
	}
	m.mode = mode.String
	m.text = text.String
	m.meta = decodeMessageMeta(attachments.String)
	m.turnID = turnID.String
	m.createdAt = createdAt.Int64
	return m, nil
}

func queryMessageByID(ctx context.Context, q queryRower, msgID string) (messageRow, bool, error) {
	row := q.QueryRowContext(ctx, `
		SELECT id, thread_id, seq, sender_id, client_msg_id, kind, mode, state, text, attachments, turn_id, created_at
		FROM message
		WHERE id = ?`, msgID)
	m, err := scanMessageRow(row)
	if errors.Is(err, sql.ErrNoRows) {
		return messageRow{}, false, nil
	}
	if err != nil {
		return messageRow{}, false, fmt.Errorf("relay: read message %s: %w", msgID, err)
	}
	return m, true, nil
}

func queryMessageByClientID(ctx context.Context, q queryRower, senderID, clientMsgID string) (messageRow, bool, error) {
	row := q.QueryRowContext(ctx, `
		SELECT id, thread_id, seq, sender_id, client_msg_id, kind, mode, state, text, attachments, turn_id, created_at
		FROM message
		WHERE sender_id = ? AND client_msg_id = ?`, senderID, clientMsgID)
	m, err := scanMessageRow(row)
	if errors.Is(err, sql.ErrNoRows) {
		return messageRow{}, false, nil
	}
	if err != nil {
		return messageRow{}, false, fmt.Errorf("relay: lookup client_msg_id %s: %w", clientMsgID, err)
	}
	return m, true, nil
}

func queryQueuedMessages(ctx context.Context, q queryRower, threadID string) ([]messageRow, error) {
	rows, err := q.QueryContext(ctx, `
		SELECT id, thread_id, seq, sender_id, client_msg_id, kind, mode, state, text, attachments, turn_id, created_at
		FROM message
		WHERE thread_id = ? AND LOWER(state) = 'queued'
		ORDER BY seq ASC`, threadID)
	if err != nil {
		return nil, fmt.Errorf("relay: query queued messages for %s: %w", threadID, err)
	}
	defer func() { _ = rows.Close() }()
	var out []messageRow
	for rows.Next() {
		m, err := scanMessageRow(rows)
		if err != nil {
			return nil, fmt.Errorf("relay: scan queued message: %w", err)
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

func countQueuedMessages(ctx context.Context, q queryRower, threadID string) (int, error) {
	var n int
	if err := q.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM message WHERE thread_id = ? AND LOWER(state) = 'queued'`, threadID,
	).Scan(&n); err != nil {
		return 0, fmt.Errorf("relay: count queued messages for %s: %w", threadID, err)
	}
	return n, nil
}

func nextTopicSeqTx(ctx context.Context, w *store.Writer, topic string) (int64, error) {
	var last int64
	err := w.QueryRowContext(ctx, `SELECT last_seq FROM topic_seq WHERE topic = ?`, topic).Scan(&last)
	if errors.Is(err, sql.ErrNoRows) {
		return 1, nil
	}
	if err != nil {
		return 0, fmt.Errorf("relay: read topic_seq for %s: %w", topic, err)
	}
	return last + 1, nil
}

func appendTypedEvent(ctx context.Context, w *store.Writer, topic, evType string, payload proto.Message, idemKey string) (int64, error) {
	raw, err := stream.EncodePayload(evType, payload, idemKey)
	if err != nil {
		return 0, fmt.Errorf("relay: encode %s: %w", evType, err)
	}
	seq, err := w.AppendEvent(ctx, topic, evType, raw)
	if err != nil {
		return 0, fmt.Errorf("relay: append %s on %s: %w", evType, topic, err)
	}
	return seq, nil
}

// loadCatchUpCard reads the thread's latest CatchUpCard in O(1) via thread.catch_up_card_id
// ("cuc_<event_seq>") with fallback to the latest catchup.updated event on thread:<id> (ADR 0120).
func loadCatchUpCard(ctx context.Context, q queryRower, tr threadRow) (*v1.CatchUpCard, error) {
	topic := "thread:" + tr.id
	var (
		seq     int64
		evType  string
		payload []byte
		at      int64
		found   bool
	)
	if strings.HasPrefix(tr.catchUpCardID, "cuc_") {
		if cardSeq, err := strconv.ParseInt(strings.TrimPrefix(tr.catchUpCardID, "cuc_"), 10, 64); err == nil && cardSeq > 0 {
			err := q.QueryRowContext(ctx,
				`SELECT seq, type, payload, at FROM event WHERE topic = ? AND seq = ?`,
				topic, cardSeq,
			).Scan(&seq, &evType, &payload, &at)
			if err == nil {
				found = true
			} else if !errors.Is(err, sql.ErrNoRows) {
				return nil, fmt.Errorf("relay: read catchup card %s/%d: %w", tr.id, cardSeq, err)
			}
		}
	}
	if !found {
		err := q.QueryRowContext(ctx, `
			SELECT seq, type, payload, at
			FROM event
			WHERE topic = ? AND type = 'catchup.updated'
			ORDER BY seq DESC
			LIMIT 1`, topic,
		).Scan(&seq, &evType, &payload, &at)
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil
		}
		if err != nil {
			return nil, fmt.Errorf("relay: query catchup card for %s: %w", tr.id, err)
		}
	}
	ev := stream.DecodeCommittedEvent(topic, store.CommittedEvent{
		Topic:   topic,
		Seq:     seq,
		Type:    evType,
		Payload: payload,
		At:      at,
	})
	if cu := ev.GetCatchupUpdated(); cu != nil && cu.GetCard() != nil {
		return cu.GetCard(), nil
	}
	return nil, nil
}

func loadDecisions(ctx context.Context, q queryRower, threadID string) ([]*v1.Decision, error) {
	rows, err := q.QueryContext(ctx, `
		SELECT id, thread_id, COALESCE(message_id, ''), COALESCE(what, ''), COALESCE(why, ''), COALESCE(who, ''), COALESCE(at, 0)
		FROM decision
		WHERE thread_id = ?
		ORDER BY at ASC, id ASC`, threadID)
	if err != nil {
		return nil, fmt.Errorf("relay: query decisions for %s: %w", threadID, err)
	}
	defer func() { _ = rows.Close() }()
	var out []*v1.Decision
	for rows.Next() {
		d := &v1.Decision{}
		if err := rows.Scan(&d.Id, &d.ThreadId, &d.MessageId, &d.What, &d.Why, &d.Who, &d.At); err != nil {
			return nil, fmt.Errorf("relay: scan decision: %w", err)
		}
		out = append(out, d)
	}
	return out, rows.Err()
}

func queryActiveTurnSQL(ctx context.Context, q queryRower, threadID string) (ActiveTurnInfo, bool, error) {
	var (
		info        ActiveTurnInfo
		cosenderRaw sql.NullString
	)
	err := q.QueryRowContext(ctx, `
		SELECT id, thread_id, initiator_id, COALESCE(cosender_ids, '[]'), state
		FROM turn
		WHERE thread_id = ? AND LOWER(state) IN ('starting', 'running', 'steering', 'waiting')
		ORDER BY started_at DESC, id DESC
		LIMIT 1`, threadID).Scan(&info.TurnID, &info.ThreadID, &info.InitiatorID, &cosenderRaw, &info.State)
	if errors.Is(err, sql.ErrNoRows) {
		return ActiveTurnInfo{}, false, nil
	}
	if err != nil {
		return ActiveTurnInfo{}, false, fmt.Errorf("relay: query active turn for %s: %w", threadID, err)
	}
	if cosenderRaw.Valid && strings.TrimSpace(cosenderRaw.String) != "" {
		_ = json.Unmarshal([]byte(cosenderRaw.String), &info.CosenderIDs)
	}
	return info, true, nil
}

func sqlHasAnyBudgetCap(ctx context.Context, st *store.Store, scopes []BudgetScope) (bool, error) {
	var hasCap bool
	err := st.Read(ctx, func(r *store.Reader) error {
		for _, sc := range scopes {
			if sc.ScopeKind == "" || sc.ScopeID == "" {
				continue
			}
			if sc.ScopeKind == "thread" {
				var capNull sql.NullInt64
				err := r.QueryRowContext(ctx,
					`SELECT budget_cap_micro FROM thread WHERE id = ?`, sc.ScopeID,
				).Scan(&capNull)
				if err != nil && !errors.Is(err, sql.ErrNoRows) {
					return err
				}
				if capNull.Valid && capNull.Int64 > 0 {
					hasCap = true
					return nil
				}
				continue
			}
			period := sc.Period
			if period == "" {
				period = "month"
			}
			var capNull sql.NullInt64
			err := r.QueryRowContext(ctx,
				`SELECT cap_micro FROM budget WHERE scope_kind = ? AND scope_id = ? AND period = ?`,
				sc.ScopeKind, sc.ScopeID, period,
			).Scan(&capNull)
			if err != nil && !errors.Is(err, sql.ErrNoRows) {
				return err
			}
			if capNull.Valid && capNull.Int64 > 0 {
				hasCap = true
				return nil
			}
		}
		return nil
	})
	if err != nil {
		return false, fmt.Errorf("relay: check budget caps: %w", err)
	}
	return hasCap, nil
}

func sqlCheckBudget(ctx context.Context, st *store.Store, scopes []BudgetScope) (BudgetCheckResult, error) {
	out := BudgetCheckResult{Allowed: true, Unlimited: true}
	err := st.Read(ctx, func(r *store.Reader) error {
		for _, sc := range scopes {
			if sc.ScopeKind == "" || sc.ScopeID == "" {
				continue
			}
			period := sc.Period
			if period == "" {
				period = "month"
			}
			var (
				capNull sql.NullInt64
				qerr    error
			)
			if sc.ScopeKind == "thread" {
				qerr = r.QueryRowContext(ctx,
					`SELECT budget_cap_micro FROM thread WHERE id = ?`, sc.ScopeID,
				).Scan(&capNull)
			} else {
				qerr = r.QueryRowContext(ctx,
					`SELECT cap_micro FROM budget WHERE scope_kind = ? AND scope_id = ? AND period = ?`,
					sc.ScopeKind, sc.ScopeID, period,
				).Scan(&capNull)
			}
			if qerr != nil && !errors.Is(qerr, sql.ErrNoRows) {
				return qerr
			}
			if !capNull.Valid || capNull.Int64 <= 0 {
				continue
			}
			out.Unlimited = false
			spent, serr := sqlSpentForScope(ctx, r, sc.ScopeKind, sc.ScopeID)
			if serr != nil {
				return serr
			}
			if spent >= capNull.Int64 {
				exceeded := sc
				exceeded.Period = period
				out.Allowed = false
				out.ExceededScope = &exceeded
				out.CapMicro = capNull.Int64
				out.SpentMicro = spent
				return nil
			}
		}
		return nil
	})
	if err != nil {
		return BudgetCheckResult{}, fmt.Errorf("relay: evaluate sql budget: %w", err)
	}
	return out, nil
}

func sqlSpentForScope(ctx context.Context, r *store.Reader, scopeKind, scopeID string) (int64, error) {
	var spent sql.NullInt64
	var err error
	switch scopeKind {
	case "thread":
		err = r.QueryRowContext(ctx, `
			SELECT COALESCE(SUM(u.cost_micro), 0)
			FROM usage u
			JOIN turn t ON t.id = u.turn_id
			WHERE t.thread_id = ?`, scopeID).Scan(&spent)
	case "member":
		err = r.QueryRowContext(ctx, `
			SELECT COALESCE(SUM(u.cost_micro), 0)
			FROM usage u
			JOIN turn t ON t.id = u.turn_id
			WHERE t.initiator_id = ?`, scopeID).Scan(&spent)
	case "project":
		err = r.QueryRowContext(ctx, `
			SELECT COALESCE(SUM(u.cost_micro), 0)
			FROM usage u
			JOIN turn t ON t.id = u.turn_id
			JOIN thread th ON th.id = t.thread_id
			WHERE th.project_id = ?`, scopeID).Scan(&spent)
	case "organization":
		err = r.QueryRowContext(ctx, `
			SELECT COALESCE(SUM(cost_micro), 0)
			FROM usage
			WHERE org_id = ?`, scopeID).Scan(&spent)
	default:
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	return spent.Int64, nil
}

func sideEffectToProto(se outbox.SideEffect) *v1.SideEffect {
	return &v1.SideEffect{
		Id:          se.ID,
		OriginKind:  se.OriginKind,
		OriginId:    se.OriginID,
		ThreadId:    se.ThreadID,
		InitiatorId: se.InitiatorID,
		Kind:        string(se.Kind),
		Target:      se.Target,
		State:       outbox.StateToProto(se.State),
		Attempts:    int32(se.Attempts), //nolint:gosec // small attempt count
		Result:      se.Result,
		CreatedAt:   se.CreatedAt,
		UpdatedAt:   se.UpdatedAt,
		ResolvedBy:  se.ResolvedBy,
		Resolution:  se.Resolution,
	}
}
