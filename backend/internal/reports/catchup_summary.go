package reports

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/oklog/ulid/v2"

	"github.com/CodeByVoid/guildhall/backend/internal/store"
)

// CatchUpSummaryInput requests an on-demand P9 catch-up summary since a member's last visit
// (Master Plan 2.1 P9, Dev Plan §22 WP-202).
// ActorID is used strictly for authorization and NEVER enters the reporter prompt or InputJSON.
type CatchUpSummaryInput struct {
	ActorID   string
	ProjectID string // optional; scopes summary to one project's shared threads
	ThreadID  string // optional; scopes summary to one shared thread (private threads refused!)
	SinceAt   time.Time
	Options   RunOptions
}

// CatchUpSummaryRecord is the persisted, schema-validated result of a P9 on-demand catch-up summary.
type CatchUpSummaryRecord struct {
	ReportID    string        `json:"report_id"`
	RunID       string        `json:"run_id"`
	Scope       string        `json:"scope"`
	Day         string        `json:"day"`
	SinceAt     int64         `json:"since_at"`
	GeneratedAt int64         `json:"generated_at"`
	Markdown    string        `json:"markdown"`
	Structured  *CatchUpDraft `json:"structured,omitempty"`
	Attempts    int           `json:"attempts"`
}

// OnDemandCatchUpInputPayload is the deterministic, sender-free, shared-only JSON passed to the
// Hermes `reporter` for P9 on-demand catch-up summaries.
type OnDemandCatchUpInputPayload struct {
	ReportKind    ReportKind          `json:"report_kind"`
	Scope         string              `json:"scope"`
	SinceAt       int64               `json:"since_at"`
	AsOf          int64               `json:"as_of"`
	ProjectID     string              `json:"project_id,omitempty"`
	ThreadID      string              `json:"thread_id,omitempty"`
	SharedThreads []ThreadInputMeta   `json:"shared_threads"`
	Messages      []MessageInputItem  `json:"messages"`
	Decisions     []DecisionInputItem `json:"decisions"`
	BuildJobs     []BuildJobInputItem `json:"build_jobs"`
	PullRequests  []PRInputItem       `json:"pull_requests"`
}

// GenerateCatchUpSummary executes an on-demand P9 Hermes `reporter` run respecting all gate.go
// guards (profile concurrency cap, memory guard, exclusive window, member-turn yield, kill switch),
// strict JSON schema validation with single retry, secret scrubbing, and strict D2 private-thread
// exclusion (Master Plan 2.1 P9, WP-202).
func (s *Service) GenerateCatchUpSummary(ctx context.Context, in CatchUpSummaryInput) (CatchUpSummaryRecord, error) {
	now := s.clock.Now()
	since := in.SinceAt
	if since.IsZero() {
		since = now.Add(-24 * time.Hour)
	}
	sinceMs := since.UTC().UnixMilli()
	nowMs := now.UTC().UnixMilli()
	day := now.In(s.cfg.Location).Format("2006-01-02")

	threadID := strings.TrimSpace(in.ThreadID)
	projectID := strings.TrimSpace(in.ProjectID)
	actorID := strings.TrimSpace(in.ActorID)

	tmpl, err := s.templates.Get(KindCatchUpSummary, s.cfg.TokenCaps[KindCatchUpSummary])
	if err != nil {
		return CatchUpSummaryRecord{}, err
	}

	var built BuiltInput
	if threadID != "" {
		// Validate thread exists and strictly refuse private threads (D2).
		if err := s.authorizeThreadScopeNotPrivate(ctx, actorID, "thread:"+threadID); err != nil {
			return CatchUpSummaryRecord{}, err
		}
		built, err = s.builder.BuildCatchUpInput(ctx, threadID, tmpl.InputTokenBudget, now)
		if err != nil {
			return CatchUpSummaryRecord{}, err
		}
		built.Kind = KindCatchUpSummary
		built.Scope = "thread:" + threadID
		built.Day = day
	} else {
		built, err = s.buildCatchUpSummaryScopeInput(ctx, projectID, sinceMs, nowMs, day)
		if err != nil {
			return CatchUpSummaryRecord{}, err
		}
	}

	execRes, err := s.executeReportRun(ctx, built, in.Options)
	if err != nil {
		return CatchUpSummaryRecord{}, err
	}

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
		return CatchUpSummaryRecord{}, fmt.Errorf("reports: marshal catchup_summary envelope: %w", err)
	}

	err = s.store.Tx(ctx, func(w *store.Writer) error {
		if _, err := w.ExecContext(ctx,
			`INSERT INTO report (id, kind, scope, day, state, body, run_id) VALUES (?, ?, ?, ?, ?, ?, ?)`,
			reportID, string(KindCatchUpSummary), built.Scope, day, string(StateReady), string(envJSON), execRes.RunID,
		); err != nil {
			return fmt.Errorf("reports: insert catchup_summary report: %w", err)
		}
		return s.recordAuditTx(ctx, w, AuditEvent{
			Actor:  firstNonEmpty(actorID, SystemActorID),
			Action: "report.catchup_summary_generated",
			Target: reportID,
			Details: map[string]any{
				"report_id": reportID,
				"run_id":    execRes.RunID,
				"scope":     built.Scope,
				"day":       day,
				"since_at":  sinceMs,
				"attempts":  execRes.Attempts,
			},
		})
	})
	if err != nil {
		return CatchUpSummaryRecord{}, err
	}

	var draftCopy *CatchUpDraft
	if execRes.Draft.CatchUp != nil {
		cp := *execRes.Draft.CatchUp
		draftCopy = &cp
	}
	return CatchUpSummaryRecord{
		ReportID:    reportID,
		RunID:       execRes.RunID,
		Scope:       built.Scope,
		Day:         day,
		SinceAt:     sinceMs,
		GeneratedAt: nowMs,
		Markdown:    execRes.Draft.RenderedText,
		Structured:  draftCopy,
		Attempts:    execRes.Attempts,
	}, nil
}

// GetCatchUpSummary fetches the latest persisted P9 on-demand catch-up summary for (scope, day).
// Refuses private thread scopes with ErrPrivateThread (D2).
func (s *Service) GetCatchUpSummary(ctx context.Context, actorID, scope, day string) (CatchUpSummaryRecord, error) {
	scope = strings.TrimSpace(scope)
	if scope == "" {
		scope = "team"
	}
	if strings.HasPrefix(scope, "thread:") {
		if err := s.authorizeThreadScopeNotPrivate(ctx, actorID, scope); err != nil {
			return CatchUpSummaryRecord{}, err
		}
	}
	normDay, err := s.normalizeDay(day)
	if err != nil {
		return CatchUpSummaryRecord{}, err
	}
	rec, err := s.GetReport(ctx, KindCatchUpSummary, scope, normDay)
	if err != nil {
		return CatchUpSummaryRecord{}, err
	}

	out := CatchUpSummaryRecord{
		ReportID:    rec.ID,
		RunID:       rec.RunID,
		Scope:       rec.Scope,
		Day:         rec.Day,
		GeneratedAt: rec.GeneratedAt,
		Markdown:    rec.Markdown,
	}
	var env StoredReportEnvelope
	if json.Unmarshal([]byte(rec.Body), &env) == nil {
		out.Attempts = env.Attempts
		if env.UpdatedAt > 0 {
			out.GeneratedAt = env.UpdatedAt
		}
		if env.RenderedText != "" {
			out.Markdown = env.RenderedText
		}
		if len(env.Structured) > 0 {
			var draft CatchUpDraft
			if json.Unmarshal(env.Structured, &draft) == nil {
				out.Structured = &draft
			}
		}
	}
	return out, nil
}

func (s *Service) buildCatchUpSummaryScopeInput(ctx context.Context, projectID string, sinceMs, nowMs int64, day string) (BuiltInput, error) {
	scope := "team"
	if projectID != "" {
		scope = "project:" + projectID
	}
	payload := OnDemandCatchUpInputPayload{
		ReportKind:    KindCatchUpSummary,
		Scope:         scope,
		SinceAt:       sinceMs,
		AsOf:          nowMs,
		ProjectID:     projectID,
		SharedThreads: []ThreadInputMeta{},
		Messages:      []MessageInputItem{},
		Decisions:     []DecisionInputItem{},
		BuildJobs:     []BuildJobInputItem{},
		PullRequests:  []PRInputItem{},
	}

	var orgID, projName string
	err := s.store.Read(ctx, func(r *store.Reader) error {
		if projectID != "" {
			_ = r.QueryRowContext(ctx, `SELECT COALESCE(org_id, ''), COALESCE(name, '') FROM project WHERE id = ?`, projectID).Scan(&orgID, &projName)
		}

		// 1. Shared threads updated since sinceMs (NEVER private threads!).
		thQ := `
			SELECT t.id, COALESCE(t.project_id, ''), COALESCE(p.name, ''), COALESCE(t.title, ''),
			       t.status, COALESCE(t.branch, ''), COALESCE(t.repository_id, ''), t.last_seq, COALESCE(t.updated_at, 0)
			FROM thread t
			LEFT JOIN project p ON p.id = t.project_id
			WHERE t.visibility = 'shared' AND COALESCE(t.updated_at, 0) >= ?`
		thArgs := []any{sinceMs}
		if projectID != "" {
			thQ += ` AND t.project_id = ?`
			thArgs = append(thArgs, projectID)
		}
		thQ += ` ORDER BY t.updated_at DESC, t.id ASC LIMIT 50`

		thRows, err := r.QueryContext(ctx, thQ, thArgs...)
		if err != nil {
			return fmt.Errorf("reports: p9 query shared threads: %w", err)
		}
		for thRows.Next() {
			var tm ThreadInputMeta
			if serr := thRows.Scan(&tm.ThreadID, &tm.ProjectID, &tm.ProjectName, &tm.Title,
				&tm.Status, &tm.Branch, &tm.RepositoryID, &tm.LastSeq, &tm.UpdatedAt); serr != nil {
				_ = thRows.Close()
				return serr
			}
			tm.ProjectName = s.filter.FilterText(tm.ProjectName)
			tm.Title = s.filter.FilterText(tm.Title)
			tm.Branch = s.filter.FilterText(tm.Branch)
			payload.SharedThreads = append(payload.SharedThreads, tm)
		}
		if err := thRows.Close(); err != nil {
			return err
		}
		if err := thRows.Err(); err != nil {
			return err
		}

		// 2. Shared messages since sinceMs (NO sender_id!).
		msgQ := `
			SELECT m.seq, COALESCE(m.kind, ''), COALESCE(m.state, ''), COALESCE(m.text, ''),
			       COALESCE(m.turn_id, ''), COALESCE(m.created_at, 0)
			FROM message m
			INNER JOIN thread t ON t.id = m.thread_id
			WHERE t.visibility = 'shared' AND COALESCE(m.created_at, 0) >= ?`
		msgArgs := []any{sinceMs}
		if projectID != "" {
			msgQ += ` AND t.project_id = ?`
			msgArgs = append(msgArgs, projectID)
		}
		msgQ += ` ORDER BY m.created_at DESC, m.seq DESC LIMIT 80`

		msgRows, err := r.QueryContext(ctx, msgQ, msgArgs...)
		if err != nil {
			return fmt.Errorf("reports: p9 query shared messages: %w", err)
		}
		for msgRows.Next() {
			var mi MessageInputItem
			if serr := msgRows.Scan(&mi.Seq, &mi.Kind, &mi.State, &mi.Text, &mi.TurnID, &mi.CreatedAt); serr != nil {
				_ = msgRows.Close()
				return serr
			}
			mi.Text = s.filter.FilterText(mi.Text)
			payload.Messages = append(payload.Messages, mi)
		}
		if err := msgRows.Close(); err != nil {
			return err
		}
		if err := msgRows.Err(); err != nil {
			return err
		}

		// 3. Shared decisions since sinceMs (NO who!).
		decQ := `
			SELECT d.id, COALESCE(d.thread_id, ''), COALESCE(d.what, ''), COALESCE(d.why, ''), COALESCE(d.at, 0)
			FROM decision d
			INNER JOIN thread t ON t.id = d.thread_id
			WHERE t.visibility = 'shared' AND COALESCE(d.at, 0) >= ?`
		decArgs := []any{sinceMs}
		if projectID != "" {
			decQ += ` AND t.project_id = ?`
			decArgs = append(decArgs, projectID)
		}
		decQ += ` ORDER BY d.at DESC, d.id DESC LIMIT 40`

		decRows, err := r.QueryContext(ctx, decQ, decArgs...)
		if err != nil {
			return fmt.Errorf("reports: p9 query shared decisions: %w", err)
		}
		for decRows.Next() {
			var di DecisionInputItem
			if serr := decRows.Scan(&di.DecisionID, &di.ThreadID, &di.What, &di.Why, &di.At); serr != nil {
				_ = decRows.Close()
				return serr
			}
			di.What = s.filter.FilterText(di.What)
			di.Why = s.filter.FilterText(di.Why)
			payload.Decisions = append(payload.Decisions, di)
		}
		if err := decRows.Close(); err != nil {
			return err
		}
		return decRows.Err()
	})
	if err != nil {
		return BuiltInput{}, err
	}

	raw, err := json.Marshal(payload)
	if err != nil {
		return BuiltInput{}, fmt.Errorf("reports: marshal p9 catchup input: %w", err)
	}
	return BuiltInput{
		Kind:        KindCatchUpSummary,
		Scope:       scope,
		ProjectID:   projectID,
		ProjectName: projName,
		OrgID:       orgID,
		Day:         day,
		JSON:        raw,
	}, nil
}
