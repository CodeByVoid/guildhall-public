package adapters

import (
	"context"
	"encoding"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/CodeByVoid/guildhall/backend/internal/providers"
	"github.com/CodeByVoid/guildhall/backend/internal/secrets"
)

// Backend kind identifiers (Master Plan C5).
const (
	KindHermes     = "hermes"
	KindClaudeCode = "claudecode"
	KindCodex      = "codex"
	KindACP        = "acp"
)

// ProcessScope describes how backend processes are scoped on the hub (Master Plan C5).
const (
	ProcessScopeSession    = "session"     // Claude Code, ACP
	ProcessScopeOrg        = "org"         // Codex app-server
	ProcessScopeProfileOrg = "profile+org" // Hermes API server
)

// EventKindUnmapped is emitted when a backend produces an event type not present in mapping.md.
const EventKindUnmapped = "unmapped"

// DefaultEventBuffer is the per-turn event channel buffer size (Master Plan C5: adapters.event_buffer).
const DefaultEventBuffer = 256

// DefaultKillGrace is the SIGTERM-to-SIGKILL grace window (Master Plan C5: adapters.kill_grace).
const DefaultKillGrace = 5 * time.Second

// Adapter hides each AI engine / coding executor behind one Go interface (Master Plan C5, Dev Plan §3.4).
type Adapter interface {
	Kind() string
	Capabilities() Caps
	EnsureSession(ctx context.Context, spec SessionSpec) (SessionRef, error)
	StartTurn(ctx context.Context, ref SessionRef, input TurnInput) (TurnHandle, error)
	Steer(ctx context.Context, h TurnHandle, text string) error
	Interrupt(ctx context.Context, h TurnHandle) error
	Events(h TurnHandle) <-chan AdapterEvent
	Hibernate(ctx context.Context, ref SessionRef) error
	Close(ctx context.Context, ref SessionRef) error
	StopIdle(ctx context.Context, olderThan time.Duration) int
}

// Caps describes runtime capabilities of an Adapter (Master Plan C5).
type Caps struct {
	Steer          bool
	Resume         bool
	RunsPerProcess int
	ProcessScope   string
}

// ProviderCreds carries per-organization provider launch configuration and redacted credentials
// (Master Plan C5, Dev Plan §16.5). Its String, GoString, Format, Text/JSON marshaling, and
// slog.LogValuer implementations ALWAYS redact Secrets.
type ProviderCreds struct {
	AccountID string
	OrgID     string
	Vendor    string
	Mode      providers.ProviderMode
	ConfigDir string
	HomeDir   string
	Env       map[string]string // non-secret environment variables only
	Secrets   *secrets.Secrets  // write-only/redacted secret env vars
}

var (
	_ fmt.Stringer           = ProviderCreds{}
	_ fmt.GoStringer         = ProviderCreds{}
	_ fmt.Formatter          = ProviderCreds{}
	_ encoding.TextMarshaler = ProviderCreds{}
	_ json.Marshaler         = ProviderCreds{}
	_ slog.LogValuer         = ProviderCreds{}
)

// ProviderCredsFromLaunchSpec adapts providers.ExecutorLaunchSpec into ProviderCreds.
func ProviderCredsFromLaunchSpec(spec providers.ExecutorLaunchSpec) ProviderCreds {
	envCopy := make(map[string]string, len(spec.Env))
	for k, v := range spec.Env {
		envCopy[k] = v
	}
	return ProviderCreds{
		AccountID: spec.AccountID,
		OrgID:     spec.OrgID,
		Vendor:    spec.Vendor,
		Mode:      spec.Mode,
		ConfigDir: spec.ConfigDir,
		HomeDir:   spec.HomeDir,
		Env:       envCopy,
		Secrets:   spec.Secrets,
	}
}

// String always redacts Secrets.
func (p ProviderCreds) String() string {
	return fmt.Sprintf("ProviderCreds{AccountID:%q, OrgID:%q, Vendor:%q, Mode:%q, Secrets:%s}",
		p.AccountID, p.OrgID, p.Vendor, p.Mode, secrets.Redacted)
}

// GoString always redacts Secrets.
func (p ProviderCreds) GoString() string { return p.String() }

// Format ensures all fmt verbs emit redacted output.
func (p ProviderCreds) Format(f fmt.State, _ rune) {
	_, _ = io.WriteString(f, p.String())
}

// MarshalText always returns "[redacted]".
func (p ProviderCreds) MarshalText() ([]byte, error) { return []byte(secrets.Redacted), nil }

// MarshalJSON always returns `"[redacted]"`.
func (p ProviderCreds) MarshalJSON() ([]byte, error) {
	return []byte(`"` + secrets.Redacted + `"`), nil
}

// LogValue emits safe non-secret metadata to slog.
func (p ProviderCreds) LogValue() slog.Value {
	return slog.GroupValue(
		slog.String("account_id", p.AccountID),
		slog.String("org_id", p.OrgID),
		slog.String("vendor", p.Vendor),
		slog.String("mode", string(p.Mode)),
		slog.String("config_dir", p.ConfigDir),
		slog.String("secrets", secrets.Redacted),
	)
}

// SessionSpec describes the thread-scoped backend session requested via EnsureSession.
// Notice that SessionSpec deliberately contains NO sender identity fields (Dev Plan §0.2 item 5).
type SessionSpec struct {
	ThreadID          string
	ProjectID         string
	OrgID             string
	Role              string // coordinator | coder | reporter | coordinator-staging | executor
	Profile           string // optional explicit Hermes profile; derived from Role when empty
	Model             string
	Effort            string
	ProviderAccount   ProviderCreds
	WorkDir           string
	MCPURL            string
	MCPToken          secrets.Secret // opaque per-turn/session bearer token; never logged
	Env               map[string]string
	ExistingSessionID string
	SystemPrompt      string
}

// LogValue emits safe metadata for SessionSpec, redacting credentials and tokens.
func (s SessionSpec) LogValue() slog.Value {
	return slog.GroupValue(
		slog.String("thread_id", s.ThreadID),
		slog.String("project_id", s.ProjectID),
		slog.String("org_id", s.OrgID),
		slog.String("role", s.Role),
		slog.String("profile", s.Profile),
		slog.String("model", s.Model),
		slog.String("effort", s.Effort),
		slog.Any("provider_account", s.ProviderAccount),
		slog.String("mcp_token", secrets.Redacted),
	)
}

// SessionRef identifies an active or resumable thread-scoped backend session.
type SessionRef struct {
	ID                string // backend session ID (e.g. "thr_<id>" for Hermes)
	ThreadID          string
	OrgID             string
	Profile           string
	ProcessKey        string
	Endpoint          string
	ProviderAccountID string
	Model             string
	Effort            string
}

// AttachmentRef describes a blob attachment reference passed to a turn without sender identity.
type AttachmentRef struct {
	SHA256   string `json:"sha256"`
	Filename string `json:"filename,omitempty"`
	MimeType string `json:"mime_type,omitempty"`
	Size     int64  `json:"size,omitempty"`
}

// TurnInput carries the prompt input for StartTurn.
// By design (Dev Plan §0.2 item 5), TurnInput NEVER carries sender identity (member ID, name,
// email, or Feishu ID) so the agent never receives sender identity in prompts or tool arguments.
type TurnInput struct {
	TurnID        string
	Text          string
	Attachments   []AttachmentRef
	SystemContext string         // optional non-identity context (e.g. conflict prompt hint)
	MCPURL        string         // overrides session MCPURL when set
	MCPToken      secrets.Secret // opaque per-turn bearer token; never logged or put in prompt
	Model         string         // optional per-turn model override
	Effort        string         // optional per-turn effort override
	WorkOrderChip string         // optional display chip (e.g. "Coder")
}

// LogValue emits safe metadata for TurnInput, never logging prompt body or MCPToken.
func (t TurnInput) LogValue() slog.Value {
	return slog.GroupValue(
		slog.String("turn_id", t.TurnID),
		slog.Int("text_len", len(t.Text)),
		slog.Int("attachments", len(t.Attachments)),
		slog.String("model", t.Model),
		slog.String("effort", t.Effort),
		slog.String("mcp_token", secrets.Redacted),
	)
}

// TurnHandle references an in-flight turn started by StartTurn.
type TurnHandle struct {
	TurnID  string
	RunID   string
	Session SessionRef
}

// Usage captures token and cost metering reported by a backend (Master Plan C5).
type Usage struct {
	TokensIn  int64
	TokensOut int64
	CostMicro int64
	AccountID string
	Model     string
}

// TurnOutcome summarizes how a turn finished when AdapterEvent.Kind == "turn.ended".
type TurnOutcome struct {
	State        string // "completed" | "failed" | "stopped" | "interrupted"
	EndReason    string // canonical lower_snake reason (contracts/errors.md) or ""
	ErrorMessage string // redacted safe summary
	ResetAt      *int64 // optional ms UTC when quota/rate-limit window resets
}

// AdapterEvent is a single mapped backend event delivered in order on Events(h) (Master Plan C5).
type AdapterEvent struct {
	Kind            string        // canonical Guild Hall Event.type from stream.proto, or "unmapped"
	Payload         proto.Message // typed payload matching Kind per ADR 0014; nil for unmapped
	WriteIntent     bool          // file edit or shell command in a code thread (C4 lock trigger)
	Usage           *Usage        // populated on agent.usage (and turn.ended when bundled)
	Outcome         *TurnOutcome  // populated on turn.ended
	RawBackendEvent string        // backend event name for diagnostics/unmapped logging
}
