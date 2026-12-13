package reports

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"sort"
	"strings"
	"time"

	"github.com/CodeByVoid/guildhall/backend/internal/feishu"
)

// EstimateTokens returns a deterministic conservative token estimate for output/input cap checks
// (ceil(len(trimmed) / 4), minimum 1 for non-empty text).
func EstimateTokens(s string) int {
	trimmed := strings.TrimSpace(s)
	if trimmed == "" {
		return 0
	}
	return (len(trimmed) + 3) / 4
}

// ValidatedDraft holds the strictly validated, secret-scrubbed result of a reporter run.
type ValidatedDraft struct {
	Kind           ReportKind
	SchemaID       string
	CatchUp        *CatchUpDraft
	EveningHandoff *EveningHandoffDraft
	MorningBrief   *MorningBriefDraft
	DailySummary   *DailySummaryDraft
	WeeklySummary  *WeeklySummaryDraft
	CanonicalJSON  json.RawMessage
	RenderedText   string
	EstimatedToks  int
}

// ValidateDraft parses raw JSON output strictly according to kind's output schema, enforces
// tokenCap (when > 0), and scrubs all string fields through filter (defaulting to a new
// feishu.OutputFilter if nil).
func ValidateDraft(kind ReportKind, raw string, tokenCap int, filter *feishu.OutputFilter, title, day string) (ValidatedDraft, error) {
	if !kind.ValidStoredKind() {
		return ValidatedDraft{}, fmt.Errorf("%w: unsupported report kind %q", ErrInvalidArgument, kind)
	}
	if filter == nil {
		filter = feishu.NewOutputFilter(nil)
	}

	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return ValidatedDraft{}, &SchemaValidationError{
			Kind:       kind,
			Violations: []string{"output is empty; expected a raw JSON object"},
		}
	}

	tokensEst := EstimateTokens(trimmed)
	var violations []string
	if tokenCap > 0 && tokensEst > tokenCap {
		violations = append(violations, fmt.Sprintf("output exceeds token_cap %d (estimated %d tokens)", tokenCap, tokensEst))
	}

	fields, parseErr := decodeStrictJSONObject(trimmed)
	if parseErr != nil {
		violations = append(violations, parseErr.Error())
		return ValidatedDraft{}, &SchemaValidationError{
			Kind:       kind,
			Violations: violations,
			TokenCap:   tokenCap,
			TokensEst:  tokensEst,
		}
	}

	switch kind {
	case KindCatchUpCard, KindCatchUpSummary:
		draft, vErrs := validateCatchUpObject(fields, filter)
		violations = append(violations, vErrs...)
		if len(violations) > 0 {
			return ValidatedDraft{}, &SchemaValidationError{Kind: kind, Violations: violations, TokenCap: tokenCap, TokensEst: tokensEst}
		}
		canon, err := json.Marshal(draft)
		if err != nil {
			return ValidatedDraft{}, fmt.Errorf("reports: marshal %s draft: %w", kind, err)
		}
		schemaID := "guildhall.reports.catchup_card.v1"
		if kind == KindCatchUpSummary {
			schemaID = "guildhall.reports.catchup_summary.v1"
		}
		return ValidatedDraft{
			Kind:          kind,
			SchemaID:      schemaID,
			CatchUp:       &draft,
			CanonicalJSON: canon,
			RenderedText:  RenderCatchUpMarkdown(draft),
			EstimatedToks: tokensEst,
		}, nil

	case KindEveningHandoff:
		draft, vErrs := validateEveningHandoffObject(fields, filter)
		violations = append(violations, vErrs...)
		if len(violations) > 0 {
			return ValidatedDraft{}, &SchemaValidationError{Kind: kind, Violations: violations, TokenCap: tokenCap, TokensEst: tokensEst}
		}
		canon, err := json.Marshal(draft)
		if err != nil {
			return ValidatedDraft{}, fmt.Errorf("reports: marshal evening_handoff draft: %w", err)
		}
		return ValidatedDraft{
			Kind:           kind,
			SchemaID:       "guildhall.reports.evening_handoff.v1",
			EveningHandoff: &draft,
			CanonicalJSON:  canon,
			RenderedText:   RenderEveningHandoffMarkdown(draft, title, day),
			EstimatedToks:  tokensEst,
		}, nil

	case KindMorningBrief:
		draft, vErrs := validateMorningBriefObject(fields, filter)
		violations = append(violations, vErrs...)
		if len(violations) > 0 {
			return ValidatedDraft{}, &SchemaValidationError{Kind: kind, Violations: violations, TokenCap: tokenCap, TokensEst: tokensEst}
		}
		canon, err := json.Marshal(draft)
		if err != nil {
			return ValidatedDraft{}, fmt.Errorf("reports: marshal morning_brief draft: %w", err)
		}
		return ValidatedDraft{
			Kind:          kind,
			SchemaID:      "guildhall.reports.morning_brief.v1",
			MorningBrief:  &draft,
			CanonicalJSON: canon,
			RenderedText:  RenderMorningBriefMarkdown(draft),
			EstimatedToks: tokensEst,
		}, nil

	case KindDailySummary, KindDailyUpdate:
		draft, vErrs := validateDailySummaryObject(fields, filter)
		violations = append(violations, vErrs...)
		if len(violations) > 0 {
			return ValidatedDraft{}, &SchemaValidationError{Kind: kind, Violations: violations, TokenCap: tokenCap, TokensEst: tokensEst}
		}
		canon, err := json.Marshal(draft)
		if err != nil {
			return ValidatedDraft{}, fmt.Errorf("reports: marshal %s draft: %w", kind, err)
		}
		return ValidatedDraft{
			Kind:          kind,
			SchemaID:      "guildhall.reports.daily_summary.v1",
			DailySummary:  &draft,
			CanonicalJSON: canon,
			RenderedText:  RenderDailySummaryMarkdown(draft),
			EstimatedToks: tokensEst,
		}, nil

	case KindWeeklySummary:
		draft, vErrs := validateWeeklySummaryObject(fields, filter)
		violations = append(violations, vErrs...)
		if len(violations) > 0 {
			return ValidatedDraft{}, &SchemaValidationError{Kind: kind, Violations: violations, TokenCap: tokenCap, TokensEst: tokensEst}
		}
		canon, err := json.Marshal(draft)
		if err != nil {
			return ValidatedDraft{}, fmt.Errorf("reports: marshal weekly_summary draft: %w", err)
		}
		return ValidatedDraft{
			Kind:          kind,
			SchemaID:      "guildhall.reports.weekly_summary.v1",
			WeeklySummary: &draft,
			CanonicalJSON: canon,
			RenderedText:  RenderWeeklySummaryMarkdown(draft),
			EstimatedToks: tokensEst,
		}, nil

	default:
		return ValidatedDraft{}, fmt.Errorf("%w: unsupported report kind %q", ErrInvalidArgument, kind)
	}
}

func decodeStrictJSONObject(s string) (map[string]json.RawMessage, error) {
	if !strings.HasPrefix(s, "{") || !strings.HasSuffix(s, "}") {
		return nil, fmt.Errorf("output must be a single raw JSON object (no markdown fences or surrounding prose)")
	}
	dec := json.NewDecoder(bytes.NewBufferString(s))
	var obj map[string]json.RawMessage
	if err := dec.Decode(&obj); err != nil {
		return nil, fmt.Errorf("invalid JSON syntax: %v", err)
	}
	if obj == nil {
		return nil, fmt.Errorf("root value must be a JSON object, got null")
	}
	var trailing any
	if err := dec.Decode(&trailing); err != io.EOF {
		return nil, fmt.Errorf("unexpected trailing content after JSON object")
	}
	return obj, nil
}

func checkAllowedKeys(obj map[string]json.RawMessage, allowed map[string]struct{}) []string {
	var unknown []string
	for k := range obj {
		if _, ok := allowed[k]; !ok {
			unknown = append(unknown, k)
		}
	}
	if len(unknown) == 0 {
		return nil
	}
	sort.Strings(unknown)
	return []string{fmt.Sprintf("unknown top-level field(s): %s", strings.Join(unknown, ", "))}
}

func decodeRequiredString(obj map[string]json.RawMessage, key string) (string, string) {
	raw, ok := obj[key]
	if !ok {
		return "", fmt.Sprintf("missing required field %q", key)
	}
	if bytes.Equal(bytes.TrimSpace(raw), []byte("null")) {
		return "", fmt.Sprintf("required field %q must not be null", key)
	}
	var val string
	if err := json.Unmarshal(raw, &val); err != nil {
		return "", fmt.Sprintf("field %q must be a string", key)
	}
	val = strings.TrimSpace(val)
	if val == "" {
		return "", fmt.Sprintf("field %q must be a non-empty string", key)
	}
	return val, ""
}

func decodeOptionalString(obj map[string]json.RawMessage, key string) (string, string) {
	raw, ok := obj[key]
	if !ok || bytes.Equal(bytes.TrimSpace(raw), []byte("null")) {
		return "", ""
	}
	var val string
	if err := json.Unmarshal(raw, &val); err != nil {
		return "", fmt.Sprintf("optional field %q must be a string", key)
	}
	return strings.TrimSpace(val), ""
}

func decodeStringArray(obj map[string]json.RawMessage, key string, required bool) ([]string, string) {
	raw, ok := obj[key]
	if !ok {
		if required {
			return nil, fmt.Sprintf("missing required field %q", key)
		}
		return nil, ""
	}
	if bytes.Equal(bytes.TrimSpace(raw), []byte("null")) {
		if required {
			return nil, fmt.Sprintf("required field %q must be a JSON array of strings, not null", key)
		}
		return nil, ""
	}
	var arr []json.RawMessage
	if err := json.Unmarshal(raw, &arr); err != nil {
		return nil, fmt.Sprintf("field %q must be a JSON array of strings", key)
	}
	out := make([]string, 0, len(arr))
	for i, elem := range arr {
		var s string
		if err := json.Unmarshal(elem, &s); err != nil {
			return nil, fmt.Sprintf("field %q[%d] must be a string", key, i)
		}
		s = strings.TrimSpace(s)
		if s == "" {
			return nil, fmt.Sprintf("field %q[%d] must not be empty", key, i)
		}
		out = append(out, s)
	}
	return out, ""
}

func decodeObjectMap(obj map[string]json.RawMessage, key string, required bool) (map[string]any, string) {
	raw, ok := obj[key]
	if !ok {
		if required {
			return nil, fmt.Sprintf("missing required field %q", key)
		}
		return nil, ""
	}
	if bytes.Equal(bytes.TrimSpace(raw), []byte("null")) {
		if required {
			return nil, fmt.Sprintf("required field %q must be a JSON object, not null", key)
		}
		return nil, ""
	}
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil || m == nil {
		return nil, fmt.Sprintf("field %q must be a JSON object", key)
	}
	return m, ""
}

func scrubStrings(filter *feishu.OutputFilter, items []string) []string {
	if items == nil {
		return []string{}
	}
	out := make([]string, len(items))
	for i, s := range items {
		out[i] = filter.FilterText(s)
	}
	return out
}

func scrubAny(filter *feishu.OutputFilter, v any) any {
	switch tv := v.(type) {
	case string:
		return filter.FilterText(tv)
	case []any:
		out := make([]any, len(tv))
		for i, item := range tv {
			out[i] = scrubAny(filter, item)
		}
		return out
	case map[string]any:
		out := make(map[string]any, len(tv))
		for k, val := range tv {
			out[k] = scrubAny(filter, val)
		}
		return out
	default:
		return v
	}
}

func validateCatchUpObject(fields map[string]json.RawMessage, filter *feishu.OutputFilter) (CatchUpDraft, []string) {
	allowed := map[string]struct{}{
		"summary": {}, "status": {}, "goal": {}, "done": {}, "open": {},
		"decisions": {}, "blockers": {}, "files": {}, "next_steps": {},
	}
	violations := checkAllowedKeys(fields, allowed)

	var d CatchUpDraft
	var msg string
	if d.Summary, msg = decodeRequiredString(fields, "summary"); msg != "" {
		violations = append(violations, msg)
	}
	if d.Status, msg = decodeRequiredString(fields, "status"); msg != "" {
		violations = append(violations, msg)
	} else {
		norm := strings.ToLower(strings.TrimSpace(d.Status))
		if _, ok := validCatchUpStatuses[norm]; !ok {
			violations = append(violations, fmt.Sprintf("field %q has invalid value %q (must be one of in_progress, blocked, needs_input, ready_for_review, done, idle)", "status", d.Status))
		} else {
			d.Status = norm
		}
	}
	if d.Goal, msg = decodeOptionalString(fields, "goal"); msg != "" {
		violations = append(violations, msg)
	}
	if d.Done, msg = decodeStringArray(fields, "done", false); msg != "" {
		violations = append(violations, msg)
	}
	if d.Open, msg = decodeStringArray(fields, "open", false); msg != "" {
		violations = append(violations, msg)
	}
	if d.Decisions, msg = decodeStringArray(fields, "decisions", true); msg != "" {
		violations = append(violations, msg)
	}
	if d.Blockers, msg = decodeStringArray(fields, "blockers", true); msg != "" {
		violations = append(violations, msg)
	}
	if d.Files, msg = decodeStringArray(fields, "files", false); msg != "" {
		violations = append(violations, msg)
	}
	if d.NextSteps, msg = decodeStringArray(fields, "next_steps", true); msg != "" {
		violations = append(violations, msg)
	}
	if len(violations) > 0 {
		return CatchUpDraft{}, violations
	}

	d.Summary = filter.FilterText(d.Summary)
	if d.Goal != "" {
		d.Goal = filter.FilterText(d.Goal)
	}
	if len(d.Done) > 0 {
		d.Done = scrubStrings(filter, d.Done)
	}
	if len(d.Open) > 0 {
		d.Open = scrubStrings(filter, d.Open)
	}
	d.Decisions = scrubStrings(filter, d.Decisions)
	d.Blockers = scrubStrings(filter, d.Blockers)
	if len(d.Files) > 0 {
		d.Files = scrubStrings(filter, d.Files)
	}
	d.NextSteps = scrubStrings(filter, d.NextSteps)
	return d, nil
}

func validateEveningHandoffObject(fields map[string]json.RawMessage, filter *feishu.OutputFilter) (EveningHandoffDraft, []string) {
	allowed := map[string]struct{}{
		"summary": {}, "note_kind": {}, "done_today": {}, "in_progress": {},
		"blockers": {}, "open_prs": {}, "tomorrow_next": {},
	}
	violations := checkAllowedKeys(fields, allowed)

	var d EveningHandoffDraft
	var msg string
	if d.Summary, msg = decodeOptionalString(fields, "summary"); msg != "" {
		violations = append(violations, msg)
	}
	if d.NoteKind, msg = decodeOptionalString(fields, "note_kind"); msg != "" {
		violations = append(violations, msg)
	} else if d.NoteKind == "" {
		d.NoteKind = NoteKindThreadNote
	} else if d.NoteKind != NoteKindThreadNote {
		violations = append(violations, fmt.Sprintf("field %q must be %q (P1 evening handoff is a thread note, not a member handover checklist)", "note_kind", NoteKindThreadNote))
	}
	if d.DoneToday, msg = decodeStringArray(fields, "done_today", true); msg != "" {
		violations = append(violations, msg)
	}
	if d.InProgress, msg = decodeStringArray(fields, "in_progress", true); msg != "" {
		violations = append(violations, msg)
	}
	if d.Blockers, msg = decodeStringArray(fields, "blockers", true); msg != "" {
		violations = append(violations, msg)
	}
	if d.OpenPRs, msg = decodeStringArray(fields, "open_prs", true); msg != "" {
		violations = append(violations, msg)
	}
	if d.TomorrowNext, msg = decodeStringArray(fields, "tomorrow_next", true); msg != "" {
		violations = append(violations, msg)
	}
	if len(violations) > 0 {
		return EveningHandoffDraft{}, violations
	}

	if d.Summary != "" {
		d.Summary = filter.FilterText(d.Summary)
	}
	d.NoteKind = NoteKindThreadNote
	d.DoneToday = scrubStrings(filter, d.DoneToday)
	d.InProgress = scrubStrings(filter, d.InProgress)
	d.Blockers = scrubStrings(filter, d.Blockers)
	d.OpenPRs = scrubStrings(filter, d.OpenPRs)
	d.TomorrowNext = scrubStrings(filter, d.TomorrowNext)
	return d, nil
}

func validateMorningBriefObject(fields map[string]json.RawMessage, filter *feishu.OutputFilter) (MorningBriefDraft, []string) {
	allowed := map[string]struct{}{
		"date": {}, "headline": {}, "highlights": {}, "blockers": {},
		"active_threads": {}, "upcoming": {}, "metrics": {},
	}
	violations := checkAllowedKeys(fields, allowed)

	var d MorningBriefDraft
	var msg string
	if d.Date, msg = decodeRequiredString(fields, "date"); msg != "" {
		violations = append(violations, msg)
	} else if _, err := time.Parse("2006-01-02", d.Date); err != nil {
		violations = append(violations, fmt.Sprintf("field %q must use YYYY-MM-DD format", "date"))
	}
	if d.Headline, msg = decodeRequiredString(fields, "headline"); msg != "" {
		violations = append(violations, msg)
	}
	if d.Highlights, msg = decodeStringArray(fields, "highlights", true); msg != "" {
		violations = append(violations, msg)
	}
	if d.Blockers, msg = decodeStringArray(fields, "blockers", true); msg != "" {
		violations = append(violations, msg)
	}
	if d.ActiveThreads, msg = decodeStringArray(fields, "active_threads", true); msg != "" {
		violations = append(violations, msg)
	}
	if d.Upcoming, msg = decodeStringArray(fields, "upcoming", true); msg != "" {
		violations = append(violations, msg)
	}
	if d.Metrics, msg = decodeObjectMap(fields, "metrics", false); msg != "" {
		violations = append(violations, msg)
	}
	if len(violations) > 0 {
		return MorningBriefDraft{}, violations
	}

	d.Headline = filter.FilterText(d.Headline)
	d.Highlights = scrubStrings(filter, d.Highlights)
	d.Blockers = scrubStrings(filter, d.Blockers)
	d.ActiveThreads = scrubStrings(filter, d.ActiveThreads)
	d.Upcoming = scrubStrings(filter, d.Upcoming)
	if d.Metrics != nil {
		if m, ok := scrubAny(filter, d.Metrics).(map[string]any); ok {
			d.Metrics = m
		}
	}
	return d, nil
}

func validateDailySummaryObject(fields map[string]json.RawMessage, filter *feishu.OutputFilter) (DailySummaryDraft, []string) {
	allowed := map[string]struct{}{
		"date": {}, "summary": {}, "completed": {}, "in_progress": {}, "blockers": {}, "next_up": {},
	}
	violations := checkAllowedKeys(fields, allowed)

	var d DailySummaryDraft
	var msg string
	if d.Date, msg = decodeRequiredString(fields, "date"); msg != "" {
		violations = append(violations, msg)
	} else if _, err := time.Parse("2006-01-02", d.Date); err != nil {
		violations = append(violations, fmt.Sprintf("field %q must use YYYY-MM-DD format", "date"))
	}
	if d.Summary, msg = decodeRequiredString(fields, "summary"); msg != "" {
		violations = append(violations, msg)
	}
	if d.Completed, msg = decodeStringArray(fields, "completed", true); msg != "" {
		violations = append(violations, msg)
	}
	if d.InProgress, msg = decodeStringArray(fields, "in_progress", true); msg != "" {
		violations = append(violations, msg)
	}
	if d.Blockers, msg = decodeStringArray(fields, "blockers", true); msg != "" {
		violations = append(violations, msg)
	}
	if d.NextUp, msg = decodeStringArray(fields, "next_up", true); msg != "" {
		violations = append(violations, msg)
	}
	if len(violations) > 0 {
		return DailySummaryDraft{}, violations
	}

	d.Summary = filter.FilterText(d.Summary)
	d.Completed = scrubStrings(filter, d.Completed)
	d.InProgress = scrubStrings(filter, d.InProgress)
	d.Blockers = scrubStrings(filter, d.Blockers)
	d.NextUp = scrubStrings(filter, d.NextUp)
	return d, nil
}

func validateWeeklySummaryObject(fields map[string]json.RawMessage, filter *feishu.OutputFilter) (WeeklySummaryDraft, []string) {
	allowed := map[string]struct{}{
		"week": {}, "summary": {}, "shipped": {}, "in_progress": {},
		"risks": {}, "ops_summary": {}, "next_week": {},
	}
	violations := checkAllowedKeys(fields, allowed)

	var d WeeklySummaryDraft
	var msg string
	if d.Week, msg = decodeRequiredString(fields, "week"); msg != "" {
		violations = append(violations, msg)
	}
	if d.Summary, msg = decodeRequiredString(fields, "summary"); msg != "" {
		violations = append(violations, msg)
	}
	if d.Shipped, msg = decodeStringArray(fields, "shipped", true); msg != "" {
		violations = append(violations, msg)
	}
	if d.InProgress, msg = decodeStringArray(fields, "in_progress", true); msg != "" {
		violations = append(violations, msg)
	}
	if d.Risks, msg = decodeStringArray(fields, "risks", true); msg != "" {
		violations = append(violations, msg)
	}
	if d.OpsSummary, msg = decodeObjectMap(fields, "ops_summary", true); msg != "" {
		violations = append(violations, msg)
	}
	if d.NextWeek, msg = decodeStringArray(fields, "next_week", true); msg != "" {
		violations = append(violations, msg)
	}
	if len(violations) > 0 {
		return WeeklySummaryDraft{}, violations
	}

	d.Week = filter.FilterText(d.Week)
	d.Summary = filter.FilterText(d.Summary)
	d.Shipped = scrubStrings(filter, d.Shipped)
	d.InProgress = scrubStrings(filter, d.InProgress)
	d.Risks = scrubStrings(filter, d.Risks)
	d.NextWeek = scrubStrings(filter, d.NextWeek)
	if m, ok := scrubAny(filter, d.OpsSummary).(map[string]any); ok {
		d.OpsSummary = m
	}
	return d, nil
}

// RenderCatchUpMarkdown formats a validated CatchUpDraft into readable Markdown stored in
// `CatchUpCard.text` so every structured field is immediately visible in thread events and clients.
func RenderCatchUpMarkdown(d CatchUpDraft) string {
	var b strings.Builder
	fmt.Fprintf(&b, "**Status:** %s\n\n", d.Status)
	fmt.Fprintf(&b, "**Summary:** %s\n", d.Summary)
	if d.Goal != "" && d.Goal != d.Summary {
		fmt.Fprintf(&b, "\n**Goal:** %s\n", d.Goal)
	}
	writeMarkdownList(&b, "Done", d.Done, false)
	writeMarkdownList(&b, "Decisions", d.Decisions, true)
	writeMarkdownList(&b, "Blockers", d.Blockers, true)
	writeMarkdownList(&b, "Open", d.Open, false)
	writeMarkdownList(&b, "Files", d.Files, false)
	writeMarkdownList(&b, "Next Steps", d.NextSteps, true)
	return strings.TrimSpace(b.String())
}

// RenderEveningHandoffMarkdown formats a validated P1 evening handoff thread note.
func RenderEveningHandoffMarkdown(d EveningHandoffDraft, threadTitle, day string) string {
	var b strings.Builder
	header := "Evening Handoff Note"
	if day != "" {
		header += " (" + day + ")"
	}
	if strings.TrimSpace(threadTitle) != "" {
		header += " — " + strings.TrimSpace(threadTitle)
	}
	fmt.Fprintf(&b, "### %s\n", header)
	if d.Summary != "" {
		fmt.Fprintf(&b, "\n%s\n", d.Summary)
	}
	writeMarkdownList(&b, "Done Today", d.DoneToday, true)
	writeMarkdownList(&b, "In Progress", d.InProgress, true)
	writeMarkdownList(&b, "Blockers", d.Blockers, true)
	writeMarkdownList(&b, "Open PRs", d.OpenPRs, true)
	writeMarkdownList(&b, "Tomorrow / Next", d.TomorrowNext, true)
	return strings.TrimSpace(b.String())
}

// RenderMorningBriefMarkdown formats a validated MorningBriefDraft for P23 and Feishu cards.
func RenderMorningBriefMarkdown(d MorningBriefDraft) string {
	var b strings.Builder
	fmt.Fprintf(&b, "### Morning Brief (%s)\n\n%s\n", d.Date, d.Headline)
	writeMarkdownList(&b, "Highlights", d.Highlights, true)
	writeMarkdownList(&b, "Blockers", d.Blockers, true)
	writeMarkdownList(&b, "Active Threads", d.ActiveThreads, true)
	writeMarkdownList(&b, "Upcoming", d.Upcoming, true)
	return strings.TrimSpace(b.String())
}

// RenderDailySummaryMarkdown formats a validated DailySummaryDraft.
func RenderDailySummaryMarkdown(d DailySummaryDraft) string {
	var b strings.Builder
	fmt.Fprintf(&b, "### Daily Summary (%s)\n\n%s\n", d.Date, d.Summary)
	writeMarkdownList(&b, "Completed", d.Completed, true)
	writeMarkdownList(&b, "In Progress", d.InProgress, true)
	writeMarkdownList(&b, "Blockers", d.Blockers, true)
	writeMarkdownList(&b, "Next Up", d.NextUp, true)
	return strings.TrimSpace(b.String())
}

// RenderWeeklySummaryMarkdown formats a validated WeeklySummaryDraft.
func RenderWeeklySummaryMarkdown(d WeeklySummaryDraft) string {
	var b strings.Builder
	fmt.Fprintf(&b, "### Weekly Summary (%s)\n\n%s\n", d.Week, d.Summary)
	writeMarkdownList(&b, "Shipped", d.Shipped, true)
	writeMarkdownList(&b, "In Progress", d.InProgress, true)
	writeMarkdownList(&b, "Risks", d.Risks, true)
	if len(d.OpsSummary) > 0 {
		keys := make([]string, 0, len(d.OpsSummary))
		for k := range d.OpsSummary {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		b.WriteString("\n**Operations Summary**\n")
		for _, k := range keys {
			fmt.Fprintf(&b, "- %s: %v\n", k, d.OpsSummary[k])
		}
	}
	writeMarkdownList(&b, "Next Week", d.NextWeek, true)
	return strings.TrimSpace(b.String())
}

func writeMarkdownList(b *strings.Builder, heading string, items []string, alwaysShow bool) {
	if len(items) == 0 && !alwaysShow {
		return
	}
	fmt.Fprintf(b, "\n**%s**\n", heading)
	if len(items) == 0 {
		b.WriteString("- None\n")
		return
	}
	for _, item := range items {
		fmt.Fprintf(b, "- %s\n", item)
	}
}
