package reports

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/oklog/ulid/v2"

	"github.com/CodeByVoid/guildhall/backend/internal/feishu"
	"github.com/CodeByVoid/guildhall/backend/internal/limits"
	"github.com/CodeByVoid/guildhall/backend/internal/outbox"
	"github.com/CodeByVoid/guildhall/backend/internal/store"
)

// Service orchestrates Guild Hall's control-plane reporter pipeline:
// prompt templates, deterministic SQLite input builder, profile-capped & guard-gated Hermes
// `reporter` execution with single schema-invalid retry, debounced/quiet catch-up cards,
// P1 18:00 evening handoff thread notes, and WP-201 project/team report hooks.
type Service struct {
	cfg          Config
	deps         Deps
	store        *store.Store
	clock        Clock
	logger       *slog.Logger
	metrics      Metrics
	filter       *feishu.OutputFilter
	templates    *TemplateRegistry
	builder      *InputBuilder
	gate         *runGate
	effectiveCap int
	gateEpoch    atomic.Uint64

	baseCtx    context.Context
	baseCancel context.CancelFunc

	catchUpMu sync.Mutex
	catchUp   map[string]*threadCatchUpState

	handoffMu     sync.Mutex
	handoffCancel func()

	bgWG   sync.WaitGroup
	closed bool
}

// New constructs a reports Service. All concurrency caps come strictly from cfg.Caps (`limits.Caps`).
func New(cfg Config, deps Deps) (*Service, error) {
	if deps.Store == nil {
		return nil, fmt.Errorf("%w: store is required", ErrInvalidArgument)
	}
	logger := deps.Logger
	if logger == nil {
		logger = slog.New(slog.DiscardHandler)
	}
	cfg, effectiveCap := cfg.withDefaults(logger)

	var (
		templates *TemplateRegistry
		err       error
	)
	if strings.TrimSpace(cfg.PromptsDir) != "" {
		templates, err = LoadTemplatesFromDir(cfg.PromptsDir)
		if err != nil {
			return nil, err
		}
	} else {
		templates = DefaultTemplates()
	}

	clock := deps.Clock
	if clock == nil {
		clock = realClock{now: deps.Now}
	}
	metrics := deps.Metrics
	if metrics == nil {
		metrics = NopMetrics{}
	}
	filter := deps.OutputFilter
	if filter == nil {
		filter = feishu.NewOutputFilter(nil)
	}

	baseCtx, baseCancel := context.WithCancel(context.Background())

	return &Service{
		cfg:          cfg,
		deps:         deps,
		store:        deps.Store,
		clock:        clock,
		logger:       logger,
		metrics:      metrics,
		filter:       filter,
		templates:    templates,
		builder:      NewInputBuilder(deps.Store, filter, cfg.Location),
		gate:         newRunGate(effectiveCap),
		effectiveCap: effectiveCap,
		baseCtx:      baseCtx,
		baseCancel:   baseCancel,
		catchUp:      make(map[string]*threadCatchUpState),
	}, nil
}

// Caps returns the immutable hub profile limits struct active for this Service.
func (s *Service) Caps() limits.Caps { return s.cfg.Caps }

// EffectiveConcurrencyCap returns the active concurrent reporter run limit (<= Caps.ReporterRuns()).
func (s *Service) EffectiveConcurrencyCap() int { return s.effectiveCap }

// ActiveRunCount returns the number of currently executing reporter runs.
func (s *Service) ActiveRunCount() int { return s.gate.activeCount() }

// PeakRunCount returns the maximum concurrent reporter runs observed since start (useful in tests/metrics).
func (s *Service) PeakRunCount() int { return s.gate.peakCount() }

// Templates returns the active prompt TemplateRegistry.
func (s *Service) Templates() *TemplateRegistry { return s.templates }

// NotifyGateChanged wakes any paused reporter runs (for example, when memory guard returns to Normal,
// exclusive window closes, or waiting member turns drain) and retries catch-up runs deferred by gate.
func (s *Service) NotifyGateChanged() {
	s.gateEpoch.Add(1)
	s.gate.broadcast()

	// Re-dispatch catch-up threads that were deferred by memory guard / exclusive window.
	if err, _ := s.checkStartConditions(s.baseCtx, ""); err != nil {
		return
	}
	var toWake []struct {
		threadID string
		trigger  CatchUpTrigger
	}
	s.catchUpMu.Lock()
	if !s.closed {
		for tid, st := range s.catchUp {
			if st.deferredByGate && st.dirty && !st.running {
				st.deferredByGate = false
				st.running = true
				st.dirty = false
				s.bgWG.Add(1)
				toWake = append(toWake, struct {
					threadID string
					trigger  CatchUpTrigger
				}{threadID: tid, trigger: st.lastTrigger})
			}
		}
	}
	s.catchUpMu.Unlock()

	for _, item := range toWake {
		go func(tid string, trig CatchUpTrigger) {
			defer s.bgWG.Done()
			s.runCatchUpWorker(tid, trig)
		}(item.threadID, item.trigger)
	}
}

// WaitIdle blocks until all background catch-up and scheduled handoff goroutines finish or ctx expires.
func (s *Service) WaitIdle(ctx context.Context) error {
	done := make(chan struct{})
	go func() {
		s.bgWG.Wait()
		close(done)
	}()
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// Close cancels all pending timers, closes the concurrency gate, and waits for background runs to finish.
func (s *Service) Close() error {
	s.catchUpMu.Lock()
	s.closed = true
	for _, st := range s.catchUp {
		if st.debounceCancel != nil {
			st.debounceCancel()
			st.debounceCancel = nil
		}
		if st.quietCancel != nil {
			st.quietCancel()
			st.quietCancel = nil
		}
	}
	s.catchUpMu.Unlock()

	s.handoffMu.Lock()
	if s.handoffCancel != nil {
		s.handoffCancel()
		s.handoffCancel = nil
	}
	s.handoffMu.Unlock()

	s.baseCancel()
	s.gate.close()
	s.bgWG.Wait()
	return nil
}

// RunProjectReport executes a project- or team-scoped report (`morning_brief`, `daily_summary`,
// `weekly_summary` — WP-201 hooks) using the unified deterministic-input, strict-schema,
// single-retry, outbox-published reporter pipeline. Private threads are strictly excluded.
func (s *Service) RunProjectReport(
	ctx context.Context,
	kind ReportKind,
	projectID, fromDay, toDay string,
	opts RunOptions,
) (ReportRecord, error) {
	switch kind {
	case KindMorningBrief, KindDailySummary, KindWeeklySummary:
	default:
		return ReportRecord{}, errInvalidArgument(fmt.Sprintf("kind %q is not a project/team report kind", kind))
	}

	tmpl, err := s.templates.Get(kind, s.cfg.TokenCaps[kind])
	if err != nil {
		return ReportRecord{}, err
	}
	in, err := s.builder.BuildProjectReportInput(ctx, kind, projectID, fromDay, toDay, tmpl.InputTokenBudget)
	if err != nil {
		return ReportRecord{}, err
	}

	execRes, err := s.executeReportRun(ctx, in, opts)
	if err != nil {
		return ReportRecord{}, err
	}

	nowMs := s.clock.Now().UTC().UnixMilli()
	reportID := "rpt_" + ulid.Make().String()
	env := StoredReportEnvelope{
		SchemaID:        execRes.Draft.SchemaID,
		TemplateVersion: execRes.Template.Version,
		UpdatedAt:       nowMs,
		UpdatedBy:       ReporterActorID,
		Structured:      execRes.Draft.CanonicalJSON,
		RenderedText:    execRes.Draft.RenderedText,
		Attempts:        execRes.Attempts,
	}
	envJSON, err := json.Marshal(env)
	if err != nil {
		return ReportRecord{}, fmt.Errorf("reports: marshal %s envelope: %w", kind, err)
	}

	chatID := firstNonEmpty(in.FeishuGroupID, s.cfg.DefaultFeishuChatID)
	err = s.store.Tx(ctx, func(w *store.Writer) error {
		if _, err := w.ExecContext(ctx,
			`INSERT INTO report (id, kind, scope, day, state, body, run_id) VALUES (?, ?, ?, ?, ?, ?, ?)`,
			reportID, string(kind), in.Scope, in.Day, string(StateReady), string(envJSON), execRes.RunID,
		); err != nil {
			return fmt.Errorf("reports: insert %s report: %w", kind, err)
		}

		var outboxID string
		if s.deps.Outbox != nil && chatID != "" {
			feishuPayload, merr := json.Marshal(feishu.OutboxMessagePayload{
				ReceiveIDType: "chat_id",
				ReceiveID:     chatID,
				MsgType:       "text",
				Text:          s.filter.FilterText(execRes.Draft.RenderedText),
			})
			if merr != nil {
				return fmt.Errorf("reports: marshal %s outbox payload: %w", kind, merr)
			}
			idemKey := fmt.Sprintf("%s:%s:%s", kind, in.Scope, in.Day)
			if opts.Force {
				idemKey += ":" + reportID
			}
			se, perr := s.deps.Outbox.PlanTx(ctx, w, outbox.PlanRequest{
				OriginKind:  "report",
				OriginID:    reportID,
				InitiatorID: SystemActorID,
				Kind:        outbox.KindFeishuMessagePost,
				Target:      "chat:" + chatID,
				IdemKey:     idemKey,
				Payload:     feishuPayload,
				Notice:      true,
			})
			if perr != nil {
				return fmt.Errorf("reports: plan %s outbox intent: %w", kind, perr)
			}
			outboxID = se.ID
		}

		return s.recordAuditTx(ctx, w, AuditEvent{
			Actor:  SystemActorID,
			Action: "report.published",
			Target: reportID,
			Details: map[string]any{
				"kind":       string(kind),
				"scope":      in.Scope,
				"project_id": in.ProjectID,
				"day":        in.Day,
				"run_id":     execRes.RunID,
				"outbox_id":  outboxID,
				"attempts":   execRes.Attempts,
			},
		})
	})
	if err != nil {
		return ReportRecord{}, err
	}

	return ReportRecord{
		ID:          reportID,
		Kind:        kind,
		Scope:       in.Scope,
		Day:         in.Day,
		State:       StateReady,
		Body:        string(envJSON),
		Markdown:    execRes.Draft.RenderedText,
		RunID:       execRes.RunID,
		GeneratedAt: nowMs,
	}, nil
}

// GetReport fetches the latest report matching (kind, scope, day).
func (s *Service) GetReport(ctx context.Context, kind ReportKind, scope, day string) (ReportRecord, error) {
	var (
		rec   ReportRecord
		k, st string
		runID sql.NullString
		found bool
	)
	err := s.store.Read(ctx, func(r *store.Reader) error {
		err := r.QueryRowContext(ctx, `
			SELECT id, kind, COALESCE(scope, ''), COALESCE(day, ''), COALESCE(state, ''), COALESCE(body, ''), run_id
			FROM report
			WHERE kind = ? AND COALESCE(scope, '') = ? AND COALESCE(day, '') = ?
			ORDER BY rowid DESC
			LIMIT 1`, string(kind), scope, day,
		).Scan(&rec.ID, &k, &rec.Scope, &rec.Day, &st, &rec.Body, &runID)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("reports: get report: %w", err)
		}
		found = true
		rec.Kind = ReportKind(k)
		rec.State = ReportState(st)
		rec.RunID = runID.String
		populateReportEnvelopeFields(&rec)
		return nil
	})
	if err != nil {
		return ReportRecord{}, err
	}
	if !found {
		return ReportRecord{}, errNotFound("report")
	}
	return rec, nil
}

// ListReports returns persisted report rows filtered by optional kind and scope, newest first.
func (s *Service) ListReports(ctx context.Context, kind ReportKind, scope string, limit int) ([]ReportRecord, error) {
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	var out []ReportRecord
	err := s.store.Read(ctx, func(r *store.Reader) error {
		q := `SELECT id, kind, COALESCE(scope, ''), COALESCE(day, ''), COALESCE(state, ''), COALESCE(body, ''), run_id
		      FROM report WHERE 1=1`
		var args []any
		if kind != "" {
			q += ` AND kind = ?`
			args = append(args, string(kind))
		}
		if scope != "" {
			q += ` AND scope = ?`
			args = append(args, scope)
		}
		q += ` ORDER BY rowid DESC LIMIT ?`
		args = append(args, limit)

		rows, err := r.QueryContext(ctx, q, args...)
		if err != nil {
			return fmt.Errorf("reports: list reports: %w", err)
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			var rec ReportRecord
			var k, st string
			var runID sql.NullString
			if err := rows.Scan(&rec.ID, &k, &rec.Scope, &rec.Day, &st, &rec.Body, &runID); err != nil {
				return err
			}
			rec.Kind = ReportKind(k)
			rec.State = ReportState(st)
			rec.RunID = runID.String
			populateReportEnvelopeFields(&rec)
			out = append(out, rec)
		}
		return rows.Err()
	})
	return out, err
}

func populateReportEnvelopeFields(rec *ReportRecord) {
	if rec == nil || rec.Body == "" {
		return
	}
	var env StoredReportEnvelope
	if json.Unmarshal([]byte(rec.Body), &env) == nil {
		if env.RenderedText != "" {
			rec.Markdown = env.RenderedText
		}
		if env.UpdatedAt > 0 {
			rec.GeneratedAt = env.UpdatedAt
		}
		return
	}
	if rec.Markdown == "" {
		rec.Markdown = rec.Body
	}
}
