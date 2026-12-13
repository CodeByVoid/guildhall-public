package automation

import (
	"context"
	"fmt"
	"strings"

	v1 "github.com/CodeByVoid/guildhall/backend/gen/guildhall/v1"
	"github.com/CodeByVoid/guildhall/backend/internal/adapters"
	"github.com/CodeByVoid/guildhall/backend/internal/alerts"
	"github.com/CodeByVoid/guildhall/backend/internal/audit"
	"github.com/CodeByVoid/guildhall/backend/internal/backlog"
	"github.com/CodeByVoid/guildhall/backend/internal/buildq"
	"github.com/CodeByVoid/guildhall/backend/internal/ledger"
	"github.com/CodeByVoid/guildhall/backend/internal/policy"
	"github.com/CodeByVoid/guildhall/backend/internal/scheduler"
	"github.com/CodeByVoid/guildhall/backend/internal/store"
)

// ---------- PolicyAuthorizer adapter (*policy.Engine) ----------

// NewPolicyAuthorizer adapts *policy.Engine onto PolicyAuthorizer without querying `role_grant`
// directly from internal/automation (AGENTS.md §4).
func NewPolicyAuthorizer(eng *policy.Engine) PolicyAuthorizer {
	if eng == nil {
		return nil
	}
	return policyAuthorizer{eng: eng}
}

type policyAuthorizer struct {
	eng *policy.Engine
}

func (p policyAuthorizer) LoadActor(ctx context.Context, memberID string) (policy.Actor, error) {
	return p.eng.LoadActor(ctx, memberID)
}

func (p policyAuthorizer) Allow(ctx context.Context, memberID, permission, scope string) (bool, error) {
	return p.eng.Allow(ctx, memberID, permission, scope)
}

func (p policyAuthorizer) Evaluate(ctx context.Context, req policy.Request) policy.Decision {
	return p.eng.Evaluate(ctx, req)
}

func (p policyAuthorizer) ClassifyRedLine(text string) policy.RedLineResult {
	return p.eng.ClassifyRedLine(text)
}

// ---------- AuditSink adapter (*audit.Log) ----------

// NewAuditLogSink adapts *audit.Log onto TxAuditSink.
func NewAuditLogSink(log *audit.Log) TxAuditSink {
	if log == nil {
		return nil
	}
	return auditLogSink{log: log}
}

type auditLogSink struct {
	log *audit.Log
}

func (a auditLogSink) Record(ctx context.Context, ev AuditEvent) error {
	actor := ev.Actor
	if actor == "" {
		actor = "system"
	}
	_, err := a.log.Append(ctx, audit.Entry{
		Actor:   actor,
		Action:  ev.Action,
		Target:  ev.Target,
		Details: ev.Details,
	})
	return err
}

func (a auditLogSink) RecordTx(ctx context.Context, w *store.Writer, ev AuditEvent) error {
	actor := ev.Actor
	if actor == "" {
		actor = "system"
	}
	_, err := a.log.AppendTx(ctx, w, audit.Entry{
		Actor:   actor,
		Action:  ev.Action,
		Target:  ev.Target,
		Details: ev.Details,
	})
	return err
}

// ---------- AlertRaiser adapter (*alerts.Service) ----------

// NewAlertsServiceRaiser adapts *alerts.Service onto AlertRaiser (WP-182 boundary rule:
// only internal/alerts writes to SQLite table `alert`).
func NewAlertsServiceRaiser(svc *alerts.Service) AlertRaiser {
	if svc == nil {
		return nil
	}
	return alertsServiceRaiser{svc: svc}
}

type alertsServiceRaiser struct {
	svc *alerts.Service
}

func (a alertsServiceRaiser) Raise(ctx context.Context, in AlertInput) error {
	_, err := a.svc.Raise(ctx, alerts.RaiseInput{
		Kind:       in.Kind,
		Severity:   in.Severity,
		Source:     in.Source,
		SubjectRef: in.SubjectRef,
		TitleKey:   in.TitleKey,
		DedupeKey:  in.DedupeKey,
		Detail:     in.Detail,
	})
	return err
}

func (a alertsServiceRaiser) Clear(ctx context.Context, dedupeKey string) error {
	_, _, err := a.svc.Clear(ctx, dedupeKey)
	return err
}

// ---------- KillSwitchPort adapter (*ledger.Service) ----------

// NewLedgerKillSwitchAdapter adapts *ledger.Service onto KillSwitchPort so automation intake
// and execution strictly enforce P13 kill-switch scopes (`all`, `project:<id>`, `member:<id>`).
func NewLedgerKillSwitchAdapter(svc *ledger.Service) KillSwitchPort {
	if svc == nil {
		return nil
	}
	return ledgerKillSwitchAdapter{svc: svc}
}

type ledgerKillSwitchAdapter struct {
	svc *ledger.Service
}

func (l ledgerKillSwitchAdapter) IsPaused(ctx context.Context, projectID, ownerID, automationID string) (bool, string, string) {
	st, err := l.svc.GetKillSwitch(ctx)
	if err != nil || !st.On {
		return false, "", ""
	}
	if killSwitchScopeMatches(st.Scope, projectID, ownerID, automationID) {
		return true, st.Scope, st.Reason
	}
	return false, "", ""
}

func (l ledgerKillSwitchAdapter) IsBuildIntakePaused(_ context.Context, projectID string) bool {
	if projectID == "" {
		return l.svc.IsOptionalBuildPaused()
	}
	return l.svc.IsOptionalBuildPaused("project:" + projectID)
}

func killSwitchScopeMatches(scope, projectID, ownerID, automationID string) bool {
	scope = strings.TrimSpace(scope)
	if scope == "" || scope == "all" {
		return true
	}
	if id, ok := strings.CutPrefix(scope, "project:"); ok {
		return projectID != "" && id == projectID
	}
	if id, ok := strings.CutPrefix(scope, "member:"); ok {
		return ownerID != "" && id == ownerID
	}
	if id, ok := strings.CutPrefix(scope, "automation:"); ok {
		return automationID != "" && id == automationID
	}
	return false
}

// ---------- BuildQueue adapter (*buildq.Queue) ----------

// NewBuildQueueAdapter adapts *buildq.Queue onto BuildQueue so every automation build step
// flows strictly through the global single-slot hub build queue.
func NewBuildQueueAdapter(q *buildq.Queue) BuildQueue {
	if q == nil {
		return nil
	}
	return buildQueueAdapter{q: q}
}

type buildQueueAdapter struct {
	q *buildq.Queue
}

func (b buildQueueAdapter) Submit(ctx context.Context, spec buildq.SubmitSpec) (*buildq.Job, error) {
	return b.q.Submit(ctx, spec)
}

func (b buildQueueAdapter) GetJob(ctx context.Context, jobID string) (*buildq.Job, error) {
	return b.q.GetJob(ctx, jobID)
}

// ---------- BacklogCreator adapter (*backlog.Service) ----------

// NewBacklogCreatorAdapter adapts *backlog.Service onto BacklogCreator for applying human-confirmed
// P8 meeting-notes backlog/action proposals.
func NewBacklogCreatorAdapter(svc *backlog.Service) BacklogCreator {
	if svc == nil {
		return nil
	}
	return backlogCreatorAdapter{svc: svc}
}

type backlogCreatorAdapter struct {
	svc *backlog.Service
}

func (b backlogCreatorAdapter) CreateBacklogItem(ctx context.Context, in BacklogProposalInput) (string, error) {
	fields := map[string]any{
		"title":       in.Title,
		"description": in.Description,
		"source":      "meeting_notes_p8",
	}
	if in.Priority != "" {
		fields["priority"] = in.Priority
	}
	if in.SuggestedOwner != "" {
		fields["owner"] = in.SuggestedOwner
	}
	item, err := b.svc.CreateItem(ctx, backlog.CreateItemInput{
		ActorID:        in.ActorID,
		ProjectID:      in.ProjectID,
		Title:          in.Title,
		Fields:         fields,
		Column:         "todo",
		IdempotencyKey: in.IdempotencyKey,
	})
	if err != nil {
		return "", err
	}
	return item.ID, nil
}

// ---------- SchedulerPort adapter (*scheduler.Scheduler) ----------

// NewSchedulerAdapter adapts *scheduler.Scheduler onto SchedulerPort.
func NewSchedulerAdapter(s *scheduler.Scheduler) SchedulerPort {
	if s == nil {
		return nil
	}
	return s
}

// ---------- HermesAdapterRunner (adapts adapters.Adapter onto HermesRunner) ----------

// HermesAdapterRunner adapts an `adapters.Adapter` (specifically `*hermes.Adapter`) onto
// `automation.HermesRunner`. Per Dev Plan §0.2 item 2 and item 5, guildd makes no direct model
// calls and never includes sender identity in prompt text or tool arguments.
type HermesAdapterRunner struct {
	Adapter      adapters.Adapter
	DefaultOrgID string
	DefaultModel string
	MCPURL       string
}

var _ HermesRunner = (*HermesAdapterRunner)(nil)

// RunStep dispatches one Hermes session/turn for an automation step and collects output & usage.
func (r *HermesAdapterRunner) RunStep(ctx context.Context, req HermesRunRequest) (HermesRunResult, error) {
	if r == nil || r.Adapter == nil {
		return HermesRunResult{}, ErrBackendDown
	}
	profile := strings.TrimSpace(req.Profile)
	if profile == "" {
		profile = "coordinator"
	}
	orgID := r.DefaultOrgID
	if orgID == "" {
		orgID = "org_default"
	}
	mcpURL := r.MCPURL
	if mcpURL == "" {
		mcpURL = "http://127.0.0.1:8481/mcp"
	}

	sessRef, err := r.Adapter.EnsureSession(ctx, adapters.SessionSpec{
		ThreadID:  fmt.Sprintf("aut:%s:%s", req.AutomationID, req.RunID),
		ProjectID: req.ProjectID,
		OrgID:     orgID,
		Role:      profile,
		Profile:   profile,
		Model:     r.DefaultModel,
		MCPURL:    mcpURL,
	})
	if err != nil {
		return HermesRunResult{}, fmt.Errorf("automation: ensure hermes session: %w", err)
	}

	handle, err := r.Adapter.StartTurn(ctx, sessRef, adapters.TurnInput{
		TurnID:        fmt.Sprintf("%s_%s", req.RunID, req.StepID),
		Text:          req.Prompt,
		SystemContext: req.SystemContext,
		MCPURL:        mcpURL,
		Model:         r.DefaultModel,
	})
	if err != nil {
		return HermesRunResult{}, fmt.Errorf("automation: start hermes step: %w", err)
	}

	var (
		deltaBuf strings.Builder
		finalTxt string
		res      = HermesRunResult{
			HermesRunID:       handle.RunID,
			Model:             sessRef.Model,
			ProviderAccountID: sessRef.ProviderAccountID,
		}
	)
	if res.Model == "" {
		res.Model = r.DefaultModel
	}

	events := r.Adapter.Events(handle)
	for {
		select {
		case <-ctx.Done():
			_ = r.Adapter.Interrupt(context.Background(), handle)
			return res, ctx.Err()
		case ev, ok := <-events:
			if !ok {
				if finalTxt != "" {
					res.Output = finalTxt
				} else {
					res.Output = deltaBuf.String()
				}
				return res, nil
			}
			if ev.Usage != nil {
				res.TokensIn += ev.Usage.TokensIn
				res.TokensOut += ev.Usage.TokensOut
				res.CostMicro += ev.Usage.CostMicro
				if ev.Usage.Model != "" {
					res.Model = ev.Usage.Model
				}
				if ev.Usage.AccountID != "" {
					res.ProviderAccountID = ev.Usage.AccountID
				}
			}
			switch ev.Kind {
			case "agent.text.delta":
				if t, ok := ev.Payload.(*v1.AgentText); ok && t != nil {
					deltaBuf.WriteString(t.GetText())
				}
			case "agent.text.final":
				if t, ok := ev.Payload.(*v1.AgentText); ok && t != nil {
					finalTxt = t.GetText()
				}
			case "turn.ended":
				if finalTxt != "" {
					res.Output = finalTxt
				} else {
					res.Output = deltaBuf.String()
				}
				if ev.Outcome != nil && strings.EqualFold(ev.Outcome.State, "failed") {
					msg := ev.Outcome.ErrorMessage
					if msg == "" {
						msg = ev.Outcome.EndReason
					}
					if msg == "" {
						msg = "hermes step failed"
					}
					return res, fmt.Errorf("automation: hermes step %s failed: %s", req.StepID, msg)
				}
				return res, nil
			}
		}
	}
}
