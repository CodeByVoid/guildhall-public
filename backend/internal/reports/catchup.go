package reports

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/oklog/ulid/v2"

	connect "connectrpc.com/connect/v2"

	v1 "github.com/CodeByVoid/guildhall/backend/gen/guildhall/v1"
	"github.com/CodeByVoid/guildhall/backend/internal/api"
	"github.com/CodeByVoid/guildhall/backend/internal/store"
	"github.com/CodeByVoid/guildhall/backend/internal/stream"
)

type threadCatchUpState struct {
	debounceCancel func()
	quietCancel    func()
	dirty          bool
	running        bool
	rerunNeeded    bool
	deferredByGate bool
	lastTrigger    CatchUpTrigger
}

// OnTurnCompleted notifies the catch-up scheduler that a turn finished in threadID.
// It coalesces rapid turn completions with a 60 s debounce timer (Master Plan 16.1, WP-129)
// and also arms the 15 min quiet timer as a fallback if subsequent activity occurs or a
// debounced run is blocked by the memory guard.
func (s *Service) OnTurnCompleted(threadID string) {
	threadID = strings.TrimSpace(threadID)
	if threadID == "" {
		return
	}

	s.catchUpMu.Lock()
	defer s.catchUpMu.Unlock()
	if s.closed {
		return
	}
	st := s.ensureThreadStateLocked(threadID)
	st.dirty = true
	st.lastTrigger = TriggerTurnDebounce

	if st.debounceCancel != nil {
		st.debounceCancel()
		st.debounceCancel = nil
	}
	if st.quietCancel != nil {
		st.quietCancel()
		st.quietCancel = nil
	}

	st.debounceCancel = s.clock.AfterFunc(s.cfg.CatchUpDebounce, func() {
		s.dispatchCatchUpTimer(threadID, TriggerTurnDebounce)
	})
	st.quietCancel = s.clock.AfterFunc(s.cfg.CatchUpQuiet, func() {
		s.dispatchCatchUpTimer(threadID, TriggerQuietTimeout)
	})
}

// OnThreadActivity notifies the catch-up scheduler of non-turn activity in threadID (messages,
// comments, decisions, build jobs, manual edits) and resets the 15 min quiet timer.
func (s *Service) OnThreadActivity(threadID string) {
	threadID = strings.TrimSpace(threadID)
	if threadID == "" {
		return
	}

	s.catchUpMu.Lock()
	defer s.catchUpMu.Unlock()
	if s.closed {
		return
	}
	st := s.ensureThreadStateLocked(threadID)
	st.dirty = true
	if st.quietCancel != nil {
		st.quietCancel()
		st.quietCancel = nil
	}
	st.quietCancel = s.clock.AfterFunc(s.cfg.CatchUpQuiet, func() {
		s.dispatchCatchUpTimer(threadID, TriggerQuietTimeout)
	})
}

// HandleCommittedEvents is a store.OnCommit hook that automatically drives catch-up scheduling
// from committed thread stream events (`turn.ended` -> 60 s debounce; other thread activity -> 15 min quiet).
func (s *Service) HandleCommittedEvents(events []store.CommittedEvent) {
	for _, ev := range events {
		if !strings.HasPrefix(ev.Topic, "thread:") {
			continue
		}
		threadID := strings.TrimPrefix(ev.Topic, "thread:")
		if threadID == "" {
			continue
		}
		switch ev.Type {
		case "turn.ended":
			s.OnTurnCompleted(threadID)
		case "message.added", "comment.added", "decision.pinned", "build.job.completed", "build.job.failed":
			s.OnThreadActivity(threadID)
		}
	}
}

func (s *Service) ensureThreadStateLocked(threadID string) *threadCatchUpState {
	st, ok := s.catchUp[threadID]
	if !ok {
		st = &threadCatchUpState{}
		s.catchUp[threadID] = st
	}
	return st
}

func (s *Service) dispatchCatchUpTimer(threadID string, trigger CatchUpTrigger) {
	s.catchUpMu.Lock()
	if s.closed {
		s.catchUpMu.Unlock()
		return
	}
	st, ok := s.catchUp[threadID]
	if !ok {
		s.catchUpMu.Unlock()
		return
	}
	switch trigger {
	case TriggerTurnDebounce:
		st.debounceCancel = nil
	case TriggerQuietTimeout:
		st.quietCancel = nil
	}
	// If already clean (for example, 60 s debounce already refreshed the card and no new activity arrived),
	// quiet timer is a clean no-op.
	if !st.dirty {
		s.catchUpMu.Unlock()
		return
	}
	if st.running {
		st.rerunNeeded = true
		st.lastTrigger = trigger
		s.catchUpMu.Unlock()
		return
	}
	st.running = true
	st.dirty = false
	st.deferredByGate = false
	st.lastTrigger = trigger
	s.bgWG.Add(1)
	s.catchUpMu.Unlock()

	go func() {
		defer s.bgWG.Done()
		s.runCatchUpWorker(threadID, trigger)
	}()
}

func (s *Service) runCatchUpWorker(threadID string, initialTrigger CatchUpTrigger) {
	trigger := initialTrigger
	for {
		epochBefore := s.gateEpoch.Load()
		_, err := s.RunCatchUpCard(s.baseCtx, threadID, trigger, RunOptions{WaitForGate: false})
		if err != nil && !errors.Is(err, ErrPrivateThread) && !errors.Is(err, ErrNotFound) {
			s.logger.Debug("background catch-up card run did not update card",
				"thread_id", threadID,
				"trigger", string(trigger),
				"err", err,
			)
		}

		s.catchUpMu.Lock()
		st, ok := s.catchUp[threadID]
		if !ok || s.closed {
			s.catchUpMu.Unlock()
			return
		}
		if err != nil && isGateBlockError(err) {
			// If NotifyGateChanged fired while this attempt was returning, retry immediately
			// instead of parking and losing the wakeup.
			if s.gateEpoch.Load() != epochBefore {
				st.dirty = false
				st.deferredByGate = false
				s.catchUpMu.Unlock()
				continue
			}
			// Retain dirty state so when the guard/window clears we can refresh.
			st.dirty = true
			st.deferredByGate = true
			st.running = false
			st.rerunNeeded = false
			s.catchUpMu.Unlock()
			return
		}
		if st.rerunNeeded {
			st.rerunNeeded = false
			st.dirty = false
			trigger = st.lastTrigger
			s.catchUpMu.Unlock()
			continue
		}
		st.running = false
		s.catchUpMu.Unlock()
		return
	}
}

// RunCatchUpCard executes one `catchup_card` reporter run for a shared thread, validates the
// strict JSON draft (retrying once on schema invalid), persists the updated CatchUpCard and
// `catchup.updated` stream event, and updates `thread.catch_up_card_id = "cuc_<evSeq>"` (ADR 0120).
//
// If both schema attempts fail, the previous valid CatchUpCard is left completely untouched.
func (s *Service) RunCatchUpCard(
	ctx context.Context,
	threadID string,
	trigger CatchUpTrigger,
	opts RunOptions,
) (CatchUpCardRecord, error) {
	threadID = strings.TrimSpace(threadID)
	if threadID == "" {
		return CatchUpCardRecord{}, errInvalidArgument("thread_id is required")
	}
	if trigger == "" {
		trigger = TriggerManual
	}

	tmpl, err := s.templates.Get(KindCatchUpCard, s.cfg.TokenCaps[KindCatchUpCard])
	if err != nil {
		return CatchUpCardRecord{}, err
	}

	in, err := s.builder.BuildCatchUpInput(ctx, threadID, tmpl.InputTokenBudget, s.clock.Now())
	if err != nil {
		return CatchUpCardRecord{}, err
	}

	execRes, err := s.executeReportRun(ctx, in, opts)
	if err != nil {
		return CatchUpCardRecord{}, err
	}

	nowMs := s.clock.Now().UTC().UnixMilli()
	reportID := "rpt_" + ulid.Make().String()
	topic := "thread:" + threadID

	var saved CatchUpCardRecord
	err = s.store.Tx(ctx, func(w *store.Writer) error {
		tr, found, err := queryThreadMeta(ctx, w, threadID)
		if err != nil {
			return err
		}
		if !found {
			return errNotFound("thread")
		}
		if !strings.EqualFold(tr.visibility, "shared") {
			return errPrivateThread()
		}

		curCard, err := loadCatchUpCardFromStore(ctx, w, tr.id, tr.catchUpCardID)
		if err != nil {
			return err
		}
		var curVersion int64
		if curCard != nil {
			curVersion = curCard.GetVersion()
		}

		coversSeq := in.CoversUpToSeq
		if tr.lastSeq > coversSeq {
			coversSeq = tr.lastSeq
		}
		nextVersion := curVersion + 1

		protoCard := &v1.CatchUpCard{
			ThreadId:      threadID,
			Text:          execRes.Draft.RenderedText,
			UpdatedAt:     nowMs,
			UpdatedBy:     ReporterActorID,
			Version:       nextVersion,
			CoversUpToSeq: coversSeq,
		}
		rawEv, err := stream.EncodePayload("catchup.updated", &v1.CatchUpPayload{
			Card: protoCard,
		}, execRes.RunID)
		if err != nil {
			return fmt.Errorf("reports: encode catchup.updated: %w", err)
		}
		evSeq, err := w.AppendEvent(ctx, topic, "catchup.updated", rawEv)
		if err != nil {
			return fmt.Errorf("reports: append catchup.updated: %w", err)
		}

		cardRef := fmt.Sprintf("cuc_%d", evSeq)
		if _, err := w.ExecContext(ctx,
			`UPDATE thread SET catch_up_card_id = ?, last_seq = ?, updated_at = ? WHERE id = ?`,
			cardRef, evSeq, nowMs, threadID,
		); err != nil {
			return fmt.Errorf("reports: update thread catch_up_card_id: %w", err)
		}

		env := StoredReportEnvelope{
			SchemaID:        execRes.Draft.SchemaID,
			TemplateVersion: execRes.Template.Version,
			Version:         nextVersion,
			CoversUpToSeq:   coversSeq,
			UpdatedAt:       nowMs,
			UpdatedBy:       ReporterActorID,
			Structured:      execRes.Draft.CanonicalJSON,
			RenderedText:    execRes.Draft.RenderedText,
			Attempts:        execRes.Attempts,
		}
		envJSON, err := json.Marshal(env)
		if err != nil {
			return fmt.Errorf("reports: marshal catchup report envelope: %w", err)
		}
		if _, err := w.ExecContext(ctx,
			`INSERT INTO report (id, kind, scope, day, state, body, run_id) VALUES (?, ?, ?, ?, ?, ?, ?)`,
			reportID, string(KindCatchUpCard), topic, in.Day, string(StateReady), string(envJSON), execRes.RunID,
		); err != nil {
			return fmt.Errorf("reports: insert catchup_card report: %w", err)
		}

		if err := s.recordAuditTx(ctx, w, AuditEvent{
			Actor:  SystemActorID,
			Action: "catchup.updated",
			Target: threadID,
			Details: map[string]any{
				"report_id":        reportID,
				"run_id":           execRes.RunID,
				"trigger":          string(trigger),
				"version":          nextVersion,
				"covers_up_to_seq": coversSeq,
				"attempts":         execRes.Attempts,
			},
		}); err != nil {
			return err
		}

		draftCopy := *execRes.Draft.CatchUp
		saved = CatchUpCardRecord{
			ThreadID:      threadID,
			Text:          protoCard.GetText(),
			CoversUpToSeq: coversSeq,
			Version:       nextVersion,
			UpdatedAt:     nowMs,
			UpdatedBy:     ReporterActorID,
			RunID:         execRes.RunID,
			ReportID:      reportID,
			Structured:    &draftCopy,
		}
		return nil
	})
	if err != nil {
		return CatchUpCardRecord{}, err
	}
	return saved, nil
}

// GetCatchUpCard returns the latest CatchUpCard for threadID (with structured fields when present).
// Private threads are strictly creator-only for every role (Dev Plan §0.2 item 22).
func (s *Service) GetCatchUpCard(ctx context.Context, actorID, threadID string) (CatchUpCardRecord, error) {
	actorID = strings.TrimSpace(actorID)
	threadID = strings.TrimSpace(threadID)
	if threadID == "" {
		return CatchUpCardRecord{}, errInvalidArgument("thread_id is required")
	}

	var (
		tr    threadMetaRow
		found bool
		card  *v1.CatchUpCard
		rec   CatchUpCardRecord
	)
	err := s.store.Read(ctx, func(r *store.Reader) error {
		var err error
		tr, found, err = queryThreadMeta(ctx, r, threadID)
		if err != nil || !found {
			return err
		}
		// Private-thread hard invariant FIRST (even owner/super_admin cannot read another user's private thread).
		if strings.EqualFold(tr.visibility, "private") && (actorID == "" || actorID != tr.creatorID) {
			return errPrivateThread()
		}
		if strings.EqualFold(tr.visibility, "shared") && s.deps.Authorizer != nil && actorID != "" {
			allowed, aerr := s.deps.Authorizer.CanAccessSharedThread(ctx, actorID, tr.projectID, tr.id, false)
			if aerr != nil {
				return aerr
			}
			if !allowed {
				return &Error{Code: connect.CodePermissionDenied, Reason: api.ReasonRole, Message: "caller may not access thread"}
			}
		}

		card, err = loadCatchUpCardFromStore(ctx, r, tr.id, tr.catchUpCardID)
		if err != nil {
			return err
		}
		if card == nil {
			rec = CatchUpCardRecord{ThreadID: threadID, Version: 0}
			return nil
		}
		rec = CatchUpCardRecord{
			ThreadID:      card.GetThreadId(),
			Text:          card.GetText(),
			CoversUpToSeq: card.GetCoversUpToSeq(),
			Version:       card.GetVersion(),
			UpdatedAt:     card.GetUpdatedAt(),
			UpdatedBy:     card.GetUpdatedBy(),
		}

		// Enrich with structured fields from the latest matching ready catchup_card report row if present.
		var rptID, body, runID sql.NullString
		qerr := r.QueryRowContext(ctx, `
			SELECT id, body, COALESCE(run_id, '')
			FROM report
			WHERE kind = ? AND scope = ? AND state = ?
			ORDER BY rowid DESC
			LIMIT 1`, string(KindCatchUpCard), "thread:"+threadID, string(StateReady),
		).Scan(&rptID, &body, &runID)
		if qerr == nil && body.String != "" {
			var env StoredReportEnvelope
			if json.Unmarshal([]byte(body.String), &env) == nil && env.Version == rec.Version {
				rec.ReportID = rptID.String
				rec.RunID = runID.String
				if len(env.Structured) > 0 {
					var structured CatchUpDraft
					if json.Unmarshal(env.Structured, &structured) == nil {
						rec.Structured = &structured
					}
				}
			}
		}
		return nil
	})
	if err != nil {
		return CatchUpCardRecord{}, err
	}
	if !found {
		return CatchUpCardRecord{}, errNotFound("thread")
	}
	return rec, nil
}

// EditCatchUpCard manually edits a thread's CatchUpCard with optimistic concurrency locking on
// ExpectedVersion (`aborted/version_conflict` carrying the current `guildhall.v1.CatchUpCard` on mismatch).
func (s *Service) EditCatchUpCard(ctx context.Context, in EditCatchUpCardInput) (CatchUpCardRecord, error) {
	threadID := strings.TrimSpace(in.ThreadID)
	actorID := strings.TrimSpace(in.ActorID)
	if threadID == "" {
		return CatchUpCardRecord{}, errInvalidArgument("thread_id is required")
	}
	if actorID == "" {
		return CatchUpCardRecord{}, errInvalidArgument("actor_id is required")
	}
	if len(in.Text) > s.cfg.MaxTextBytes {
		return CatchUpCardRecord{}, errBodyTooLarge(s.cfg.MaxTextBytes)
	}

	nowMs := s.clock.Now().UTC().UnixMilli()
	topic := "thread:" + threadID
	scrubbedText := s.filter.FilterText(in.Text)

	var saved CatchUpCardRecord
	err := s.store.Tx(ctx, func(w *store.Writer) error {
		tr, found, err := queryThreadMeta(ctx, w, threadID)
		if err != nil {
			return err
		}
		if !found {
			return errNotFound("thread")
		}
		// Private-thread hard invariant FIRST.
		if strings.EqualFold(tr.visibility, "private") && actorID != tr.creatorID {
			return errPrivateThread()
		}
		if strings.EqualFold(tr.visibility, "shared") && s.deps.Authorizer != nil {
			allowed, aerr := s.deps.Authorizer.CanAccessSharedThread(ctx, actorID, tr.projectID, tr.id, true)
			if aerr != nil {
				return aerr
			}
			if !allowed {
				return &Error{Code: connect.CodePermissionDenied, Reason: api.ReasonRole, Message: "caller may not edit catch-up card"}
			}
		}
		if strings.EqualFold(strings.TrimSpace(tr.status), "archived") {
			return errInvalidArgument("archived threads are read-only")
		}

		curCard, err := loadCatchUpCardFromStore(ctx, w, tr.id, tr.catchUpCardID)
		if err != nil {
			return err
		}
		var curVersion int64
		if curCard != nil {
			curVersion = curCard.GetVersion()
		} else {
			curCard = &v1.CatchUpCard{ThreadId: threadID, Version: 0}
		}
		if in.ExpectedVersion != curVersion {
			return errVersionConflict(
				fmt.Sprintf("catch-up card version conflict: expected %d, current %d", in.ExpectedVersion, curVersion),
				"guildhall.v1.CatchUpCard",
				curCard,
			)
		}

		nextVersion := curVersion + 1
		protoCard := &v1.CatchUpCard{
			ThreadId:      threadID,
			Text:          scrubbedText,
			UpdatedAt:     nowMs,
			UpdatedBy:     actorID,
			Version:       nextVersion,
			CoversUpToSeq: tr.lastSeq,
		}
		rawEv, err := stream.EncodePayload("catchup.updated", &v1.CatchUpPayload{
			Card: protoCard,
		}, in.IdempotencyKey)
		if err != nil {
			return fmt.Errorf("reports: encode catchup.updated: %w", err)
		}
		evSeq, err := w.AppendEvent(ctx, topic, "catchup.updated", rawEv)
		if err != nil {
			return fmt.Errorf("reports: append catchup.updated: %w", err)
		}

		cardRef := fmt.Sprintf("cuc_%d", evSeq)
		if _, err := w.ExecContext(ctx,
			`UPDATE thread SET catch_up_card_id = ?, last_seq = ?, updated_at = ? WHERE id = ?`,
			cardRef, evSeq, nowMs, threadID,
		); err != nil {
			return fmt.Errorf("reports: update thread catch_up_card_id: %w", err)
		}

		if err := s.recordAuditTx(ctx, w, AuditEvent{
			Actor:  actorID,
			Action: "catchup.edited",
			Target: threadID,
			Details: map[string]any{
				"version":          nextVersion,
				"expected_version": in.ExpectedVersion,
				"covers_up_to_seq": tr.lastSeq,
			},
		}); err != nil {
			return err
		}

		saved = CatchUpCardRecord{
			ThreadID:      threadID,
			Text:          scrubbedText,
			CoversUpToSeq: tr.lastSeq,
			Version:       nextVersion,
			UpdatedAt:     nowMs,
			UpdatedBy:     actorID,
		}
		return nil
	})
	if err != nil {
		return CatchUpCardRecord{}, err
	}
	return saved, nil
}

// loadCatchUpCardFromStore mirrors internal/relay's O(1) lookup via thread.catch_up_card_id
// ("cuc_<event_seq>") with fallback to the latest `catchup.updated` event on `thread:<id>` (ADR 0120).
func loadCatchUpCardFromStore(ctx context.Context, q queryRower, threadID, catchUpCardID string) (*v1.CatchUpCard, error) {
	topic := "thread:" + threadID
	var (
		seq     int64
		evType  string
		payload []byte
		at      int64
		found   bool
	)
	if strings.HasPrefix(catchUpCardID, "cuc_") {
		if cardSeq, err := strconv.ParseInt(strings.TrimPrefix(catchUpCardID, "cuc_"), 10, 64); err == nil && cardSeq > 0 {
			err := q.QueryRowContext(ctx,
				`SELECT seq, type, payload, at FROM event WHERE topic = ? AND seq = ?`,
				topic, cardSeq,
			).Scan(&seq, &evType, &payload, &at)
			if err == nil {
				found = true
			} else if !errors.Is(err, sql.ErrNoRows) {
				return nil, fmt.Errorf("reports: read catchup card %s/%d: %w", threadID, cardSeq, err)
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
			return nil, fmt.Errorf("reports: query latest catchup card for %s: %w", threadID, err)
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
