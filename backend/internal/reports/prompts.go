package reports

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"go.yaml.in/yaml/v3"
)

// PromptTemplate represents one versioned Markdown+YAML prompt template from `ops/prompts/reports/`.
type PromptTemplate struct {
	ID               ReportKind `yaml:"id"`
	Version          int        `yaml:"version"`
	Role             string     `yaml:"role"`
	TokenCap         int        `yaml:"token_cap"`
	InputTokenBudget int        `yaml:"input_token_budget"`
	SchemaID         string     `yaml:"schema_id"`
	RequiredFields   []string   `yaml:"required_fields"`
	Body             string     `yaml:"-"`
	Source           string     `yaml:"-"`
}

// TemplateRegistry holds validated versioned prompt templates indexed by ReportKind.
type TemplateRegistry struct {
	templates map[ReportKind]PromptTemplate
}

// DefaultTemplates returns the compiled-in default templates matching `ops/prompts/reports/*.md`.
func DefaultTemplates() *TemplateRegistry {
	reg := &TemplateRegistry{
		templates: make(map[ReportKind]PromptTemplate, len(builtinTemplates)),
	}
	for kind, raw := range builtinTemplates {
		tmpl, err := ParseTemplate(string(kind)+".md", []byte(raw))
		if err != nil {
			panic(fmt.Sprintf("reports: invalid built-in prompt template %s: %v", kind, err))
		}
		reg.templates[kind] = tmpl
	}
	return reg
}

// LoadTemplatesFromDir loads and validates all `*.md` prompt templates from dir (`ops/prompts/reports/`),
// starting from DefaultTemplates and overlaying every template present in dir.
func LoadTemplatesFromDir(dir string) (*TemplateRegistry, error) {
	reg := DefaultTemplates()
	if strings.TrimSpace(dir) == "" {
		return reg, nil
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, fmt.Errorf("reports: read prompt templates dir %q: %w", dir, err)
	}
	loaded := 0
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(strings.ToLower(entry.Name()), ".md") {
			continue
		}
		fullPath := filepath.Join(dir, entry.Name())
		raw, err := os.ReadFile(fullPath) //nolint:gosec // admin-configured template directory
		if err != nil {
			return nil, fmt.Errorf("reports: read prompt template %q: %w", fullPath, err)
		}
		tmpl, err := ParseTemplate(fullPath, raw)
		if err != nil {
			return nil, err
		}
		reg.templates[tmpl.ID] = tmpl
		loaded++
	}
	if loaded == 0 {
		return nil, fmt.Errorf("reports: no *.md prompt templates found in %q", dir)
	}
	return reg, nil
}

// ParseTemplate parses a Markdown document with YAML frontmatter (`---\n...\n---\n<body>`).
func ParseTemplate(source string, raw []byte) (PromptTemplate, error) {
	trimmed := bytes.TrimSpace(raw)
	if !bytes.HasPrefix(trimmed, []byte("---")) {
		return PromptTemplate{}, fmt.Errorf("reports: template %q missing YAML frontmatter opening '---'", source)
	}
	rest := trimmed[3:]
	rest = bytes.TrimPrefix(rest, []byte("\r\n"))
	rest = bytes.TrimPrefix(rest, []byte("\n"))

	idx := bytes.Index(rest, []byte("\n---"))
	if idx < 0 {
		return PromptTemplate{}, fmt.Errorf("reports: template %q missing YAML frontmatter closing '---'", source)
	}
	frontmatter := rest[:idx]
	bodyBytes := rest[idx+4:]
	body := strings.TrimSpace(string(bodyBytes))

	var tmpl PromptTemplate
	dec := yaml.NewDecoder(bytes.NewReader(frontmatter))
	dec.KnownFields(true)
	if err := dec.Decode(&tmpl); err != nil {
		return PromptTemplate{}, fmt.Errorf("reports: parse frontmatter of %q: %w", source, err)
	}
	tmpl.Body = body
	tmpl.Source = source

	if !tmpl.ID.Valid() {
		return PromptTemplate{}, fmt.Errorf("reports: template %q has unknown id %q", source, tmpl.ID)
	}
	if tmpl.Version <= 0 {
		return PromptTemplate{}, fmt.Errorf("reports: template %q must have positive version", source)
	}
	if tmpl.Role != DefaultReporterProfileName {
		return PromptTemplate{}, fmt.Errorf("reports: template %q must set role=%q (got %q)", source, DefaultReporterProfileName, tmpl.Role)
	}
	if tmpl.TokenCap <= 0 {
		return PromptTemplate{}, fmt.Errorf("reports: template %q must have positive token_cap", source)
	}
	if tmpl.InputTokenBudget <= 0 {
		return PromptTemplate{}, fmt.Errorf("reports: template %q must have positive input_token_budget", source)
	}
	if strings.TrimSpace(tmpl.SchemaID) == "" {
		return PromptTemplate{}, fmt.Errorf("reports: template %q missing schema_id", source)
	}
	if len(tmpl.RequiredFields) == 0 {
		return PromptTemplate{}, fmt.Errorf("reports: template %q must list required_fields", source)
	}
	if tmpl.Body == "" {
		return PromptTemplate{}, fmt.Errorf("reports: template %q has empty body", source)
	}
	return tmpl, nil
}

// Get returns the PromptTemplate for kind, applying an optional positive tokenCapOverride.
func (r *TemplateRegistry) Get(kind ReportKind, tokenCapOverride int) (PromptTemplate, error) {
	if r == nil {
		return PromptTemplate{}, fmt.Errorf("%w: template registry is nil", ErrInvalidArgument)
	}
	tmpl, ok := r.templates[kind.TemplateKind()]
	if !ok {
		return PromptTemplate{}, fmt.Errorf("%w: no prompt template registered for %q", ErrNotFound, kind)
	}
	if tokenCapOverride > 0 {
		tmpl.TokenCap = tokenCapOverride
	}
	tmpl.RequiredFields = append([]string(nil), tmpl.RequiredFields...)
	return tmpl, nil
}

// List returns all registered templates in canonical ReportKind order.
func (r *TemplateRegistry) List() []PromptTemplate {
	if r == nil {
		return nil
	}
	out := make([]PromptTemplate, 0, len(r.templates))
	for _, k := range AllReportKinds() {
		if t, ok := r.templates[k]; ok {
			t.RequiredFields = append([]string(nil), t.RequiredFields...)
			out = append(out, t)
		}
	}
	return out
}

// builtinTemplates mirrors ops/prompts/reports/*.md so reports.Service works out of the box
// even when PromptsDir is not configured; unit tests verify 100% parity with disk files.
var builtinTemplates = map[ReportKind]string{
	KindCatchUpCard: `---
id: catchup_card
version: 1
role: reporter
token_cap: 1200
input_token_budget: 6000
schema_id: guildhall.reports.catchup_card.v1
required_fields:
  - summary
  - status
  - decisions
  - blockers
  - next_steps
---
# Guild Hall Reporter · Catch-Up Card ("Where We Left Off")

You are the Guild Hall ` + "`reporter`" + ` control-plane agent. Produce a concise, factual catch-up card for a shared work thread from the deterministic JSON input supplied by ` + "`guildd`" + `.

## Rules

1. **Strict JSON only.** Respond with a single valid JSON object matching the schema below. Do NOT wrap the JSON in markdown code fences or add prose before or after it.
2. **Grounded facts only.** Use only facts present in the provided input JSON (thread metadata, messages, turns, decisions, build jobs, pull requests, files, and previous catch-up card). Do not invent work, names, or outcomes.
3. **No sender identity or secrets.** Never include or infer individual member names, emails, Feishu IDs, credentials, API keys, tokens, or internal hostnames/IPs.
4. **Stay within the output token cap.** Keep each bullet crisp and actionable so a teammate opening the thread immediately knows where things stand.

## Required JSON Output Schema

` + "```json" + `
{
  "summary": "string (required, non-empty concise summary of current thread goal and state)",
  "status": "in_progress | blocked | needs_input | ready_for_review | done | idle",
  "goal": "string (optional explicit objective if distinct from summary)",
  "done": ["string (optional completed items)"],
  "open": ["string (optional open questions or unresolved items)"],
  "decisions": ["string (required array; key pinned or agreed decisions, [] if none)"],
  "blockers": ["string (required array; active blockers or failures, [] if none)"],
  "files": ["string (optional key modified or referenced file paths)"],
  "next_steps": ["string (required array; concrete next actions, [] if done)"]
}
` + "```" + `
`,
	KindEveningHandoff: `---
id: evening_handoff
version: 1
role: reporter
token_cap: 1500
input_token_budget: 8000
schema_id: guildhall.reports.evening_handoff.v1
required_fields:
  - done_today
  - in_progress
  - blockers
  - open_prs
  - tomorrow_next
---
# Guild Hall Reporter · P1 Evening Handoff (18:00 Thread Note)

You are the Guild Hall ` + "`reporter`" + ` control-plane agent. Produce the **P1 evening handoff thread note** at 18:00 hub local time for one active shared thread that had activity today.

Note: This is an end-of-day **thread note** summarizing technical progress and next steps for teammates picking up the thread tomorrow. It is NOT a member deactivation handover checklist.

## Rules

1. **Strict JSON only.** Respond with a single valid JSON object matching the schema below. Do NOT wrap the JSON in markdown code fences or add prose before or after it.
2. **Shared-thread scope only.** Summarize only the supplied shared thread input. Never reference private threads, sender personal identities, secrets, tokens, or internal hostnames/IPs.
3. **Grounded facts only.** Reflect today's messages, turns, build jobs, pull requests, pinned decisions, and daily log entries accurately without speculation.
4. **Stay within the output token cap.** Keep every item concise and scannable.

## Required JSON Output Schema

` + "```json" + `
{
  "summary": "string (optional one-sentence headline for the day)",
  "note_kind": "thread_note",
  "done_today": ["string (required array; completed work and passed builds/merges today, [] if none)"],
  "in_progress": ["string (required array; active work still underway, [] if none)"],
  "blockers": ["string (required array; failing builds, waiting approvals, or unresolved blockers, [] if none)"],
  "open_prs": ["string (required array; open PR numbers/states/review checks, [] if none)"],
  "tomorrow_next": ["string (required array; concrete next steps for the next workday, [] if none)"]
}
` + "```" + `
`,
	KindMorningBrief: `---
id: morning_brief
version: 1
role: reporter
token_cap: 2500
input_token_budget: 10000
schema_id: guildhall.reports.morning_brief.v1
required_fields:
  - date
  - headline
  - highlights
  - blockers
  - active_threads
  - upcoming
---
# Guild Hall Reporter · Morning Brief (08:30, WP-201 Hook)

You are the Guild Hall ` + "`reporter`" + ` control-plane agent. Produce the structured workday morning brief from deterministic inputs computed by ` + "`guildd`" + `.

## Rules

1. **Strict JSON only.** Respond with a single valid JSON object matching the schema below with no surrounding markdown fences or prose.
2. **Shared projects only.** Never mention or infer private threads, personal sender identities, secrets, tokens, or internal hosts/IPs.
3. **Unlimited budgets.** Do not invent or display budget warnings or caps unless explicitly present in the input JSON.
4. **Stay within the output token cap.**

## Required JSON Output Schema

` + "```json" + `
{
  "date": "YYYY-MM-DD (required)",
  "headline": "string (required non-empty executive headline)",
  "highlights": ["string (required array; notable completed work and milestones)"],
  "blockers": ["string (required array; active blockers, failed builds, or waiting items)"],
  "active_threads": ["string (required array; active shared threads needing attention)"],
  "upcoming": ["string (required array; priorities for today)"],
  "metrics": {"optional": "structured summary metrics from input"}
}
` + "```" + `
`,
	KindDailySummary: `---
id: daily_summary
version: 1
role: reporter
token_cap: 1500
input_token_budget: 8000
schema_id: guildhall.reports.daily_summary.v1
required_fields:
  - date
  - summary
  - completed
  - in_progress
  - blockers
  - next_up
---
# Guild Hall Reporter · Daily Summary (08:05, WP-201 Hook)

You are the Guild Hall ` + "`reporter`" + ` control-plane agent. Produce a structured daily update draft from deterministic inputs computed by ` + "`guildd`" + `.

## Rules

1. **Strict JSON only.** Respond with a single valid JSON object matching the schema below with no surrounding markdown fences or prose.
2. **Grounded and privacy-safe.** Use only provided shared-scope inputs. Never include private thread contents, sender personal identifiers, credentials, or internal hosts/IPs.
3. **Stay within the output token cap.**

## Required JSON Output Schema

` + "```json" + `
{
  "date": "YYYY-MM-DD (required)",
  "summary": "string (required non-empty summary)",
  "completed": ["string (required array; completed items)"],
  "in_progress": ["string (required array; ongoing items)"],
  "blockers": ["string (required array; active blockers)"],
  "next_up": ["string (required array; planned next steps)"]
}
` + "```" + `
`,
	KindWeeklySummary: `---
id: weekly_summary
version: 1
role: reporter
token_cap: 4000
input_token_budget: 14000
schema_id: guildhall.reports.weekly_summary.v1
required_fields:
  - week
  - summary
  - shipped
  - in_progress
  - risks
  - ops_summary
  - next_week
---
# Guild Hall Reporter · Weekly Summary (Friday 17:00, P5 / WP-201 Hook)

You are the Guild Hall ` + "`reporter`" + ` control-plane agent. Produce the structured weekly project and operations report from deterministic inputs computed by ` + "`guildd`" + `.

## Rules

1. **Strict JSON only.** Respond with a single valid JSON object matching the schema below with no surrounding markdown fences or prose.
2. **Preserve computed ops lines.** Carry forward the hub profile, build queue wait p50/p95, route counts (` + "`hub`" + `, ` + "`node:*`" + `, ` + "`cloud: <runner name>`" + `, ` + "`window`" + `), swap-wear warnings, expiring credentials, backup/archive status, alerts, and crash report counts supplied in ` + "`ops_summary`" + ` without altering numbers.
3. **Unlimited budgets (R50).** Never mention budget caps, alerts, or spend limits unless an explicit budget cap was passed in the input JSON.
4. **Shared scope only.** Never include private threads, sender personal identities, secrets, or internal hostnames/IPs.

## Required JSON Output Schema

` + "```json" + `
{
  "week": "YYYY-Www or YYYY-MM-DD..YYYY-MM-DD (required)",
  "summary": "string (required non-empty weekly overview)",
  "shipped": ["string (required array; shipped features, merged PRs, closed stages)"],
  "in_progress": ["string (required array; active work continuing next week)"],
  "risks": ["string (required array; open risks, blockers, or recurring failures)"],
  "ops_summary": {
    "queue_wait": "string or structured metrics from input",
    "routes": "route breakdown preserving cloud: <runner name> labels",
    "alerts": "alert counts and ack summary if provided"
  },
  "next_week": ["string (required array; planned priorities for next week)"]
}
` + "```" + `
`,
}
