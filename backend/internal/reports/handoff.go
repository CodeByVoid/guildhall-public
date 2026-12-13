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

	v1 "github.com/CodeByVoid/guildhall/backend/gen/guildhall/v1"
	"github.com/CodeByVoid/guildhall/backend/internal/feishu"
	"github.com/CodeByVoid/guildhall/backend/internal/outbox"
	"github.com/CodeByVoid/guildhall/backend/internal/scheduler"
	"github.com/CodeByVoid/guildhall/backend/internal/store"
	"github.com/CodeByVoid/guildhall/backend/internal/stream"
)

// EveningHandoffHandler returns a scheduler.Handler wired directly onto `scheduler.JobReport1800`
// (18:00 hub local time on workdays, Master Plan C20, Part 16.1, WP-129).
func (s *Service) EveningHandoffHandler() scheduler.Handler {
	return func(ctx context.Context, rc scheduler.RunContext) error {
		at := rc.DueAt
		if at.IsZero() {
			at = s.clock.Now()
		}
		res, err := s.RunEveningHandoff(ctx, at, RunOptions{
			WaitForGate: !rc.Manual,
			DueAt:       at.UTC().UnixMilli(),
			Force:       rc.Manual,
		})
		if err != nil {
			return err
		}
		for _, item := range res.Items {
			if item.Err != nil {
				return item.Err
			}
		}
		return nil
	}
}

// StartEveningHandoffSchedule arms an internal 18:00 hub-local-time timer driven by the
// injectable Clock (useful standalone when internal/scheduler is not driving JobReport1800).
// Missed past 18:00 slots are never auto-caught up (Dev Plan §16.10).
func (s *Service) StartEveningHandoffSchedule(ctx context.Context) {
	s.scheduleNextEveningHandoff(ctx)
}

func (s *Service) scheduleNextEveningHandoff(ctx context.Context) {
	s.handoffMu.Lock()
	defer s.handoffMu.Unlock()
	if s.closed || ctx.Err() != nil {
		return
	}
	if s.handoffCancel != nil {
		s.handoffCancel()
		s.handoffCancel = nil
	}
	now := s.clock.Now().In(s.cfg.Location)
	nextAt := s.nextEveningHandoffTime(now)
	delay := nextAt.Sub(now)
	if delay < 0 {
		delay = 0
	}
	s.handoffCancel = s.clock.AfterFunc(delay, func() {
		s.bgWG.Add(1)
		go func() {
			defer s.bgWG.Done()
			_, _ = s.RunEveningHandoff(ctx, nextAt, RunOptions{
				WaitForGate: false,
				DueAt:       nextAt.UTC().UnixMilli(),
			})
			// Schedule the next day's 18:00 slot (strictly in the future).
			s.scheduleNextEveningHandoff(ctx)
		}()
	})
}

func (s *Service) nextEveningHandoffTime(nowLocal time.Time) time.Time {
	cand := time.Date(
		nowLocal.Year(), nowLocal.Month(), nowLocal.Day(),
		s.cfg.EveningHandoffHour, s.cfg.EveningHandoffMinute, 0, 0,
		s.cfg.Location,
	)
	if !cand.After(nowLocal) {
		cand = cand.AddDate(0, 0, 1)
	}
	if !s.cfg.EveningHandoffAllDays {
		for cand.Weekday() == time.Saturday || cand.Weekday() == time.Sunday {
			cand = cand.AddDate(0, 0, 1)
		}
	}
	return cand
}

// RunEveningHandoff executes the P1 18:00 evening handoff thread note across all active shared
// threads that had activity on `at`'s calendar day in hub local time.
//
// Invariants enforced:
//   - Explicitly generates a P1 **thread note** (`note_kind = "thread_note"`), distinct from WP-183
//     member handover checklists.
//   - Private threads are strictly omitted (never queried, never passed to reporter, never published).
//   - Stores each validated note in table `report` (`kind = 'evening_handoff'`), posts the thread
//     note into the thread timeline, and plans Feishu delivery through the outbox port atomically.
func (s *Service) RunEveningHandoff(ctx context.Context, at time.Time, opts RunOptions) (EveningHandoffBatchResult, error) {
	if at.IsZero() {
		at = s.clock.Now()
	}
	localAt := at.In(s.cfg.Location)
	day := localAt.Format("2006-01-02")

	batch := EveningHandoffBatchResult{
		Day:       day,
		Triggered: at.UTC().UnixMilli(),
	}

	// Pre-check hub-level P13 kill switch before enumerating work.
	if s.deps.KillSwitch != nil && s.deps.KillSwitch(ctx, "") {
		err := errKillSwitch("all")
		s.metrics.IncRun(KindEveningHandoff, ResultBlocked)
		s.recordAuditStandalone(ctx, AuditEvent{
			Actor:  SystemActorID,
			Action: "report.blocked",
			Target: "evening_handoff:" + day,
			Details: map[string]any{
				"kind":   string(KindEveningHandoff),
				"day":    day,
				"reason": err.Error(),
			},
		})
		return batch, err
	}

	candidates, err := s.builder.ListActiveSharedThreadsForDay(ctx, day)
	if err != nil {
		return batch, err
	}

	tmpl, err := s.templates.Get(KindEveningHandoff, s.cfg.TokenCaps[KindEveningHandoff])
	if err != nil {
		return batch, err
	}

	batch.Items = make([]EveningHandoffItemResult, 0, len(candidates))
	for _, cand := range candidates {
		// Defense-in-depth private thread exclusion check.
		if !strings.EqualFold(cand.Visibility, "shared") {
			continue
		}
		item := s.runEveningHandoffForThread(ctx, cand, day, tmpl.InputTokenBudget, opts)
		batch.Items = append(batch.Items, item)
	}
	return batch, nil
}

func (s *Service) runEveningHandoffForThread(
	ctx context.Context,
	cand ActiveThreadCandidate,
	day string,
	inputTokenBudget int,
	opts RunOptions,
) EveningHandoffItemResult {
	item := EveningHandoffItemResult{
		ThreadID:  cand.ThreadID,
		ProjectID: cand.ProjectID,
	}

	scope := "thread:" + cand.ThreadID

	// C26 concurrency/ordering rule: one published evening handoff per (job, scope, day) unless forced.
	if !opts.Force {
		alreadyReady, err := s.hasReadyReport(ctx, KindEveningHandoff, scope, day)
		if err != nil {
			item.Err = err
			return item
		}
		if alreadyReady {
			item.Skipped = true
			item.SkipReason = "already_published_today"
			s.metrics.IncRun(KindEveningHandoff, ResultSkipped)
			return item
		}
	}

	in, err := s.builder.BuildEveningHandoffInput(ctx, cand.ThreadID, day, inputTokenBudget)
	if err != nil {
		item.Err = err
		return item
	}

	execRes, err := s.executeReportRun(ctx, in, opts)
	if err != nil {
		item.Err = err
		return item
	}

	nowMs := s.clock.Now().UTC().UnixMilli()
	reportID := "rpt_" + ulid.Make().String()
	msgID := "msg_" + ulid.Make().String()
	topic := "thread:" + cand.ThreadID
	draft := *execRes.Draft.EveningHandoff
	draft.NoteKind = NoteKindThreadNote

	env := StoredReportEnvelope{
		SchemaID:        execRes.Draft.SchemaID,
		TemplateVersion: execRes.Template.Version,
		NoteKind:        NoteKindThreadNote,
		UpdatedAt:       nowMs,
		UpdatedBy:       ReporterActorID,
		Structured:      execRes.Draft.CanonicalJSON,
		RenderedText:    execRes.Draft.RenderedText,
		Attempts:        execRes.Attempts,
	}
	envJSON, err := json.Marshal(env)
	if err != nil {
		item.Err = fmt.Errorf("reports: marshal evening_handoff envelope: %w", err)
		return item
	}

	chatID := firstNonEmpty(in.FeishuGroupID, s.cfg.DefaultFeishuChatID)
	var outboxID string

	err = s.store.Tx(ctx, func(w *store.Writer) error {
		// Re-verify visibility inside write transaction (defense in depth).
		tr, found, err := queryThreadMeta(ctx, w, cand.ThreadID)
		if err != nil {
			return err
		}
		if !found {
			return errNotFound("thread")
		}
		if !strings.EqualFold(tr.visibility, "shared") {
			return errPrivateThread()
		}

		// 1. Persist `report` row (`kind = 'evening_handoff'`).
		if _, err := w.ExecContext(ctx,
			`INSERT INTO report (id, kind, scope, day, state, body, run_id) VALUES (?, ?, ?, ?, ?, ?, ?)`,
			reportID, string(KindEveningHandoff), scope, day, string(StateReady), string(envJSON), execRes.RunID,
		); err != nil {
			return fmt.Errorf("reports: insert evening_handoff report: %w", err)
		}

		// 2. Post P1 evening handoff thread note into the thread timeline.
		evSeq, err := nextTopicSeqTx(ctx, w, topic)
		if err != nil {
			return err
		}
		clientMsgID := fmt.Sprintf("evening_handoff:%s:%s:%s", cand.ThreadID, day, reportID)
		if _, err := w.ExecContext(ctx, `
			INSERT INTO message (id, thread_id, seq, sender_id, client_msg_id, kind, mode, state, text, attachments, turn_id, created_at)
			VALUES (?, ?, ?, ?, ?, 'system', NULL, 'posted', ?, '[]', NULL, ?)`,
			msgID, cand.ThreadID, evSeq, SystemActorID, clientMsgID, execRes.Draft.RenderedText, nowMs,
		); err != nil {
			return fmt.Errorf("reports: insert evening_handoff thread message: %w", err)
		}

		msgProto := &v1.Message{
			Id:          msgID,
			ThreadId:    cand.ThreadID,
			Seq:         evSeq,
			SenderId:    SystemActorID,
			ClientMsgId: clientMsgID,
			Kind:        v1.MessageKind_MESSAGE_KIND_SYSTEM,
			State:       v1.MessageState_MESSAGE_STATE_POSTED,
			Text:        execRes.Draft.RenderedText,
			CreatedAt:   nowMs,
		}
		rawEv, err := stream.EncodePayload("message.added", &v1.MessagePayload{Message: msgProto}, clientMsgID)
		if err != nil {
			return fmt.Errorf("reports: encode evening_handoff message.added: %w", err)
		}
		assignedSeq, err := w.AppendEvent(ctx, topic, "message.added", rawEv)
		if err != nil {
			return fmt.Errorf("reports: append evening_handoff message.added: %w", err)
		}
		if assignedSeq != evSeq {
			if _, uerr := w.ExecContext(ctx, `UPDATE message SET seq = ? WHERE id = ?`, assignedSeq, msgID); uerr != nil {
				return fmt.Errorf("reports: align evening_handoff message seq: %w", uerr)
			}
		}
		if _, err := w.ExecContext(ctx,
			`UPDATE thread SET last_seq = ?, updated_at = ? WHERE id = ?`,
			assignedSeq, nowMs, cand.ThreadID,
		); err != nil {
			return fmt.Errorf("reports: update thread last_seq for evening_handoff: %w", err)
		}

		// 3. Plan Feishu delivery through outbox port atomically when configured & chat target exists.
		if s.deps.Outbox != nil && chatID != "" {
			feishuPayload, merr := json.Marshal(feishu.OutboxMessagePayload{
				ReceiveIDType: "chat_id",
				ReceiveID:     chatID,
				MsgType:       "text",
				Text:          s.filter.FilterText(execRes.Draft.RenderedText),
			})
			if merr != nil {
				return fmt.Errorf("reports: marshal evening_handoff outbox payload: %w", merr)
			}
			idemKey := fmt.Sprintf("evening_handoff:%s:%s", cand.ThreadID, day)
			if opts.Force {
				idemKey = fmt.Sprintf("evening_handoff:%s:%s:%s", cand.ThreadID, day, reportID)
			}
			se, perr := s.deps.Outbox.PlanTx(ctx, w, outbox.PlanRequest{
				OriginKind:  "report",
				OriginID:    reportID,
				ThreadID:    cand.ThreadID,
				InitiatorID: SystemActorID,
				Kind:        outbox.KindFeishuMessagePost,
				Target:      "chat:" + chatID,
				IdemKey:     idemKey,
				Payload:     feishuPayload,
				Notice:      true, // C19 [V6]: notice=1 so handoff posts never block interactive writes
			})
			if perr != nil {
				return fmt.Errorf("reports: plan evening_handoff outbox intent: %w", perr)
			}
			outboxID = se.ID
		}

		// 4. Audit publication inside the same transaction.
		return s.recordAuditTx(ctx, w, AuditEvent{
			Actor:  SystemActorID,
			Action: "report.published",
			Target: reportID,
			Details: map[string]any{
				"kind":       string(KindEveningHandoff),
				"note_kind":  NoteKindThreadNote,
				"thread_id":  cand.ThreadID,
				"project_id": cand.ProjectID,
				"day":        day,
				"run_id":     execRes.RunID,
				"message_id": msgID,
				"outbox_id":  outboxID,
				"attempts":   execRes.Attempts,
			},
		})
	})
	if err != nil {
		item.Err = err
		return item
	}

	item.ReportID = reportID
	item.RunID = execRes.RunID
	item.ThreadMessageID = msgID
	item.OutboxID = outboxID
	item.Draft = &draft
	item.Markdown = execRes.Draft.RenderedText
	item.Attempts = execRes.Attempts
	return item
}

func (s *Service) hasReadyReport(ctx context.Context, kind ReportKind, scope, day string) (bool, error) {
	var count int
	err := s.store.Read(ctx, func(r *store.Reader) error {
		return r.QueryRowContext(ctx,
			`SELECT COUNT(*) FROM report WHERE kind = ? AND scope = ? AND day = ? AND state = ?`,
			string(kind), scope, day, string(StateReady),
		).Scan(&count)
	})
	if err != nil {
		return false, fmt.Errorf("reports: check existing report (%s,%s,%s): %w", kind, scope, day, err)
	}
	return count > 0, nil
}

func nextTopicSeqTx(ctx context.Context, w *store.Writer, topic string) (int64, error) {
	var last int64
	err := w.QueryRowContext(ctx, `SELECT last_seq FROM topic_seq WHERE topic = ?`, topic).Scan(&last)
	if errors.Is(err, sql.ErrNoRows) {
		return 1, nil
	}
	if err != nil {
		return 0, fmt.Errorf("reports: read topic_seq for %s: %w", topic, err)
	}
	return last + 1, nil
}
