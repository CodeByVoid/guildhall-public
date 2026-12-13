package stream

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"

	"google.golang.org/protobuf/proto"

	v1 "github.com/CodeByVoid/guildhall/backend/gen/guildhall/v1"
	"github.com/CodeByVoid/guildhall/backend/internal/identity"
	"github.com/CodeByVoid/guildhall/backend/internal/store"
	"github.com/CodeByVoid/guildhall/backend/internal/stream/reducers"
)

// RoleChecker returns active role grants for a member without stream reading role_grant directly
// (Dev Plan §1 package boundary: only policy / identity C7 reads role_grant).
// *identity.Service implements RoleChecker directly.
type RoleChecker interface {
	RolesOf(ctx context.Context, memberID string) ([]identity.RoleGrant, error)
}

// RoleAuthorizer implements Authorizer per Master Plan C2 & C7 using Store (for thread, project,
// and build_job metadata) and an injected RoleChecker (such as *identity.Service).
type RoleAuthorizer struct {
	store *store.Store
	roles RoleChecker
}

var _ Authorizer = (*RoleAuthorizer)(nil)

// NewRoleAuthorizer constructs a topic Authorizer backed by st and roles.
func NewRoleAuthorizer(st *store.Store, roles RoleChecker) *RoleAuthorizer {
	return &RoleAuthorizer{store: st, roles: roles}
}

// IsAdmin reports whether sub holds an active admin or super_admin grant at scope "all".
func (a *RoleAuthorizer) IsAdmin(ctx context.Context, sub Subscriber) (bool, error) {
	if sub.IsWall || sub.MemberID == "" || a.roles == nil {
		return false, nil
	}
	grants, err := a.roles.RolesOf(ctx, sub.MemberID)
	if err != nil {
		return false, err
	}
	return hasAdminGrant(grants), nil
}

// CanSubscribe enforces Master Plan C2 & C7 subscription rules, including the hard invariant that
// private threads are creator-only for every role (owner and super_admin included, §0.2 item 22).
func (a *RoleAuthorizer) CanSubscribe(ctx context.Context, sub Subscriber, topic string) (AuthDecision, error) {
	kind, ok := reducers.TopicKindOf(topic)
	if !ok {
		return AuthDecision{
			Allowed: false,
			Code:    "invalid_argument",
			Message: fmt.Sprintf("invalid topic %q", topic),
		}, nil
	}

	// Wall tokens may subscribe ONLY to "wall" (Master Plan C2, §0.2 item 27).
	if sub.IsWall {
		if kind == reducers.TopicWall {
			return AuthDecision{Allowed: true}, nil
		}
		return AuthDecision{
			Allowed: false,
			Code:    "permission_denied",
			Reason:  "role",
			Message: "wall connections may subscribe only to the wall topic",
		}, nil
	}

	// Member connections may never subscribe to "wall".
	if kind == reducers.TopicWall {
		return AuthDecision{
			Allowed: false,
			Code:    "permission_denied",
			Reason:  "role",
			Message: "wall topic requires a wall token",
		}, nil
	}

	if sub.MemberID == "" {
		return AuthDecision{
			Allowed: false,
			Code:    "unauthenticated",
			Reason:  "token_expired",
			Message: "authenticated member required",
		}, nil
	}

	// Topics open to every signed-in member.
	if kind == reducers.TopicMe || kind == reducers.TopicBuildq {
		return AuthDecision{Allowed: true}, nil
	}

	var grants []identity.RoleGrant
	if a.roles != nil {
		var err error
		grants, err = a.roles.RolesOf(ctx, sub.MemberID)
		if err != nil {
			return AuthDecision{}, fmt.Errorf("stream: load roles for %s: %w", sub.MemberID, err)
		}
	}

	isAdmin := hasAdminGrant(grants)
	isExec := hasGrant(grants, identity.RoleExecutive, identity.ScopeAll)
	isReleaseMgr := hasGrant(grants, identity.RoleReleaseManager, identity.ScopeAll)

	switch kind {
	case reducers.TopicHub:
		if isAdmin {
			return AuthDecision{Allowed: true}, nil
		}
		return AuthDecision{
			Allowed: false,
			Code:    "permission_denied",
			Reason:  "role",
			Message: "hub topic requires admin or super_admin",
		}, nil

	case reducers.TopicSigning:
		if isReleaseMgr || isAdmin {
			return AuthDecision{Allowed: true}, nil
		}
		return AuthDecision{
			Allowed: false,
			Code:    "permission_denied",
			Reason:  "release_manager_required",
			Message: "signing topic requires release_manager or admin",
		}, nil

	case reducers.TopicTeam:
		if isAdmin || isExec || hasAnyRole(grants, identity.RoleLead) || hasAnyRole(grants, identity.RoleDeptLead) {
			return AuthDecision{Allowed: true}, nil
		}
		return AuthDecision{
			Allowed: false,
			Code:    "permission_denied",
			Reason:  "role",
			Message: "team topic requires lead, dept_lead, executive, or admin",
		}, nil

	case reducers.TopicProject:
		projectID := strings.TrimPrefix(topic, "project:")
		return a.canSubscribeProject(ctx, sub.MemberID, projectID, grants, isAdmin, isExec)

	case reducers.TopicThread:
		threadID := strings.TrimPrefix(topic, "thread:")
		return a.canSubscribeThread(ctx, sub.MemberID, threadID, grants, isExec)

	case reducers.TopicJob:
		jobID := strings.TrimPrefix(topic, "job:")
		return a.canSubscribeJob(ctx, sub.MemberID, jobID, grants, isAdmin, isExec)

	default:
		return AuthDecision{
			Allowed: false,
			Code:    "invalid_argument",
			Message: fmt.Sprintf("unsupported topic %q", topic),
		}, nil
	}
}

func (a *RoleAuthorizer) canSubscribeProject(
	ctx context.Context, memberID, projectID string, grants []identity.RoleGrant, isAdmin, isExec bool,
) (AuthDecision, error) {
	if isExec || hasProjectRoleGrant(grants, projectID) {
		return AuthDecision{Allowed: true}, nil
	}
	if a.store != nil {
		isMember, err := a.isProjectMember(ctx, projectID, memberID)
		if err != nil {
			return AuthDecision{}, err
		}
		if isMember {
			return AuthDecision{Allowed: true}, nil
		}
	}
	// Non-member admins get metadata-only snapshots on project:<id> (Master Plan C2).
	if isAdmin {
		return AuthDecision{Allowed: true, MetadataOnly: true}, nil
	}
	return AuthDecision{
		Allowed: false,
		Code:    "permission_denied",
		Reason:  "role",
		Message: "project membership required",
	}, nil
}

func (a *RoleAuthorizer) canSubscribeThread(
	ctx context.Context, memberID, threadID string, grants []identity.RoleGrant, isExec bool,
) (AuthDecision, error) {
	if a.store == nil {
		return AuthDecision{Allowed: true}, nil
	}
	var (
		visibility string
		creatorID  string
		projectID  sql.NullString
		found      bool
	)
	err := a.store.Read(ctx, func(r *store.Reader) error {
		err := r.QueryRowContext(ctx,
			`SELECT visibility, creator_id, project_id FROM thread WHERE id = ?`, threadID).
			Scan(&visibility, &creatorID, &projectID)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		found = true
		return nil
	})
	if err != nil {
		return AuthDecision{}, fmt.Errorf("stream: lookup thread %s: %w", threadID, err)
	}
	if !found {
		return AuthDecision{
			Allowed: false,
			Code:    "not_found",
			Message: fmt.Sprintf("thread %q not found", threadID),
		}, nil
	}

	// Hard limit (§0.2 item 22, Master Plan C2/C7): private threads are strictly creator-only
	// for every role — executive, admin, super_admin, and owner included.
	if visibility == "private" {
		if memberID == creatorID {
			return AuthDecision{Allowed: true}, nil
		}
		return AuthDecision{
			Allowed: false,
			Code:    "permission_denied",
			Reason:  "private_thread",
			Message: "private threads are accessible only to their creator",
		}, nil
	}

	// Shared thread: project member, project role holder, or executive (read-only).
	if isExec {
		return AuthDecision{Allowed: true}, nil
	}
	if projectID.Valid && projectID.String != "" {
		if hasProjectRoleGrant(grants, projectID.String) {
			return AuthDecision{Allowed: true}, nil
		}
		isMember, err := a.isProjectMember(ctx, projectID.String, memberID)
		if err != nil {
			return AuthDecision{}, err
		}
		if isMember {
			return AuthDecision{Allowed: true}, nil
		}
	}
	if memberID == creatorID {
		return AuthDecision{Allowed: true}, nil
	}
	return AuthDecision{
		Allowed: false,
		Code:    "permission_denied",
		Reason:  "role",
		Message: "thread access denied",
	}, nil
}

func (a *RoleAuthorizer) canSubscribeJob(
	ctx context.Context, memberID, jobID string, grants []identity.RoleGrant, isAdmin, isExec bool,
) (AuthDecision, error) {
	if a.store == nil {
		return AuthDecision{Allowed: true}, nil
	}
	var (
		threadID  sql.NullString
		projectID sql.NullString
		found     bool
	)
	err := a.store.Read(ctx, func(r *store.Reader) error {
		err := r.QueryRowContext(ctx,
			`SELECT thread_id, project_id FROM build_job WHERE id = ?`, jobID).
			Scan(&threadID, &projectID)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		found = true
		return nil
	})
	if err != nil {
		return AuthDecision{}, fmt.Errorf("stream: lookup build_job %s: %w", jobID, err)
	}
	if !found {
		return AuthDecision{
			Allowed: false,
			Code:    "not_found",
			Message: fmt.Sprintf("job %q not found", jobID),
		}, nil
	}
	if threadID.Valid && threadID.String != "" {
		return a.canSubscribeThread(ctx, memberID, threadID.String, grants, isExec)
	}
	if projectID.Valid && projectID.String != "" {
		return a.canSubscribeProject(ctx, memberID, projectID.String, grants, isAdmin, isExec)
	}
	if isAdmin || isExec {
		return AuthDecision{Allowed: true}, nil
	}
	return AuthDecision{
		Allowed: false,
		Code:    "permission_denied",
		Reason:  "role",
		Message: "job access denied",
	}, nil
}

func (a *RoleAuthorizer) isProjectMember(ctx context.Context, projectID, memberID string) (bool, error) {
	var exists int
	err := a.store.Read(ctx, func(r *store.Reader) error {
		err := r.QueryRowContext(ctx,
			`SELECT 1 FROM project_member WHERE project_id = ? AND member_id = ?`,
			projectID, memberID).Scan(&exists)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		return err
	})
	if err != nil {
		return false, fmt.Errorf("stream: check project_member (%s, %s): %w", projectID, memberID, err)
	}
	return exists == 1, nil
}

func hasAdminGrant(grants []identity.RoleGrant) bool {
	return hasGrant(grants, identity.RoleAdmin, identity.ScopeAll) ||
		hasGrant(grants, identity.RoleSuperAdmin, identity.ScopeAll)
}

func hasGrant(grants []identity.RoleGrant, role identity.Role, scope string) bool {
	for _, g := range grants {
		if g.Role == role && g.Scope == scope {
			return true
		}
	}
	return false
}

func hasAnyRole(grants []identity.RoleGrant, role identity.Role) bool {
	for _, g := range grants {
		if g.Role == role {
			return true
		}
	}
	return false
}

func hasProjectRoleGrant(grants []identity.RoleGrant, projectID string) bool {
	scope := "project:" + projectID
	for _, g := range grants {
		if g.Role == identity.RoleLead && g.Scope == identity.ScopeAll {
			return true
		}
		if g.Scope == scope {
			switch g.Role {
			case identity.RoleBuilder, identity.RoleDeveloper, identity.RoleLead:
				return true
			}
		}
	}
	return false
}

// IdentityWelcomeProvider implements WelcomeProvider using *identity.Service.GetMe.
type IdentityWelcomeProvider struct {
	Identity     *identity.Service
	Capabilities []string
	FeatureFlags func(ctx context.Context, sess identity.Session) map[string]bool
}

var _ WelcomeProvider = (*IdentityWelcomeProvider)(nil)

// LoadWelcome loads the Member and PrivacyState for Welcome from *identity.Service.
func (p *IdentityWelcomeProvider) LoadWelcome(ctx context.Context, sess identity.Session) (MemberWelcome, error) {
	if p == nil || p.Identity == nil {
		return MemberWelcome{Capabilities: DefaultCapabilities()}, nil
	}
	me, err := p.Identity.GetMe(ctx, sess)
	if err != nil {
		return MemberWelcome{}, err
	}
	caps := p.Capabilities
	if len(caps) == 0 {
		caps = DefaultCapabilities()
	}
	var flags map[string]bool
	if p.FeatureFlags != nil {
		flags = p.FeatureFlags(ctx, sess)
	}
	return MemberWelcome{
		Member: identity.MemberToProto(me.Member),
		Privacy: &v1.PrivacyState{
			CurrentVersion: me.Privacy.CurrentVersion,
			AckedVersion:   me.Privacy.AckedVersion,
		},
		Capabilities: append([]string(nil), caps...),
		FeatureFlags: flags,
	}, nil
}

// PrivateBuildqShaper implements EventShaper to redact titles of private-thread build jobs on the
// `buildq` topic for every subscriber other than the private thread's creator (Master Plan C2).
type PrivateBuildqShaper struct {
	store *store.Store
}

var _ EventShaper = (*PrivateBuildqShaper)(nil)

// NewPrivateBuildqShaper creates an EventShaper that hides private-thread titles on `buildq`.
func NewPrivateBuildqShaper(st *store.Store) *PrivateBuildqShaper {
	return &PrivateBuildqShaper{store: st}
}

// ShapeEvent masks BuildJob titles/commands belonging to private threads for non-creators.
func (s *PrivateBuildqShaper) ShapeEvent(ctx context.Context, sub Subscriber, ev *v1.Event) (*v1.Event, bool) {
	if s == nil || s.store == nil || ev == nil || ev.GetTopic() != "buildq" {
		return ev, true
	}
	switch p := ev.GetPayload().(type) {
	case *v1.Event_BuildqChanged:
		if p.BuildqChanged == nil || len(p.BuildqChanged.GetJobs()) == 0 {
			return ev, true
		}
		var cloned *v1.Event
		for i, job := range p.BuildqChanged.GetJobs() {
			if s.mustMaskJob(ctx, sub, job) {
				if cloned == nil {
					cloned = proto.Clone(ev).(*v1.Event)
				}
				maskBuildJob(cloned.GetBuildqChanged().Jobs[i])
			}
		}
		if cloned != nil {
			return cloned, true
		}
		return ev, true

	case *v1.Event_BuildJobQueued:
		return s.maskSingleJobPayload(ctx, sub, ev, p.BuildJobQueued)
	case *v1.Event_BuildJobPosition:
		return s.maskSingleJobPayload(ctx, sub, ev, p.BuildJobPosition)
	case *v1.Event_BuildJobStarted:
		return s.maskSingleJobPayload(ctx, sub, ev, p.BuildJobStarted)
	case *v1.Event_BuildJobProgress:
		return s.maskSingleJobPayload(ctx, sub, ev, p.BuildJobProgress)
	case *v1.Event_BuildJobEnded:
		return s.maskSingleJobPayload(ctx, sub, ev, p.BuildJobEnded)
	default:
		return ev, true
	}
}

func (s *PrivateBuildqShaper) maskSingleJobPayload(ctx context.Context, sub Subscriber, ev *v1.Event, bp *v1.BuildJobPayload) (*v1.Event, bool) {
	if bp == nil || !s.mustMaskJob(ctx, sub, bp.GetJob()) {
		return ev, true
	}
	cloned := proto.Clone(ev).(*v1.Event)
	switch p := cloned.GetPayload().(type) {
	case *v1.Event_BuildJobQueued:
		maskBuildJob(p.BuildJobQueued.GetJob())
	case *v1.Event_BuildJobPosition:
		maskBuildJob(p.BuildJobPosition.GetJob())
	case *v1.Event_BuildJobStarted:
		maskBuildJob(p.BuildJobStarted.GetJob())
	case *v1.Event_BuildJobProgress:
		maskBuildJob(p.BuildJobProgress.GetJob())
	case *v1.Event_BuildJobEnded:
		maskBuildJob(p.BuildJobEnded.GetJob())
		p.BuildJobEnded.Summary = ""
	}
	return cloned, true
}

func (s *PrivateBuildqShaper) mustMaskJob(ctx context.Context, sub Subscriber, job *v1.BuildJob) bool {
	if job == nil || job.GetThreadId() == "" {
		return false
	}
	var visibility, creatorID string
	err := s.store.Read(ctx, func(r *store.Reader) error {
		err := r.QueryRowContext(ctx,
			`SELECT visibility, creator_id FROM thread WHERE id = ?`, job.GetThreadId()).
			Scan(&visibility, &creatorID)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		return err
	})
	if err != nil {
		return false
	}
	return visibility == "private" && (sub.IsWall || sub.MemberID != creatorID)
}

func maskBuildJob(job *v1.BuildJob) {
	if job == nil {
		return
	}
	job.Title = ""
	job.Cmd = ""
	job.Summary = ""
}
