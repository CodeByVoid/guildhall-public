package hermes

import (
	"encoding/base64"
	"encoding/json"
	"strings"

	"google.golang.org/protobuf/proto"

	v1 "github.com/CodeByVoid/guildhall/backend/gen/guildhall/v1"
	"github.com/CodeByVoid/guildhall/backend/internal/adapters"
)

// SessionKeyForThread formats the thread-scoped Hermes session key `thr_<id>`
// (Master Plan C5.1, Dev Plan §3.4), avoiding double-prefixing if threadID already has `thr_`.
func SessionKeyForThread(threadID string) string {
	id := strings.TrimSpace(threadID)
	if id == "" {
		return ""
	}
	if strings.HasPrefix(id, "thr_") {
		return id
	}
	return "thr_" + id
}

// MappedSSEResult holds the Guild Hall AdapterEvent(s) produced by one Hermes SSE frame,
// along with control metadata extracted for the adapter's run loop.
type MappedSSEResult struct {
	Events    []adapters.AdapterEvent
	RunID     string // populated on run.started when present
	Terminal  bool   // true on run.completed / run.stopped / run.failed
	Keepalive bool   // true on ping / heartbeat (ignored, not counted as unmapped)
}

// writeIntentTools lists normalized tool names whose execution modifies files or runs shell commands
// and therefore sets AdapterEvent.WriteIntent = true (Master Plan C5, mapping.md §3.3).
var writeIntentTools = map[string]struct{}{
	"terminal":           {},
	"bash":               {},
	"shell":              {},
	"sh":                 {},
	"exec":               {},
	"run_command":        {},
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

// IsWriteIntentTool reports whether toolName triggers lazy branch-lock acquisition in C4 turns.
func IsWriteIntentTool(toolName string) bool {
	norm := strings.ToLower(strings.TrimSpace(toolName))
	if _, ok := writeIntentTools[norm]; ok {
		return true
	}
	// Match dotted/namespaced variants like "local.bash" or "fs.write_file".
	if idx := strings.LastIndex(norm, "."); idx >= 0 && idx+1 < len(norm) {
		if _, ok := writeIntentTools[norm[idx+1:]]; ok {
			return true
		}
	}
	return false
}

// MapSSEEvent translates one Hermes SSEEvent into canonical Guild Hall AdapterEvent(s)
// following backend/internal/adapters/mapping.md.
func MapSSEEvent(turnID, accountID, defaultModel string, ev SSEEvent) MappedSSEResult {
	eventName := strings.ToLower(strings.TrimSpace(ev.Event))
	rawData := strings.TrimSpace(ev.Data)

	// Parse JSON envelope to support type fallback when SSE `event:` is empty or "message".
	var envelope map[string]json.RawMessage
	if rawData != "" && strings.HasPrefix(rawData, "{") {
		_ = json.Unmarshal([]byte(rawData), &envelope)
	}
	if eventName == "" || eventName == "message" {
		if t := jsonString(envelope, "type"); t != "" {
			eventName = strings.ToLower(strings.TrimSpace(t))
		}
	}

	switch eventName {
	case "", "ping", "heartbeat", "keepalive":
		return MappedSSEResult{Keepalive: true}

	case "run.started":
		return MappedSSEResult{
			RunID: jsonString(envelope, "run_id"),
		}

	case "text.delta", "content.delta", "message.delta", "assistant.delta":
		itemID := firstNonEmpty(jsonString(envelope, "item_id"), "msg_0")
		text := firstNonEmptyRaw(jsonString(envelope, "delta"), jsonString(envelope, "text"))
		return MappedSSEResult{
			Events: []adapters.AdapterEvent{{
				Kind: "agent.text.delta",
				Payload: &v1.AgentText{
					TurnId: turnID,
					ItemId: itemID,
					Text:   text,
				},
				RawBackendEvent: eventName,
			}},
		}

	case "text.final", "content.final", "message.final", "assistant.final":
		itemID := firstNonEmpty(jsonString(envelope, "item_id"), "msg_0")
		text := firstNonEmptyRaw(jsonString(envelope, "text"), jsonString(envelope, "content"))
		msgID := jsonString(envelope, "message_id")
		return MappedSSEResult{
			Events: []adapters.AdapterEvent{{
				Kind: "agent.text.final",
				Payload: &v1.AgentText{
					TurnId:    turnID,
					ItemId:    itemID,
					Text:      text,
					MessageId: msgID,
				},
				RawBackendEvent: eventName,
			}},
		}

	case "reasoning.summary", "thinking.summary":
		itemID := firstNonEmpty(jsonString(envelope, "item_id"), "reasoning_0")
		text := firstNonEmptyRaw(jsonString(envelope, "text"), jsonString(envelope, "summary"))
		return MappedSSEResult{
			Events: []adapters.AdapterEvent{{
				Kind: "agent.reasoning.summary",
				Payload: &v1.AgentText{
					TurnId: turnID,
					ItemId: itemID,
					Text:   text,
				},
				RawBackendEvent: eventName,
			}},
		}

	case "plan.updated", "plan":
		var payload struct {
			Steps []struct {
				Title string `json:"title"`
				State string `json:"state"`
			} `json:"steps"`
		}
		_ = json.Unmarshal([]byte(rawData), &payload)
		steps := make([]*v1.PlanStep, 0, len(payload.Steps))
		for _, st := range payload.Steps {
			steps = append(steps, &v1.PlanStep{
				Title: st.Title,
				State: normalizePlanStepState(st.State),
			})
		}
		return MappedSSEResult{
			Events: []adapters.AdapterEvent{{
				Kind: "agent.plan",
				Payload: &v1.AgentPlan{
					TurnId: turnID,
					Steps:  steps,
				},
				RawBackendEvent: eventName,
			}},
		}

	case "tool.started", "tool_call.started":
		return mapToolEvent(turnID, eventName, "agent.tool.started", "running", true, rawData)

	case "tool.updated", "tool_call.updated":
		return mapToolEvent(turnID, eventName, "agent.tool.updated", "running", true, rawData)

	case "tool.ended", "tool_call.ended", "tool_call.completed", "tool.result":
		return mapToolEvent(turnID, eventName, "agent.tool.ended", "succeeded", false, rawData)

	case "terminal.output":
		var payload struct {
			CallID     string `json:"call_id"`
			Data       string `json:"data"`
			DataBase64 string `json:"data_base64"`
		}
		_ = json.Unmarshal([]byte(rawData), &payload)
		var outBytes []byte
		if payload.DataBase64 != "" {
			if decoded, err := base64.StdEncoding.DecodeString(payload.DataBase64); err == nil {
				outBytes = decoded
			}
		} else {
			outBytes = []byte(payload.Data)
		}
		return MappedSSEResult{
			Events: []adapters.AdapterEvent{{
				Kind: "agent.terminal.output",
				Payload: &v1.AgentTerminalOutput{
					TurnId: turnID,
					CallId: payload.CallID,
					Data:   outBytes,
				},
				WriteIntent:     true,
				RawBackendEvent: eventName,
			}},
		}

	case "file.changed":
		var payload struct {
			Path      string `json:"path"`
			Change    string `json:"change"`
			Additions int32  `json:"additions"`
			Deletions int32  `json:"deletions"`
		}
		_ = json.Unmarshal([]byte(rawData), &payload)
		return MappedSSEResult{
			Events: []adapters.AdapterEvent{{
				Kind: "agent.file.changed",
				Payload: &v1.AgentFileChanged{
					TurnId:    turnID,
					Path:      payload.Path,
					Change:    normalizeFileChange(payload.Change),
					Additions: payload.Additions,
					Deletions: payload.Deletions,
				},
				WriteIntent:     true,
				RawBackendEvent: eventName,
			}},
		}

	case "usage", "run.usage":
		u := parseUsageJSON(rawData, accountID, defaultModel)
		return MappedSSEResult{
			Events: []adapters.AdapterEvent{{
				Kind: "agent.usage",
				Payload: &v1.AgentUsage{
					TurnId:    turnID,
					TokensIn:  u.TokensIn,
					TokensOut: u.TokensOut,
					CostMicro: u.CostMicro,
				},
				Usage:           &u,
				RawBackendEvent: eventName,
			}},
		}

	case "question", "input.required":
		var payload struct {
			Question string   `json:"question"`
			Options  []string `json:"options"`
		}
		_ = json.Unmarshal([]byte(rawData), &payload)
		return MappedSSEResult{
			Events: []adapters.AdapterEvent{{
				Kind: "agent.question",
				Payload: &v1.AgentQuestion{
					TurnId:   turnID,
					Question: payload.Question,
					Options:  payload.Options,
				},
				RawBackendEvent: eventName,
			}},
		}

	case "run.completed", "turn.completed", "done":
		var payload struct {
			FinalText string          `json:"final_text"`
			ItemID    string          `json:"item_id"`
			Usage     json.RawMessage `json:"usage"`
		}
		_ = json.Unmarshal([]byte(rawData), &payload)
		var out []adapters.AdapterEvent
		if payload.FinalText != "" {
			out = append(out, adapters.AdapterEvent{
				Kind: "agent.text.final",
				Payload: &v1.AgentText{
					TurnId: turnID,
					ItemId: firstNonEmpty(payload.ItemID, "msg_0"),
					Text:   payload.FinalText,
				},
				RawBackendEvent: eventName,
			})
		}
		var usage *adapters.Usage
		if len(payload.Usage) > 0 && string(payload.Usage) != "null" {
			u := parseUsageJSON(string(payload.Usage), accountID, defaultModel)
			usage = &u
			out = append(out, adapters.AdapterEvent{
				Kind: "agent.usage",
				Payload: &v1.AgentUsage{
					TurnId:    turnID,
					TokensIn:  u.TokensIn,
					TokensOut: u.TokensOut,
					CostMicro: u.CostMicro,
				},
				Usage:           usage,
				RawBackendEvent: eventName,
			})
		}
		turnProto := &v1.Turn{
			Id:    turnID,
			State: v1.TurnState_TURN_STATE_COMPLETED,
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
				State: "completed",
			},
			RawBackendEvent: eventName,
		})
		return MappedSSEResult{Events: out, Terminal: true}

	case "run.stopped", "run.cancelled":
		var payload struct {
			Reason string          `json:"reason"`
			Usage  json.RawMessage `json:"usage"`
		}
		_ = json.Unmarshal([]byte(rawData), &payload)
		reason := strings.TrimSpace(payload.Reason)
		if reason == "" {
			reason = "stopped"
		}
		var usage *adapters.Usage
		var out []adapters.AdapterEvent
		if len(payload.Usage) > 0 && string(payload.Usage) != "null" {
			u := parseUsageJSON(string(payload.Usage), accountID, defaultModel)
			usage = &u
			out = append(out, adapters.AdapterEvent{
				Kind: "agent.usage",
				Payload: &v1.AgentUsage{
					TurnId:    turnID,
					TokensIn:  u.TokensIn,
					TokensOut: u.TokensOut,
					CostMicro: u.CostMicro,
				},
				Usage:           usage,
				RawBackendEvent: eventName,
			})
		}
		turnProto := &v1.Turn{
			Id:        turnID,
			State:     v1.TurnState_TURN_STATE_STOPPED,
			EndReason: reason,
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
				State:     "stopped",
				EndReason: reason,
			},
			RawBackendEvent: eventName,
		})
		return MappedSSEResult{Events: out, Terminal: true}

	case "run.failed", "error":
		var payload struct {
			Code    string `json:"code"`
			Reason  string `json:"reason"`
			Message string `json:"message"`
			ResetAt *int64 `json:"reset_at"`
		}
		_ = json.Unmarshal([]byte(rawData), &payload)
		endReason := classifyFailureReason(payload.Reason, payload.Code)
		turnProto := &v1.Turn{
			Id:        turnID,
			State:     v1.TurnState_TURN_STATE_FAILED,
			EndReason: endReason,
		}
		return MappedSSEResult{
			Events: []adapters.AdapterEvent{{
				Kind:    "turn.ended",
				Payload: &v1.TurnPayload{Turn: turnProto},
				Outcome: &adapters.TurnOutcome{
					State:        "failed",
					EndReason:    endReason,
					ErrorMessage: payload.Message,
					ResetAt:      payload.ResetAt,
				},
				RawBackendEvent: eventName,
			}},
			Terminal: true,
		}

	default:
		return MappedSSEResult{
			Events: []adapters.AdapterEvent{{
				Kind:            adapters.EventKindUnmapped,
				Payload:         nil,
				RawBackendEvent: eventName,
			}},
		}
	}
}

func mapToolEvent(turnID, rawEvent, ghKind, defaultState string, checkWrite bool, rawData string) MappedSSEResult {
	var payload struct {
		CallID        string `json:"call_id"`
		Tool          string `json:"tool"`
		Name          string `json:"name"`
		Title         string `json:"title"`
		InputSummary  string `json:"input_summary"`
		OutputSummary string `json:"output_summary"`
		State         string `json:"state"`
		Permission    string `json:"permission"`
		ExitCode      *int32 `json:"exit_code"`
	}
	_ = json.Unmarshal([]byte(rawData), &payload)
	toolName := firstNonEmpty(payload.Tool, payload.Name)
	state := normalizeToolState(payload.State, defaultState)
	outputSummary := payload.OutputSummary
	if payload.Permission != "" {
		permNote := "permission: " + payload.Permission
		if outputSummary == "" {
			outputSummary = permNote
		} else {
			outputSummary = permNote + " — " + outputSummary
		}
	}
	toolProto := &v1.AgentTool{
		TurnId:        turnID,
		CallId:        payload.CallID,
		Tool:          toolName,
		Title:         firstNonEmpty(payload.Title, toolName),
		InputSummary:  payload.InputSummary,
		OutputSummary: outputSummary,
		State:         state,
	}
	if payload.ExitCode != nil {
		toolProto.ExitCode = proto.Int32(*payload.ExitCode)
	}
	writeIntent := checkWrite && IsWriteIntentTool(toolName)
	return MappedSSEResult{
		Events: []adapters.AdapterEvent{{
			Kind:            ghKind,
			Payload:         toolProto,
			WriteIntent:     writeIntent,
			RawBackendEvent: rawEvent,
		}},
	}
}

func parseUsageJSON(raw, accountID, defaultModel string) adapters.Usage {
	var payload struct {
		TokensIn  int64  `json:"tokens_in"`
		TokensOut int64  `json:"tokens_out"`
		CostMicro int64  `json:"cost_micro"`
		Model     string `json:"model"`
	}
	_ = json.Unmarshal([]byte(raw), &payload)
	return adapters.Usage{
		TokensIn:  payload.TokensIn,
		TokensOut: payload.TokensOut,
		CostMicro: payload.CostMicro,
		AccountID: accountID,
		Model:     firstNonEmpty(payload.Model, defaultModel),
	}
}

func classifyFailureReason(reason, code string) string {
	for _, candidate := range []string{strings.ToLower(strings.TrimSpace(reason)), strings.ToLower(strings.TrimSpace(code))} {
		switch candidate {
		case "":
			continue
		case "rate_limit", "rate_limited", "quota", "quota_exceeded", "429":
			return "quota"
		case "backend_exited", "backend_down", "budget_cap", "stopped":
			return candidate
		default:
			return candidate
		}
	}
	return "backend_error"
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

func normalizeToolState(s, fallback string) string {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "running", "in_progress":
		return "running"
	case "succeeded", "completed", "ok", "done":
		return "succeeded"
	case "failed", "error", "denied":
		return "failed"
	default:
		return fallback
	}
}

func normalizeFileChange(s string) string {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "added", "created":
		return "added"
	case "deleted", "removed":
		return "deleted"
	case "renamed", "moved":
		return "renamed"
	default:
		return "modified"
	}
}

func jsonString(m map[string]json.RawMessage, key string) string {
	if m == nil {
		return ""
	}
	raw, ok := m[key]
	if !ok {
		return ""
	}
	var s string
	if err := json.Unmarshal(raw, &s); err != nil {
		return ""
	}
	return s
}

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if trimmed := strings.TrimSpace(v); trimmed != "" {
			return trimmed
		}
	}
	return ""
}

func firstNonEmptyRaw(values ...string) string {
	for _, v := range values {
		if v != "" {
			return v
		}
	}
	return ""
}
