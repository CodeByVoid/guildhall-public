package main

import (
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"

	"google.golang.org/protobuf/proto"

	v1 "github.com/CodeByVoid/guildhall/backend/gen/guildhall/v1"
	"github.com/CodeByVoid/guildhall/backend/gen/guildhall/v1/guildhallv1connect"
	"github.com/CodeByVoid/guildhall/backend/internal/api"
	"github.com/CodeByVoid/guildhall/backend/internal/identity"
	"github.com/CodeByVoid/guildhall/backend/internal/store"
)

// ---------- SQLite-backed RunServiceHandler (P12 Runs, filters, cursor, steps) ----------

type runServiceHandler struct {
	guildhallv1connect.UnimplementedRunServiceHandler
	store *store.Store
}

type runPageCursor struct {
	StartedAt int64  `json:"s"`
	ID        string `json:"id"`
}

func encodeRunPageCursor(startedAt int64, id string) string {
	raw, err := json.Marshal(runPageCursor{StartedAt: startedAt, ID: id})
	if err != nil {
		return ""
	}
	return base64.RawURLEncoding.EncodeToString(raw)
}

func decodeRunPageCursor(tok string) (runPageCursor, error) {
	raw, err := base64.RawURLEncoding.DecodeString(strings.TrimSpace(tok))
	if err != nil {
		return runPageCursor{}, api.ErrInvalidArgument("", "invalid page_token")
	}
	var c runPageCursor
	if err := json.Unmarshal(raw, &c); err != nil || strings.TrimSpace(c.ID) == "" {
		return runPageCursor{}, api.ErrInvalidArgument("", "invalid page_token")
	}
	return c, nil
}

// automationRunEnvelope mirrors backend/internal/automation/types.go's persisted JSON summary envelope.
type automationRunEnvelope struct {
	EnvelopeVersion int                     `json:"_run_v"`
	ProjectID       string                  `json:"project_id,omitempty"`
	Summary         string                  `json:"summary"`
	Steps           []automationStepSummary `json:"steps,omitempty"`
	TotalCostMicro  int64                   `json:"total_cost_micro,omitempty"`
}

type automationStepSummary struct {
	StepID        string `json:"step_id"`
	StepName      string `json:"step_name"`
	Kind          string `json:"kind"`
	State         string `json:"state"`
	Output        string `json:"output,omitempty"`
	BuildJobID    string `json:"build_job_id,omitempty"`
	ApprovalRefID string `json:"approval_ref_id,omitempty"`
	ProposalBatch string `json:"proposal_batch_id,omitempty"`
	Error         string `json:"error,omitempty"`
}

func decodeAutomationSummaryEnvelope(raw string) (automationRunEnvelope, bool) {
	trimmed := strings.TrimSpace(raw)
	if !strings.HasPrefix(trimmed, "{") {
		return automationRunEnvelope{}, false
	}
	var env automationRunEnvelope
	if err := json.Unmarshal([]byte(trimmed), &env); err != nil || env.EnvelopeVersion <= 0 {
		return automationRunEnvelope{}, false
	}
	return env, true
}

type hydratedRunRow struct {
	run          *v1.Run
	rawKind      string
	rawSummary   string
	visibility   string
	creatorID    string
	startedAtVal int64
}

const runSelectBaseSQL = `
SELECT
	r.id,
	COALESCE(r.kind, ''),
	COALESCE(r.ref_id, ''),
	COALESCE(r.initiator_id, ''),
	COALESCE(r.state, ''),
	r.started_at,
	r.ended_at,
	COALESCE(r.summary, ''),
	COALESCE(
		NULLIF(th.project_id, ''),
		NULLIF(a.project_id, ''),
		CASE WHEN LOWER(COALESCE(r.kind, '')) IN ('report', 'reporter') AND rep.scope LIKE 'project:%' THEN substr(rep.scope, 9) ELSE NULL END,
		CASE WHEN LOWER(COALESCE(r.kind, '')) = 'automation' AND json_valid(r.summary) THEN NULLIF(CAST(json_extract(r.summary, '$.project_id') AS TEXT), '') ELSE NULL END,
		''
	) AS resolved_project_id,
	COALESCE(t.thread_id, ''),
	COALESCE(th.visibility, ''),
	COALESCE(th.creator_id, ''),
	COALESCE(t.id, ''),
	COALESCE(t.initiator_id, ''),
	COALESCE(t.cosender_ids, '[]'),
	COALESCE(t.state, ''),
	COALESCE(t.backend, ''),
	COALESCE(t.profile, ''),
	COALESCE(t.model, ''),
	COALESCE(t.effort, ''),
	t.started_at,
	t.ended_at,
	COALESCE(t.tokens_in, 0),
	COALESCE(t.tokens_out, 0),
	COALESCE(t.cost_micro, 0),
	COALESCE(t.end_reason, ''),
	COALESCE((SELECT SUM(u.cost_micro) FROM usage u WHERE u.run_id = r.id OR (t.id IS NOT NULL AND u.turn_id = t.id)), 0)
FROM run r
LEFT JOIN turn t ON (LOWER(COALESCE(r.kind, '')) = 'turn' AND t.id = r.ref_id)
LEFT JOIN thread th ON th.id = t.thread_id
LEFT JOIN automation a ON (LOWER(COALESCE(r.kind, '')) = 'automation' AND a.id = r.ref_id)
LEFT JOIN report rep ON (LOWER(COALESCE(r.kind, '')) IN ('report', 'reporter') AND (rep.id = r.ref_id OR rep.run_id = r.id))`

func scanHydratedRunRow(scan func(dest ...any) error) (hydratedRunRow, error) {
	var (
		out             hydratedRunRow
		run             v1.Run
		rawKind         string
		rawSummary      string
		started, ended  sql.NullInt64
		turnID          string
		turnInitiator   string
		turnCosendersJS string
		turnState       string
		turnBackend     string
		turnProfile     string
		turnModel       string
		turnEffort      string
		turnStarted     sql.NullInt64
		turnEnded       sql.NullInt64
		turnTokensIn    int64
		turnTokensOut   int64
		turnCostMicro   int64
		turnEndReason   string
		usageCostMicro  int64
	)
	if err := scan(
		&run.Id,
		&rawKind,
		&run.RefId,
		&run.InitiatorId,
		&run.State,
		&started,
		&ended,
		&rawSummary,
		&run.ProjectId,
		&run.ThreadId,
		&out.visibility,
		&out.creatorID,
		&turnID,
		&turnInitiator,
		&turnCosendersJS,
		&turnState,
		&turnBackend,
		&turnProfile,
		&turnModel,
		&turnEffort,
		&turnStarted,
		&turnEnded,
		&turnTokensIn,
		&turnTokensOut,
		&turnCostMicro,
		&turnEndReason,
		&usageCostMicro,
	); err != nil {
		return hydratedRunRow{}, err
	}

	run.Kind = parseRunKind(rawKind)
	run.Summary = rawSummary
	if started.Valid {
		run.StartedAt = proto.Int64(started.Int64)
		out.startedAtVal = started.Int64
	}
	if ended.Valid {
		run.EndedAt = proto.Int64(ended.Int64)
	}

	if env, ok := decodeAutomationSummaryEnvelope(rawSummary); ok {
		if env.Summary != "" {
			run.Summary = env.Summary
		}
		if run.ProjectId == "" && env.ProjectID != "" {
			run.ProjectId = env.ProjectID
		}
		if env.TotalCostMicro > 0 {
			run.CostMicro = env.TotalCostMicro
		}
	}

	if turnID != "" {
		var cosenders []string
		_ = json.Unmarshal([]byte(turnCosendersJS), &cosenders)
		turnProto := &v1.Turn{
			Id:          turnID,
			ThreadId:    run.ThreadId,
			InitiatorId: turnInitiator,
			CosenderIds: cosenders,
			State:       parseTurnState(turnState),
			Backend:     turnBackend,
			Profile:     turnProfile,
			Model:       turnModel,
			Effort:      turnEffort,
			TokensIn:    turnTokensIn,
			TokensOut:   turnTokensOut,
			CostMicro:   turnCostMicro,
			EndReason:   turnEndReason,
		}
		if turnStarted.Valid {
			turnProto.StartedAt = proto.Int64(turnStarted.Int64)
		}
		if turnEnded.Valid {
			turnProto.EndedAt = proto.Int64(turnEnded.Int64)
		}
		run.Turn = turnProto
		if turnCostMicro > 0 {
			run.CostMicro = turnCostMicro
		}
	}
	if run.CostMicro == 0 && usageCostMicro > 0 {
		run.CostMicro = usageCostMicro
	}

	out.run = &run
	out.rawKind = rawKind
	out.rawSummary = rawSummary
	return out, nil
}

func (h *runServiceHandler) loadRunForCaller(ctx context.Context, runID string) (hydratedRunRow, error) {
	runID = strings.TrimSpace(runID)
	if runID == "" {
		return hydratedRunRow{}, api.ErrInvalidArgument("", "run_id is required")
	}
	var row hydratedRunRow
	err := h.store.Read(ctx, func(r *store.Reader) error {
		var serr error
		row, serr = scanHydratedRunRow(r.QueryRowContext(ctx, runSelectBaseSQL+` WHERE r.id = ?`, runID).Scan)
		return serr
	})
	if errors.Is(err, sql.ErrNoRows) {
		return hydratedRunRow{}, api.ErrNotFound("run not found")
	}
	if err != nil {
		return hydratedRunRow{}, err
	}
	// D2: private-thread runs are strictly creator-only, even for owner / super_admin.
	if row.visibility == "private" {
		sess, _ := identity.SessionFromContext(ctx)
		if sess.MemberID == "" || sess.MemberID != row.creatorID {
			return hydratedRunRow{}, api.ErrPermissionDenied(api.ReasonPrivateThread, "private thread runs are creator-only")
		}
	}
	return row, nil
}

func (h *runServiceHandler) GetRun(ctx context.Context, req *v1.GetRunRequest) (*v1.GetRunResponse, error) {
	row, err := h.loadRunForCaller(ctx, req.GetRunId())
	if err != nil {
		return nil, err
	}
	return &v1.GetRunResponse{Run: row.run}, nil
}

func (h *runServiceHandler) ListRuns(ctx context.Context, req *v1.RunServiceListRunsRequest) (*v1.RunServiceListRunsResponse, error) {
	limit := int(req.GetPageSize())
	if limit <= 0 {
		limit = 50
	}
	if limit > 200 {
		limit = 200
	}

	sess, _ := identity.SessionFromContext(ctx)
	var (
		where []string
		args  []any
	)

	// D2: never include another member's private-thread turns.
	where = append(where, `(th.visibility IS NULL OR th.visibility != 'private' OR th.creator_id = ?)`)
	args = append(args, sess.MemberID)

	// Apply ALL contract filters in SQL BEFORE pagination!
	switch req.GetKind() {
	case v1.RunKind_RUN_KIND_TURN:
		where = append(where, `LOWER(COALESCE(r.kind, '')) = 'turn'`)
	case v1.RunKind_RUN_KIND_AUTOMATION:
		where = append(where, `LOWER(COALESCE(r.kind, '')) = 'automation'`)
	case v1.RunKind_RUN_KIND_REPORT:
		where = append(where, `LOWER(COALESCE(r.kind, '')) IN ('report', 'reporter')`)
	}
	if pid := strings.TrimSpace(req.GetProjectId()); pid != "" {
		where = append(where, `COALESCE(
			NULLIF(th.project_id, ''),
			NULLIF(a.project_id, ''),
			CASE WHEN LOWER(COALESCE(r.kind, '')) IN ('report', 'reporter') AND rep.scope LIKE 'project:%' THEN substr(rep.scope, 9) ELSE NULL END,
			CASE WHEN LOWER(COALESCE(r.kind, '')) = 'automation' AND json_valid(r.summary) THEN NULLIF(CAST(json_extract(r.summary, '$.project_id') AS TEXT), '') ELSE NULL END,
			''
		) = ?`)
		args = append(args, pid)
	}
	if mid := strings.TrimSpace(req.GetMemberId()); mid != "" {
		where = append(where, `r.initiator_id = ?`)
		args = append(args, mid)
	}
	if st := strings.TrimSpace(req.GetState()); st != "" {
		where = append(where, `LOWER(COALESCE(r.state, '')) = LOWER(?)`)
		args = append(args, st)
	}
	if backend := strings.TrimSpace(req.GetBackend()); backend != "" {
		where = append(where, `LOWER(COALESCE(t.backend, '')) = LOWER(?)`)
		args = append(args, backend)
	}
	if model := strings.TrimSpace(req.GetModel()); model != "" {
		where = append(where, `(LOWER(COALESCE(t.model, '')) = LOWER(?) OR EXISTS (SELECT 1 FROM usage u WHERE (u.run_id = r.id OR (t.id IS NOT NULL AND u.turn_id = t.id)) AND LOWER(COALESCE(u.model, '')) = LOWER(?)))`)
		args = append(args, model, model)
	}
	if tr := req.GetTime(); tr != nil {
		if tr.From != nil {
			where = append(where, `COALESCE(r.started_at, 0) >= ?`)
			args = append(args, tr.GetFrom())
		}
		if tr.To != nil {
			where = append(where, `COALESCE(r.started_at, 0) <= ?`)
			args = append(args, tr.GetTo())
		}
	}

	if tok := strings.TrimSpace(req.GetPageToken()); tok != "" {
		cur, err := decodeRunPageCursor(tok)
		if err != nil {
			return nil, err
		}
		where = append(where, `(COALESCE(r.started_at, 0) < ? OR (COALESCE(r.started_at, 0) = ? AND r.id < ?))`)
		args = append(args, cur.StartedAt, cur.StartedAt, cur.ID)
	}

	query := runSelectBaseSQL + ` WHERE ` + strings.Join(where, " AND ") + ` ORDER BY COALESCE(r.started_at, 0) DESC, r.id DESC LIMIT ?`
	args = append(args, limit+1)

	var rowsOut []hydratedRunRow
	err := h.store.Read(ctx, func(r *store.Reader) error {
		rows, err := r.QueryContext(ctx, query, args...)
		if err != nil {
			return err
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			row, serr := scanHydratedRunRow(rows.Scan)
			if serr != nil {
				return serr
			}
			rowsOut = append(rowsOut, row)
		}
		return rows.Err()
	})
	if err != nil {
		return nil, err
	}

	var nextToken string
	if len(rowsOut) > limit {
		rowsOut = rowsOut[:limit]
		last := rowsOut[len(rowsOut)-1]
		nextToken = encodeRunPageCursor(last.startedAtVal, last.run.GetId())
	}

	out := make([]*v1.Run, 0, len(rowsOut))
	for _, r := range rowsOut {
		out = append(out, r.run)
	}
	return &v1.RunServiceListRunsResponse{
		Runs:          out,
		NextPageToken: nextToken,
	}, nil
}

type orderedRunStep struct {
	orderAt int64
	seq     int
	step    *v1.RunStep
}

func (h *runServiceHandler) GetRunSteps(ctx context.Context, req *v1.GetRunStepsRequest) (*v1.GetRunStepsResponse, error) {
	row, err := h.loadRunForCaller(ctx, req.GetRunId())
	if err != nil {
		return nil, err
	}
	run := row.run

	var collected []orderedRunStep
	seqCounter := 0
	addStep := func(orderAt int64, st *v1.RunStep) {
		seqCounter++
		collected = append(collected, orderedRunStep{orderAt: orderAt, seq: seqCounter, step: st})
	}

	// 1. Automation runs store persisted step execution results inside the run summary JSON envelope.
	if env, ok := decodeAutomationSummaryEnvelope(row.rawSummary); ok && len(env.Steps) > 0 {
		for _, st := range env.Steps {
			kind := normalizeAutomationRunStepKind(st)
			title := strings.TrimSpace(st.StepName)
			if title == "" {
				title = strings.TrimSpace(st.StepID)
			}
			detail := strings.TrimSpace(st.Output)
			if detail == "" {
				detail = strings.TrimSpace(st.Error)
			}
			refID := st.StepID
			switch {
			case st.BuildJobID != "":
				refID = st.BuildJobID
			case st.ApprovalRefID != "":
				refID = st.ApprovalRefID
			case st.ProposalBatch != "":
				refID = st.ProposalBatch
			}
			step := &v1.RunStep{
				Kind:      kind,
				Title:     title,
				State:     st.State,
				StartedAt: run.StartedAt,
				EndedAt:   run.EndedAt,
				Detail:    detail,
				RefId:     refID,
			}
			addStep(row.startedAtVal, step)
		}
		return &v1.GetRunStepsResponse{Steps: finalizeRunSteps(collected)}, nil
	}

	seenApprovalIDs := map[string]bool{}
	seenBuildJobIDs := map[string]bool{}
	hasTextStep := false

	// 2. Turn runs: hydrate persisted stream events (plan, tools, approvals, text), build jobs,
	//    approvals, side effects, and agent messages for turn_id = run.ref_id.
	turnID := ""
	if run.GetKind() == v1.RunKind_RUN_KIND_TURN && run.GetRefId() != "" {
		turnID = run.GetRefId()
	}

	err = h.store.Read(ctx, func(r *store.Reader) error {
		if turnID != "" && run.GetThreadId() != "" {
			topic := "thread:" + run.GetThreadId()
			evRows, qerr := r.QueryContext(ctx,
				`SELECT seq, type, payload, at FROM event WHERE topic = ? ORDER BY seq ASC`, topic)
			if qerr != nil {
				return qerr
			}
			defer func() { _ = evRows.Close() }()

			toolIdxByCallID := map[string]int{}
			planSteps := []*v1.RunStep{}
			var planAt int64
			approvalIdxByID := map[string]int{}

			for evRows.Next() {
				var (
					seq     int64
					evType  string
					payload []byte
					at      int64
				)
				if serr := evRows.Scan(&seq, &evType, &payload, &at); serr != nil {
					return serr
				}
				var ev v1.Event
				if uerr := proto.Unmarshal(payload, &ev); uerr != nil {
					continue
				}
				switch evType {
				case "agent.plan":
					p := ev.GetAgentPlan()
					if p == nil || (p.GetTurnId() != "" && p.GetTurnId() != turnID) {
						continue
					}
					planSteps = planSteps[:0]
					planAt = at
					for i, ps := range p.GetSteps() {
						planSteps = append(planSteps, &v1.RunStep{
							Kind:      "plan",
							Title:     ps.GetTitle(),
							State:     ps.GetState(),
							StartedAt: proto.Int64(at),
							RefId:     fmt.Sprintf("%s:plan:%d", turnID, i+1),
						})
					}

				case "agent.tool.started", "agent.tool.updated", "agent.tool.ended":
					var tl *v1.AgentTool
					switch evType {
					case "agent.tool.started":
						tl = ev.GetAgentToolStarted()
					case "agent.tool.updated":
						tl = ev.GetAgentToolUpdated()
					case "agent.tool.ended":
						tl = ev.GetAgentToolEnded()
					}
					if tl == nil || (tl.GetTurnId() != "" && tl.GetTurnId() != turnID) {
						continue
					}
					callID := tl.GetCallId()
					title := strings.TrimSpace(tl.GetTitle())
					if title == "" {
						title = tl.GetTool()
					}
					detail := strings.TrimSpace(tl.GetOutputSummary())
					if detail == "" {
						detail = strings.TrimSpace(tl.GetInputSummary())
					}
					state := strings.TrimSpace(tl.GetState())
					if state == "" {
						if evType == "agent.tool.ended" {
							state = "succeeded"
						} else {
							state = "running"
						}
					}
					if idx, exists := toolIdxByCallID[callID]; exists && callID != "" {
						existing := collected[idx].step
						if title != "" {
							existing.Title = title
						}
						if state != "" {
							existing.State = state
						}
						if detail != "" {
							existing.Detail = detail
						}
						if evType == "agent.tool.ended" {
							existing.EndedAt = proto.Int64(at)
						}
					} else {
						st := &v1.RunStep{
							Kind:      "tool",
							Title:     title,
							State:     state,
							StartedAt: proto.Int64(at),
							Detail:    detail,
							RefId:     callID,
						}
						if evType == "agent.tool.ended" {
							st.EndedAt = proto.Int64(at)
						}
						addStep(at, st)
						if callID != "" {
							toolIdxByCallID[callID] = len(collected) - 1
						}
					}

				case "approval.requested", "approval.updated":
					ap := ev.GetApprovalRequested()
					if ap == nil {
						ap = ev.GetApprovalUpdated()
					}
					if ap == nil {
						continue
					}
					aid := ap.GetApprovalId()
					if idx, exists := approvalIdxByID[aid]; exists && aid != "" {
						collected[idx].step.State = ap.GetState()
						if ap.GetSummary() != "" {
							collected[idx].step.Detail = ap.GetSummary()
						}
						collected[idx].step.EndedAt = proto.Int64(at)
					} else {
						st := &v1.RunStep{
							Kind:      "approval",
							Title:     ap.GetCategory(),
							State:     ap.GetState(),
							StartedAt: proto.Int64(at),
							Detail:    ap.GetSummary(),
							RefId:     aid,
						}
						addStep(at, st)
						if aid != "" {
							approvalIdxByID[aid] = len(collected) - 1
							seenApprovalIDs[aid] = true
						}
					}

				case "agent.text.final":
					txt := ev.GetAgentTextFinal()
					if txt == nil || (txt.GetTurnId() != "" && txt.GetTurnId() != turnID) {
						continue
					}
					if strings.TrimSpace(txt.GetText()) != "" {
						hasTextStep = true
						addStep(at, &v1.RunStep{
							Kind:      "text",
							Title:     "Agent response",
							State:     "completed",
							StartedAt: run.StartedAt,
							EndedAt:   proto.Int64(at),
							Detail:    txt.GetText(),
							RefId:     turnID,
						})
					}
				}
			}
			if err := evRows.Err(); err != nil {
				return err
			}
			for _, ps := range planSteps {
				addStep(planAt, ps)
			}

			// Persisted build jobs linked to this turn.
			jobRows, jerr := r.QueryContext(ctx, `
				SELECT id, kind, cmd, state, enqueued_at, started_at, ended_at, COALESCE(summary, '')
				  FROM build_job
				 WHERE turn_id = ?
				 ORDER BY enqueued_at ASC, id ASC`, turnID)
			if jerr != nil {
				return jerr
			}
			defer func() { _ = jobRows.Close() }()
			for jobRows.Next() {
				var (
					jid, jkind, jcmd, jstate, jsum string
					enq                            int64
					jstart, jend                   sql.NullInt64
				)
				if serr := jobRows.Scan(&jid, &jkind, &jcmd, &jstate, &enq, &jstart, &jend, &jsum); serr != nil {
					return serr
				}
				seenBuildJobIDs[jid] = true
				st := &v1.RunStep{
					Kind:   "build_job",
					Title:  fmt.Sprintf("%s: %s", jkind, jcmd),
					State:  jstate,
					Detail: jsum,
					RefId:  jid,
				}
				orderAt := enq
				if jstart.Valid {
					st.StartedAt = proto.Int64(jstart.Int64)
					orderAt = jstart.Int64
				} else if enq > 0 {
					st.StartedAt = proto.Int64(enq)
				}
				if jend.Valid {
					st.EndedAt = proto.Int64(jend.Int64)
				}
				addStep(orderAt, st)
			}
			if err := jobRows.Err(); err != nil {
				return err
			}

			// Fallback persisted agent message when no agent.text.final event was recorded.
			if !hasTextStep {
				msgRows, merr := r.QueryContext(ctx, `
					SELECT id, COALESCE(text, ''), COALESCE(state, ''), COALESCE(created_at, 0)
					  FROM message
					 WHERE turn_id = ? AND kind = 'agent'
					 ORDER BY seq ASC`, turnID)
				if merr != nil {
					return merr
				}
				defer func() { _ = msgRows.Close() }()
				for msgRows.Next() {
					var mid, mtext, mstate string
					var mAt int64
					if serr := msgRows.Scan(&mid, &mtext, &mstate, &mAt); serr != nil {
						return serr
					}
					if strings.TrimSpace(mtext) == "" {
						continue
					}
					hasTextStep = true
					st := &v1.RunStep{
						Kind:   "text",
						Title:  "Agent response",
						State:  mstate,
						Detail: mtext,
						RefId:  mid,
					}
					if mAt > 0 {
						st.EndedAt = proto.Int64(mAt)
					}
					addStep(mAt, st)
				}
				if err := msgRows.Err(); err != nil {
					return err
				}
			}
		}

		// Persisted approval_ref rows linked to run.id or turn/ref_id.
		apRows, aerr := r.QueryContext(ctx, `
			SELECT id, COALESCE(category, ''), COALESCE(state, '')
			  FROM approval_ref
			 WHERE origin_id = ? OR (? != '' AND origin_id = ?)
			 ORDER BY id ASC`, run.GetId(), run.GetRefId(), run.GetRefId())
		if aerr != nil {
			return aerr
		}
		defer func() { _ = apRows.Close() }()
		for apRows.Next() {
			var aid, cat, st string
			if serr := apRows.Scan(&aid, &cat, &st); serr != nil {
				return serr
			}
			if seenApprovalIDs[aid] {
				continue
			}
			seenApprovalIDs[aid] = true
			addStep(row.startedAtVal, &v1.RunStep{
				Kind:      "approval",
				Title:     cat,
				State:     st,
				StartedAt: run.StartedAt,
				RefId:     aid,
			})
		}
		if err := apRows.Err(); err != nil {
			return err
		}

		// Persisted side_effect rows linked to this run or turn.
		seRows, serr := r.QueryContext(ctx, `
			SELECT id, kind, target, state, COALESCE(result, ''), COALESCE(created_at, 0), COALESCE(updated_at, 0)
			  FROM side_effect
			 WHERE origin_id = ? OR (? != '' AND origin_id = ?)
			 ORDER BY COALESCE(created_at, 0) ASC, id ASC`, run.GetId(), run.GetRefId(), run.GetRefId())
		if serr != nil {
			return serr
		}
		defer func() { _ = seRows.Close() }()
		for seRows.Next() {
			var sid, skind, starget, sstate, sres string
			var cAt, uAt int64
			if err := seRows.Scan(&sid, &skind, &starget, &sstate, &sres, &cAt, &uAt); err != nil {
				return err
			}
			st := &v1.RunStep{
				Kind:   "tool",
				Title:  fmt.Sprintf("%s: %s", skind, starget),
				State:  sstate,
				Detail: sres,
				RefId:  sid,
			}
			if cAt > 0 {
				st.StartedAt = proto.Int64(cAt)
			}
			if uAt > 0 {
				st.EndedAt = proto.Int64(uAt)
			}
			addStep(cAt, st)
		}
		if err := seRows.Err(); err != nil {
			return err
		}

		// 3. Report runs: hydrate persisted report row linked by run_id or ref_id.
		if run.GetKind() == v1.RunKind_RUN_KIND_REPORT || strings.EqualFold(row.rawKind, "reporter") {
			var repID, repKind, repDay, repState, repBody string
			rerr := r.QueryRowContext(ctx, `
				SELECT id, COALESCE(kind, ''), COALESCE(day, ''), COALESCE(state, ''), COALESCE(body, '')
				  FROM report
				 WHERE run_id = ? OR (? != '' AND id = ?)
				 LIMIT 1`, run.GetId(), run.GetRefId(), run.GetRefId()).
				Scan(&repID, &repKind, &repDay, &repState, &repBody)
			if rerr == nil {
				title := strings.TrimSpace(repKind)
				if repDay != "" {
					title = strings.TrimSpace(title + " (" + repDay + ")")
				}
				if title == "" {
					title = repID
				}
				state := repState
				if state == "" {
					state = run.GetState()
				}
				hasTextStep = true
				addStep(row.startedAtVal, &v1.RunStep{
					Kind:      "text",
					Title:     title,
					State:     state,
					StartedAt: run.StartedAt,
					EndedAt:   run.EndedAt,
					Detail:    repBody,
					RefId:     repID,
				})
			} else if !errors.Is(rerr, sql.ErrNoRows) {
				return rerr
			}
		}

		return nil
	})
	if err != nil {
		return nil, err
	}
	_ = seenBuildJobIDs

	// If a report/generic run has a persisted summary with no separate child rows, expose it as its step.
	if len(collected) == 0 && !hasTextStep && strings.TrimSpace(run.GetSummary()) != "" {
		title := strings.TrimSpace(row.rawKind)
		if run.GetRefId() != "" {
			title = strings.TrimSpace(title + " " + run.GetRefId())
		}
		addStep(row.startedAtVal, &v1.RunStep{
			Kind:      "text",
			Title:     title,
			State:     run.GetState(),
			StartedAt: run.StartedAt,
			EndedAt:   run.EndedAt,
			Detail:    run.GetSummary(),
			RefId:     run.GetRefId(),
		})
	}

	return &v1.GetRunStepsResponse{Steps: finalizeRunSteps(collected)}, nil
}

func finalizeRunSteps(items []orderedRunStep) []*v1.RunStep {
	sort.SliceStable(items, func(i, j int) bool {
		if items[i].orderAt != items[j].orderAt {
			return items[i].orderAt < items[j].orderAt
		}
		return items[i].seq < items[j].seq
	})
	out := make([]*v1.RunStep, 0, len(items))
	for i, it := range items {
		it.step.Index = int32(i + 1)
		out = append(out, it.step)
	}
	return out
}

func normalizeAutomationRunStepKind(st automationStepSummary) string {
	if st.BuildJobID != "" {
		return "build_job"
	}
	if st.ApprovalRefID != "" {
		return "approval"
	}
	switch strings.ToLower(strings.TrimSpace(st.Kind)) {
	case "build", "build_job", "ci":
		return "build_job"
	case "approval", "review":
		return "approval"
	case "plan":
		return "plan"
	case "tool", "action", "webhook", "git", "feishu", "hermes":
		return "tool"
	default:
		return "text"
	}
}

func (h *runServiceHandler) ListSideEffects(ctx context.Context, req *v1.ListSideEffectsRequest) (*v1.ListSideEffectsResponse, error) {
	var (
		where []string
		args  []any
	)
	if tid := strings.TrimSpace(req.GetThreadId()); tid != "" {
		where = append(where, `thread_id = ?`)
		args = append(args, tid)
	}
	if rid := strings.TrimSpace(req.GetRunId()); rid != "" {
		where = append(where, `origin_id = ?`)
		args = append(args, rid)
	}
	if len(req.GetState()) > 0 {
		phs := make([]string, 0, len(req.GetState()))
		for _, st := range req.GetState() {
			if name := sideEffectStateToSQL(st); name != "" {
				phs = append(phs, "?")
				args = append(args, name)
			}
		}
		if len(phs) > 0 {
			where = append(where, `LOWER(state) IN (`+strings.Join(phs, ",")+`)`)
		}
	}

	query := `SELECT id, COALESCE(thread_id,''), kind, target, state, attempts, COALESCE(result,''), COALESCE(created_at,0), COALESCE(updated_at,0) FROM side_effect`
	if len(where) > 0 {
		query += ` WHERE ` + strings.Join(where, " AND ")
	}
	query += ` ORDER BY COALESCE(created_at,0) DESC, id DESC LIMIT 100`

	var out []*v1.SideEffect
	err := h.store.Read(ctx, func(r *store.Reader) error {
		rows, err := r.QueryContext(ctx, query, args...)
		if err != nil {
			return err
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			var se v1.SideEffect
			var stateStr string
			var createdAt, updatedAt int64
			if err := rows.Scan(&se.Id, &se.ThreadId, &se.Kind, &se.Target, &stateStr, &se.Attempts, &se.Result, &createdAt, &updatedAt); err != nil {
				return err
			}
			se.State = parseSideEffectState(stateStr)
			se.CreatedAt = createdAt
			se.UpdatedAt = updatedAt
			out = append(out, &se)
		}
		return rows.Err()
	})
	if err != nil {
		return nil, err
	}
	return &v1.ListSideEffectsResponse{SideEffects: out}, nil
}

func parseRunKind(k string) v1.RunKind {
	switch strings.ToLower(strings.TrimSpace(k)) {
	case "turn":
		return v1.RunKind_RUN_KIND_TURN
	case "automation":
		return v1.RunKind_RUN_KIND_AUTOMATION
	case "report", "reporter":
		return v1.RunKind_RUN_KIND_REPORT
	default:
		return v1.RunKind_RUN_KIND_UNSPECIFIED
	}
}

func parseTurnState(s string) v1.TurnState {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "pending":
		return v1.TurnState_TURN_STATE_PENDING
	case "starting":
		return v1.TurnState_TURN_STATE_STARTING
	case "running":
		return v1.TurnState_TURN_STATE_RUNNING
	case "steering":
		return v1.TurnState_TURN_STATE_STEERING
	case "waiting":
		return v1.TurnState_TURN_STATE_WAITING
	case "completed":
		return v1.TurnState_TURN_STATE_COMPLETED
	case "failed":
		return v1.TurnState_TURN_STATE_FAILED
	case "stopped":
		return v1.TurnState_TURN_STATE_STOPPED
	case "interrupted":
		return v1.TurnState_TURN_STATE_INTERRUPTED
	default:
		return v1.TurnState_TURN_STATE_UNSPECIFIED
	}
}

func parseSideEffectState(s string) v1.SideEffectState {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "planned":
		return v1.SideEffectState_SIDE_EFFECT_STATE_PLANNED
	case "executing":
		return v1.SideEffectState_SIDE_EFFECT_STATE_EXECUTING
	case "confirmed", "succeeded":
		return v1.SideEffectState_SIDE_EFFECT_STATE_CONFIRMED
	case "failed":
		return v1.SideEffectState_SIDE_EFFECT_STATE_FAILED
	case "uncertain":
		return v1.SideEffectState_SIDE_EFFECT_STATE_UNCERTAIN
	case "discarded", "resolved":
		return v1.SideEffectState_SIDE_EFFECT_STATE_DISCARDED
	default:
		return v1.SideEffectState_SIDE_EFFECT_STATE_UNSPECIFIED
	}
}

func sideEffectStateToSQL(st v1.SideEffectState) string {
	switch st {
	case v1.SideEffectState_SIDE_EFFECT_STATE_PLANNED:
		return "planned"
	case v1.SideEffectState_SIDE_EFFECT_STATE_EXECUTING:
		return "executing"
	case v1.SideEffectState_SIDE_EFFECT_STATE_CONFIRMED:
		return "confirmed"
	case v1.SideEffectState_SIDE_EFFECT_STATE_FAILED:
		return "failed"
	case v1.SideEffectState_SIDE_EFFECT_STATE_UNCERTAIN:
		return "uncertain"
	case v1.SideEffectState_SIDE_EFFECT_STATE_DISCARDED:
		return "discarded"
	default:
		return ""
	}
}
