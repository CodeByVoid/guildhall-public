package library

import (
	"context"
	"log/slog"
	"time"

	"github.com/CodeByVoid/guildhall/backend/internal/identity"
	"github.com/CodeByVoid/guildhall/backend/internal/policy"
	"github.com/CodeByVoid/guildhall/backend/internal/store"
)

// PolicyAuthorizer wraps *policy.Engine without reading `role_grant` directly from internal/library
// (AGENTS.md §4: only internal/policy reads role_grant).
type PolicyAuthorizer interface {
	LoadActor(ctx context.Context, memberID string) (policy.Actor, error)
	Allow(ctx context.Context, memberID, permission, scope string) (bool, error)
	Evaluate(ctx context.Context, req policy.Request) policy.Decision
	CanReadThread(ctx context.Context, actor policy.Actor, target policy.Target) policy.Decision
}

// AuditEvent is one non-secret audit record emitted by library.
type AuditEvent struct {
	Actor   string
	Action  string
	Target  string
	Details map[string]any
}

// AuditSink records library audit entries.
type AuditSink interface {
	Record(ctx context.Context, ev AuditEvent) error
}

// TxAuditSink appends hash-chained audit rows inside a store.Writer transaction.
type TxAuditSink interface {
	AuditSink
	RecordTx(ctx context.Context, w *store.Writer, ev AuditEvent) error
}

// AgentCatalogProvider optionally supplies dynamic agent availability (e.g. configured ACP agents).
type AgentCatalogProvider interface {
	ListAgents(ctx context.Context, projectID string) ([]AgentProfile, error)
}

// SkillCatalogProvider optionally supplies dynamic Hermes/project skills.
type SkillCatalogProvider interface {
	ListSkills(ctx context.Context, projectID string) ([]Skill, error)
}

// ThreadPromptInput carries a rendered library prompt to post into a thread.
type ThreadPromptInput struct {
	ActorID        string
	ProjectID      string
	ThreadID       string
	Text           string
	IdempotencyKey string
}

// ThreadPromptResult reports the created/target thread and message ID.
type ThreadPromptResult struct {
	ThreadID  string
	MessageID string
}

// ThreadPromptPoster posts a rendered prompt into a thread when instantiating a prompt template.
type ThreadPromptPoster interface {
	PostPrompt(ctx context.Context, in ThreadPromptInput) (ThreadPromptResult, error)
}

// AutomationDraftInput carries a rendered workflow template to create a Draft automation.
type AutomationDraftInput struct {
	ActorID        string
	ProjectID      string
	Name           string
	Autonomy       string
	DefinitionJSON string
	IdempotencyKey string
}

// AutomationDraftResult reports the newly created Draft automation metadata.
type AutomationDraftResult struct {
	AutomationID string
	Version      int64
	State        string
}

// AutomationDraftCreator creates a Draft automation from an instantiated library workflow template.
type AutomationDraftCreator interface {
	CreateDraftFromTemplate(ctx context.Context, in AutomationDraftInput) (AutomationDraftResult, error)
}

// SessionVerifier authenticates Bearer tokens when Handler runs outside api auth middleware.
type SessionVerifier interface {
	VerifyAccessToken(ctx context.Context, token string) (identity.Session, error)
}

// Config configures library.Service behavior. Zero values select WP-302 defaults.
type Config struct {
	DefaultPageSize int
	MaxPageSize     int
}

func (c Config) withDefaults() Config {
	if c.DefaultPageSize <= 0 {
		c.DefaultPageSize = 50
	}
	if c.MaxPageSize <= 0 {
		c.MaxPageSize = 200
	}
	return c
}

// Deps supplies collaborators for library.Service.
type Deps struct {
	Policy       PolicyAuthorizer
	Audit        AuditSink
	Agents       AgentCatalogProvider
	Skills       SkillCatalogProvider
	ThreadPoster ThreadPromptPoster
	Automations  AutomationDraftCreator
	Sessions     SessionVerifier
	Logger       *slog.Logger
	Now          func() time.Time
}

type nopAuditSink struct{}

func (nopAuditSink) Record(context.Context, AuditEvent) error { return nil }
