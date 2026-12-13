package hermes

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"

	connect "connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connectproto"
	"github.com/oklog/ulid/v2"
	"google.golang.org/protobuf/proto"

	v1 "github.com/CodeByVoid/guildhall/backend/gen/guildhall/v1"
	"github.com/CodeByVoid/guildhall/backend/gen/guildhall/v1/guildhallv1connect"
	"github.com/CodeByVoid/guildhall/backend/internal/adapters"
	"github.com/CodeByVoid/guildhall/backend/internal/identity"
	"github.com/CodeByVoid/guildhall/backend/internal/providers"
	"github.com/CodeByVoid/guildhall/backend/internal/secrets"
	"github.com/CodeByVoid/guildhall/backend/internal/store"
	"github.com/CodeByVoid/guildhall/backend/internal/stream"
)

// MinimalThreadHandlerConfig configures MinimalThreadHandler — the Phase 0 WP-020 minimal
// ThreadService.SendMessage & StopTurn bridge backed by SQLite store, stream.Hub (via store.OnCommit),
// and the Hermes adapter. Full thread relay & queuing lands in WP-101 (`internal/relay`).
type MinimalThreadHandlerConfig struct {
	Store           *store.Store
	Adapter         adapters.Adapter
	Providers       ProviderResolver // optional: resolves org/model/credentials from providers.Service
	Usage           UsageRecorder    // optional: records token usage and rate-limit windows
	DefaultOrgID    string           // fallback org_id for private scratch threads without project/binding
	DefaultProfile  string           // default ProfileCoordinator
	DefaultModel    string           // default DefaultModelName
	BootID          string
	MCPURL          string
	MCPTokenForTurn func(turnID, initiatorID string) secrets.Secret // optional opaque per-turn MCP token mint hook
	Logger          *slog.Logger
	Now             func() time.Time
}

type runningThreadTurn struct {
	turnID string
	handle adapters.TurnHandle
}

// MinimalThreadHandler implements guildhallv1connect.ThreadServiceHandler (SendMessage and StopTurn)
// for WP-020 end-to-end streaming verification while leaving internal/relay untouched for WP-101.
type MinimalThreadHandler struct {
	guildhallv1connect.UnimplementedThreadServiceHandler

	cfg MinimalThreadHandlerConfig

	baseCtx    context.Context
	baseCancel context.CancelFunc

	mu          sync.Mutex
	activeTurns map[string]*runningThreadTurn // threadID -> running turn
	wg          sync.WaitGroup
}

var _ guildhallv1connect.ThreadServiceHandler = (*MinimalThreadHandler)(nil)

// NewMinimalThreadHandler creates a WP-020 minimal ThreadService handler.
func NewMinimalThreadHandler(cfg MinimalThreadHandlerConfig) (*MinimalThreadHandler, error) {
	if cfg.Store == nil {
		return nil, errors.New("hermes: MinimalThreadHandler requires Store")
	}
	if cfg.Adapter == nil {
		return nil, errors.New("hermes: MinimalThreadHandler requires Adapter")
	}
	if strings.TrimSpace(cfg.DefaultProfile) == "" {
		cfg.DefaultProfile = ProfileCoordinator
	}
	if strings.TrimSpace(cfg.DefaultModel) == "" {
		cfg.DefaultModel = DefaultModelName
	}
	if strings.TrimSpace(cfg.MCPURL) == "" {
		cfg.MCPURL = DefaultMCPURL
	}
	if cfg.Logger == nil {
		cfg.Logger = slog.New(slog.DiscardHandler)
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	ctx, cancel := context.WithCancel(context.Background())
	return &MinimalThreadHandler{
		cfg:         cfg,
		baseCtx:     ctx,
		baseCancel:  cancel,
		activeTurns: make(map[string]*runningThreadTurn),
	}, nil
}

type threadRow struct {
	id         string
	projectID  string
	orgID      string
	visibility string
	creatorID  string
	status     string
}

// SendMessage persists the prompt message and turn in SQLite, appends canonical stream events
// (`message.added`, `turn.started`, mapped `agent.*`, `turn.ended`), and drives one Hermes turn.
// Sender identity is stored ONLY in SQLite/stream metadata and is NEVER forwarded to Hermes (§0.2 item 5).
func (h *MinimalThreadHandler) SendMessage(ctx context.Context, req *v1.SendMessageRequest) (*v1.SendMessageResponse, error) {
	sess, ok := identity.SessionFromContext(ctx)
	if !ok || sess.MemberID == "" {
		return nil, connectErrorWithReason(connect.CodeUnauthenticated, "token_expired", "authentication required", nil)
	}
	threadID := strings.TrimSpace(req.GetThread())
	clientMsgID := strings.TrimSpace(req.GetClientMsgId())
	text := req.GetText()
	if threadID == "" || clientMsgID == "" || strings.TrimSpace(text) == "" {
		return nil, connect.NewError(connect.CodeInvalidArgument, "thread, client_msg_id, and text are required")
	}

	mode := req.GetMode()
	if mode == v1.MessageMode_MESSAGE_MODE_UNSPECIFIED {
		mode = v1.MessageMode_MESSAGE_MODE_QUEUE
	}

	// Load thread and enforce private-thread + project membership access rules.
	tr, err := h.loadAndAuthorizeThread(ctx, threadID, sess.MemberID)
	if err != nil {
		return nil, err
	}

	// Idempotency check on (sender_id, client_msg_id) per thread.proto & 0001_init.sql.
	if existing, found, err := h.findMessageByClientID(ctx, sess.MemberID, clientMsgID); err != nil {
		return nil, connect.NewError(connect.CodeInternal, "failed to check message idempotency").WithCause(err)
	} else if found {
		return nil, alreadyExistsClientMsgIDError(existing)
	}

	// Handle STEER mode against a currently running turn in this thread.
	if mode == v1.MessageMode_MESSAGE_MODE_STEER {
		return h.handleSteerMessage(ctx, tr, sess.MemberID, req)
	}

	// Single active turn per thread (Caps.TurnsPerThread == 1).
	h.mu.Lock()
	if _, busy := h.activeTurns[threadID]; busy {
		h.mu.Unlock()
		return nil, connectErrorWithReason(connect.CodeFailedPrecondition, "thread_busy_for_steer",
			"thread already has a running turn", nil)
	}
	turnID := "trn_" + ulid.Make().String()
	placeholder := &runningThreadTurn{turnID: turnID}
	h.activeTurns[threadID] = placeholder
	h.mu.Unlock()

	releaseActive := func() {
		h.mu.Lock()
		if cur, exists := h.activeTurns[threadID]; exists && cur == placeholder {
			delete(h.activeTurns, threadID)
		}
		h.mu.Unlock()
	}

	// Resolve org/model/credentials (never passing sender identity).
	orgID := tr.orgID
	profile := h.cfg.DefaultProfile
	model := h.cfg.DefaultModel
	effort := ""
	var creds adapters.ProviderCreds
	if h.cfg.Providers != nil {
		if resolved, rerr := h.cfg.Providers.Resolve(ctx, tr.projectID, threadID, profile); rerr == nil {
			if resolved.OrgID != "" {
				orgID = resolved.OrgID
			}
			if resolved.Model != "" {
				model = resolved.Model
			}
			effort = resolved.Effort
			creds = resolved.Creds
		}
	}
	if orgID == "" {
		orgID = h.cfg.DefaultOrgID
	}

	nowMs := h.cfg.Now().UTC().UnixMilli()
	msgID := "msg_" + ulid.Make().String()
	topic := "thread:" + threadID

	// Persist message + starting turn + append `message.added` atomically in SQLite.
	var msgProto *v1.Message
	if err := h.cfg.Store.Tx(ctx, func(w *store.Writer) error {
		nextSeq, serr := nextTopicSeqTx(ctx, w, topic)
		if serr != nil {
			return serr
		}
		msgProto = &v1.Message{
			Id:          msgID,
			ThreadId:    threadID,
			Seq:         nextSeq,
			SenderId:    sess.MemberID,
			ClientMsgId: clientMsgID,
			Kind:        v1.MessageKind_MESSAGE_KIND_PROMPT,
			Mode:        v1.MessageMode_MESSAGE_MODE_QUEUE,
			State:       v1.MessageState_MESSAGE_STATE_IN_TURN,
			Text:        text,
			TurnId:      turnID,
			CreatedAt:   nowMs,
			ReplyToId:   req.GetReplyToId(),
		}
		if _, err := w.ExecContext(ctx, `INSERT INTO message
			(id, thread_id, seq, sender_id, client_msg_id, kind, mode, state, text, attachments, turn_id, created_at)
			VALUES (?, ?, ?, ?, ?, 'prompt', 'queue', 'in_turn', ?, '[]', ?, ?)`,
			msgID, threadID, nextSeq, sess.MemberID, clientMsgID, text, turnID, nowMs); err != nil {
			return fmt.Errorf("insert message: %w", err)
		}
		if _, err := w.ExecContext(ctx, `INSERT INTO turn
			(id, thread_id, initiator_id, cosender_ids, state, backend, profile, model, effort, provider_account_id, boot_id, started_at, tokens_in, tokens_out, cost_micro)
			VALUES (?, ?, ?, '[]', 'starting', 'hermes', ?, ?, ?, ?, ?, ?, 0, 0, 0)`,
			turnID, threadID, sess.MemberID, profile, model, effort, creds.AccountID, h.cfg.BootID, nowMs); err != nil {
			return fmt.Errorf("insert turn: %w", err)
		}
		if _, err := w.ExecContext(ctx, `UPDATE thread SET status = 'running', last_seq = ?, updated_at = ? WHERE id = ?`,
			nextSeq, nowMs, threadID); err != nil {
			return fmt.Errorf("update thread running: %w", err)
		}
		raw, err := stream.EncodePayload("message.added", &v1.MessagePayload{
			Message: msgProto,
			By:      sess.MemberID,
		}, clientMsgID)
		if err != nil {
			return err
		}
		if _, err := w.AppendEvent(ctx, topic, "message.added", raw); err != nil {
			return err
		}
		return nil
	}); err != nil {
		releaseActive()
		return nil, connect.NewError(connect.CodeInternal, "failed to persist message").WithCause(err)
	}

	// Ensure Hermes session & start turn (ZERO sender identity in SessionSpec or TurnInput!).
	var mcpToken secrets.Secret
	if h.cfg.MCPTokenForTurn != nil {
		mcpToken = h.cfg.MCPTokenForTurn(turnID, sess.MemberID)
	}
	sessRef, err := h.cfg.Adapter.EnsureSession(ctx, adapters.SessionSpec{
		ThreadID:        threadID,
		ProjectID:       tr.projectID,
		OrgID:           orgID,
		Role:            profile,
		Profile:         profile,
		Model:           model,
		Effort:          effort,
		ProviderAccount: creds,
		MCPURL:          h.cfg.MCPURL,
		MCPToken:        mcpToken,
	})
	if err != nil {
		h.failStartedTurn(context.Background(), threadID, turnID, sess.MemberID, profile, model, effort, nowMs, err)
		releaseActive()
		return nil, toConnectError(err)
	}

	attachments := make([]adapters.AttachmentRef, 0, len(req.GetAttachments()))
	for _, att := range req.GetAttachments() {
		if att.GetBlob() != nil {
			attachments = append(attachments, adapters.AttachmentRef{
				SHA256:   att.GetBlob().GetSha256(),
				Filename: att.GetBlob().GetName(),
				MimeType: att.GetBlob().GetContentType(),
				Size:     att.GetBlob().GetSizeBytes(),
			})
		}
	}

	// Bind the SSE stream to handler's baseCtx so returning SendMessageResponse does NOT cancel the stream.
	handle, err := h.cfg.Adapter.StartTurn(h.baseCtx, sessRef, adapters.TurnInput{
		TurnID:      turnID,
		Text:        text,
		Attachments: attachments,
		MCPURL:      h.cfg.MCPURL,
		MCPToken:    mcpToken,
		Model:       model,
		Effort:      effort,
	})
	if err != nil {
		h.failStartedTurn(context.Background(), threadID, turnID, sess.MemberID, profile, model, effort, nowMs, err)
		releaseActive()
		return nil, toConnectError(err)
	}

	h.mu.Lock()
	placeholder.handle = handle
	h.mu.Unlock()

	turnProto := &v1.Turn{
		Id:          turnID,
		ThreadId:    threadID,
		InitiatorId: sess.MemberID,
		State:       v1.TurnState_TURN_STATE_RUNNING,
		Backend:     adapters.KindHermes,
		Profile:     profile,
		Model:       model,
		Effort:      effort,
		StartedAt:   proto.Int64(nowMs),
	}

	// Mark turn running and append `turn.started` event (triggers OnCommit -> stream.Hub).
	if err := h.cfg.Store.Tx(ctx, func(w *store.Writer) error {
		if _, err := w.ExecContext(ctx, `UPDATE turn SET state = 'running' WHERE id = ?`, turnID); err != nil {
			return err
		}
		if _, err := w.ExecContext(ctx, `UPDATE thread SET executor_session = ?, updated_at = ? WHERE id = ?`,
			sessRef.ID, h.cfg.Now().UTC().UnixMilli(), threadID); err != nil {
			return err
		}
		raw, err := stream.EncodePayload("turn.started", &v1.TurnPayload{Turn: turnProto}, "")
		if err != nil {
			return err
		}
		evSeq, err := w.AppendEvent(ctx, topic, "turn.started", raw)
		if err != nil {
			return err
		}
		_, err = w.ExecContext(ctx, `UPDATE thread SET last_seq = ? WHERE id = ?`, evSeq, threadID)
		return err
	}); err != nil {
		_ = h.cfg.Adapter.Interrupt(context.Background(), handle)
		releaseActive()
		return nil, connect.NewError(connect.CodeInternal, "failed to record turn.started").WithCause(err)
	}

	// Pump SSE AdapterEvents into SQLite store -> OnCommit -> stream.Hub until turn.ended.
	h.wg.Add(1)
	go func() {
		defer h.wg.Done()
		defer releaseActive()
		h.pumpTurnEvents(tr, orgID, sess.MemberID, msgID, turnProto, handle)
	}()

	return &v1.SendMessageResponse{
		Message:       msgProto,
		QueuePosition: 0,
	}, nil
}

func (h *MinimalThreadHandler) handleSteerMessage(ctx context.Context, tr threadRow, memberID string, req *v1.SendMessageRequest) (*v1.SendMessageResponse, error) {
	h.mu.Lock()
	active, ok := h.activeTurns[tr.id]
	var handle adapters.TurnHandle
	var turnID string
	if ok {
		handle = active.handle
		turnID = active.turnID
	}
	h.mu.Unlock()
	if !ok || handle.TurnID == "" {
		return nil, connectErrorWithReason(connect.CodeFailedPrecondition, "thread_busy_for_steer",
			"no running turn to steer", nil)
	}

	// Forward ONLY prompt text to Hermes Steer — NEVER sender identity (§0.2 item 5).
	if err := h.cfg.Adapter.Steer(ctx, handle, req.GetText()); err != nil {
		return nil, toConnectError(err)
	}

	nowMs := h.cfg.Now().UTC().UnixMilli()
	msgID := "msg_" + ulid.Make().String()
	topic := "thread:" + tr.id
	var msgProto *v1.Message
	if err := h.cfg.Store.Tx(ctx, func(w *store.Writer) error {
		nextSeq, serr := nextTopicSeqTx(ctx, w, topic)
		if serr != nil {
			return serr
		}
		msgProto = &v1.Message{
			Id:          msgID,
			ThreadId:    tr.id,
			Seq:         nextSeq,
			SenderId:    memberID,
			ClientMsgId: req.GetClientMsgId(),
			Kind:        v1.MessageKind_MESSAGE_KIND_PROMPT,
			Mode:        v1.MessageMode_MESSAGE_MODE_STEER,
			State:       v1.MessageState_MESSAGE_STATE_IN_TURN,
			Text:        req.GetText(),
			TurnId:      turnID,
			CreatedAt:   nowMs,
			ReplyToId:   req.GetReplyToId(),
		}
		if _, err := w.ExecContext(ctx, `INSERT INTO message
			(id, thread_id, seq, sender_id, client_msg_id, kind, mode, state, text, attachments, turn_id, created_at)
			VALUES (?, ?, ?, ?, ?, 'prompt', 'steer', 'in_turn', ?, '[]', ?, ?)`,
			msgID, tr.id, nextSeq, memberID, req.GetClientMsgId(), req.GetText(), turnID, nowMs); err != nil {
			return err
		}
		raw, err := stream.EncodePayload("message.added", &v1.MessagePayload{
			Message: msgProto,
			By:      memberID,
		}, req.GetClientMsgId())
		if err != nil {
			return err
		}
		evSeq, err := w.AppendEvent(ctx, topic, "message.added", raw)
		if err != nil {
			return err
		}
		_, err = w.ExecContext(ctx, `UPDATE thread SET last_seq = ?, updated_at = ? WHERE id = ?`, evSeq, nowMs, tr.id)
		return err
	}); err != nil {
		return nil, connect.NewError(connect.CodeInternal, "failed to persist steer message").WithCause(err)
	}
	return &v1.SendMessageResponse{Message: msgProto}, nil
}

// StopTurn interrupts the currently running Hermes turn in a thread.
func (h *MinimalThreadHandler) StopTurn(ctx context.Context, req *v1.StopTurnRequest) (*v1.StopTurnResponse, error) {
	sess, ok := identity.SessionFromContext(ctx)
	if !ok || sess.MemberID == "" {
		return nil, connectErrorWithReason(connect.CodeUnauthenticated, "token_expired", "authentication required", nil)
	}
	threadID := strings.TrimSpace(req.GetThreadId())
	if threadID == "" {
		return nil, connect.NewError(connect.CodeInvalidArgument, "thread_id is required")
	}
	if _, err := h.loadAndAuthorizeThread(ctx, threadID, sess.MemberID); err != nil {
		return nil, err
	}

	h.mu.Lock()
	active, ok := h.activeTurns[threadID]
	var handle adapters.TurnHandle
	if ok {
		handle = active.handle
	}
	h.mu.Unlock()
	if !ok || handle.TurnID == "" {
		return &v1.StopTurnResponse{}, nil
	}
	if req.GetTurnId() != "" && req.GetTurnId() != handle.TurnID {
		return nil, connect.NewError(connect.CodeNotFound, "turn not running in thread")
	}
	if err := h.cfg.Adapter.Interrupt(ctx, handle); err != nil && !errors.Is(err, adapters.ErrTurnNotFound) {
		return nil, toConnectError(err)
	}
	return &v1.StopTurnResponse{}, nil
}

func (h *MinimalThreadHandler) pumpTurnEvents(
	tr threadRow,
	orgID string,
	initiatorID string,
	promptMsgID string,
	turnProto *v1.Turn,
	handle adapters.TurnHandle,
) {
	topic := "thread:" + tr.id
	eventsCh := h.cfg.Adapter.Events(handle)

	var (
		accumulatedText strings.Builder
		lastItemID      = "msg_0"
		finalTextSent   bool
		ended           bool
		tokensIn        int64
		tokensOut       int64
		costMicro       int64
	)

	for ev := range eventsCh {
		if ev.Kind == adapters.EventKindUnmapped || ev.Kind == "" {
			continue
		}
		if ev.Usage != nil {
			tokensIn = ev.Usage.TokensIn
			tokensOut = ev.Usage.TokensOut
			costMicro = ev.Usage.CostMicro
			if h.cfg.Usage != nil {
				_ = h.cfg.Usage.RecordUsage(h.baseCtx, providers.UsageRecord{
					TurnID:            turnProto.Id,
					OrgID:             orgID,
					ProjectID:         tr.projectID,
					ThreadID:          tr.id,
					MemberID:          initiatorID,
					ProviderAccountID: ev.Usage.AccountID,
					Model:             firstNonEmpty(ev.Usage.Model, turnProto.Model),
					TokensIn:          ev.Usage.TokensIn,
					TokensOut:         ev.Usage.TokensOut,
					CostMicro:         ev.Usage.CostMicro,
					At:                h.cfg.Now().UTC().UnixMilli(),
				})
			}
		}

		switch ev.Kind {
		case "agent.text.delta":
			if at, ok := ev.Payload.(*v1.AgentText); ok {
				accumulatedText.WriteString(at.GetText())
				if at.GetItemId() != "" {
					lastItemID = at.GetItemId()
				}
			}
			h.appendStreamEvent(topic, tr.id, ev.Kind, ev.Payload)

		case "agent.text.final":
			finalTextSent = true
			at, _ := ev.Payload.(*v1.AgentText)
			if at != nil {
				h.persistFinalAgentText(topic, tr.id, turnProto.Id, firstNonEmpty(at.GetItemId(), lastItemID), at.GetText())
			}

		case "agent.question":
			h.appendStreamEventWithThreadStatus(topic, tr.id, ev.Kind, ev.Payload, "needs_input")

		case "turn.ended":
			ended = true
			if ev.Outcome != nil && ev.Outcome.EndReason == "quota" && h.cfg.Usage != nil && handle.Session.ProviderAccountID != "" {
				_ = h.cfg.Usage.MarkWindowExhausted(h.baseCtx, handle.Session.ProviderAccountID, ev.Outcome.ResetAt)
			}
			// Compact accumulated deltas into a persisted final message if Hermes didn't send text.final.
			if !finalTextSent && accumulatedText.Len() > 0 {
				h.persistFinalAgentText(topic, tr.id, turnProto.Id, lastItemID, accumulatedText.String())
				finalTextSent = true
			}
			finalState, dbState, threadStatus, endReason := resolveTurnEnd(ev)
			h.persistTurnEnded(topic, tr.id, promptMsgID, turnProto, finalState, dbState, threadStatus, endReason, tokensIn, tokensOut, costMicro)

		default:
			h.appendStreamEvent(topic, tr.id, ev.Kind, ev.Payload)
		}
	}

	if !ended {
		if !finalTextSent && accumulatedText.Len() > 0 {
			h.persistFinalAgentText(topic, tr.id, turnProto.Id, lastItemID, accumulatedText.String())
		}
		h.persistTurnEnded(topic, tr.id, promptMsgID, turnProto,
			v1.TurnState_TURN_STATE_FAILED, "failed", "idle", "backend_exited",
			tokensIn, tokensOut, costMicro)
	}
}

func (h *MinimalThreadHandler) appendStreamEvent(topic, threadID, evType string, payload proto.Message) {
	raw, err := stream.EncodePayload(evType, payload, "")
	if err != nil {
		h.cfg.Logger.Error("hermes handler encode event failed", "type", evType, "err", err)
		return
	}
	nowMs := h.cfg.Now().UTC().UnixMilli()
	if err := h.cfg.Store.Tx(context.Background(), func(w *store.Writer) error {
		seq, err := w.AppendEvent(context.Background(), topic, evType, raw)
		if err != nil {
			return err
		}
		_, err = w.ExecContext(context.Background(), `UPDATE thread SET last_seq = ?, updated_at = ? WHERE id = ?`,
			seq, nowMs, threadID)
		return err
	}); err != nil {
		h.cfg.Logger.Error("hermes handler append event failed", "type", evType, "err", err)
	}
}

func (h *MinimalThreadHandler) appendStreamEventWithThreadStatus(topic, threadID, evType string, payload proto.Message, status string) {
	raw, err := stream.EncodePayload(evType, payload, "")
	if err != nil {
		return
	}
	nowMs := h.cfg.Now().UTC().UnixMilli()
	_ = h.cfg.Store.Tx(context.Background(), func(w *store.Writer) error {
		seq, err := w.AppendEvent(context.Background(), topic, evType, raw)
		if err != nil {
			return err
		}
		_, err = w.ExecContext(context.Background(), `UPDATE thread SET status = ?, last_seq = ?, updated_at = ? WHERE id = ?`,
			status, seq, nowMs, threadID)
		return err
	})
}

func (h *MinimalThreadHandler) persistFinalAgentText(topic, threadID, turnID, itemID, text string) {
	agentMsgID := "msg_" + ulid.Make().String()
	nowMs := h.cfg.Now().UTC().UnixMilli()
	_ = h.cfg.Store.Tx(context.Background(), func(w *store.Writer) error {
		nextSeq, err := nextTopicSeqTx(context.Background(), w, topic)
		if err != nil {
			return err
		}
		if _, err := w.ExecContext(context.Background(), `INSERT INTO message
			(id, thread_id, seq, sender_id, client_msg_id, kind, mode, state, text, attachments, turn_id, created_at)
			VALUES (?, ?, ?, 'agent:hermes', ?, 'agent', '', 'answered', ?, '[]', ?, ?)`,
			agentMsgID, threadID, nextSeq, "agent_"+turnID+"_"+agentMsgID, text, turnID, nowMs); err != nil {
			return err
		}
		raw, err := stream.EncodePayload("agent.text.final", &v1.AgentText{
			TurnId:    turnID,
			ItemId:    itemID,
			Text:      text,
			MessageId: agentMsgID,
		}, "")
		if err != nil {
			return err
		}
		seq, err := w.AppendEvent(context.Background(), topic, "agent.text.final", raw)
		if err != nil {
			return err
		}
		_, err = w.ExecContext(context.Background(), `UPDATE thread SET last_seq = ?, updated_at = ? WHERE id = ?`,
			seq, nowMs, threadID)
		return err
	})
}

func (h *MinimalThreadHandler) persistTurnEnded(
	topic, threadID, promptMsgID string,
	turnProto *v1.Turn,
	state v1.TurnState,
	dbState, threadStatus, endReason string,
	tokensIn, tokensOut, costMicro int64,
) {
	endedMs := h.cfg.Now().UTC().UnixMilli()
	finalTurn := proto.Clone(turnProto).(*v1.Turn)
	finalTurn.State = state
	finalTurn.EndedAt = proto.Int64(endedMs)
	finalTurn.TokensIn = tokensIn
	finalTurn.TokensOut = tokensOut
	finalTurn.CostMicro = costMicro
	finalTurn.EndReason = endReason

	raw, err := stream.EncodePayload("turn.ended", &v1.TurnPayload{Turn: finalTurn}, "")
	if err != nil {
		h.cfg.Logger.Error("hermes handler encode turn.ended failed", "err", err)
		return
	}
	if err := h.cfg.Store.Tx(context.Background(), func(w *store.Writer) error {
		if _, err := w.ExecContext(context.Background(), `UPDATE turn
			SET state = ?, ended_at = ?, tokens_in = ?, tokens_out = ?, cost_micro = ?, end_reason = ?
			WHERE id = ?`,
			dbState, endedMs, tokensIn, tokensOut, costMicro, endReason, finalTurn.Id); err != nil {
			return err
		}
		if state == v1.TurnState_TURN_STATE_COMPLETED && promptMsgID != "" {
			if _, err := w.ExecContext(context.Background(), `UPDATE message SET state = 'answered' WHERE id = ?`,
				promptMsgID); err != nil {
				return err
			}
		}
		seq, err := w.AppendEvent(context.Background(), topic, "turn.ended", raw)
		if err != nil {
			return err
		}
		_, err = w.ExecContext(context.Background(), `UPDATE thread SET status = ?, last_seq = ?, updated_at = ? WHERE id = ?`,
			threadStatus, seq, endedMs, threadID)
		return err
	}); err != nil {
		h.cfg.Logger.Error("hermes handler persist turn.ended failed", "err", err)
	}
}

func (h *MinimalThreadHandler) failStartedTurn(ctx context.Context, threadID, turnID, initiatorID, profile, model, effort string, startedMs int64, cause error) {
	endReason := "backend_down"
	var ae *adapters.Error
	if errors.As(cause, &ae) && ae.Reason != "" {
		endReason = ae.Reason
	}
	tp := &v1.Turn{
		Id:          turnID,
		ThreadId:    threadID,
		InitiatorId: initiatorID,
		Backend:     adapters.KindHermes,
		Profile:     profile,
		Model:       model,
		Effort:      effort,
		StartedAt:   proto.Int64(startedMs),
	}
	h.persistTurnEnded("thread:"+threadID, threadID, "", tp,
		v1.TurnState_TURN_STATE_FAILED, "failed", "idle", endReason, 0, 0, 0)
}

func resolveTurnEnd(ev adapters.AdapterEvent) (state v1.TurnState, dbState, threadStatus, endReason string) {
	if tp, ok := ev.Payload.(*v1.TurnPayload); ok && tp != nil && tp.GetTurn() != nil {
		state = tp.GetTurn().GetState()
		endReason = tp.GetTurn().GetEndReason()
	}
	if ev.Outcome != nil && endReason == "" {
		endReason = ev.Outcome.EndReason
	}
	switch state {
	case v1.TurnState_TURN_STATE_COMPLETED:
		return state, "completed", "idle", endReason
	case v1.TurnState_TURN_STATE_STOPPED:
		return state, "stopped", "stopped", endReason
	case v1.TurnState_TURN_STATE_INTERRUPTED:
		return state, "interrupted", "interrupted", endReason
	default:
		return v1.TurnState_TURN_STATE_FAILED, "failed", "idle", firstNonEmpty(endReason, "backend_error")
	}
}

func (h *MinimalThreadHandler) loadAndAuthorizeThread(ctx context.Context, threadID, memberID string) (threadRow, error) {
	var tr threadRow
	var found bool
	var isProjectMember bool
	err := h.cfg.Store.Read(ctx, func(r *store.Reader) error {
		var projectID, orgID sql.NullString
		err := r.QueryRowContext(ctx, `SELECT t.id, t.project_id, p.org_id, t.visibility, t.creator_id, t.status
			FROM thread t
			LEFT JOIN project p ON p.id = t.project_id
			WHERE t.id = ?`, threadID).Scan(&tr.id, &projectID, &orgID, &tr.visibility, &tr.creatorID, &tr.status)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		found = true
		tr.projectID = projectID.String
		tr.orgID = orgID.String
		if tr.visibility == "shared" && tr.projectID != "" {
			var dummy int
			merr := r.QueryRowContext(ctx, `SELECT 1 FROM project_member WHERE project_id = ? AND member_id = ?`,
				tr.projectID, memberID).Scan(&dummy)
			if merr == nil {
				isProjectMember = true
			} else if !errors.Is(merr, sql.ErrNoRows) {
				return merr
			}
		}
		return nil
	})
	if err != nil {
		return threadRow{}, connect.NewError(connect.CodeInternal, "failed to load thread").WithCause(err)
	}
	if !found {
		return threadRow{}, connect.NewError(connect.CodeNotFound, "thread not found")
	}
	// Hard invariant (§0.2 items 7 & 22): private threads are creator-only for every role.
	if tr.visibility == "private" && tr.creatorID != memberID {
		return threadRow{}, connectErrorWithReason(connect.CodePermissionDenied, "private_thread",
			"private thread is creator-only", nil)
	}
	if tr.visibility == "shared" && tr.projectID != "" && !isProjectMember {
		return threadRow{}, connectErrorWithReason(connect.CodePermissionDenied, "role",
			"caller is not a member of the thread's project", nil)
	}
	return tr, nil
}

func (h *MinimalThreadHandler) findMessageByClientID(ctx context.Context, senderID, clientMsgID string) (*v1.Message, bool, error) {
	var msg v1.Message
	var found bool
	var kindStr, modeStr, stateStr string
	var turnID sql.NullString
	err := h.cfg.Store.Read(ctx, func(r *store.Reader) error {
		err := r.QueryRowContext(ctx, `SELECT id, thread_id, seq, sender_id, client_msg_id, kind, COALESCE(mode, ''), state, COALESCE(text, ''), turn_id, COALESCE(created_at, 0)
			FROM message WHERE sender_id = ? AND client_msg_id = ?`, senderID, clientMsgID).
			Scan(&msg.Id, &msg.ThreadId, &msg.Seq, &msg.SenderId, &msg.ClientMsgId, &kindStr, &modeStr, &stateStr, &msg.Text, &turnID, &msg.CreatedAt)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		found = true
		msg.TurnId = turnID.String
		msg.Kind = messageKindFromDB(kindStr)
		msg.Mode = messageModeFromDB(modeStr)
		msg.State = messageStateFromDB(stateStr)
		return nil
	})
	if err != nil || !found {
		return nil, false, err
	}
	return &msg, true, nil
}

// Wait blocks until all in-flight turn pump goroutines finish or ctx expires.
func (h *MinimalThreadHandler) Wait(ctx context.Context) error {
	done := make(chan struct{})
	go func() {
		h.wg.Wait()
		close(done)
	}()
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// Close cancels any in-flight turns owned by this handler and waits for cleanup.
func (h *MinimalThreadHandler) Close(ctx context.Context) error {
	h.baseCancel()
	return h.Wait(ctx)
}

func nextTopicSeqTx(ctx context.Context, w *store.Writer, topic string) (int64, error) {
	var last int64
	err := w.QueryRowContext(ctx, `SELECT last_seq FROM topic_seq WHERE topic = ?`, topic).Scan(&last)
	if errors.Is(err, sql.ErrNoRows) {
		return 1, nil
	}
	if err != nil {
		return 0, fmt.Errorf("read topic_seq for %s: %w", topic, err)
	}
	return last + 1, nil
}

func messageKindFromDB(k string) v1.MessageKind {
	switch k {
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

func messageModeFromDB(m string) v1.MessageMode {
	switch m {
	case "queue":
		return v1.MessageMode_MESSAGE_MODE_QUEUE
	case "steer":
		return v1.MessageMode_MESSAGE_MODE_STEER
	default:
		return v1.MessageMode_MESSAGE_MODE_UNSPECIFIED
	}
}

func messageStateFromDB(s string) v1.MessageState {
	switch s {
	case "queued":
		return v1.MessageState_MESSAGE_STATE_QUEUED
	case "in_turn":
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

func connectErrorWithReason(code connect.Code, reason, message string, cause error) *connect.Error {
	ce := connect.NewError(code, message)
	if cause != nil {
		ce = ce.WithCause(cause)
	}
	if reason != "" {
		if det, err := connectproto.NewErrorDetail(&v1.ErrorDetail{
			Reason:  reason,
			Message: message,
		}); err == nil {
			ce = ce.WithDetail(det)
		}
	}
	return ce
}

func alreadyExistsClientMsgIDError(existing *v1.Message) *connect.Error {
	raw, _ := proto.Marshal(existing)
	ce := connect.NewError(connect.CodeAlreadyExists, "message with client_msg_id already exists")
	if det, err := connectproto.NewErrorDetail(&v1.ErrorDetail{
		Reason:            "client_msg_id",
		Message:           "message with client_msg_id already exists",
		CurrentEntity:     raw,
		CurrentEntityType: "guildhall.v1.Message",
	}); err == nil {
		ce = ce.WithDetail(det)
	}
	return ce
}

func toConnectError(err error) *connect.Error {
	if err == nil {
		return nil
	}
	var ce *connect.Error
	if errors.As(err, &ce) {
		return ce
	}
	var ae *adapters.Error
	if errors.As(err, &ae) {
		return connectErrorWithReason(ae.Code, ae.Reason, ae.Message, err)
	}
	return connect.NewError(connect.CodeInternal, "internal error").WithCause(err)
}
