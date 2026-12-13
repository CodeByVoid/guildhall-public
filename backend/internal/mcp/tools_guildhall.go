package mcp

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/oklog/ulid/v2"
	"go.yaml.in/yaml/v3"

	"github.com/CodeByVoid/guildhall/backend/internal/feishu"
	"github.com/CodeByVoid/guildhall/backend/internal/outbox"
	"github.com/CodeByVoid/guildhall/backend/internal/policy"
)

func (s *Server) registerGuildHallTools() {
	s.registry.register(&ToolDef{
		Name:        "guildhall.request_approval",
		Description: "Submit a red-line approval request to the Chairman in Feishu via the outbox and pause the turn until decided.",
		InputSchema: objSchema(map[string]any{
			"category": strEnumProp(
				"Red-line category",
				string(policy.RedLineBudgetRaise),
				string(policy.RedLineDestructiveOps),
				string(policy.RedLineSecretExfiltration),
				string(policy.RedLineLegalExternal),
				string(policy.RedLineOrgPolicyChange),
				string(policy.RedLineStorePublish),
			),
			"summary":     strProp("Clear summary of the requested red-line action"),
			"title":       strProp("Optional short title"),
			"payload_ref": strProp("Optional blob digest or reference ID"),
			"deadline_ms": intProp("Optional deadline timestamp in ms UTC"),
		}, "category", "summary"),
		AllowedCallers:     callersCDSXA,
		Effect:             EffectOutbox,
		RequiredPermission: "thread.ask_shared",
		DataClass:          policy.DataClassInternal,
		Handler:            s.handleGuildHallRequestApproval,
	})

	s.registry.register(&ToolDef{
		Name:        "guildhall.create_work_order",
		Description: "Create a Hermes Work Order from a validated YAML contract (Hermes coordinator only).",
		InputSchema: objSchema(map[string]any{
			"yaml":  strProp("Work Order YAML contract"),
			"title": strProp("Optional short title"),
		}, "yaml"),
		AllowedCallers:     callersCS,
		Effect:             EffectInternal,
		RequiredPermission: "thread.ask_shared",
		DataClass:          policy.DataClassInternal,
		Handler:            s.handleGuildHallCreateWorkOrder,
	})

	s.registry.register(&ToolDef{
		Name:        "guildhall.work_order.status",
		Description: "Query the status of a Hermes Work Order (Hermes coordinator only).",
		InputSchema: objSchema(map[string]any{
			"work_order_id": strProp("Work Order ID (wo_...)"),
			"id":            strProp("Alias for work_order_id"),
		}),
		AllowedCallers:     callersCS,
		Effect:             EffectRead,
		RequiredPermission: "thread.ask_shared",
		AllowReadOnly:      true,
		DataClass:          policy.DataClassInternal,
		Handler:            s.handleGuildHallWorkOrderStatus,
	})

	s.registry.register(&ToolDef{
		Name:        "guildhall.ask_question",
		Description: "Mark the current thread as Needs input and ask the team a clarifying question.",
		InputSchema: objSchema(map[string]any{
			"text":    strProp("Question for the team"),
			"options": strArrProp("Optional suggested answer options"),
		}, "text"),
		AllowedCallers:     callersCDSX,
		Effect:             EffectInternal,
		RequiredPermission: "thread.ask_shared",
		DataClass:          policy.DataClassInternal,
		Handler:            s.handleGuildHallAskQuestion,
	})

	s.registry.register(&ToolDef{
		Name:        "guildhall.pin_decision",
		Description: "Pin an agreed decision to the current thread's decision log.",
		InputSchema: objSchema(map[string]any{
			"message_seq": intProp("Optional thread message sequence number"),
			"message_id":  strProp("Optional message ID"),
			"what":        strProp("What was decided"),
			"why":         strProp("Rationale behind the decision"),
		}, "what", "why"),
		AllowedCallers:     callersCSX,
		Effect:             EffectInternal,
		RequiredPermission: "thread.ask_shared",
		DataClass:          policy.DataClassInternal,
		Handler:            s.handleGuildHallPinDecision,
	})

	s.registry.register(&ToolDef{
		Name:        "guildhall.thread.status",
		Description: "Inspect the current thread's status, active turn, recent decisions, and open Work Orders.",
		InputSchema: objSchema(map[string]any{
			"thread_id": strProp("Optional thread ID (defaults to current bound thread)"),
		}),
		AllowedCallers:     callersAll,
		Effect:             EffectRead,
		RequiredPermission: "thread.ask_shared",
		AllowReadOnly:      true,
		DataClass:          policy.DataClassInternal,
		Handler:            s.handleGuildHallThreadStatus,
	})

	s.registry.register(&ToolDef{
		Name:        "guildhall.update_catchup",
		Description: "Update a shared thread's catch-up summary card (Hermes reporter only).",
		InputSchema: objSchema(map[string]any{
			"thread_id":      strProp("Target shared thread ID (defaults to bound thread)"),
			"summary":        strProp("Concise catch-up summary"),
			"open_questions": strArrProp("Optional open questions"),
			"next_steps":     strArrProp("Optional next steps"),
			"fields":         objProp("Optional structured catch-up fields"),
		}, "summary"),
		AllowedCallers: callersR,
		Effect:         EffectInternal,
		DataClass:      policy.DataClassInternal,
		Handler:        s.handleGuildHallUpdateCatchup,
	})

	s.registry.register(&ToolDef{
		Name:        "guildhall.submit_draft",
		Description: "Validate and store a structured report draft (Hermes reporter only).",
		InputSchema: objSchema(map[string]any{
			"report_kind": strEnumProp("Report type", "daily_brief", "daily_report", "weekly_report", "handoff", "stage_summary", "custom"),
			"scope":       strProp("Optional project or org scope"),
			"day":         strProp("Optional YYYY-MM-DD report date"),
			"draft":       objProp("Structured JSON report draft"),
		}, "report_kind", "draft"),
		AllowedCallers: callersR,
		Effect:         EffectInternal,
		DataClass:      policy.DataClassInternal,
		Handler:        s.handleGuildHallSubmitDraft,
	})
}

func (s *Server) handleGuildHallRequestApproval(ctx context.Context, call ToolCallContext, args map[string]any) (any, error) {
	cat := policy.RedLineCategory(argString(args, "category"))
	if !policy.ValidRedLineCategory(cat) {
		return nil, errInvalidArg(fmt.Sprintf("category %q is not a recognized red-line category", cat))
	}
	summary := argString(args, "summary")
	title := argString(args, "title")
	if title == "" {
		title = fmt.Sprintf("Red-line approval: %s", cat)
	}
	approvalID := "apr_" + ulid.Make().String()

	payloadBytes, err := json.Marshal(feishu.OutboxApprovalPayload{
		ApprovalID: approvalID,
		Kind:       feishu.ApprovalKindRedLine,
		Category:   string(cat),
		ThreadID:   call.Binding.ThreadID,
		Deadline:   argInt64(args, "deadline_ms", 0),
		Title:      s.filter.FilterText(title),
		Summary:    s.filter.FilterText(summary),
		FormJSON:   argString(args, "payload_ref"),
	})
	if err != nil {
		return nil, fmt.Errorf("mcp: marshal approval payload: %w", err)
	}
	target := "approval:" + call.Binding.ThreadID
	if call.Binding.ThreadID == "" {
		target = "approval:" + bindingKeyID(call.Binding)
	}
	res, err := s.planAndWaitOutbox(ctx, outbox.PlanRequest{
		OriginKind:  "turn",
		OriginID:    bindingKeyID(call.Binding),
		ThreadID:    call.Binding.ThreadID,
		InitiatorID: call.Binding.InitiatorID,
		Kind:        outbox.KindFeishuApprovalRequest,
		Target:      target,
		Payload:     payloadBytes,
	})
	if err != nil {
		return nil, err
	}
	if s.deps.GuildHall != nil {
		_ = s.deps.GuildHall.MarkTurnWaitingApproval(ctx, call.Binding.TurnID, call.Binding.ThreadID, approvalID, string(cat))
	}
	res["approval_id"] = approvalID
	res["category"] = string(cat)
	res["waiting_for"] = "chairman_feishu"
	return res, nil
}

func (s *Server) handleGuildHallCreateWorkOrder(ctx context.Context, call ToolCallContext, args map[string]any) (any, error) {
	if s.deps.GuildHall == nil {
		return nil, errPortUnavailable("guildhall.create_work_order")
	}
	rawYAML := argRawString(args, "yaml")
	if strings.TrimSpace(rawYAML) == "" {
		return nil, errInvalidArg("yaml contract must not be empty")
	}
	var doc map[string]any
	if err := yaml.Unmarshal([]byte(rawYAML), &doc); err != nil || len(doc) == 0 {
		return nil, errInvalidArg("work order yaml must be a valid non-empty YAML mapping")
	}
	hasCoreField := false
	for _, k := range []string{"goal", "task", "summary", "objective", "title"} {
		if v, ok := doc[k].(string); ok && strings.TrimSpace(v) != "" {
			hasCoreField = true
			break
		}
	}
	if !hasCoreField {
		return nil, errInvalidArg("work order yaml must define a non-empty goal, task, summary, objective, or title")
	}

	rec, err := s.deps.GuildHall.CreateWorkOrder(ctx, WorkOrderInput{
		TurnID:      call.Binding.TurnID,
		ThreadID:    call.Binding.ThreadID,
		ProjectID:   call.Binding.ProjectID,
		InitiatorID: call.Binding.InitiatorID,
		Title:       argString(args, "title"),
		YAML:        rawYAML,
	})
	if err != nil {
		return nil, FromError(err)
	}
	out := map[string]any{
		"work_order_id": rec.ID,
		"state":         rec.State,
	}
	if rec.KanbanRef != "" {
		out["kanban_ref"] = rec.KanbanRef
	}
	if s.deps.GuildHall.IsExclusiveWindowActive(ctx) {
		out["held_for_exclusive_window"] = true
	}
	return out, nil
}

func (s *Server) handleGuildHallWorkOrderStatus(ctx context.Context, _ ToolCallContext, args map[string]any) (any, error) {
	if s.deps.GuildHall == nil {
		return nil, errPortUnavailable("guildhall.work_order.status")
	}
	id := argString(args, "work_order_id", "id")
	if id == "" {
		return nil, errInvalidArg("work_order_id is required")
	}
	rec, err := s.deps.GuildHall.GetWorkOrderStatus(ctx, id)
	if err != nil {
		return nil, FromError(err)
	}
	return rec, nil
}

func (s *Server) handleGuildHallAskQuestion(ctx context.Context, call ToolCallContext, args map[string]any) (any, error) {
	if s.deps.GuildHall == nil {
		return nil, errPortUnavailable("guildhall.ask_question")
	}
	threadID := call.Binding.ThreadID
	if threadID == "" {
		return nil, errInvalidArg("bound thread_id is required")
	}
	text := argString(args, "text")
	options := argStringSlice(args, "options")
	if err := s.deps.GuildHall.AskQuestion(ctx, threadID, call.Binding.TurnID, text, options); err != nil {
		return nil, FromError(err)
	}
	return map[string]any{
		"thread_id": threadID,
		"status":    "Needs input",
	}, nil
}

func (s *Server) handleGuildHallPinDecision(ctx context.Context, call ToolCallContext, args map[string]any) (any, error) {
	if s.deps.GuildHall == nil {
		return nil, errPortUnavailable("guildhall.pin_decision")
	}
	threadID := call.Binding.ThreadID
	if threadID == "" {
		return nil, errInvalidArg("bound thread_id is required")
	}
	rec, err := s.deps.GuildHall.PinDecision(ctx, DecisionInput{
		ThreadID:   threadID,
		MessageID:  argString(args, "message_id"),
		MessageSeq: argInt64(args, "message_seq", 0),
		What:       argString(args, "what"),
		Why:        argString(args, "why"),
		Who:        call.Binding.InitiatorID,
	})
	if err != nil {
		return nil, FromError(err)
	}
	return rec, nil
}

func (s *Server) handleGuildHallThreadStatus(ctx context.Context, call ToolCallContext, args map[string]any) (any, error) {
	if s.deps.GuildHall == nil {
		return nil, errPortUnavailable("guildhall.thread.status")
	}
	threadID := argString(args, "thread_id")
	if threadID == "" {
		threadID = call.Binding.ThreadID
	}
	if threadID == "" {
		return nil, errInvalidArg("thread_id is required")
	}

	// Enforce private-thread isolation [D2] and project scope when reading another thread.
	if s.deps.ThreadInfo != nil && threadID != call.Binding.ThreadID {
		meta, found, err := s.deps.ThreadInfo.GetThreadMeta(ctx, threadID)
		if err != nil {
			return nil, FromError(err)
		}
		if found {
			if meta.Visibility == "private" && (call.Caller == CallerReporter || meta.CreatorID != call.Binding.InitiatorID) {
				return nil, errPermissionDenied(ReasonPrivateThread, "hard:private_thread", "private threads are accessible only to their creator")
			}
			if call.Binding.ProjectID != "" && meta.ProjectID != "" && meta.ProjectID != call.Binding.ProjectID {
				return nil, errPermissionDenied(ReasonRole, "thread:project_scope", "thread belongs to a different project")
			}
		}
	}

	view, err := s.deps.GuildHall.GetThreadStatus(ctx, threadID)
	if err != nil {
		return nil, FromError(err)
	}
	if view.Visibility == "private" && (call.Caller == CallerReporter || (call.HasThread && call.ThreadMeta.CreatorID != call.Binding.InitiatorID)) {
		return nil, errPermissionDenied(ReasonPrivateThread, "hard:private_thread", "private threads are accessible only to their creator")
	}
	return view, nil
}

func (s *Server) handleGuildHallUpdateCatchup(ctx context.Context, call ToolCallContext, args map[string]any) (any, error) {
	if s.deps.Reporter == nil {
		return nil, errPortUnavailable("guildhall.update_catchup")
	}
	threadID := argString(args, "thread_id")
	if threadID == "" {
		threadID = call.Binding.ThreadID
	}
	if threadID != "" && s.deps.ThreadInfo != nil {
		if meta, found, err := s.deps.ThreadInfo.GetThreadMeta(ctx, threadID); err == nil && found && meta.Visibility == "private" {
			return nil, errPermissionDenied(ReasonPrivateThread, "hard:private_thread", "reporter cannot update private threads")
		}
	}
	return s.deps.Reporter.UpdateCatchup(ctx, CatchupUpdateInput{
		ThreadID:      threadID,
		ProjectID:     call.Binding.ProjectID,
		Summary:       argString(args, "summary"),
		OpenQuestions: argStringSlice(args, "open_questions"),
		NextSteps:     argStringSlice(args, "next_steps"),
		Fields:        argMap(args, "fields"),
	})
}

func (s *Server) handleGuildHallSubmitDraft(ctx context.Context, call ToolCallContext, args map[string]any) (any, error) {
	if s.deps.Reporter == nil {
		return nil, errPortUnavailable("guildhall.submit_draft")
	}
	draft := argMap(args, "draft")
	if len(draft) == 0 {
		return nil, errInvalidArg("draft must be a non-empty structured JSON object")
	}
	// Validate minimal report output schema (Master Plan C6: draft validated against report schema).
	hasBody := false
	for _, k := range []string{"title", "summary", "sections", "items", "highlights"} {
		if _, ok := draft[k]; ok {
			hasBody = true
			break
		}
	}
	if !hasBody {
		return nil, errInvalidArg("report draft must include at least one of title, summary, sections, items, or highlights")
	}
	return s.deps.Reporter.SubmitDraft(ctx, DraftSubmitInput{
		RunID:      bindingKeyID(call.Binding),
		ProjectID:  call.Binding.ProjectID,
		ReportKind: argString(args, "report_kind"),
		Scope:      argString(args, "scope"),
		Day:        argString(args, "day"),
		Draft:      draft,
	})
}
