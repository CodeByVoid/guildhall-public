package members

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/oklog/ulid/v2"
	"google.golang.org/protobuf/proto"

	v1 "github.com/CodeByVoid/guildhall/backend/gen/guildhall/v1"
	"github.com/CodeByVoid/guildhall/backend/internal/identity"
	"github.com/CodeByVoid/guildhall/backend/internal/store"
)

const (
	// DefaultContactsCacheTTL is the Feishu contact candidate search cache TTL (WP-181 step 2).
	DefaultContactsCacheTTL = 60 * time.Second
	// DefaultOwnershipTransferTTL is the 24-hour acceptance window for ownership transfers (R29, WP-181 step 6).
	DefaultOwnershipTransferTTL = 24 * time.Hour
	// DefaultInviteResendInterval is the C25 minimum wait between invite resends per member.
	DefaultInviteResendInterval = 60 * time.Minute
	// DefaultListPageSize is the default ListMembers page size.
	DefaultListPageSize = 50
	// MaxListPageSize caps ListMembers page size.
	MaxListPageSize = 200
)

// Config configures the members Service. Zero values select WP-181 / Master Plan C7 defaults.
type Config struct {
	ContactsCacheTTL     time.Duration
	OwnershipTransferTTL time.Duration
	InviteResendInterval time.Duration
	DeepLinks            DeepLinkConfig
}

func (c Config) withDefaults() Config {
	if c.ContactsCacheTTL <= 0 {
		c.ContactsCacheTTL = DefaultContactsCacheTTL
	}
	if c.OwnershipTransferTTL <= 0 {
		c.OwnershipTransferTTL = DefaultOwnershipTransferTTL
	}
	if c.InviteResendInterval <= 0 {
		c.InviteResendInterval = DefaultInviteResendInterval
	}
	return c
}

// Deps holds injected ports for Service. Optional ports default to safe no-ops.
type Deps struct {
	Contacts ContactsSearcher
	Cards    CardSender
	Outbox   OutboxPlanner
	Stream   StreamDisconnector
	Messages MessageStopper
	Turns    TurnStopper
	Jobs     JobCanceller
	Handover HandoverStarter
	Audit    AuditSink
	Logger   *slog.Logger
	Now      func() time.Time
}

type cachedContactSearch struct {
	contacts  []FeishuContact
	expiresAt time.Time
}

type inviteDeliveryState struct {
	lastSent  time.Time
	messageID string
}

// Service implements WP-181 member provisioning, listing with cached Feishu candidate search,
// updates, deactivation with immediate revocation & handover initiation, reactivation, and
// 24-hour hub ownership transfer.
type Service struct {
	store    *store.Store
	identity *identity.Service
	cfg      Config
	deps     Deps
	now      func() time.Time

	cacheMu       sync.Mutex
	contactsCache map[string]cachedContactSearch

	inviteMu    sync.Mutex
	inviteState map[string]inviteDeliveryState
}

// New constructs a members Service wired to store and identity.Service.
func New(st *store.Store, idSvc *identity.Service, cfg Config, deps Deps) (*Service, error) {
	if st == nil {
		return nil, errors.New("members: store is required")
	}
	if idSvc == nil {
		return nil, errors.New("members: identity service is required")
	}
	if deps.Audit == nil {
		deps.Audit = nopAuditSink{}
	}
	if deps.Stream == nil {
		deps.Stream = nopStreamDisconnector{}
	}
	if deps.Messages == nil {
		deps.Messages = nopMessageStopper{}
	}
	if deps.Turns == nil {
		deps.Turns = nopTurnStopper{}
	}
	if deps.Jobs == nil {
		deps.Jobs = nopJobCanceller{}
	}
	if deps.Logger == nil {
		deps.Logger = slog.New(slog.DiscardHandler)
	}
	now := deps.Now
	if now == nil {
		now = time.Now
	}
	return &Service{
		store:         st,
		identity:      idSvc,
		cfg:           cfg.withDefaults(),
		deps:          deps,
		now:           now,
		contactsCache: make(map[string]cachedContactSearch),
		inviteState:   make(map[string]inviteDeliveryState),
	}, nil
}

// ListMembersInput specifies AdminService.ListMembers filters and optional Feishu candidate search.
type ListMembersInput struct {
	ActorID                 string
	States                  []string // invited | active | deactivated
	Query                   string
	FeishuQuery             string // optional explicit Feishu candidate query (WP-181 step 2)
	Role                    identity.Role
	ProjectID               string
	DepartmentID            string
	IncludeFeishuCandidates bool
	PageToken               string
	PageSize                int
}

// ListMembersResult holds matching members, optional not-yet-provisioned Feishu candidates, and
// pagination cursor.
type ListMembersResult struct {
	Members          []identity.Member
	FeishuCandidates []FeishuContact
	NextPageToken    string
}

// ListMembers lists hub members filtered by status, query, role, project, and department, and
// optionally returns matching not-yet-provisioned Feishu directory users as candidates (cached 60 s).
// Visibility:
//   - admin / super_admin: all members + Feishu candidates.
//   - lead / dept_lead: read-only view of members in their projects (and self); no Feishu candidates.
//   - regular member: own row only; no Feishu candidates.
func (s *Service) ListMembers(ctx context.Context, in ListMembersInput) (ListMembersResult, error) {
	if strings.TrimSpace(in.ActorID) == "" {
		return ListMembersResult{}, newError(ErrUnauthenticated, "actor_id is required", nil)
	}
	for _, st := range in.States {
		if st != "invited" && st != "active" && st != "deactivated" {
			return ListMembersResult{}, newError(ErrInvalidArgument, fmt.Sprintf("invalid member status filter %q", st), nil)
		}
	}
	if in.Role != "" && !identity.ValidRole(in.Role) {
		return ListMembersResult{}, newError(ErrInvalidArgument, fmt.Sprintf("invalid role filter %q", in.Role), nil)
	}

	wantCandidates := in.IncludeFeishuCandidates || strings.TrimSpace(in.FeishuQuery) != ""
	feishuQuery := strings.TrimSpace(in.FeishuQuery)
	if feishuQuery == "" {
		feishuQuery = strings.TrimSpace(in.Query)
	}

	nowMs := s.now().UTC().UnixMilli()
	actorStatus, isAdmin, _, actorGrants, err := s.loadActorAuthority(ctx, in.ActorID, nowMs)
	if err != nil {
		return ListMembersResult{}, err
	}
	if actorStatus != "active" {
		return ListMembersResult{}, newError(ErrMemberDeactivated, "caller account is not active", nil)
	}
	if wantCandidates && !isAdmin {
		return ListMembersResult{}, newError(ErrRoleDenied, "searching Feishu candidates requires admin or super_admin", nil)
	}

	var allowedProjects map[string]struct{}
	if !isAdmin {
		allowedProjects, err = s.collectLedProjects(ctx, actorGrants)
		if err != nil {
			return ListMembersResult{}, err
		}
	}

	pageSize := in.PageSize
	if pageSize <= 0 {
		pageSize = DefaultListPageSize
	}
	if pageSize > MaxListPageSize {
		pageSize = MaxListPageSize
	}
	offset := 0
	if pt := strings.TrimSpace(in.PageToken); pt != "" {
		n, perr := strconv.Atoi(pt)
		if perr != nil || n < 0 {
			return ListMembersResult{}, newError(ErrInvalidArgument, "invalid page_token", perr)
		}
		offset = n
	}

	var (
		allMembers        []identity.Member
		existingByOpenID  = make(map[string]struct{})
		existingByUnionID = make(map[string]struct{})
	)
	err = s.store.Read(ctx, func(r *store.Reader) error {
		rows, err := r.QueryContext(ctx, `SELECT id, feishu_open_id, COALESCE(feishu_union_id, '') FROM member ORDER BY LOWER(name) ASC, id ASC`)
		if err != nil {
			return fmt.Errorf("list members: %w", err)
		}
		var ids []string
		for rows.Next() {
			var id, openID, unionID string
			if err := rows.Scan(&id, &openID, &unionID); err != nil {
				_ = rows.Close()
				return err
			}
			ids = append(ids, id)
			if openID != "" {
				existingByOpenID[openID] = struct{}{}
			}
			if unionID != "" {
				existingByUnionID[unionID] = struct{}{}
			}
		}
		if err := rows.Close(); err != nil {
			return err
		}
		if err := rows.Err(); err != nil {
			return err
		}

		for _, id := range ids {
			m, err := loadMemberTx(ctx, r, id, nowMs)
			if err != nil {
				return err
			}
			allMembers = append(allMembers, m)
		}
		return nil
	})
	if err != nil {
		return ListMembersResult{}, fmt.Errorf("members: list: %w", err)
	}

	qLower := strings.ToLower(strings.TrimSpace(in.Query))
	projectFilter := strings.TrimSpace(in.ProjectID)
	deptFilter := strings.TrimSpace(in.DepartmentID)
	stateSet := make(map[string]struct{}, len(in.States))
	for _, st := range in.States {
		stateSet[st] = struct{}{}
	}

	filtered := make([]identity.Member, 0, len(allMembers))
	for _, m := range allMembers {
		if !isAdmin {
			if m.ID != in.ActorID && !memberSharesAnyProject(m, allowedProjects) {
				continue
			}
		}
		if len(stateSet) > 0 {
			if _, ok := stateSet[m.Status]; !ok {
				continue
			}
		}
		if deptFilter != "" && m.DepartmentID != deptFilter {
			continue
		}
		if projectFilter != "" && !slices.Contains(m.ProjectIDs, projectFilter) {
			continue
		}
		if in.Role != "" && !memberHasRole(m, in.Role) {
			continue
		}
		if qLower != "" && !memberMatchesQuery(m, qLower) {
			continue
		}
		filtered = append(filtered, m)
	}

	var page []identity.Member
	nextToken := ""
	if offset < len(filtered) {
		end := min(offset+pageSize, len(filtered))
		page = filtered[offset:end]
		if end < len(filtered) {
			nextToken = strconv.Itoa(end)
		}
	}

	var candidates []FeishuContact
	if wantCandidates && s.deps.Contacts != nil {
		rawContacts, cerr := s.searchContactsCached(ctx, in.ActorID, feishuQuery)
		if cerr != nil {
			return ListMembersResult{}, cerr
		}
		candidates = make([]FeishuContact, 0, len(rawContacts))
		for _, c := range rawContacts {
			if c.OpenID != "" {
				if _, exists := existingByOpenID[c.OpenID]; exists {
					continue
				}
			}
			if c.UnionID != "" {
				if _, exists := existingByUnionID[c.UnionID]; exists {
					continue
				}
			}
			candidates = append(candidates, c)
		}
	}

	return ListMembersResult{
		Members:          page,
		FeishuCandidates: candidates,
		NextPageToken:    nextToken,
	}, nil
}

func (s *Service) searchContactsCached(ctx context.Context, actorID, query string) ([]FeishuContact, error) {
	key := strings.ToLower(strings.TrimSpace(query))
	now := s.now().UTC()

	s.cacheMu.Lock()
	if entry, ok := s.contactsCache[key]; ok && now.Before(entry.expiresAt) {
		cached := append([]FeishuContact(nil), entry.contacts...)
		s.cacheMu.Unlock()
		return cached, nil
	}
	s.cacheMu.Unlock()

	contacts, err := s.deps.Contacts.SearchContacts(ctx, actorID, query)
	if err != nil {
		return nil, err
	}

	s.cacheMu.Lock()
	// Prune expired entries opportunistically so cache stays bounded.
	for k, v := range s.contactsCache {
		if !now.Before(v.expiresAt) {
			delete(s.contactsCache, k)
		}
	}
	s.contactsCache[key] = cachedContactSearch{
		contacts:  append([]FeishuContact(nil), contacts...),
		expiresAt: now.Add(s.cfg.ContactsCacheTTL),
	}
	s.cacheMu.Unlock()
	return contacts, nil
}

// RoleGrantSpec specifies an initial role grant requested during ProvisionMember.
type RoleGrantSpec struct {
	Role      identity.Role
	Scope     string
	ExpiresAt *int64
}

// ProvisionMemberInput specifies AdminService.ProvisionMember (WP-181 step 2).
type ProvisionMemberInput struct {
	ActorID       string
	ClientKind    identity.ClientKind
	FeishuOpenID  string
	FeishuUnionID string
	Name          string
	Email         string
	DepartmentID  string
	Language      string // optional; normalized to "en" or "zh-Hans" (R22)
	Roles         []RoleGrantSpec
	ProjectIDs    []string
	SendInvite    *bool // nil defaults to true
}

// ProvisionMemberResult is returned by ProvisionMember. Created is false on an idempotent repeat
// for an already-provisioned Feishu user.
type ProvisionMemberResult struct {
	Member          identity.Member
	Created         bool
	InviteMessageID string
}

// ProvisionMember creates a new `invited` member (with `feishu_open_id`, `feishu_union_id`,
// `provisioned_by`, `department_id`, base `member` grant, validated V6-1 initial roles, and default
// projects), sends the bilingual Feishu invite card (`member.invite.card`), emits `member.provisioned`,
// and writes the audit row. Provisioning the same Feishu user twice is idempotent and returns the
// existing member without duplicating rows or cards (WP-181 step 2).
func (s *Service) ProvisionMember(ctx context.Context, in ProvisionMemberInput) (ProvisionMemberResult, error) {
	if strings.TrimSpace(in.ActorID) == "" {
		return ProvisionMemberResult{}, newError(ErrUnauthenticated, "actor_id is required", nil)
	}
	if isMobileOrH5Client(in.ClientKind) {
		err := newError(ErrDesktopRequired, "provisioning a member requires a desktop client", nil)
		s.auditRefusal(ctx, "member.provision_refused", in.ActorID, strings.TrimSpace(in.FeishuOpenID), err)
		return ProvisionMemberResult{}, err
	}

	openID := strings.TrimSpace(in.FeishuOpenID)
	unionID := strings.TrimSpace(in.FeishuUnionID)
	name := strings.TrimSpace(in.Name)
	email := strings.TrimSpace(in.Email)
	deptID := strings.TrimSpace(in.DepartmentID)
	if openID == "" {
		return ProvisionMemberResult{}, newError(ErrInvalidArgument, "feishu_open_id is required", nil)
	}

	lang := "zh-Hans"
	if strings.TrimSpace(in.Language) != "" {
		var lerr error
		lang, lerr = normalizeMemberLanguage(in.Language)
		if lerr != nil {
			return ProvisionMemberResult{}, lerr
		}
	}

	nowMs := s.now().UTC().UnixMilli()
	actorStatus, isAdmin, _, _, err := s.loadActorAuthority(ctx, in.ActorID, nowMs)
	if err != nil {
		return ProvisionMemberResult{}, err
	}
	if actorStatus != "active" {
		err := newError(ErrMemberDeactivated, "caller account is not active", nil)
		s.auditRefusal(ctx, "member.provision_refused", in.ActorID, openID, err)
		return ProvisionMemberResult{}, err
	}
	if !isAdmin {
		err := newError(ErrRoleDenied, "provisioning a member requires admin or super_admin", nil)
		s.auditRefusal(ctx, "member.provision_refused", in.ActorID, openID, err)
		return ProvisionMemberResult{}, err
	}

	// Fast idempotency check before validating extra roles/name so repeating ProvisionMember on an
	// already-provisioned Feishu user returns the existing member cleanly (WP-181 step 2).
	var existing *identity.Member
	if err := s.store.Read(ctx, func(r *store.Reader) error {
		m, found, err := lookupMemberByFeishuTx(ctx, r, openID, unionID, nowMs)
		if err != nil {
			return err
		}
		if found {
			existing = &m
		}
		return nil
	}); err != nil {
		return ProvisionMemberResult{}, fmt.Errorf("members: check existing member: %w", err)
	}
	if existing != nil {
		return ProvisionMemberResult{Member: *existing, Created: false}, nil
	}

	if name == "" {
		return ProvisionMemberResult{}, newError(ErrInvalidArgument, "name is required", nil)
	}

	// Validate all requested default roles against V6-1 grant hierarchy (R29, R30).
	extraRoles := make([]RoleGrantSpec, 0, len(in.Roles))
	seenRoles := make(map[string]struct{}, len(in.Roles))
	for _, rg := range in.Roles {
		scope := strings.TrimSpace(rg.Scope)
		if rg.Role == identity.RoleMember && (scope == "" || scope == identity.ScopeAll) {
			continue // base member role is always granted automatically
		}
		if rg.Role == identity.RoleSuperAdmin {
			err := newError(ErrGrantNotAllowed, "super_admin requires two-person GrantRole after provisioning", nil)
			s.auditRefusal(ctx, "member.provision_refused", in.ActorID, openID, err)
			return ProvisionMemberResult{}, err
		}
		if rg.ExpiresAt != nil && *rg.ExpiresAt <= nowMs {
			return ProvisionMemberResult{}, newError(ErrInvalidArgument, "role expires_at must be in the future", nil)
		}
		if err := s.identity.CheckGrantAuthority(ctx, in.ActorID, rg.Role, scope); err != nil {
			s.auditRefusal(ctx, "member.provision_refused", in.ActorID, openID, err)
			return ProvisionMemberResult{}, err
		}
		rk := string(rg.Role) + "|" + scope
		if _, dup := seenRoles[rk]; dup {
			continue
		}
		seenRoles[rk] = struct{}{}
		extraRoles = append(extraRoles, RoleGrantSpec{
			Role:      rg.Role,
			Scope:     scope,
			ExpiresAt: rg.ExpiresAt,
		})
	}

	// Deduplicate project_ids and include any project:<id> referenced by initial roles.
	projSet := make(map[string]struct{}, len(in.ProjectIDs)+len(extraRoles))
	projectIDs := make([]string, 0, len(in.ProjectIDs))
	addProject := func(pid string) {
		pid = strings.TrimSpace(pid)
		if pid == "" {
			return
		}
		if _, dup := projSet[pid]; dup {
			return
		}
		projSet[pid] = struct{}{}
		projectIDs = append(projectIDs, pid)
	}
	for _, pid := range in.ProjectIDs {
		addProject(pid)
	}
	for _, rg := range extraRoles {
		if pid, ok := strings.CutPrefix(rg.Scope, "project:"); ok {
			addProject(pid)
		}
	}

	sendInvite := in.SendInvite == nil || *in.SendInvite
	memID := "mem_" + ulid.Make().String()

	var (
		actorName    string
		ownerID      string
		created      bool
		resultMember identity.Member
		inviteCard   map[string]any
		grantedRM    bool
	)

	err = s.store.Tx(ctx, func(w *store.Writer) error {
		// Re-check inside writer tx for race-free idempotency.
		if m, found, err := lookupMemberByFeishuTx(ctx, w, openID, unionID, nowMs); err != nil {
			return err
		} else if found {
			resultMember = m
			created = false
			return nil
		}

		if err := w.QueryRowContext(ctx, `SELECT name FROM member WHERE id = ?`, in.ActorID).Scan(&actorName); err != nil {
			return fmt.Errorf("read actor name: %w", err)
		}
		if err := w.QueryRowContext(ctx, `SELECT member_id FROM hub_owner WHERE id = 1`).Scan(&ownerID); err != nil && !errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("read hub_owner: %w", err)
		}

		if _, err := w.ExecContext(ctx, `
			INSERT INTO member (
				id, feishu_open_id, feishu_union_id, name, language, git_email,
				status, provisioned_by, provisioned_at, department_id, crash_reports, version
			) VALUES (?, ?, ?, ?, ?, ?, 'invited', ?, ?, ?, 1, 1)`,
			memID, openID, nullStr(unionID), name, lang, nullStr(email),
			in.ActorID, nowMs, nullStr(deptID)); err != nil {
			return fmt.Errorf("insert member: %w", err)
		}

		if _, err := w.ExecContext(ctx, `
			INSERT INTO role_grant (member_id, role, scope, granted_by, at, reason)
			VALUES (?, 'member', 'all', ?, ?, 'base member role')`,
			memID, in.ActorID, nowMs); err != nil {
			return fmt.Errorf("insert base role_grant: %w", err)
		}

		for _, rg := range extraRoles {
			var expVal any
			if rg.ExpiresAt != nil {
				expVal = *rg.ExpiresAt
			}
			if _, err := w.ExecContext(ctx, `
				INSERT INTO role_grant (member_id, role, scope, granted_by, at, expires_at, reason)
				VALUES (?, ?, ?, ?, ?, ?, 'provisioned default role')`,
				memID, string(rg.Role), rg.Scope, in.ActorID, nowMs, expVal); err != nil {
				return fmt.Errorf("insert role_grant %s/%s: %w", rg.Role, rg.Scope, err)
			}
			grantObj := identity.RoleGrant{
				MemberID:  memID,
				Role:      rg.Role,
				Scope:     rg.Scope,
				GrantedBy: in.ActorID,
				GrantedAt: nowMs,
				ExpiresAt: rg.ExpiresAt,
				Reason:    "provisioned default role",
				GrantID:   identity.FormatGrantID(memID, rg.Role, rg.Scope),
			}
			if err := appendRoleEventTx(ctx, w, "role.granted", grantObj, in.ActorID); err != nil {
				return err
			}
			if rg.Role == identity.RoleReleaseManager {
				grantedRM = true
			}
		}

		for _, pid := range projectIDs {
			if _, err := w.ExecContext(ctx,
				`INSERT OR IGNORE INTO project_member (project_id, member_id) VALUES (?, ?)`,
				pid, memID); err != nil {
				return fmt.Errorf("insert project_member %s: %w", pid, err)
			}
		}

		loaded, err := loadMemberTx(ctx, w, memID, nowMs)
		if err != nil {
			return err
		}
		if err := appendMemberEventTx(ctx, w, "member.provisioned", loaded, in.ActorID); err != nil {
			return err
		}

		if sendInvite {
			roleLabels := make([]string, 0, len(loaded.Roles))
			for _, g := range loaded.Roles {
				if g.Scope == identity.ScopeAll {
					roleLabels = append(roleLabels, string(g.Role))
				} else {
					roleLabels = append(roleLabels, fmt.Sprintf("%s (%s)", g.Role, g.Scope))
				}
			}
			inviteCard = BuildInviteCard(lang, s.cfg.DeepLinks, InviteCardData{
				AdminName: actorName,
				Roles:     roleLabels,
				Projects:  projectIDs,
			})
			if s.deps.Outbox != nil {
				if err := s.deps.Outbox.PlanNoticeCard(
					ctx, w, "member_invite", memID, in.ActorID, openID, lang, inviteCard, "member_invite:"+memID,
				); err != nil {
					return fmt.Errorf("plan invite card outbox intent: %w", err)
				}
			}
		}

		resultMember = loaded
		created = true
		return nil
	})
	if err != nil {
		return ProvisionMemberResult{}, err
	}
	if !created {
		return ProvisionMemberResult{Member: resultMember, Created: false}, nil
	}

	s.identity.NotifyMemberProvisioned(memID, "invited")

	var inviteMsgID string
	if sendInvite && s.deps.Cards != nil && s.deps.Outbox == nil && inviteCard != nil {
		msgID, sendErr := s.deps.Cards.SendCard(ctx, openID, lang, inviteCard, "inv_"+memID)
		if sendErr != nil {
			s.deps.Logger.Warn("members: failed to send Feishu invite card", "member_id", memID, "err", sendErr)
		} else {
			inviteMsgID = msgID
			s.inviteMu.Lock()
			s.inviteState[memID] = inviteDeliveryState{
				lastSent:  s.now().UTC(),
				messageID: msgID,
			}
			s.inviteMu.Unlock()
		}
	}

	roleDetails := make([]string, 0, len(extraRoles)+1)
	roleDetails = append(roleDetails, "member:all")
	for _, rg := range extraRoles {
		roleDetails = append(roleDetails, string(rg.Role)+":"+rg.Scope)
		_ = s.deps.Audit.Record(ctx, AuditEvent{
			Action: "role.granted",
			Actor:  in.ActorID,
			Target: memID,
			Detail: map[string]any{
				"role":   string(rg.Role),
				"scope":  rg.Scope,
				"reason": "provisioned default role",
			},
		})
	}
	_ = s.deps.Audit.Record(ctx, AuditEvent{
		Action: "member.provisioned",
		Actor:  in.ActorID,
		Target: memID,
		Detail: map[string]any{
			"feishu_open_id":  openID,
			"feishu_union_id": unionID,
			"name":            name,
			"department_id":   deptID,
			"language":        lang,
			"roles":           roleDetails,
			"project_ids":     projectIDs,
			"send_invite":     sendInvite,
			"status":          "invited",
		},
	})
	if grantedRM && ownerID != "" {
		s.identity.NotifyRoleChange(ctx, identity.RoleNotice{
			Event:       "role.granted",
			RecipientID: ownerID,
			MemberID:    memID,
			Role:        identity.RoleReleaseManager,
			Scope:       identity.ScopeAll,
			ActorID:     in.ActorID,
			Reason:      "provisioned default role",
		})
	}

	return ProvisionMemberResult{
		Member:          resultMember,
		Created:         true,
		InviteMessageID: inviteMsgID,
	}, nil
}

// ResendInvite re-sends the bilingual invite card for an `invited` member, enforcing the 60-minute
// minimum resend interval (C25) and updating the prior card in place to "Invite resent" (Dev Plan §13).
func (s *Service) ResendInvite(ctx context.Context, actorID, memberID string, clientKind identity.ClientKind) (string, error) {
	if strings.TrimSpace(actorID) == "" {
		return "", newError(ErrUnauthenticated, "actor_id is required", nil)
	}
	if strings.TrimSpace(memberID) == "" {
		return "", newError(ErrInvalidArgument, "member_id is required", nil)
	}
	if isMobileOrH5Client(clientKind) {
		return "", newError(ErrDesktopRequired, "resending an invite requires a desktop client", nil)
	}
	now := s.now().UTC()
	nowMs := now.UnixMilli()
	actorStatus, isAdmin, _, _, err := s.loadActorAuthority(ctx, actorID, nowMs)
	if err != nil {
		return "", err
	}
	if actorStatus != "active" {
		return "", newError(ErrMemberDeactivated, "caller account is not active", nil)
	}
	if !isAdmin {
		return "", newError(ErrRoleDenied, "resending an invite requires admin or super_admin", nil)
	}

	var (
		target    identity.Member
		actorName string
	)
	if err := s.store.Read(ctx, func(r *store.Reader) error {
		var err error
		target, err = loadMemberTx(ctx, r, memberID, nowMs)
		if err != nil {
			return err
		}
		return r.QueryRowContext(ctx, `SELECT name FROM member WHERE id = ?`, actorID).Scan(&actorName)
	}); err != nil {
		return "", err
	}
	if target.Status != "invited" {
		return "", newError(ErrInvalidArgument, fmt.Sprintf("member %s is %s, not invited", memberID, target.Status), nil)
	}

	s.inviteMu.Lock()
	prev := s.inviteState[memberID]
	s.inviteMu.Unlock()
	if !prev.lastSent.IsZero() && now.Sub(prev.lastSent) < s.cfg.InviteResendInterval {
		return "", newError(ErrInvalidArgument, "invite was sent recently; wait before resending", nil)
	}

	roleLabels := make([]string, 0, len(target.Roles))
	for _, g := range target.Roles {
		if g.Scope == identity.ScopeAll {
			roleLabels = append(roleLabels, string(g.Role))
		} else {
			roleLabels = append(roleLabels, fmt.Sprintf("%s (%s)", g.Role, g.Scope))
		}
	}
	newCard := BuildInviteCard(target.Language, s.cfg.DeepLinks, InviteCardData{
		AdminName: actorName,
		Roles:     roleLabels,
		Projects:  target.ProjectIDs,
	})

	var newMsgID string
	if s.deps.Cards != nil {
		if prev.messageID != "" {
			resentCard := BuildInviteCard(target.Language, s.cfg.DeepLinks, InviteCardData{Resent: true})
			_ = s.deps.Cards.UpdateCard(ctx, prev.messageID, resentCard)
		}
		var serr error
		newMsgID, serr = s.deps.Cards.SendCard(ctx, target.FeishuOpenID, target.Language, newCard, fmt.Sprintf("inv_%s_%d", memberID, nowMs))
		if serr != nil {
			return "", newError(ErrFeishuUnreachable, fmt.Sprintf("send invite card failed: %v", serr), serr)
		}
		s.inviteMu.Lock()
		s.inviteState[memberID] = inviteDeliveryState{
			lastSent:  now,
			messageID: newMsgID,
		}
		s.inviteMu.Unlock()
	}

	_ = s.deps.Audit.Record(ctx, AuditEvent{
		Action: "member.invite_resent",
		Actor:  actorID,
		Target: memberID,
		Detail: map[string]any{"feishu_open_id": target.FeishuOpenID, "message_id": newMsgID},
	})
	return newMsgID, nil
}

// UpdateMemberInput specifies AdminService.UpdateMember (WP-181 step 5).
type UpdateMemberInput struct {
	ActorID         string
	ClientKind      identity.ClientKind
	MemberID        string
	ExpectedVersion int64
	Name            *string
	DepartmentID    *string
	Language        *string
	SetProjectIDs   bool
	ProjectIDs      []string
}

// UpdateMember edits a member's display name, department, display language (R22: en / zh-Hans),
// and/or default project memberships, enforcing expected_version optimistic concurrency
// (`aborted/version_conflict`), emitting `member.updated`, and recording an audit row.
func (s *Service) UpdateMember(ctx context.Context, in UpdateMemberInput) (identity.Member, error) {
	if strings.TrimSpace(in.ActorID) == "" {
		return identity.Member{}, newError(ErrUnauthenticated, "actor_id is required", nil)
	}
	if strings.TrimSpace(in.MemberID) == "" {
		return identity.Member{}, newError(ErrInvalidArgument, "member_id is required", nil)
	}
	if isMobileOrH5Client(in.ClientKind) {
		return identity.Member{}, newError(ErrDesktopRequired, "updating a member requires a desktop client", nil)
	}

	var normName *string
	if in.Name != nil {
		trimmed := strings.TrimSpace(*in.Name)
		if trimmed == "" {
			return identity.Member{}, newError(ErrInvalidArgument, "name cannot be empty", nil)
		}
		normName = &trimmed
	}
	var normLang *string
	if in.Language != nil {
		nl, err := normalizeMemberLanguage(*in.Language)
		if err != nil {
			return identity.Member{}, err
		}
		normLang = &nl
	}
	var normDept *string
	if in.DepartmentID != nil {
		trimmed := strings.TrimSpace(*in.DepartmentID)
		normDept = &trimmed
	}
	var cleanProjects []string
	if in.SetProjectIDs {
		seen := make(map[string]struct{}, len(in.ProjectIDs))
		for _, pid := range in.ProjectIDs {
			pid = strings.TrimSpace(pid)
			if pid == "" {
				continue
			}
			if _, dup := seen[pid]; dup {
				continue
			}
			seen[pid] = struct{}{}
			cleanProjects = append(cleanProjects, pid)
		}
		slices.Sort(cleanProjects)
	}

	nowMs := s.now().UTC().UnixMilli()
	var (
		before        identity.Member
		after         identity.Member
		accessChanged bool
	)

	err := s.store.Tx(ctx, func(w *store.Writer) error {
		actorStatus, isAdmin, _, _, err := loadActorAuthorityTx(ctx, w, in.ActorID, nowMs)
		if err != nil {
			return err
		}
		if actorStatus != "active" {
			return newError(ErrMemberDeactivated, "caller account is not active", nil)
		}
		if !isAdmin {
			return newError(ErrRoleDenied, "updating a member requires admin or super_admin", nil)
		}

		cur, err := loadMemberTx(ctx, w, in.MemberID, nowMs)
		if err != nil {
			return err
		}
		if cur.Status == "deactivated" {
			return newError(ErrMemberDeactivated, "cannot edit a deactivated member before reactivating", nil)
		}
		if in.ExpectedVersion > 0 && cur.Version != in.ExpectedVersion {
			return versionConflictError(cur)
		}
		before = cur

		newName := cur.Name
		if normName != nil {
			newName = *normName
		}
		newDept := cur.DepartmentID
		if normDept != nil {
			if *normDept != cur.DepartmentID {
				accessChanged = true
			}
			newDept = *normDept
		}
		newLang := cur.Language
		if normLang != nil {
			newLang = *normLang
		}

		if _, err := w.ExecContext(ctx, `
			UPDATE member
			SET name = ?, department_id = ?, language = ?, version = version + 1
			WHERE id = ?`,
			newName, nullStr(newDept), newLang, in.MemberID); err != nil {
			return fmt.Errorf("update member %s: %w", in.MemberID, err)
		}

		if in.SetProjectIDs {
			if !slices.Equal(cur.ProjectIDs, cleanProjects) {
				accessChanged = true
			}
			if _, err := w.ExecContext(ctx, `DELETE FROM project_member WHERE member_id = ?`, in.MemberID); err != nil {
				return fmt.Errorf("clear project_member for %s: %w", in.MemberID, err)
			}
			for _, pid := range cleanProjects {
				if _, err := w.ExecContext(ctx,
					`INSERT INTO project_member (project_id, member_id) VALUES (?, ?)`,
					pid, in.MemberID); err != nil {
					return fmt.Errorf("insert project_member %s for %s: %w", pid, in.MemberID, err)
				}
			}
		}

		updated, err := loadMemberTx(ctx, w, in.MemberID, nowMs)
		if err != nil {
			return err
		}
		if err := appendMemberEventTx(ctx, w, "member.updated", updated, in.ActorID); err != nil {
			return err
		}
		after = updated
		return nil
	})
	if err != nil {
		return identity.Member{}, err
	}

	if accessChanged {
		s.identity.NotifyMemberRolesChanged(ctx, in.MemberID)
	}

	_ = s.deps.Audit.Record(ctx, AuditEvent{
		Action: "member.updated",
		Actor:  in.ActorID,
		Target: in.MemberID,
		Detail: map[string]any{
			"old_name":          before.Name,
			"new_name":          after.Name,
			"old_department_id": before.DepartmentID,
			"new_department_id": after.DepartmentID,
			"old_language":      before.Language,
			"new_language":      after.Language,
			"old_project_ids":   before.ProjectIDs,
			"new_project_ids":   after.ProjectIDs,
			"version":           after.Version,
		},
	})
	return after, nil
}

// DeactivateMemberInput specifies AdminService.DeactivateMember (WP-181 step 4).
type DeactivateMemberInput struct {
	ActorID     string
	ClientKind  identity.ClientKind
	MemberID    string
	Reason      string
	ConfirmName string
}

// DeactivateMemberResult reports the locked member, initiated handover ID, and cleanup counts.
type DeactivateMemberResult struct {
	Member          identity.Member
	HandoverID      string
	RevokedDevices  int
	StoppedMessages int
	StoppedTurns    int
	CancelledJobs   int
}

// DeactivateMember locks a member immediately, revokes all devices/tokens, closes live WebSockets,
// stops queued messages/turns/jobs (preserving history and private-thread privacy), initiates a
// handover record, emits events, and records audit rows. Refuses deactivating the hub owner
// (`owner_cannot_be_deactivated`) or oneself (`self_grant`), and enforces V6-1 role hierarchy.
func (s *Service) DeactivateMember(ctx context.Context, in DeactivateMemberInput) (DeactivateMemberResult, error) {
	in.Reason = strings.TrimSpace(in.Reason)
	in.ConfirmName = strings.TrimSpace(in.ConfirmName)
	if strings.TrimSpace(in.ActorID) == "" {
		return DeactivateMemberResult{}, newError(ErrUnauthenticated, "actor_id is required", nil)
	}
	if strings.TrimSpace(in.MemberID) == "" {
		return DeactivateMemberResult{}, newError(ErrInvalidArgument, "member_id is required", nil)
	}
	if isMobileOrH5Client(in.ClientKind) {
		err := newError(ErrDesktopRequired, "deactivating a member requires a desktop client", nil)
		s.auditRefusal(ctx, "member.deactivate_refused", in.ActorID, in.MemberID, err)
		return DeactivateMemberResult{}, err
	}

	nowMs := s.now().UTC().UnixMilli()
	var (
		revokedGrants    []identity.RoleGrant
		revokedProjects  []string
		revokedDeviceIDs []string
		handoverID       string
		updatedMember    identity.Member
	)

	err := s.store.Tx(ctx, func(w *store.Writer) error {
		actorStatus, isAdmin, isSuperAdmin, _, err := loadActorAuthorityTx(ctx, w, in.ActorID, nowMs)
		if err != nil {
			return err
		}
		if actorStatus != "active" {
			return newError(ErrMemberDeactivated, "caller account is not active", nil)
		}

		target, err := loadMemberTx(ctx, w, in.MemberID, nowMs)
		if err != nil {
			return err
		}

		// R29 / WP-181 step 4 & Acceptance (c): nobody can deactivate the hub owner.
		var ownerID string
		if err := w.QueryRowContext(ctx, `SELECT member_id FROM hub_owner WHERE id = 1`).Scan(&ownerID); err != nil && !errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("read hub_owner: %w", err)
		}
		if ownerID != "" && ownerID == in.MemberID {
			return newError(ErrOwnerCannotBeDeactivated, "the hub owner cannot be deactivated before transferring ownership", nil)
		}

		// Nobody can deactivate themselves (WP-181 step 4 & Acceptance (c)).
		if in.ActorID == in.MemberID {
			return newError(ErrSelfGrant, "a member cannot deactivate themselves", nil)
		}

		if target.Status == "deactivated" {
			return newError(ErrMemberDeactivated, "member is already deactivated", nil)
		}
		if !isAdmin {
			return newError(ErrRoleDenied, "deactivating a member requires admin or super_admin", nil)
		}

		targetIsSuperAdmin := memberHasRole(target, identity.RoleSuperAdmin)
		targetIsAdmin := targetIsSuperAdmin || memberHasRole(target, identity.RoleAdmin)
		if targetIsSuperAdmin {
			return newError(ErrSuperAdminOnly, "a super_admin must have super_admin revoked through two-person confirmation before deactivation", nil)
		}
		if targetIsAdmin && !isSuperAdmin {
			return newError(ErrSuperAdminOnly, "deactivating an admin requires super_admin", nil)
		}
		if in.ConfirmName == "" || in.ConfirmName != target.Name {
			return newError(ErrInvalidArgument, "confirm_name must match the member's display name", nil)
		}

		// Snapshot all grants (including expired) and project memberships being removed.
		allGrants, err := queryRoleGrantsTx(ctx, w, in.MemberID, true, nowMs)
		if err != nil {
			return err
		}
		revokedGrants = allGrants
		revokedProjects = append([]string(nil), target.ProjectIDs...)

		if _, err := w.ExecContext(ctx, `
			UPDATE member
			SET status = 'deactivated', deactivated_at = ?, deactivated_by = ?, version = version + 1
			WHERE id = ?`, nowMs, in.ActorID, in.MemberID); err != nil {
			return fmt.Errorf("deactivate member %s: %w", in.MemberID, err)
		}
		if _, err := w.ExecContext(ctx, `DELETE FROM role_grant WHERE member_id = ?`, in.MemberID); err != nil {
			return fmt.Errorf("delete role_grant for deactivated member %s: %w", in.MemberID, err)
		}
		if _, err := w.ExecContext(ctx, `DELETE FROM project_member WHERE member_id = ?`, in.MemberID); err != nil {
			return fmt.Errorf("delete project_member for deactivated member %s: %w", in.MemberID, err)
		}

		dRows, err := w.QueryContext(ctx, `SELECT id FROM device WHERE member_id = ? AND revoked_at IS NULL`, in.MemberID)
		if err != nil {
			return fmt.Errorf("list devices for deactivated member %s: %w", in.MemberID, err)
		}
		for dRows.Next() {
			var did string
			if err := dRows.Scan(&did); err != nil {
				_ = dRows.Close()
				return err
			}
			revokedDeviceIDs = append(revokedDeviceIDs, did)
		}
		if err := dRows.Close(); err != nil {
			return err
		}
		if err := dRows.Err(); err != nil {
			return err
		}

		if _, err := w.ExecContext(ctx,
			`UPDATE device SET revoked_at = ?, refresh_hash = NULL WHERE member_id = ? AND revoked_at IS NULL`,
			nowMs, in.MemberID); err != nil {
			return fmt.Errorf("revoke devices for deactivated member %s: %w", in.MemberID, err)
		}

		// Initiate handover record inside the same atomic writer tx (hook for WP-183; default persists handover row).
		if s.deps.Handover != nil {
			hid, herr := s.deps.Handover.StartHandoverTx(ctx, w, HandoverStartInput{
				MemberID:        in.MemberID,
				Reason:          "deactivation",
				StartedBy:       in.ActorID,
				RevokedGrants:   revokedGrants,
				RevokedProjects: revokedProjects,
			})
			if herr != nil {
				return fmt.Errorf("start handover: %w", herr)
			}
			handoverID = hid
		} else {
			handoverID = "hnd_" + ulid.Make().String()
			if _, err := w.ExecContext(ctx, `
				INSERT INTO handover (id, member_id, reason, started_by, started_at, state, completed_at)
				VALUES (?, ?, 'deactivation', ?, ?, 'open', NULL)`,
				handoverID, in.MemberID, in.ActorID, nowMs); err != nil {
				return fmt.Errorf("insert handover row: %w", err)
			}
			if err := appendHandoverStartedTx(ctx, w, handoverID, in.MemberID, 0); err != nil {
				return err
			}
		}

		for _, g := range revokedGrants {
			revoked := g
			revoked.Reason = "deactivated"
			if err := appendRoleEventTx(ctx, w, "role.revoked", revoked, in.ActorID); err != nil {
				return err
			}
		}

		loaded, err := loadMemberTx(ctx, w, in.MemberID, nowMs)
		if err != nil {
			return err
		}
		if err := appendMemberEventTx(ctx, w, "member.deactivated", loaded, in.ActorID); err != nil {
			return err
		}
		updatedMember = loaded
		return nil
	})
	if err != nil {
		s.auditRefusal(ctx, "member.deactivate_refused", in.ActorID, in.MemberID, err)
		return DeactivateMemberResult{}, err
	}

	// Immediately synchronize auth/device caches, revoke device sockets (4003), disconnect all member
	// sockets, and delete Feishu user tokens.
	s.identity.NotifyMemberDeactivated(ctx, in.MemberID, revokedDeviceIDs)
	if err := s.deps.Stream.Disconnect(ctx, in.MemberID); err != nil {
		s.deps.Logger.Warn("members: disconnect stream sockets on deactivate failed", "member_id", in.MemberID, "err", err)
	}

	// Stop queued messages, running turns, and queued jobs (history stays intact; locks expire on lease).
	stoppedMsgs, err := s.deps.Messages.WithdrawAllQueued(ctx, in.MemberID, "member_deactivated")
	if err != nil {
		s.deps.Logger.Warn("members: withdraw queued messages on deactivate failed", "member_id", in.MemberID, "err", err)
	}
	stoppedTurns, err := s.deps.Turns.StopAllFor(ctx, in.MemberID, "member_deactivated")
	if err != nil {
		s.deps.Logger.Warn("members: stop turns on deactivate failed", "member_id", in.MemberID, "err", err)
	}
	cancelledJobs, err := s.deps.Jobs.CancelJobsOf(ctx, in.MemberID, "member_deactivated")
	if err != nil {
		s.deps.Logger.Warn("members: cancel jobs on deactivate failed", "member_id", in.MemberID, "err", err)
	}

	for _, g := range revokedGrants {
		_ = s.deps.Audit.Record(ctx, AuditEvent{
			Action: "role.revoked",
			Actor:  in.ActorID,
			Target: in.MemberID,
			Detail: map[string]any{
				"role":   string(g.Role),
				"scope":  g.Scope,
				"reason": "deactivated",
			},
		})
	}
	_ = s.deps.Audit.Record(ctx, AuditEvent{
		Action: "handover.started",
		Actor:  in.ActorID,
		Target: handoverID,
		Detail: map[string]any{
			"handover_id": handoverID,
			"member_id":   in.MemberID,
			"reason":      "deactivation",
		},
	})
	_ = s.deps.Audit.Record(ctx, AuditEvent{
		Action: "member.deactivated",
		Actor:  in.ActorID,
		Target: in.MemberID,
		Detail: map[string]any{
			"reason":           in.Reason,
			"handover_id":      handoverID,
			"revoked_devices":  len(revokedDeviceIDs),
			"revoked_grants":   len(revokedGrants),
			"stopped_messages": stoppedMsgs,
			"stopped_turns":    stoppedTurns,
			"cancelled_jobs":   cancelledJobs,
		},
	})

	return DeactivateMemberResult{
		Member:          updatedMember,
		HandoverID:      handoverID,
		RevokedDevices:  len(revokedDeviceIDs),
		StoppedMessages: stoppedMsgs,
		StoppedTurns:    stoppedTurns,
		CancelledJobs:   cancelledJobs,
	}, nil
}

// ReactivateMemberInput specifies AdminService.ReactivateMember (WP-181 step 4).
type ReactivateMemberInput struct {
	ActorID    string
	ClientKind identity.ClientKind
	MemberID   string
	Reason     string
}

// ReactivateMember restores a deactivated member to `active` with NO roles beyond base `member`,
// emits `member.reactivated`, updates auth caches, and records an audit row.
func (s *Service) ReactivateMember(ctx context.Context, in ReactivateMemberInput) (identity.Member, error) {
	in.Reason = strings.TrimSpace(in.Reason)
	if strings.TrimSpace(in.ActorID) == "" {
		return identity.Member{}, newError(ErrUnauthenticated, "actor_id is required", nil)
	}
	if strings.TrimSpace(in.MemberID) == "" {
		return identity.Member{}, newError(ErrInvalidArgument, "member_id is required", nil)
	}
	if isMobileOrH5Client(in.ClientKind) {
		return identity.Member{}, newError(ErrDesktopRequired, "reactivating a member requires a desktop client", nil)
	}

	nowMs := s.now().UTC().UnixMilli()
	var updated identity.Member

	err := s.store.Tx(ctx, func(w *store.Writer) error {
		actorStatus, isAdmin, _, _, err := loadActorAuthorityTx(ctx, w, in.ActorID, nowMs)
		if err != nil {
			return err
		}
		if actorStatus != "active" {
			return newError(ErrMemberDeactivated, "caller account is not active", nil)
		}
		if !isAdmin {
			return newError(ErrRoleDenied, "reactivating a member requires admin or super_admin", nil)
		}

		target, err := loadMemberTx(ctx, w, in.MemberID, nowMs)
		if err != nil {
			return err
		}
		if target.Status != "deactivated" {
			return newError(ErrInvalidArgument, fmt.Sprintf("member %s is %s, not deactivated", in.MemberID, target.Status), nil)
		}

		if _, err := w.ExecContext(ctx, `
			UPDATE member
			SET status = 'active', deactivated_at = NULL, deactivated_by = NULL, version = version + 1
			WHERE id = ?`, in.MemberID); err != nil {
			return fmt.Errorf("reactivate member %s: %w", in.MemberID, err)
		}
		// Ensure NO elevated roles linger; restore ONLY the base `member` grant (WP-181 step 4).
		if _, err := w.ExecContext(ctx, `DELETE FROM role_grant WHERE member_id = ?`, in.MemberID); err != nil {
			return fmt.Errorf("reset role_grant on reactivate %s: %w", in.MemberID, err)
		}
		grantReason := in.Reason
		if grantReason == "" {
			grantReason = "reactivated"
		}
		if _, err := w.ExecContext(ctx, `
			INSERT INTO role_grant (member_id, role, scope, granted_by, at, reason)
			VALUES (?, 'member', 'all', ?, ?, ?)`,
			in.MemberID, in.ActorID, nowMs, grantReason); err != nil {
			return fmt.Errorf("insert base role_grant on reactivate %s: %w", in.MemberID, err)
		}

		loaded, err := loadMemberTx(ctx, w, in.MemberID, nowMs)
		if err != nil {
			return err
		}
		if err := appendMemberEventTx(ctx, w, "member.reactivated", loaded, in.ActorID); err != nil {
			return err
		}
		updated = loaded
		return nil
	})
	if err != nil {
		return identity.Member{}, err
	}

	s.identity.NotifyMemberReactivated(ctx, in.MemberID, "active")

	_ = s.deps.Audit.Record(ctx, AuditEvent{
		Action: "member.reactivated",
		Actor:  in.ActorID,
		Target: in.MemberID,
		Detail: map[string]any{
			"reason": in.Reason,
			"roles":  []string{"member:all"},
		},
	})
	return updated, nil
}

// ---------- internal SQL & helper functions ----------

type sqlQuerier interface {
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

func (s *Service) loadActorAuthority(ctx context.Context, actorID string, nowMs int64) (status string, isAdmin, isSuperAdmin bool, grants []identity.RoleGrant, err error) {
	err = s.store.Read(ctx, func(r *store.Reader) error {
		status, isAdmin, isSuperAdmin, grants, err = loadActorAuthorityTx(ctx, r, actorID, nowMs)
		return err
	})
	return
}

func loadActorAuthorityTx(ctx context.Context, q sqlQuerier, actorID string, nowMs int64) (status string, isAdmin, isSuperAdmin bool, grants []identity.RoleGrant, err error) {
	err = q.QueryRowContext(ctx, `SELECT status FROM member WHERE id = ?`, actorID).Scan(&status)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, false, nil, newError(ErrNotFound, fmt.Sprintf("member %q not found", actorID), nil)
	}
	if err != nil {
		return "", false, false, nil, fmt.Errorf("read actor status: %w", err)
	}
	grants, err = queryRoleGrantsTx(ctx, q, actorID, false, nowMs)
	if err != nil {
		return "", false, false, nil, err
	}
	for _, g := range grants {
		if g.Scope != identity.ScopeAll {
			continue
		}
		switch g.Role {
		case identity.RoleSuperAdmin:
			isSuperAdmin = true
			isAdmin = true
		case identity.RoleAdmin:
			isAdmin = true
		}
	}
	return status, isAdmin, isSuperAdmin, grants, nil
}

func (s *Service) collectLedProjects(ctx context.Context, grants []identity.RoleGrant) (map[string]struct{}, error) {
	out := make(map[string]struct{})
	for _, g := range grants {
		switch g.Role {
		case identity.RoleLead:
			if pid, ok := strings.CutPrefix(g.Scope, "project:"); ok && pid != "" {
				out[pid] = struct{}{}
			}
		case identity.RoleDeptLead:
			if deptID, ok := strings.CutPrefix(g.Scope, "department:"); ok && deptID != "" {
				pids, err := s.identity.DepartmentProjects(ctx, deptID)
				if err != nil {
					return nil, err
				}
				for _, pid := range pids {
					out[pid] = struct{}{}
				}
			}
		}
	}
	return out, nil
}

func queryRoleGrantsTx(ctx context.Context, q sqlQuerier, memberID string, includeExpired bool, nowMs int64) ([]identity.RoleGrant, error) {
	query := `SELECT member_id, role, scope, COALESCE(granted_by, ''), COALESCE(at, 0), expires_at, COALESCE(reason, '') FROM role_grant WHERE member_id = ?`
	args := []any{memberID}
	if !includeExpired {
		query += ` AND (expires_at IS NULL OR expires_at > ?)`
		args = append(args, nowMs)
	}
	query += ` ORDER BY role, scope`

	rows, err := q.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("query role_grant for %s: %w", memberID, err)
	}
	defer func() { _ = rows.Close() }()

	var out []identity.RoleGrant
	for rows.Next() {
		var (
			g      identity.RoleGrant
			roleS  string
			expSQL sql.NullInt64
		)
		if err := rows.Scan(&g.MemberID, &roleS, &g.Scope, &g.GrantedBy, &g.GrantedAt, &expSQL, &g.Reason); err != nil {
			return nil, err
		}
		g.Role = identity.Role(roleS)
		if expSQL.Valid {
			v := expSQL.Int64
			g.ExpiresAt = &v
		}
		g.GrantID = identity.FormatGrantID(g.MemberID, g.Role, g.Scope)
		out = append(out, g)
	}
	return out, rows.Err()
}

func loadMemberTx(ctx context.Context, q sqlQuerier, memberID string, nowMs int64) (identity.Member, error) {
	var (
		m                           identity.Member
		uID, deptID, gitEmail, prov sql.NullString
		provAt, deactAt, focusUntil sql.NullInt64
		crashReports                int
	)
	err := q.QueryRowContext(ctx, `
		SELECT id, name, status, feishu_open_id, feishu_union_id, language,
		       COALESCE(git_name, ''), git_email, COALESCE(github_login, ''),
		       department_id, provisioned_by, provisioned_at, deactivated_at,
		       COALESCE(deactivated_by, ''), crash_reports, version, focus_until
		FROM member WHERE id = ?`, memberID).Scan(
		&m.ID, &m.Name, &m.Status, &m.FeishuOpenID, &uID, &m.Language,
		&m.GitName, &gitEmail, &m.GitHubLogin,
		&deptID, &prov, &provAt, &deactAt,
		&m.DeactivatedBy, &crashReports, &m.Version, &focusUntil,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return identity.Member{}, newError(ErrNotFound, fmt.Sprintf("member %q not found", memberID), nil)
	}
	if err != nil {
		return identity.Member{}, fmt.Errorf("load member %s: %w", memberID, err)
	}
	m.FeishuUnionID = uID.String
	m.GitEmail = gitEmail.String
	m.DepartmentID = deptID.String
	m.ProvisionedBy = prov.String
	m.CrashReports = crashReports != 0
	if provAt.Valid {
		v := provAt.Int64
		m.ProvisionedAt = &v
	}
	if deactAt.Valid {
		v := deactAt.Int64
		m.DeactivatedAt = &v
	}
	if focusUntil.Valid {
		v := focusUntil.Int64
		m.FocusUntil = &v
	}

	grants, err := queryRoleGrantsTx(ctx, q, memberID, false, nowMs)
	if err != nil {
		return identity.Member{}, err
	}
	m.Roles = grants

	pRows, err := q.QueryContext(ctx, `SELECT project_id FROM project_member WHERE member_id = ? ORDER BY project_id`, memberID)
	if err != nil {
		return identity.Member{}, err
	}
	defer func() { _ = pRows.Close() }()
	for pRows.Next() {
		var pid string
		if err := pRows.Scan(&pid); err != nil {
			return identity.Member{}, err
		}
		m.ProjectIDs = append(m.ProjectIDs, pid)
	}
	if err := pRows.Err(); err != nil {
		return identity.Member{}, err
	}

	var ownerID string
	if err := q.QueryRowContext(ctx, `SELECT member_id FROM hub_owner WHERE id = 1`).Scan(&ownerID); err != nil && !errors.Is(err, sql.ErrNoRows) {
		return identity.Member{}, err
	}
	m.IsOwner = ownerID != "" && ownerID == memberID

	var lastSignIn sql.NullInt64
	if err := q.QueryRowContext(ctx, `SELECT MAX(last_seen) FROM device WHERE member_id = ?`, memberID).Scan(&lastSignIn); err != nil && !errors.Is(err, sql.ErrNoRows) {
		return identity.Member{}, err
	}
	if lastSignIn.Valid {
		v := lastSignIn.Int64
		m.LastSignInAt = &v
	}
	return m, nil
}

func lookupMemberByFeishuTx(ctx context.Context, q sqlQuerier, openID, unionID string, nowMs int64) (identity.Member, bool, error) {
	var id string
	err := q.QueryRowContext(ctx, `SELECT id FROM member WHERE feishu_open_id = ?`, openID).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) && unionID != "" {
		err = q.QueryRowContext(ctx, `SELECT id FROM member WHERE feishu_union_id = ?`, unionID).Scan(&id)
	}
	if errors.Is(err, sql.ErrNoRows) {
		return identity.Member{}, false, nil
	}
	if err != nil {
		return identity.Member{}, false, fmt.Errorf("lookup member by feishu: %w", err)
	}
	m, err := loadMemberTx(ctx, q, id, nowMs)
	if err != nil {
		return identity.Member{}, false, err
	}
	return m, true, nil
}

func appendMemberEventTx(ctx context.Context, w *store.Writer, eventType string, m identity.Member, by string) error {
	mp := &v1.MemberPayload{
		Member: identity.MemberToProto(m),
		By:     by,
	}
	ev := &v1.Event{}
	switch eventType {
	case "member.provisioned":
		ev.Payload = &v1.Event_MemberProvisioned{MemberProvisioned: mp}
	case "member.activated":
		ev.Payload = &v1.Event_MemberActivated{MemberActivated: mp}
	case "member.deactivated":
		ev.Payload = &v1.Event_MemberDeactivated{MemberDeactivated: mp}
	case "member.reactivated":
		ev.Payload = &v1.Event_MemberReactivated{MemberReactivated: mp}
	case "member.updated":
		ev.Payload = &v1.Event_MemberUpdated{MemberUpdated: mp}
	default:
		return fmt.Errorf("members: unsupported member event %q", eventType)
	}
	raw, err := proto.Marshal(ev)
	if err != nil {
		return fmt.Errorf("marshal %s event: %w", eventType, err)
	}
	if _, err := w.AppendEvent(ctx, "hub", eventType, raw); err != nil {
		return fmt.Errorf("append %s event: %w", eventType, err)
	}
	return nil
}

func appendRoleEventTx(ctx context.Context, w *store.Writer, eventType string, g identity.RoleGrant, by string) error {
	rp := &v1.RolePayload{
		Grant: identity.RoleGrantToProto(g),
		By:    by,
	}
	ev := &v1.Event{}
	switch eventType {
	case "role.granted":
		ev.Payload = &v1.Event_RoleGranted{RoleGranted: rp}
	case "role.revoked":
		ev.Payload = &v1.Event_RoleRevoked{RoleRevoked: rp}
	default:
		return fmt.Errorf("members: unsupported role event %q", eventType)
	}
	raw, err := proto.Marshal(ev)
	if err != nil {
		return fmt.Errorf("marshal %s event: %w", eventType, err)
	}
	if _, err := w.AppendEvent(ctx, "hub", eventType, raw); err != nil {
		return fmt.Errorf("append %s event: %w", eventType, err)
	}
	return nil
}

func appendHandoverStartedTx(ctx context.Context, w *store.Writer, handoverID, memberID string, openItems int32) error {
	ev := &v1.Event{
		Payload: &v1.Event_HandoverStarted{
			HandoverStarted: &v1.HandoverPayload{
				HandoverId: handoverID,
				MemberId:   memberID,
				OpenItems:  openItems,
			},
		},
	}
	raw, err := proto.Marshal(ev)
	if err != nil {
		return fmt.Errorf("marshal handover.started event: %w", err)
	}
	if _, err := w.AppendEvent(ctx, "hub", "handover.started", raw); err != nil {
		return fmt.Errorf("append handover.started event: %w", err)
	}
	return nil
}

func (s *Service) auditRefusal(ctx context.Context, action, actorID, target string, err error) {
	reason := ReasonOf(err)
	if reason == "" {
		return
	}
	_ = s.deps.Audit.Record(ctx, AuditEvent{
		Action: action,
		Actor:  actorID,
		Target: target,
		Detail: map[string]any{"reason": reason},
	})
}

func normalizeMemberLanguage(raw string) (string, error) {
	norm := identity.NormalizeLocale(raw)
	if norm != "en" && norm != "zh-Hans" {
		return "", newError(ErrInvalidArgument, fmt.Sprintf("unsupported language %q (must be en or zh-Hans)", raw), nil)
	}
	return norm, nil
}

func isMobileOrH5Client(kind identity.ClientKind) bool {
	switch kind {
	case identity.ClientKindIOS, identity.ClientKindIPadOS, identity.ClientKindAndroid, identity.ClientKindH5:
		return true
	default:
		return false
	}
}

func memberHasRole(m identity.Member, role identity.Role) bool {
	for _, g := range m.Roles {
		if g.Role == role {
			return true
		}
	}
	return false
}

func memberSharesAnyProject(m identity.Member, projects map[string]struct{}) bool {
	if len(projects) == 0 {
		return false
	}
	for _, pid := range m.ProjectIDs {
		if _, ok := projects[pid]; ok {
			return true
		}
	}
	return false
}

func memberMatchesQuery(m identity.Member, qLower string) bool {
	return strings.Contains(strings.ToLower(m.Name), qLower) ||
		strings.Contains(strings.ToLower(m.FeishuOpenID), qLower) ||
		strings.Contains(strings.ToLower(m.FeishuUnionID), qLower) ||
		strings.Contains(strings.ToLower(m.GitEmail), qLower) ||
		strings.Contains(strings.ToLower(m.GitHubLogin), qLower)
}

func nullStr(s string) any {
	if strings.TrimSpace(s) == "" {
		return nil
	}
	return strings.TrimSpace(s)
}
