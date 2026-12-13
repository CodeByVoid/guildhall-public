package relay

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"google.golang.org/protobuf/proto"

	v1 "github.com/CodeByVoid/guildhall/backend/gen/guildhall/v1"
	"github.com/CodeByVoid/guildhall/backend/internal/api"
	"github.com/CodeByVoid/guildhall/backend/internal/blob"
	"github.com/CodeByVoid/guildhall/backend/internal/outbox"
	"github.com/CodeByVoid/guildhall/backend/internal/policy"
	"github.com/CodeByVoid/guildhall/backend/internal/store"
)

// SendMessage implements ThreadService.SendMessage (Master Plan C3 R1–R7, Dev Plan §3.4 relay).
//
// Invariants enforced:
//   - Private threads are strictly creator-only for every role (permission_denied/private_thread).
//   - Idempotent on (sender_id, client_msg_id) returning already_exists/client_msg_id with original Message.
//   - Nullable budgets (R50): CheckBudget is skipped completely when every cap in the scope chain is null.
//   - Red-line messages are stored queued with red_line metadata, plan a Feishu approval intent via outbox,
//     emit approval.requested + turn.waiting{approval}, and never auto-start a turn.
//   - Sender identity is stored only in SQLite/stream metadata and NEVER injected into agent prompt text (§0.2 item 5).
func (s *Service) SendMessage(ctx context.Context, req *v1.SendMessageRequest) (*v1.SendMessageResponse, error) {
	return s.sendMessageInternal(ctx, req, false)
}

// SteerTurn delivers a steering message strictly to an already-running turn, returning
// failed_precondition/thread_busy_for_steer whenever no steerable turn is active (including when idle).
func (s *Service) SteerTurn(ctx context.Context, req *v1.SendMessageRequest) (*v1.SendMessageResponse, error) {
	if req == nil {
		return nil, toConnectError(errInvalidArgument("request is required"))
	}
	cp := proto.Clone(req).(*v1.SendMessageRequest)
	cp.Mode = v1.MessageMode_MESSAGE_MODE_STEER
	return s.sendMessageInternal(ctx, cp, true)
}

func (s *Service) sendMessageInternal(ctx context.Context, req *v1.SendMessageRequest, strictSteer bool) (*v1.SendMessageResponse, error) {
	start := s.now()
	modeLabel := "queue"
	if req != nil && req.GetMode() == v1.MessageMode_MESSAGE_MODE_STEER {
		modeLabel = "steer"
	}
	defer func() {
		s.metrics.ObserveAccept(s.now().Sub(start))
	}()

	// R1: authenticate & decode/size validation.
	sess, err := s.requireSession(ctx)
	if err != nil {
		s.metrics.IncMessage(modeLabel, "unauthenticated")
		return nil, toConnectError(err)
	}
	if req == nil {
		s.metrics.IncMessage(modeLabel, "invalid")
		return nil, toConnectError(errInvalidArgument("request is required"))
	}

	threadID := strings.TrimSpace(req.GetThread())
	clientMsgID := strings.TrimSpace(req.GetClientMsgId())
	text := req.GetText()
	atts := req.GetAttachments()
	replyToID := strings.TrimSpace(req.GetReplyToId())

	if threadID == "" {
		s.metrics.IncMessage(modeLabel, "invalid")
		return nil, toConnectError(errInvalidArgument("thread is required"))
	}
	if clientMsgID == "" {
		s.metrics.IncMessage(modeLabel, "invalid")
		return nil, toConnectError(errInvalidArgument("client_msg_id is required"))
	}
	if strings.TrimSpace(text) == "" && len(atts) == 0 {
		s.metrics.IncMessage(modeLabel, "invalid")
		return nil, toConnectError(errInvalidArgument("text or attachments are required"))
	}
	if len(text) > s.cfg.MaxTextBytes {
		s.metrics.IncMessage(modeLabel, "body_too_large")
		return nil, toConnectError(errBodyTooLarge(s.cfg.MaxTextBytes))
	}
	if len(atts) > s.cfg.MaxAttachments {
		s.metrics.IncMessage(modeLabel, "invalid")
		return nil, toConnectError(errInvalidArgument(
			fmt.Sprintf("too many attachments (max %d)", s.cfg.MaxAttachments),
			&v1.FieldError{Field: "attachments", Reason: "too_many", Message: "attachment limit exceeded"},
		))
	}

	mode := req.GetMode()
	if mode == v1.MessageMode_MESSAGE_MODE_UNSPECIFIED {
		mode = v1.MessageMode_MESSAGE_MODE_QUEUE
	}
	if mode != v1.MessageMode_MESSAGE_MODE_QUEUE && mode != v1.MessageMode_MESSAGE_MODE_STEER {
		s.metrics.IncMessage(modeLabel, "invalid")
		return nil, toConnectError(errInvalidArgument("invalid message mode"))
	}

	storedAtts, err := s.validateAttachments(ctx, atts)
	if err != nil {
		s.metrics.IncMessage(modeLabel, "invalid")
		return nil, toConnectError(err)
	}

	// R2/R3: load actor & thread, enforce private-thread creator-only invariant FIRST!
	actor, err := s.loadActor(ctx, sess.MemberID)
	if err != nil {
		s.metrics.IncMessage(modeLabel, "denied")
		return nil, toConnectError(err)
	}
	tr, err := s.loadThread(ctx, threadID)
	if err != nil {
		s.metrics.IncMessage(modeLabel, "not_found")
		return nil, toConnectError(err)
	}
	if _, err := s.authorizeThread(ctx, actor, tr, accessWrite); err != nil {
		s.metrics.IncMessage(modeLabel, "denied")
		return nil, toConnectError(err)
	}
	if isArchivedStatus(tr.status) {
		s.metrics.IncMessage(modeLabel, "archived")
		return nil, toConnectError(errInvalidArgument("archived threads are read-only"))
	}

	// Fast-path idempotency lookup on (sender_id, client_msg_id).
	var existingMsg messageRow
	var foundExisting bool
	if err := s.store.Read(ctx, func(r *store.Reader) error {
		var qerr error
		existingMsg, foundExisting, qerr = queryMessageByClientID(ctx, r, sess.MemberID, clientMsgID)
		return qerr
	}); err != nil {
		s.metrics.IncMessage(modeLabel, "error")
		return nil, toConnectError(err)
	}
	if foundExisting {
		s.metrics.IncMessage(modeLabel, "duplicate")
		return nil, toConnectError(errClientMsgIDExists(existingMsg.toProto()))
	}

	if replyToID != "" {
		if err := s.verifyReplyTarget(ctx, threadID, replyToID); err != nil {
			s.metrics.IncMessage(modeLabel, "invalid")
			return nil, toConnectError(err)
		}
	}

	// R3: Nullable budget check [V6] (R50): skipped completely when all caps are null.
	if err := s.checkBudgets(ctx, tr, sess.MemberID); err != nil {
		s.metrics.IncMessage(modeLabel, "budget_cap")
		return nil, toConnectError(err)
	}

	// R3: Policy + kill switch + bilingual red-line classifier.
	killOn := s.killSw != nil && s.killSw(ctx, tr.projectID)
	action := "thread.ask_shared"
	if tr.visibility == "private" {
		action = "thread.private"
	}
	polDec := s.policy.Evaluate(ctx, policy.Request{
		Actors: []policy.Actor{actor},
		Action: action,
		Target: policy.Target{
			Kind:             "thread",
			ID:               tr.id,
			ThreadID:         tr.id,
			ProjectID:        tr.projectID,
			ThreadVisibility: tr.visibility,
			ThreadCreatorID:  tr.creatorID,
		},
		MessageText:  text,
		KillSwitchOn: killOn,
	})
	if polDec.Effect == policy.EffectDeny {
		s.metrics.IncMessage(modeLabel, "policy_denied")
		return nil, toConnectError(decisionToError(polDec))
	}

	// Look up member language for R2 metadata (never placed in agent prompt text).
	lang := s.lookupMemberLanguage(ctx, sess.MemberID)
	meta := messageMetaEnvelope{
		Attachments: storedAtts,
		ReplyToID:   replyToID,
		DeviceID:    sess.DeviceID,
		Language:    lang,
	}

	// R3 red-line branch: store queued with red_line flag, plan Feishu approval intent, do NOT start turn.
	if polDec.Effect == policy.EffectRequireApproval {
		resp, err := s.persistRedLineMessage(ctx, tr, sess.MemberID, clientMsgID, mode, text, meta, polDec)
		if err != nil {
			s.metrics.IncMessage(modeLabel, "error")
			return nil, toConnectError(err)
		}
		if s.audit != nil {
			api.MarkAuditRecorded(ctx)
		}
		s.metrics.IncRedLineFlag(string(polDec.RedLineCategory))
		s.metrics.IncMessage(modeLabel, "red_line")
		return resp, nil
	}

	// R5 STEER routing.
	if mode == v1.MessageMode_MESSAGE_MODE_STEER {
		if isInterruptedStatus(tr.status) {
			s.metrics.IncSteer("interrupted")
			s.metrics.IncMessage("steer", "busy_for_steer")
			return nil, toConnectError(errThreadBusyForSteer("thread is interrupted and cannot be steered"))
		}
		activeTurn, hasActive, err := s.activeTurnForThread(ctx, threadID)
		if err != nil {
			s.metrics.IncMessage("steer", "error")
			return nil, toConnectError(err)
		}
		if hasActive {
			resp, err := s.deliverSteerMessage(ctx, tr, activeTurn, sess.MemberID, clientMsgID, text, atts, meta)
			if err != nil {
				s.metrics.IncMessage("steer", "busy_for_steer")
				return nil, toConnectError(err)
			}
			if s.audit != nil {
				api.MarkAuditRecorded(ctx)
			}
			s.metrics.IncSteer("ok")
			s.metrics.IncMessage("steer", "ok")
			return resp, nil
		}
		if strictSteer || normalizeState(tr.status) == "waiting" {
			s.metrics.IncSteer("no_running_turn")
			s.metrics.IncMessage("steer", "busy_for_steer")
			return nil, toConnectError(errThreadBusyForSteer("no steerable running turn in thread"))
		}
		// Master Plan C3 R5: when no turn is running (idle), STEER is treated as QUEUE to start the turn.
		modeLabel = "queue"
	}

	// R4 Sequence + R5 Queue + R6 Ack + R7 Mirror.
	resp, err := s.persistQueuedAndOffer(ctx, tr, sess.MemberID, clientMsgID, text, meta)
	if err != nil {
		if re, ok := errors.AsType[*Error](err); ok && re.Reason == api.ReasonClientMsgID {
			s.metrics.IncMessage(modeLabel, "duplicate")
		} else if re, ok := errors.AsType[*Error](err); ok && re.Reason == api.ReasonQueueFull {
			s.metrics.IncMessage(modeLabel, "queue_full")
		} else {
			s.metrics.IncMessage(modeLabel, "error")
		}
		return nil, toConnectError(err)
	}
	if s.audit != nil {
		api.MarkAuditRecorded(ctx)
	}
	s.metrics.IncMessage(modeLabel, "ok")
	return resp, nil
}

func (s *Service) persistRedLineMessage(
	ctx context.Context,
	tr threadRow,
	senderID, clientMsgID string,
	mode v1.MessageMode,
	text string,
	meta messageMetaEnvelope,
	polDec policy.Decision,
) (*v1.SendMessageResponse, error) {
	msgID := newID("msg")
	aprID := newID("apr")
	nowMs := s.now().UTC().UnixMilli()
	deadlineMs := nowMs + int64(DefaultApprovalDeadlineHours)*int64(time.Hour/time.Millisecond)
	topic := "thread:" + tr.id

	meta.RedLine = true
	meta.RedLineCategory = string(polDec.RedLineCategory)
	meta.ApprovalID = aprID
	attEncoded, err := encodeMessageMeta(meta)
	if err != nil {
		return nil, err
	}

	modeDB := "queue"
	if mode == v1.MessageMode_MESSAGE_MODE_STEER {
		modeDB = "steer"
	}

	var (
		msgProto *v1.Message
		queuePos int32
	)
	err = s.store.Tx(ctx, func(w *store.Writer) error {
		if existing, found, err := queryMessageByClientID(ctx, w, senderID, clientMsgID); err != nil {
			return err
		} else if found {
			return errClientMsgIDExists(existing.toProto())
		}
		qCount, err := countQueuedMessages(ctx, w, tr.id)
		if err != nil {
			return err
		}
		if qCount >= s.cfg.QueueMaxPerThread {
			return errQueueFull(s.cfg.QueueMaxPerThread)
		}
		nextSeq, err := nextTopicSeqTx(ctx, w, topic)
		if err != nil {
			return err
		}
		if err := s.addAttachmentBlobRefsTx(ctx, w, meta.Attachments); err != nil {
			return err
		}
		if _, err := w.ExecContext(ctx, `
			INSERT INTO message (id, thread_id, seq, sender_id, client_msg_id, kind, mode, state, text, attachments, turn_id, created_at)
			VALUES (?, ?, ?, ?, ?, 'prompt', ?, 'queued', ?, ?, NULL, ?)`,
			msgID, tr.id, nextSeq, senderID, clientMsgID, modeDB, text, attEncoded, nowMs); err != nil {
			return fmt.Errorf("relay: insert red-line message: %w", err)
		}
		row := messageRow{
			id:          msgID,
			threadID:    tr.id,
			seq:         nextSeq,
			senderID:    senderID,
			clientMsgID: clientMsgID,
			kind:        "prompt",
			mode:        modeDB,
			state:       "queued",
			text:        text,
			meta:        meta,
			createdAt:   nowMs,
		}
		msgProto = row.toProto()

		if _, err := appendTypedEvent(ctx, w, topic, "message.added", &v1.MessagePayload{
			Message: msgProto,
			By:      senderID,
		}, clientMsgID); err != nil {
			return err
		}

		// Record approval_ref mirror row and plan Feishu approval intent via outbox (Master Plan C3 R3).
		if _, err := w.ExecContext(ctx, `
			INSERT INTO approval_ref (id, feishu_instance, category, origin_id, state, deadline)
			VALUES (?, '', ?, ?, 'pending', ?)`,
			aprID, string(polDec.RedLineCategory), msgID, deadlineMs); err != nil {
			return fmt.Errorf("relay: insert approval_ref: %w", err)
		}
		if s.outbox != nil {
			aprPayload, _ := json.Marshal(map[string]any{
				"approval_id": aprID,
				"category":    string(polDec.RedLineCategory),
				"thread_id":   tr.id,
				"message_id":  msgID,
				"deadline":    deadlineMs,
			})
			if _, perr := s.outbox.Plan(ctx, w, outbox.PlanRequest{
				OriginKind:  "message",
				OriginID:    msgID,
				ThreadID:    tr.id,
				InitiatorID: senderID,
				Kind:        outbox.KindFeishuApprovalRequest,
				Target:      "feishu:approval:" + aprID,
				IdemKey:     "redline:" + msgID,
				Payload:     aprPayload,
			}); perr != nil && !errors.Is(perr, outbox.ErrDuplicateIdemKey) {
				return fmt.Errorf("relay: plan feishu approval intent: %w", perr)
			}
		}

		summary := polDec.Message
		if tr.visibility == "private" {
			summary = fmt.Sprintf("Red-line approval required (%s)", polDec.RedLineCategory)
		}
		if _, err := appendTypedEvent(ctx, w, topic, "approval.requested", &v1.ApprovalPayload{
			ApprovalId: aprID,
			Category:   string(polDec.RedLineCategory),
			State:      "pending",
			Deadline:   proto.Int64(deadlineMs),
			Summary:    summary,
		}, ""); err != nil {
			return err
		}
		evSeq, err := appendTypedEvent(ctx, w, topic, "turn.waiting", &v1.TurnWaiting{
			Reason: "approval",
		}, "")
		if err != nil {
			return err
		}

		if _, err := w.ExecContext(ctx,
			`UPDATE thread SET status = 'waiting', last_seq = ?, updated_at = ? WHERE id = ?`,
			evSeq, nowMs, tr.id); err != nil {
			return fmt.Errorf("relay: update thread waiting for approval: %w", err)
		}

		queued, err := queryQueuedMessages(ctx, w, tr.id)
		if err != nil {
			return err
		}
		queuePos = int32(len(queued)) //nolint:gosec // bounded queue count
		entries := entriesFromMessages(queued)
		tid := tr.id
		w.AfterCommit(func() {
			s.setQueueEntries(tid, entries)
		})

		return s.auditInTx(ctx, w, senderID, "message.sent", tr.id, map[string]any{
			"thread_id":         tr.id,
			"message_id":        msgID,
			"seq":               nextSeq,
			"mode":              modeDB,
			"length":            len(text),
			"attachments":       len(meta.Attachments),
			"red_line":          true,
			"red_line_category": string(polDec.RedLineCategory),
			"approval_id":       aprID,
		})
	})
	if err != nil {
		return nil, err
	}
	return &v1.SendMessageResponse{
		Message:       msgProto,
		QueuePosition: queuePos,
	}, nil
}

func (s *Service) deliverSteerMessage(
	ctx context.Context,
	tr threadRow,
	active ActiveTurnInfo,
	senderID, clientMsgID, text string,
	atts []*v1.Attachment,
	meta messageMetaEnvelope,
) (*v1.SendMessageResponse, error) {
	st := normalizeState(active.State)
	if (st != "running" && st != "steering") || s.turns == nil {
		s.metrics.IncSteer("busy")
		return nil, errThreadBusyForSteer("running turn cannot be steered right now")
	}

	msgID := newID("msg")
	// Deliver steer to TurnScheduler BEFORE committing; if backend cannot steer, return
	// failed_precondition/thread_busy_for_steer cleanly so client can offer "Queue instead".
	if err := s.turns.Steer(ctx, tr.id, SteerMessage{
		MessageID:   msgID,
		SenderID:    senderID,
		Text:        text,
		Attachments: atts,
	}); err != nil {
		if errors.Is(err, ErrSteerUnsupported) {
			s.metrics.IncSteer("unsupported")
			return nil, errThreadBusyForSteer("this agent cannot take steering right now")
		}
		var re *Error
		if errors.As(err, &re) && re.Reason == api.ReasonThreadBusyForSteer {
			s.metrics.IncSteer("unsupported")
			return nil, re
		}
		var we api.WireError
		if errors.As(err, &we) && we.WireReason() == api.ReasonThreadBusyForSteer {
			s.metrics.IncSteer("unsupported")
			return nil, errThreadBusyForSteer(we.WireMessage())
		}
		s.metrics.IncSteer("error")
		return nil, err
	}

	nowMs := s.now().UTC().UnixMilli()
	topic := "thread:" + tr.id
	attEncoded, err := encodeMessageMeta(meta)
	if err != nil {
		return nil, err
	}

	var msgProto *v1.Message
	err = s.store.Tx(ctx, func(w *store.Writer) error {
		if existing, found, err := queryMessageByClientID(ctx, w, senderID, clientMsgID); err != nil {
			return err
		} else if found {
			return errClientMsgIDExists(existing.toProto())
		}
		nextSeq, err := nextTopicSeqTx(ctx, w, topic)
		if err != nil {
			return err
		}
		if err := s.addAttachmentBlobRefsTx(ctx, w, meta.Attachments); err != nil {
			return err
		}
		if _, err := w.ExecContext(ctx, `
			INSERT INTO message (id, thread_id, seq, sender_id, client_msg_id, kind, mode, state, text, attachments, turn_id, created_at)
			VALUES (?, ?, ?, ?, ?, 'prompt', 'steer', 'in_turn', ?, ?, ?, ?)`,
			msgID, tr.id, nextSeq, senderID, clientMsgID, text, attEncoded, active.TurnID, nowMs); err != nil {
			return fmt.Errorf("relay: insert steer message: %w", err)
		}

		// Record co-sender on the turn row when a different member steers (Master Plan C3 & 9.1).
		if active.TurnID != "" && active.InitiatorID != "" && senderID != active.InitiatorID {
			var rawCosenders sql.NullString
			if err := w.QueryRowContext(ctx, `SELECT cosender_ids FROM turn WHERE id = ?`, active.TurnID).Scan(&rawCosenders); err == nil {
				var cosenders []string
				if rawCosenders.Valid && strings.TrimSpace(rawCosenders.String) != "" {
					_ = json.Unmarshal([]byte(rawCosenders.String), &cosenders)
				}
				if !slices.Contains(cosenders, senderID) {
					cosenders = append(cosenders, senderID)
					if encoded, merr := json.Marshal(cosenders); merr == nil {
						_, _ = w.ExecContext(ctx, `UPDATE turn SET cosender_ids = ? WHERE id = ?`, string(encoded), active.TurnID)
					}
				}
			}
		}

		row := messageRow{
			id:          msgID,
			threadID:    tr.id,
			seq:         nextSeq,
			senderID:    senderID,
			clientMsgID: clientMsgID,
			kind:        "prompt",
			mode:        "steer",
			state:       "in_turn",
			text:        text,
			meta:        meta,
			turnID:      active.TurnID,
			createdAt:   nowMs,
		}
		msgProto = row.toProto()

		evSeq, err := appendTypedEvent(ctx, w, topic, "message.added", &v1.MessagePayload{
			Message: msgProto,
			By:      senderID,
		}, clientMsgID)
		if err != nil {
			return err
		}
		if _, err := w.ExecContext(ctx,
			`UPDATE thread SET last_seq = ?, updated_at = ? WHERE id = ?`,
			evSeq, nowMs, tr.id); err != nil {
			return fmt.Errorf("relay: update thread seq after steer: %w", err)
		}
		return s.auditInTx(ctx, w, senderID, "message.sent", tr.id, map[string]any{
			"thread_id":   tr.id,
			"message_id":  msgID,
			"seq":         nextSeq,
			"mode":        "steer",
			"turn_id":     active.TurnID,
			"length":      len(text),
			"attachments": len(meta.Attachments),
		})
	})
	if err != nil {
		return nil, err
	}
	if s.feishu != nil {
		s.feishu.NotifyThreadUpdated(ctx, tr.id, tr.projectID, msgProto.GetSeq())
	}
	return &v1.SendMessageResponse{
		Message:       msgProto,
		QueuePosition: 0,
	}, nil
}

func (s *Service) persistQueuedAndOffer(
	ctx context.Context,
	tr threadRow,
	senderID, clientMsgID, text string,
	meta messageMetaEnvelope,
) (*v1.SendMessageResponse, error) {
	msgID := newID("msg")
	nowMs := s.now().UTC().UnixMilli()
	topic := "thread:" + tr.id
	attEncoded, err := encodeMessageMeta(meta)
	if err != nil {
		return nil, err
	}

	var (
		msgProto     *v1.Message
		queuePos     int32
		queuedCount  int
		conflictHint string
		threadStatus string
	)
	err = s.store.Tx(ctx, func(w *store.Writer) error {
		// Re-check thread status inside Tx (e.g., if interrupted/archived concurrently).
		curTr, found, err := queryThreadByID(ctx, w, tr.id)
		if err != nil {
			return err
		}
		if !found {
			return errNotFound("thread")
		}
		if isArchivedStatus(curTr.status) {
			return errInvalidArgument("archived threads are read-only")
		}
		threadStatus = curTr.status

		// Race-safe idempotency check inside single writer Tx.
		if existing, found, err := queryMessageByClientID(ctx, w, senderID, clientMsgID); err != nil {
			return err
		} else if found {
			return errClientMsgIDExists(existing.toProto())
		}

		qCount, err := countQueuedMessages(ctx, w, tr.id)
		if err != nil {
			return err
		}
		if qCount >= s.cfg.QueueMaxPerThread {
			return errQueueFull(s.cfg.QueueMaxPerThread)
		}

		nextSeq, err := nextTopicSeqTx(ctx, w, topic)
		if err != nil {
			return err
		}
		if err := s.addAttachmentBlobRefsTx(ctx, w, meta.Attachments); err != nil {
			return err
		}

		if _, err := w.ExecContext(ctx, `
			INSERT INTO message (id, thread_id, seq, sender_id, client_msg_id, kind, mode, state, text, attachments, turn_id, created_at)
			VALUES (?, ?, ?, ?, ?, 'prompt', 'queue', 'queued', ?, ?, NULL, ?)`,
			msgID, tr.id, nextSeq, senderID, clientMsgID, text, attEncoded, nowMs); err != nil {
			return fmt.Errorf("relay: insert queued message: %w", err)
		}

		row := messageRow{
			id:          msgID,
			threadID:    tr.id,
			seq:         nextSeq,
			senderID:    senderID,
			clientMsgID: clientMsgID,
			kind:        "prompt",
			mode:        "queue",
			state:       "queued",
			text:        text,
			meta:        meta,
			createdAt:   nowMs,
		}
		msgProto = row.toProto()

		evSeq, err := appendTypedEvent(ctx, w, topic, "message.added", &v1.MessagePayload{
			Message: msgProto,
			By:      senderID,
		}, clientMsgID)
		if err != nil {
			return err
		}

		// Re-open done/stopped threads to idle when a new prompt is sent.
		nextThreadStatus := curTr.status
		if ns := normalizeState(curTr.status); ns == "done" || ns == "stopped" {
			nextThreadStatus = "idle"
		}
		if _, err := w.ExecContext(ctx,
			`UPDATE thread SET status = ?, last_seq = ?, updated_at = ? WHERE id = ?`,
			nextThreadStatus, evSeq, nowMs, tr.id); err != nil {
			return fmt.Errorf("relay: update thread after SendMessage: %w", err)
		}

		queued, err := queryQueuedMessages(ctx, w, tr.id)
		if err != nil {
			return err
		}
		queuedCount = len(queued)
		queuePos = int32(queuedCount) //nolint:gosec // bounded queue count
		entries := entriesFromMessages(queued)
		if !s.cfg.DisableConflict {
			conflictHint, _, _ = conflictHintForEntries(entries)
		}
		tid := tr.id
		w.AfterCommit(func() {
			s.setQueueEntries(tid, entries)
		})

		// C3 Observability: metadata only, NEVER message text!
		return s.auditInTx(ctx, w, senderID, "message.sent", tr.id, map[string]any{
			"thread_id":   tr.id,
			"message_id":  msgID,
			"seq":         nextSeq,
			"mode":        "queue",
			"length":      len(text),
			"attachments": len(meta.Attachments),
		})
	})
	if err != nil {
		return nil, err
	}

	// R5: offer to TurnScheduler strictly AFTER commit so a turn never starts on uncommitted state.
	// Interrupted threads hold their queue until Continue or Restart (Master Plan 11.4 step 6, C3).
	if s.turns != nil && !isInterruptedStatus(threadStatus) {
		offerRes, oerr := s.turns.Offer(ctx, OfferRequest{
			ThreadID:         tr.id,
			TriggerMessageID: msgProto.GetId(),
			TriggerSeq:       msgProto.GetSeq(),
			QueuedCount:      queuedCount,
			ConflictHint:     conflictHint,
		})
		if oerr != nil {
			s.log.Warn("relay: turns.Offer returned error (message remains safely queued)",
				"thread_id", tr.id, "message_id", msgProto.GetId(), "err", oerr)
		} else if offerRes.Started {
			queuePos = 0
		}
	}

	// R7: Feishu topic card mirror notification (best-effort, throttled by internal/feishu).
	if s.feishu != nil {
		s.feishu.NotifyThreadUpdated(ctx, tr.id, tr.projectID, msgProto.GetSeq())
	}

	return &v1.SendMessageResponse{
		Message:       msgProto,
		QueuePosition: queuePos,
	}, nil
}

// EditQueuedMessage implements ThreadService.EditQueuedMessage.
// Only the original message sender may edit, and ONLY while the message is still in state Queued.
func (s *Service) EditQueuedMessage(ctx context.Context, req *v1.EditQueuedMessageRequest) (*v1.EditQueuedMessageResponse, error) {
	sess, err := s.requireSession(ctx)
	if err != nil {
		return nil, toConnectError(err)
	}
	if req == nil || strings.TrimSpace(req.GetMessageId()) == "" {
		return nil, toConnectError(errInvalidArgument("message_id is required"))
	}
	msgID := strings.TrimSpace(req.GetMessageId())
	newText := req.GetText()
	newAtts := req.GetAttachments()
	if strings.TrimSpace(newText) == "" && len(newAtts) == 0 {
		return nil, toConnectError(errInvalidArgument("text or attachments are required"))
	}
	if len(newText) > s.cfg.MaxTextBytes {
		return nil, toConnectError(errBodyTooLarge(s.cfg.MaxTextBytes))
	}
	if len(newAtts) > s.cfg.MaxAttachments {
		return nil, toConnectError(errInvalidArgument(
			fmt.Sprintf("too many attachments (max %d)", s.cfg.MaxAttachments),
		))
	}
	storedAtts, err := s.validateAttachments(ctx, newAtts)
	if err != nil {
		return nil, toConnectError(err)
	}

	actor, err := s.loadActor(ctx, sess.MemberID)
	if err != nil {
		return nil, toConnectError(err)
	}
	msg, tr, err := s.loadMessageAndThread(ctx, msgID)
	if err != nil {
		return nil, toConnectError(err)
	}
	// Private-thread creator-only check FIRST!
	if _, err := s.authorizeThread(ctx, actor, tr, accessWrite); err != nil {
		return nil, toConnectError(err)
	}
	if isArchivedStatus(tr.status) {
		return nil, toConnectError(errInvalidArgument("archived threads are read-only"))
	}
	if msg.senderID != sess.MemberID {
		return nil, toConnectError(errPermissionRole("only the message sender may edit a queued message"))
	}
	if strings.ToLower(msg.kind) != "prompt" {
		return nil, toConnectError(errInvalidArgument("only prompt messages can be edited while queued"))
	}

	// Re-run red-line classification on edited text so edits cannot bypass red-line rules.
	rlRes := s.policy.ClassifyRedLine(newText, policy.WithProject(tr.projectID))

	nowMs := s.now().UTC().UnixMilli()
	topic := "thread:" + tr.id
	var updatedProto *v1.Message

	err = s.store.Tx(ctx, func(w *store.Writer) error {
		cur, found, err := queryMessageByID(ctx, w, msgID)
		if err != nil {
			return err
		}
		if !found {
			return errNotFound("message")
		}
		if !isQueuedState(cur.state) {
			return errVersionConflict(
				fmt.Sprintf("message is no longer queued (state: %s)", cur.state),
				"guildhall.v1.Message",
				cur.toProto(),
			)
		}

		// Update attachment blob refs (add newly added, release removed).
		if err := s.diffAttachmentBlobRefsTx(ctx, w, cur.meta.Attachments, storedAtts); err != nil {
			return err
		}

		cur.text = newText
		cur.meta.Attachments = storedAtts
		var newAprID string
		if rlRes.Matched && !cur.meta.RedLine {
			newAprID = newID("apr")
			cur.meta.RedLine = true
			cur.meta.RedLineCategory = string(rlRes.HighestCategory)
			cur.meta.ApprovalID = newAprID
		}
		attEncoded, err := encodeMessageMeta(cur.meta)
		if err != nil {
			return err
		}

		res, err := w.ExecContext(ctx,
			`UPDATE message SET text = ?, attachments = ? WHERE id = ? AND LOWER(state) = 'queued'`,
			newText, attEncoded, msgID)
		if err != nil {
			return fmt.Errorf("relay: update queued message %s: %w", msgID, err)
		}
		if affected, _ := res.RowsAffected(); affected == 0 {
			latest, _, _ := queryMessageByID(ctx, w, msgID)
			return errVersionConflict("message is no longer queued", "guildhall.v1.Message", latest.toProto())
		}

		updatedProto = cur.toProto()
		evSeq, err := appendTypedEvent(ctx, w, topic, "message.edited", &v1.MessagePayload{
			Message: updatedProto,
			By:      sess.MemberID,
		}, req.GetIdempotencyKey())
		if err != nil {
			return err
		}

		if newAprID != "" {
			deadlineMs := nowMs + int64(DefaultApprovalDeadlineHours)*int64(time.Hour/time.Millisecond)
			if _, err := w.ExecContext(ctx, `
				INSERT INTO approval_ref (id, feishu_instance, category, origin_id, state, deadline)
				VALUES (?, '', ?, ?, 'pending', ?)`,
				newAprID, string(rlRes.HighestCategory), msgID, deadlineMs); err != nil {
				return fmt.Errorf("relay: insert approval_ref on edit: %w", err)
			}
			evSeq, err = appendTypedEvent(ctx, w, topic, "approval.requested", &v1.ApprovalPayload{
				ApprovalId: newAprID,
				Category:   string(rlRes.HighestCategory),
				State:      "pending",
				Deadline:   proto.Int64(deadlineMs),
				Summary:    fmt.Sprintf("Red-line approval required (%s)", rlRes.HighestCategory),
			}, "")
			if err != nil {
				return err
			}
		}

		if _, err := w.ExecContext(ctx,
			`UPDATE thread SET last_seq = ?, updated_at = ? WHERE id = ?`,
			evSeq, nowMs, tr.id); err != nil {
			return fmt.Errorf("relay: update thread after edit: %w", err)
		}

		queued, err := queryQueuedMessages(ctx, w, tr.id)
		if err != nil {
			return err
		}
		entries := entriesFromMessages(queued)
		tid := tr.id
		w.AfterCommit(func() {
			s.setQueueEntries(tid, entries)
		})
		return nil
	})
	if err != nil {
		return nil, toConnectError(err)
	}
	return &v1.EditQueuedMessageResponse{Message: updatedProto}, nil
}

// WithdrawQueuedMessage implements ThreadService.WithdrawQueuedMessage.
// Only the original message sender may withdraw, and ONLY while the message is still in state Queued.
// Races with turn start (ClaimQueuedBatch) are serialized by SQLite's single writer so exactly one wins.
func (s *Service) WithdrawQueuedMessage(ctx context.Context, req *v1.WithdrawQueuedMessageRequest) (*v1.WithdrawQueuedMessageResponse, error) {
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
	// Private-thread creator-only check FIRST!
	if _, err := s.authorizeThread(ctx, actor, tr, accessWrite); err != nil {
		return nil, toConnectError(err)
	}
	if isArchivedStatus(tr.status) {
		return nil, toConnectError(errInvalidArgument("archived threads are read-only"))
	}
	if msg.senderID != sess.MemberID {
		return nil, toConnectError(errPermissionRole("only the message sender may withdraw a queued message"))
	}
	if strings.ToLower(msg.kind) != "prompt" {
		return nil, toConnectError(errInvalidArgument("only prompt messages can be withdrawn while queued"))
	}

	nowMs := s.now().UTC().UnixMilli()
	topic := "thread:" + tr.id
	var withdrawnProto *v1.Message

	err = s.store.Tx(ctx, func(w *store.Writer) error {
		cur, found, err := queryMessageByID(ctx, w, msgID)
		if err != nil {
			return err
		}
		if !found {
			return errNotFound("message")
		}
		if !isQueuedState(cur.state) {
			return errVersionConflict(
				fmt.Sprintf("message is no longer queued (state: %s)", cur.state),
				"guildhall.v1.Message",
				cur.toProto(),
			)
		}

		cur.state = "withdrawn"
		cur.meta.WithdrawReason = "withdrawn_by_sender"
		attEncoded, err := encodeMessageMeta(cur.meta)
		if err != nil {
			return err
		}

		res, err := w.ExecContext(ctx,
			`UPDATE message SET state = 'withdrawn', attachments = ? WHERE id = ? AND LOWER(state) = 'queued'`,
			attEncoded, msgID)
		if err != nil {
			return fmt.Errorf("relay: withdraw message %s: %w", msgID, err)
		}
		if affected, _ := res.RowsAffected(); affected == 0 {
			latest, _, _ := queryMessageByID(ctx, w, msgID)
			return errVersionConflict("message is no longer queued", "guildhall.v1.Message", latest.toProto())
		}

		withdrawnProto = cur.toProto()
		if _, err := appendTypedEvent(ctx, w, topic, "message.withdrawn", &v1.MessagePayload{
			Message: withdrawnProto,
			By:      sess.MemberID,
		}, req.GetIdempotencyKey()); err != nil {
			return err
		}

		remaining, err := queryQueuedMessages(ctx, w, tr.id)
		if err != nil {
			return err
		}
		remIDs := make([]string, len(remaining))
		for i, r := range remaining {
			remIDs[i] = r.id
		}
		evSeq, err := appendTypedEvent(ctx, w, topic, "queue.changed", &v1.QueueChanged{
			ThreadId:   tr.id,
			MessageIds: remIDs,
		}, "")
		if err != nil {
			return err
		}
		if _, err := w.ExecContext(ctx,
			`UPDATE thread SET last_seq = ?, updated_at = ? WHERE id = ?`,
			evSeq, nowMs, tr.id); err != nil {
			return fmt.Errorf("relay: update thread after withdraw: %w", err)
		}

		entries := entriesFromMessages(remaining)
		tid := tr.id
		w.AfterCommit(func() {
			s.setQueueEntries(tid, entries)
		})

		return s.auditInTx(ctx, w, sess.MemberID, "message.withdrawn", tr.id, map[string]any{
			"thread_id":  tr.id,
			"message_id": msgID,
			"seq":        cur.seq,
			"reason":     "withdrawn_by_sender",
		})
	})
	if err != nil {
		return nil, toConnectError(err)
	}
	if s.audit != nil {
		api.MarkAuditRecorded(ctx)
	}
	return &v1.WithdrawQueuedMessageResponse{Message: withdrawnProto}, nil
}

// StopTurn implements ThreadService.StopTurn (Master Plan 4.2, Part 8, C3).
//
// Stop permission matrix:
//   - Private thread: creator ONLY (every non-creator — admin, super_admin, owner included — gets private_thread).
//   - Shared thread: initiator of running turn, co-sender in running turn, project lead / dept_lead,
//     or admin / super_admin. Any other member receives permission_denied/role.
func (s *Service) StopTurn(ctx context.Context, req *v1.StopTurnRequest) (*v1.StopTurnResponse, error) {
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

	// Private-thread hard invariant FIRST (§0.2 items 7 & 22).
	if tr.visibility == "private" {
		if actor.MemberID != tr.creatorID {
			return nil, toConnectError(errPrivateThread())
		}
		if _, err := s.authorizeThread(ctx, actor, tr, accessWrite); err != nil {
			return nil, toConnectError(err)
		}
	}

	activeTurn, hasActive, err := s.activeTurnForThread(ctx, threadID)
	if err != nil {
		return nil, toConnectError(err)
	}

	if tr.visibility == "shared" {
		allowed := s.isLeadOrAdmin(ctx, actor, tr.projectID)
		if !allowed && hasActive {
			if actor.MemberID == activeTurn.InitiatorID || slices.Contains(activeTurn.CosenderIDs, actor.MemberID) {
				allowed = true
			}
		}
		if !allowed && !hasActive {
			// When no turn is running, require project write membership for an idempotent no-op.
			if _, aerr := s.authorizeThread(ctx, actor, tr, accessWrite); aerr == nil {
				return &v1.StopTurnResponse{}, nil
			}
			return nil, toConnectError(errPermissionRole("caller is not allowed to stop turns in this thread"))
		}
		if !allowed {
			return nil, toConnectError(errPermissionRole("only a sender of the running turn, project lead, or admin may stop the turn"))
		}
	}

	if !hasActive {
		return &v1.StopTurnResponse{}, nil
	}
	if reqTurnID := strings.TrimSpace(req.GetTurnId()); reqTurnID != "" && activeTurn.TurnID != "" && reqTurnID != activeTurn.TurnID {
		return nil, toConnectError(errNotFound("turn"))
	}

	if s.turns != nil {
		if err := s.turns.Stop(ctx, threadID, activeTurn.TurnID, sess.MemberID); err != nil {
			return nil, toConnectError(err)
		}
	}

	s.qMu.Lock()
	s.stopCooldowns[threadID] = s.now().Add(s.cfg.StopCooldown)
	s.qMu.Unlock()

	s.metrics.IncStop()
	s.auditStandalone(ctx, sess.MemberID, "turn.stop", threadID, map[string]any{
		"thread_id": threadID,
		"turn_id":   activeTurn.TurnID,
	})
	if s.audit != nil {
		api.MarkAuditRecorded(ctx)
	}
	return &v1.StopTurnResponse{}, nil
}

// Continue implements ThreadService.Continue (Master Plan 11.4, C3).
// Releases an interrupted thread's held queue, appends thread.status, audits turn.continue, and
// calls TurnScheduler.Resume with ResumeContinue.
func (s *Service) Continue(ctx context.Context, req *v1.ContinueRequest) (*v1.ContinueResponse, error) {
	if req == nil {
		return nil, toConnectError(errInvalidArgument("request is required"))
	}
	turnID, err := s.resumeInterruptedThread(ctx, req.GetThread(), ResumeContinue, req.GetNote(), req.GetIdempotencyKey())
	if err != nil {
		return nil, toConnectError(err)
	}
	return &v1.ContinueResponse{TurnId: turnID}, nil
}

// Restart implements ThreadService.Restart (Master Plan 11.4, C3).
// Releases an interrupted thread from its last good state, appends thread.status, audits
// turn.restart, and calls TurnScheduler.Resume with ResumeRestart.
func (s *Service) Restart(ctx context.Context, req *v1.RestartRequest) (*v1.RestartResponse, error) {
	if req == nil {
		return nil, toConnectError(errInvalidArgument("request is required"))
	}
	turnID, err := s.resumeInterruptedThread(ctx, req.GetThread(), ResumeRestart, "", req.GetIdempotencyKey())
	if err != nil {
		return nil, toConnectError(err)
	}
	return &v1.RestartResponse{TurnId: turnID}, nil
}

func (s *Service) resumeInterruptedThread(ctx context.Context, rawThreadID string, mode ResumeMode, note, idemKey string) (string, error) {
	sess, err := s.requireSession(ctx)
	if err != nil {
		return "", err
	}
	threadID := strings.TrimSpace(rawThreadID)
	if threadID == "" {
		return "", errInvalidArgument("thread is required")
	}

	actor, err := s.loadActor(ctx, sess.MemberID)
	if err != nil {
		return "", err
	}
	tr, err := s.loadThread(ctx, threadID)
	if err != nil {
		return "", err
	}
	// Private-thread creator-only invariant FIRST!
	if _, err := s.authorizeThread(ctx, actor, tr, accessWrite); err != nil {
		return "", err
	}
	if s.killSw != nil && s.killSw(ctx, tr.projectID) {
		return "", errKillSwitch()
	}
	if !isInterruptedStatus(tr.status) {
		return "", errInvalidArgument("thread is not interrupted")
	}

	auditAction := "turn.continue"
	if mode == ResumeRestart {
		auditAction = "turn.restart"
	}

	nowMs := s.now().UTC().UnixMilli()
	topic := "thread:" + threadID

	err = s.store.Tx(ctx, func(w *store.Writer) error {
		curTr, found, err := queryThreadByID(ctx, w, threadID)
		if err != nil {
			return err
		}
		if !found {
			return errNotFound("thread")
		}
		if !isInterruptedStatus(curTr.status) {
			return errInvalidArgument("thread is no longer interrupted")
		}
		curTr.status = "idle"
		curTr.updatedAt = nowMs

		qCount, err := countQueuedMessages(ctx, w, threadID)
		if err != nil {
			return err
		}
		thProto := curTr.toProto(int32(qCount)) //nolint:gosec // bounded queue count
		evSeq, err := appendTypedEvent(ctx, w, topic, "thread.status", &v1.ThreadPayload{Thread: thProto}, idemKey)
		if err != nil {
			return err
		}
		curTr.lastSeq = evSeq
		thProto.LastSeq = evSeq

		if _, err := w.ExecContext(ctx,
			`UPDATE thread SET status = 'idle', last_seq = ?, updated_at = ? WHERE id = ?`,
			evSeq, nowMs, threadID); err != nil {
			return fmt.Errorf("relay: update thread status on %s: %w", auditAction, err)
		}
		if curTr.visibility == "shared" && curTr.projectID != "" {
			if _, err := appendTypedEvent(ctx, w, "project:"+curTr.projectID, "thread.status", &v1.ThreadPayload{Thread: thProto}, ""); err != nil {
				return err
			}
		} else if curTr.visibility == "private" {
			if _, err := appendTypedEvent(ctx, w, "me:"+curTr.creatorID, "thread.updated", &v1.ThreadPayload{Thread: thProto}, ""); err != nil {
				return err
			}
		}
		return s.auditInTx(ctx, w, sess.MemberID, auditAction, threadID, map[string]any{
			"thread_id": threadID,
			"mode":      string(mode),
			"has_note":  strings.TrimSpace(note) != "",
		})
	})
	if err != nil {
		return "", err
	}
	if s.audit != nil {
		api.MarkAuditRecorded(ctx)
	}

	if s.turns != nil {
		return s.turns.Resume(ctx, threadID, mode, sess.MemberID, note)
	}
	return "", nil
}

// ---------- Attachment & reply validation helpers ----------

func (s *Service) validateAttachments(ctx context.Context, list []*v1.Attachment) ([]storedAttachment, error) {
	if len(list) == 0 {
		return nil, nil
	}
	out := make([]storedAttachment, 0, len(list))
	for i, att := range list {
		if att == nil || att.GetBlob() == nil {
			return nil, errInvalidArgument(fmt.Sprintf("attachment %d missing blob ref", i))
		}
		sha := strings.ToLower(strings.TrimSpace(att.GetBlob().GetSha256()))
		if !blob.ValidSHA256(sha) {
			return nil, errInvalidArgument(fmt.Sprintf("attachment %d has invalid sha256", i))
		}
		if s.blobs != nil {
			if _, err := s.blobs.Stat(ctx, sha); err != nil {
				if errors.Is(err, blob.ErrNotFound) {
					return nil, errInvalidArgument(fmt.Sprintf("attachment %d blob %s not found; upload via PUT /blob first", i, sha))
				}
				return nil, fmt.Errorf("relay: stat attachment blob %s: %w", sha, err)
			}
		}
		prevSHA := strings.ToLower(strings.TrimSpace(att.GetPreviewSha256()))
		if prevSHA != "" {
			if !blob.ValidSHA256(prevSHA) {
				return nil, errInvalidArgument(fmt.Sprintf("attachment %d has invalid preview_sha256", i))
			}
			if s.blobs != nil {
				if _, err := s.blobs.Stat(ctx, prevSHA); err != nil {
					if errors.Is(err, blob.ErrNotFound) {
						return nil, errInvalidArgument(fmt.Sprintf("attachment %d preview blob %s not found", i, prevSHA))
					}
					return nil, fmt.Errorf("relay: stat preview blob %s: %w", prevSHA, err)
				}
			}
		}
		out = append(out, storedAttachment{
			SHA256:        sha,
			SizeBytes:     att.GetBlob().GetSizeBytes(),
			ContentType:   att.GetBlob().GetContentType(),
			Name:          att.GetBlob().GetName(),
			PreviewSHA256: prevSHA,
		})
	}
	return out, nil
}

func (s *Service) addAttachmentBlobRefsTx(ctx context.Context, w *store.Writer, atts []storedAttachment) error {
	if s.blobs == nil || len(atts) == 0 {
		return nil
	}
	for _, a := range atts {
		if err := s.blobs.AddRef(ctx, w, a.SHA256); err != nil {
			return fmt.Errorf("relay: add blob ref %s: %w", a.SHA256, err)
		}
		if a.PreviewSHA256 != "" {
			if err := s.blobs.AddRef(ctx, w, a.PreviewSHA256); err != nil {
				return fmt.Errorf("relay: add preview blob ref %s: %w", a.PreviewSHA256, err)
			}
		}
	}
	return nil
}

func (s *Service) diffAttachmentBlobRefsTx(ctx context.Context, w *store.Writer, oldAtts, newAtts []storedAttachment) error {
	if s.blobs == nil {
		return nil
	}
	counts := make(map[string]int)
	for _, a := range newAtts {
		counts[a.SHA256]++
		if a.PreviewSHA256 != "" {
			counts[a.PreviewSHA256]++
		}
	}
	for _, a := range oldAtts {
		counts[a.SHA256]--
		if a.PreviewSHA256 != "" {
			counts[a.PreviewSHA256]--
		}
	}
	for sha, delta := range counts {
		for i := 0; i < delta; i++ {
			if err := s.blobs.AddRef(ctx, w, sha); err != nil {
				return fmt.Errorf("relay: add blob ref %s: %w", sha, err)
			}
		}
		for i := 0; i < -delta; i++ {
			if err := s.blobs.ReleaseRef(ctx, w, sha); err != nil {
				return fmt.Errorf("relay: release blob ref %s: %w", sha, err)
			}
		}
	}
	return nil
}

func (s *Service) verifyReplyTarget(ctx context.Context, threadID, replyToID string) error {
	var found bool
	err := s.store.Read(ctx, func(r *store.Reader) error {
		var dummy int
		qerr := r.QueryRowContext(ctx,
			`SELECT 1 FROM message WHERE id = ? AND thread_id = ?`, replyToID, threadID).Scan(&dummy)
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
		return errNotFound("reply target message")
	}
	return nil
}

func (s *Service) lookupMemberLanguage(ctx context.Context, memberID string) string {
	var lang string
	_ = s.store.Read(ctx, func(r *store.Reader) error {
		_ = r.QueryRowContext(ctx, `SELECT COALESCE(language, 'zh-Hans') FROM member WHERE id = ?`, memberID).Scan(&lang)
		return nil
	})
	if lang == "" {
		lang = "zh-Hans"
	}
	return lang
}
