package codex

import (
	"encoding/json"
	"strings"

	"google.golang.org/protobuf/proto"

	v1 "github.com/CodeByVoid/guildhall/backend/gen/guildhall/v1"
	"github.com/CodeByVoid/guildhall/backend/internal/adapters"
	"github.com/CodeByVoid/guildhall/backend/internal/secrets"
)

const maxToolSummaryBytes = 1024

// writeIntentTools lists Codex item/tool names that mutate files or run commands (C4 lock trigger).
var writeIntentTools = map[string]struct{}{
	"commandexecution": {},
	"filechange":       {},
	"bash":             {},
	"shell":            {},
	"sh":               {},
	"terminal":         {},
	"exec":             {},
	"run_command":      {},
	"apply_patch":      {},
	"write_file":       {},
	"edit_file":        {},
	"patch_file":       {},
	"create_file":      {},
	"delete_file":      {},
	"move_file":        {},
	"git_commit":       {},
	"git_checkout":     {},
	"git_apply":        {},
	"git_merge":        {},
	"git_rebase":       {},
}

// IsWriteIntentTool reports whether a Codex item or MCP tool name sets WriteIntent = true.
func IsWriteIntentTool(toolName string) bool {
	norm := strings.ToLower(strings.TrimSpace(toolName))
	if _, ok := writeIntentTools[norm]; ok {
		return true
	}
	if idx := strings.LastIndex(norm, "."); idx >= 0 && idx+1 < len(norm) {
		if _, ok := writeIntentTools[norm[idx+1:]]; ok {
			return true
		}
	}
	return false
}

// MappedNotification holds canonical Guild Hall AdapterEvent(s) produced by one Codex JSON-RPC notification.
type MappedNotification struct {
	Events        []adapters.AdapterEvent
	Terminal      bool
	MappedControl bool
}

// ExtractRouteIDs extracts (turnID, codexThreadID) from any Codex JSON-RPC notification params
// so the per-org app-server adapter can demultiplex concurrent threads accurately.
func ExtractRouteIDs(params json.RawMessage) (turnID, codexThreadID string) {
	if len(params) == 0 {
		return "", ""
	}
	var p struct {
		TurnID   string `json:"turnId"`
		ThreadID string `json:"threadId"`
		Turn     *struct {
			ID string `json:"id"`
		} `json:"turn"`
		Thread *struct {
			ID string `json:"id"`
		} `json:"thread"`
	}
	_ = json.Unmarshal(params, &p)
	turnID = p.TurnID
	if turnID == "" && p.Turn != nil {
		turnID = p.Turn.ID
	}
	codexThreadID = p.ThreadID
	if codexThreadID == "" && p.Thread != nil {
		codexThreadID = p.Thread.ID
	}
	return strings.TrimSpace(turnID), strings.TrimSpace(codexThreadID)
}

// MapNotification translates one Codex app-server JSON-RPC notification into canonical Guild Hall
// AdapterEvent(s) following `backend/internal/adapters/mapping.md`.
func MapNotification(
	turnID, accountID, defaultModel string,
	mcpToken secrets.Secret,
	credSecrets *secrets.Secrets,
	method string,
	params json.RawMessage,
) MappedNotification {
	scrub := func(s string) string {
		if s == "" {
			return s
		}
		out := secrets.ScrubString(s, mcpToken)
		if credSecrets != nil {
			out = credSecrets.Scrub(out)
		}
		return out
	}

	normMethod := strings.TrimSpace(method)
	switch normMethod {
	case "turn/started", "thread/started", "thread/status/changed", "account/rateLimits/updated", "turn/diff/updated":
		return MappedNotification{MappedControl: true}

	case "item/agentMessage/delta":
		var p struct {
			ItemID string `json:"itemId"`
			Delta  string `json:"delta"`
			Text   string `json:"text"`
		}
		_ = json.Unmarshal(params, &p)
		text := p.Delta
		if text == "" {
			text = p.Text
		}
		if text == "" {
			return MappedNotification{MappedControl: true}
		}
		return MappedNotification{
			Events: []adapters.AdapterEvent{{
				Kind: "agent.text.delta",
				Payload: &v1.AgentText{
					TurnId: turnID,
					ItemId: firstNonEmpty(p.ItemID, "msg_0"),
					Text:   text,
				},
				RawBackendEvent: normMethod,
			}},
		}

	case "item/reasoning/summaryTextDelta", "item/reasoning/textDelta":
		var p struct {
			ItemID string `json:"itemId"`
			Delta  string `json:"delta"`
			Text   string `json:"text"`
		}
		_ = json.Unmarshal(params, &p)
		text := p.Delta
		if text == "" {
			text = p.Text
		}
		if text == "" {
			return MappedNotification{MappedControl: true}
		}
		return MappedNotification{
			Events: []adapters.AdapterEvent{{
				Kind: "agent.reasoning.summary",
				Payload: &v1.AgentText{
					TurnId: turnID,
					ItemId: firstNonEmpty(p.ItemID, "rsn_0"),
					Text:   text,
				},
				RawBackendEvent: normMethod,
			}},
		}

	case "turn/plan/updated", "item/plan/delta":
		var p struct {
			Plan []struct {
				Step   string `json:"step"`
				Title  string `json:"title"`
				Status string `json:"status"`
				State  string `json:"state"`
			} `json:"plan"`
			Steps []struct {
				Step   string `json:"step"`
				Title  string `json:"title"`
				Status string `json:"status"`
				State  string `json:"state"`
			} `json:"steps"`
		}
		_ = json.Unmarshal(params, &p)
		rawSteps := p.Plan
		if len(rawSteps) == 0 {
			rawSteps = p.Steps
		}
		steps := make([]*v1.PlanStep, 0, len(rawSteps))
		for _, st := range rawSteps {
			title := firstNonEmpty(st.Title, st.Step)
			if title == "" {
				continue
			}
			steps = append(steps, &v1.PlanStep{
				Title: title,
				State: normalizePlanStepState(firstNonEmpty(st.State, st.Status)),
			})
		}
		if len(steps) == 0 {
			return MappedNotification{MappedControl: true}
		}
		return MappedNotification{
			Events: []adapters.AdapterEvent{{
				Kind: "agent.plan",
				Payload: &v1.AgentPlan{
					TurnId: turnID,
					Steps:  steps,
				},
				RawBackendEvent: normMethod,
			}},
		}

	case "item/started":
		return mapItemStarted(turnID, scrub, params)

	case "item/commandExecution/outputDelta":
		var p struct {
			ItemID string `json:"itemId"`
			Delta  string `json:"delta"`
		}
		_ = json.Unmarshal(params, &p)
		return MappedNotification{
			Events: []adapters.AdapterEvent{{
				Kind: "agent.terminal.output",
				Payload: &v1.AgentTerminalOutput{
					TurnId: turnID,
					CallId: p.ItemID,
					Data:   []byte(scrub(p.Delta)),
				},
				WriteIntent:     true,
				RawBackendEvent: normMethod,
			}},
		}

	case "item/fileChange/outputDelta":
		var p struct {
			ItemID string `json:"itemId"`
			Delta  string `json:"delta"`
		}
		_ = json.Unmarshal(params, &p)
		return MappedNotification{
			Events: []adapters.AdapterEvent{{
				Kind: "agent.tool.updated",
				Payload: &v1.AgentTool{
					TurnId:        turnID,
					CallId:        p.ItemID,
					Tool:          "fileChange",
					Title:         "fileChange",
					OutputSummary: truncateUTF8(scrub(p.Delta), maxToolSummaryBytes),
					State:         "running",
				},
				WriteIntent:     true,
				RawBackendEvent: normMethod,
			}},
		}

	case "item/completed":
		return mapItemCompleted(turnID, scrub, params)

	case "thread/tokenUsage/updated":
		u := parseCodexUsage(params, accountID, defaultModel)
		return MappedNotification{
			Events: []adapters.AdapterEvent{{
				Kind: "agent.usage",
				Payload: &v1.AgentUsage{
					TurnId:    turnID,
					TokensIn:  u.TokensIn,
					TokensOut: u.TokensOut,
					CostMicro: u.CostMicro,
				},
				Usage:           &u,
				RawBackendEvent: normMethod,
			}},
		}

	case "item/tool/requestUserInput", "turn/inputRequired":
		var p struct {
			Question  string   `json:"question"`
			Options   []string `json:"options"`
			Questions []struct {
				Question string `json:"question"`
				Options  []struct {
					Label string `json:"label"`
				} `json:"options"`
			} `json:"questions"`
		}
		_ = json.Unmarshal(params, &p)
		question := p.Question
		opts := p.Options
		if question == "" && len(p.Questions) > 0 {
			question = p.Questions[0].Question
			for _, o := range p.Questions[0].Options {
				if o.Label != "" {
					opts = append(opts, o.Label)
				}
			}
		}
		return MappedNotification{
			Events: []adapters.AdapterEvent{{
				Kind: "agent.question",
				Payload: &v1.AgentQuestion{
					TurnId:   turnID,
					Question: question,
					Options:  opts,
				},
				RawBackendEvent: normMethod,
			}},
		}

	case "turn/completed":
		return mapTurnCompleted(turnID, scrub, params)

	case "error":
		var p struct {
			Message   string `json:"message"`
			Code      string `json:"code"`
			WillRetry bool   `json:"willRetry"`
			ResetAt   *int64 `json:"resetAt"`
		}
		_ = json.Unmarshal(params, &p)
		if p.WillRetry {
			return MappedNotification{MappedControl: true}
		}
		msg := scrub(p.Message)
		endReason := classifyCodexError(p.Code, msg)
		return MappedNotification{
			Events: []adapters.AdapterEvent{{
				Kind: "turn.ended",
				Payload: &v1.TurnPayload{
					Turn: &v1.Turn{
						Id:        turnID,
						State:     v1.TurnState_TURN_STATE_FAILED,
						EndReason: endReason,
					},
				},
				Outcome: &adapters.TurnOutcome{
					State:        "failed",
					EndReason:    endReason,
					ErrorMessage: msg,
					ResetAt:      p.ResetAt,
				},
				RawBackendEvent: normMethod,
			}},
			Terminal: true,
		}

	default:
		return MappedNotification{
			Events: []adapters.AdapterEvent{{
				Kind:            adapters.EventKindUnmapped,
				Payload:         nil,
				RawBackendEvent: firstNonEmpty(normMethod, "unknown"),
			}},
		}
	}
}

type codexItem struct {
	ID               string `json:"id"`
	Type             string `json:"type"`
	Command          string `json:"command"`
	Tool             string `json:"tool"`
	Server           string `json:"server"`
	Text             string `json:"text"`
	Status           string `json:"status"`
	ExitCode         *int32 `json:"exitCode"`
	AggregatedOutput string `json:"aggregatedOutput"`
	Output           string `json:"output"`
	Summary          any    `json:"summary"`
	Changes          []struct {
		Path      string `json:"path"`
		Kind      string `json:"kind"`
		Change    string `json:"change"`
		Additions int32  `json:"additions"`
		Deletions int32  `json:"deletions"`
	} `json:"changes"`
}

func mapItemStarted(turnID string, scrub func(string) string, params json.RawMessage) MappedNotification {
	var p struct {
		Item codexItem `json:"item"`
	}
	_ = json.Unmarshal(params, &p)
	item := p.Item
	itemType := strings.TrimSpace(item.Type)

	switch itemType {
	case "agentMessage", "reasoning", "userMessage":
		return MappedNotification{MappedControl: true}

	case "commandExecution":
		cmd := scrub(item.Command)
		title := "commandExecution"
		if cmd != "" {
			title = "command: " + truncateUTF8(cmd, 80)
		}
		return MappedNotification{
			Events: []adapters.AdapterEvent{{
				Kind: "agent.tool.started",
				Payload: &v1.AgentTool{
					TurnId:       turnID,
					CallId:       item.ID,
					Tool:         "commandExecution",
					Title:        title,
					InputSummary: truncateUTF8(cmd, maxToolSummaryBytes),
					State:        "running",
				},
				WriteIntent:     true,
				RawBackendEvent: "item/started.commandExecution",
			}},
		}

	case "fileChange":
		paths := make([]string, 0, len(item.Changes))
		for _, ch := range item.Changes {
			if ch.Path != "" {
				paths = append(paths, ch.Path)
			}
		}
		summary := strings.Join(paths, ", ")
		return MappedNotification{
			Events: []adapters.AdapterEvent{{
				Kind: "agent.tool.started",
				Payload: &v1.AgentTool{
					TurnId:       turnID,
					CallId:       item.ID,
					Tool:         "fileChange",
					Title:        firstNonEmpty(summary, "fileChange"),
					InputSummary: truncateUTF8(summary, maxToolSummaryBytes),
					State:        "running",
				},
				WriteIntent:     true,
				RawBackendEvent: "item/started.fileChange",
			}},
		}

	case "mcpToolCall":
		toolName := item.Tool
		if item.Server != "" && toolName != "" {
			toolName = item.Server + "." + toolName
		}
		toolName = firstNonEmpty(toolName, "mcpToolCall")
		return MappedNotification{
			Events: []adapters.AdapterEvent{{
				Kind: "agent.tool.started",
				Payload: &v1.AgentTool{
					TurnId: turnID,
					CallId: item.ID,
					Tool:   toolName,
					Title:  toolName,
					State:  "running",
				},
				WriteIntent:     IsWriteIntentTool(toolName),
				RawBackendEvent: "item/started.mcpToolCall",
			}},
		}

	default:
		if itemType == "" {
			return MappedNotification{MappedControl: true}
		}
		return MappedNotification{
			Events: []adapters.AdapterEvent{{
				Kind: "agent.tool.started",
				Payload: &v1.AgentTool{
					TurnId: turnID,
					CallId: item.ID,
					Tool:   itemType,
					Title:  itemType,
					State:  "running",
				},
				WriteIntent:     IsWriteIntentTool(itemType),
				RawBackendEvent: "item/started." + itemType,
			}},
		}
	}
}

func mapItemCompleted(turnID string, scrub func(string) string, params json.RawMessage) MappedNotification {
	var p struct {
		Item codexItem `json:"item"`
	}
	_ = json.Unmarshal(params, &p)
	item := p.Item
	itemType := strings.TrimSpace(item.Type)

	switch itemType {
	case "userMessage":
		return MappedNotification{MappedControl: true}

	case "agentMessage":
		if strings.TrimSpace(item.Text) == "" {
			return MappedNotification{MappedControl: true}
		}
		return MappedNotification{
			Events: []adapters.AdapterEvent{{
				Kind: "agent.text.final",
				Payload: &v1.AgentText{
					TurnId: turnID,
					ItemId: firstNonEmpty(item.ID, "msg_0"),
					Text:   item.Text,
				},
				RawBackendEvent: "item/completed.agentMessage",
			}},
		}

	case "reasoning":
		summary := extractReasoningSummary(item.Summary, item.Text)
		if summary == "" {
			return MappedNotification{MappedControl: true}
		}
		return MappedNotification{
			Events: []adapters.AdapterEvent{{
				Kind: "agent.reasoning.summary",
				Payload: &v1.AgentText{
					TurnId: turnID,
					ItemId: firstNonEmpty(item.ID, "rsn_0"),
					Text:   summary,
				},
				RawBackendEvent: "item/completed.reasoning",
			}},
		}

	case "commandExecution":
		state := normalizeToolState(item.Status, "succeeded")
		if item.ExitCode != nil && *item.ExitCode != 0 && state == "succeeded" {
			state = "failed"
		}
		toolProto := &v1.AgentTool{
			TurnId:        turnID,
			CallId:        item.ID,
			Tool:          "commandExecution",
			Title:         firstNonEmpty(truncateUTF8(scrub(item.Command), 80), "commandExecution"),
			OutputSummary: truncateUTF8(scrub(firstNonEmpty(item.AggregatedOutput, item.Output)), maxToolSummaryBytes),
			State:         state,
		}
		if item.ExitCode != nil {
			toolProto.ExitCode = proto.Int32(*item.ExitCode)
		}
		return MappedNotification{
			Events: []adapters.AdapterEvent{{
				Kind:            "agent.tool.ended",
				Payload:         toolProto,
				RawBackendEvent: "item/completed.commandExecution",
			}},
		}

	case "fileChange":
		state := normalizeToolState(item.Status, "succeeded")
		var out []adapters.AdapterEvent
		if state != "failed" {
			for _, ch := range item.Changes {
				if strings.TrimSpace(ch.Path) == "" {
					continue
				}
				out = append(out, adapters.AdapterEvent{
					Kind: "agent.file.changed",
					Payload: &v1.AgentFileChanged{
						TurnId:    turnID,
						Path:      ch.Path,
						Change:    normalizeFileChange(firstNonEmpty(ch.Change, ch.Kind)),
						Additions: ch.Additions,
						Deletions: ch.Deletions,
					},
					WriteIntent:     true,
					RawBackendEvent: "item/completed.fileChange",
				})
			}
		}
		out = append(out, adapters.AdapterEvent{
			Kind: "agent.tool.ended",
			Payload: &v1.AgentTool{
				TurnId: turnID,
				CallId: item.ID,
				Tool:   "fileChange",
				Title:  "fileChange",
				State:  state,
			},
			RawBackendEvent: "item/completed.fileChange",
		})
		return MappedNotification{Events: out}

	case "mcpToolCall":
		toolName := item.Tool
		if item.Server != "" && toolName != "" {
			toolName = item.Server + "." + toolName
		}
		toolName = firstNonEmpty(toolName, "mcpToolCall")
		return MappedNotification{
			Events: []adapters.AdapterEvent{{
				Kind: "agent.tool.ended",
				Payload: &v1.AgentTool{
					TurnId:        turnID,
					CallId:        item.ID,
					Tool:          toolName,
					Title:         toolName,
					OutputSummary: truncateUTF8(scrub(item.Output), maxToolSummaryBytes),
					State:         normalizeToolState(item.Status, "succeeded"),
				},
				RawBackendEvent: "item/completed.mcpToolCall",
			}},
		}

	default:
		if itemType == "" {
			return MappedNotification{MappedControl: true}
		}
		return MappedNotification{
			Events: []adapters.AdapterEvent{{
				Kind: "agent.tool.ended",
				Payload: &v1.AgentTool{
					TurnId: turnID,
					CallId: item.ID,
					Tool:   itemType,
					Title:  itemType,
					State:  normalizeToolState(item.Status, "succeeded"),
				},
				RawBackendEvent: "item/completed." + itemType,
			}},
		}
	}
}

func mapTurnCompleted(turnID string, scrub func(string) string, params json.RawMessage) MappedNotification {
	var p struct {
		Status string `json:"status"`
		Turn   *struct {
			ID     string `json:"id"`
			Status string `json:"status"`
			Error  *struct {
				Message string `json:"message"`
				Code    string `json:"code"`
				ResetAt *int64 `json:"resetAt"`
			} `json:"error"`
		} `json:"turn"`
		Error *struct {
			Message string `json:"message"`
			Code    string `json:"code"`
			ResetAt *int64 `json:"resetAt"`
		} `json:"error"`
	}
	_ = json.Unmarshal(params, &p)

	status := strings.ToLower(strings.TrimSpace(p.Status))
	if status == "" && p.Turn != nil {
		status = strings.ToLower(strings.TrimSpace(p.Turn.Status))
	}
	errObj := p.Error
	if errObj == nil && p.Turn != nil {
		errObj = p.Turn.Error
	}

	var (
		stateProto v1.TurnState
		stateStr   string
		endReason  string
		errMsg     string
		resetAt    *int64
	)

	switch status {
	case "", "completed", "succeeded":
		stateProto = v1.TurnState_TURN_STATE_COMPLETED
		stateStr = "completed"
	case "interrupted", "cancelled", "stopped":
		stateProto = v1.TurnState_TURN_STATE_STOPPED
		stateStr = "stopped"
		endReason = "stopped"
	default:
		stateProto = v1.TurnState_TURN_STATE_FAILED
		stateStr = "failed"
		code := ""
		if errObj != nil {
			errMsg = scrub(errObj.Message)
			code = errObj.Code
			resetAt = errObj.ResetAt
		}
		endReason = classifyCodexError(code, errMsg)
	}

	return MappedNotification{
		Events: []adapters.AdapterEvent{{
			Kind: "turn.ended",
			Payload: &v1.TurnPayload{
				Turn: &v1.Turn{
					Id:        turnID,
					State:     stateProto,
					EndReason: endReason,
				},
			},
			Outcome: &adapters.TurnOutcome{
				State:        stateStr,
				EndReason:    endReason,
				ErrorMessage: errMsg,
				ResetAt:      resetAt,
			},
			RawBackendEvent: "turn/completed." + firstNonEmpty(status, "completed"),
		}},
		Terminal: true,
	}
}

func parseCodexUsage(params json.RawMessage, accountID, defaultModel string) adapters.Usage {
	var p struct {
		TokensIn   int64  `json:"tokensIn"`
		TokensOut  int64  `json:"tokensOut"`
		CostMicro  int64  `json:"costMicro"`
		Model      string `json:"model"`
		TokenUsage *struct {
			Last *struct {
				InputTokens  int64 `json:"inputTokens"`
				OutputTokens int64 `json:"outputTokens"`
			} `json:"last"`
			Total *struct {
				InputTokens  int64 `json:"inputTokens"`
				OutputTokens int64 `json:"outputTokens"`
			} `json:"total"`
		} `json:"tokenUsage"`
	}
	_ = json.Unmarshal(params, &p)
	inTok := p.TokensIn
	outTok := p.TokensOut
	if inTok == 0 && outTok == 0 && p.TokenUsage != nil {
		if p.TokenUsage.Last != nil {
			inTok = p.TokenUsage.Last.InputTokens
			outTok = p.TokenUsage.Last.OutputTokens
		} else if p.TokenUsage.Total != nil {
			inTok = p.TokenUsage.Total.InputTokens
			outTok = p.TokenUsage.Total.OutputTokens
		}
	}
	return adapters.Usage{
		TokensIn:  inTok,
		TokensOut: outTok,
		CostMicro: p.CostMicro,
		AccountID: accountID,
		Model:     firstNonEmpty(p.Model, defaultModel),
	}
}

func extractReasoningSummary(summary any, text string) string {
	switch v := summary.(type) {
	case string:
		if strings.TrimSpace(v) != "" {
			return v
		}
	case []any:
		var parts []string
		for _, elem := range v {
			if s, ok := elem.(string); ok && strings.TrimSpace(s) != "" {
				parts = append(parts, s)
			}
		}
		if len(parts) > 0 {
			return strings.Join(parts, "\n")
		}
	}
	return strings.TrimSpace(text)
}

func classifyCodexError(code, msg string) string {
	combined := strings.ToLower(code + " " + msg)
	switch {
	case strings.Contains(combined, "rate_limit"),
		strings.Contains(combined, "rate limit"),
		strings.Contains(combined, "429"),
		strings.Contains(combined, "quota"),
		strings.Contains(combined, "usage_limit"):
		return "quota"
	case strings.Contains(combined, "unauthorized"),
		strings.Contains(combined, "invalid_api_key"),
		strings.Contains(combined, "401"):
		return "backend_down"
	default:
		return "backend_error"
	}
}

func normalizePlanStepState(s string) string {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "in_progress", "inprogress", "running", "active":
		return "in_progress"
	case "completed", "done", "succeeded":
		return "completed"
	default:
		return "pending"
	}
}

func normalizeToolState(s, fallback string) string {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "running", "in_progress", "inprogress":
		return "running"
	case "succeeded", "completed", "ok", "done":
		return "succeeded"
	case "failed", "error", "denied", "declined":
		return "failed"
	default:
		return fallback
	}
}

func normalizeFileChange(s string) string {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "add", "added", "create", "created":
		return "added"
	case "delete", "deleted", "remove", "removed":
		return "deleted"
	case "rename", "renamed", "move", "moved":
		return "renamed"
	default:
		return "modified"
	}
}

func truncateUTF8(s string, maxBytes int) string {
	if len(s) <= maxBytes {
		return s
	}
	if maxBytes <= 3 {
		return s[:maxBytes]
	}
	return s[:maxBytes-3] + "..."
}

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if trimmed := strings.TrimSpace(v); trimmed != "" {
			return trimmed
		}
	}
	return ""
}
