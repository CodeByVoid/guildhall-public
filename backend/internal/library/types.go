package library

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	v1 "github.com/CodeByVoid/guildhall/backend/gen/guildhall/v1"
)

// Template kinds supported by the Library.
const (
	TemplateKindPrompt   = "prompt"
	TemplateKindWorkflow = "workflow"
)

// Template scoping kinds.
const (
	ScopeKindProject = "project"
	ScopeKindOrg     = "org"
)

const orgScopePrefix = "org:"

// AgentProfile describes one available agent profile (library.proto AgentProfile).
type AgentProfile struct {
	ID          string
	Name        string
	Backend     string // hermes | claude_code | codex | acp:<name>
	Role        string // coordinator | coder | reporter
	Description string
	Available   bool
}

// ToProto converts AgentProfile to *guildhallv1.AgentProfile.
func (a AgentProfile) ToProto() *v1.AgentProfile {
	return &v1.AgentProfile{
		Id:          a.ID,
		Name:        a.Name,
		Backend:     a.Backend,
		Role:        a.Role,
		Description: a.Description,
		Available:   a.Available,
	}
}

// Skill describes one reusable skill in the library (library.proto Skill).
type Skill struct {
	ID          string
	Name        string
	Description string
	Source      string
}

// ToProto converts Skill to *guildhallv1.Skill.
func (s Skill) ToProto() *v1.Skill {
	return &v1.Skill{
		Id:          s.ID,
		Name:        s.Name,
		Description: s.Description,
		Source:      s.Source,
	}
}

// PromptItem represents a starred shared prompt or prompt library template (library.proto PromptItem).
type PromptItem struct {
	ID           string
	ProjectID    string
	MessageID    string
	Text         string
	StarredBy    []string
	ReuseCount   int32
	SuccessCount int32
}

// ToProto converts PromptItem to *guildhallv1.PromptItem.
func (p PromptItem) ToProto() *v1.PromptItem {
	return &v1.PromptItem{
		Id:           p.ID,
		ProjectId:    p.ProjectID,
		MessageId:    p.MessageID,
		Text:         p.Text,
		StarredBy:    append([]string(nil), p.StarredBy...),
		ReuseCount:   p.ReuseCount,
		SuccessCount: p.SuccessCount,
	}
}

// PromptStats is the result of LibraryService.GetPromptStats (P12).
type PromptStats struct {
	Prompt          PromptItem
	SuccessRate     float64
	RecentThreadIDs []string // strictly shared threads visible to caller (D2)
}

// TemplateVersion records one immutable historical snapshot of a versioned library template.
type TemplateVersion struct {
	Version     int64    `json:"version"`
	Name        string   `json:"name"`
	Description string   `json:"description,omitempty"`
	Body        string   `json:"body"`
	Tags        []string `json:"tags,omitempty"`
	UpdatedBy   string   `json:"updated_by"`
	UpdatedAt   int64    `json:"updated_at"`
}

// Template is a reusable, versioned prompt or workflow template scoped to a project or org.
type Template struct {
	ID                  string            `json:"id"`
	Kind                string            `json:"kind"`       // prompt | workflow
	ScopeKind           string            `json:"scope_kind"` // project | org
	ScopeID             string            `json:"scope_id"`   // project_id or org_id
	Name                string            `json:"name"`
	Description         string            `json:"description,omitempty"`
	Body                string            `json:"body"`
	Variables           []string          `json:"variables,omitempty"`
	Tags                []string          `json:"tags,omitempty"`
	Version             int64             `json:"version"`
	History             []TemplateVersion `json:"history,omitempty"`
	StarredBy           []string          `json:"starred_by,omitempty"`
	ReuseCount          int32             `json:"reuse_count"`
	SuccessCount        int32             `json:"success_count"`
	RecentThreadIDs     []string          `json:"recent_thread_ids,omitempty"`
	RecentAutomationIDs []string          `json:"recent_automation_ids,omitempty"`
	CreatedBy           string            `json:"created_by"`
	UpdatedBy           string            `json:"updated_by"`
	CreatedAt           int64             `json:"created_at"`
	UpdatedAt           int64             `json:"updated_at"`
}

// templateEnvelope is stored inside `prompt_item.starred_by` (TEXT column in 0001_init.sql) for
// standalone reusable library templates (with `message_id = ”`), avoiding any schema migration
// while keeping full compatibility with relay's starred message rows (`message_id <> ”`).
type templateEnvelope struct {
	EnvelopeVersion     int               `json:"_tpl_v"`
	Kind                string            `json:"kind"`
	ScopeKind           string            `json:"scope_kind"`
	ScopeID             string            `json:"scope_id"`
	Name                string            `json:"name"`
	Description         string            `json:"description,omitempty"`
	Body                string            `json:"body"`
	Variables           []string          `json:"variables,omitempty"`
	Tags                []string          `json:"tags,omitempty"`
	Version             int64             `json:"version"`
	History             []TemplateVersion `json:"history,omitempty"`
	StarredBy           []string          `json:"starred_by,omitempty"`
	RecentThreadIDs     []string          `json:"recent_thread_ids,omitempty"`
	RecentAutomationIDs []string          `json:"recent_automation_ids,omitempty"`
	CreatedBy           string            `json:"created_by"`
	UpdatedBy           string            `json:"updated_by"`
	CreatedAt           int64             `json:"created_at"`
	UpdatedAt           int64             `json:"updated_at"`
	Deleted             bool              `json:"deleted,omitempty"`
}

func encodeTemplateEnvelope(env templateEnvelope) (string, error) {
	env.EnvelopeVersion = 1
	b, err := json.Marshal(env)
	if err != nil {
		return "", fmt.Errorf("library: encode template envelope: %w", err)
	}
	return string(b), nil
}

func decodeTemplateEnvelope(raw string) (templateEnvelope, bool) {
	trimmed := strings.TrimSpace(raw)
	if !strings.HasPrefix(trimmed, "{") {
		return templateEnvelope{}, false
	}
	var env templateEnvelope
	if err := json.Unmarshal([]byte(trimmed), &env); err != nil || env.EnvelopeVersion <= 0 {
		return templateEnvelope{}, false
	}
	return env, true
}

func templateFromRow(id string, reuseCount, successCount int32, env templateEnvelope) Template {
	return Template{
		ID:                  id,
		Kind:                env.Kind,
		ScopeKind:           env.ScopeKind,
		ScopeID:             env.ScopeID,
		Name:                env.Name,
		Description:         env.Description,
		Body:                env.Body,
		Variables:           append([]string(nil), env.Variables...),
		Tags:                append([]string(nil), env.Tags...),
		Version:             env.Version,
		History:             append([]TemplateVersion(nil), env.History...),
		StarredBy:           append([]string(nil), env.StarredBy...),
		ReuseCount:          reuseCount,
		SuccessCount:        successCount,
		RecentThreadIDs:     append([]string(nil), env.RecentThreadIDs...),
		RecentAutomationIDs: append([]string(nil), env.RecentAutomationIDs...),
		CreatedBy:           env.CreatedBy,
		UpdatedBy:           env.UpdatedBy,
		CreatedAt:           env.CreatedAt,
		UpdatedAt:           env.UpdatedAt,
	}
}

func normalizeTags(tags []string) []string {
	if len(tags) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(tags))
	out := make([]string, 0, len(tags))
	for _, t := range tags {
		norm := strings.ToLower(strings.TrimSpace(t))
		if norm == "" {
			continue
		}
		if _, ok := seen[norm]; ok {
			continue
		}
		seen[norm] = struct{}{}
		out = append(out, norm)
	}
	slices.Sort(out)
	return out
}

func encodeScopeColumn(scopeKind, scopeID string) string {
	if scopeKind == ScopeKindOrg {
		return orgScopePrefix + scopeID
	}
	return scopeID
}

// ---------- P12 Prompt Statistics Types ----------

// PromptStatsFilter scopes a P12 prompt statistics aggregation query.
type PromptStatsFilter struct {
	ActorID   string
	ProjectID string
	OrgID     string
	FromMs    *int64
	ToMs      *int64
	TopLimit  int // defaults to 10
}

// TokenDistribution captures min/max/mean/p50/p95 token counts across shared turns.
type TokenDistribution struct {
	SampleCount int64   `json:"sample_count"`
	TotalIn     int64   `json:"total_in"`
	TotalOut    int64   `json:"total_out"`
	TotalCost   int64   `json:"total_cost_micro"`
	MinIn       int64   `json:"min_in"`
	MaxIn       int64   `json:"max_in"`
	MeanIn      float64 `json:"mean_in"`
	P50In       int64   `json:"p50_in"`
	P95In       int64   `json:"p95_in"`
	MinOut      int64   `json:"min_out"`
	MaxOut      int64   `json:"max_out"`
	MeanOut     float64 `json:"mean_out"`
	P50Out      int64   `json:"p50_out"`
	P95Out      int64   `json:"p95_out"`
}

// ModelTokenStats summarizes shared-thread token usage per model.
type ModelTokenStats struct {
	Model     string `json:"model"`
	Turns     int64  `json:"turns"`
	TokensIn  int64  `json:"tokens_in"`
	TokensOut int64  `json:"tokens_out"`
	CostMicro int64  `json:"cost_micro"`
}

// TemplateUsageStat summarizes reuse and success metrics for one shared prompt or template.
type TemplateUsageStat struct {
	ID           string   `json:"id"`
	Name         string   `json:"name"`
	Kind         string   `json:"kind"` // prompt | workflow | starred_prompt
	Tags         []string `json:"tags,omitempty"`
	ReuseCount   int32    `json:"reuse_count"`
	SuccessCount int32    `json:"success_count"`
	SuccessRate  float64  `json:"success_rate"`
}

// PromptStatistics is the P12 prompt & template analytics aggregate.
// D2 invariant: NEVER includes private thread text, private thread IDs, or private prompt rows.
type PromptStatistics struct {
	ProjectID             string                     `json:"project_id,omitempty"`
	OrgID                 string                     `json:"org_id,omitempty"`
	TotalSharedPrompts    int64                      `json:"total_shared_prompts"`
	TotalSharedTurns      int64                      `json:"total_shared_turns"`
	CompletedTurns        int64                      `json:"completed_turns"`
	FailedTurns           int64                      `json:"failed_turns"`
	LedgerPromptCount     int64                      `json:"ledger_prompt_count"`
	LedgerTurnCount       int64                      `json:"ledger_turn_count"`
	StarredPromptCount    int64                      `json:"starred_prompt_count"`
	PositiveFeedbackCount int64                      `json:"positive_feedback_count"`
	NegativeFeedbackCount int64                      `json:"negative_feedback_count"`
	Tokens                TokenDistribution          `json:"tokens"`
	ByModel               map[string]ModelTokenStats `json:"by_model"`
	TotalTemplateReuses   int64                      `json:"total_template_reuses"`
	TotalTemplateSuccess  int64                      `json:"total_template_successes"`
	OverallSuccessRate    float64                    `json:"overall_success_rate"`
	TopTemplates          []TemplateUsageStat        `json:"top_templates"`
	LatencySampleCount    int64                      `json:"latency_sample_count"`
	MedianLatencyMs       float64                    `json:"median_latency_ms"`
	P95LatencyMs          float64                    `json:"p95_latency_ms"`
	MeanLatencyMs         float64                    `json:"mean_latency_ms"`
}
