package acp

import (
	"encoding/json"
	"strings"
	"sync"
	"unicode/utf8"

	"google.golang.org/protobuf/proto"

	v1 "github.com/CodeByVoid/guildhall/backend/gen/guildhall/v1"
	"github.com/CodeByVoid/guildhall/backend/internal/adapters"
	"github.com/CodeByVoid/guildhall/backend/internal/secrets"
)

const maxToolSummaryBytes = 1024

// writeIntentKinds lists ACP tool call kinds that mutate files or execute commands (C4 lock trigger).
var writeIntentKinds = map[string]struct{}{
	"edit":    {},
	"delete":  {},
	"move":    {},
	"execute": {},
}

// writeIntentTools lists normalized tool names that mutate files or execute shell commands.
var writeIntentTools = map[string]struct{}{
	"bash":               {},
	"shell":              {},
	"sh":                 {},
	"terminal":           {},
	"exec":               {},
	"execute":            {},
	"run_command":        {},
	"write":              {},
	"edit":               {},
	"multiedit":          {},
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

// IsWriteIntentTool reports whether an ACP tool kind or name sets WriteIntent = true.
func IsWriteIntentTool(kind, toolName string) bool {
	if _, ok := writeIntentKinds[strings.ToLower(strings.TrimSpace(kind))]; ok {
		return true
	}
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

// MappedNotification holds canonical Guild Hall AdapterEvent(s) produced by one ACP notification.
type MappedNotification struct {
	Events        []adapters.AdapterEvent
	MappedControl bool
}

type trackedTool struct {
	tool  string
	title string
	kind  string
	paths []string
}

// TurnMapper maintains lightweight per-turn correlation state across ACP `session/update`
// notifications (accumulated message text for finalization, tool metadata across tool_call and
// tool_call_update, and secret scrubbing).
type TurnMapper struct {
	mu          sync.Mutex
	turnID      string
	accountID   string
	model       string
	mcpToken    secrets.Secret
	credSecrets *secrets.Secrets

	tools      map[string]trackedTool
	textBuf    strings.Builder
	emittedFin bool
	lastUsage  *adapters.Usage
}

// NewTurnMapper constructs a TurnMapper for one ACP turn.
func NewTurnMapper(turnID, accountID, model string, mcpToken secrets.Secret, credSecrets *secrets.Secrets) *TurnMapper {
	return &TurnMapper{
		turnID:      turnID,
		accountID:   accountID,
		model:       model,
		mcpToken:    mcpToken,
		credSecrets: credSecrets,
		tools:       make(map[string]trackedTool),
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

// ExtractSessionID extracts `sessionId` from any ACP notification params.
func ExtractSessionID(params json.RawMessage) string {
	if len(params) == 0 {
		return ""
	}
	var p struct {
		SessionID string `json:"sessionId"`
	}
	_ = json.Unmarshal(params, &p)
	return strings.TrimSpace(p.SessionID)
}

// MapNotification translates one ACP JSON-RPC notification into canonical Guild Hall AdapterEvent(s).
func (m *TurnMapper) MapNotification(method string, params json.RawMessage) MappedNotification {
	normMethod := strings.TrimSpace(method)
	switch normMethod {
	case "session/update":
		return m.mapSessionUpdate(params)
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

type acpContentBlock struct {
	Type    string           `json:"type"`
	Text    string           `json:"text,omitempty"`
	Path    string           `json:"path,omitempty"`
	OldText string           `json:"oldText,omitempty"`
	NewText string           `json:"newText,omitempty"`
	Change  string           `json:"change,omitempty"`
	Output  string           `json:"output,omitempty"`
	Data    string           `json:"data,omitempty"`
	Content *acpContentBlock `json:"content,omitempty"`
}

type acpLocation struct {
	Path string `json:"path"`
	Line int    `json:"line,omitempty"`
}

type acpUpdatePayload struct {
	SessionUpdate string          `json:"sessionUpdate"`
	Content       json.RawMessage `json:"content,omitempty"`
	Text          string          `json:"text,omitempty"`
	ItemID        string          `json:"itemId,omitempty"`
	ToolCallID    string          `json:"toolCallId,omitempty"`
	Title         string          `json:"title,omitempty"`
	Kind          string          `json:"kind,omitempty"`
	Tool          string          `json:"tool,omitempty"`
	Status        string          `json:"status,omitempty"`
	RawInput      map[string]any  `json:"rawInput,omitempty"`
	RawOutput     any             `json:"rawOutput,omitempty"`
	ExitCode      *int32          `json:"exitCode,omitempty"`
	Locations     []acpLocation   `json:"locations,omitempty"`
	Entries       []struct {
		Content  string `json:"content"`
		Title    string `json:"title"`
		Status   string `json:"status"`
		State    string `json:"state"`
		Priority string `json:"priority"`
	} `json:"entries,omitempty"`
	Steps []struct {
		Content string `json:"content"`
		Title   string `json:"title"`
		Status  string `json:"status"`
		State   string `json:"state"`
	} `json:"steps,omitempty"`
	TokensIn  int64 `json:"tokensIn,omitempty"`
	TokensOut int64 `json:"tokensOut,omitempty"`
	CostMicro int64 `json:"costMicro,omitempty"`
	InputTok  int64 `json:"inputTokens,omitempty"`
	OutputTok int64 `json:"outputTokens,omitempty"`
	Usage     *struct {
		TokensIn     int64  `json:"tokensIn,omitempty"`
		TokensOut    int64  `json:"tokensOut,omitempty"`
		InputTokens  int64  `json:"inputTokens,omitempty"`
		OutputTokens int64  `json:"outputTokens,omitempty"`
		CostMicro    int64  `json:"costMicro,omitempty"`
		Model        string `json:"model,omitempty"`
	} `json:"usage,omitempty"`
	Model    string   `json:"model,omitempty"`
	Question string   `json:"question,omitempty"`
	Options  []string `json:"options,omitempty"`
}

func (m *TurnMapper) mapSessionUpdate(params json.RawMessage) MappedNotification {
	var envelope struct {
		SessionID string           `json:"sessionId"`
		Update    acpUpdatePayload `json:"update"`
	}
	if err := json.Unmarshal(params, &envelope); err != nil {
		return MappedNotification{
			Events: []adapters.AdapterEvent{{
				Kind:            adapters.EventKindUnmapped,
				Payload:         nil,
				RawBackendEvent: "session/update.invalid_json",
			}},
		}
	}
	u := envelope.Update
	kind := strings.TrimSpace(u.SessionUpdate)

	switch kind {
	case "current_mode_update", "available_commands_update", "config_option_update",
		"session_info_update", "user_message_chunk":
		return MappedNotification{MappedControl: true}

	case "agent_thought_chunk":
		text := extractUpdateText(u.Content, u.Text)
		if text == "" {
			return MappedNotification{MappedControl: true}
		}
		return MappedNotification{
			Events: []adapters.AdapterEvent{{
				Kind: "agent.reasoning.summary",
				Payload: &v1.AgentText{
					TurnId: m.turnID,
					ItemId: firstNonEmpty(u.ItemID, "rsn_0"),
					Text:   m.scrub(text),
				},
				RawBackendEvent: "session/update.agent_thought_chunk",
			}},
		}

	case "agent_message_chunk":
		text := extractUpdateText(u.Content, u.Text)
		if text == "" {
			return MappedNotification{MappedControl: true}
		}
		clean := m.scrub(text)
		m.mu.Lock()
		m.textBuf.WriteString(clean)
		m.mu.Unlock()
		return MappedNotification{
			Events: []adapters.AdapterEvent{{
				Kind: "agent.text.delta",
				Payload: &v1.AgentText{
					TurnId: m.turnID,
					ItemId: firstNonEmpty(u.ItemID, "msg_0"),
					Text:   clean,
				},
				RawBackendEvent: "session/update.agent_message_chunk",
			}},
		}

	case "plan":
		steps := make([]*v1.PlanStep, 0, len(u.Entries)+len(u.Steps))
		for _, e := range u.Entries {
			title := firstNonEmpty(e.Content, e.Title)
			if title == "" {
				continue
			}
			steps = append(steps, &v1.PlanStep{
				Title: m.scrub(title),
				State: normalizePlanStepState(firstNonEmpty(e.State, e.Status)),
			})
		}
		for _, st := range u.Steps {
			title := firstNonEmpty(st.Title, st.Content)
			if title == "" {
				continue
			}
			steps = append(steps, &v1.PlanStep{
				Title: m.scrub(title),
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
					TurnId: m.turnID,
					Steps:  steps,
				},
				RawBackendEvent: "session/update.plan",
			}},
		}

	case "tool_call":
		return m.mapToolCallStart(u)

	case "tool_call_update":
		return m.mapToolCallUpdate(u)

	case "usage_update", "token_usage", "usage":
		usage := m.extractUsage(u)
		m.mu.Lock()
		cp := usage
		m.lastUsage = &cp
		m.mu.Unlock()
		return MappedNotification{
			Events: []adapters.AdapterEvent{{
				Kind: "agent.usage",
				Payload: &v1.AgentUsage{
					TurnId:    m.turnID,
					TokensIn:  usage.TokensIn,
					TokensOut: usage.TokensOut,
					CostMicro: usage.CostMicro,
				},
				Usage:           &usage,
				RawBackendEvent: "session/update." + kind,
			}},
		}

	case "input_required", "question":
		q := firstNonEmpty(u.Question, extractUpdateText(u.Content, u.Text))
		return MappedNotification{
			Events: []adapters.AdapterEvent{{
				Kind: "agent.question",
				Payload: &v1.AgentQuestion{
					TurnId:   m.turnID,
					Question: m.scrub(q),
					Options:  u.Options,
				},
				RawBackendEvent: "session/update." + kind,
			}},
		}

	default:
		rawName := "session/update"
		if kind != "" {
			rawName += "." + kind
		}
		return MappedNotification{
			Events: []adapters.AdapterEvent{{
				Kind:            adapters.EventKindUnmapped,
				Payload:         nil,
				RawBackendEvent: rawName,
			}},
		}
	}
}

func (m *TurnMapper) mapToolCallStart(u acpUpdatePayload) MappedNotification {
	callID := firstNonEmpty(u.ToolCallID, "tc_0")
	toolName := firstNonEmpty(u.Tool, u.Kind, u.Title, "tool")
	title := firstNonEmpty(u.Title, toolName)
	paths := extractLocationPaths(u.Locations, u.RawInput)
	inputSummary := summarizeRawInput(u.RawInput, paths)

	m.mu.Lock()
	m.tools[callID] = trackedTool{
		tool:  toolName,
		title: title,
		kind:  strings.ToLower(strings.TrimSpace(u.Kind)),
		paths: paths,
	}
	m.mu.Unlock()

	return MappedNotification{
		Events: []adapters.AdapterEvent{{
			Kind: "agent.tool.started",
			Payload: &v1.AgentTool{
				TurnId:       m.turnID,
				CallId:       callID,
				Tool:         toolName,
				Title:        truncateUTF8(m.scrub(title), maxToolSummaryBytes),
				InputSummary: truncateUTF8(m.scrub(inputSummary), maxToolSummaryBytes),
				State:        "running",
			},
			WriteIntent:     IsWriteIntentTool(u.Kind, toolName),
			RawBackendEvent: "session/update.tool_call",
		}},
	}
}

func (m *TurnMapper) mapToolCallUpdate(u acpUpdatePayload) MappedNotification {
	callID := firstNonEmpty(u.ToolCallID, "tc_0")

	m.mu.Lock()
	prev := m.tools[callID]
	toolName := firstNonEmpty(u.Tool, prev.tool, u.Kind, u.Title, "tool")
	title := firstNonEmpty(u.Title, prev.title, toolName)
	toolKind := firstNonEmpty(strings.ToLower(strings.TrimSpace(u.Kind)), prev.kind)
	paths := extractLocationPaths(u.Locations, u.RawInput)
	if len(paths) == 0 {
		paths = prev.paths
	}
	m.tools[callID] = trackedTool{
		tool:  toolName,
		title: title,
		kind:  toolKind,
		paths: paths,
	}
	m.mu.Unlock()

	blocks := parseContentBlocks(u.Content)
	statusNorm := strings.ToLower(strings.TrimSpace(u.Status))
	terminal := statusNorm == "completed" || statusNorm == "succeeded" || statusNorm == "done" ||
		statusNorm == "failed" || statusNorm == "error" || statusNorm == "cancelled"

	var out []adapters.AdapterEvent
	var outputParts []string
	var emittedPaths = make(map[string]struct{})

	for _, blk := range blocks {
		blkType := strings.ToLower(strings.TrimSpace(blk.Type))
		switch blkType {
		case "diff":
			if blk.Path != "" {
				emittedPaths[blk.Path] = struct{}{}
				adds, dels := countDiffLines(blk.OldText, blk.NewText)
				change := normalizeFileChange(blk.Change)
				if blk.Change == "" {
					if blk.OldText == "" && blk.NewText != "" {
						change = "added"
					} else if blk.OldText != "" && blk.NewText == "" {
						change = "deleted"
					} else {
						change = "modified"
					}
				}
				out = append(out, adapters.AdapterEvent{
					Kind: "agent.file.changed",
					Payload: &v1.AgentFileChanged{
						TurnId:    m.turnID,
						Path:      blk.Path,
						Change:    change,
						Additions: adds,
						Deletions: dels,
					},
					WriteIntent:     true,
					RawBackendEvent: "session/update.tool_call_update.diff",
				})
			}

		case "terminal", "terminal_output":
			chunk := firstNonEmpty(blk.Output, blk.Data, blk.Text)
			if chunk != "" {
				cleanChunk := m.scrub(chunk)
				outputParts = append(outputParts, cleanChunk)
				out = append(out, adapters.AdapterEvent{
					Kind: "agent.terminal.output",
					Payload: &v1.AgentTerminalOutput{
						TurnId: m.turnID,
						CallId: callID,
						Data:   []byte(cleanChunk),
					},
					WriteIntent:     true,
					RawBackendEvent: "session/update.tool_call_update.terminal",
				})
			}

		case "content":
			if blk.Content != nil && blk.Content.Text != "" {
				outputParts = append(outputParts, m.scrub(blk.Content.Text))
			}

		default:
			if blk.Text != "" {
				outputParts = append(outputParts, m.scrub(blk.Text))
			}
		}
	}

	if rawOut := stringifyRawOutput(u.RawOutput); rawOut != "" {
		cleanOut := m.scrub(rawOut)
		if toolKind == "execute" {
			out = append(out, adapters.AdapterEvent{
				Kind: "agent.terminal.output",
				Payload: &v1.AgentTerminalOutput{
					TurnId: m.turnID,
					CallId: callID,
					Data:   []byte(cleanOut),
				},
				WriteIntent:     true,
				RawBackendEvent: "session/update.tool_call_update.execute_output",
			})
		}
		outputParts = append(outputParts, cleanOut)
	}

	if terminal && (statusNorm != "failed" && statusNorm != "error" && statusNorm != "cancelled") {
		if toolKind == "edit" || toolKind == "delete" || toolKind == "move" {
			change := "modified"
			switch toolKind {
			case "delete":
				change = "deleted"
			case "move":
				change = "renamed"
			}
			for _, p := range paths {
				if _, seen := emittedPaths[p]; seen {
					continue
				}
				out = append(out, adapters.AdapterEvent{
					Kind: "agent.file.changed",
					Payload: &v1.AgentFileChanged{
						TurnId: m.turnID,
						Path:   p,
						Change: change,
					},
					WriteIntent:     true,
					RawBackendEvent: "session/update.tool_call_update.file",
				})
			}
		}
	}

	outputSummary := truncateUTF8(strings.Join(outputParts, "\n"), maxToolSummaryBytes)
	if terminal {
		state := normalizeToolState(u.Status, "succeeded")
		if u.ExitCode != nil && *u.ExitCode != 0 && state == "succeeded" {
			state = "failed"
		}
		toolProto := &v1.AgentTool{
			TurnId:        m.turnID,
			CallId:        callID,
			Tool:          toolName,
			Title:         truncateUTF8(m.scrub(title), maxToolSummaryBytes),
			OutputSummary: outputSummary,
			State:         state,
		}
		if u.ExitCode != nil {
			toolProto.ExitCode = proto.Int32(*u.ExitCode)
		}
		out = append(out, adapters.AdapterEvent{
			Kind:            "agent.tool.ended",
			Payload:         toolProto,
			RawBackendEvent: "session/update.tool_call_update",
		})
	} else {
		out = append(out, adapters.AdapterEvent{
			Kind: "agent.tool.updated",
			Payload: &v1.AgentTool{
				TurnId:        m.turnID,
				CallId:        callID,
				Tool:          toolName,
				Title:         truncateUTF8(m.scrub(title), maxToolSummaryBytes),
				OutputSummary: outputSummary,
				State:         "running",
			},
			WriteIntent:     IsWriteIntentTool(toolKind, toolName),
			RawBackendEvent: "session/update.tool_call_update",
		})
	}

	return MappedNotification{Events: out}
}

// FinalizePrompt builds the final text (when chunks were streamed), optional bundled usage, and
// terminal `turn.ended` events from the ACP `session/prompt` response.
func (m *TurnMapper) FinalizePrompt(stopReason string, promptUsage *adapters.Usage, errMsg string) []adapters.AdapterEvent {
	m.mu.Lock()
	accText := m.textBuf.String()
	needFinal := !m.emittedFin && accText != ""
	if needFinal {
		m.emittedFin = true
	}
	usage := promptUsage
	if usage == nil && m.lastUsage != nil {
		cp := *m.lastUsage
		usage = &cp
	}
	m.mu.Unlock()

	var out []adapters.AdapterEvent
	if needFinal {
		out = append(out, adapters.AdapterEvent{
			Kind: "agent.text.final",
			Payload: &v1.AgentText{
				TurnId: m.turnID,
				ItemId: "msg_0",
				Text:   accText,
			},
			RawBackendEvent: "session/prompt.result",
		})
	}
	if promptUsage != nil && (promptUsage.TokensIn > 0 || promptUsage.TokensOut > 0 || promptUsage.CostMicro > 0) {
		out = append(out, adapters.AdapterEvent{
			Kind: "agent.usage",
			Payload: &v1.AgentUsage{
				TurnId:    m.turnID,
				TokensIn:  promptUsage.TokensIn,
				TokensOut: promptUsage.TokensOut,
				CostMicro: promptUsage.CostMicro,
			},
			Usage:           promptUsage,
			RawBackendEvent: "session/prompt.usage",
		})
	}

	normStop := strings.ToLower(strings.TrimSpace(stopReason))
	var (
		turnState v1.TurnState
		stateStr  string
		endReason string
	)
	switch normStop {
	case "", "end_turn":
		turnState = v1.TurnState_TURN_STATE_COMPLETED
		stateStr = "completed"
	case "max_tokens", "max_turn_requests":
		turnState = v1.TurnState_TURN_STATE_COMPLETED
		stateStr = "completed"
		endReason = normStop
	case "cancelled", "stopped", "interrupted":
		turnState = v1.TurnState_TURN_STATE_STOPPED
		stateStr = "stopped"
		endReason = "stopped"
	case "refusal":
		turnState = v1.TurnState_TURN_STATE_FAILED
		stateStr = "failed"
		endReason = "refusal"
	default:
		turnState = v1.TurnState_TURN_STATE_FAILED
		stateStr = "failed"
		endReason = classifyACPError(normStop, errMsg)
	}

	turnProto := &v1.Turn{
		Id:        m.turnID,
		State:     turnState,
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
			ErrorMessage: m.scrub(errMsg),
		},
		RawBackendEvent: "session/prompt." + firstNonEmpty(normStop, "end_turn"),
	})
	return out
}

func (m *TurnMapper) extractUsage(u acpUpdatePayload) adapters.Usage {
	inTok := u.TokensIn
	if inTok == 0 {
		inTok = u.InputTok
	}
	outTok := u.TokensOut
	if outTok == 0 {
		outTok = u.OutputTok
	}
	cost := u.CostMicro
	model := firstNonEmpty(u.Model, m.model)
	if u.Usage != nil {
		if u.Usage.TokensIn > 0 {
			inTok = u.Usage.TokensIn
		} else if u.Usage.InputTokens > 0 {
			inTok = u.Usage.InputTokens
		}
		if u.Usage.TokensOut > 0 {
			outTok = u.Usage.TokensOut
		} else if u.Usage.OutputTokens > 0 {
			outTok = u.Usage.OutputTokens
		}
		if u.Usage.CostMicro > 0 {
			cost = u.Usage.CostMicro
		}
		model = firstNonEmpty(u.Usage.Model, model)
	}
	return adapters.Usage{
		TokensIn:  inTok,
		TokensOut: outTok,
		CostMicro: cost,
		AccountID: m.accountID,
		Model:     model,
	}
}

func extractUpdateText(rawContent json.RawMessage, fallbackText string) string {
	if len(rawContent) > 0 && string(rawContent) != "null" {
		var blk acpContentBlock
		if err := json.Unmarshal(rawContent, &blk); err == nil && blk.Text != "" {
			return blk.Text
		}
		var blocks []acpContentBlock
		if err := json.Unmarshal(rawContent, &blocks); err == nil && len(blocks) > 0 {
			var b strings.Builder
			for _, bl := range blocks {
				if bl.Text != "" {
					b.WriteString(bl.Text)
				} else if bl.Content != nil && bl.Content.Text != "" {
					b.WriteString(bl.Content.Text)
				}
			}
			if b.Len() > 0 {
				return b.String()
			}
		}
		var s string
		if err := json.Unmarshal(rawContent, &s); err == nil && s != "" {
			return s
		}
	}
	return fallbackText
}

func parseContentBlocks(raw json.RawMessage) []acpContentBlock {
	if len(raw) == 0 || string(raw) == "null" {
		return nil
	}
	var blocks []acpContentBlock
	if err := json.Unmarshal(raw, &blocks); err == nil {
		return blocks
	}
	var single acpContentBlock
	if err := json.Unmarshal(raw, &single); err == nil && (single.Type != "" || single.Text != "" || single.Path != "") {
		return []acpContentBlock{single}
	}
	return nil
}

func extractLocationPaths(locs []acpLocation, rawInput map[string]any) []string {
	seen := make(map[string]struct{})
	var out []string
	add := func(p string) {
		p = strings.TrimSpace(p)
		if p == "" {
			return
		}
		if _, ok := seen[p]; !ok {
			seen[p] = struct{}{}
			out = append(out, p)
		}
	}
	for _, l := range locs {
		add(l.Path)
	}
	if rawInput != nil {
		for _, k := range []string{"path", "file_path", "filePath", "target", "destination"} {
			if v, ok := rawInput[k].(string); ok {
				add(v)
			}
		}
		if arr, ok := rawInput["paths"].([]any); ok {
			for _, item := range arr {
				if s, ok := item.(string); ok {
					add(s)
				}
			}
		}
	}
	return out
}

func summarizeRawInput(rawInput map[string]any, paths []string) string {
	if rawInput != nil {
		for _, k := range []string{"command", "cmd"} {
			if s, ok := rawInput[k].(string); ok && strings.TrimSpace(s) != "" {
				return strings.TrimSpace(s)
			}
		}
	}
	if len(paths) > 0 {
		return strings.Join(paths, ", ")
	}
	return ""
}

func stringifyRawOutput(v any) string {
	if v == nil {
		return ""
	}
	switch x := v.(type) {
	case string:
		return x
	case map[string]any:
		for _, k := range []string{"output", "stdout", "text", "summary"} {
			if s, ok := x[k].(string); ok && s != "" {
				return s
			}
		}
	}
	return ""
}

func countDiffLines(oldText, newText string) (additions, deletions int32) {
	if newText != "" {
		additions = int32(strings.Count(newText, "\n") + 1) //nolint:gosec // bounded diff size
	}
	if oldText != "" {
		deletions = int32(strings.Count(oldText, "\n") + 1) //nolint:gosec // bounded diff size
	}
	return additions, deletions
}

func classifyACPError(code, msg string) string {
	combined := strings.ToLower(strings.TrimSpace(code) + " " + strings.TrimSpace(msg))
	switch {
	case strings.Contains(combined, "rate_limit") || strings.Contains(combined, "rate limit") ||
		strings.Contains(combined, "quota") || strings.Contains(combined, "429"):
		return "quota"
	case strings.Contains(combined, "terms_not_accepted") || strings.Contains(combined, "terms"):
		return ReasonTermsNotAccepted
	case strings.Contains(combined, "auth") || strings.Contains(combined, "unauthorized") ||
		strings.Contains(combined, "login") || strings.Contains(combined, "401"):
		return "provider_login_expired"
	case strings.Contains(combined, "cancel") || strings.Contains(combined, "stopped"):
		return "stopped"
	case strings.Contains(combined, "backend_down"):
		return "backend_down"
	default:
		return "backend_error"
	}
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
	case "running", "in_progress", "pending":
		return "running"
	case "succeeded", "completed", "ok", "done":
		return "succeeded"
	case "failed", "error", "denied", "cancelled":
		return "failed"
	default:
		return fallback
	}
}

func normalizeFileChange(s string) string {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "added", "created", "add", "create":
		return "added"
	case "deleted", "removed", "delete", "remove":
		return "deleted"
	case "renamed", "moved", "rename", "move":
		return "renamed"
	default:
		return "modified"
	}
}

func truncateUTF8(s string, maxBytes int) string {
	if maxBytes <= 0 || len(s) <= maxBytes {
		return s
	}
	b := []byte(s)
	n := maxBytes
	for n > 0 && !utf8.RuneStart(b[n]) {
		n--
	}
	return string(b[:n])
}

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if trimmed := strings.TrimSpace(v); trimmed != "" {
			return trimmed
		}
	}
	return ""
}
