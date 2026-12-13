package relay

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strings"

	"google.golang.org/protobuf/proto"

	v1 "github.com/CodeByVoid/guildhall/backend/gen/guildhall/v1"
	"github.com/CodeByVoid/guildhall/backend/internal/api"
	"github.com/CodeByVoid/guildhall/backend/internal/outbox"
	"github.com/CodeByVoid/guildhall/backend/internal/policy"
	"github.com/CodeByVoid/guildhall/backend/internal/store"
)

// AddComment implements ThreadService.AddComment.
// Comments are stored with kind='comment', state='posted', emit `comment.added`, and NEVER start turns.
func (s *Service) AddComment(ctx context.Context, req *v1.AddCommentRequest) (*v1.AddCommentResponse, error) {
	sess, err := s.requireSession(ctx)
	if err != nil {
		return nil, toConnectError(err)
	}
	if req == nil || strings.TrimSpace(req.GetThreadId()) == "" {
		return nil, toConnectError(errInvalidArgument("thread_id is required"))
	}
	text := req.GetText()
	if strings.TrimSpace(text) == "" {
		return nil, toConnectError(errInvalidArgument("text is required"))
	}
	if len(text) > s.cfg.MaxTextBytes {
		return nil, toConnectError(errBodyTooLarge(s.cfg.MaxTextBytes))
	}

	threadID := strings.TrimSpace(req.GetThreadId())
	replyToID := strings.TrimSpace(req.GetReplyToId())
	explicitClientMsgID := strings.TrimSpace(req.GetClientMsgId())
	clientMsgID := explicitClientMsgID
	if clientMsgID == "" {
		if k := strings.TrimSpace(req.GetIdempotencyKey()); k != "" {
			clientMsgID = "cmt:" + k
		} else {
			clientMsgID = newID("cmt")
		}
	}

	actor, err := s.loadActor(ctx, sess.MemberID)
	if err != nil {
		return nil, toConnectError(err)
	}
	tr, err := s.loadThread(ctx, threadID)
	if err != nil {
		return nil, toConnectError(err)
	}
	// Private-thread hard invariant FIRST!
	if _, err := s.authorizeThread(ctx, actor, tr, accessWrite); err != nil {
		return nil, toConnectError(err)
	}
	if isArchivedStatus(tr.status) {
		return nil, toConnectError(errInvalidArgument("archived threads are read-only"))
	}

	if explicitClientMsgID != "" {
		var existing messageRow
		var found bool
		if err := s.store.Read(ctx, func(r *store.Reader) error {
			var qerr error
			existing, found, qerr = queryMessageByClientID(ctx, r, sess.MemberID, explicitClientMsgID)
			return qerr
		}); err != nil {
			return nil, toConnectError(err)
		}
		if found {
			return nil, toConnectError(errClientMsgIDExists(existing.toProto()))
		}
	}

	if replyToID != "" {
		if err := s.verifyReplyTarget(ctx, threadID, replyToID); err != nil {
			return nil, toConnectError(err)
		}
	}

	msgID := newID("msg")
	nowMs := s.now().UTC().UnixMilli()
	topic := "thread:" + threadID
	meta := messageMetaEnvelope{
		ReplyToID: replyToID,
		DeviceID:  sess.DeviceID,
	}
	attEncoded, err := encodeMessageMeta(meta)
	if err != nil {
		return nil, toConnectError(err)
	}

	var msgProto *v1.Message
	err = s.store.Tx(ctx, func(w *store.Writer) error {
		if existing, found, err := queryMessageByClientID(ctx, w, sess.MemberID, clientMsgID); err != nil {
			return err
		} else if found {
			return errClientMsgIDExists(existing.toProto())
		}
		nextSeq, err := nextTopicSeqTx(ctx, w, topic)
		if err != nil {
			return err
		}
		if _, err := w.ExecContext(ctx, `
			INSERT INTO message (id, thread_id, seq, sender_id, client_msg_id, kind, mode, state, text, attachments, turn_id, created_at)
			VALUES (?, ?, ?, ?, ?, 'comment', '', 'posted', ?, ?, NULL, ?)`,
			msgID, threadID, nextSeq, sess.MemberID, clientMsgID, text, attEncoded, nowMs); err != nil {
			return fmt.Errorf("relay: insert comment: %w", err)
		}
		row := messageRow{
			id:          msgID,
			threadID:    threadID,
			seq:         nextSeq,
			senderID:    sess.MemberID,
			clientMsgID: clientMsgID,
			kind:        "comment",
			state:       "posted",
			text:        text,
			meta:        meta,
			createdAt:   nowMs,
		}
		msgProto = row.toProto()

		evSeq, err := appendTypedEvent(ctx, w, topic, "comment.added", &v1.MessagePayload{
			Message: msgProto,
			By:      sess.MemberID,
		}, req.GetIdempotencyKey())
		if err != nil {
			return err
		}
		if _, err := w.ExecContext(ctx,
			`UPDATE thread SET last_seq = ?, updated_at = ? WHERE id = ?`,
			evSeq, nowMs, threadID); err != nil {
			return fmt.Errorf("relay: update thread after comment: %w", err)
		}
		return nil
	})
	if err != nil {
		return nil, toConnectError(err)
	}
	return &v1.AddCommentResponse{Message: msgProto}, nil
}

// React implements ThreadService.React.
// Adds or removes the caller's emoji reaction on a message, emits `reaction.changed`, and NEVER starts turns.
func (s *Service) React(ctx context.Context, req *v1.ReactRequest) (*v1.ReactResponse, error) {
	sess, err := s.requireSession(ctx)
	if err != nil {
		return nil, toConnectError(err)
	}
	if req == nil || strings.TrimSpace(req.GetMessageId()) == "" {
		return nil, toConnectError(errInvalidArgument("message_id is required"))
	}
	emoji := strings.TrimSpace(req.GetEmoji())
	if emoji == "" || len(emoji) > 64 {
		return nil, toConnectError(errInvalidArgument("emoji must be non-empty and at most 64 bytes"))
	}
	msgID := strings.TrimSpace(req.GetMessageId())

	actor, err := s.loadActor(ctx, sess.MemberID)
	if err != nil {
		return nil, toConnectError(err)
	}
	_, tr, err := s.loadMessageAndThread(ctx, msgID)
	if err != nil {
		return nil, toConnectError(err)
	}
	// Private-thread hard invariant FIRST!
	if _, err := s.authorizeThread(ctx, actor, tr, accessWrite); err != nil {
		return nil, toConnectError(err)
	}
	if isArchivedStatus(tr.status) {
		return nil, toConnectError(errInvalidArgument("archived threads are read-only"))
	}

	nowMs := s.now().UTC().UnixMilli()
	topic := "thread:" + tr.id
	var reactionsProto []*v1.Reaction

	err = s.store.Tx(ctx, func(w *store.Writer) error {
		cur, found, err := queryMessageByID(ctx, w, msgID)
		if err != nil {
			return err
		}
		if !found {
			return errNotFound("message")
		}

		cur.meta.Reactions = applyReactionToggle(cur.meta.Reactions, emoji, sess.MemberID, req.GetRemove())
		attEncoded, err := encodeMessageMeta(cur.meta)
		if err != nil {
			return err
		}
		if _, err := w.ExecContext(ctx,
			`UPDATE message SET attachments = ? WHERE id = ?`,
			attEncoded, msgID); err != nil {
			return fmt.Errorf("relay: update reactions on %s: %w", msgID, err)
		}

		reactionsProto = reactionsToProto(cur.meta.Reactions)
		evSeq, err := appendTypedEvent(ctx, w, topic, "reaction.changed", &v1.ReactionChanged{
			MessageId: msgID,
			Reactions: reactionsProto,
		}, req.GetIdempotencyKey())
		if err != nil {
			return err
		}
		if _, err := w.ExecContext(ctx,
			`UPDATE thread SET last_seq = ?, updated_at = ? WHERE id = ?`,
			evSeq, nowMs, tr.id); err != nil {
			return fmt.Errorf("relay: update thread after reaction: %w", err)
		}
		return nil
	})
	if err != nil {
		return nil, toConnectError(err)
	}
	return &v1.ReactResponse{Reactions: reactionsProto}, nil
}

func applyReactionToggle(list []storedReaction, emoji, memberID string, remove bool) []storedReaction {
	byEmoji := make(map[string][]string, len(list)+1)
	for _, r := range list {
		if r.Emoji == "" || len(r.MemberIDs) == 0 {
			continue
		}
		byEmoji[r.Emoji] = slices.Clone(r.MemberIDs)
	}

	members := byEmoji[emoji]
	if remove {
		filtered := make([]string, 0, len(members))
		for _, m := range members {
			if m != memberID {
				filtered = append(filtered, m)
			}
		}
		if len(filtered) == 0 {
			delete(byEmoji, emoji)
		} else {
			slices.Sort(filtered)
			byEmoji[emoji] = filtered
		}
	} else {
		if !slices.Contains(members, memberID) {
			members = append(members, memberID)
		}
		slices.Sort(members)
		byEmoji[emoji] = members
	}

	if len(byEmoji) == 0 {
		return nil
	}
	emojis := make([]string, 0, len(byEmoji))
	for e := range byEmoji {
		emojis = append(emojis, e)
	}
	sort.Strings(emojis)
	out := make([]storedReaction, 0, len(emojis))
	for _, e := range emojis {
		out = append(out, storedReaction{
			Emoji:     e,
			MemberIDs: byEmoji[e],
		})
	}
	return out
}

// PinDecision implements ThreadService.PinDecision (P7).
func (s *Service) PinDecision(ctx context.Context, req *v1.PinDecisionRequest) (*v1.PinDecisionResponse, error) {
	sess, err := s.requireSession(ctx)
	if err != nil {
		return nil, toConnectError(err)
	}
	if req == nil || strings.TrimSpace(req.GetThreadId()) == "" {
		return nil, toConnectError(errInvalidArgument("thread_id is required"))
	}
	what := strings.TrimSpace(req.GetWhat())
	if what == "" {
		return nil, toConnectError(errInvalidArgument("what is required"))
	}
	threadID := strings.TrimSpace(req.GetThreadId())
	msgID := strings.TrimSpace(req.GetMessageId())
	why := strings.TrimSpace(req.GetWhy())

	actor, err := s.loadActor(ctx, sess.MemberID)
	if err != nil {
		return nil, toConnectError(err)
	}
	tr, err := s.loadThread(ctx, threadID)
	if err != nil {
		return nil, toConnectError(err)
	}
	// Private-thread hard invariant FIRST!
	if _, err := s.authorizeThread(ctx, actor, tr, accessWrite); err != nil {
		return nil, toConnectError(err)
	}
	if isArchivedStatus(tr.status) {
		return nil, toConnectError(errInvalidArgument("archived threads are read-only"))
	}
	if msgID != "" {
		if err := s.verifyReplyTarget(ctx, threadID, msgID); err != nil {
			return nil, toConnectError(err)
		}
	}

	decID := newID("dec")
	nowMs := s.now().UTC().UnixMilli()
	topic := "thread:" + threadID
	decProto := &v1.Decision{
		Id:        decID,
		ThreadId:  threadID,
		MessageId: msgID,
		What:      what,
		Why:       why,
		Who:       sess.MemberID,
		At:        nowMs,
	}

	err = s.store.Tx(ctx, func(w *store.Writer) error {
		if _, err := w.ExecContext(ctx, `
			INSERT INTO decision (id, thread_id, message_id, what, why, who, at)
			VALUES (?, ?, ?, ?, ?, ?, ?)`,
			decID, threadID, nullIfEmpty(msgID), what, nullIfEmpty(why), sess.MemberID, nowMs,
		); err != nil {
			return fmt.Errorf("relay: insert decision: %w", err)
		}
		evSeq, err := appendTypedEvent(ctx, w, topic, "decision.pinned", &v1.DecisionPayload{
			Decision: decProto,
		}, req.GetIdempotencyKey())
		if err != nil {
			return err
		}
		if _, err := w.ExecContext(ctx,
			`UPDATE thread SET last_seq = ?, updated_at = ? WHERE id = ?`,
			evSeq, nowMs, threadID); err != nil {
			return fmt.Errorf("relay: update thread after pin decision: %w", err)
		}
		details := map[string]any{
			"thread_id":   threadID,
			"decision_id": decID,
			"message_id":  msgID,
		}
		if tr.visibility == "shared" {
			details["what"] = what
		}
		return s.auditInTx(ctx, w, sess.MemberID, "decision.pinned", threadID, details)
	})
	if err != nil {
		return nil, toConnectError(err)
	}
	if s.audit != nil {
		api.MarkAuditRecorded(ctx)
	}
	return &v1.PinDecisionResponse{Decision: decProto}, nil
}

// StarPrompt implements ThreadService.StarPrompt (P12).
func (s *Service) StarPrompt(ctx context.Context, req *v1.StarPromptRequest) (*v1.StarPromptResponse, error) {
	sess, err := s.requireSession(ctx)
	if err != nil {
		return nil, toConnectError(err)
	}
	if req == nil || strings.TrimSpace(req.GetMessageId()) == "" {
		return nil, toConnectError(errInvalidArgument("message_id is required"))
	}
	msgID := strings.TrimSpace(req.GetMessageId())

	actor, err := s.loadActor(ctx, sess.MemberID)
	if err != nil {
		return nil, toConnectError(err)
	}
	msg, tr, err := s.loadMessageAndThread(ctx, msgID)
	if err != nil {
		return nil, toConnectError(err)
	}
	// Private-thread hard invariant FIRST!
	if _, err := s.authorizeThread(ctx, actor, tr, accessWrite); err != nil {
		return nil, toConnectError(err)
	}
	if strings.ToLower(msg.kind) != "prompt" {
		return nil, toConnectError(errInvalidArgument("only prompt messages can be starred"))
	}

	var promptItemID string
	err = s.store.Tx(ctx, func(w *store.Writer) error {
		if req.GetUnstar() {
			if _, err := w.ExecContext(ctx,
				`DELETE FROM prompt_item WHERE message_id = ? AND starred_by = ?`,
				msgID, sess.MemberID); err != nil {
				return fmt.Errorf("relay: unstar prompt: %w", err)
			}
			return nil
		}

		var existingID string
		qerr := w.QueryRowContext(ctx,
			`SELECT id FROM prompt_item WHERE message_id = ? AND starred_by = ? LIMIT 1`,
			msgID, sess.MemberID).Scan(&existingID)
		if qerr == nil && existingID != "" {
			promptItemID = existingID
			return nil
		}
		if qerr != nil && !errors.Is(qerr, sql.ErrNoRows) {
			return fmt.Errorf("relay: check existing prompt_item: %w", qerr)
		}

		promptItemID = newID("prm")
		// For private threads, never bind project_id on prompt_item so private prompts never leak into a project library.
		projID := tr.projectID
		if tr.visibility == "private" {
			projID = ""
		}
		if _, err := w.ExecContext(ctx, `
			INSERT INTO prompt_item (id, project_id, message_id, starred_by, reuse_count, success_count)
			VALUES (?, ?, ?, ?, 0, 0)`,
			promptItemID, nullIfEmpty(projID), msgID, sess.MemberID); err != nil {
			return fmt.Errorf("relay: insert prompt_item: %w", err)
		}
		return nil
	})
	if err != nil {
		return nil, toConnectError(err)
	}
	return &v1.StarPromptResponse{PromptItemId: promptItemID}, nil
}

// GetCatchUpCard implements ThreadService.GetCatchUpCard.
func (s *Service) GetCatchUpCard(ctx context.Context, req *v1.GetCatchUpCardRequest) (*v1.GetCatchUpCardResponse, error) {
	sess, err := s.requireSession(ctx)
	if err != nil {
		return nil, toConnectError(err)
	}
	if req == nil || strings.TrimSpace(req.GetThreadId()) == "" {
		return nil, toConnectError(errInvalidArgument("thread_id is required"))
	}
	threadID := strings.TrimSpace(req.GetThreadId())

	actor, err := s.loadActor(ctx, sess.MemberID)
	if err != nil {
		return nil, toConnectError(err)
	}
	tr, err := s.loadThread(ctx, threadID)
	if err != nil {
		return nil, toConnectError(err)
	}
	// Private-thread hard invariant FIRST!
	if _, err := s.authorizeThread(ctx, actor, tr, accessRead); err != nil {
		return nil, toConnectError(err)
	}

	var card *v1.CatchUpCard
	err = s.store.Read(ctx, func(r *store.Reader) error {
		var lerr error
		card, lerr = loadCatchUpCard(ctx, r, tr)
		return lerr
	})
	if err != nil {
		return nil, toConnectError(err)
	}
	if card == nil {
		card = &v1.CatchUpCard{
			ThreadId: threadID,
			Version:  0,
		}
	}
	return &v1.GetCatchUpCardResponse{Card: card}, nil
}

// EditCatchUpCard implements ThreadService.EditCatchUpCard with optimistic concurrency
// (`aborted/version_conflict` carrying the current CatchUpCard when `expected_version` is stale).
func (s *Service) EditCatchUpCard(ctx context.Context, req *v1.EditCatchUpCardRequest) (*v1.EditCatchUpCardResponse, error) {
	sess, err := s.requireSession(ctx)
	if err != nil {
		return nil, toConnectError(err)
	}
	if req == nil || strings.TrimSpace(req.GetThreadId()) == "" {
		return nil, toConnectError(errInvalidArgument("thread_id is required"))
	}
	if len(req.GetText()) > s.cfg.MaxTextBytes {
		return nil, toConnectError(errBodyTooLarge(s.cfg.MaxTextBytes))
	}
	threadID := strings.TrimSpace(req.GetThreadId())

	actor, err := s.loadActor(ctx, sess.MemberID)
	if err != nil {
		return nil, toConnectError(err)
	}
	tr, err := s.loadThread(ctx, threadID)
	if err != nil {
		return nil, toConnectError(err)
	}
	// Private-thread hard invariant FIRST!
	if _, err := s.authorizeThread(ctx, actor, tr, accessWrite); err != nil {
		return nil, toConnectError(err)
	}
	if isArchivedStatus(tr.status) {
		return nil, toConnectError(errInvalidArgument("archived threads are read-only"))
	}

	nowMs := s.now().UTC().UnixMilli()
	topic := "thread:" + threadID
	var savedCard *v1.CatchUpCard

	err = s.store.Tx(ctx, func(w *store.Writer) error {
		curTr, found, err := queryThreadByID(ctx, w, threadID)
		if err != nil {
			return err
		}
		if !found {
			return errNotFound("thread")
		}
		curCard, err := loadCatchUpCard(ctx, w, curTr)
		if err != nil {
			return err
		}
		var curVersion int64
		if curCard != nil {
			curVersion = curCard.GetVersion()
		} else {
			curCard = &v1.CatchUpCard{ThreadId: threadID, Version: 0}
		}
		if req.GetExpectedVersion() != curVersion {
			return errVersionConflict(
				fmt.Sprintf("catch-up card version conflict: expected %d, current %d", req.GetExpectedVersion(), curVersion),
				"guildhall.v1.CatchUpCard",
				curCard,
			)
		}

		savedCard = &v1.CatchUpCard{
			ThreadId:      threadID,
			Text:          req.GetText(),
			UpdatedAt:     nowMs,
			UpdatedBy:     sess.MemberID,
			Version:       curVersion + 1,
			CoversUpToSeq: curTr.lastSeq,
		}
		evSeq, err := appendTypedEvent(ctx, w, topic, "catchup.updated", &v1.CatchUpPayload{
			Card: savedCard,
		}, req.GetIdempotencyKey())
		if err != nil {
			return err
		}
		cardRef := fmt.Sprintf("cuc_%d", evSeq)
		if _, err := w.ExecContext(ctx,
			`UPDATE thread SET catch_up_card_id = ?, last_seq = ?, updated_at = ? WHERE id = ?`,
			cardRef, evSeq, nowMs, threadID); err != nil {
			return fmt.Errorf("relay: update thread catch_up_card_id: %w", err)
		}
		return nil
	})
	if err != nil {
		return nil, toConnectError(err)
	}
	return &v1.EditCatchUpCardResponse{Card: savedCard}, nil
}

// Tag implements ThreadService.Tag (tags members or all project members in a shared thread).
// Private threads: non-creators receive permission_denied/private_thread; even the creator cannot
// tag other members into a private thread (Master Plan 8.1: "nobody else can be tagged into it").
func (s *Service) Tag(ctx context.Context, req *v1.TagRequest) (*v1.TagResponse, error) {
	sess, err := s.requireSession(ctx)
	if err != nil {
		return nil, toConnectError(err)
	}
	if req == nil || strings.TrimSpace(req.GetThread()) == "" {
		return nil, toConnectError(errInvalidArgument("thread is required"))
	}
	if !req.GetAll() && len(req.GetMemberIds()) == 0 {
		return nil, toConnectError(errInvalidArgument("member_ids or all=true is required"))
	}
	threadID := strings.TrimSpace(req.GetThread())
	msgID := strings.TrimSpace(req.GetMessageId())

	actor, err := s.loadActor(ctx, sess.MemberID)
	if err != nil {
		return nil, toConnectError(err)
	}
	tr, err := s.loadThread(ctx, threadID)
	if err != nil {
		return nil, toConnectError(err)
	}
	// Private-thread hard invariant FIRST!
	if _, err := s.authorizeThread(ctx, actor, tr, accessWrite); err != nil {
		return nil, toConnectError(err)
	}
	if tr.visibility == "private" {
		// Master Plan 8.1: nobody else can be tagged into a private thread.
		return nil, toConnectError(errInvalidArgument("other members cannot be tagged in a private thread"))
	}
	if isArchivedStatus(tr.status) {
		return nil, toConnectError(errInvalidArgument("archived threads are read-only"))
	}
	if msgID != "" {
		if err := s.verifyReplyTarget(ctx, threadID, msgID); err != nil {
			return nil, toConnectError(err)
		}
	}

	// Resolve eligible active project member recipients (excluding caller).
	recipients, err := s.resolveTagRecipients(ctx, tr.projectID, sess.MemberID, req.GetAll(), req.GetMemberIds())
	if err != nil {
		return nil, toConnectError(err)
	}

	nowMs := s.now().UTC().UnixMilli()
	ref := threadID
	if msgID != "" {
		ref = threadID + ":" + msgID
	}

	if len(recipients) > 0 {
		err = s.store.Tx(ctx, func(w *store.Writer) error {
			for _, rec := range recipients {
				ntfID := newID("ntf")
				stateDB := "unread"
				stateProto := v1.NotificationState_NOTIFICATION_STATE_UNREAD
				var heldUntil *int64
				if rec.focusUntil > nowMs {
					stateDB = "held"
					stateProto = v1.NotificationState_NOTIFICATION_STATE_HELD
					v := rec.focusUntil
					heldUntil = &v
				}
				if _, err := w.ExecContext(ctx, `
					INSERT INTO notification (id, member_id, kind, ref, state, held_until, at)
					VALUES (?, ?, 'tag', ?, ?, ?, ?)`,
					ntfID, rec.memberID, ref, stateDB, heldUntil, nowMs,
				); err != nil {
					return fmt.Errorf("relay: insert tag notification for %s: %w", rec.memberID, err)
				}
				ntfProto := &v1.Notification{
					Id:       ntfID,
					Kind:     "tag",
					Ref:      ref,
					State:    stateProto,
					At:       nowMs,
					TitleKey: "notification.tag",
					Params: map[string]string{
						"thread_id": threadID,
						"by":        sess.MemberID,
					},
					Link: "guildhall://thread/" + threadID,
				}
				if heldUntil != nil {
					ntfProto.HeldUntil = proto.Int64(*heldUntil)
				}
				if _, err := appendTypedEvent(ctx, w, "me:"+rec.memberID, "notification.added", &v1.NotificationPayload{
					Notification: ntfProto,
				}, ""); err != nil {
					return err
				}
			}
			return nil
		})
		if err != nil {
			return nil, toConnectError(err)
		}
	}

	return &v1.TagResponse{Notified: int32(len(recipients))}, nil //nolint:gosec // bounded recipient count
}

type tagRecipient struct {
	memberID   string
	focusUntil int64
}

func (s *Service) resolveTagRecipients(ctx context.Context, projectID, callerID string, all bool, requested []string) ([]tagRecipient, error) {
	var out []tagRecipient
	err := s.store.Read(ctx, func(r *store.Reader) error {
		rows, err := r.QueryContext(ctx, `
			SELECT m.id, COALESCE(m.focus_until, 0)
			FROM project_member pm
			JOIN member m ON m.id = pm.member_id
			WHERE pm.project_id = ? AND m.status = 'active'
			ORDER BY m.id ASC`, projectID)
		if err != nil {
			return fmt.Errorf("relay: query project members for tag: %w", err)
		}
		defer func() { _ = rows.Close() }()

		eligible := make(map[string]int64)
		var ordered []string
		for rows.Next() {
			var mid string
			var focusUntil int64
			if err := rows.Scan(&mid, &focusUntil); err != nil {
				return err
			}
			eligible[mid] = focusUntil
			ordered = append(ordered, mid)
		}
		if err := rows.Err(); err != nil {
			return err
		}

		if all {
			for _, mid := range ordered {
				if mid == callerID {
					continue
				}
				out = append(out, tagRecipient{memberID: mid, focusUntil: eligible[mid]})
			}
			return nil
		}

		seen := make(map[string]bool, len(requested))
		for _, rawID := range requested {
			mid := strings.TrimSpace(rawID)
			if mid == "" || mid == callerID || seen[mid] {
				continue
			}
			seen[mid] = true
			if focusUntil, ok := eligible[mid]; ok {
				out = append(out, tagRecipient{memberID: mid, focusUntil: focusUntil})
			}
		}
		return nil
	})
	return out, err
}

// ResolveSideEffect implements ThreadService.ResolveSideEffect (Master Plan 11.3, C3).
// Enforces private-thread isolation and thread write permissions before forwarding to outbox.
func (s *Service) ResolveSideEffect(ctx context.Context, req *v1.ResolveSideEffectRequest) (*v1.ResolveSideEffectResponse, error) {
	sess, err := s.requireSession(ctx)
	if err != nil {
		return nil, toConnectError(err)
	}
	if req == nil || strings.TrimSpace(req.GetId()) == "" {
		return nil, toConnectError(errInvalidArgument("id is required"))
	}
	action, err := outbox.ActionFromProto(req.GetAction())
	if err != nil {
		return nil, toConnectError(errInvalidArgument("invalid side effect action"))
	}
	seID := strings.TrimSpace(req.GetId())

	actor, err := s.loadActor(ctx, sess.MemberID)
	if err != nil {
		return nil, toConnectError(err)
	}

	// Look up side_effect first to locate its owning thread and enforce private-thread isolation.
	seInfo, err := s.lookupSideEffect(ctx, seID)
	if err != nil {
		return nil, toConnectError(err)
	}
	if seInfo.ThreadID != "" {
		tr, err := s.loadThread(ctx, seInfo.ThreadID)
		if err != nil {
			return nil, toConnectError(err)
		}
		if _, err := s.authorizeThread(ctx, actor, tr, accessWrite); err != nil {
			return nil, toConnectError(err)
		}
	} else if seInfo.InitiatorID != actor.MemberID && !s.hasAdminRole(actor) {
		return nil, toConnectError(errPermissionRole("only the initiator or an admin may resolve this side effect"))
	}

	if s.outbox != nil {
		res, err := s.outbox.ResolveSideEffect(ctx, seID, action, sess.MemberID, "")
		if err != nil {
			return nil, toConnectError(outboxErrToRelayError(err))
		}
		if s.audit != nil {
			api.MarkAuditRecorded(ctx)
		}
		return &v1.ResolveSideEffectResponse{
			SideEffect: sideEffectToProto(res.SideEffect),
		}, nil
	}

	// Built-in SQLite fallback when outbox engine is not wired (e.g. unit tests / standalone relay).
	updated, err := s.resolveSideEffectStandalone(ctx, seID, action, sess.MemberID)
	if err != nil {
		return nil, toConnectError(err)
	}
	if s.audit != nil {
		api.MarkAuditRecorded(ctx)
	}
	return &v1.ResolveSideEffectResponse{
		SideEffect: sideEffectToProto(updated),
	}, nil
}

func (s *Service) lookupSideEffect(ctx context.Context, seID string) (outbox.SideEffect, error) {
	if s.outbox != nil {
		se, err := s.outbox.Get(ctx, seID)
		if err != nil {
			return outbox.SideEffect{}, outboxErrToRelayError(err)
		}
		return se, nil
	}
	var (
		se    outbox.SideEffect
		found bool
	)
	err := s.store.Read(ctx, func(r *store.Reader) error {
		var (
			originKind, originID, threadID, initID, kindS, payloadBlob, stateS, result, resBy, resText sql.NullString
			createdAt, updatedAt                                                                       sql.NullInt64
		)
		err := r.QueryRowContext(ctx, `
			SELECT id, origin_kind, origin_id, thread_id, initiator_id, kind, target, idem_key,
			       payload_blob, state, attempts, result, created_at, updated_at, resolved_by, resolution
			FROM side_effect WHERE id = ?`, seID).Scan(
			&se.ID, &originKind, &originID, &threadID, &initID, &kindS, &se.Target, &se.IdemKey,
			&payloadBlob, &stateS, &se.Attempts, &result, &createdAt, &updatedAt, &resBy, &resText,
		)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		found = true
		se.OriginKind = originKind.String
		se.OriginID = originID.String
		se.ThreadID = threadID.String
		se.InitiatorID = initID.String
		se.Kind = outbox.Kind(kindS.String)
		se.PayloadBlob = payloadBlob.String
		se.State = outbox.State(stateS.String)
		se.Result = result.String
		se.CreatedAt = createdAt.Int64
		se.UpdatedAt = updatedAt.Int64
		se.ResolvedBy = resBy.String
		se.Resolution = resText.String
		return nil
	})
	if err != nil {
		return outbox.SideEffect{}, err
	}
	if !found {
		return outbox.SideEffect{}, errNotFound("side_effect")
	}
	return se, nil
}

func (s *Service) resolveSideEffectStandalone(ctx context.Context, seID string, action outbox.Action, actorID string) (outbox.SideEffect, error) {
	nowMs := s.now().UTC().UnixMilli()
	var out outbox.SideEffect
	err := s.store.Tx(ctx, func(w *store.Writer) error {
		var (
			originKind, originID, threadID, initID, kindS, payloadBlob, stateS, result sql.NullString
			createdAt                                                                  sql.NullInt64
		)
		var se outbox.SideEffect
		err := w.QueryRowContext(ctx, `
			SELECT id, origin_kind, origin_id, thread_id, initiator_id, kind, target, idem_key,
			       payload_blob, state, attempts, result, created_at
			FROM side_effect WHERE id = ?`, seID).Scan(
			&se.ID, &originKind, &originID, &threadID, &initID, &kindS, &se.Target, &se.IdemKey,
			&payloadBlob, &stateS, &se.Attempts, &result, &createdAt,
		)
		if errors.Is(err, sql.ErrNoRows) {
			return errNotFound("side_effect")
		}
		if err != nil {
			return err
		}
		se.OriginKind = originKind.String
		se.OriginID = originID.String
		se.ThreadID = threadID.String
		se.InitiatorID = initID.String
		se.Kind = outbox.Kind(kindS.String)
		se.PayloadBlob = payloadBlob.String
		se.State = outbox.State(stateS.String)
		se.Result = result.String
		se.CreatedAt = createdAt.Int64

		if !se.State.Resolvable() {
			return errInvalidArgument(fmt.Sprintf("side effect %s in state %s cannot be resolved", seID, se.State))
		}

		switch action {
		case outbox.ActionCheckAndMarkDone:
			se.State = outbox.StateConfirmed
			se.ResolvedBy = actorID
			se.Resolution = string(action)
			se.UpdatedAt = nowMs
			if _, err := w.ExecContext(ctx, `
				UPDATE side_effect SET state = 'Confirmed', resolved_by = ?, resolution = ?, updated_at = ? WHERE id = ?`,
				actorID, se.Resolution, nowMs, seID); err != nil {
				return err
			}
			if se.ThreadID != "" {
				if _, err := appendTypedEvent(ctx, w, "thread:"+se.ThreadID, "side_effect.confirmed", &v1.SideEffectPayload{
					SideEffect: sideEffectToProto(se),
				}, ""); err != nil {
					return err
				}
			}
			out = se

		case outbox.ActionDiscard:
			se.State = outbox.StateDiscarded
			se.ResolvedBy = actorID
			se.Resolution = string(action)
			se.UpdatedAt = nowMs
			if _, err := w.ExecContext(ctx, `
				UPDATE side_effect SET state = 'Discarded', resolved_by = ?, resolution = ?, updated_at = ? WHERE id = ?`,
				actorID, se.Resolution, nowMs, seID); err != nil {
				return err
			}
			out = se

		case outbox.ActionRunAgain:
			newSEID := newID("sfx")
			resText := "run_again:" + newSEID
			if _, err := w.ExecContext(ctx, `
				UPDATE side_effect SET state = 'Discarded', resolved_by = ?, resolution = ?, updated_at = ? WHERE id = ?`,
				actorID, resText, nowMs, seID); err != nil {
				return err
			}
			newSE := outbox.SideEffect{
				ID:          newSEID,
				OriginKind:  se.OriginKind,
				OriginID:    se.OriginID,
				ThreadID:    se.ThreadID,
				InitiatorID: se.InitiatorID,
				Kind:        se.Kind,
				Target:      se.Target,
				IdemKey:     se.IdemKey + ":retry:" + newSEID,
				PayloadBlob: se.PayloadBlob,
				State:       outbox.StatePlanned,
				Attempts:    0,
				CreatedAt:   nowMs,
				UpdatedAt:   nowMs,
			}
			if _, err := w.ExecContext(ctx, `
				INSERT INTO side_effect (id, origin_kind, origin_id, thread_id, initiator_id, kind, target, idem_key, payload_blob, state, attempts, result, created_at, updated_at)
				VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, 'Planned', 0, NULL, ?, ?)`,
				newSE.ID, nullIfEmpty(newSE.OriginKind), nullIfEmpty(newSE.OriginID), nullIfEmpty(newSE.ThreadID),
				nullIfEmpty(newSE.InitiatorID), string(newSE.Kind), newSE.Target, newSE.IdemKey,
				nullIfEmpty(newSE.PayloadBlob), nowMs, nowMs); err != nil {
				return err
			}
			if newSE.ThreadID != "" {
				if _, err := appendTypedEvent(ctx, w, "thread:"+newSE.ThreadID, "side_effect.planned", &v1.SideEffectPayload{
					SideEffect: sideEffectToProto(newSE),
				}, ""); err != nil {
					return err
				}
			}
			out = newSE
		}

		return s.auditInTx(ctx, w, actorID, "outbox.resolved", seID, map[string]any{
			"side_effect_id": seID,
			"thread_id":      se.ThreadID,
			"action":         string(action),
		})
	})
	return out, err
}

// SignOffRelease implements ThreadService.SignOffRelease (R6, R15).
// Enforces private-thread isolation FIRST (even for release_manager, admin, super_admin, owner),
// then validates the `release_manager` role and store-publish red-line policy via C7 policy.
func (s *Service) SignOffRelease(ctx context.Context, req *v1.SignOffReleaseRequest) (*v1.SignOffReleaseResponse, error) {
	sess, err := s.requireSession(ctx)
	if err != nil {
		return nil, toConnectError(err)
	}
	if req == nil || strings.TrimSpace(req.GetRequestId()) == "" {
		return nil, toConnectError(errInvalidArgument("request_id is required"))
	}
	if req.GetDecision() != v1.SignOffDecision_SIGN_OFF_DECISION_SIGN_OFF &&
		req.GetDecision() != v1.SignOffDecision_SIGN_OFF_DECISION_DECLINE {
		return nil, toConnectError(errInvalidArgument("decision must be SIGN_OFF or DECLINE"))
	}
	requestID := strings.TrimSpace(req.GetRequestId())

	actor, err := s.loadActor(ctx, sess.MemberID)
	if err != nil {
		return nil, toConnectError(err)
	}

	// Resolve owning thread/project/job to enforce private-thread isolation BEFORE role checks.
	var (
		threadID  string
		projectID string
		jobID     string
		found     bool
	)
	if s.signoff != nil {
		threadID, projectID, jobID, found, err = s.signoff.LookupSignOffThread(ctx, requestID)
		if err != nil {
			return nil, toConnectError(err)
		}
		if !found {
			return nil, toConnectError(errNotFound("sign_off_request"))
		}
	} else {
		row, ok, lerr := s.lookupSignOffSQL(ctx, requestID)
		if lerr != nil {
			return nil, toConnectError(lerr)
		}
		if !ok {
			return nil, toConnectError(errNotFound("sign_off_request"))
		}
		threadID = row.threadID
		projectID = row.projectID
		jobID = row.jobID
	}

	var threadVis, threadCreator string
	if threadID != "" {
		tr, err := s.loadThread(ctx, threadID)
		if err != nil {
			return nil, toConnectError(err)
		}
		threadVis = tr.visibility
		threadCreator = tr.creatorID
		if projectID == "" {
			projectID = tr.projectID
		}
		// Private-thread hard invariant (§0.2 items 7 & 22): even release_manager, admin,
		// super_admin, and owner get permission_denied/private_thread on another member's private thread!
		if tr.visibility == "private" && actor.MemberID != tr.creatorID {
			return nil, toConnectError(errPrivateThread())
		}
	}

	// Policy check: release_manager required (permission_denied/release_manager_required) and
	// optional per-project store_publish_red_line (permission_denied/red_line).
	polDec := s.policy.Evaluate(ctx, policy.Request{
		Actors: []policy.Actor{actor},
		Action: "release.sign_off",
		Target: policy.Target{
			Kind:             "build_job",
			ID:               jobID,
			ProjectID:        projectID,
			ThreadID:         threadID,
			ThreadVisibility: threadVis,
			ThreadCreatorID:  threadCreator,
		},
	})
	if !polDec.Allowed {
		return nil, toConnectError(decisionToError(polDec))
	}

	if s.signoff != nil {
		res, err := s.signoff.ProcessSignOff(ctx, actor, req)
		if err != nil {
			return nil, toConnectError(err)
		}
		if s.audit != nil {
			api.MarkAuditRecorded(ctx)
		}
		return &v1.SignOffReleaseResponse{Request: res}, nil
	}

	res, err := s.processSignOffSQL(ctx, requestID, sess.MemberID, req.GetDecision(), req.GetNote(), req.GetIdempotencyKey())
	if err != nil {
		return nil, toConnectError(err)
	}
	if s.audit != nil {
		api.MarkAuditRecorded(ctx)
	}
	return &v1.SignOffReleaseResponse{Request: res}, nil
}

type signOffLookupRow struct {
	requestID   string
	jobID       string
	threadID    string
	projectID   string
	initiatorID string
	kind        string
	buildNumber int64
	signingJSON string
	state       string
	deadline    int64
}

func (s *Service) lookupSignOffSQL(ctx context.Context, requestID string) (signOffLookupRow, bool, error) {
	var (
		row   signOffLookupRow
		found bool
	)
	err := s.store.Read(ctx, func(r *store.Reader) error {
		var err error
		row, found, err = querySignOffRow(ctx, r, requestID)
		return err
	})
	return row, found, err
}

func querySignOffRow(ctx context.Context, q queryRower, requestID string) (signOffLookupRow, bool, error) {
	var (
		row                                                        signOffLookupRow
		jobID, threadID, projectID, initID, kind, signingJSON, stS sql.NullString
		buildNum, deadline                                         sql.NullInt64
	)
	err := q.QueryRowContext(ctx, `
		SELECT a.id, COALESCE(j.id, a.origin_id), j.thread_id, j.project_id, j.initiator_id,
		       COALESCE(j.kind, a.category, 'release'), COALESCE(j.build_number, 0),
		       COALESCE(j.signing, '{}'), COALESCE(a.state, 'pending'), COALESCE(a.deadline, 0)
		FROM approval_ref a
		LEFT JOIN build_job j ON j.approval_ref_id = a.id OR j.id = a.origin_id
		WHERE a.id = ?
		LIMIT 1`, requestID).Scan(
		&row.requestID, &jobID, &threadID, &projectID, &initID,
		&kind, &buildNum, &signingJSON, &stS, &deadline,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return signOffLookupRow{}, false, nil
	}
	if err != nil {
		return signOffLookupRow{}, false, fmt.Errorf("relay: lookup signoff %s: %w", requestID, err)
	}
	row.jobID = jobID.String
	row.threadID = threadID.String
	row.projectID = projectID.String
	row.initiatorID = initID.String
	row.kind = kind.String
	row.buildNumber = buildNum.Int64
	row.signingJSON = signingJSON.String
	row.state = stS.String
	row.deadline = deadline.Int64
	return row, true, nil
}

func (s *Service) processSignOffSQL(
	ctx context.Context,
	requestID, actorID string,
	decision v1.SignOffDecision,
	note, idemKey string,
) (*v1.SignOffRequest, error) {
	nowMs := s.now().UTC().UnixMilli()
	var result *v1.SignOffRequest

	err := s.store.Tx(ctx, func(w *store.Writer) error {
		row, found, err := querySignOffRow(ctx, w, requestID)
		if err != nil {
			return err
		}
		if !found {
			return errNotFound("sign_off_request")
		}
		if strings.ToLower(row.state) != "pending" {
			return errInvalidArgument(fmt.Sprintf("sign-off request %s is already in state %s", requestID, row.state))
		}
		if row.deadline > 0 && nowMs > row.deadline {
			_, _ = w.ExecContext(ctx, `UPDATE approval_ref SET state = 'expired' WHERE id = ?`, requestID)
			return errInvalidArgument("sign-off request has expired")
		}

		var meta struct {
			AppKey          string `json:"app_key"`
			Version         string `json:"version"`
			RequiredSigners int32  `json:"required_signers"`
		}
		_ = json.Unmarshal([]byte(row.signingJSON), &meta)
		if meta.RequiredSigners <= 0 {
			meta.RequiredSigners = 1
		}

		var finalState v1.SignOffState
		var stateDB string
		if decision == v1.SignOffDecision_SIGN_OFF_DECISION_SIGN_OFF {
			if row.jobID != "" {
				if _, err := w.ExecContext(ctx, `
					INSERT OR IGNORE INTO job_approval (job_id, approver_id, role, at)
					VALUES (?, ?, 'release_manager', ?)`,
					row.jobID, actorID, nowMs); err != nil {
					return fmt.Errorf("relay: insert job_approval: %w", err)
				}
			}
			stateDB = "signed_off"
			finalState = v1.SignOffState_SIGN_OFF_STATE_SIGNED_OFF
			if _, err := w.ExecContext(ctx, `UPDATE approval_ref SET state = ? WHERE id = ?`, stateDB, requestID); err != nil {
				return err
			}
			if row.jobID != "" {
				if _, err := w.ExecContext(ctx, `UPDATE build_job SET state = 'Queued' WHERE id = ? AND state = 'Held'`, row.jobID); err != nil {
					return err
				}
			}
		} else {
			stateDB = "declined"
			finalState = v1.SignOffState_SIGN_OFF_STATE_DECLINED
			if _, err := w.ExecContext(ctx, `UPDATE approval_ref SET state = ? WHERE id = ?`, stateDB, requestID); err != nil {
				return err
			}
			if row.jobID != "" {
				if _, err := w.ExecContext(ctx, `
					UPDATE build_job SET state = 'Cancelled', ended_at = ?, end_reason = 'signoff_declined'
					WHERE id = ? AND state = 'Held'`, nowMs, row.jobID); err != nil {
					return err
				}
			}
		}

		var signers []*v1.MemberRef
		if row.jobID != "" {
			sRows, serr := w.QueryContext(ctx, `
				SELECT ja.approver_id, COALESCE(m.name, '')
				FROM job_approval ja
				LEFT JOIN member m ON m.id = ja.approver_id
				WHERE ja.job_id = ?
				ORDER BY ja.at ASC`, row.jobID)
			if serr != nil {
				return serr
			}
			for sRows.Next() {
				ref := &v1.MemberRef{}
				if err := sRows.Scan(&ref.MemberId, &ref.Name); err != nil {
					_ = sRows.Close()
					return err
				}
				signers = append(signers, ref)
			}
			_ = sRows.Close()
		}

		result = &v1.SignOffRequest{
			RequestId:       requestID,
			JobId:           row.jobID,
			ThreadId:        row.threadID,
			AppKey:          meta.AppKey,
			Version:         meta.Version,
			BuildNumber:     row.buildNumber,
			Kind:            row.kind,
			RequiredSigners: meta.RequiredSigners,
			Signers:         signers,
			State:           finalState,
			ExpiresAt:       row.deadline,
		}

		if row.threadID != "" {
			evSeq, err := appendTypedEvent(ctx, w, "thread:"+row.threadID, "release.signoff.updated", &v1.SignOffPayload{
				Request: result,
			}, idemKey)
			if err != nil {
				return err
			}
			if _, err := w.ExecContext(ctx,
				`UPDATE thread SET last_seq = ?, updated_at = ? WHERE id = ?`,
				evSeq, nowMs, row.threadID); err != nil {
				return err
			}
		}
		if row.initiatorID != "" {
			if _, err := appendTypedEvent(ctx, w, "me:"+row.initiatorID, "release.signoff.updated", &v1.SignOffPayload{
				Request: result,
			}, ""); err != nil {
				return err
			}
		}

		return s.auditInTx(ctx, w, actorID, "release.signoff", requestID, map[string]any{
			"request_id": requestID,
			"job_id":     row.jobID,
			"thread_id":  row.threadID,
			"decision":   decision.String(),
			"state":      stateDB,
			"note":       note,
		})
	})
	return result, err
}
