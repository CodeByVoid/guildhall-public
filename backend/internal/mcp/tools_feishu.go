package mcp

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/CodeByVoid/guildhall/backend/internal/feishu"
	"github.com/CodeByVoid/guildhall/backend/internal/outbox"
	"github.com/CodeByVoid/guildhall/backend/internal/policy"
	"github.com/CodeByVoid/guildhall/backend/internal/tokens"
)

func (s *Server) registerFeishuTools() {
	// ---------------- Feishu Read Tools (Token Broker, never outbox) ----------------
	s.registry.register(&ToolDef{
		Name:        "feishu.base.query",
		Description: "Query records from a Feishu Base (Bitable) table using the turn initiator's Feishu token.",
		InputSchema: objSchema(map[string]any{
			"app_token": strProp("Feishu Base app token"),
			"app":       strProp("Alias for app_token"),
			"table_id":  strProp("Feishu Base table ID"),
			"table":     strProp("Alias for table_id"),
			"view_id":   strProp("Optional Base view ID"),
			"filter":    strProp("Optional filter expression"),
			"limit":     intProp("Maximum records to return (1..500, default 100)"),
		}),
		AllowedCallers:     callersCDSXA,
		Effect:             EffectRead,
		RequiredPermission: "thread.ask_shared",
		AllowReadOnly:      true,
		DataClass:          policy.DataClassInternal,
		Handler:            s.handleFeishuBaseQuery,
	})

	s.registry.register(&ToolDef{
		Name:        "feishu.doc.read",
		Description: "Read a Feishu cloud document using the turn initiator's Feishu token.",
		InputSchema: objSchema(map[string]any{
			"doc_id":      strProp("Feishu document ID"),
			"document_id": strProp("Alias for doc_id"),
			"token":       strProp("Alias for doc_id"),
		}),
		AllowedCallers:     callersCDSXA,
		Effect:             EffectRead,
		RequiredPermission: "thread.ask_shared",
		AllowReadOnly:      true,
		DataClass:          policy.DataClassInternal,
		Handler:            s.handleFeishuDocRead,
	})

	s.registry.register(&ToolDef{
		Name:        "feishu.drive.search",
		Description: "Search files in Feishu Drive using the turn initiator's Feishu token.",
		InputSchema: objSchema(map[string]any{
			"query":        strProp("Search query"),
			"folder_token": strProp("Optional parent folder token"),
			"limit":        intProp("Maximum results (1..100, default 20)"),
		}, "query"),
		AllowedCallers:     callersCDSXA,
		Effect:             EffectRead,
		RequiredPermission: "thread.ask_shared",
		AllowReadOnly:      true,
		DataClass:          policy.DataClassInternal,
		Handler:            s.handleFeishuDriveSearch,
	})

	s.registry.register(&ToolDef{
		Name:        "feishu.calendar.read",
		Description: "Read Feishu Calendar events in a time range using the turn initiator's Feishu token.",
		InputSchema: objSchema(map[string]any{
			"calendar_id": strProp("Optional calendar ID (defaults to primary)"),
			"start_time":  strProp("Range start timestamp (RFC3339 or Unix seconds)"),
			"end_time":    strProp("Range end timestamp (RFC3339 or Unix seconds)"),
			"limit":       intProp("Maximum events (1..100, default 50)"),
		}, "start_time", "end_time"),
		AllowedCallers:     callersCDSXA,
		Effect:             EffectRead,
		RequiredPermission: "thread.ask_shared",
		AllowReadOnly:      true,
		DataClass:          policy.DataClassInternal,
		Handler:            s.handleFeishuCalendarRead,
	})

	s.registry.register(&ToolDef{
		Name:        "feishu.tasks.read",
		Description: "Read Feishu tasks using the turn initiator's Feishu token.",
		InputSchema: objSchema(map[string]any{
			"tasklist_id": strProp("Optional tasklist GUID"),
			"completed":   boolProp("Optional completion filter"),
			"limit":       intProp("Maximum tasks (1..100, default 50)"),
		}),
		AllowedCallers:     callersCDSXA,
		Effect:             EffectRead,
		RequiredPermission: "thread.ask_shared",
		AllowReadOnly:      true,
		DataClass:          policy.DataClassInternal,
		Handler:            s.handleFeishuTasksRead,
	})

	s.registry.register(&ToolDef{
		Name:        "feishu.chat.read",
		Description: "Read metadata and recent context of a Feishu chat using the turn initiator's Feishu token.",
		InputSchema: objSchema(map[string]any{
			"chat_id":    strProp("Feishu chat ID"),
			"start_time": strProp("Optional start time filter"),
			"end_time":   strProp("Optional end time filter"),
			"limit":      intProp("Maximum items (1..100, default 50)"),
		}, "chat_id"),
		AllowedCallers:     callersCDSXA,
		Effect:             EffectRead,
		RequiredPermission: "thread.ask_shared",
		AllowReadOnly:      true,
		DataClass:          policy.DataClassInternal,
		Handler:            s.handleFeishuChatRead,
	})

	s.registry.register(&ToolDef{
		Name:        "feishu.messages.read",
		Description: "Read messages from a Feishu chat or thread using the turn initiator's Feishu token.",
		InputSchema: objSchema(map[string]any{
			"chat_id":    strProp("Feishu chat ID"),
			"thread_id":  strProp("Optional Feishu thread ID"),
			"start_time": strProp("Optional start time filter"),
			"end_time":   strProp("Optional end time filter"),
			"limit":      intProp("Maximum messages (1..100, default 50)"),
		}, "chat_id"),
		AllowedCallers:     callersCDSXA,
		Effect:             EffectRead,
		RequiredPermission: "thread.ask_shared",
		AllowReadOnly:      true,
		DataClass:          policy.DataClassInternal,
		Handler:            s.handleFeishuMessagesRead,
	})

	// ---------------- Feishu Write Tools (Strictly Outbox-backed) ----------------
	s.registry.register(&ToolDef{
		Name:        "feishu.message.post",
		Description: "Post a message or interactive card to a project-scoped Feishu chat via the durable outbox.",
		InputSchema: objSchema(map[string]any{
			"chat_id":             strProp("Target Feishu chat ID (must be in project scope)"),
			"text":                strProp("Plain text message content"),
			"card":                objProp("Interactive card payload object"),
			"msg_type":            strEnumProp("Optional Feishu msg_type", "text", "interactive", "post"),
			"content":             strProp("Raw JSON content string when msg_type is specified"),
			"reply_to_message_id": strProp("Optional Feishu message ID to reply to"),
		}, "chat_id"),
		AllowedCallers:     callersCSXA,
		Effect:             EffectOutbox,
		RequiredPermission: "thread.ask_shared",
		IsFeishuWrite:      true,
		DataClass:          policy.DataClassInternal,
		Handler:            s.handleFeishuMessagePost,
	})

	s.registry.register(&ToolDef{
		Name:        "feishu.doc.create",
		Description: "Create a Feishu cloud document on behalf of the initiator via the durable outbox.",
		InputSchema: objSchema(map[string]any{
			"title":        strProp("Document title"),
			"folder_token": strProp("Optional destination Drive folder token"),
			"content":      strProp("Optional initial markdown/text content"),
		}, "title"),
		AllowedCallers:     callersCSXA,
		Effect:             EffectOutbox,
		RequiredPermission: "thread.ask_shared",
		IsFeishuWrite:      true,
		DataClass:          policy.DataClassInternal,
		Handler:            s.handleFeishuDocCreate,
	})

	s.registry.register(&ToolDef{
		Name:        "feishu.doc.update",
		Description: "Update an existing Feishu cloud document via the durable outbox.",
		InputSchema: objSchema(map[string]any{
			"doc_id":  strProp("Target Feishu document ID"),
			"patch":   objProp("Structured patch operations"),
			"content": strProp("Updated or appended text content"),
		}, "doc_id"),
		AllowedCallers:     callersCSXA,
		Effect:             EffectOutbox,
		RequiredPermission: "thread.ask_shared",
		IsFeishuWrite:      true,
		DataClass:          policy.DataClassInternal,
		Handler:            s.handleFeishuDocUpdate,
	})

	s.registry.register(&ToolDef{
		Name:        "feishu.base.write",
		Description: "Create, update, or delete a record in a Feishu Base table via the durable outbox.",
		InputSchema: objSchema(map[string]any{
			"app_token": strProp("Feishu Base app token"),
			"table_id":  strProp("Feishu Base table ID"),
			"operation": strEnumProp("Mutation kind", "create", "update", "delete"),
			"record_id": strProp("Record ID (required for update and delete)"),
			"fields":    objProp("Field key/value map"),
		}, "app_token", "table_id", "operation"),
		AllowedCallers:     callersCSXA,
		Effect:             EffectOutbox,
		RequiredPermission: "thread.ask_shared",
		IsFeishuWrite:      true,
		DataClass:          policy.DataClassInternal,
		Handler:            s.handleFeishuBaseWrite,
	})

	s.registry.register(&ToolDef{
		Name:        "feishu.task.update",
		Description: "Create or update a Feishu task via the durable outbox.",
		InputSchema: objSchema(map[string]any{
			"task_id":     strProp("Existing task GUID (omit to create a new task)"),
			"summary":     strProp("Task summary"),
			"description": strProp("Optional task description"),
			"completed":   boolProp("Optional completion status"),
			"due_at":      strProp("Optional due timestamp (RFC3339 or Unix ms)"),
		}),
		AllowedCallers:     callersCSXA,
		Effect:             EffectOutbox,
		RequiredPermission: "thread.ask_shared",
		IsFeishuWrite:      true,
		DataClass:          policy.DataClassInternal,
		Handler:            s.handleFeishuTaskUpdate,
	})
}

func (s *Server) acquireFeishuUserToken(ctx context.Context, call ToolCallContext, tool string) (tokens.FeishuHandout, error) {
	if s.deps.FeishuTokens == nil || s.deps.FeishuReader == nil {
		return tokens.FeishuHandout{}, errPortUnavailable(tool)
	}
	memberID := strings.TrimSpace(call.Binding.InitiatorID)
	if memberID == "" || memberID == "system" {
		return tokens.FeishuHandout{}, errPermissionDenied(ReasonRole, "feishu:initiator_required", "Feishu read tools require an authenticated member initiator")
	}
	handout, err := s.deps.FeishuTokens.GetFeishuUserToken(ctx, memberID)
	if err != nil {
		return tokens.FeishuHandout{}, FromError(err)
	}
	return handout, nil
}

func (s *Server) handleFeishuBaseQuery(ctx context.Context, call ToolCallContext, args map[string]any) (any, error) {
	appToken := argString(args, "app_token", "app")
	tableID := argString(args, "table_id", "table")
	if appToken == "" || tableID == "" {
		return nil, errInvalidArg("app_token (or app) and table_id (or table) are required")
	}
	limit := argInt(args, "limit", 100)
	if limit <= 0 || limit > 500 {
		return nil, errInvalidArg("limit must be between 1 and 500")
	}
	tok, err := s.acquireFeishuUserToken(ctx, call, "feishu.base.query")
	if err != nil {
		return nil, err
	}
	defer tok.Zero()

	return s.deps.FeishuReader.QueryBase(ctx, tok, FeishuBaseQueryInput{
		AppToken: appToken,
		TableID:  tableID,
		ViewID:   argString(args, "view_id"),
		Filter:   argString(args, "filter"),
		Limit:    limit,
	})
}

func (s *Server) handleFeishuDocRead(ctx context.Context, call ToolCallContext, args map[string]any) (any, error) {
	docID := argString(args, "doc_id", "document_id", "token")
	if docID == "" {
		return nil, errInvalidArg("doc_id is required")
	}
	tok, err := s.acquireFeishuUserToken(ctx, call, "feishu.doc.read")
	if err != nil {
		return nil, err
	}
	defer tok.Zero()
	return s.deps.FeishuReader.ReadDoc(ctx, tok, docID)
}

func (s *Server) handleFeishuDriveSearch(ctx context.Context, call ToolCallContext, args map[string]any) (any, error) {
	limit := argInt(args, "limit", 20)
	if limit <= 0 || limit > 100 {
		return nil, errInvalidArg("limit must be between 1 and 100")
	}
	tok, err := s.acquireFeishuUserToken(ctx, call, "feishu.drive.search")
	if err != nil {
		return nil, err
	}
	defer tok.Zero()
	return s.deps.FeishuReader.SearchDrive(ctx, tok, FeishuDriveSearchInput{
		Query:       argString(args, "query"),
		FolderToken: argString(args, "folder_token"),
		Limit:       limit,
	})
}

func (s *Server) handleFeishuCalendarRead(ctx context.Context, call ToolCallContext, args map[string]any) (any, error) {
	limit := argInt(args, "limit", 50)
	if limit <= 0 || limit > 100 {
		return nil, errInvalidArg("limit must be between 1 and 100")
	}
	tok, err := s.acquireFeishuUserToken(ctx, call, "feishu.calendar.read")
	if err != nil {
		return nil, err
	}
	defer tok.Zero()
	return s.deps.FeishuReader.ReadCalendar(ctx, tok, FeishuCalendarReadInput{
		CalendarID: argString(args, "calendar_id"),
		StartTime:  argString(args, "start_time"),
		EndTime:    argString(args, "end_time"),
		Limit:      limit,
	})
}

func (s *Server) handleFeishuTasksRead(ctx context.Context, call ToolCallContext, args map[string]any) (any, error) {
	limit := argInt(args, "limit", 50)
	if limit <= 0 || limit > 100 {
		return nil, errInvalidArg("limit must be between 1 and 100")
	}
	tok, err := s.acquireFeishuUserToken(ctx, call, "feishu.tasks.read")
	if err != nil {
		return nil, err
	}
	defer tok.Zero()
	return s.deps.FeishuReader.ReadTasks(ctx, tok, FeishuTasksReadInput{
		TasklistID: argString(args, "tasklist_id"),
		Completed:  argBoolPtr(args, "completed"),
		Limit:      limit,
	})
}

func (s *Server) handleFeishuChatRead(ctx context.Context, call ToolCallContext, args map[string]any) (any, error) {
	limit := argInt(args, "limit", 50)
	if limit <= 0 || limit > 100 {
		return nil, errInvalidArg("limit must be between 1 and 100")
	}
	tok, err := s.acquireFeishuUserToken(ctx, call, "feishu.chat.read")
	if err != nil {
		return nil, err
	}
	defer tok.Zero()
	return s.deps.FeishuReader.ReadChat(ctx, tok, FeishuChatReadInput{
		ChatID:    argString(args, "chat_id"),
		StartTime: argString(args, "start_time"),
		EndTime:   argString(args, "end_time"),
		Limit:     limit,
	})
}

func (s *Server) handleFeishuMessagesRead(ctx context.Context, call ToolCallContext, args map[string]any) (any, error) {
	limit := argInt(args, "limit", 50)
	if limit <= 0 || limit > 100 {
		return nil, errInvalidArg("limit must be between 1 and 100")
	}
	tok, err := s.acquireFeishuUserToken(ctx, call, "feishu.messages.read")
	if err != nil {
		return nil, err
	}
	defer tok.Zero()
	return s.deps.FeishuReader.ReadMessages(ctx, tok, FeishuChatReadInput{
		ChatID:    argString(args, "chat_id"),
		ThreadID:  argString(args, "thread_id"),
		StartTime: argString(args, "start_time"),
		EndTime:   argString(args, "end_time"),
		Limit:     limit,
	})
}

func (s *Server) checkRedLineText(projectID string, texts ...string) *Error {
	if s.deps.Policy == nil {
		return nil
	}
	combined := strings.TrimSpace(strings.Join(texts, "\n"))
	if combined == "" {
		return nil
	}
	res := s.deps.Policy.ClassifyRedLine(combined, policy.WithProject(projectID))
	if !res.Matched {
		return nil
	}
	ruleID := string(res.HighestCategory)
	if len(res.Matches) > 0 && res.Matches[0].RuleID != "" {
		ruleID = res.Matches[0].RuleID
	}
	return errPermissionDenied(
		ReasonRedLine,
		"red_line:"+ruleID,
		fmt.Sprintf("outbound content matched red-line category %q; submit guildhall.request_approval for Chairman review in Feishu", res.HighestCategory),
	)
}

func (s *Server) handleFeishuMessagePost(ctx context.Context, call ToolCallContext, args map[string]any) (any, error) {
	chatID := argString(args, "chat_id")
	text := argRawString(args, "text")
	cardMap := argMap(args, "card")
	rawContent := argRawString(args, "content")
	msgType := argString(args, "msg_type")

	if strings.TrimSpace(text) == "" && cardMap == nil && strings.TrimSpace(rawContent) == "" {
		return nil, errInvalidArg("one of text, card, or content is required")
	}

	// Master Plan C6: chat must be within project scope when ProjectScopeChecker is wired.
	if s.deps.ProjectScope != nil && call.Binding.ProjectID != "" {
		inScope, err := s.deps.ProjectScope.ChatInProjectScope(ctx, call.Binding.ProjectID, chatID)
		if err != nil {
			return nil, FromError(err)
		}
		if !inScope {
			return nil, errPermissionDenied(
				"policy:chat_out_of_scope",
				"feishu:chat_scope",
				fmt.Sprintf("Feishu chat %q is outside project scope", chatID),
			)
		}
	}

	var cardStr string
	if cardMap != nil {
		if b, err := json.Marshal(cardMap); err == nil {
			cardStr = string(b)
		}
	}
	// Master Plan C6: red-line rules checked before planning side effect.
	if rlErr := s.checkRedLineText(call.Binding.ProjectID, text, rawContent, cardStr); rlErr != nil {
		return nil, rlErr
	}

	// Master Plan C6 & C25: output filter applied BEFORE planning outbox intent.
	filteredText := s.filter.FilterText(text)
	filteredContent := s.filter.FilterText(rawContent)
	payloadObj := feishu.OutboxMessagePayload{
		ReceiveIDType: "chat_id",
		ReceiveID:     chatID,
		MsgType:       msgType,
		Text:          filteredText,
		Content:       filteredContent,
	}
	if cardMap != nil {
		filteredCardStr := s.filter.FilterText(cardStr)
		if payloadObj.MsgType == "" {
			payloadObj.MsgType = "interactive"
		}
		payloadObj.Content = filteredCardStr
	} else if payloadObj.MsgType == "" {
		payloadObj.MsgType = "text"
	}

	payloadBytes, err := json.Marshal(payloadObj)
	if err != nil {
		return nil, fmt.Errorf("mcp: marshal feishu.message.post payload: %w", err)
	}
	return s.planAndWaitOutbox(ctx, outbox.PlanRequest{
		OriginKind:  "turn",
		OriginID:    bindingKeyID(call.Binding),
		ThreadID:    call.Binding.ThreadID,
		InitiatorID: call.Binding.InitiatorID,
		Kind:        outbox.KindFeishuMessagePost,
		Target:      "chat:" + chatID,
		Payload:     payloadBytes,
	})
}

func (s *Server) handleFeishuDocCreate(ctx context.Context, call ToolCallContext, args map[string]any) (any, error) {
	title := argString(args, "title")
	content := argRawString(args, "content")
	if rlErr := s.checkRedLineText(call.Binding.ProjectID, title, content); rlErr != nil {
		return nil, rlErr
	}
	payloadBytes, err := json.Marshal(map[string]any{
		"as_user":      true,
		"initiator_id": call.Binding.InitiatorID,
		"title":        s.filter.FilterText(title),
		"folder_token": argString(args, "folder_token"),
		"content":      s.filter.FilterText(content),
	})
	if err != nil {
		return nil, fmt.Errorf("mcp: marshal feishu.doc.create payload: %w", err)
	}
	target := "doc:create:" + call.Binding.ProjectID
	if folder := argString(args, "folder_token"); folder != "" {
		target = "folder:" + folder
	}
	return s.planAndWaitOutbox(ctx, outbox.PlanRequest{
		OriginKind:  "turn",
		OriginID:    bindingKeyID(call.Binding),
		ThreadID:    call.Binding.ThreadID,
		InitiatorID: call.Binding.InitiatorID,
		Kind:        outbox.KindFeishuDocCreate,
		Target:      target,
		Payload:     payloadBytes,
	})
}

func (s *Server) handleFeishuDocUpdate(ctx context.Context, call ToolCallContext, args map[string]any) (any, error) {
	docID := argString(args, "doc_id")
	content := argRawString(args, "content")
	patch := argMap(args, "patch")
	if strings.TrimSpace(content) == "" && patch == nil {
		return nil, errInvalidArg("either content or patch is required")
	}
	var patchStr string
	if patch != nil {
		if b, err := json.Marshal(patch); err == nil {
			patchStr = string(b)
		}
	}
	if rlErr := s.checkRedLineText(call.Binding.ProjectID, content, patchStr); rlErr != nil {
		return nil, rlErr
	}
	filteredPatch, _ := s.filter.FilterMap(patch)
	payloadBytes, err := json.Marshal(map[string]any{
		"as_user":      true,
		"initiator_id": call.Binding.InitiatorID,
		"doc_id":       docID,
		"content":      s.filter.FilterText(content),
		"patch":        filteredPatch,
	})
	if err != nil {
		return nil, fmt.Errorf("mcp: marshal feishu.doc.update payload: %w", err)
	}
	return s.planAndWaitOutbox(ctx, outbox.PlanRequest{
		OriginKind:  "turn",
		OriginID:    bindingKeyID(call.Binding),
		ThreadID:    call.Binding.ThreadID,
		InitiatorID: call.Binding.InitiatorID,
		Kind:        outbox.KindFeishuDocUpdate,
		Target:      "doc:" + docID,
		Payload:     payloadBytes,
	})
}

func (s *Server) handleFeishuBaseWrite(ctx context.Context, call ToolCallContext, args map[string]any) (any, error) {
	appToken := argString(args, "app_token")
	tableID := argString(args, "table_id")
	op := argString(args, "operation")
	recordID := argString(args, "record_id")
	fields := argMap(args, "fields")

	if (op == "update" || op == "delete") && recordID == "" {
		return nil, errInvalidArg("record_id is required for update and delete operations")
	}
	if (op == "create" || op == "update") && len(fields) == 0 {
		return nil, errInvalidArg("fields object is required for create and update operations")
	}
	if fields != nil {
		if b, err := json.Marshal(fields); err == nil {
			if rlErr := s.checkRedLineText(call.Binding.ProjectID, string(b)); rlErr != nil {
				return nil, rlErr
			}
		}
	}
	filteredFields, _ := s.filter.FilterMap(fields)
	payloadBytes, err := json.Marshal(map[string]any{
		"as_user":      true,
		"initiator_id": call.Binding.InitiatorID,
		"app_token":    appToken,
		"table_id":     tableID,
		"operation":    op,
		"record_id":    recordID,
		"fields":       filteredFields,
	})
	if err != nil {
		return nil, fmt.Errorf("mcp: marshal feishu.base.write payload: %w", err)
	}
	return s.planAndWaitOutbox(ctx, outbox.PlanRequest{
		OriginKind:  "turn",
		OriginID:    bindingKeyID(call.Binding),
		ThreadID:    call.Binding.ThreadID,
		InitiatorID: call.Binding.InitiatorID,
		Kind:        outbox.KindFeishuBaseWrite,
		Target:      "base:" + appToken + ":" + tableID,
		Payload:     payloadBytes,
	})
}

func (s *Server) handleFeishuTaskUpdate(ctx context.Context, call ToolCallContext, args map[string]any) (any, error) {
	taskID := argString(args, "task_id")
	summary := argString(args, "summary")
	description := argRawString(args, "description")
	completed := argBoolPtr(args, "completed")
	dueAt := argString(args, "due_at")

	if taskID == "" && summary == "" {
		return nil, errInvalidArg("summary is required when creating a new task without task_id")
	}
	if rlErr := s.checkRedLineText(call.Binding.ProjectID, summary, description); rlErr != nil {
		return nil, rlErr
	}
	payloadBytes, err := json.Marshal(map[string]any{
		"as_user":      true,
		"initiator_id": call.Binding.InitiatorID,
		"task_id":      taskID,
		"summary":      s.filter.FilterText(summary),
		"description":  s.filter.FilterText(description),
		"completed":    completed,
		"due_at":       dueAt,
	})
	if err != nil {
		return nil, fmt.Errorf("mcp: marshal feishu.task.update payload: %w", err)
	}
	target := "task:new"
	if taskID != "" {
		target = "task:" + taskID
	}
	return s.planAndWaitOutbox(ctx, outbox.PlanRequest{
		OriginKind:  "turn",
		OriginID:    bindingKeyID(call.Binding),
		ThreadID:    call.Binding.ThreadID,
		InitiatorID: call.Binding.InitiatorID,
		Kind:        outbox.KindFeishuTaskUpdate,
		Target:      target,
		Payload:     payloadBytes,
	})
}
