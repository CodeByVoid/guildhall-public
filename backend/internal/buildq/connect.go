package buildq

import (
	"context"
	"fmt"
	"strings"

	v1 "github.com/CodeByVoid/guildhall/backend/gen/guildhall/v1"
	"github.com/CodeByVoid/guildhall/backend/gen/guildhall/v1/guildhallv1connect"
	"github.com/CodeByVoid/guildhall/backend/internal/identity"
	"github.com/CodeByVoid/guildhall/backend/internal/store"
)

// ConnectHandler adapts *Queue onto guildhall.v1.BuildServiceHandler (Connect v2).
type ConnectHandler struct {
	q *Queue
}

var _ guildhallv1connect.BuildServiceHandler = (*ConnectHandler)(nil)

// NewConnectHandler returns a Connect BuildServiceHandler backed by q.
func NewConnectHandler(q *Queue) *ConnectHandler {
	return &ConnectHandler{q: q}
}

func (h *ConnectHandler) callerID(ctx context.Context) string {
	if sess, ok := identity.SessionFromContext(ctx); ok && sess.MemberID != "" {
		return sess.MemberID
	}
	return "system"
}

func (h *ConnectHandler) requireRole(ctx context.Context, scope string, roles ...identity.Role) error {
	if h.q.roles == nil {
		return nil
	}
	sess, ok := identity.SessionFromContext(ctx)
	if !ok || sess.MemberID == "" {
		return ErrUnauthenticated
	}
	if scope == "" {
		scope = identity.ScopeAll
	}
	for _, r := range roles {
		ok, err := h.q.roles.HasRole(ctx, sess.MemberID, r, scope)
		if err != nil {
			return fmt.Errorf("buildq: check role %s: %w", r, err)
		}
		if ok {
			return nil
		}
	}
	return ErrPermission
}

// SubmitJob implements BuildService.SubmitJob.
func (h *ConnectHandler) SubmitJob(ctx context.Context, req *v1.SubmitJobRequest) (*v1.SubmitJobResponse, error) {
	scope := identity.ScopeAll
	if req.GetProjectId() != "" {
		scope = "project:" + req.GetProjectId()
	}
	roles := []identity.Role{identity.RoleDeveloper, identity.RoleLead, identity.RoleAdmin, identity.RoleSuperAdmin}
	kind := KindFromProto(req.GetKind())
	if kind == "" {
		kind = KindCompile
	}
	if kind.RequiresSignOff() {
		roles = append(roles, identity.RoleReleaseManager)
	}
	if err := h.requireRole(ctx, scope, roles...); err != nil {
		return nil, err
	}
	prio := PriorityNormal
	if req.GetPriority() != v1.JobPriority_JOB_PRIORITY_UNSPECIFIED {
		prio = PriorityFromProto(req.GetPriority())
	} else if kind == KindMaintenance {
		prio = PriorityMaintenance
	}
	spec := SubmitSpec{
		IdempotencyKey: req.GetIdempotencyKey(),
		Kind:           kind,
		ProjectID:      req.GetProjectId(),
		ThreadID:       req.GetThreadId(),
		InitiatorID:    h.callerID(ctx),
		RepositoryID:   req.GetRepositoryId(),
		SrcCommit:      req.GetRef(),
		Cmd:            req.GetCmd(),
		CwdRel:         req.GetCwdRel(),
		Priority:       prio,
		AppKey:         req.GetAppKey(),
		Platform:       PlatformFromProto(req.GetPlatform()),
		Channel:        req.GetChannel(),
		TimeoutS:       req.GetTimeoutS(),
	}
	// Resolve repository bare_path / default_branch from SQLite when submitting over Connect RPC
	// so guild-buildd can check out a detached worktree cleanly (Master Plan 12.3, C13).
	if spec.RepoPath == "" && spec.WorkDir == "" && h.q.store != nil {
		_ = h.q.store.Read(ctx, func(r *store.Reader) error {
			var repoID, barePath, defBranch string
			var qerr error
			if spec.RepositoryID != "" {
				qerr = r.QueryRowContext(ctx,
					`SELECT id, COALESCE(bare_path, ''), COALESCE(default_branch, '') FROM repository WHERE id = ?`,
					spec.RepositoryID,
				).Scan(&repoID, &barePath, &defBranch)
			} else if spec.ProjectID != "" {
				qerr = r.QueryRowContext(ctx,
					`SELECT id, COALESCE(bare_path, ''), COALESCE(default_branch, '') FROM repository WHERE project_id = ? ORDER BY id ASC LIMIT 1`,
					spec.ProjectID,
				).Scan(&repoID, &barePath, &defBranch)
			}
			if qerr == nil && strings.TrimSpace(barePath) != "" {
				if spec.RepositoryID == "" {
					spec.RepositoryID = repoID
				}
				spec.RepoPath = strings.TrimSpace(barePath)
				if strings.TrimSpace(spec.SrcCommit) == "" {
					if strings.TrimSpace(defBranch) != "" {
						spec.SrcCommit = strings.TrimSpace(defBranch)
					} else {
						spec.SrcCommit = "HEAD"
					}
				}
			}
			return nil
		})
	}
	job, err := h.q.Submit(ctx, spec)
	if err != nil {
		return nil, err
	}
	return &v1.SubmitJobResponse{Job: job.ToProto()}, nil
}

// ListQueue implements BuildService.ListQueue.
func (h *ConnectHandler) ListQueue(ctx context.Context, req *v1.ListQueueRequest) (*v1.ListQueueResponse, error) {
	opts := ListOptions{
		ProjectID:     req.GetProjectId(),
		IncludeRecent: req.GetIncludeRecent(),
	}
	if req.GetMineOnly() {
		opts.InitiatorID = h.callerID(ctx)
	}
	jobs, status, err := h.q.ListQueue(ctx, opts)
	if err != nil {
		return nil, err
	}
	pbJobs := make([]*v1.BuildJob, 0, len(jobs))
	for _, j := range jobs {
		pbJobs = append(pbJobs, j.ToProto())
	}
	return &v1.ListQueueResponse{
		Jobs:   pbJobs,
		Status: status.ToProto(),
	}, nil
}

// GetJob implements BuildService.GetJob.
func (h *ConnectHandler) GetJob(ctx context.Context, req *v1.GetJobRequest) (*v1.GetJobResponse, error) {
	job, err := h.q.GetJob(ctx, req.GetJobId())
	if err != nil {
		return nil, err
	}
	return &v1.GetJobResponse{Job: job.ToProto()}, nil
}

// GetJobLog implements BuildService.GetJobLog.
func (h *ConnectHandler) GetJobLog(ctx context.Context, req *v1.GetJobLogRequest) (*v1.GetJobLogResponse, error) {
	data, total, complete, err := h.q.GetJobLog(ctx, req.GetJobId(), req.GetOffset(), req.GetLength())
	if err != nil {
		return nil, err
	}
	return &v1.GetJobLogResponse{
		Data:       data,
		Offset:     req.GetOffset(),
		TotalBytes: total,
		Complete:   complete,
	}, nil
}

// CancelJob implements BuildService.CancelJob.
func (h *ConnectHandler) CancelJob(ctx context.Context, req *v1.CancelJobRequest) (*v1.CancelJobResponse, error) {
	job, err := h.q.GetJob(ctx, req.GetJobId())
	if err != nil {
		return nil, err
	}
	caller := h.callerID(ctx)
	// Initiator may cancel their own job; otherwise lead or admin is required (DP §4.7).
	if h.q.roles != nil && (job.InitiatorID == "" || job.InitiatorID != caller) {
		scope := identity.ScopeAll
		if job.ProjectID != "" {
			scope = "project:" + job.ProjectID
		}
		if err := h.requireRole(ctx, scope, identity.RoleLead, identity.RoleAdmin, identity.RoleSuperAdmin); err != nil {
			return nil, err
		}
	}
	cancelled, err := h.q.Cancel(ctx, req.GetJobId(), caller, req.GetReason(), req.GetIdempotencyKey())
	if err != nil {
		return nil, err
	}
	return &v1.CancelJobResponse{Job: cancelled.ToProto()}, nil
}

// RetryJob implements BuildService.RetryJob.
func (h *ConnectHandler) RetryJob(ctx context.Context, req *v1.RetryJobRequest) (*v1.RetryJobResponse, error) {
	orig, err := h.q.GetJob(ctx, req.GetJobId())
	if err != nil {
		return nil, err
	}
	scope := identity.ScopeAll
	if orig.ProjectID != "" {
		scope = "project:" + orig.ProjectID
	}
	if err := h.requireRole(ctx, scope, identity.RoleDeveloper, identity.RoleLead, identity.RoleAdmin, identity.RoleSuperAdmin); err != nil {
		return nil, err
	}
	job, err := h.q.Retry(ctx, req.GetJobId(), h.callerID(ctx), req.GetIdempotencyKey())
	if err != nil {
		return nil, err
	}
	return &v1.RetryJobResponse{Job: job.ToProto()}, nil
}

// SetPriority implements BuildService.SetPriority (lead or admin).
func (h *ConnectHandler) SetPriority(ctx context.Context, req *v1.SetPriorityRequest) (*v1.SetPriorityResponse, error) {
	orig, err := h.q.GetJob(ctx, req.GetJobId())
	if err != nil {
		return nil, err
	}
	scope := identity.ScopeAll
	if orig.ProjectID != "" {
		scope = "project:" + orig.ProjectID
	}
	if err := h.requireRole(ctx, scope, identity.RoleLead, identity.RoleAdmin, identity.RoleSuperAdmin); err != nil {
		return nil, err
	}
	if req.GetPriority() == v1.JobPriority_JOB_PRIORITY_UNSPECIFIED {
		return nil, invalidArg("priority is required")
	}
	job, err := h.q.SetPriority(ctx, req.GetJobId(), PriorityFromProto(req.GetPriority()), h.callerID(ctx), req.GetIdempotencyKey())
	if err != nil {
		return nil, err
	}
	return &v1.SetPriorityResponse{Job: job.ToProto()}, nil
}

// PauseQueue implements BuildService.PauseQueue (admin).
func (h *ConnectHandler) PauseQueue(ctx context.Context, req *v1.PauseQueueRequest) (*v1.PauseQueueResponse, error) {
	if err := h.requireRole(ctx, identity.ScopeAll, identity.RoleAdmin, identity.RoleSuperAdmin); err != nil {
		return nil, err
	}
	reason := strings.TrimSpace(req.GetReason())
	if len(reason) > 200 {
		return nil, invalidArg("pause reason exceeds 200 characters")
	}
	st, err := h.q.Pause(ctx, h.callerID(ctx), reason, req.GetIdempotencyKey())
	if err != nil {
		return nil, err
	}
	return &v1.PauseQueueResponse{Status: st.ToProto()}, nil
}

// ResumeQueue implements BuildService.ResumeQueue (admin).
func (h *ConnectHandler) ResumeQueue(ctx context.Context, req *v1.ResumeQueueRequest) (*v1.ResumeQueueResponse, error) {
	if err := h.requireRole(ctx, identity.ScopeAll, identity.RoleAdmin, identity.RoleSuperAdmin); err != nil {
		return nil, err
	}
	st, err := h.q.Resume(ctx, h.callerID(ctx), req.GetIdempotencyKey())
	if err != nil {
		return nil, err
	}
	return &v1.ResumeQueueResponse{Status: st.ToProto()}, nil
}
