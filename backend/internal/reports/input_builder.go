package reports

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/CodeByVoid/guildhall/backend/internal/feishu"
	"github.com/CodeByVoid/guildhall/backend/internal/store"
	"github.com/CodeByVoid/guildhall/backend/internal/stream"
)

// InputBuilder deterministically constructs structured, secret-scrubbed, sender-identity-free
// JSON inputs directly from SQLite without invoking any model (Master Plan 16.1, C26, WP-129).
type InputBuilder struct {
	store  *store.Store
	filter *feishu.OutputFilter
	loc    *time.Location
}

// NewInputBuilder constructs a deterministic SQLite InputBuilder.
func NewInputBuilder(st *store.Store, filter *feishu.OutputFilter, loc *time.Location) *InputBuilder {
	if filter == nil {
		filter = feishu.NewOutputFilter(nil)
	}
	if loc == nil {
		loc = time.Local
	}
	return &InputBuilder{
		store:  st,
		filter: filter,
		loc:    loc,
	}
}

// BuiltInput pairs the canonical deterministic JSON payload with non-secret routing metadata
// (project, org, thread, Feishu group target, and covers_up_to_seq).
type BuiltInput struct {
	Kind          ReportKind
	Scope         string
	ProjectID     string
	ProjectName   string
	OrgID         string
	FeishuGroupID string
	ThreadID      string
	ThreadTitle   string
	Day           string
	CoversUpToSeq int64
	Truncated     bool
	JSON          json.RawMessage
}

// ThreadSummaryInput is the sender-free deterministic input payload for `catchup_card` and
// `evening_handoff` reporter runs. Notice: NO member/sender/initiator identity fields exist here.
type ThreadSummaryInput struct {
	ReportKind      ReportKind          `json:"report_kind"`
	Day             string              `json:"day,omitempty"`
	Thread          ThreadInputMeta     `json:"thread"`
	PreviousCatchUp string              `json:"previous_catchup,omitempty"`
	Messages        []MessageInputItem  `json:"messages"`
	Turns           []TurnInputItem     `json:"turns"`
	BuildJobs       []BuildJobInputItem `json:"build_jobs"`
	PullRequests    []PRInputItem       `json:"pull_requests"`
	Decisions       []DecisionInputItem `json:"decisions"`
	DailyLog        []DailyLogInputItem `json:"daily_log"`
	FilesChanged    []string            `json:"files_changed,omitempty"`
	Truncated       bool                `json:"truncated,omitempty"`
}

// ThreadInputMeta describes thread state without creator/member identity.
type ThreadInputMeta struct {
	ThreadID     string `json:"thread_id"`
	ProjectID    string `json:"project_id"`
	ProjectName  string `json:"project_name,omitempty"`
	Title        string `json:"title,omitempty"`
	Status       string `json:"status"`
	Branch       string `json:"branch,omitempty"`
	RepositoryID string `json:"repository_id,omitempty"`
	LastSeq      int64  `json:"last_seq"`
	UpdatedAt    int64  `json:"updated_at"`
}

// MessageInputItem carries message content without sender identity (Dev Plan §0.2 item 5).
type MessageInputItem struct {
	Seq       int64  `json:"seq"`
	Kind      string `json:"kind"`
	State     string `json:"state"`
	Text      string `json:"text"`
	TurnID    string `json:"turn_id,omitempty"`
	CreatedAt int64  `json:"created_at"`
}

// TurnInputItem carries turn outcomes without initiator/co-sender identity.
type TurnInputItem struct {
	TurnID    string `json:"turn_id"`
	State     string `json:"state"`
	Backend   string `json:"backend,omitempty"`
	Model     string `json:"model,omitempty"`
	StartedAt int64  `json:"started_at"`
	EndedAt   int64  `json:"ended_at,omitempty"`
	TokensIn  int64  `json:"tokens_in,omitempty"`
	TokensOut int64  `json:"tokens_out,omitempty"`
	EndReason string `json:"end_reason,omitempty"`
}

// BuildJobInputItem carries build job results without initiator identity.
type BuildJobInputItem struct {
	JobID         string `json:"job_id"`
	Kind          string `json:"kind"`
	State         string `json:"state"`
	ResourceClass string `json:"resource_class,omitempty"`
	Route         string `json:"route,omitempty"`
	ExitCode      *int   `json:"exit_code,omitempty"`
	Summary       string `json:"summary,omitempty"`
	EndReason     string `json:"end_reason,omitempty"`
	EnqueuedAt    int64  `json:"enqueued_at"`
	EndedAt       int64  `json:"ended_at,omitempty"`
}

// PRInputItem carries pull request status without initiator identity.
type PRInputItem struct {
	RepositoryID string `json:"repository_id"`
	Number       int    `json:"number"`
	ThreadID     string `json:"thread_id,omitempty"`
	State        string `json:"state"`
	ReviewCheck  string `json:"review_check,omitempty"`
}

// DecisionInputItem carries pinned decision content without member identity.
type DecisionInputItem struct {
	DecisionID string `json:"decision_id"`
	ThreadID   string `json:"thread_id,omitempty"`
	What       string `json:"what"`
	Why        string `json:"why,omitempty"`
	At         int64  `json:"at"`
}

// DailyLogInputItem carries daily log entries for the project/day.
type DailyLogInputItem struct {
	ID   string `json:"id"`
	Day  string `json:"day"`
	Kind string `json:"kind"`
	Ref  string `json:"ref,omitempty"`
	Body string `json:"body"`
}

// ProjectReportInput is the sender-free, shared-only deterministic input payload for
// `morning_brief`, `daily_summary`, and `weekly_summary` (hooks for WP-201).
type ProjectReportInput struct {
	ReportKind    ReportKind          `json:"report_kind"`
	ProjectID     string              `json:"project_id,omitempty"`
	ProjectName   string              `json:"project_name,omitempty"`
	FromDay       string              `json:"from_day"`
	ToDay         string              `json:"to_day"`
	SharedThreads []ThreadInputMeta   `json:"shared_threads"`
	BuildJobs     []BuildJobInputItem `json:"build_jobs"`
	PullRequests  []PRInputItem       `json:"pull_requests"`
	Decisions     []DecisionInputItem `json:"decisions"`
	DailyLog      []DailyLogInputItem `json:"daily_log"`
	Truncated     bool                `json:"truncated,omitempty"`
}

// ActiveThreadCandidate represents one active shared thread eligible for P1 evening handoff.
type ActiveThreadCandidate struct {
	ThreadID      string
	ProjectID     string
	ProjectName   string
	OrgID         string
	FeishuGroupID string
	Title         string
	Status        string
	Visibility    string
	LastSeq       int64
	UpdatedAt     int64
}

type threadMetaRow struct {
	id            string
	projectID     string
	projectName   string
	orgID         string
	feishuGroupID string
	visibility    string
	creatorID     string
	title         string
	status        string
	repoID        string
	branch        string
	lastSeq       int64
	catchUpCardID string
	updatedAt     int64
}

// BuildCatchUpInput builds deterministic, secret-scrubbed, sender-free input for `catchup_card`.
// Strictly rejects private threads with ErrPrivateThread (D2, Dev Plan §0.2 item 22).
func (b *InputBuilder) BuildCatchUpInput(ctx context.Context, threadID string, inputTokenBudget int, now time.Time) (BuiltInput, error) {
	threadID = strings.TrimSpace(threadID)
	if threadID == "" {
		return BuiltInput{}, errInvalidArgument("thread_id is required")
	}
	day := now.In(b.loc).Format("2006-01-02")
	return b.buildThreadInput(ctx, KindCatchUpCard, threadID, day, 0, 0, inputTokenBudget)
}

// BuildEveningHandoffInput builds deterministic, secret-scrubbed, sender-free input for a P1
// `evening_handoff` thread note covering activity on `day` (YYYY-MM-DD in hub local time).
// Strictly rejects private threads with ErrPrivateThread.
func (b *InputBuilder) BuildEveningHandoffInput(ctx context.Context, threadID, day string, inputTokenBudget int) (BuiltInput, error) {
	threadID = strings.TrimSpace(threadID)
	if threadID == "" {
		return BuiltInput{}, errInvalidArgument("thread_id is required")
	}
	dayStartMs, dayEndMs, err := b.dayBoundsMs(day)
	if err != nil {
		return BuiltInput{}, err
	}
	return b.buildThreadInput(ctx, KindEveningHandoff, threadID, day, dayStartMs, dayEndMs, inputTokenBudget)
}

func (b *InputBuilder) buildThreadInput(
	ctx context.Context,
	kind ReportKind,
	threadID, day string,
	windowStartMs, windowEndMs int64,
	inputTokenBudget int,
) (BuiltInput, error) {
	var (
		tr       threadMetaRow
		found    bool
		prevCard string
		payload  ThreadSummaryInput
		maxSeq   int64
	)
	payload.ReportKind = kind
	payload.Day = day

	err := b.store.Read(ctx, func(r *store.Reader) error {
		var err error
		tr, found, err = queryThreadMeta(ctx, r, threadID)
		if err != nil || !found {
			return err
		}
		// Hard invariant: never read private-thread content into reporter runs (D2).
		if !strings.EqualFold(tr.visibility, "shared") {
			return errPrivateThread()
		}
		maxSeq = tr.lastSeq

		if card, cerr := loadCatchUpCardFromStore(ctx, r, tr.id, tr.catchUpCardID); cerr == nil && card != nil {
			prevCard = b.filter.FilterText(card.GetText())
		}

		// Messages (strictly NO sender_id selected or exposed).
		msgQuery := `SELECT seq, kind, state, COALESCE(text, ''), COALESCE(turn_id, ''), COALESCE(created_at, 0)
		             FROM message
		             WHERE thread_id = ? AND LOWER(state) != 'withdrawn'`
		msgArgs := []any{threadID}
		if windowStartMs > 0 && windowEndMs > 0 {
			msgQuery += ` AND created_at >= ? AND created_at < ?`
			msgArgs = append(msgArgs, windowStartMs, windowEndMs)
		}
		msgQuery += ` ORDER BY seq ASC`
		mRows, err := r.QueryContext(ctx, msgQuery, msgArgs...)
		if err != nil {
			return fmt.Errorf("reports: query thread messages: %w", err)
		}
		defer func() { _ = mRows.Close() }()
		payload.Messages = []MessageInputItem{}
		for mRows.Next() {
			var item MessageInputItem
			if err := mRows.Scan(&item.Seq, &item.Kind, &item.State, &item.Text, &item.TurnID, &item.CreatedAt); err != nil {
				return fmt.Errorf("reports: scan thread message: %w", err)
			}
			item.Text = b.filter.FilterText(item.Text)
			if item.Seq > maxSeq {
				maxSeq = item.Seq
			}
			payload.Messages = append(payload.Messages, item)
		}
		if err := mRows.Err(); err != nil {
			return err
		}

		// Turns (strictly NO initiator_id or cosender_ids).
		turnQuery := `SELECT id, state, COALESCE(backend, ''), COALESCE(model, ''),
		                     COALESCE(started_at, 0), COALESCE(ended_at, 0),
		                     COALESCE(tokens_in, 0), COALESCE(tokens_out, 0), COALESCE(end_reason, '')
		              FROM turn WHERE thread_id = ?`
		turnArgs := []any{threadID}
		if windowStartMs > 0 && windowEndMs > 0 {
			turnQuery += ` AND ((started_at >= ? AND started_at < ?) OR (ended_at >= ? AND ended_at < ?))`
			turnArgs = append(turnArgs, windowStartMs, windowEndMs, windowStartMs, windowEndMs)
		}
		turnQuery += ` ORDER BY started_at ASC, id ASC`
		tRows, err := r.QueryContext(ctx, turnQuery, turnArgs...)
		if err != nil {
			return fmt.Errorf("reports: query thread turns: %w", err)
		}
		defer func() { _ = tRows.Close() }()
		payload.Turns = []TurnInputItem{}
		for tRows.Next() {
			var item TurnInputItem
			if err := tRows.Scan(&item.TurnID, &item.State, &item.Backend, &item.Model,
				&item.StartedAt, &item.EndedAt, &item.TokensIn, &item.TokensOut, &item.EndReason); err != nil {
				return fmt.Errorf("reports: scan thread turn: %w", err)
			}
			payload.Turns = append(payload.Turns, item)
		}
		if err := tRows.Err(); err != nil {
			return err
		}

		// Build jobs on thread (strictly NO initiator_id).
		jobQuery := `SELECT id, kind, state, COALESCE(resource_class, 'standard'), COALESCE(route, ''),
		                    exit_code, COALESCE(summary, ''), COALESCE(end_reason, ''),
		                    enqueued_at, COALESCE(ended_at, 0)
		             FROM build_job WHERE thread_id = ?`
		jobArgs := []any{threadID}
		if windowStartMs > 0 && windowEndMs > 0 {
			jobQuery += ` AND ((enqueued_at >= ? AND enqueued_at < ?) OR (ended_at >= ? AND ended_at < ?))`
			jobArgs = append(jobArgs, windowStartMs, windowEndMs, windowStartMs, windowEndMs)
		}
		jobQuery += ` ORDER BY enqueued_at ASC, id ASC`
		jRows, err := r.QueryContext(ctx, jobQuery, jobArgs...)
		if err != nil {
			return fmt.Errorf("reports: query thread build_jobs: %w", err)
		}
		defer func() { _ = jRows.Close() }()
		payload.BuildJobs = []BuildJobInputItem{}
		for jRows.Next() {
			var item BuildJobInputItem
			var exitCode sql.NullInt64
			if err := jRows.Scan(&item.JobID, &item.Kind, &item.State, &item.ResourceClass, &item.Route,
				&exitCode, &item.Summary, &item.EndReason, &item.EnqueuedAt, &item.EndedAt); err != nil {
				return fmt.Errorf("reports: scan thread build_job: %w", err)
			}
			if exitCode.Valid {
				v := int(exitCode.Int64)
				item.ExitCode = &v
			}
			item.Summary = b.filter.FilterText(item.Summary)
			payload.BuildJobs = append(payload.BuildJobs, item)
		}
		if err := jRows.Err(); err != nil {
			return err
		}

		// Pull requests on thread (strictly NO initiator_ids).
		pRows, err := r.QueryContext(ctx, `
			SELECT COALESCE(repository_id, ''), COALESCE(number, 0), COALESCE(thread_id, ''),
			       COALESCE(state, ''), COALESCE(review_check, '')
			FROM pr_record
			WHERE thread_id = ?
			ORDER BY repository_id ASC, number ASC`, threadID)
		if err != nil {
			return fmt.Errorf("reports: query thread pr_record: %w", err)
		}
		defer func() { _ = pRows.Close() }()
		payload.PullRequests = []PRInputItem{}
		for pRows.Next() {
			var item PRInputItem
			if err := pRows.Scan(&item.RepositoryID, &item.Number, &item.ThreadID, &item.State, &item.ReviewCheck); err != nil {
				return fmt.Errorf("reports: scan thread pr_record: %w", err)
			}
			payload.PullRequests = append(payload.PullRequests, item)
		}
		if err := pRows.Err(); err != nil {
			return err
		}

		// Decisions on thread (strictly NO `who` member identity).
		decQuery := `SELECT id, COALESCE(thread_id, ''), COALESCE(what, ''), COALESCE(why, ''), COALESCE(at, 0)
		             FROM decision WHERE thread_id = ?`
		decArgs := []any{threadID}
		if windowStartMs > 0 && windowEndMs > 0 {
			decQuery += ` AND at >= ? AND at < ?`
			decArgs = append(decArgs, windowStartMs, windowEndMs)
		}
		decQuery += ` ORDER BY at ASC, id ASC`
		dRows, err := r.QueryContext(ctx, decQuery, decArgs...)
		if err != nil {
			return fmt.Errorf("reports: query thread decisions: %w", err)
		}
		defer func() { _ = dRows.Close() }()
		payload.Decisions = []DecisionInputItem{}
		for dRows.Next() {
			var item DecisionInputItem
			if err := dRows.Scan(&item.DecisionID, &item.ThreadID, &item.What, &item.Why, &item.At); err != nil {
				return fmt.Errorf("reports: scan thread decision: %w", err)
			}
			item.What = b.filter.FilterText(item.What)
			item.Why = b.filter.FilterText(item.Why)
			payload.Decisions = append(payload.Decisions, item)
		}
		if err := dRows.Err(); err != nil {
			return err
		}

		// Daily log entries for the thread's project on `day`.
		payload.DailyLog = []DailyLogInputItem{}
		if tr.projectID != "" && day != "" {
			lRows, err := r.QueryContext(ctx, `
				SELECT id, COALESCE(day, ''), COALESCE(kind, ''), COALESCE(ref, ''), COALESCE(body, '')
				FROM daily_log_entry
				WHERE project_id = ? AND day = ?
				ORDER BY id ASC`, tr.projectID, day)
			if err != nil {
				return fmt.Errorf("reports: query daily_log_entry: %w", err)
			}
			defer func() { _ = lRows.Close() }()
			for lRows.Next() {
				var item DailyLogInputItem
				if err := lRows.Scan(&item.ID, &item.Day, &item.Kind, &item.Ref, &item.Body); err != nil {
					return fmt.Errorf("reports: scan daily_log_entry: %w", err)
				}
				item.Body = b.filter.FilterText(item.Body)
				payload.DailyLog = append(payload.DailyLog, item)
			}
			if err := lRows.Err(); err != nil {
				return err
			}
		}

		// Collect recent touched file paths from `agent.file.changed` events (if any).
		fRows, err := r.QueryContext(ctx, `
			SELECT seq, type, payload, at
			FROM event
			WHERE topic = ? AND type = 'agent.file.changed'
			ORDER BY seq ASC`, "thread:"+threadID)
		if err == nil {
			defer func() { _ = fRows.Close() }()
			seen := make(map[string]struct{})
			for fRows.Next() {
				var seq, at int64
				var evType string
				var evPayload []byte
				if err := fRows.Scan(&seq, &evType, &evPayload, &at); err != nil {
					continue
				}
				if windowStartMs > 0 && windowEndMs > 0 && (at < windowStartMs || at >= windowEndMs) {
					continue
				}
				ev := stream.DecodeCommittedEvent("thread:"+threadID, store.CommittedEvent{
					Topic: "thread:" + threadID, Seq: seq, Type: evType, Payload: evPayload, At: at,
				})
				if fc := ev.GetAgentFileChanged(); fc != nil {
					p := strings.TrimSpace(b.filter.FilterText(fc.GetPath()))
					if p != "" {
						if _, dup := seen[p]; !dup {
							seen[p] = struct{}{}
							payload.FilesChanged = append(payload.FilesChanged, p)
						}
					}
				}
			}
		}
		return nil
	})
	if err != nil {
		return BuiltInput{}, err
	}
	if !found {
		return BuiltInput{}, errNotFound("thread")
	}

	payload.PreviousCatchUp = prevCard
	payload.Thread = ThreadInputMeta{
		ThreadID:     tr.id,
		ProjectID:    tr.projectID,
		ProjectName:  b.filter.FilterText(tr.projectName),
		Title:        b.filter.FilterText(tr.title),
		Status:       tr.status,
		Branch:       b.filter.FilterText(tr.branch),
		RepositoryID: tr.repoID,
		LastSeq:      maxSeq,
		UpdatedAt:    tr.updatedAt,
	}

	raw, truncated, err := marshalWithinBudget(&payload, inputTokenBudget)
	if err != nil {
		return BuiltInput{}, fmt.Errorf("reports: marshal %s input: %w", kind, err)
	}

	return BuiltInput{
		Kind:          kind,
		Scope:         "thread:" + tr.id,
		ProjectID:     tr.projectID,
		ProjectName:   payload.Thread.ProjectName,
		OrgID:         tr.orgID,
		FeishuGroupID: tr.feishuGroupID,
		ThreadID:      tr.id,
		ThreadTitle:   payload.Thread.Title,
		Day:           day,
		CoversUpToSeq: maxSeq,
		Truncated:     truncated,
		JSON:          raw,
	}, nil
}

// ListActiveSharedThreadsForDay returns every active shared thread that had activity during
// `day` (YYYY-MM-DD in hub local time). Private threads and done/archived threads are strictly excluded.
func (b *InputBuilder) ListActiveSharedThreadsForDay(ctx context.Context, day string) ([]ActiveThreadCandidate, error) {
	dayStartMs, dayEndMs, err := b.dayBoundsMs(day)
	if err != nil {
		return nil, err
	}
	var out []ActiveThreadCandidate
	err = b.store.Read(ctx, func(r *store.Reader) error {
		rows, err := r.QueryContext(ctx, `
			SELECT t.id, COALESCE(t.project_id, ''), COALESCE(p.name, ''), COALESCE(p.org_id, ''),
			       COALESCE(p.feishu_group_id, ''), COALESCE(t.title, ''), t.status, t.visibility,
			       t.last_seq, COALESCE(t.updated_at, 0)
			FROM thread t
			LEFT JOIN project p ON p.id = t.project_id
			WHERE t.visibility = 'shared'
			  AND LOWER(t.status) NOT IN ('done', 'archived')
			  AND (
			      (t.updated_at >= ? AND t.updated_at < ?)
			      OR EXISTS (
			          SELECT 1 FROM message m
			          WHERE m.thread_id = t.id AND m.created_at >= ? AND m.created_at < ?
			      )
			      OR EXISTS (
			          SELECT 1 FROM turn tr
			          WHERE tr.thread_id = t.id
			            AND ((tr.started_at >= ? AND tr.started_at < ?) OR (tr.ended_at >= ? AND tr.ended_at < ?))
			      )
			      OR EXISTS (
			          SELECT 1 FROM build_job bj
			          WHERE bj.thread_id = t.id
			            AND ((bj.enqueued_at >= ? AND bj.enqueued_at < ?) OR (bj.ended_at >= ? AND bj.ended_at < ?))
			      )
			      OR EXISTS (
			          SELECT 1 FROM decision d
			          WHERE d.thread_id = t.id AND d.at >= ? AND d.at < ?
			      )
			  )
			ORDER BY COALESCE(t.project_id, '') ASC, t.id ASC`,
			dayStartMs, dayEndMs,
			dayStartMs, dayEndMs,
			dayStartMs, dayEndMs, dayStartMs, dayEndMs,
			dayStartMs, dayEndMs, dayStartMs, dayEndMs,
			dayStartMs, dayEndMs,
		)
		if err != nil {
			return fmt.Errorf("reports: list active shared threads: %w", err)
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			var c ActiveThreadCandidate
			if err := rows.Scan(&c.ThreadID, &c.ProjectID, &c.ProjectName, &c.OrgID,
				&c.FeishuGroupID, &c.Title, &c.Status, &c.Visibility, &c.LastSeq, &c.UpdatedAt); err != nil {
				return fmt.Errorf("reports: scan active shared thread: %w", err)
			}
			// Defense-in-depth private thread exclusion check.
			if !strings.EqualFold(c.Visibility, "shared") {
				continue
			}
			out = append(out, c)
		}
		return rows.Err()
	})
	return out, err
}

// BuildProjectReportInput builds deterministic, shared-only, secret-scrubbed, sender-free input
// for project/team reports (`morning_brief`, `daily_summary`, `weekly_summary` — WP-201 hooks).
// Private threads are strictly excluded at SQL and Go levels.
func (b *InputBuilder) BuildProjectReportInput(
	ctx context.Context,
	kind ReportKind,
	projectID, fromDay, toDay string,
	inputTokenBudget int,
) (BuiltInput, error) {
	if !kind.Valid() {
		return BuiltInput{}, errInvalidArgument(fmt.Sprintf("unsupported report kind %q", kind))
	}
	if fromDay == "" {
		return BuiltInput{}, errInvalidArgument("from_day is required")
	}
	if toDay == "" {
		toDay = fromDay
	}
	fromStartMs, _, err := b.dayBoundsMs(fromDay)
	if err != nil {
		return BuiltInput{}, err
	}
	_, toEndMs, err := b.dayBoundsMs(toDay)
	if err != nil {
		return BuiltInput{}, err
	}

	payload := ProjectReportInput{
		ReportKind:    kind,
		ProjectID:     strings.TrimSpace(projectID),
		FromDay:       fromDay,
		ToDay:         toDay,
		SharedThreads: []ThreadInputMeta{},
		BuildJobs:     []BuildJobInputItem{},
		PullRequests:  []PRInputItem{},
		Decisions:     []DecisionInputItem{},
		DailyLog:      []DailyLogInputItem{},
	}

	var orgID, projectName, feishuGroupID string
	err = b.store.Read(ctx, func(r *store.Reader) error {
		if payload.ProjectID != "" {
			var nm, org, fg sql.NullString
			err := r.QueryRowContext(ctx,
				`SELECT name, org_id, COALESCE(feishu_group_id, '') FROM project WHERE id = ?`,
				payload.ProjectID,
			).Scan(&nm, &org, &fg)
			if err != nil && !errors.Is(err, sql.ErrNoRows) {
				return fmt.Errorf("reports: query project %s: %w", payload.ProjectID, err)
			}
			projectName = b.filter.FilterText(nm.String)
			orgID = org.String
			feishuGroupID = fg.String
			payload.ProjectName = projectName
		}

		// Shared threads ONLY (visibility = 'shared').
		thQuery := `SELECT t.id, COALESCE(t.project_id, ''), COALESCE(p.name, ''),
		                   COALESCE(t.title, ''), t.status, COALESCE(t.branch, ''),
		                   COALESCE(t.repository_id, ''), t.last_seq, COALESCE(t.updated_at, 0)
		            FROM thread t
		            LEFT JOIN project p ON p.id = t.project_id
		            WHERE t.visibility = 'shared' AND t.updated_at >= ? AND t.updated_at < ?`
		thArgs := []any{fromStartMs, toEndMs}
		if payload.ProjectID != "" {
			thQuery += ` AND t.project_id = ?`
			thArgs = append(thArgs, payload.ProjectID)
		}
		thQuery += ` ORDER BY t.updated_at ASC, t.id ASC`
		thRows, err := r.QueryContext(ctx, thQuery, thArgs...)
		if err != nil {
			return fmt.Errorf("reports: query shared threads: %w", err)
		}
		defer func() { _ = thRows.Close() }()
		for thRows.Next() {
			var tm ThreadInputMeta
			if err := thRows.Scan(&tm.ThreadID, &tm.ProjectID, &tm.ProjectName, &tm.Title,
				&tm.Status, &tm.Branch, &tm.RepositoryID, &tm.LastSeq, &tm.UpdatedAt); err != nil {
				return err
			}
			tm.ProjectName = b.filter.FilterText(tm.ProjectName)
			tm.Title = b.filter.FilterText(tm.Title)
			tm.Branch = b.filter.FilterText(tm.Branch)
			payload.SharedThreads = append(payload.SharedThreads, tm)
		}
		if err := thRows.Err(); err != nil {
			return err
		}

		// Build jobs on shared threads or project-level (excluding private threads).
		bjQuery := `SELECT bj.id, bj.kind, bj.state, COALESCE(bj.resource_class, 'standard'),
		                   COALESCE(bj.route, ''), bj.exit_code, COALESCE(bj.summary, ''),
		                   COALESCE(bj.end_reason, ''), bj.enqueued_at, COALESCE(bj.ended_at, 0)
		            FROM build_job bj
		            LEFT JOIN thread t ON t.id = bj.thread_id
		            WHERE (bj.thread_id IS NULL OR bj.thread_id = '' OR t.visibility = 'shared')
		              AND bj.enqueued_at >= ? AND bj.enqueued_at < ?`
		bjArgs := []any{fromStartMs, toEndMs}
		if payload.ProjectID != "" {
			bjQuery += ` AND bj.project_id = ?`
			bjArgs = append(bjArgs, payload.ProjectID)
		}
		bjQuery += ` ORDER BY bj.enqueued_at ASC, bj.id ASC`
		bjRows, err := r.QueryContext(ctx, bjQuery, bjArgs...)
		if err != nil {
			return fmt.Errorf("reports: query build jobs: %w", err)
		}
		defer func() { _ = bjRows.Close() }()
		for bjRows.Next() {
			var item BuildJobInputItem
			var exitCode sql.NullInt64
			if err := bjRows.Scan(&item.JobID, &item.Kind, &item.State, &item.ResourceClass, &item.Route,
				&exitCode, &item.Summary, &item.EndReason, &item.EnqueuedAt, &item.EndedAt); err != nil {
				return err
			}
			if exitCode.Valid {
				v := int(exitCode.Int64)
				item.ExitCode = &v
			}
			item.Summary = b.filter.FilterText(item.Summary)
			payload.BuildJobs = append(payload.BuildJobs, item)
		}
		if err := bjRows.Err(); err != nil {
			return err
		}

		// Pull requests linked to shared threads (excluding private threads).
		prQuery := `SELECT COALESCE(pr.repository_id, ''), COALESCE(pr.number, 0), COALESCE(pr.thread_id, ''),
		                   COALESCE(pr.state, ''), COALESCE(pr.review_check, '')
		            FROM pr_record pr
		            INNER JOIN thread t ON t.id = pr.thread_id
		            WHERE t.visibility = 'shared'`
		prArgs := []any{}
		if payload.ProjectID != "" {
			prQuery += ` AND t.project_id = ?`
			prArgs = append(prArgs, payload.ProjectID)
		}
		prQuery += ` ORDER BY pr.repository_id ASC, pr.number ASC`
		prRows, err := r.QueryContext(ctx, prQuery, prArgs...)
		if err != nil {
			return fmt.Errorf("reports: query pr_record: %w", err)
		}
		defer func() { _ = prRows.Close() }()
		for prRows.Next() {
			var item PRInputItem
			if err := prRows.Scan(&item.RepositoryID, &item.Number, &item.ThreadID, &item.State, &item.ReviewCheck); err != nil {
				return err
			}
			payload.PullRequests = append(payload.PullRequests, item)
		}
		if err := prRows.Err(); err != nil {
			return err
		}

		// Decisions from shared threads ONLY (no `who`).
		decQuery := `SELECT d.id, COALESCE(d.thread_id, ''), COALESCE(d.what, ''), COALESCE(d.why, ''), COALESCE(d.at, 0)
		             FROM decision d
		             INNER JOIN thread t ON t.id = d.thread_id
		             WHERE t.visibility = 'shared' AND d.at >= ? AND d.at < ?`
		decArgs := []any{fromStartMs, toEndMs}
		if payload.ProjectID != "" {
			decQuery += ` AND t.project_id = ?`
			decArgs = append(decArgs, payload.ProjectID)
		}
		decQuery += ` ORDER BY d.at ASC, d.id ASC`
		decRows, err := r.QueryContext(ctx, decQuery, decArgs...)
		if err != nil {
			return fmt.Errorf("reports: query shared decisions: %w", err)
		}
		defer func() { _ = decRows.Close() }()
		for decRows.Next() {
			var item DecisionInputItem
			if err := decRows.Scan(&item.DecisionID, &item.ThreadID, &item.What, &item.Why, &item.At); err != nil {
				return err
			}
			item.What = b.filter.FilterText(item.What)
			item.Why = b.filter.FilterText(item.Why)
			payload.Decisions = append(payload.Decisions, item)
		}
		if err := decRows.Err(); err != nil {
			return err
		}

		// Daily log entries in day range.
		dlQuery := `SELECT id, COALESCE(day, ''), COALESCE(kind, ''), COALESCE(ref, ''), COALESCE(body, '')
		            FROM daily_log_entry
		            WHERE day >= ? AND day <= ?`
		dlArgs := []any{fromDay, toDay}
		if payload.ProjectID != "" {
			dlQuery += ` AND project_id = ?`
			dlArgs = append(dlArgs, payload.ProjectID)
		}
		dlQuery += ` ORDER BY day ASC, id ASC`
		dlRows, err := r.QueryContext(ctx, dlQuery, dlArgs...)
		if err != nil {
			return fmt.Errorf("reports: query daily_log_entry: %w", err)
		}
		defer func() { _ = dlRows.Close() }()
		for dlRows.Next() {
			var item DailyLogInputItem
			if err := dlRows.Scan(&item.ID, &item.Day, &item.Kind, &item.Ref, &item.Body); err != nil {
				return err
			}
			item.Body = b.filter.FilterText(item.Body)
			payload.DailyLog = append(payload.DailyLog, item)
		}
		return dlRows.Err()
	})
	if err != nil {
		return BuiltInput{}, err
	}

	raw, truncated, err := marshalProjectWithinBudget(&payload, inputTokenBudget)
	if err != nil {
		return BuiltInput{}, fmt.Errorf("reports: marshal %s project input: %w", kind, err)
	}

	scope := "team"
	if payload.ProjectID != "" {
		scope = "project:" + payload.ProjectID
	}
	return BuiltInput{
		Kind:          kind,
		Scope:         scope,
		ProjectID:     payload.ProjectID,
		ProjectName:   projectName,
		OrgID:         orgID,
		FeishuGroupID: feishuGroupID,
		Day:           toDay,
		Truncated:     truncated,
		JSON:          raw,
	}, nil
}

func (b *InputBuilder) dayBoundsMs(day string) (int64, int64, error) {
	t, err := time.ParseInLocation("2006-01-02", strings.TrimSpace(day), b.loc)
	if err != nil {
		return 0, 0, errInvalidArgument(fmt.Sprintf("invalid day %q (want YYYY-MM-DD)", day))
	}
	start := t.UTC().UnixMilli()
	end := t.AddDate(0, 0, 1).UTC().UnixMilli()
	return start, end, nil
}

func marshalWithinBudget(in *ThreadSummaryInput, inputTokenBudget int) (json.RawMessage, bool, error) {
	raw, err := json.Marshal(in)
	if err != nil {
		return nil, false, err
	}
	if inputTokenBudget <= 0 || EstimateTokens(string(raw)) <= inputTokenBudget {
		return raw, false, nil
	}
	// Deterministically drop oldest messages first while preserving newest activity.
	in.Truncated = true
	for len(in.Messages) > 1 {
		in.Messages = in.Messages[1:]
		raw, err = json.Marshal(in)
		if err != nil {
			return nil, true, err
		}
		if EstimateTokens(string(raw)) <= inputTokenBudget {
			return raw, true, nil
		}
	}
	// If still over budget, trim oldest turns and daily log entries.
	for len(in.Turns) > 1 {
		in.Turns = in.Turns[1:]
		raw, err = json.Marshal(in)
		if err != nil {
			return nil, true, err
		}
		if EstimateTokens(string(raw)) <= inputTokenBudget {
			return raw, true, nil
		}
	}
	for len(in.DailyLog) > 1 {
		in.DailyLog = in.DailyLog[1:]
		raw, err = json.Marshal(in)
		if err != nil {
			return nil, true, err
		}
		if EstimateTokens(string(raw)) <= inputTokenBudget {
			return raw, true, nil
		}
	}
	return raw, true, nil
}

func marshalProjectWithinBudget(in *ProjectReportInput, inputTokenBudget int) (json.RawMessage, bool, error) {
	raw, err := json.Marshal(in)
	if err != nil {
		return nil, false, err
	}
	if inputTokenBudget <= 0 || EstimateTokens(string(raw)) <= inputTokenBudget {
		return raw, false, nil
	}
	in.Truncated = true
	for len(in.DailyLog) > 1 {
		in.DailyLog = in.DailyLog[1:]
		raw, err = json.Marshal(in)
		if err != nil {
			return nil, true, err
		}
		if EstimateTokens(string(raw)) <= inputTokenBudget {
			return raw, true, nil
		}
	}
	for len(in.BuildJobs) > 1 {
		in.BuildJobs = in.BuildJobs[1:]
		raw, err = json.Marshal(in)
		if err != nil {
			return nil, true, err
		}
		if EstimateTokens(string(raw)) <= inputTokenBudget {
			return raw, true, nil
		}
	}
	return raw, true, nil
}

type queryRower interface {
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

func queryThreadMeta(ctx context.Context, q queryRower, threadID string) (threadMetaRow, bool, error) {
	var tr threadMetaRow
	var projID, projName, orgID, fgID, title, repoID, branch, cucID sql.NullString
	var updatedAt sql.NullInt64
	err := q.QueryRowContext(ctx, `
		SELECT t.id, t.project_id, p.name, p.org_id, p.feishu_group_id,
		       t.visibility, t.creator_id, t.title, t.status,
		       t.repository_id, t.branch, t.last_seq, t.catch_up_card_id, t.updated_at
		FROM thread t
		LEFT JOIN project p ON p.id = t.project_id
		WHERE t.id = ?`, threadID,
	).Scan(
		&tr.id, &projID, &projName, &orgID, &fgID,
		&tr.visibility, &tr.creatorID, &title, &tr.status,
		&repoID, &branch, &tr.lastSeq, &cucID, &updatedAt,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return threadMetaRow{}, false, nil
	}
	if err != nil {
		return threadMetaRow{}, false, fmt.Errorf("reports: load thread %s: %w", threadID, err)
	}
	tr.projectID = projID.String
	tr.projectName = projName.String
	tr.orgID = orgID.String
	tr.feishuGroupID = fgID.String
	tr.title = title.String
	tr.repoID = repoID.String
	tr.branch = branch.String
	tr.catchUpCardID = cucID.String
	tr.updatedAt = updatedAt.Int64
	return tr, true, nil
}
