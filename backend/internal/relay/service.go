package relay

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"reflect"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/oklog/ulid/v2"

	v1 "github.com/CodeByVoid/guildhall/backend/gen/guildhall/v1"
	"github.com/CodeByVoid/guildhall/backend/gen/guildhall/v1/guildhallv1connect"
	"github.com/CodeByVoid/guildhall/backend/internal/audit"
	"github.com/CodeByVoid/guildhall/backend/internal/identity"
	"github.com/CodeByVoid/guildhall/backend/internal/policy"
	"github.com/CodeByVoid/guildhall/backend/internal/store"
)

type accessMode int

const (
	accessRead accessMode = iota
	accessMetadata
	accessWrite
)

type queuedEntry struct {
	id       string
	seq      int64
	senderID string
	redLine  bool
}

// Service implements Guild Hall's C3 `relay` component and the complete Connect v2
// `guildhall.v1.ThreadServiceHandler` interface (WP-101, Master Plan Part 20 C3).
type Service struct {
	cfg     Config
	store   *store.Store
	policy  *policy.Engine
	turns   TurnScheduler
	budgets BudgetChecker
	blobs   BlobStore
	outbox  OutboxPort
	audit   AuditSink
	txAudit TxAuditSink
	feishu  FeishuMirror
	signoff SignOffProcessor
	killSw  KillSwitchChecker
	metrics Metrics
	log     *slog.Logger
	now     func() time.Time

	// In-memory per-thread queue index (rebuilt from SQLite on New/ReloadQueues; updated only
	// after SQLite commit via Writer.AfterCommit, NEVER held across SQLite or network I/O).
	qMu            sync.RWMutex
	queues         map[string][]queuedEntry // threadID -> queued messages in seq order
	mergeOverrides map[string]bool          // threadID -> explicit false override (lead may only turn off)
	stopCooldowns  map[string]time.Time     // threadID -> cooldown deadline after StopTurn
}

var _ guildhallv1connect.ThreadServiceHandler = (*Service)(nil)

// New constructs a relay Service backed by deps.Store, hydrates its in-memory per-thread queue
// index from SQLite, and returns a ready ThreadServiceHandler.
func New(ctx context.Context, cfg Config, deps Deps) (*Service, error) {
	if deps.Store == nil {
		return nil, errors.New("relay: store is required")
	}
	norm := cfg.normalized()

	nowFn := deps.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	logger := deps.Logger
	if logger == nil {
		logger = slog.New(slog.DiscardHandler)
	}
	met := nilIfTypedNil(deps.Metrics)
	if met == nil {
		met = nopMetrics{}
	}

	pol := deps.Policy
	if pol == nil {
		var err error
		pol, err = policy.New(ctx, policy.Options{
			Store: deps.Store,
			Now:   nowFn,
		})
		if err != nil {
			return nil, fmt.Errorf("relay: init default policy engine: %w", err)
		}
	}

	turnsPort := nilIfTypedNil(deps.Turns)
	budgetsPort := nilIfTypedNil(deps.Budgets)
	blobsPort := nilIfTypedNil(deps.Blobs)
	outboxPort := nilIfTypedNil(deps.Outbox)
	auditPort := nilIfTypedNil(deps.Audit)
	feishuPort := nilIfTypedNil(deps.Feishu)
	signoffPort := nilIfTypedNil(deps.SignOff)

	var txAud TxAuditSink
	if auditPort != nil {
		if ta, ok := auditPort.(TxAuditSink); ok {
			txAud = ta
		}
	}

	svc := &Service{
		cfg:            norm,
		store:          deps.Store,
		policy:         pol,
		turns:          turnsPort,
		budgets:        budgetsPort,
		blobs:          blobsPort,
		outbox:         outboxPort,
		audit:          auditPort,
		txAudit:        txAud,
		feishu:         feishuPort,
		signoff:        signoffPort,
		killSw:         deps.KillSwitch,
		metrics:        met,
		log:            logger,
		now:            nowFn,
		queues:         make(map[string][]queuedEntry),
		mergeOverrides: make(map[string]bool),
		stopCooldowns:  make(map[string]time.Time),
	}
	if err := svc.ReloadQueues(ctx); err != nil {
		return nil, err
	}
	return svc, nil
}

// Config returns the normalized effective configuration.
func (s *Service) Config() Config { return s.cfg }

// StopCooldown returns the configured post-stop cooldown duration before the next turn starts (default 3 s).
func (s *Service) StopCooldown() time.Duration { return s.cfg.StopCooldown }

// CooldownRemaining returns the remaining post-stop cooldown for threadID (0 if none active).
func (s *Service) CooldownRemaining(threadID string) time.Duration {
	s.qMu.RLock()
	until, ok := s.stopCooldowns[threadID]
	s.qMu.RUnlock()
	if !ok {
		return 0
	}
	rem := until.Sub(s.now())
	if rem <= 0 {
		return 0
	}
	return rem
}

// ReloadQueues rebuilds the in-memory per-thread queue index from SQLite `message` rows in state
// `queued` (Master Plan C3 "State it owns").
func (s *Service) ReloadQueues(ctx context.Context) error {
	rebuilt := make(map[string][]queuedEntry)
	err := s.store.Read(ctx, func(r *store.Reader) error {
		rows, err := r.QueryContext(ctx, `
			SELECT id, thread_id, seq, sender_id, COALESCE(attachments, '[]')
			FROM message
			WHERE LOWER(state) = 'queued'
			ORDER BY thread_id ASC, seq ASC`)
		if err != nil {
			return fmt.Errorf("relay: reload queued messages: %w", err)
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			var (
				id, threadID, senderID, attRaw string
				seq                            int64
			)
			if err := rows.Scan(&id, &threadID, &seq, &senderID, &attRaw); err != nil {
				return fmt.Errorf("relay: scan queued message: %w", err)
			}
			meta := decodeMessageMeta(attRaw)
			rebuilt[threadID] = append(rebuilt[threadID], queuedEntry{
				id:       id,
				seq:      seq,
				senderID: senderID,
				redLine:  meta.RedLine,
			})
		}
		return rows.Err()
	})
	if err != nil {
		return err
	}
	s.qMu.Lock()
	s.queues = rebuilt
	maxLen := s.maxQueueLengthLocked()
	s.qMu.Unlock()
	s.metrics.SetMaxQueueLength(maxLen)
	return nil
}

// QueueSnapshot returns the current queued message IDs for threadID in seq order.
func (s *Service) QueueSnapshot(threadID string) []string {
	s.qMu.RLock()
	entries := s.queues[threadID]
	out := make([]string, len(entries))
	for i, e := range entries {
		out[i] = e.id
	}
	s.qMu.RUnlock()
	return out
}

func (s *Service) setQueueEntries(threadID string, entries []queuedEntry) {
	s.qMu.Lock()
	if len(entries) == 0 {
		delete(s.queues, threadID)
	} else {
		cp := make([]queuedEntry, len(entries))
		copy(cp, entries)
		s.queues[threadID] = cp
	}
	maxLen := s.maxQueueLengthLocked()
	s.qMu.Unlock()
	s.metrics.SetMaxQueueLength(maxLen)
}

func (s *Service) maxQueueLengthLocked() int {
	maxLen := 0
	for _, q := range s.queues {
		if len(q) > maxLen {
			maxLen = len(q)
		}
	}
	return maxLen
}

func entriesFromMessages(msgs []messageRow) []queuedEntry {
	if len(msgs) == 0 {
		return nil
	}
	out := make([]queuedEntry, len(msgs))
	for i, m := range msgs {
		out[i] = queuedEntry{
			id:       m.id,
			seq:      m.seq,
			senderID: m.senderID,
			redLine:  m.meta.RedLine,
		}
	}
	return out
}

// ---------- R49 same-sender merge & C3 conflict hint ----------

// SetThreadMergeSameSender allows a project lead (or admin/super_admin, or private-thread creator)
// to turn R49 same-sender merging off for one thread; turning it on while the hub policy
// `turn.queue.merge_same_sender` is off is refused (Master Plan C3 [V6]).
func (s *Service) SetThreadMergeSameSender(ctx context.Context, actorID, threadID string, enabled bool) error {
	if strings.TrimSpace(threadID) == "" {
		return errInvalidArgument("thread_id is required")
	}
	actor, err := s.loadActor(ctx, actorID)
	if err != nil {
		return err
	}
	tr, err := s.loadThread(ctx, threadID)
	if err != nil {
		return err
	}
	if tr.visibility == "private" {
		if actor.MemberID != tr.creatorID {
			return errPrivateThread()
		}
	} else if !s.isLeadOrAdmin(ctx, actor, tr.projectID) {
		return errPermissionRole("only a project lead or admin may change thread merge settings")
	}
	if enabled && !s.policy.MergeSameSender(ctx) {
		return errInvalidArgument("cannot enable per-thread merge when hub policy turn.queue.merge_same_sender is off")
	}
	s.qMu.Lock()
	if enabled {
		delete(s.mergeOverrides, threadID)
	} else {
		s.mergeOverrides[threadID] = false
	}
	s.qMu.Unlock()
	return nil
}

// MergeSameSenderEffective reports whether R49 same-sender merging is active for threadID.
// A lead's per-thread false override always wins over the hub policy; the hub policy being false
// always disables merging (Master Plan C3 [V6]).
func (s *Service) MergeSameSenderEffective(ctx context.Context, threadID string) bool {
	if !s.policy.MergeSameSender(ctx) {
		return false
	}
	s.qMu.RLock()
	ov, has := s.mergeOverrides[threadID]
	s.qMu.RUnlock()
	if has && !ov {
		return false
	}
	return true
}

// ClaimQueuedBatch atomically claims the next turn's message batch from threadID's queue inside
// the caller's SQLite writer transaction (for WP-102 `internal/turns`).
//
// Rules enforced:
//   - Interrupted threads hold their queue until Continue/Restart: returns (zero, false, nil).
//   - A head message flagged `red_line` waits for Chairman Feishu approval: returns (zero, false, nil).
//   - When R49 `turn.queue.merge_same_sender` is off (default) or overridden off for the thread,
//     exactly 1 head message is claimed.
//   - When on, consecutive queued messages from the same sender are merged in seq order up to
//     `MergeMaxMessages` (10) and `MaxTextBytes` (64 KiB), stopping at any different sender or any
//     red-line message; every message keeps its own row and original seq, moves to `in_turn`, and
//     appears in `MergedMessageSeqs`.
//   - Computes a PII-free ConflictHint when remaining queued requests involve multiple distinct senders.
func (s *Service) ClaimQueuedBatch(ctx context.Context, w *store.Writer, threadID, turnID string) (TurnBatch, bool, error) {
	if w == nil {
		return TurnBatch{}, false, errInvalidArgument("writer is required")
	}
	if strings.TrimSpace(threadID) == "" || strings.TrimSpace(turnID) == "" {
		return TurnBatch{}, false, errInvalidArgument("thread_id and turn_id are required")
	}

	tr, found, err := queryThreadByID(ctx, w, threadID)
	if err != nil {
		return TurnBatch{}, false, err
	}
	if !found {
		return TurnBatch{}, false, errNotFound("thread")
	}
	if isInterruptedStatus(tr.status) || isArchivedStatus(tr.status) {
		return TurnBatch{}, false, nil
	}

	queued, err := queryQueuedMessages(ctx, w, threadID)
	if err != nil {
		return TurnBatch{}, false, err
	}
	if len(queued) == 0 {
		return TurnBatch{}, false, nil
	}

	head := queued[0]
	if head.meta.RedLine {
		// Red-line head message waits for Chairman Feishu approval (C3 R3 & R49).
		return TurnBatch{}, false, nil
	}

	mergeOn := s.MergeSameSenderEffective(ctx, threadID)
	claimed := []messageRow{head}
	combinedLen := len(head.text)

	if mergeOn {
		for _, m := range queued[1:] {
			if m.senderID != head.senderID {
				break
			}
			if m.meta.RedLine {
				break
			}
			if len(claimed) >= s.cfg.MergeMaxMessages {
				break
			}
			nextLen := combinedLen + 2 + len(m.text) // "\n\n" separator
			if nextLen > s.cfg.MaxTextBytes {
				break
			}
			claimed = append(claimed, m)
			combinedLen = nextLen
		}
	}

	remaining := queued[len(claimed):]
	seqs := make([]int64, 0, len(claimed))
	protoMsgs := make([]*v1.Message, 0, len(claimed))
	texts := make([]string, 0, len(claimed))
	var combinedAtts []*v1.Attachment

	for i := range claimed {
		res, err := w.ExecContext(ctx,
			`UPDATE message SET state = 'in_turn', turn_id = ? WHERE id = ? AND LOWER(state) = 'queued'`,
			turnID, claimed[i].id)
		if err != nil {
			return TurnBatch{}, false, fmt.Errorf("relay: claim queued message %s: %w", claimed[i].id, err)
		}
		affected, _ := res.RowsAffected()
		if affected == 0 {
			return TurnBatch{}, false, fmt.Errorf("relay: queued message %s changed state concurrently", claimed[i].id)
		}
		claimed[i].state = "in_turn"
		claimed[i].turnID = turnID
		seqs = append(seqs, claimed[i].seq)
		protoMsgs = append(protoMsgs, claimed[i].toProto())
		if claimed[i].text != "" {
			texts = append(texts, claimed[i].text)
		}
		combinedAtts = append(combinedAtts, attachmentsToProto(claimed[i].meta.Attachments)...)
	}

	var hint string
	if !s.cfg.DisableConflict {
		hint = buildConflictHint(claimed[0].senderID, remaining)
	}

	remEntries := entriesFromMessages(remaining)
	mergedCount := 0
	if len(claimed) > 1 {
		mergedCount = len(claimed)
	}
	w.AfterCommit(func() {
		s.setQueueEntries(threadID, remEntries)
		if mergedCount > 0 {
			s.metrics.AddMessagesMerged(mergedCount)
		}
	})

	return TurnBatch{
		ThreadID:          threadID,
		InitiatorID:       head.senderID,
		Messages:          protoMsgs,
		MergedMessageSeqs: seqs,
		CombinedText:      strings.Join(texts, "\n\n"),
		Attachments:       combinedAtts,
		ConflictHint:      hint,
		RemainingQueued:   len(remaining),
	}, true, nil
}

// ClaimQueuedBatchTx is a convenience wrapper around ClaimQueuedBatch running in its own store.Tx.
func (s *Service) ClaimQueuedBatchTx(ctx context.Context, threadID, turnID string) (TurnBatch, bool, error) {
	var (
		batch   TurnBatch
		claimed bool
	)
	err := s.store.Tx(ctx, func(w *store.Writer) error {
		var cerr error
		batch, claimed, cerr = s.ClaimQueuedBatch(ctx, w, threadID, turnID)
		return cerr
	})
	return batch, claimed, err
}

// ConflictHintForThread inspects the currently queued messages of threadID and returns the
// coordinator conflict hint when two or more queued messages come from different senders.
// The returned string NEVER contains any member name, ID, email, or Feishu identifier (§0.2 item 5).
func (s *Service) ConflictHintForThread(ctx context.Context, threadID string) (string, int, error) {
	if s.cfg.DisableConflict {
		return "", 0, nil
	}
	var queued []messageRow
	err := s.store.Read(ctx, func(r *store.Reader) error {
		var qerr error
		queued, qerr = queryQueuedMessages(ctx, r, threadID)
		return qerr
	})
	if err != nil {
		return "", 0, err
	}
	return conflictHintForEntries(entriesFromMessages(queued))
}

func buildConflictHint(startingSenderID string, remaining []messageRow) string {
	if len(remaining) == 0 {
		return ""
	}
	senders := make(map[string]struct{}, len(remaining)+1)
	if startingSenderID != "" {
		senders[startingSenderID] = struct{}{}
	}
	for _, m := range remaining {
		if m.senderID != "" {
			senders[m.senderID] = struct{}{}
		}
	}
	if len(senders) < 2 {
		return ""
	}
	return formatConflictHint(len(remaining))
}

func conflictHintForEntries(entries []queuedEntry) (string, int, error) {
	if len(entries) < 2 {
		return "", len(entries), nil
	}
	senders := make(map[string]struct{}, len(entries))
	for _, e := range entries {
		if e.senderID != "" {
			senders[e.senderID] = struct{}{}
		}
	}
	if len(senders) < 2 {
		return "", len(entries), nil
	}
	return formatConflictHint(len(entries)), len(entries), nil
}

// formatConflictHint returns the coordinator system-context note without any sender identity (§0.2 item 5, C3).
func formatConflictHint(count int) string {
	if count <= 1 {
		return "1 queued request from another person follows; if they conflict, ask one question before acting."
	}
	return fmt.Sprintf("%d queued requests from different people follow; if they conflict, ask one question before acting.", count)
}

// ---------- V6-3 Deactivation hook ----------

// WithdrawAllQueued transitions every `queued` message of memberID across all threads to
// `withdrawn` with reason (default "member_deactivated"), appends `message.withdrawn` and
// `queue.changed` on each affected thread, preserves other members' queue order, and audits each
// withdrawal (Master Plan C3 [V6] V6-3).
func (s *Service) WithdrawAllQueued(ctx context.Context, memberID, reason string) (int, error) {
	memberID = strings.TrimSpace(memberID)
	if memberID == "" {
		return 0, errInvalidArgument("member_id is required")
	}
	reason = strings.TrimSpace(reason)
	if reason == "" {
		reason = "member_deactivated"
	}

	var withdrawnCount int
	err := s.store.Tx(ctx, func(w *store.Writer) error {
		rows, err := w.QueryContext(ctx, `
			SELECT id, thread_id, seq, sender_id, client_msg_id, kind, mode, state, text, attachments, turn_id, created_at
			FROM message
			WHERE sender_id = ? AND LOWER(state) = 'queued'
			ORDER BY thread_id ASC, seq ASC`, memberID)
		if err != nil {
			return fmt.Errorf("relay: list queued messages for deactivated member %s: %w", memberID, err)
		}
		var byThread = make(map[string][]messageRow)
		var threadOrder []string
		for rows.Next() {
			m, serr := scanMessageRow(rows)
			if serr != nil {
				_ = rows.Close()
				return fmt.Errorf("relay: scan queued message: %w", serr)
			}
			if _, seen := byThread[m.threadID]; !seen {
				threadOrder = append(threadOrder, m.threadID)
			}
			byThread[m.threadID] = append(byThread[m.threadID], m)
		}
		if rerr := rows.Err(); rerr != nil {
			_ = rows.Close()
			return rerr
		}
		_ = rows.Close()

		nowMs := s.now().UTC().UnixMilli()
		for _, threadID := range threadOrder {
			topic := "thread:" + threadID
			var lastEvSeq int64
			for _, m := range byThread[threadID] {
				m.state = "withdrawn"
				m.meta.WithdrawReason = reason
				attEncoded, err := encodeMessageMeta(m.meta)
				if err != nil {
					return err
				}
				if _, err := w.ExecContext(ctx,
					`UPDATE message SET state = 'withdrawn', attachments = ? WHERE id = ? AND LOWER(state) = 'queued'`,
					attEncoded, m.id); err != nil {
					return fmt.Errorf("relay: withdraw message %s: %w", m.id, err)
				}
				evSeq, err := appendTypedEvent(ctx, w, topic, "message.withdrawn", &v1.MessagePayload{
					Message: m.toProto(),
					By:      "system",
				}, "")
				if err != nil {
					return err
				}
				lastEvSeq = evSeq
				withdrawnCount++

				if err := s.auditInTx(ctx, w, "system", "message.withdrawn", threadID, map[string]any{
					"thread_id":  threadID,
					"message_id": m.id,
					"seq":        m.seq,
					"sender_id":  memberID,
					"reason":     reason,
				}); err != nil {
					return err
				}
			}

			remaining, err := queryQueuedMessages(ctx, w, threadID)
			if err != nil {
				return err
			}
			remIDs := make([]string, len(remaining))
			for i, r := range remaining {
				remIDs[i] = r.id
			}
			evSeq, err := appendTypedEvent(ctx, w, topic, "queue.changed", &v1.QueueChanged{
				ThreadId:   threadID,
				MessageIds: remIDs,
			}, "")
			if err != nil {
				return err
			}
			if evSeq > lastEvSeq {
				lastEvSeq = evSeq
			}
			if _, err := w.ExecContext(ctx,
				`UPDATE thread SET last_seq = ?, updated_at = ? WHERE id = ?`,
				lastEvSeq, nowMs, threadID); err != nil {
				return fmt.Errorf("relay: update thread %s after withdraw all: %w", threadID, err)
			}
			tid := threadID
			remEntries := entriesFromMessages(remaining)
			w.AfterCommit(func() {
				s.setQueueEntries(tid, remEntries)
			})
		}
		return nil
	})
	if err != nil {
		return 0, err
	}
	return withdrawnCount, nil
}

// ---------- Thread snapshot helper (for stream.Hub integration) ----------

// BuildThreadSnapshot constructs a canonical ThreadSnapshot and topic seq for `thread:<id>`.
func (s *Service) BuildThreadSnapshot(ctx context.Context, threadID string, messageLimit int) (*v1.ThreadSnapshot, int64, error) {
	if messageLimit <= 0 {
		messageLimit = DefaultHistoryLimit
	}
	var (
		snap *v1.ThreadSnapshot
		seq  int64
	)
	err := s.store.Read(ctx, func(r *store.Reader) error {
		tr, found, err := queryThreadByID(ctx, r, threadID)
		if err != nil {
			return err
		}
		if !found {
			return errNotFound("thread")
		}
		var topicSeq sql.NullInt64
		if err := r.QueryRowContext(ctx, `SELECT last_seq FROM topic_seq WHERE topic = ?`, "thread:"+threadID).Scan(&topicSeq); err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		seq = topicSeq.Int64
		if tr.lastSeq > seq {
			seq = tr.lastSeq
		}

		queuedRows, err := queryQueuedMessages(ctx, r, threadID)
		if err != nil {
			return err
		}
		queuedProtos := make([]*v1.Message, len(queuedRows))
		for i, q := range queuedRows {
			queuedProtos[i] = q.toProto()
		}

		rows, err := r.QueryContext(ctx, `
			SELECT id, thread_id, seq, sender_id, client_msg_id, kind, mode, state, text, attachments, turn_id, created_at
			FROM message
			WHERE thread_id = ?
			ORDER BY seq DESC
			LIMIT ?`, threadID, messageLimit)
		if err != nil {
			return err
		}
		var msgs []*v1.Message
		for rows.Next() {
			m, serr := scanMessageRow(rows)
			if serr != nil {
				_ = rows.Close()
				return serr
			}
			msgs = append(msgs, m.toProto())
		}
		if rerr := rows.Err(); rerr != nil {
			_ = rows.Close()
			return rerr
		}
		_ = rows.Close()
		slices.Reverse(msgs)

		cu, err := loadCatchUpCard(ctx, r, tr)
		if err != nil {
			return err
		}

		snap = &v1.ThreadSnapshot{
			Thread:   tr.toProto(int32(len(queuedRows))), //nolint:gosec // bounded queue count
			Messages: msgs,
			Queued:   queuedProtos,
			CatchUp:  cu,
		}
		return nil
	})
	if err != nil {
		return nil, 0, err
	}
	return snap, seq, nil
}

// ---------- Shared auth, policy, budget, and audit helpers ----------

func (s *Service) requireSession(ctx context.Context) (identity.Session, error) {
	sess, ok := identity.SessionFromContext(ctx)
	if !ok || strings.TrimSpace(sess.MemberID) == "" {
		return identity.Session{}, errUnauthenticated("authentication required")
	}
	return sess, nil
}

func (s *Service) loadActor(ctx context.Context, memberID string) (policy.Actor, error) {
	actor, err := s.policy.LoadActor(ctx, memberID)
	if err != nil {
		var pe *policy.Error
		if errors.As(err, &pe) && pe.Code == policy.CodeNotFound {
			return policy.Actor{}, errUnauthenticated("member not found")
		}
		return policy.Actor{}, policyErrToRelayError(err)
	}
	if actor.EffectiveStatus() == policy.MemberStatusDeactivated {
		return policy.Actor{}, &Error{
			Code:    policyCodeToConnect(policy.CodePermissionDenied),
			Reason:  policy.ReasonMemberDeactivated,
			Message: "member is deactivated",
		}
	}
	return actor, nil
}

func (s *Service) loadThread(ctx context.Context, threadID string) (threadRow, error) {
	var (
		tr    threadRow
		found bool
	)
	err := s.store.Read(ctx, func(r *store.Reader) error {
		var qerr error
		tr, found, qerr = queryThreadByID(ctx, r, threadID)
		return qerr
	})
	if err != nil {
		return threadRow{}, err
	}
	if !found {
		return threadRow{}, errNotFound("thread")
	}
	return tr, nil
}

func (s *Service) loadMessageAndThread(ctx context.Context, msgID string) (messageRow, threadRow, error) {
	var (
		msg      messageRow
		tr       threadRow
		foundMsg bool
		foundThr bool
	)
	err := s.store.Read(ctx, func(r *store.Reader) error {
		var err error
		msg, foundMsg, err = queryMessageByID(ctx, r, msgID)
		if err != nil || !foundMsg {
			return err
		}
		tr, foundThr, err = queryThreadByID(ctx, r, msg.threadID)
		return err
	})
	if err != nil {
		return messageRow{}, threadRow{}, err
	}
	if !foundMsg {
		return messageRow{}, threadRow{}, errNotFound("message")
	}
	if !foundThr {
		return messageRow{}, threadRow{}, errNotFound("thread")
	}
	return msg, tr, nil
}

// authorizeThread enforces the private-thread hard invariant (§0.2 items 7 & 22) FIRST, then
// evaluates shared-thread role permissions through internal/policy (C7).
// Returns the resulting policy.Effect so callers can distinguish EffectAllow / EffectReadOnly / EffectMetadataOnly.
func (s *Service) authorizeThread(ctx context.Context, actor policy.Actor, tr threadRow, mode accessMode) (policy.Effect, error) {
	// HARD INVARIANT (§0.2 items 7 & 22, Master Plan 8.1 & 8.6):
	// Private threads are strictly creator-only for EVERY role — admin, super_admin, executive,
	// release_manager, and owner included.
	if tr.visibility == "private" {
		if actor.MemberID != tr.creatorID {
			return policy.EffectDeny, errPrivateThread()
		}
		dec := s.policy.Evaluate(ctx, policy.Request{
			Actors: []policy.Actor{actor},
			Action: "thread.private",
			Target: policy.Target{
				Kind:             "thread",
				ID:               tr.id,
				ThreadID:         tr.id,
				ProjectID:        tr.projectID,
				ThreadVisibility: "private",
				ThreadCreatorID:  tr.creatorID,
			},
		})
		if !dec.Allowed {
			return dec.Effect, decisionToError(dec)
		}
		return policy.EffectAllow, nil
	}

	// Shared thread: evaluate via policy engine (`thread.ask_shared`).
	dec := s.policy.Evaluate(ctx, policy.Request{
		Actors: []policy.Actor{actor},
		Action: "thread.ask_shared",
		Target: policy.Target{
			Kind:             "thread",
			ID:               tr.id,
			ThreadID:         tr.id,
			ProjectID:        tr.projectID,
			ThreadVisibility: "shared",
			ThreadCreatorID:  tr.creatorID,
		},
	})
	switch mode {
	case accessWrite:
		if dec.Effect == policy.EffectAllow {
			return dec.Effect, nil
		}
		if dec.Effect == policy.EffectReadOnly || dec.Effect == policy.EffectMetadataOnly {
			return dec.Effect, errPermissionRole("read-only role cannot modify or post to this thread")
		}
		return dec.Effect, decisionToError(dec)
	case accessRead:
		if dec.Effect == policy.EffectAllow || dec.Effect == policy.EffectReadOnly {
			return dec.Effect, nil
		}
		if dec.Effect == policy.EffectMetadataOnly {
			return dec.Effect, errPermissionRole("metadata-only admin access cannot read thread content without project membership")
		}
		return dec.Effect, decisionToError(dec)
	case accessMetadata:
		if dec.Effect == policy.EffectAllow || dec.Effect == policy.EffectReadOnly || dec.Effect == policy.EffectMetadataOnly {
			return dec.Effect, nil
		}
		return dec.Effect, decisionToError(dec)
	default:
		return policy.EffectDeny, errPermissionRole("access denied")
	}
}

func (s *Service) isLeadOrAdmin(ctx context.Context, actor policy.Actor, projectID string) bool {
	if s.hasAdminRole(actor) {
		return true
	}
	if projectID == "" {
		return false
	}
	dec := s.policy.Evaluate(ctx, policy.Request{
		Actors: []policy.Actor{actor},
		Action: "project.approve",
		Target: policy.Target{
			Kind:      "project",
			ID:        projectID,
			ProjectID: projectID,
		},
	})
	return dec.Allowed
}

func (s *Service) hasAdminRole(actor policy.Actor) bool {
	nowMs := s.now().UTC().UnixMilli()
	for _, g := range actor.Roles {
		if policy.IsExpiredGrant(g, nowMs) {
			continue
		}
		if g.Scope == policy.ScopeAll && (g.Role == policy.RoleAdmin || g.Role == policy.RoleSuperAdmin) {
			return true
		}
	}
	return false
}

func (s *Service) hasExecutiveOrAdminRole(actor policy.Actor) (isExec, isAdmin bool) {
	nowMs := s.now().UTC().UnixMilli()
	for _, g := range actor.Roles {
		if policy.IsExpiredGrant(g, nowMs) {
			continue
		}
		if g.Scope == policy.ScopeAll {
			switch g.Role {
			case policy.RoleAdmin, policy.RoleSuperAdmin:
				isAdmin = true
			case policy.RoleExecutive:
				isExec = true
			}
		}
	}
	return isExec, isAdmin
}

func (s *Service) activeTurnForThread(ctx context.Context, threadID string) (ActiveTurnInfo, bool, error) {
	if insp, ok := s.turns.(ActiveTurnInspector); ok {
		info, found, err := insp.ActiveTurn(ctx, threadID)
		if err != nil {
			return ActiveTurnInfo{}, false, err
		}
		if found {
			return info, true, nil
		}
	}
	var (
		info  ActiveTurnInfo
		found bool
	)
	err := s.store.Read(ctx, func(r *store.Reader) error {
		var qerr error
		info, found, qerr = queryActiveTurnSQL(ctx, r, threadID)
		return qerr
	})
	return info, found, err
}

// checkBudgets enforces R50/Q6: when every budget field in the scope chain is null (Unlimited, the
// default), CheckBudget is NEVER invoked and no budget warning or budget_cap error can occur.
func (s *Service) checkBudgets(ctx context.Context, tr threadRow, memberID string) error {
	scopes := make([]BudgetScope, 0, 4)
	scopes = append(scopes, BudgetScope{ScopeKind: "thread", ScopeID: tr.id, Period: "month"})
	if memberID != "" {
		scopes = append(scopes, BudgetScope{ScopeKind: "member", ScopeID: memberID, Period: "month"})
	}
	if tr.projectID != "" {
		scopes = append(scopes, BudgetScope{ScopeKind: "project", ScopeID: tr.projectID, Period: "month"})
	}
	if tr.orgID != "" {
		scopes = append(scopes, BudgetScope{ScopeKind: "organization", ScopeID: tr.orgID, Period: "month"})
	}

	if s.budgets != nil {
		hasCap, err := s.budgets.HasAnyCap(ctx, scopes)
		if err != nil {
			return fmt.Errorf("relay: check budget caps: %w", err)
		}
		if !hasCap {
			// R50 / C3: every scope is Unlimited; never invoke CheckBudget.
			return nil
		}
		res, err := s.budgets.CheckBudget(ctx, scopes)
		if err != nil {
			return fmt.Errorf("relay: check budget: %w", err)
		}
		if !res.Allowed {
			kind, id := "thread", tr.id
			if res.ExceededScope != nil {
				kind = res.ExceededScope.ScopeKind
				id = res.ExceededScope.ScopeID
			}
			return errBudgetCap(kind, id, res.CapMicro, res.SpentMicro)
		}
		return nil
	}

	// Built-in SQLite nullable budget check when no external BudgetChecker port is wired.
	hasCap, err := sqlHasAnyBudgetCap(ctx, s.store, scopes)
	if err != nil {
		return err
	}
	if !hasCap {
		return nil
	}
	res, err := sqlCheckBudget(ctx, s.store, scopes)
	if err != nil {
		return err
	}
	if !res.Allowed {
		kind, id := "thread", tr.id
		if res.ExceededScope != nil {
			kind = res.ExceededScope.ScopeKind
			id = res.ExceededScope.ScopeID
		}
		return errBudgetCap(kind, id, res.CapMicro, res.SpentMicro)
	}
	return nil
}

func (s *Service) auditInTx(ctx context.Context, w *store.Writer, actor, action, target string, details map[string]any) error {
	if s.txAudit != nil && w != nil {
		_, err := s.txAudit.AppendTx(ctx, w, audit.Entry{
			Actor:   actor,
			Action:  action,
			Target:  target,
			Details: details,
			At:      s.now().UTC().UnixMilli(),
		})
		return err
	}
	if s.audit != nil && w != nil {
		a, act, tgt := actor, action, target
		det := details
		w.AfterCommit(func() {
			if _, err := s.audit.Record(context.Background(), a, act, tgt, det); err != nil {
				s.log.Warn("relay: post-commit audit record failed", "action", act, "err", err)
			}
		})
	}
	return nil
}

func (s *Service) auditStandalone(ctx context.Context, actor, action, target string, details map[string]any) {
	if s.audit == nil {
		return
	}
	if _, err := s.audit.Record(ctx, actor, action, target, details); err != nil {
		s.log.Warn("relay: audit record failed", "action", action, "err", err)
	}
}

func newID(prefix string) string {
	return prefix + "_" + ulid.Make().String()
}

// nilIfTypedNil strips Go typed-nil pointers wrapped inside an interface value so optional port
// checks (`s.outbox != nil`, `s.blobs != nil`, etc.) never dereference a nil concrete pointer.
func nilIfTypedNil[T any](v T) T {
	var zero T
	rv := reflect.ValueOf(v)
	if !rv.IsValid() {
		return zero
	}
	switch rv.Kind() {
	case reflect.Pointer, reflect.Interface, reflect.Map, reflect.Slice, reflect.Func, reflect.Chan:
		if rv.IsNil() {
			return zero
		}
	}
	return v
}
