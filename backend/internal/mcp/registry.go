package mcp

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"sort"
	"strings"

	"github.com/CodeByVoid/guildhall/backend/internal/policy"
	"github.com/CodeByVoid/guildhall/backend/internal/turns"
)

// EffectClass classifies a tool's execution category per Master Plan Part 11.3 & Part 20 C6.
type EffectClass string

const (
	EffectRead     EffectClass = "read"
	EffectInternal EffectClass = "internal"
	EffectQueue    EffectClass = "queue"
	EffectOutbox   EffectClass = "outbox"
)

// ToolCallContext carries the verified server-side execution context for a single MCP tool call.
// All identity fields are derived exclusively from the verified per-turn bearer token, NEVER from
// tool arguments (Dev Plan §0.2 item 5).
type ToolCallContext struct {
	Binding    turns.TurnTokenBinding
	Caller     CallerKind
	ActorIDs   []string
	ThreadMeta ThreadMeta
	HasThread  bool
	RawToken   string // used ONLY for defense-in-depth scrubbing; never logged or returned
}

// ToolHandler executes one validated tool call and returns a JSON-serializable result value.
type ToolHandler func(ctx context.Context, call ToolCallContext, args map[string]any) (any, error)

// ToolDef describes one registered Guild Hall MCP tool (Master Plan C6 Internal structure).
type ToolDef struct {
	Name               string
	Description        string
	InputSchema        map[string]any
	AllowedCallers     []CallerKind
	Effect             EffectClass
	RequiredPermission string           // C7 canonical permission key (empty for reporter-only internal tools)
	AllowReadOnly      bool             // true when EffectReadOnly (e.g. executive) suffices
	IsFeishuWrite      bool             // enforces mcp.feishu_writes_per_min_per_token (20/min)
	DataClass          policy.DataClass // default DataClassInternal for external/Feishu tools
	Handler            ToolHandler
}

// AllowsCaller reports whether caller is permitted to list and invoke this tool.
func (t *ToolDef) AllowsCaller(caller CallerKind) bool {
	return slices.Contains(t.AllowedCallers, caller)
}

// MCPToolDescriptor is the wire representation returned by MCP `tools/list`.
type MCPToolDescriptor struct {
	Name        string         `json:"name"`
	Description string         `json:"description"`
	InputSchema map[string]any `json:"inputSchema"`
}

// Descriptor returns the MCP `tools/list` metadata for this tool.
func (t *ToolDef) Descriptor() MCPToolDescriptor {
	schema := t.InputSchema
	if schema == nil {
		schema = map[string]any{"type": "object", "properties": map[string]any{}}
	}
	return MCPToolDescriptor{
		Name:        t.Name,
		Description: t.Description,
		InputSchema: schema,
	}
}

// forbiddenIdentityArgKeys are rejected if supplied at the top level of tool arguments so an agent
// can never attempt to inject or spoof sender identity (AGENTS.md §3, Dev Plan §0.2 item 5).
var forbiddenIdentityArgKeys = map[string]bool{
	"sender_id":    true,
	"initiator_id": true,
	"cosender_ids": true,
	"cosenders":    true,
	"actor_id":     true,
	"actor_ids":    true,
	"on_behalf_of": true,
}

func validateNoIdentitySpoofing(args map[string]any) error {
	for k := range args {
		norm := strings.ToLower(strings.TrimSpace(k))
		if forbiddenIdentityArgKeys[norm] {
			return errInvalidArg(fmt.Sprintf("argument %q is forbidden: caller identity is resolved server-side from the turn token", k))
		}
	}
	return nil
}

// validateArgsAgainstSchema validates required fields and top-level types against ToolDef.InputSchema.
func validateArgsAgainstSchema(def *ToolDef, args map[string]any) error {
	if err := validateNoIdentitySpoofing(args); err != nil {
		return err
	}
	if def.InputSchema == nil {
		return nil
	}
	if reqRaw, ok := def.InputSchema["required"]; ok {
		if reqList, ok := reqRaw.([]string); ok {
			for _, field := range reqList {
				val, present := args[field]
				if !present || val == nil {
					return errInvalidArg(fmt.Sprintf("missing required argument %q", field))
				}
				if s, isStr := val.(string); isStr && strings.TrimSpace(s) == "" {
					return errInvalidArg(fmt.Sprintf("argument %q must not be empty", field))
				}
			}
		}
	}
	props, _ := def.InputSchema["properties"].(map[string]any)
	if addl, hasAddl := def.InputSchema["additionalProperties"].(bool); hasAddl && !addl && props != nil {
		for k := range args {
			if _, ok := props[k]; !ok {
				return errInvalidArg(fmt.Sprintf("unknown argument %q for tool %s", k, def.Name))
			}
		}
	}
	for k, val := range args {
		if val == nil || props == nil {
			continue
		}
		propSchema, ok := props[k].(map[string]any)
		if !ok {
			continue
		}
		if typ, ok := propSchema["type"].(string); ok {
			if err := checkJSONType(k, val, typ); err != nil {
				return err
			}
		}
		if enumRaw, ok := propSchema["enum"].([]string); ok && len(enumRaw) > 0 {
			s, ok := val.(string)
			if !ok || !slices.Contains(enumRaw, s) {
				return errInvalidArg(fmt.Sprintf("argument %q must be one of [%s]", k, strings.Join(enumRaw, ", ")))
			}
		}
	}
	return nil
}

func checkJSONType(field string, val any, want string) error {
	switch want {
	case "string":
		if _, ok := val.(string); !ok {
			return errInvalidArg(fmt.Sprintf("argument %q must be a string", field))
		}
	case "integer":
		switch n := val.(type) {
		case float64:
			if n != float64(int64(n)) {
				return errInvalidArg(fmt.Sprintf("argument %q must be an integer", field))
			}
		case int, int64, json.Number:
		default:
			return errInvalidArg(fmt.Sprintf("argument %q must be an integer", field))
		}
	case "number":
		switch val.(type) {
		case float64, int, int64, json.Number:
		default:
			return errInvalidArg(fmt.Sprintf("argument %q must be a number", field))
		}
	case "boolean":
		if _, ok := val.(bool); !ok {
			return errInvalidArg(fmt.Sprintf("argument %q must be a boolean", field))
		}
	case "object":
		if _, ok := val.(map[string]any); !ok {
			return errInvalidArg(fmt.Sprintf("argument %q must be an object", field))
		}
	case "array":
		if _, ok := val.([]any); !ok {
			return errInvalidArg(fmt.Sprintf("argument %q must be an array", field))
		}
	}
	return nil
}

// toolRegistry stores all registered MCP tools in deterministic name order.
type toolRegistry struct {
	byName map[string]*ToolDef
	names  []string
}

func newToolRegistry() *toolRegistry {
	return &toolRegistry{byName: make(map[string]*ToolDef)}
}

func (r *toolRegistry) register(def *ToolDef) {
	if def == nil || def.Name == "" {
		return
	}
	if _, exists := r.byName[def.Name]; !exists {
		r.names = append(r.names, def.Name)
		sort.Strings(r.names)
	}
	r.byName[def.Name] = def
}

func (r *toolRegistry) lookup(name string) (*ToolDef, bool) {
	d, ok := r.byName[name]
	return d, ok
}

func (r *toolRegistry) listForCaller(caller CallerKind) []MCPToolDescriptor {
	out := make([]MCPToolDescriptor, 0, len(r.names))
	for _, name := range r.names {
		d := r.byName[name]
		if d.AllowsCaller(caller) {
			out = append(out, d.Descriptor())
		}
	}
	return out
}

func (r *toolRegistry) allNames() []string {
	return slices.Clone(r.names)
}

// Helper constructors for concise JSON input schemas.
func objSchema(props map[string]any, required ...string) map[string]any {
	s := map[string]any{
		"type":                 "object",
		"properties":           props,
		"additionalProperties": false,
	}
	if len(required) > 0 {
		s["required"] = required
	}
	return s
}

func strProp(desc string) map[string]any {
	return map[string]any{"type": "string", "description": desc}
}

func strEnumProp(desc string, vals ...string) map[string]any {
	return map[string]any{"type": "string", "description": desc, "enum": vals}
}

func intProp(desc string) map[string]any {
	return map[string]any{"type": "integer", "description": desc}
}

func boolProp(desc string) map[string]any {
	return map[string]any{"type": "boolean", "description": desc}
}

func objProp(desc string) map[string]any {
	return map[string]any{"type": "object", "description": desc}
}

func strArrProp(desc string) map[string]any {
	return map[string]any{
		"type":        "array",
		"description": desc,
		"items":       map[string]any{"type": "string"},
	}
}

// Common argument extraction helpers for typed handlers.
func argString(args map[string]any, keys ...string) string {
	for _, k := range keys {
		if v, ok := args[k]; ok && v != nil {
			if s, ok := v.(string); ok {
				if trimmed := strings.TrimSpace(s); trimmed != "" {
					return trimmed
				}
			}
		}
	}
	return ""
}

func argRawString(args map[string]any, keys ...string) string {
	for _, k := range keys {
		if v, ok := args[k]; ok && v != nil {
			if s, ok := v.(string); ok {
				return s
			}
		}
	}
	return ""
}

func argInt(args map[string]any, key string, def int) int {
	v, ok := args[key]
	if !ok || v == nil {
		return def
	}
	switch n := v.(type) {
	case float64:
		return int(n)
	case int:
		return n
	case int64:
		return int(n)
	default:
		return def
	}
}

func argInt64(args map[string]any, key string, def int64) int64 {
	v, ok := args[key]
	if !ok || v == nil {
		return def
	}
	switch n := v.(type) {
	case float64:
		return int64(n)
	case int:
		return int64(n)
	case int64:
		return n
	default:
		return def
	}
}

func argBoolPtr(args map[string]any, key string) *bool {
	v, ok := args[key]
	if !ok || v == nil {
		return nil
	}
	if b, ok := v.(bool); ok {
		return &b
	}
	return nil
}

func argBool(args map[string]any, key string) bool {
	if p := argBoolPtr(args, key); p != nil {
		return *p
	}
	return false
}

func argMap(args map[string]any, key string) map[string]any {
	if v, ok := args[key]; ok && v != nil {
		if m, ok := v.(map[string]any); ok {
			return m
		}
	}
	return nil
}

func argStringSlice(args map[string]any, key string) []string {
	v, ok := args[key]
	if !ok || v == nil {
		return nil
	}
	raw, ok := v.([]any)
	if !ok {
		return nil
	}
	out := make([]string, 0, len(raw))
	for _, elem := range raw {
		if s, ok := elem.(string); ok {
			if trimmed := strings.TrimSpace(s); trimmed != "" {
				out = append(out, trimmed)
			}
		}
	}
	return out
}

// Standard caller-profile subsets from Master Plan Part 20 C6.
var (
	callersCDSXA = []CallerKind{CallerCoordinator, CallerCoder, CallerCoordinatorStaging, CallerExecutor, CallerAutomation}
	callersCSXA  = []CallerKind{CallerCoordinator, CallerCoordinatorStaging, CallerExecutor, CallerAutomation}
	callersCS    = []CallerKind{CallerCoordinator, CallerCoordinatorStaging}
	callersCDSX  = []CallerKind{CallerCoordinator, CallerCoder, CallerCoordinatorStaging, CallerExecutor}
	callersCSX   = []CallerKind{CallerCoordinator, CallerCoordinatorStaging, CallerExecutor}
	callersR     = []CallerKind{CallerReporter}
	callersDXA   = []CallerKind{CallerCoder, CallerExecutor, CallerAutomation}
	callersDX    = []CallerKind{CallerCoder, CallerExecutor}
	callersRCS   = []CallerKind{CallerReporter, CallerCoordinator, CallerCoordinatorStaging}
	callersDXC   = []CallerKind{CallerCoder, CallerExecutor, CallerCoordinator}
	callersAll   = []CallerKind{CallerCoordinator, CallerCoder, CallerReporter, CallerCoordinatorStaging, CallerExecutor, CallerAutomation}
)
