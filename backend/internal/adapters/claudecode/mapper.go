package claudecode

import (
	"encoding/json"
	"fmt"
	"math"
	"strings"

	"google.golang.org/protobuf/proto"

	v1 "github.com/CodeByVoid/guildhall/backend/gen/guildhall/v1"
	"github.com/CodeByVoid/guildhall/backend/internal/adapters"
	"github.com/CodeByVoid/guildhall/backend/internal/secrets"
)

const maxToolSummaryBytes = 1024

// writeIntentTools lists normalized Claude Code tool names that mutate files or run shell commands
// and therefore set AdapterEvent.WriteIntent = true for C4 lazy branch-lock acquisition.
var writeIntentTools = map[string]struct{}{
	"bash":               {},
	"shell":              {},
	"sh":                 {},
	"terminal":           {},
	"exec":               {},
	"run_command":        {},
	"write":              {},
	"edit":               {},
	"multiedit":          {},
	"notebookedit":       {},
	"write_file":         {},
	"edit_file":          {},
	"patch_file":         {},
	"apply_patch":        {},
	"create_file":        {},
	"delete_file":        {},
	"move_file":          {},
	"str_replace_editor": {},
	"file_write":         {},
	"file_edit":          {},
	"git_commit":         {},
	"git_checkout":       {},
	"git_apply":          {},
	"git_merge":          {},
	"git_rebase":         {},
}

// fileMutatorTools identifies tools whose successful completion emits `agent.file.changed`.
var fileMutatorTools = map[string]string{
	"write":        "modified",
	"create_file":  "added",
	"edit":         "modified",
	"multiedit":    "modified",
	"notebookedit": "modified",
	"write_file":   "modified",
	"edit_file":    "modified",
	"patch_file":   "modified",
	"apply_patch":  "modified",
	"delete_file":  "deleted",
	"move_file":    "renamed",
}

// IsWriteIntentTool reports whether toolName modifies files or executes shell commands.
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
	if idx := strings.LastIndex(norm, "__"); idx >= 0 && idx+2 < len(norm) {
		if _, ok := writeIntentTools[norm[idx+2:]]; ok {
			return true
		}
	}
	return false
}

// ControlRequest represents an inbound Claude Code bidirectional control_request needing a
// control_response written back to stdin (e.g. `can_use_tool`).
type ControlRequest struct {
	RequestID string
	Subtype   string
	ToolName  string
	Input     map[string]any
}

// MappedLine holds the canonical Guild Hall AdapterEvent(s) and control signals produced by one
// Claude Code `stream-json` NDJSON line.
type MappedLine struct {
	Events         []adapters.AdapterEvent
	SessionID      string
	Model          string
	ControlRequest *ControlRequest
	Terminal       bool
	Keepalive      bool
	MappedControl  bool // recognized non-event control line (not counted as unmapped)
}

type trackedTool struct {
	callID   string
	name     string
	filePath string
	isShell  bool
	fileKind string // "added" | "modified" | "deleted" | "renamed" | ""
}

// TurnMapper holds per-turn mapping state across Claude Code stream-json NDJSON lines so
// tool_use/tool_result correlation, deduplication, and session_id capture remain exact.
type TurnMapper struct {
	turnID       string
	accountID    string
	defaultModel string
	mcpToken     secrets.Secret
	credSecrets  *secrets.Secrets

	toolsByID      map[string]trackedTool
	startedCallIDs map[string]bool
	streamedText   map[string]bool
	blockToItem    map[int]string
	currentMsgID   string
	lastItemID     string
	sawFinalText   bool
}

// NewTurnMapper constructs a stateful mapper for one Claude Code turn.
func NewTurnMapper(turnID, accountID, defaultModel string, mcpToken secrets.Secret, credSecrets *secrets.Secrets) *TurnMapper {
	return &TurnMapper{
		turnID:         turnID,
		accountID:      accountID,
		defaultModel:   defaultModel,
		mcpToken:       mcpToken,
		credSecrets:    credSecrets,
		toolsByID:      make(map[string]trackedTool),
		startedCallIDs: make(map[string]bool),
		streamedText:   make(map[string]bool),
		blockToItem:    make(map[int]string),
	}
}

func (m *TurnMapper) scrub(s string) string {
	if s == "" {
		return s
	}
	out := secrets.ScrubString(s, m.mcpToken)
	if m.credSecrets != nil {
		out = m.credSecrets.Scrub(out)
	}
	return out
}

// MapLine translates one NDJSON line emitted by `claude --output-format stream-json --verbose`.
func (m *TurnMapper) MapLine(line []byte) MappedLine {
	trimmed := strings.TrimSpace(string(line))
	if trimmed == "" {
		return MappedLine{Keepalive: true}
	}

	var env struct {
		Type      string          `json:"type"`
		Subtype   string          `json:"subtype"`
		SessionID string          `json:"session_id"`
		Model     string          `json:"model"`
		Event     json.RawMessage `json:"event"`
		Message   json.RawMessage `json:"message"`
		RequestID string          `json:"request_id"`
		Request   json.RawMessage `json:"request"`
		ToolName  string          `json:"tool_name"`
		Input     map[string]any  `json:"input"`
	}
	if err := json.Unmarshal([]byte(trimmed), &env); err != nil {
		return MappedLine{
			Events: []adapters.AdapterEvent{{
				Kind:            adapters.EventKindUnmapped,
				RawBackendEvent: "invalid_json",
			}},
		}
	}

	topType := strings.ToLower(strings.TrimSpace(env.Type))
	subType := strings.ToLower(strings.TrimSpace(env.Subtype))

	switch topType {
	case "", "ping", "keep_alive", "heartbeat":
		return MappedLine{Keepalive: true}

	case "system":
		return m.mapSystem(subType, env.SessionID, env.Model)

	case "stream_event":
		res := m.mapStreamEvent(env.Event)
		res.SessionID = firstNonEmpty(res.SessionID, env.SessionID)
		return res

	case "assistant":
		res := m.mapAssistant(env.Message)
		res.SessionID = env.SessionID
		return res

	case "user":
		res := m.mapUser(env.Message)
		res.SessionID = env.SessionID
		return res

	case "result":
		return m.mapResult(trimmed, subType, env.SessionID)

	case "control_request":
		return m.mapControlRequest(env.RequestID, env.Request)

	case "permission_request":
		return MappedLine{
			SessionID: env.SessionID,
			ControlRequest: &ControlRequest{
				RequestID: firstNonEmpty(env.RequestID, "perm_0"),
				Subtype:   "can_use_tool",
				ToolName:  env.ToolName,
				Input:     env.Input,
			},
			MappedControl: true,
		}

	case "control_response":
		return MappedLine{
			SessionID:     env.SessionID,
			MappedControl: true,
		}

	default:
		rawName := topType
		if subType != "" {
			rawName = topType + "/" + subType
		}
		return MappedLine{
			SessionID: env.SessionID,
			Events: []adapters.AdapterEvent{{
				Kind:            adapters.EventKindUnmapped,
				Payload:         nil,
				RawBackendEvent: rawName,
			}},
		}
	}
}

func (m *TurnMapper) mapSystem(subType, sessionID, model string) MappedLine {
	switch subType {
	case "init":
		if model != "" && m.defaultModel == "" {
			m.defaultModel = model
		}
		return MappedLine{
			SessionID:     sessionID,
			Model:         model,
			MappedControl: true,
		}
	case "status", "compact_boundary", "hook_response", "hook_started", "hook_progress", "task_notification":
		return MappedLine{
			SessionID:     sessionID,
			MappedControl: true,
		}
	default:
		raw := "system"
		if subType != "" {
			raw = "system/" + subType
		}
		return MappedLine{
			SessionID: sessionID,
			Events: []adapters.AdapterEvent{{
				Kind:            adapters.EventKindUnmapped,
				RawBackendEvent: raw,
			}},
		}
	}
}

func (m *TurnMapper) mapStreamEvent(raw json.RawMessage) MappedLine {
	if len(raw) == 0 {
		return MappedLine{MappedControl: true}
	}
	var ev struct {
		Type    string `json:"type"`
		Index   int    `json:"index"`
		Message struct {
			ID    string `json:"id"`
			Model string `json:"model"`
		} `json:"message"`
		ContentBlock struct {
			Type string `json:"type"`
			ID   string `json:"id"`
			Name string `json:"name"`
		} `json:"content_block"`
		Delta struct {
			Type        string `json:"type"`
			Text        string `json:"text"`
			Thinking    string `json:"thinking"`
			PartialJSON string `json:"partial_json"`
		} `json:"delta"`
		Usage *claudeUsage `json:"usage"`
	}
	if err := json.Unmarshal(raw, &ev); err != nil {
		return MappedLine{
			Events: []adapters.AdapterEvent{{
				Kind:            adapters.EventKindUnmapped,
				RawBackendEvent: "stream_event/invalid",
			}},
		}
	}

	switch strings.ToLower(strings.TrimSpace(ev.Type)) {
	case "message_start":
		if ev.Message.ID != "" {
			m.currentMsgID = ev.Message.ID
		}
		if ev.Message.Model != "" && m.defaultModel == "" {
			m.defaultModel = ev.Message.Model
		}
		return MappedLine{MappedControl: true, Model: ev.Message.Model}

	case "content_block_start":
		itemID := firstNonEmpty(ev.ContentBlock.ID, m.currentMsgID, fmt.Sprintf("blk_%d", ev.Index))
		m.blockToItem[ev.Index] = itemID
		if strings.EqualFold(ev.ContentBlock.Type, "tool_use") && ev.ContentBlock.ID != "" {
			if !m.startedCallIDs[ev.ContentBlock.ID] {
				m.startedCallIDs[ev.ContentBlock.ID] = true
				m.recordTool(ev.ContentBlock.ID, ev.ContentBlock.Name, nil)
				return MappedLine{
					Events: []adapters.AdapterEvent{{
						Kind: "agent.tool.started",
						Payload: &v1.AgentTool{
							TurnId: m.turnID,
							CallId: ev.ContentBlock.ID,
							Tool:   ev.ContentBlock.Name,
							Title:  ev.ContentBlock.Name,
							State:  "running",
						},
						WriteIntent:     IsWriteIntentTool(ev.ContentBlock.Name),
						RawBackendEvent: "stream_event.content_block_start",
					}},
				}
			}
		}
		return MappedLine{MappedControl: true}

	case "content_block_delta":
		itemID := firstNonEmpty(m.blockToItem[ev.Index], m.currentMsgID, fmt.Sprintf("msg_%d", ev.Index))
		switch strings.ToLower(strings.TrimSpace(ev.Delta.Type)) {
		case "text_delta":
			if ev.Delta.Text == "" {
				return MappedLine{MappedControl: true}
			}
			m.streamedText[itemID] = true
			if m.currentMsgID != "" {
				m.streamedText[m.currentMsgID] = true
			}
			m.lastItemID = itemID
			return MappedLine{
				Events: []adapters.AdapterEvent{{
					Kind: "agent.text.delta",
					Payload: &v1.AgentText{
						TurnId: m.turnID,
						ItemId: itemID,
						Text:   ev.Delta.Text,
					},
					RawBackendEvent: "stream_event.text_delta",
				}},
			}

		case "thinking_delta":
			if ev.Delta.Thinking == "" {
				return MappedLine{MappedControl: true}
			}
			return MappedLine{
				Events: []adapters.AdapterEvent{{
					Kind: "agent.reasoning.summary",
					Payload: &v1.AgentText{
						TurnId: m.turnID,
						ItemId: firstNonEmpty(itemID, "thinking_0"),
						Text:   ev.Delta.Thinking,
					},
					RawBackendEvent: "stream_event.thinking_delta",
				}},
			}

		case "input_json_delta", "signature_delta":
			return MappedLine{MappedControl: true}

		default:
			return MappedLine{
				Events: []adapters.AdapterEvent{{
					Kind:            adapters.EventKindUnmapped,
					RawBackendEvent: "stream_event.delta." + ev.Delta.Type,
				}},
			}
		}

	case "content_block_stop", "message_stop", "ping":
		return MappedLine{MappedControl: true}

	case "message_delta":
		if ev.Usage != nil && (ev.Usage.totalIn() > 0 || ev.Usage.OutputTokens > 0) {
			u := m.toAdapterUsage(ev.Usage, 0, "")
			return MappedLine{
				Events: []adapters.AdapterEvent{{
					Kind: "agent.usage",
					Payload: &v1.AgentUsage{
						TurnId:    m.turnID,
						TokensIn:  u.TokensIn,
						TokensOut: u.TokensOut,
						CostMicro: u.CostMicro,
					},
					Usage:           &u,
					RawBackendEvent: "stream_event.message_delta",
				}},
			}
		}
		return MappedLine{MappedControl: true}

	default:
		return MappedLine{
			Events: []adapters.AdapterEvent{{
				Kind:            adapters.EventKindUnmapped,
				RawBackendEvent: "stream_event." + ev.Type,
			}},
		}
	}
}

func (m *TurnMapper) mapAssistant(raw json.RawMessage) MappedLine {
	var msg struct {
		ID      string `json:"id"`
		Model   string `json:"model"`
		Content []struct {
			Type     string         `json:"type"`
			Text     string         `json:"text"`
			Thinking string         `json:"thinking"`
			ID       string         `json:"id"`
			Name     string         `json:"name"`
			Input    map[string]any `json:"input"`
		} `json:"content"`
	}
	if err := json.Unmarshal(raw, &msg); err != nil {
		return MappedLine{
			Events: []adapters.AdapterEvent{{
				Kind:            adapters.EventKindUnmapped,
				RawBackendEvent: "assistant/invalid",
			}},
		}
	}
	if msg.Model != "" && m.defaultModel == "" {
		m.defaultModel = msg.Model
	}
	itemID := firstNonEmpty(msg.ID, "msg_0")

	var out []adapters.AdapterEvent
	for _, blk := range msg.Content {
		switch strings.ToLower(strings.TrimSpace(blk.Type)) {
		case "text":
			if blk.Text == "" {
				continue
			}
			// Avoid duplicating text already streamed token-by-token for the exact same message id.
			if msg.ID != "" && m.streamedText[msg.ID] {
				continue
			}
			m.lastItemID = itemID
			out = append(out, adapters.AdapterEvent{
				Kind: "agent.text.delta",
				Payload: &v1.AgentText{
					TurnId: m.turnID,
					ItemId: itemID,
					Text:   blk.Text,
				},
				RawBackendEvent: "assistant.text",
			})

		case "thinking":
			if blk.Thinking == "" {
				continue
			}
			out = append(out, adapters.AdapterEvent{
				Kind: "agent.reasoning.summary",
				Payload: &v1.AgentText{
					TurnId: m.turnID,
					ItemId: firstNonEmpty(msg.ID, "thinking_0"),
					Text:   blk.Thinking,
				},
				RawBackendEvent: "assistant.thinking",
			})

		case "tool_use":
			out = append(out, m.mapToolUseBlock(blk.ID, blk.Name, blk.Input)...)

		default:
			out = append(out, adapters.AdapterEvent{
				Kind:            adapters.EventKindUnmapped,
				RawBackendEvent: "assistant." + blk.Type,
			})
		}
	}
	if len(out) == 0 {
		return MappedLine{MappedControl: true}
	}
	return MappedLine{Events: out}
}

func (m *TurnMapper) mapToolUseBlock(callID, name string, input map[string]any) []adapters.AdapterEvent {
	var out []adapters.AdapterEvent
	norm := strings.ToLower(strings.TrimSpace(name))

	// Special plan/todo tool -> canonical `agent.plan`.
	if norm == "todowrite" {
		if steps := parseTodoWriteSteps(input); len(steps) > 0 {
			out = append(out, adapters.AdapterEvent{
				Kind: "agent.plan",
				Payload: &v1.AgentPlan{
					TurnId: m.turnID,
					Steps:  steps,
				},
				RawBackendEvent: "assistant.tool_use.TodoWrite",
			})
		}
	}

	// Special question tool -> canonical `agent.question`.
	if norm == "askuserquestion" || norm == "mcp__guildhall__ask_question" {
		if q, opts := parseAskQuestion(input); q != "" {
			out = append(out, adapters.AdapterEvent{
				Kind: "agent.question",
				Payload: &v1.AgentQuestion{
					TurnId:   m.turnID,
					Question: q,
					Options:  opts,
				},
				RawBackendEvent: "assistant.tool_use." + name,
			})
		}
	}

	m.recordTool(callID, name, input)
	summary := m.scrub(summarizeToolInput(name, input))
	kind := "agent.tool.started"
	if m.startedCallIDs[callID] {
		// Already emitted a bare agent.tool.started on content_block_start; emit update with input summary.
		kind = "agent.tool.updated"
	} else {
		m.startedCallIDs[callID] = true
	}
	out = append(out, adapters.AdapterEvent{
		Kind: kind,
		Payload: &v1.AgentTool{
			TurnId:       m.turnID,
			CallId:       callID,
			Tool:         name,
			Title:        toolTitle(name, input),
			InputSummary: summary,
			State:        "running",
		},
		WriteIntent:     IsWriteIntentTool(name),
		RawBackendEvent: "assistant.tool_use",
	})
	return out
}

func (m *TurnMapper) recordTool(callID, name string, input map[string]any) {
	if callID == "" {
		return
	}
	norm := strings.ToLower(strings.TrimSpace(name))
	_, isShell := claudeShellTools[norm]
	fileKind := fileMutatorTools[norm]
	filePath := extractStringInput(input, "file_path", "path", "notebook_path")
	prev := m.toolsByID[callID]
	if filePath == "" {
		filePath = prev.filePath
	}
	m.toolsByID[callID] = trackedTool{
		callID:   callID,
		name:     firstNonEmpty(name, prev.name),
		filePath: filePath,
		isShell:  isShell || prev.isShell,
		fileKind: firstNonEmpty(fileKind, prev.fileKind),
	}
}

func (m *TurnMapper) mapUser(raw json.RawMessage) MappedLine {
	var msg struct {
		Content json.RawMessage `json:"content"`
	}
	if err := json.Unmarshal(raw, &msg); err != nil {
		return MappedLine{
			Events: []adapters.AdapterEvent{{
				Kind:            adapters.EventKindUnmapped,
				RawBackendEvent: "user/invalid",
			}},
		}
	}
	if len(msg.Content) == 0 || msg.Content[0] != '[' {
		// Plain user text echo; mapped internal control.
		return MappedLine{MappedControl: true}
	}
	var blocks []struct {
		Type      string          `json:"type"`
		ToolUseID string          `json:"tool_use_id"`
		Content   json.RawMessage `json:"content"`
		IsError   bool            `json:"is_error"`
		ExitCode  *int32          `json:"exit_code"`
	}
	if err := json.Unmarshal(msg.Content, &blocks); err != nil {
		return MappedLine{
			Events: []adapters.AdapterEvent{{
				Kind:            adapters.EventKindUnmapped,
				RawBackendEvent: "user/content_invalid",
			}},
		}
	}

	var out []adapters.AdapterEvent
	for _, blk := range blocks {
		if !strings.EqualFold(blk.Type, "tool_result") {
			continue
		}
		tracked := m.toolsByID[blk.ToolUseID]
		outputText := m.scrub(extractToolResultText(blk.Content))

		// Shell tool output -> canonical `agent.terminal.output`.
		if tracked.isShell && outputText != "" {
			out = append(out, adapters.AdapterEvent{
				Kind: "agent.terminal.output",
				Payload: &v1.AgentTerminalOutput{
					TurnId: m.turnID,
					CallId: blk.ToolUseID,
					Data:   []byte(outputText),
				},
				WriteIntent:     true,
				RawBackendEvent: "user.tool_result.terminal",
			})
		}

		// File-mutating tool completion -> canonical `agent.file.changed`.
		if !blk.IsError && tracked.fileKind != "" && tracked.filePath != "" {
			out = append(out, adapters.AdapterEvent{
				Kind: "agent.file.changed",
				Payload: &v1.AgentFileChanged{
					TurnId: m.turnID,
					Path:   tracked.filePath,
					Change: tracked.fileKind,
				},
				WriteIntent:     true,
				RawBackendEvent: "user.tool_result.file_changed",
			})
		}

		state := "succeeded"
		if blk.IsError {
			state = "failed"
		}
		toolProto := &v1.AgentTool{
			TurnId:        m.turnID,
			CallId:        blk.ToolUseID,
			Tool:          tracked.name,
			Title:         firstNonEmpty(tracked.name, blk.ToolUseID),
			OutputSummary: truncateUTF8(outputText, maxToolSummaryBytes),
			State:         state,
		}
		if blk.ExitCode != nil {
			toolProto.ExitCode = proto.Int32(*blk.ExitCode)
		}
		out = append(out, adapters.AdapterEvent{
			Kind:            "agent.tool.ended",
			Payload:         toolProto,
			RawBackendEvent: "user.tool_result",
		})
	}
	if len(out) == 0 {
		return MappedLine{MappedControl: true}
	}
	return MappedLine{Events: out}
}

func (m *TurnMapper) mapControlRequest(reqID string, raw json.RawMessage) MappedLine {
	var inner struct {
		Subtype  string         `json:"subtype"`
		ToolName string         `json:"tool_name"`
		Input    map[string]any `json:"input"`
	}
	if len(raw) > 0 {
		_ = json.Unmarshal(raw, &inner)
	}
	sub := strings.ToLower(strings.TrimSpace(inner.Subtype))
	if sub == "can_use_tool" {
		return MappedLine{
			ControlRequest: &ControlRequest{
				RequestID: firstNonEmpty(reqID, "ctrl_0"),
				Subtype:   sub,
				ToolName:  inner.ToolName,
				Input:     inner.Input,
			},
			MappedControl: true,
		}
	}
	return MappedLine{
		Events: []adapters.AdapterEvent{{
			Kind:            adapters.EventKindUnmapped,
			RawBackendEvent: "control_request." + sub,
		}},
	}
}

type claudeUsage struct {
	InputTokens              int64 `json:"input_tokens"`
	OutputTokens             int64 `json:"output_tokens"`
	CacheCreationInputTokens int64 `json:"cache_creation_input_tokens"`
	CacheReadInputTokens     int64 `json:"cache_read_input_tokens"`
}

func (u *claudeUsage) totalIn() int64 {
	if u == nil {
		return 0
	}
	return u.InputTokens + u.CacheCreationInputTokens + u.CacheReadInputTokens
}

func (m *TurnMapper) toAdapterUsage(u *claudeUsage, totalCostUSD float64, model string) adapters.Usage {
	var inTok, outTok int64
	if u != nil {
		inTok = u.totalIn()
		outTok = u.OutputTokens
	}
	costMicro := int64(math.Round(totalCostUSD * 1_000_000))
	return adapters.Usage{
		TokensIn:  inTok,
		TokensOut: outTok,
		CostMicro: costMicro,
		AccountID: m.accountID,
		Model:     firstNonEmpty(model, m.defaultModel),
	}
}

func (m *TurnMapper) mapResult(trimmed, subType, sessionID string) MappedLine {
	var payload struct {
		IsError      bool         `json:"is_error"`
		Result       string       `json:"result"`
		Error        string       `json:"error"`
		ErrorCode    string       `json:"error_code"`
		ResetAt      *int64       `json:"reset_at"`
		TotalCostUSD float64      `json:"total_cost_usd"`
		Model        string       `json:"model"`
		Usage        *claudeUsage `json:"usage"`
	}
	_ = json.Unmarshal([]byte(trimmed), &payload)

	var out []adapters.AdapterEvent
	if !payload.IsError && strings.TrimSpace(payload.Result) != "" {
		m.sawFinalText = true
		out = append(out, adapters.AdapterEvent{
			Kind: "agent.text.final",
			Payload: &v1.AgentText{
				TurnId: m.turnID,
				ItemId: firstNonEmpty(m.lastItemID, "msg_final"),
				Text:   payload.Result,
			},
			RawBackendEvent: "result." + subType,
		})
	}

	var usage *adapters.Usage
	if payload.Usage != nil || payload.TotalCostUSD > 0 {
		u := m.toAdapterUsage(payload.Usage, payload.TotalCostUSD, payload.Model)
		if u.TokensIn > 0 || u.TokensOut > 0 || u.CostMicro > 0 {
			usage = &u
			out = append(out, adapters.AdapterEvent{
				Kind: "agent.usage",
				Payload: &v1.AgentUsage{
					TurnId:    m.turnID,
					TokensIn:  u.TokensIn,
					TokensOut: u.TokensOut,
					CostMicro: u.CostMicro,
				},
				Usage:           usage,
				RawBackendEvent: "result.usage",
			})
		}
	}

	stateProto := v1.TurnState_TURN_STATE_COMPLETED
	stateStr := "completed"
	endReason := ""
	errMsg := ""

	switch {
	case subType == "interrupted" || subType == "stopped" || subType == "cancelled":
		stateProto = v1.TurnState_TURN_STATE_STOPPED
		stateStr = "stopped"
		endReason = "stopped"

	case payload.IsError || strings.HasPrefix(subType, "error"):
		stateProto = v1.TurnState_TURN_STATE_FAILED
		stateStr = "failed"
		errMsg = m.scrub(firstNonEmpty(payload.Error, payload.Result))
		endReason = classifyClaudeError(subType, payload.ErrorCode, errMsg)
	}

	turnProto := &v1.Turn{
		Id:        m.turnID,
		State:     stateProto,
		EndReason: endReason,
	}
	if usage != nil {
		turnProto.TokensIn = usage.TokensIn
		turnProto.TokensOut = usage.TokensOut
		turnProto.CostMicro = usage.CostMicro
	}
	out = append(out, adapters.AdapterEvent{
		Kind:    "turn.ended",
		Payload: &v1.TurnPayload{Turn: turnProto},
		Usage:   usage,
		Outcome: &adapters.TurnOutcome{
			State:        stateStr,
			EndReason:    endReason,
			ErrorMessage: errMsg,
			ResetAt:      payload.ResetAt,
		},
		RawBackendEvent: "result." + firstNonEmpty(subType, stateStr),
	})

	return MappedLine{
		Events:    out,
		SessionID: sessionID,
		Terminal:  true,
	}
}

func classifyClaudeError(subType, errorCode, msg string) string {
	combined := strings.ToLower(subType + " " + errorCode + " " + msg)
	switch {
	case strings.Contains(combined, "rate_limit"),
		strings.Contains(combined, "rate limit"),
		strings.Contains(combined, "429"),
		strings.Contains(combined, "quota"),
		strings.Contains(combined, "overloaded"):
		return "quota"
	case subType == "error_max_turns":
		return "max_turns"
	case strings.Contains(combined, "auth"),
		strings.Contains(combined, "unauthorized"),
		strings.Contains(combined, "invalid_api_key"),
		strings.Contains(combined, "401"):
		return "backend_down"
	default:
		return "backend_error"
	}
}

func parseTodoWriteSteps(input map[string]any) []*v1.PlanStep {
	rawTodos, ok := input["todos"]
	if !ok {
		return nil
	}
	items, ok := rawTodos.([]any)
	if !ok || len(items) == 0 {
		return nil
	}
	steps := make([]*v1.PlanStep, 0, len(items))
	for _, item := range items {
		m, ok := item.(map[string]any)
		if !ok {
			continue
		}
		title := extractStringInput(m, "content", "title", "activeForm")
		if title == "" {
			continue
		}
		steps = append(steps, &v1.PlanStep{
			Title: title,
			State: normalizePlanStepState(extractStringInput(m, "status", "state")),
		})
	}
	return steps
}

func parseAskQuestion(input map[string]any) (string, []string) {
	if q := extractStringInput(input, "question"); q != "" {
		return q, extractStringSlice(input["options"])
	}
	if qs, ok := input["questions"].([]any); ok && len(qs) > 0 {
		if first, ok := qs[0].(map[string]any); ok {
			return extractStringInput(first, "question"), extractStringSlice(first["options"])
		}
	}
	return "", nil
}

func extractStringSlice(v any) []string {
	arr, ok := v.([]any)
	if !ok {
		return nil
	}
	out := make([]string, 0, len(arr))
	for _, elem := range arr {
		switch x := elem.(type) {
		case string:
			if strings.TrimSpace(x) != "" {
				out = append(out, x)
			}
		case map[string]any:
			if label := extractStringInput(x, "label", "value", "title"); label != "" {
				out = append(out, label)
			}
		}
	}
	return out
}

func extractToolResultText(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	var asString string
	if err := json.Unmarshal(raw, &asString); err == nil {
		return asString
	}
	var blocks []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}
	if err := json.Unmarshal(raw, &blocks); err == nil {
		var parts []string
		for _, b := range blocks {
			if b.Text != "" {
				parts = append(parts, b.Text)
			}
		}
		return strings.Join(parts, "\n")
	}
	return string(raw)
}

func toolTitle(name string, input map[string]any) string {
	if p := extractStringInput(input, "file_path", "path", "notebook_path"); p != "" {
		return name + " " + p
	}
	if cmd := extractStringInput(input, "command", "cmd"); cmd != "" {
		head := cmd
		if idx := strings.IndexByte(head, '\n'); idx >= 0 {
			head = head[:idx]
		}
		return name + ": " + truncateUTF8(head, 80)
	}
	return name
}

func summarizeToolInput(name string, input map[string]any) string {
	if len(input) == 0 {
		return ""
	}
	if cmd := extractStringInput(input, "command", "cmd"); cmd != "" {
		return truncateUTF8(cmd, maxToolSummaryBytes)
	}
	if p := extractStringInput(input, "file_path", "path", "notebook_path"); p != "" {
		return truncateUTF8(p, maxToolSummaryBytes)
	}
	if pat := extractStringInput(input, "pattern"); pat != "" {
		return truncateUTF8(pat, maxToolSummaryBytes)
	}
	raw, err := json.Marshal(input)
	if err != nil {
		return name
	}
	return truncateUTF8(string(raw), maxToolSummaryBytes)
}

func normalizePlanStepState(s string) string {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "in_progress", "running", "active":
		return "in_progress"
	case "completed", "done", "succeeded":
		return "completed"
	default:
		return "pending"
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
