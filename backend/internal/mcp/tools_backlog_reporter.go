package mcp

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/CodeByVoid/guildhall/backend/internal/outbox"
	"github.com/CodeByVoid/guildhall/backend/internal/policy"
)

func (s *Server) registerBacklogAndReporterTools() {
	// ---------------- Backlog Tools ----------------
	s.registry.register(&ToolDef{
		Name:        "backlog.read",
		Description: "Read one backlog item by item_id or list items in the bound project.",
		InputSchema: objSchema(map[string]any{
			"item_id":    strProp("Optional backlog item ID; omit to list items"),
			"project_id": strProp("Optional project ID (must match bound project)"),
			"status":     strProp("Optional status filter"),
			"column":     strProp("Optional board column filter"),
			"limit":      intProp("Maximum items when listing (1..200, default 50)"),
		}),
		AllowedCallers:     callersCDSXA,
		Effect:             EffectRead,
		RequiredPermission: "thread.ask_shared",
		AllowReadOnly:      true,
		DataClass:          policy.DataClassInternal,
		Handler:            s.handleBacklogRead,
	})

	s.registry.register(&ToolDef{
		Name:        "backlog.list",
		Description: "List backlog items in the bound project.",
		InputSchema: objSchema(map[string]any{
			"project_id": strProp("Optional project ID (must match bound project)"),
			"status":     strProp("Optional status filter"),
			"column":     strProp("Optional board column filter"),
			"limit":      intProp("Maximum items (1..200, default 50)"),
		}),
		AllowedCallers:     callersCDSXA,
		Effect:             EffectRead,
		RequiredPermission: "thread.ask_shared",
		AllowReadOnly:      true,
		DataClass:          policy.DataClassInternal,
		Handler:            s.handleBacklogList,
	})

	s.registry.register(&ToolDef{
		Name:        "backlog.get",
		Description: "Get a single backlog item by ID in the bound project.",
		InputSchema: objSchema(map[string]any{
			"item_id": strProp("Backlog item ID"),
		}, "item_id"),
		AllowedCallers:     callersCDSXA,
		Effect:             EffectRead,
		RequiredPermission: "thread.ask_shared",
		AllowReadOnly:      true,
		DataClass:          policy.DataClassInternal,
		Handler:            s.handleBacklogGet,
	})

	s.registry.register(&ToolDef{
		Name:        "backlog.create",
		Description: "Create a versioned backlog item in the bound project and plan Feishu sync when configured.",
		InputSchema: objSchema(map[string]any{
			"title":       strProp("Item title"),
			"description": strProp("Optional description"),
			"priority":    strProp("Optional priority"),
			"status":      strProp("Optional initial status"),
			"column_key":  strProp("Optional board column key (default todo)"),
			"sort_key":    strProp("Optional sort key"),
			"key":         strProp("Optional human-readable issue key"),
			"fields":      objProp("Optional extra structured fields"),
		}, "title"),
		AllowedCallers:     callersCDSXA,
		Effect:             EffectInternal,
		RequiredPermission: "thread.ask_shared",
		DataClass:          policy.DataClassInternal,
		Handler:            s.handleBacklogCreate,
	})

	s.registry.register(&ToolDef{
		Name:        "backlog.update",
		Description: "Apply an optimistic-concurrency patch to a backlog item and plan Feishu sync when configured.",
		InputSchema: objSchema(map[string]any{
			"item_id":          strProp("Backlog item ID"),
			"expected_version": intProp("Current version of the item for optimistic concurrency"),
			"patch":            objProp("Field updates to merge"),
		}, "item_id", "expected_version", "patch"),
		AllowedCallers:     callersCDSXA,
		Effect:             EffectInternal,
		RequiredPermission: "thread.ask_shared",
		DataClass:          policy.DataClassInternal,
		Handler:            s.handleBacklogUpdate,
	})

	s.registry.register(&ToolDef{
		Name:        "backlog.move",
		Description: "Move a backlog item to another board column with optimistic concurrency.",
		InputSchema: objSchema(map[string]any{
			"item_id":          strProp("Backlog item ID"),
			"expected_version": intProp("Current version of the item"),
			"column_key":       strProp("Destination board column key"),
			"sort_key":         strProp("Optional sort key within the column"),
		}, "item_id", "expected_version", "column_key"),
		AllowedCallers:     callersCDSXA,
		Effect:             EffectInternal,
		RequiredPermission: "thread.ask_shared",
		DataClass:          policy.DataClassInternal,
		Handler:            s.handleBacklogMove,
	})

	// ---------------- Reporter Read-Only Tools (R, C, S) ----------------
	s.registry.register(&ToolDef{
		Name:        "daily_log.read",
		Description: "Read daily log entries for a project across a date range.",
		InputSchema: objSchema(map[string]any{
			"project_id": strProp("Optional project ID (must match bound project if bound)"),
			"from_day":   strProp("Optional inclusive start date (YYYY-MM-DD)"),
			"to_day":     strProp("Optional inclusive end date (YYYY-MM-DD)"),
			"limit":      intProp("Maximum entries (1..200, default 100)"),
		}),
		AllowedCallers:     callersRCS,
		Effect:             EffectRead,
		RequiredPermission: "thread.ask_shared",
		AllowReadOnly:      true,
		DataClass:          policy.DataClassInternal,
		Handler:            s.handleDailyLogRead,
	})

	s.registry.register(&ToolDef{
		Name:        "board.read",
		Description: "Read project board columns and cards.",
		InputSchema: objSchema(map[string]any{
			"project_id": strProp("Optional project ID (must match bound project if bound)"),
			"column":     strProp("Optional column filter"),
		}),
		AllowedCallers:     callersRCS,
		Effect:             EffectRead,
		RequiredPermission: "thread.ask_shared",
		AllowReadOnly:      true,
		DataClass:          policy.DataClassInternal,
		Handler:            s.handleBoardRead,
	})

	s.registry.register(&ToolDef{
		Name:        "runs.read",
		Description: "Read recent automation and report runs in project scope.",
		InputSchema: objSchema(map[string]any{
			"project_id": strProp("Optional project ID (must match bound project if bound)"),
			"kind":       strProp("Optional run kind filter"),
			"limit":      intProp("Maximum runs (1..200, default 50)"),
		}),
		AllowedCallers:     callersRCS,
		Effect:             EffectRead,
		RequiredPermission: "thread.ask_shared",
		AllowReadOnly:      true,
		DataClass:          policy.DataClassInternal,
		Handler:            s.handleRunsRead,
	})

	s.registry.register(&ToolDef{
		Name:        "ledger.read_counts",
		Description: "Read aggregate usage ledger counts (prompts and turns). Per-person active time is omitted unless caller holds usage.project.",
		InputSchema: objSchema(map[string]any{
			"project_id":          strProp("Optional project ID (must match bound project if bound)"),
			"from_ms":             intProp("Optional inclusive range start in ms UTC"),
			"to_ms":               intProp("Optional inclusive range end in ms UTC"),
			"include_active_time": boolProp("Request active-time aggregate (silently omitted unless caller holds usage.project)"),
		}),
		AllowedCallers:     callersRCS,
		Effect:             EffectRead,
		RequiredPermission: "thread.ask_shared",
		AllowReadOnly:      true,
		DataClass:          policy.DataClassInternal,
		Handler:            s.handleLedgerReadCounts,
	})
}

func resolveScopedProject(call ToolCallContext, argProject string) (string, error) {
	bound := call.Binding.ProjectID
	if argProject == "" {
		return bound, nil
	}
	if bound != "" && argProject != bound {
		return "", errPermissionDenied(ReasonRole, "project:scope_mismatch",
			fmt.Sprintf("requested project %q is outside the bound project scope %q", argProject, bound))
	}
	return argProject, nil
}

func (s *Server) handleBacklogRead(ctx context.Context, call ToolCallContext, args map[string]any) (any, error) {
	if s.deps.Backlog == nil {
		return nil, errPortUnavailable("backlog.read")
	}
	projID, err := resolveScopedProject(call, argString(args, "project_id"))
	if err != nil {
		return nil, err
	}
	if itemID := argString(args, "item_id"); itemID != "" {
		return s.deps.Backlog.Get(ctx, projID, itemID)
	}
	items, err := s.deps.Backlog.List(ctx, BacklogListFilter{
		ProjectID: projID,
		Status:    argString(args, "status"),
		ColumnKey: argString(args, "column"),
		Limit:     argInt(args, "limit", 50),
	})
	if err != nil {
		return nil, FromError(err)
	}
	return map[string]any{"items": items}, nil
}

func (s *Server) handleBacklogList(ctx context.Context, call ToolCallContext, args map[string]any) (any, error) {
	if s.deps.Backlog == nil {
		return nil, errPortUnavailable("backlog.list")
	}
	projID, err := resolveScopedProject(call, argString(args, "project_id"))
	if err != nil {
		return nil, err
	}
	items, err := s.deps.Backlog.List(ctx, BacklogListFilter{
		ProjectID: projID,
		Status:    argString(args, "status"),
		ColumnKey: argString(args, "column"),
		Limit:     argInt(args, "limit", 50),
	})
	if err != nil {
		return nil, FromError(err)
	}
	return map[string]any{"items": items}, nil
}

func (s *Server) handleBacklogGet(ctx context.Context, call ToolCallContext, args map[string]any) (any, error) {
	if s.deps.Backlog == nil {
		return nil, errPortUnavailable("backlog.get")
	}
	return s.deps.Backlog.Get(ctx, call.Binding.ProjectID, argString(args, "item_id"))
}

func (s *Server) handleBacklogCreate(ctx context.Context, call ToolCallContext, args map[string]any) (any, error) {
	if s.deps.Backlog == nil {
		return nil, errPortUnavailable("backlog.create")
	}
	fields := map[string]any{}
	for k, v := range argMap(args, "fields") {
		fields[k] = v
	}
	fields["title"] = argString(args, "title")
	if d := argRawString(args, "description"); d != "" {
		fields["description"] = d
	}
	if p := argString(args, "priority"); p != "" {
		fields["priority"] = p
	}
	if st := argString(args, "status"); st != "" {
		fields["status"] = st
	}
	item, err := s.deps.Backlog.Create(ctx, BacklogCreateInput{
		ProjectID: call.Binding.ProjectID,
		ActorID:   call.Binding.InitiatorID,
		Key:       argString(args, "key"),
		Fields:    fields,
		ColumnKey: argString(args, "column_key"),
		SortKey:   argString(args, "sort_key"),
	})
	if err != nil {
		return nil, FromError(err)
	}
	syncIntent := s.maybePlanBacklogSync(ctx, call, "create", item)
	out := map[string]any{"item": item}
	if syncIntent != "" {
		out["sync_intent_id"] = syncIntent
	}
	return out, nil
}

func (s *Server) handleBacklogUpdate(ctx context.Context, call ToolCallContext, args map[string]any) (any, error) {
	if s.deps.Backlog == nil {
		return nil, errPortUnavailable("backlog.update")
	}
	expectedVer := argInt64(args, "expected_version", 0)
	if expectedVer <= 0 {
		return nil, errInvalidArg("expected_version must be a positive integer")
	}
	patch := argMap(args, "patch")
	if len(patch) == 0 {
		return nil, errInvalidArg("patch must not be empty")
	}
	item, err := s.deps.Backlog.Update(ctx, BacklogUpdateInput{
		ProjectID:       call.Binding.ProjectID,
		ItemID:          argString(args, "item_id"),
		ExpectedVersion: expectedVer,
		Patch:           patch,
		ActorID:         call.Binding.InitiatorID,
	})
	if err != nil {
		return nil, FromError(err)
	}
	syncIntent := s.maybePlanBacklogSync(ctx, call, "update", item)
	out := map[string]any{"item": item}
	if syncIntent != "" {
		out["sync_intent_id"] = syncIntent
	}
	return out, nil
}

func (s *Server) handleBacklogMove(ctx context.Context, call ToolCallContext, args map[string]any) (any, error) {
	if s.deps.Backlog == nil {
		return nil, errPortUnavailable("backlog.move")
	}
	expectedVer := argInt64(args, "expected_version", 0)
	if expectedVer <= 0 {
		return nil, errInvalidArg("expected_version must be a positive integer")
	}
	item, err := s.deps.Backlog.Move(ctx, BacklogMoveInput{
		ProjectID:       call.Binding.ProjectID,
		ItemID:          argString(args, "item_id"),
		ExpectedVersion: expectedVer,
		ColumnKey:       argString(args, "column_key"),
		SortKey:         argString(args, "sort_key"),
		ActorID:         call.Binding.InitiatorID,
	})
	if err != nil {
		return nil, FromError(err)
	}
	syncIntent := s.maybePlanBacklogSync(ctx, call, "move", item)
	out := map[string]any{"item": item}
	if syncIntent != "" {
		out["sync_intent_id"] = syncIntent
	}
	return out, nil
}

func (s *Server) maybePlanBacklogSync(ctx context.Context, call ToolCallContext, op string, item BacklogItem) string {
	if s.deps.Outbox == nil || item.FeishuBaseApp == "" {
		return ""
	}
	filteredFields, _ := s.filter.FilterMap(item.Fields)
	payload, err := json.Marshal(map[string]any{
		"operation":        op,
		"backlog_item_id":  item.ID,
		"version":          item.Version,
		"column_key":       item.ColumnKey,
		"feishu_base_app":  item.FeishuBaseApp,
		"feishu_record_id": item.FeishuRecordID,
		"fields":           filteredFields,
	})
	if err != nil {
		return ""
	}
	se, err := s.deps.Outbox.Plan(ctx, outbox.PlanRequest{
		OriginKind:  "turn",
		OriginID:    bindingKeyID(call.Binding),
		ThreadID:    call.Binding.ThreadID,
		InitiatorID: call.Binding.InitiatorID,
		Kind:        outbox.KindFeishuBaseWrite,
		Target:      "base:" + item.FeishuBaseApp + ":backlog",
		Payload:     payload,
	})
	if err != nil {
		return ""
	}
	return se.ID
}

func (s *Server) handleDailyLogRead(ctx context.Context, call ToolCallContext, args map[string]any) (any, error) {
	if s.deps.Reporter == nil {
		return nil, errPortUnavailable("daily_log.read")
	}
	projID, err := resolveScopedProject(call, argString(args, "project_id"))
	if err != nil {
		return nil, err
	}
	entries, err := s.deps.Reporter.ReadDailyLog(ctx, projID, argString(args, "from_day"), argString(args, "to_day"), argInt(args, "limit", 100))
	if err != nil {
		return nil, FromError(err)
	}
	return map[string]any{"entries": entries}, nil
}

func (s *Server) handleBoardRead(ctx context.Context, call ToolCallContext, args map[string]any) (any, error) {
	if s.deps.Reporter == nil {
		return nil, errPortUnavailable("board.read")
	}
	projID, err := resolveScopedProject(call, argString(args, "project_id"))
	if err != nil {
		return nil, err
	}
	cards, err := s.deps.Reporter.ReadBoard(ctx, projID, argString(args, "column"))
	if err != nil {
		return nil, FromError(err)
	}
	return map[string]any{"cards": cards}, nil
}

func (s *Server) handleRunsRead(ctx context.Context, call ToolCallContext, args map[string]any) (any, error) {
	if s.deps.Reporter == nil {
		return nil, errPortUnavailable("runs.read")
	}
	projID, err := resolveScopedProject(call, argString(args, "project_id"))
	if err != nil {
		return nil, err
	}
	runs, err := s.deps.Reporter.ReadRuns(ctx, projID, argString(args, "kind"), argInt(args, "limit", 50))
	if err != nil {
		return nil, FromError(err)
	}
	return map[string]any{"runs": runs}, nil
}

func (s *Server) handleLedgerReadCounts(ctx context.Context, call ToolCallContext, args map[string]any) (any, error) {
	if s.deps.Reporter == nil {
		return nil, errPortUnavailable("ledger.read_counts")
	}
	projID, err := resolveScopedProject(call, argString(args, "project_id"))
	if err != nil {
		return nil, err
	}

	// Master Plan C6: ledger counts only; NEVER per-person active time unless caller holds `usage.project`.
	allowActive := false
	if argBool(args, "include_active_time") && call.Caller != CallerReporter && len(call.ActorIDs) > 0 && s.deps.Policy != nil {
		target := policy.Target{Kind: "project", ProjectID: projID}
		if projID != "" {
			target.Scope = "project:" + projID
		}
		dec := s.deps.Policy.Evaluate(ctx, policy.Request{
			ActorIDs: call.ActorIDs,
			Action:   "usage.project",
			Target:   target,
			IsAgent:  true,
		})
		if dec.Allowed || dec.Effect == policy.EffectReadOnly {
			allowActive = true
		}
	}

	return s.deps.Reporter.ReadLedgerCounts(
		ctx,
		projID,
		argInt64(args, "from_ms", 0),
		argInt64(args, "to_ms", 0),
		allowActive,
	)
}
