package scheduler

import (
	"context"
	"errors"

	connect "connectrpc.com/connect/v2"

	v1 "github.com/CodeByVoid/guildhall/backend/gen/guildhall/v1"
	"github.com/CodeByVoid/guildhall/backend/internal/identity"
)

// AdminAuthorizer gates admin-level scheduler RPCs without coupling internal/scheduler to
// `role_grant` queries (AGENTS.md §4: only internal/policy reads role_grant).
type AdminAuthorizer interface {
	RequireAdmin(ctx context.Context, sess identity.Session) error
}

// AdminHandler adapts Scheduler onto the missed-job RPCs of guildhall.v1.AdminService
// (`ListMissedJobs` and `RunMissedJob`) so internal/api can delegate directly.
type AdminHandler struct {
	sched *Scheduler
	auth  AdminAuthorizer
}

// NewAdminHandler creates an AdminService scheduler RPC adapter.
// If auth is nil, any authenticated identity.Session in ctx is accepted (tests and middleware).
func NewAdminHandler(sched *Scheduler, auth AdminAuthorizer) *AdminHandler {
	return &AdminHandler{sched: sched, auth: auth}
}

func (h *AdminHandler) requireAdmin(ctx context.Context) (identity.Session, error) {
	sess, ok := identity.SessionFromContext(ctx)
	if !ok || sess.MemberID == "" {
		return identity.Session{}, connect.NewError(connect.CodeUnauthenticated, "authentication required")
	}
	if h.auth != nil {
		if err := h.auth.RequireAdmin(ctx, sess); err != nil {
			return identity.Session{}, err
		}
	}
	return sess, nil
}

// ListMissedJobs implements AdminService.ListMissedJobs.
func (h *AdminHandler) ListMissedJobs(ctx context.Context, _ *v1.ListMissedJobsRequest) (*v1.ListMissedJobsResponse, error) {
	if _, err := h.requireAdmin(ctx); err != nil {
		return nil, toConnectError(err)
	}
	jobs, err := h.sched.ListMissedJobs(ctx)
	if err != nil {
		return nil, toConnectError(err)
	}
	out := make([]*v1.MissedJob, 0, len(jobs))
	for _, j := range jobs {
		out = append(out, MissedJobToProto(j))
	}
	return &v1.ListMissedJobsResponse{Jobs: out}, nil
}

// RunMissedJob implements AdminService.RunMissedJob.
func (h *AdminHandler) RunMissedJob(ctx context.Context, req *v1.RunMissedJobRequest) (*v1.RunMissedJobResponse, error) {
	sess, err := h.requireAdmin(ctx)
	if err != nil {
		return nil, toConnectError(err)
	}
	res, err := h.sched.RunMissedJob(ctx, sess.MemberID, req.GetJob(), req.GetDueAt())
	if err != nil {
		return nil, toConnectError(err)
	}
	return &v1.RunMissedJobResponse{Job: MissedJobToProto(res)}, nil
}

// MissedJobToProto converts a domain MissedJob to guildhall.v1.MissedJob.
func MissedJobToProto(m MissedJob) *v1.MissedJob {
	return &v1.MissedJob{
		Job:    m.Job,
		DueAt:  m.DueAt,
		State:  string(m.State),
		Reason: m.Reason,
	}
}

func toConnectError(err error) error {
	if err == nil {
		return nil
	}
	var ce *connect.Error
	if errors.As(err, &ce) {
		return ce
	}
	switch {
	case errors.Is(err, ErrMissedJobNotFound), errors.Is(err, ErrUnknownJob):
		return connect.NewError(connect.CodeNotFound, err.Error())
	case errors.Is(err, ErrInvalidSchedule), errors.Is(err, ErrInvalidWindow):
		return connect.NewError(connect.CodeInvalidArgument, err.Error())
	case errors.Is(err, ErrNotMissed), errors.Is(err, ErrJobAlreadyRunning), errors.Is(err, ErrNoHandler), errors.Is(err, ErrHeavyFixedInWindow):
		return connect.NewError(connect.CodeFailedPrecondition, err.Error())
	default:
		return connect.NewError(connect.CodeInternal, err.Error())
	}
}
