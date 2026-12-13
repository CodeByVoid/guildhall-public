package reducers

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"regexp"
)

// Fixture is the on-disk representation of a contracts/conformance/*.json file (ADR 0055).
type Fixture struct {
	Schema          string      `json:"$schema,omitempty"`
	SchemaVersion   int         `json:"schema_version"`
	ProtocolVersion int         `json:"protocol_version"`
	Name            string      `json:"name"`
	Description     string      `json:"description"`
	Topic           string      `json:"topic"`
	TopicKind       TopicKind   `json:"topic_kind"`
	Frames          []FrameStep `json:"frames"`
}

// FrameStep pairs one proto3-JSON ServerFrame input with the expected canonical state after
// reducing it against the previous step's state.
type FrameStep struct {
	Step        int             `json:"step"`
	Comment     string          `json:"comment,omitempty"`
	Frame       json.RawMessage `json:"frame"`
	ExpectState json.RawMessage `json:"expect_state"`
}

// LoadFixture reads and decodes a conformance fixture JSON file.
func LoadFixture(path string) (*Fixture, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read fixture %s: %w", path, err)
	}
	var f Fixture
	if err := json.Unmarshal(raw, &f); err != nil {
		return nil, fmt.Errorf("decode fixture %s: %w", path, err)
	}
	return &f, nil
}

// MarshalFixture encodes a Fixture into deterministic pretty-printed JSON with a trailing newline.
func MarshalFixture(f *Fixture) ([]byte, error) {
	out, err := json.MarshalIndent(f, "", "  ")
	if err != nil {
		return nil, fmt.Errorf("marshal fixture %s: %w", f.Name, err)
	}
	return append(out, '\n'), nil
}

// ReplayFixture decodes every step's frame with protojson (discarding unknown fields per §2.5),
// applies the topic's reference reducer starting from the initial state, and asserts byte-for-byte
// equality with every step's normalized expect_state.
func ReplayFixture(f *Fixture) error {
	state, err := NewInitialState(f.TopicKind, f.Topic)
	if err != nil {
		return fmt.Errorf("init state for %s: %w", f.Name, err)
	}
	for i, step := range f.Frames {
		if step.Step != i+1 {
			return fmt.Errorf("fixture %s step index %d has step=%d (want %d)", f.Name, i, step.Step, i+1)
		}
		frame, err := UnmarshalFrameProtoJSON(step.Frame)
		if err != nil {
			return fmt.Errorf("fixture %s step %d: %w", f.Name, step.Step, err)
		}
		next, err := Reduce(state, frame)
		if err != nil {
			return fmt.Errorf("fixture %s step %d reduce: %w", f.Name, step.Step, err)
		}
		got, err := MarshalCanonicalJSON(next)
		if err != nil {
			return fmt.Errorf("fixture %s step %d marshal actual: %w", f.Name, step.Step, err)
		}
		want, err := NormalizeJSON(step.ExpectState)
		if err != nil {
			return fmt.Errorf("fixture %s step %d normalize expected: %w", f.Name, step.Step, err)
		}
		if !bytes.Equal(got, want) {
			return fmt.Errorf("fixture %s step %d (%s) state mismatch:\n got: %s\nwant: %s",
				f.Name, step.Step, step.Comment, string(got), string(want))
		}
		state = next
	}
	return nil
}

var (
	fixtureNameRe    = regexp.MustCompile(`^[a-z0-9_]+$`)
	validServerFrame = map[string]bool{
		"welcome":        true,
		"snapshot":       true,
		"event":          true,
		"batch":          true,
		"presenceUpdate": true,
		"typingUpdate":   true,
		"resync":         true,
		"hubStatus":      true,
		"error":          true,
		"pong":           true,
	}
	validOutcomes = map[string]bool{
		"":                true,
		"snapshot":        true,
		"applied":         true,
		"duplicate":       true,
		"gap":             true,
		"resync":          true,
		"awaiting_resync": true,
		"unknown_event":   true,
		"ephemeral":       true,
		"hub_status":      true,
		"ignored":         true,
		"ignored_topic":   true,
	}
	validTopLevelKeys = map[string]bool{
		"$schema":          true,
		"schema_version":   true,
		"protocol_version": true,
		"name":             true,
		"description":      true,
		"topic":            true,
		"topic_kind":       true,
		"frames":           true,
	}
	validFrameStepKeys = map[string]bool{
		"step":         true,
		"comment":      true,
		"frame":        true,
		"expect_state": true,
	}
	requiredKeysByTopic = map[TopicKind][]string{
		TopicThread: {
			"topic", "last_seq", "has_snapshot", "needs_resync", "resync_reason", "resync_from_seq", "last_outcome",
			"thread", "messages", "running_turn", "last_turn", "queued", "waiting", "streaming_items", "plan",
			"tools", "files_changed", "pending_question", "approvals", "locks", "catch_up", "side_effects",
			"jobs", "signoffs", "decisions", "interrupted", "presence", "typing_member_ids",
		},
		TopicProject: {
			"topic", "last_seq", "has_snapshot", "needs_resync", "resync_reason", "resync_from_seq", "last_outcome",
			"project", "threads", "backlog", "daily_log", "metadata_only",
		},
		TopicMe: {
			"topic", "last_seq", "has_snapshot", "needs_resync", "resync_reason", "resync_from_seq", "last_outcome",
			"member", "notifications", "unread", "my_jobs", "my_threads", "settings", "privacy", "signoff_cards",
			"pending_transfer", "feature_flags", "routed_alerts", "diagnostics_count", "needs_member_refresh",
		},
		TopicBuildq: {
			"topic", "last_seq", "has_snapshot", "needs_resync", "resync_reason", "resync_from_seq", "last_outcome",
			"jobs", "status",
		},
		TopicJob: {
			"topic", "last_seq", "has_snapshot", "needs_resync", "resync_reason", "resync_from_seq", "last_outcome",
			"job", "log_tail_base64", "log_offset", "log_next_offset",
		},
		TopicHub: {
			"topic", "last_seq", "has_snapshot", "needs_resync", "resync_reason", "resync_from_seq", "last_outcome",
			"status", "header_indicator", "open_alerts", "on_duty", "nodes", "nodes_count", "pending_two_person",
			"guards", "missed_schedules", "members", "roles", "ownership_transfer", "handovers", "window_setting",
			"storage", "tests", "cloud_runners", "settings", "client_errors_count", "recent_privacy_acks",
			"windows_signing_provider", "developer_accounts", "devinfo_remote", "checklists",
		},
		TopicTeam: {
			"topic", "last_seq", "has_snapshot", "needs_resync", "resync_reason", "resync_from_seq", "last_outcome",
			"date", "member_ids", "active_now", "turns_today", "jobs_today", "needs_refresh",
		},
		TopicWall: {
			"topic", "last_seq", "has_snapshot", "needs_resync", "resync_reason", "resync_from_seq", "last_outcome",
			"mode", "scope", "threads", "queue", "projects", "generated_at", "language",
		},
		TopicSigning: {
			"topic", "last_seq", "has_snapshot", "needs_resync", "resync_reason", "resync_from_seq", "last_outcome",
			"pin", "expiries", "recent_events",
		},
	}
)

// ValidateFixtureJSON enforces every structural rule declared in contracts/conformance/schema.json.
func ValidateFixtureJSON(raw []byte) error {
	var top map[string]json.RawMessage
	if err := json.Unmarshal(raw, &top); err != nil {
		return fmt.Errorf("invalid JSON object: %w", err)
	}
	for k := range top {
		if !validTopLevelKeys[k] {
			return fmt.Errorf("unexpected top-level key %q", k)
		}
	}
	var f Fixture
	if err := json.Unmarshal(raw, &f); err != nil {
		return fmt.Errorf("decode fixture: %w", err)
	}
	if f.SchemaVersion != 1 {
		return fmt.Errorf("schema_version must be 1, got %d", f.SchemaVersion)
	}
	if f.ProtocolVersion < 1 {
		return fmt.Errorf("protocol_version must be >= 1, got %d", f.ProtocolVersion)
	}
	if !fixtureNameRe.MatchString(f.Name) {
		return fmt.Errorf("name %q does not match ^[a-z0-9_]+$", f.Name)
	}
	if f.Description == "" {
		return fmt.Errorf("description must be non-empty")
	}
	derivedKind, ok := TopicKindOf(f.Topic)
	if !ok {
		return fmt.Errorf("invalid topic %q", f.Topic)
	}
	if derivedKind != f.TopicKind {
		return fmt.Errorf("topic %q has kind %q, does not match topic_kind %q", f.Topic, derivedKind, f.TopicKind)
	}
	if len(f.Frames) == 0 {
		return fmt.Errorf("frames must have at least 1 step")
	}
	var rawSteps []map[string]json.RawMessage
	if err := json.Unmarshal(top["frames"], &rawSteps); err != nil {
		return fmt.Errorf("decode frames array: %w", err)
	}
	reqKeys := requiredKeysByTopic[f.TopicKind]
	for i, stepMap := range rawSteps {
		for k := range stepMap {
			if !validFrameStepKeys[k] {
				return fmt.Errorf("step %d: unexpected key %q", i+1, k)
			}
		}
		var frameObj map[string]json.RawMessage
		if err := json.Unmarshal(stepMap["frame"], &frameObj); err != nil {
			return fmt.Errorf("step %d: frame must be a JSON object: %w", i+1, err)
		}
		if len(frameObj) != 1 {
			return fmt.Errorf("step %d: frame must have exactly 1 ServerFrame oneof field, got %d", i+1, len(frameObj))
		}
		for fk := range frameObj {
			if !validServerFrame[fk] {
				return fmt.Errorf("step %d: unknown ServerFrame field %q", i+1, fk)
			}
		}
		var stateObj map[string]any
		if err := json.Unmarshal(stepMap["expect_state"], &stateObj); err != nil {
			return fmt.Errorf("step %d: expect_state must be a JSON object: %w", i+1, err)
		}
		for _, rk := range reqKeys {
			if _, present := stateObj[rk]; !present {
				return fmt.Errorf("step %d: expect_state missing required key %q", i+1, rk)
			}
		}
		outcomeStr, ok := stateObj["last_outcome"].(string)
		if !ok || !validOutcomes[outcomeStr] {
			return fmt.Errorf("step %d: invalid last_outcome %v", i+1, stateObj["last_outcome"])
		}
	}
	return nil
}
