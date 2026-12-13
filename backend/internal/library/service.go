package library

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/oklog/ulid/v2"

	"github.com/CodeByVoid/guildhall/backend/internal/identity"
	"github.com/CodeByVoid/guildhall/backend/internal/policy"
	"github.com/CodeByVoid/guildhall/backend/internal/store"
)

var reTemplateVar = regexp.MustCompile(`\{\{\s*([a-zA-Z0-9_.-]+)\s*\}\}`)

// Service implements LibraryService (P12/P13): agent/skill catalogs, versioned reusable prompt
// and workflow templates, instantiation into threads and automations, and P12 prompt statistics.
type Service struct {
	store  *store.Store
	cfg    Config
	deps   Deps
	audit  AuditSink
	logger *slog.Logger
	now    func() time.Time
}

// New constructs a library Service backed by SQLite store st.
func New(st *store.Store, cfg Config, deps Deps) (*Service, error) {
	if st == nil {
		return nil, errors.New("library: store is required")
	}
	c := cfg.withDefaults()
	auditSink := deps.Audit
	if auditSink == nil {
		auditSink = nopAuditSink{}
	}
	logger := deps.Logger
	if logger == nil {
		logger = slog.New(slog.DiscardHandler)
	}
	nowFn := deps.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	return &Service{
		store:  st,
		cfg:    c,
		deps:   deps,
		audit:  auditSink,
		logger: logger,
		now:    nowFn,
	}, nil
}

// ---------- Proto Catalog & Prompt List Operations ----------

// ListAgents returns agent profiles available to actorID (LibraryService.ListAgents).
func (s *Service) ListAgents(ctx context.Context, actorID, projectID string) ([]AgentProfile, error) {
	actor, err := s.requireActiveActor(ctx, actorID)
	if err != nil {
		return nil, err
	}
	projectID = strings.TrimSpace(projectID)
	if projectID != "" {
		if err := s.requireProjectRead(ctx, actor, projectID); err != nil {
			return nil, err
		}
	}

	if s.deps.Agents != nil {
		return s.deps.Agents.ListAgents(ctx, projectID)
	}
	return defaultAgentProfiles(), nil
}

// ListSkills returns skills available in the library (LibraryService.ListSkills).
func (s *Service) ListSkills(ctx context.Context, actorID, projectID string) ([]Skill, error) {
	actor, err := s.requireActiveActor(ctx, actorID)
	if err != nil {
		return nil, err
	}
	projectID = strings.TrimSpace(projectID)
	if projectID != "" {
		if err := s.requireProjectRead(ctx, actor, projectID); err != nil {
			return nil, err
		}
	}

	if s.deps.Skills != nil {
		return s.deps.Skills.ListSkills(ctx, projectID)
	}
	return defaultSkills(), nil
}

// ListPromptsInput filters starred prompts and reusable prompt templates.
type ListPromptsInput struct {
	ActorID   string
	ProjectID string
	Query     string
	PageToken string
	PageSize  int
}

// ListPromptsResult is the paginated response of ListPrompts.
type ListPromptsResult struct {
	Prompts       []PromptItem
	NextPageToken string
}

// ListPrompts lists starred shared prompts and reusable prompt templates visible to actorID
// (LibraryService.ListPrompts).
//
// D2 privacy invariant: private thread prompts NEVER appear in any project-scoped listing and
// NEVER appear to any user other than their creator (owner and super_admin included).
func (s *Service) ListPrompts(ctx context.Context, in ListPromptsInput) (ListPromptsResult, error) {
	actor, err := s.requireActiveActor(ctx, in.ActorID)
	if err != nil {
		return ListPromptsResult{}, err
	}
	projectID := strings.TrimSpace(in.ProjectID)
	if projectID != "" {
		if err := s.requireProjectRead(ctx, actor, projectID); err != nil {
			return ListPromptsResult{}, err
		}
	}

	pageSize := in.PageSize
	if pageSize <= 0 {
		pageSize = s.cfg.DefaultPageSize
	}
	if pageSize > s.cfg.MaxPageSize {
		pageSize = s.cfg.MaxPageSize
	}
	offset := decodeOffsetToken(in.PageToken)
	query := strings.ToLower(strings.TrimSpace(in.Query))

	var collected []PromptItem
	err = s.store.Read(ctx, func(r *store.Reader) error {
		// 1. Starred prompt messages from threads (strict D2 visibility filter in SQL).
		var (
			msgQ    string
			msgArgs []any
		)
		if projectID != "" {
			// Project-scoped library: strictly shared threads ONLY!
			msgQ = `
				SELECT pi.id, COALESCE(NULLIF(pi.project_id, ''), th.project_id, ''),
				       pi.message_id, COALESCE(m.text, ''), COALESCE(pi.starred_by, ''),
				       COALESCE(pi.reuse_count, 0), COALESCE(pi.success_count, 0),
				       th.visibility, th.creator_id
				FROM prompt_item pi
				INNER JOIN message m ON m.id = pi.message_id
				INNER JOIN thread th ON th.id = m.thread_id
				WHERE COALESCE(pi.message_id, '') <> ''
				  AND th.visibility = 'shared'
				  AND COALESCE(NULLIF(pi.project_id, ''), th.project_id) = ?
				ORDER BY pi.reuse_count DESC, pi.id ASC`
			msgArgs = append(msgArgs, projectID)
		} else {
			// Unscoped listing: shared threads + caller's own private starred prompts ONLY.
			msgQ = `
				SELECT pi.id, COALESCE(NULLIF(pi.project_id, ''), th.project_id, ''),
				       pi.message_id, COALESCE(m.text, ''), COALESCE(pi.starred_by, ''),
				       COALESCE(pi.reuse_count, 0), COALESCE(pi.success_count, 0),
				       th.visibility, th.creator_id
				FROM prompt_item pi
				INNER JOIN message m ON m.id = pi.message_id
				INNER JOIN thread th ON th.id = m.thread_id
				WHERE COALESCE(pi.message_id, '') <> ''
				  AND (th.visibility = 'shared' OR (th.visibility = 'private' AND th.creator_id = ?))
				ORDER BY pi.reuse_count DESC, pi.id ASC`
			msgArgs = append(msgArgs, actor.MemberID)
		}

		rows, qerr := r.QueryContext(ctx, msgQ, msgArgs...)
		if qerr != nil {
			return fmt.Errorf("library: query starred prompts: %w", qerr)
		}
		// Aggregate multiple stars on the same message_id into a single PromptItem.
		type aggItem struct {
			item PromptItem
			seen map[string]bool
		}
		byMsg := make(map[string]*aggItem)
		var msgOrder []string

		for rows.Next() {
			var (
				id, pID, msgID, text, starredBy, vis, creatorID string
				reuseCount, successCount                        int32
			)
			if serr := rows.Scan(&id, &pID, &msgID, &text, &starredBy, &reuseCount, &successCount, &vis, &creatorID); serr != nil {
				_ = rows.Close()
				return fmt.Errorf("library: scan prompt_item: %w", serr)
			}
			// Defense-in-depth D2 check.
			if strings.EqualFold(vis, "private") && creatorID != actor.MemberID {
				continue
			}
			if strings.EqualFold(vis, "shared") && pID != "" && projectID == "" {
				if s.requireProjectRead(ctx, actor, pID) != nil {
					continue
				}
			}
			if query != "" && !strings.Contains(strings.ToLower(text), query) {
				continue
			}
			if existing, ok := byMsg[msgID]; ok {
				if starredBy != "" && !existing.seen[starredBy] {
					existing.seen[starredBy] = true
					existing.item.StarredBy = append(existing.item.StarredBy, starredBy)
				}
				existing.item.ReuseCount += reuseCount
				existing.item.SuccessCount += successCount
			} else {
				a := &aggItem{
					item: PromptItem{
						ID:           id,
						ProjectID:    pID,
						MessageID:    msgID,
						Text:         text,
						ReuseCount:   reuseCount,
						SuccessCount: successCount,
					},
					seen: make(map[string]bool),
				}
				if starredBy != "" {
					a.seen[starredBy] = true
					a.item.StarredBy = []string{starredBy}
				}
				byMsg[msgID] = a
				msgOrder = append(msgOrder, msgID)
			}
		}
		if cerr := rows.Close(); cerr != nil {
			return cerr
		}
		if rerr := rows.Err(); rerr != nil {
			return rerr
		}
		for _, k := range msgOrder {
			collected = append(collected, byMsg[k].item)
		}

		// 2. Standalone reusable prompt templates (`message_id = ''`).
		tplRows, terr := r.QueryContext(ctx, `
			SELECT id, COALESCE(project_id, ''), COALESCE(starred_by, ''),
			       COALESCE(reuse_count, 0), COALESCE(success_count, 0)
			FROM prompt_item
			WHERE COALESCE(message_id, '') = ''
			ORDER BY reuse_count DESC, id ASC`)
		if terr != nil {
			return fmt.Errorf("library: query prompt templates: %w", terr)
		}
		defer func() { _ = tplRows.Close() }()

		for tplRows.Next() {
			var (
				id, scopeCol, rawEnv     string
				reuseCount, successCount int32
			)
			if serr := tplRows.Scan(&id, &scopeCol, &rawEnv, &reuseCount, &successCount); serr != nil {
				return fmt.Errorf("library: scan prompt template: %w", serr)
			}
			env, ok := decodeTemplateEnvelope(rawEnv)
			if !ok || env.Deleted || env.Kind != TemplateKindPrompt {
				continue
			}
			if projectID != "" {
				if env.ScopeKind == ScopeKindProject && env.ScopeID != projectID {
					continue
				}
				if env.ScopeKind == ScopeKindOrg {
					if !s.projectBelongsToOrgSQL(ctx, r, projectID, env.ScopeID) {
						continue
					}
				}
			} else {
				if env.ScopeKind == ScopeKindProject && s.requireProjectRead(ctx, actor, env.ScopeID) != nil {
					continue
				}
			}
			if query != "" && !templateMatchesQuery(env, query) {
				continue
			}
			pID := ""
			if env.ScopeKind == ScopeKindProject {
				pID = env.ScopeID
			}
			collected = append(collected, PromptItem{
				ID:           id,
				ProjectID:    pID,
				MessageID:    "",
				Text:         env.Body,
				StarredBy:    append([]string(nil), env.StarredBy...),
				ReuseCount:   reuseCount,
				SuccessCount: successCount,
			})
		}
		return tplRows.Err()
	})
	if err != nil {
		return ListPromptsResult{}, err
	}

	sort.SliceStable(collected, func(i, j int) bool {
		if collected[i].ReuseCount != collected[j].ReuseCount {
			return collected[i].ReuseCount > collected[j].ReuseCount
		}
		return collected[i].ID < collected[j].ID
	})

	if offset >= len(collected) {
		return ListPromptsResult{}, nil
	}
	end := offset + pageSize
	nextToken := ""
	if end < len(collected) {
		nextToken = encodeOffsetToken(end)
	} else {
		end = len(collected)
	}
	return ListPromptsResult{
		Prompts:       collected[offset:end],
		NextPageToken: nextToken,
	}, nil
}

// ---------- Reusable Prompt / Workflow Templates CRUD & Versioning ----------

// CreateTemplateInput creates a new versioned prompt or workflow template.
type CreateTemplateInput struct {
	ActorID     string
	Kind        string // "prompt" | "workflow"
	ScopeKind   string // "project" | "org"
	ScopeID     string // project_id or org_id
	Name        string
	Description string
	Body        string
	Tags        []string
}

// UpdateTemplateInput creates the next version of an existing library template.
type UpdateTemplateInput struct {
	ActorID         string
	ID              string
	ExpectedVersion int64
	Name            string
	Description     string
	Body            string
	Tags            []string
}

// SearchTemplatesInput searches reusable prompt/workflow templates with scoping, tag, and query filters.
type SearchTemplatesInput struct {
	ActorID    string
	Kind       string // optional: "prompt" | "workflow"
	ScopeKind  string // optional: "project" | "org"
	ScopeID    string // optional: project_id or org_id (when ScopeKind=="project", also includes org templates for that project's org if IncludeOrg is true)
	IncludeOrg bool
	Tags       []string // all listed tags must match
	Query      string   // case-insensitive substring match against name, description, body, tags
	PageToken  string
	PageSize   int
}

// SearchTemplatesResult is the paginated output of SearchTemplates.
type SearchTemplatesResult struct {
	Templates     []Template
	NextPageToken string
}

// CreateTemplate creates a new versioned reusable prompt or workflow template (version 1).
func (s *Service) CreateTemplate(ctx context.Context, in CreateTemplateInput) (Template, error) {
	actor, err := s.requireActiveActor(ctx, in.ActorID)
	if err != nil {
		return Template{}, err
	}
	kind := strings.ToLower(strings.TrimSpace(in.Kind))
	if kind != TemplateKindPrompt && kind != TemplateKindWorkflow {
		return Template{}, newError(ErrInvalidArgument, fmt.Sprintf("template kind must be %q or %q, got %q", TemplateKindPrompt, TemplateKindWorkflow, in.Kind), nil)
	}
	scopeKind := strings.ToLower(strings.TrimSpace(in.ScopeKind))
	if scopeKind == "" {
		scopeKind = ScopeKindProject
	}
	if scopeKind != ScopeKindProject && scopeKind != ScopeKindOrg {
		return Template{}, newError(ErrInvalidArgument, fmt.Sprintf("scope_kind must be %q or %q", ScopeKindProject, ScopeKindOrg), nil)
	}
	scopeID := strings.TrimSpace(in.ScopeID)
	if scopeID == "" {
		return Template{}, newError(ErrInvalidArgument, "scope_id is required", nil)
	}
	name := strings.TrimSpace(in.Name)
	if name == "" {
		return Template{}, newError(ErrInvalidArgument, "name is required", nil)
	}
	body := strings.TrimSpace(in.Body)
	if body == "" {
		return Template{}, newError(ErrInvalidArgument, "body is required", nil)
	}
	if kind == TemplateKindWorkflow {
		if err := validateWorkflowBody(body); err != nil {
			return Template{}, err
		}
	}
	if err := s.authorizeTemplateWrite(ctx, actor, kind, scopeKind, scopeID); err != nil {
		return Template{}, err
	}

	nowMs := s.now().UTC().UnixMilli()
	id := s.newPrefixedULID("ltp_")
	tags := normalizeTags(in.Tags)
	vars := extractTemplateVariables(body)

	env := templateEnvelope{
		Kind:        kind,
		ScopeKind:   scopeKind,
		ScopeID:     scopeID,
		Name:        name,
		Description: strings.TrimSpace(in.Description),
		Body:        body,
		Variables:   vars,
		Tags:        tags,
		Version:     1,
		StarredBy:   []string{actor.MemberID},
		CreatedBy:   actor.MemberID,
		UpdatedBy:   actor.MemberID,
		CreatedAt:   nowMs,
		UpdatedAt:   nowMs,
	}
	encoded, err := encodeTemplateEnvelope(env)
	if err != nil {
		return Template{}, err
	}

	err = s.store.Tx(ctx, func(w *store.Writer) error {
		if _, execErr := w.ExecContext(ctx, `
			INSERT INTO prompt_item (id, project_id, message_id, starred_by, reuse_count, success_count)
			VALUES (?, ?, '', ?, 0, 0)`,
			id, encodeScopeColumn(scopeKind, scopeID), encoded,
		); execErr != nil {
			return fmt.Errorf("library: insert template: %w", execErr)
		}
		return s.recordAuditTx(ctx, w, AuditEvent{
			Actor:  actor.MemberID,
			Action: "library.template_created",
			Target: id,
			Details: map[string]any{
				"kind":       kind,
				"scope_kind": scopeKind,
				"scope_id":   scopeID,
				"name":       name,
				"version":    1,
				"tags":       tags,
			},
		})
	})
	if err != nil {
		return Template{}, err
	}
	return templateFromRow(id, 0, 0, env), nil
}

// GetTemplate retrieves one reusable template by ID after verifying scope access.
func (s *Service) GetTemplate(ctx context.Context, actorID, templateID string) (Template, error) {
	actor, err := s.requireActiveActor(ctx, actorID)
	if err != nil {
		return Template{}, err
	}
	tpl, _, err := s.loadTemplate(ctx, strings.TrimSpace(templateID))
	if err != nil {
		return Template{}, err
	}
	if err := s.authorizeTemplateRead(ctx, actor, tpl.ScopeKind, tpl.ScopeID); err != nil {
		return Template{}, err
	}
	return tpl, nil
}

// UpdateTemplate saves a new version of a template, enforcing optimistic concurrency (`expected_version`)
// and preserving the previous version in History.
func (s *Service) UpdateTemplate(ctx context.Context, in UpdateTemplateInput) (Template, error) {
	actor, err := s.requireActiveActor(ctx, in.ActorID)
	if err != nil {
		return Template{}, err
	}
	id := strings.TrimSpace(in.ID)
	if id == "" {
		return Template{}, newError(ErrInvalidArgument, "id is required", nil)
	}
	cur, env, err := s.loadTemplate(ctx, id)
	if err != nil {
		return Template{}, err
	}
	if err := s.authorizeTemplateWrite(ctx, actor, cur.Kind, cur.ScopeKind, cur.ScopeID); err != nil {
		return Template{}, err
	}
	if in.ExpectedVersion != 0 && in.ExpectedVersion != cur.Version {
		return Template{}, newError(ErrVersionConflict, fmt.Sprintf("expected version %d, current version is %d", in.ExpectedVersion, cur.Version), nil)
	}

	name := strings.TrimSpace(in.Name)
	if name == "" {
		name = cur.Name
	}
	body := strings.TrimSpace(in.Body)
	if body == "" {
		body = cur.Body
	}
	if cur.Kind == TemplateKindWorkflow {
		if err := validateWorkflowBody(body); err != nil {
			return Template{}, err
		}
	}
	desc := strings.TrimSpace(in.Description)
	if in.Description == "" {
		desc = cur.Description
	}
	tags := cur.Tags
	if in.Tags != nil {
		tags = normalizeTags(in.Tags)
	}

	nowMs := s.now().UTC().UnixMilli()
	env.History = append(env.History, TemplateVersion{
		Version:     env.Version,
		Name:        env.Name,
		Description: env.Description,
		Body:        env.Body,
		Tags:        append([]string(nil), env.Tags...),
		UpdatedBy:   env.UpdatedBy,
		UpdatedAt:   env.UpdatedAt,
	})
	env.Name = name
	env.Description = desc
	env.Body = body
	env.Variables = extractTemplateVariables(body)
	env.Tags = tags
	env.Version++
	env.UpdatedBy = actor.MemberID
	env.UpdatedAt = nowMs

	encoded, err := encodeTemplateEnvelope(env)
	if err != nil {
		return Template{}, err
	}

	err = s.store.Tx(ctx, func(w *store.Writer) error {
		if _, uerr := w.ExecContext(ctx, `
			UPDATE prompt_item SET starred_by = ? WHERE id = ? AND COALESCE(message_id, '') = ''`,
			encoded, id,
		); uerr != nil {
			return fmt.Errorf("library: update template %s: %w", id, uerr)
		}
		return s.recordAuditTx(ctx, w, AuditEvent{
			Actor:  actor.MemberID,
			Action: "library.template_updated",
			Target: id,
			Details: map[string]any{
				"kind":       env.Kind,
				"scope_kind": env.ScopeKind,
				"scope_id":   env.ScopeID,
				"name":       env.Name,
				"version":    env.Version,
				"tags":       env.Tags,
			},
		})
	})
	if err != nil {
		return Template{}, err
	}
	return templateFromRow(id, cur.ReuseCount, cur.SuccessCount, env), nil
}

// DeleteTemplate soft-deletes a library template with optimistic version checking.
func (s *Service) DeleteTemplate(ctx context.Context, actorID, templateID string, expectedVersion int64) error {
	actor, err := s.requireActiveActor(ctx, actorID)
	if err != nil {
		return err
	}
	id := strings.TrimSpace(templateID)
	if id == "" {
		return newError(ErrInvalidArgument, "id is required", nil)
	}
	cur, env, err := s.loadTemplate(ctx, id)
	if err != nil {
		return err
	}
	if err := s.authorizeTemplateWrite(ctx, actor, cur.Kind, cur.ScopeKind, cur.ScopeID); err != nil {
		return err
	}
	if expectedVersion != 0 && expectedVersion != cur.Version {
		return newError(ErrVersionConflict, fmt.Sprintf("expected version %d, current version is %d", expectedVersion, cur.Version), nil)
	}

	env.Deleted = true
	env.Version++
	env.UpdatedBy = actor.MemberID
	env.UpdatedAt = s.now().UTC().UnixMilli()
	encoded, err := encodeTemplateEnvelope(env)
	if err != nil {
		return err
	}

	return s.store.Tx(ctx, func(w *store.Writer) error {
		if _, uerr := w.ExecContext(ctx, `
			UPDATE prompt_item SET starred_by = ? WHERE id = ? AND COALESCE(message_id, '') = ''`,
			encoded, id,
		); uerr != nil {
			return fmt.Errorf("library: delete template %s: %w", id, uerr)
		}
		return s.recordAuditTx(ctx, w, AuditEvent{
			Actor:  actor.MemberID,
			Action: "library.template_deleted",
			Target: id,
			Details: map[string]any{
				"kind":       env.Kind,
				"scope_kind": env.ScopeKind,
				"scope_id":   env.ScopeID,
				"version":    env.Version,
			},
		})
	})
}

// SearchTemplates queries reusable prompt/workflow templates across project/org scopes, tags, and text.
func (s *Service) SearchTemplates(ctx context.Context, in SearchTemplatesInput) (SearchTemplatesResult, error) {
	actor, err := s.requireActiveActor(ctx, in.ActorID)
	if err != nil {
		return SearchTemplatesResult{}, err
	}
	pageSize := in.PageSize
	if pageSize <= 0 {
		pageSize = s.cfg.DefaultPageSize
	}
	if pageSize > s.cfg.MaxPageSize {
		pageSize = s.cfg.MaxPageSize
	}
	offset := decodeOffsetToken(in.PageToken)
	wantKind := strings.ToLower(strings.TrimSpace(in.Kind))
	wantScopeKind := strings.ToLower(strings.TrimSpace(in.ScopeKind))
	wantScopeID := strings.TrimSpace(in.ScopeID)
	wantTags := normalizeTags(in.Tags)
	query := strings.ToLower(strings.TrimSpace(in.Query))

	if wantScopeKind == ScopeKindProject && wantScopeID != "" {
		if err := s.requireProjectRead(ctx, actor, wantScopeID); err != nil {
			return SearchTemplatesResult{}, err
		}
	}

	var matched []Template
	err = s.store.Read(ctx, func(r *store.Reader) error {
		var projectOrgID string
		if wantScopeKind == ScopeKindProject && wantScopeID != "" && in.IncludeOrg {
			_ = r.QueryRowContext(ctx, `SELECT org_id FROM project WHERE id = ?`, wantScopeID).Scan(&projectOrgID)
		}

		rows, qerr := r.QueryContext(ctx, `
			SELECT id, COALESCE(starred_by, ''), COALESCE(reuse_count, 0), COALESCE(success_count, 0)
			FROM prompt_item
			WHERE COALESCE(message_id, '') = ''
			ORDER BY reuse_count DESC, id ASC`)
		if qerr != nil {
			return fmt.Errorf("library: search templates: %w", qerr)
		}
		defer func() { _ = rows.Close() }()

		for rows.Next() {
			var (
				id, rawEnv               string
				reuseCount, successCount int32
			)
			if serr := rows.Scan(&id, &rawEnv, &reuseCount, &successCount); serr != nil {
				return serr
			}
			env, ok := decodeTemplateEnvelope(rawEnv)
			if !ok || env.Deleted {
				continue
			}
			if wantKind != "" && env.Kind != wantKind {
				continue
			}
			if wantScopeKind != "" {
				if wantScopeKind == ScopeKindProject && wantScopeID != "" {
					isProjMatch := env.ScopeKind == ScopeKindProject && env.ScopeID == wantScopeID
					isOrgMatch := in.IncludeOrg && projectOrgID != "" && env.ScopeKind == ScopeKindOrg && env.ScopeID == projectOrgID
					if !isProjMatch && !isOrgMatch {
						continue
					}
				} else if env.ScopeKind != wantScopeKind || (wantScopeID != "" && env.ScopeID != wantScopeID) {
					continue
				}
			}
			if s.authorizeTemplateRead(ctx, actor, env.ScopeKind, env.ScopeID) != nil {
				continue
			}
			if !hasAllTags(env.Tags, wantTags) {
				continue
			}
			if query != "" && !templateMatchesQuery(env, query) {
				continue
			}
			matched = append(matched, templateFromRow(id, reuseCount, successCount, env))
		}
		return rows.Err()
	})
	if err != nil {
		return SearchTemplatesResult{}, err
	}

	if offset >= len(matched) {
		return SearchTemplatesResult{}, nil
	}
	end := offset + pageSize
	nextToken := ""
	if end < len(matched) {
		nextToken = encodeOffsetToken(end)
	} else {
		end = len(matched)
	}
	return SearchTemplatesResult{
		Templates:     matched[offset:end],
		NextPageToken: nextToken,
	}, nil
}

// ---------- Instantiation into Thread or Automation ----------

// InstantiateThreadInput instantiates a prompt template (or starred prompt) into a thread.
type InstantiateThreadInput struct {
	ActorID        string
	TemplateID     string
	ProjectID      string
	ThreadID       string // target thread; if empty and ThreadPoster is nil, creates a shared thread
	Variables      map[string]string
	IdempotencyKey string
}

// InstantiateThreadResult returns the rendered prompt text and target thread/message references.
type InstantiateThreadResult struct {
	TemplateID   string
	RenderedText string
	ThreadID     string
	MessageID    string
	ReuseCount   int32
}

// InstantiateIntoThread renders a library prompt template (or shared starred prompt) and posts
// it into a thread, atomically incrementing `reuse_count`.
//
// D2 privacy invariant: if target thread is private, ONLY its creator may post into it, and its
// thread_id is NEVER recorded in shared `recent_thread_ids`.
func (s *Service) InstantiateIntoThread(ctx context.Context, in InstantiateThreadInput) (InstantiateThreadResult, error) {
	actor, err := s.requireActiveActor(ctx, in.ActorID)
	if err != nil {
		return InstantiateThreadResult{}, err
	}
	tplID := strings.TrimSpace(in.TemplateID)
	if tplID == "" {
		return InstantiateThreadResult{}, newError(ErrInvalidArgument, "template_id is required", nil)
	}

	var (
		body      string
		isTpl     bool
		env       templateEnvelope
		reuseCnt  int32
		projectID = strings.TrimSpace(in.ProjectID)
	)

	tpl, loadedEnv, terr := s.loadTemplate(ctx, tplID)
	if terr == nil {
		if err := s.authorizeTemplateRead(ctx, actor, tpl.ScopeKind, tpl.ScopeID); err != nil {
			return InstantiateThreadResult{}, err
		}
		body = tpl.Body
		isTpl = true
		env = loadedEnv
		reuseCnt = tpl.ReuseCount
		if projectID == "" && tpl.ScopeKind == ScopeKindProject {
			projectID = tpl.ScopeID
		}
	} else if errors.Is(terr, ErrNotFound) {
		// Fall back to starred message prompt_item (strict D2 check!).
		sp, perr := s.loadStarredPromptAuthorized(ctx, actor, tplID)
		if perr != nil {
			return InstantiateThreadResult{}, perr
		}
		body = sp.Text
		reuseCnt = sp.ReuseCount
		if projectID == "" {
			projectID = sp.ProjectID
		}
	} else {
		return InstantiateThreadResult{}, terr
	}

	rendered, err := renderAndValidateVariables(body, in.Variables)
	if err != nil {
		return InstantiateThreadResult{}, err
	}

	threadID := strings.TrimSpace(in.ThreadID)
	isPrivateTarget := false
	if threadID != "" {
		vis, creatorID, thrProj, verr := s.lookupThreadMeta(ctx, threadID)
		if verr != nil {
			return InstantiateThreadResult{}, verr
		}
		if strings.EqualFold(vis, "private") {
			if creatorID != actor.MemberID {
				return InstantiateThreadResult{}, newError(ErrPrivateThread, "cannot instantiate template into another member's private thread", nil)
			}
			isPrivateTarget = true
		} else {
			if projectID == "" {
				projectID = thrProj
			}
			if projectID != "" {
				if err := s.requireProjectRead(ctx, actor, projectID); err != nil {
					return InstantiateThreadResult{}, err
				}
			}
		}
	} else if projectID != "" {
		if err := s.requireProjectRead(ctx, actor, projectID); err != nil {
			return InstantiateThreadResult{}, err
		}
	}

	var messageID string
	if s.deps.ThreadPoster != nil {
		posted, perr := s.deps.ThreadPoster.PostPrompt(ctx, ThreadPromptInput{
			ActorID:        actor.MemberID,
			ProjectID:      projectID,
			ThreadID:       threadID,
			Text:           rendered,
			IdempotencyKey: in.IdempotencyKey,
		})
		if perr != nil {
			return InstantiateThreadResult{}, perr
		}
		threadID = posted.ThreadID
		messageID = posted.MessageID
	} else {
		// Built-in SQLite persistence when ThreadPoster is not externally wired.
		nowMs := s.now().UTC().UnixMilli()
		messageID = s.newPrefixedULID("msg_")
		clientMsgID := strings.TrimSpace(in.IdempotencyKey)
		if clientMsgID == "" {
			clientMsgID = "lib_" + messageID
		}
		err = s.store.Tx(ctx, func(w *store.Writer) error {
			if threadID == "" {
				if projectID == "" {
					return newError(ErrInvalidArgument, "project_id or thread_id is required", nil)
				}
				threadID = s.newPrefixedULID("thr_")
				if _, execErr := w.ExecContext(ctx, `
					INSERT INTO thread (id, project_id, visibility, creator_id, title, status, last_seq, created_at, updated_at)
					VALUES (?, ?, 'shared', ?, ?, 'open', 1, ?, ?)`,
					threadID, projectID, actor.MemberID, "From template "+tplID, nowMs, nowMs,
				); execErr != nil {
					return fmt.Errorf("library: create thread: %w", execErr)
				}
				if _, execErr := w.ExecContext(ctx, `
					INSERT INTO message (id, thread_id, seq, sender_id, client_msg_id, kind, mode, state, text, created_at)
					VALUES (?, ?, 1, ?, ?, 'prompt', 'ask', 'sent', ?, ?)`,
					messageID, threadID, actor.MemberID, clientMsgID, rendered, nowMs,
				); execErr != nil {
					return fmt.Errorf("library: insert thread message: %w", execErr)
				}
				return nil
			}
			var lastSeq int64
			if qerr := w.QueryRowContext(ctx, `SELECT COALESCE(last_seq, 0) FROM thread WHERE id = ?`, threadID).Scan(&lastSeq); qerr != nil {
				return fmt.Errorf("library: read thread last_seq: %w", qerr)
			}
			nextSeq := lastSeq + 1
			if _, execErr := w.ExecContext(ctx, `UPDATE thread SET last_seq = ?, updated_at = ? WHERE id = ?`, nextSeq, nowMs, threadID); execErr != nil {
				return fmt.Errorf("library: bump thread seq: %w", execErr)
			}
			if _, execErr := w.ExecContext(ctx, `
				INSERT INTO message (id, thread_id, seq, sender_id, client_msg_id, kind, mode, state, text, created_at)
				VALUES (?, ?, ?, ?, ?, 'prompt', 'ask', 'sent', ?, ?)`,
				messageID, threadID, nextSeq, actor.MemberID, clientMsgID, rendered, nowMs,
			); execErr != nil {
				return fmt.Errorf("library: insert prompt message: %w", execErr)
			}
			return nil
		})
		if err != nil {
			return InstantiateThreadResult{}, err
		}
	}

	// Atomically increment reuse_count and record recent shared thread_id (NEVER a private thread ID!).
	newReuse := reuseCnt + 1
	err = s.store.Tx(ctx, func(w *store.Writer) error {
		if isTpl {
			if !isPrivateTarget && threadID != "" {
				env.RecentThreadIDs = prependUniqueCapped(env.RecentThreadIDs, threadID, 20)
			}
			enc, merr := encodeTemplateEnvelope(env)
			if merr != nil {
				return merr
			}
			if _, uerr := w.ExecContext(ctx, `
				UPDATE prompt_item
				SET starred_by = ?, reuse_count = COALESCE(reuse_count, 0) + 1
				WHERE id = ?`, enc, tplID); uerr != nil {
				return uerr
			}
		} else {
			if _, uerr := w.ExecContext(ctx, `
				UPDATE prompt_item
				SET reuse_count = COALESCE(reuse_count, 0) + 1
				WHERE id = ?`, tplID); uerr != nil {
				return uerr
			}
		}
		var auditThread string
		if !isPrivateTarget {
			auditThread = threadID
		}
		return s.recordAuditTx(ctx, w, AuditEvent{
			Actor:  actor.MemberID,
			Action: "library.template_instantiated",
			Target: tplID,
			Details: map[string]any{
				"target_kind": "thread",
				"project_id":  projectID,
				"thread_id":   auditThread,
			},
		})
	})
	if err != nil {
		return InstantiateThreadResult{}, err
	}

	return InstantiateThreadResult{
		TemplateID:   tplID,
		RenderedText: rendered,
		ThreadID:     threadID,
		MessageID:    messageID,
		ReuseCount:   newReuse,
	}, nil
}

// InstantiateAutomationInput instantiates a library workflow (or prompt) template as a Draft automation.
type InstantiateAutomationInput struct {
	ActorID        string
	TemplateID     string
	ProjectID      string
	Name           string // defaults to template name
	Autonomy       string // defaults to L0
	Variables      map[string]string
	IdempotencyKey string
}

// InstantiateAutomationResult returns the newly created Draft automation info.
type InstantiateAutomationResult struct {
	TemplateID     string
	AutomationID   string
	Version        int64
	State          string
	DefinitionJSON string
	ReuseCount     int32
}

// InstantiateIntoAutomation renders a library template and creates a Draft automation in target project.
func (s *Service) InstantiateIntoAutomation(ctx context.Context, in InstantiateAutomationInput) (InstantiateAutomationResult, error) {
	actor, err := s.requireActiveActor(ctx, in.ActorID)
	if err != nil {
		return InstantiateAutomationResult{}, err
	}
	tplID := strings.TrimSpace(in.TemplateID)
	projectID := strings.TrimSpace(in.ProjectID)
	if tplID == "" || projectID == "" {
		return InstantiateAutomationResult{}, newError(ErrInvalidArgument, "template_id and project_id are required", nil)
	}
	if s.deps.Automations == nil {
		return InstantiateAutomationResult{}, newError(ErrInvalidArgument, "automation draft creator is not configured", nil)
	}

	tpl, env, err := s.loadTemplate(ctx, tplID)
	if err != nil {
		return InstantiateAutomationResult{}, err
	}
	if err := s.authorizeTemplateRead(ctx, actor, tpl.ScopeKind, tpl.ScopeID); err != nil {
		return InstantiateAutomationResult{}, err
	}

	rendered, err := renderAndValidateVariables(tpl.Body, in.Variables)
	if err != nil {
		return InstantiateAutomationResult{}, err
	}

	var defJSON string
	if tpl.Kind == TemplateKindWorkflow {
		defJSON = rendered
	} else {
		// Wrap a reusable prompt template into a single-step manual Hermes automation definition.
		wrapped := map[string]any{
			"description": tpl.Description,
			"triggers":    []map[string]any{{"kind": "manual"}},
			"steps": []map[string]any{{
				"id":         "prompt_step",
				"name":       tpl.Name,
				"kind":       "hermes",
				"profile":    "coordinator",
				"prompt":     rendered,
				"data_class": "internal",
			}},
			"tags": tpl.Tags,
		}
		raw, merr := json.Marshal(wrapped)
		if merr != nil {
			return InstantiateAutomationResult{}, fmt.Errorf("library: wrap prompt as automation: %w", merr)
		}
		defJSON = string(raw)
	}

	name := strings.TrimSpace(in.Name)
	if name == "" {
		name = tpl.Name
	}
	autonomy := strings.TrimSpace(in.Autonomy)
	if autonomy == "" {
		autonomy = "L0"
	}

	draftRes, err := s.deps.Automations.CreateDraftFromTemplate(ctx, AutomationDraftInput{
		ActorID:        actor.MemberID,
		ProjectID:      projectID,
		Name:           name,
		Autonomy:       autonomy,
		DefinitionJSON: defJSON,
		IdempotencyKey: in.IdempotencyKey,
	})
	if err != nil {
		return InstantiateAutomationResult{}, err
	}

	newReuse := tpl.ReuseCount + 1
	err = s.store.Tx(ctx, func(w *store.Writer) error {
		env.RecentAutomationIDs = prependUniqueCapped(env.RecentAutomationIDs, draftRes.AutomationID, 20)
		enc, merr := encodeTemplateEnvelope(env)
		if merr != nil {
			return merr
		}
		if _, uerr := w.ExecContext(ctx, `
			UPDATE prompt_item
			SET starred_by = ?, reuse_count = COALESCE(reuse_count, 0) + 1
			WHERE id = ?`, enc, tplID); uerr != nil {
			return uerr
		}
		return s.recordAuditTx(ctx, w, AuditEvent{
			Actor:  actor.MemberID,
			Action: "library.template_instantiated",
			Target: tplID,
			Details: map[string]any{
				"target_kind":   "automation",
				"project_id":    projectID,
				"automation_id": draftRes.AutomationID,
			},
		})
	})
	if err != nil {
		return InstantiateAutomationResult{}, err
	}

	return InstantiateAutomationResult{
		TemplateID:     tplID,
		AutomationID:   draftRes.AutomationID,
		Version:        draftRes.Version,
		State:          draftRes.State,
		DefinitionJSON: defJSON,
		ReuseCount:     newReuse,
	}, nil
}

// RecordPromptOutcome increments reuse/success counters for a prompt library item.
// If threadID is provided, it is recorded ONLY when the thread is shared (never private, D2).
func (s *Service) RecordPromptOutcome(ctx context.Context, promptItemID, threadID string, incrementReuse, succeeded bool) error {
	promptItemID = strings.TrimSpace(promptItemID)
	if promptItemID == "" {
		return newError(ErrInvalidArgument, "prompt_item_id is required", nil)
	}
	reuseDelta := 0
	if incrementReuse {
		reuseDelta = 1
	}
	successDelta := 0
	if succeeded {
		successDelta = 1
	}

	recordSharedThread := false
	threadID = strings.TrimSpace(threadID)
	if threadID != "" {
		if vis, _, _, err := s.lookupThreadMeta(ctx, threadID); err == nil && strings.EqualFold(vis, "shared") {
			recordSharedThread = true
		}
	}

	return s.store.Tx(ctx, func(w *store.Writer) error {
		var msgID, rawStarred string
		qerr := w.QueryRowContext(ctx, `SELECT COALESCE(message_id, ''), COALESCE(starred_by, '') FROM prompt_item WHERE id = ?`, promptItemID).Scan(&msgID, &rawStarred)
		if errors.Is(qerr, sql.ErrNoRows) {
			return newError(ErrNotFound, fmt.Sprintf("prompt item %q not found", promptItemID), qerr)
		}
		if qerr != nil {
			return qerr
		}
		if msgID == "" && recordSharedThread {
			if env, ok := decodeTemplateEnvelope(rawStarred); ok {
				env.RecentThreadIDs = prependUniqueCapped(env.RecentThreadIDs, threadID, 20)
				if enc, merr := encodeTemplateEnvelope(env); merr == nil {
					rawStarred = enc
				}
			}
		}
		_, err := w.ExecContext(ctx, `
			UPDATE prompt_item
			SET starred_by = ?,
			    reuse_count = COALESCE(reuse_count, 0) + ?,
			    success_count = COALESCE(success_count, 0) + ?
			WHERE id = ?`, rawStarred, reuseDelta, successDelta, promptItemID)
		return err
	})
}

// ---------- Internal Helpers ----------

func (s *Service) loadTemplate(ctx context.Context, id string) (Template, templateEnvelope, error) {
	var (
		tpl Template
		env templateEnvelope
	)
	err := s.store.Read(ctx, func(r *store.Reader) error {
		var (
			rawEnv                   string
			reuseCount, successCount int32
		)
		qerr := r.QueryRowContext(ctx, `
			SELECT COALESCE(starred_by, ''), COALESCE(reuse_count, 0), COALESCE(success_count, 0)
			FROM prompt_item
			WHERE id = ? AND COALESCE(message_id, '') = ''`, id).Scan(&rawEnv, &reuseCount, &successCount)
		if errors.Is(qerr, sql.ErrNoRows) {
			return newError(ErrNotFound, fmt.Sprintf("template %q not found", id), qerr)
		}
		if qerr != nil {
			return fmt.Errorf("library: load template %s: %w", id, qerr)
		}
		decoded, ok := decodeTemplateEnvelope(rawEnv)
		if !ok || decoded.Deleted {
			return newError(ErrNotFound, fmt.Sprintf("template %q not found", id), nil)
		}
		env = decoded
		tpl = templateFromRow(id, reuseCount, successCount, decoded)
		return nil
	})
	return tpl, env, err
}

func (s *Service) loadStarredPromptAuthorized(ctx context.Context, actor policy.Actor, promptItemID string) (PromptItem, error) {
	var item PromptItem
	err := s.store.Read(ctx, func(r *store.Reader) error {
		var (
			id, pID, msgID, text, starredBy, vis, creatorID string
			reuseCount, successCount                        int32
		)
		qerr := r.QueryRowContext(ctx, `
			SELECT pi.id, COALESCE(NULLIF(pi.project_id, ''), th.project_id, ''),
			       pi.message_id, COALESCE(m.text, ''), COALESCE(pi.starred_by, ''),
			       COALESCE(pi.reuse_count, 0), COALESCE(pi.success_count, 0),
			       th.visibility, th.creator_id
			FROM prompt_item pi
			INNER JOIN message m ON m.id = pi.message_id
			INNER JOIN thread th ON th.id = m.thread_id
			WHERE pi.id = ? AND COALESCE(pi.message_id, '') <> ''`, promptItemID).
			Scan(&id, &pID, &msgID, &text, &starredBy, &reuseCount, &successCount, &vis, &creatorID)
		if errors.Is(qerr, sql.ErrNoRows) {
			return newError(ErrNotFound, fmt.Sprintf("prompt item %q not found", promptItemID), qerr)
		}
		if qerr != nil {
			return fmt.Errorf("library: load starred prompt %s: %w", promptItemID, qerr)
		}
		// D2 private-thread hard check FIRST!
		if strings.EqualFold(vis, "private") && creatorID != actor.MemberID {
			return newError(ErrPrivateThread, "private thread prompts are creator-only for every role", nil)
		}
		if strings.EqualFold(vis, "shared") && pID != "" {
			if err := s.requireProjectRead(ctx, actor, pID); err != nil {
				return err
			}
		}
		var stars []string
		if starredBy != "" {
			stars = []string{starredBy}
		}
		item = PromptItem{
			ID:           id,
			ProjectID:    pID,
			MessageID:    msgID,
			Text:         text,
			StarredBy:    stars,
			ReuseCount:   reuseCount,
			SuccessCount: successCount,
		}
		return nil
	})
	return item, err
}

func (s *Service) lookupThreadMeta(ctx context.Context, threadID string) (visibility, creatorID, projectID string, err error) {
	err = s.store.Read(ctx, func(r *store.Reader) error {
		qerr := r.QueryRowContext(ctx, `
			SELECT visibility, creator_id, COALESCE(project_id, '')
			FROM thread WHERE id = ?`, threadID).Scan(&visibility, &creatorID, &projectID)
		if errors.Is(qerr, sql.ErrNoRows) {
			return newError(ErrNotFound, fmt.Sprintf("thread %q not found", threadID), qerr)
		}
		return qerr
	})
	return visibility, creatorID, projectID, err
}

func (s *Service) projectBelongsToOrgSQL(ctx context.Context, r *store.Reader, projectID, orgID string) bool {
	var found string
	if err := r.QueryRowContext(ctx, `SELECT org_id FROM project WHERE id = ?`, projectID).Scan(&found); err != nil {
		return false
	}
	return found == orgID
}

func (s *Service) requireActiveActor(ctx context.Context, memberID string) (policy.Actor, error) {
	memberID = strings.TrimSpace(memberID)
	if memberID == "" {
		return policy.Actor{}, newError(ErrUnauthenticated, "actor_id is required", nil)
	}
	if s.deps.Policy == nil {
		return policy.Actor{MemberID: memberID, Status: policy.MemberStatusActive}, nil
	}
	actor, err := s.deps.Policy.LoadActor(ctx, memberID)
	if err != nil {
		return policy.Actor{}, fmt.Errorf("library: load actor %s: %w", memberID, err)
	}
	if actor.EffectiveStatus() == policy.MemberStatusDeactivated {
		return policy.Actor{}, newError(ErrMemberDeactivated, "member account is deactivated", nil)
	}
	if actor.EffectiveStatus() != policy.MemberStatusActive {
		return policy.Actor{}, newError(ErrRoleDenied, fmt.Sprintf("member status %q is not active", actor.EffectiveStatus()), nil)
	}
	return actor, nil
}

func (s *Service) requireProjectRead(ctx context.Context, actor policy.Actor, projectID string) error {
	if s.deps.Policy == nil || projectID == "" {
		return nil
	}
	dec := s.deps.Policy.Evaluate(ctx, policy.Request{
		Actors: []policy.Actor{actor},
		Action: "thread.ask_shared",
		Target: policy.Target{
			Kind:             "project",
			ID:               projectID,
			ProjectID:        projectID,
			ThreadVisibility: "shared",
			Scope:            "project:" + projectID,
		},
	})
	if dec.Allowed || dec.Effect == policy.EffectReadOnly || dec.Effect == policy.EffectMetadataOnly {
		return nil
	}
	return policyDecisionToError(dec)
}

func (s *Service) authorizeTemplateRead(ctx context.Context, actor policy.Actor, scopeKind, scopeID string) error {
	if scopeKind == ScopeKindProject {
		return s.requireProjectRead(ctx, actor, scopeID)
	}
	// Org-scoped templates are readable by any active member.
	return nil
}

func (s *Service) authorizeTemplateWrite(ctx context.Context, actor policy.Actor, kind, scopeKind, scopeID string) error {
	if s.deps.Policy == nil {
		return nil
	}
	if scopeKind == ScopeKindOrg {
		if ok, err := s.deps.Policy.Allow(ctx, actor.MemberID, "hub.operate", identity.ScopeAll); err == nil && ok {
			return nil
		}
		if ok, err := s.deps.Policy.Allow(ctx, actor.MemberID, "project.members", identity.ScopeAll); err == nil && ok {
			return nil
		}
		return newError(ErrRoleDenied, "org-scoped templates require admin or hub lead role", nil)
	}
	// Project-scoped templates: workflow templates require automation.manage (builder+);
	// prompt templates allow builder+ or any active project member.
	if kind == TemplateKindWorkflow {
		if ok, err := s.deps.Policy.Allow(ctx, actor.MemberID, "automation.manage", "project:"+scopeID); err == nil && ok {
			return nil
		}
		if ok, err := s.deps.Policy.Allow(ctx, actor.MemberID, "hub.operate", identity.ScopeAll); err == nil && ok {
			return nil
		}
		return newError(ErrRoleDenied, fmt.Sprintf("workflow templates require automation.manage in project:%s", scopeID), nil)
	}
	if err := s.requireProjectRead(ctx, actor, scopeID); err != nil {
		return err
	}
	return nil
}

func (s *Service) recordAuditTx(ctx context.Context, w *store.Writer, ev AuditEvent) error {
	if s.audit == nil {
		return nil
	}
	if txSink, ok := s.audit.(TxAuditSink); ok {
		return txSink.RecordTx(ctx, w, ev)
	}
	w.AfterCommit(func() {
		_ = s.audit.Record(context.Background(), ev)
	})
	return nil
}

func (s *Service) newPrefixedULID(prefix string) string {
	id, err := ulid.New(ulid.Timestamp(s.now().UTC()), rand.Reader)
	if err != nil {
		return prefix + ulid.Make().String()
	}
	return prefix + id.String()
}

func validateWorkflowBody(body string) error {
	var raw map[string]any
	if err := json.Unmarshal([]byte(body), &raw); err != nil {
		return newError(ErrInvalidArgument, fmt.Sprintf("workflow template body must be valid JSON: %v", err), err)
	}
	if _, hasSteps := raw["steps"]; !hasSteps {
		return newError(ErrInvalidArgument, "workflow template JSON must contain a `steps` array", nil)
	}
	return nil
}

func extractTemplateVariables(body string) []string {
	matches := reTemplateVar.FindAllStringSubmatch(body, -1)
	if len(matches) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(matches))
	var out []string
	for _, m := range matches {
		name := strings.TrimSpace(m[1])
		if name == "" {
			continue
		}
		if _, ok := seen[name]; !ok {
			seen[name] = struct{}{}
			out = append(out, name)
		}
	}
	slices.Sort(out)
	return out
}

func renderAndValidateVariables(body string, vars map[string]string) (string, error) {
	required := extractTemplateVariables(body)
	var missing []string
	for _, name := range required {
		if _, ok := vars[name]; !ok {
			missing = append(missing, name)
		}
	}
	if len(missing) > 0 {
		return "", newError(ErrInvalidArgument, fmt.Sprintf("missing template variable(s): %s", strings.Join(missing, ", ")), nil)
	}
	return reTemplateVar.ReplaceAllStringFunc(body, func(match string) string {
		sub := reTemplateVar.FindStringSubmatch(match)
		if len(sub) < 2 {
			return match
		}
		if val, ok := vars[strings.TrimSpace(sub[1])]; ok {
			return val
		}
		return match
	}), nil
}

func hasAllTags(have, want []string) bool {
	if len(want) == 0 {
		return true
	}
	set := make(map[string]struct{}, len(have))
	for _, t := range have {
		set[strings.ToLower(t)] = struct{}{}
	}
	for _, w := range want {
		if _, ok := set[strings.ToLower(w)]; !ok {
			return false
		}
	}
	return true
}

func templateMatchesQuery(env templateEnvelope, q string) bool {
	if strings.Contains(strings.ToLower(env.Name), q) ||
		strings.Contains(strings.ToLower(env.Description), q) ||
		strings.Contains(strings.ToLower(env.Body), q) {
		return true
	}
	for _, t := range env.Tags {
		if strings.Contains(strings.ToLower(t), q) {
			return true
		}
	}
	return false
}

func prependUniqueCapped(list []string, val string, maxLen int) []string {
	out := make([]string, 0, min(len(list)+1, maxLen))
	out = append(out, val)
	for _, item := range list {
		if item == val || item == "" {
			continue
		}
		out = append(out, item)
		if len(out) >= maxLen {
			break
		}
	}
	return out
}

func encodeOffsetToken(offset int) string {
	return base64.RawURLEncoding.EncodeToString([]byte(strconv.Itoa(offset)))
}

func decodeOffsetToken(token string) int {
	token = strings.TrimSpace(token)
	if token == "" {
		return 0
	}
	b, err := base64.RawURLEncoding.DecodeString(token)
	if err != nil {
		return 0
	}
	n, err := strconv.Atoi(string(b))
	if err != nil || n < 0 {
		return 0
	}
	return n
}

func defaultAgentProfiles() []AgentProfile {
	return []AgentProfile{
		{
			ID:          "hermes:coordinator",
			Name:        "Hermes Coordinator",
			Backend:     "hermes",
			Role:        "coordinator",
			Description: "Default planning, collaboration, and Work Order orchestration engine.",
			Available:   true,
		},
		{
			ID:          "hermes:coder",
			Name:        "Hermes Coder",
			Backend:     "hermes",
			Role:        "coder",
			Description: "Executes Work Orders inside thread worktrees and runs tests via buildq.",
			Available:   true,
		},
		{
			ID:          "hermes:reporter",
			Name:        "Hermes Reporter",
			Backend:     "hermes",
			Role:        "reporter",
			Description: "Control-plane read-only summaries, daily reports, and P8 meeting-notes proposals.",
			Available:   true,
		},
		{
			ID:          "claude_code:coder",
			Name:        "Claude Code",
			Backend:     "claude_code",
			Role:        "coder",
			Description: "Anthropic Claude Code coding executor behind guildd.",
			Available:   true,
		},
		{
			ID:          "codex:coder",
			Name:        "Codex",
			Backend:     "codex",
			Role:        "coder",
			Description: "OpenAI Codex app-server coding executor behind guildd.",
			Available:   true,
		},
	}
}

func defaultSkills() []Skill {
	return []Skill{
		{
			ID:          "skill_work_order_planning",
			Name:        "Work Order Planning",
			Description: "Decomposes product tasks into structured Hermes Kanban Work Orders.",
			Source:      "builtin",
		},
		{
			ID:          "skill_code_review",
			Name:        "Code Review & Non-Author Check",
			Description: "Reviews diffs, test coverage, and security invariants prior to PR merge.",
			Source:      "builtin",
		},
		{
			ID:          "skill_meeting_notes_p8",
			Name:        "Meeting Notes to Proposals (P8)",
			Description: "Extracts pending backlog and action proposals from Feishu meeting minutes.",
			Source:      "builtin",
		},
		{
			ID:          "skill_release_checklist",
			Name:        "Release Readiness Verification",
			Description: "Verifies build queue green status, signing pin, and changelog entries.",
			Source:      "builtin",
		},
	}
}
