package library

import (
	"context"

	"github.com/CodeByVoid/guildhall/backend/internal/audit"
	"github.com/CodeByVoid/guildhall/backend/internal/automation"
	"github.com/CodeByVoid/guildhall/backend/internal/policy"
	"github.com/CodeByVoid/guildhall/backend/internal/store"
)

// NewPolicyAuthorizer adapts *policy.Engine onto PolicyAuthorizer without querying `role_grant`
// directly from internal/library (AGENTS.md §4).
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

func (p policyAuthorizer) CanReadThread(ctx context.Context, actor policy.Actor, target policy.Target) policy.Decision {
	return p.eng.CanReadThread(ctx, actor, target)
}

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

// NewAutomationDraftCreator adapts *automation.Service onto AutomationDraftCreator so library
// workflow templates instantiate directly as Draft automations in the target project.
func NewAutomationDraftCreator(svc *automation.Service) AutomationDraftCreator {
	if svc == nil {
		return nil
	}
	return automationDraftCreator{svc: svc}
}

type automationDraftCreator struct {
	svc *automation.Service
}

func (a automationDraftCreator) CreateDraftFromTemplate(ctx context.Context, in AutomationDraftInput) (AutomationDraftResult, error) {
	draft, err := a.svc.SaveDraft(ctx, automation.SaveDraftInput{
		ActorID:        in.ActorID,
		IdempotencyKey: in.IdempotencyKey,
		ProjectID:      in.ProjectID,
		Name:           in.Name,
		Autonomy:       in.Autonomy,
		DefinitionJSON: in.DefinitionJSON,
	})
	if err != nil {
		return AutomationDraftResult{}, err
	}
	return AutomationDraftResult{
		AutomationID: draft.ID,
		Version:      draft.Version,
		State:        draft.State,
	}, nil
}
