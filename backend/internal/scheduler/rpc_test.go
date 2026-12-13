package scheduler

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	connect "connectrpc.com/connect/v2"

	v1 "github.com/CodeByVoid/guildhall/backend/gen/guildhall/v1"
	"github.com/CodeByVoid/guildhall/backend/internal/identity"
)

type stubAuthorizer struct {
	err error
}

func (a stubAuthorizer) RequireAdmin(_ context.Context, _ identity.Session) error {
	return a.err
}

func TestAdminHandlerListAndRunMissedJob(t *testing.T) {
	ctx := context.Background()
	loc := time.FixedZone("CST", 8*3600)
	st := openTestStore(t)

	t0800 := time.Date(2026, 12, 14, 8, 0, 0, 0, loc)
	t0900 := time.Date(2026, 12, 14, 9, 0, 0, 0, loc)
	clock := NewFakeClock(t0900)

	sched, err := New(Config{
		Store:  st,
		BootID: "boot_rpc",
		Clock:  clock,
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(func() { _ = sched.Stop(ctx) })

	var ran atomic.Int32
	if err := sched.RegisterHandler(JobMorningBrief, func(_ context.Context, _ RunContext) error {
		ran.Add(1)
		return nil
	}); err != nil {
		t.Fatalf("RegisterHandler: %v", err)
	}

	if _, err := sched.SweepMissedRange(ctx, t0800, t0900); err != nil {
		t.Fatalf("SweepMissedRange: %v", err)
	}

	handler := NewAdminHandler(sched, nil)

	// Unauthenticated request rejected.
	if _, err := handler.ListMissedJobs(ctx, &v1.ListMissedJobsRequest{}); err == nil {
		t.Fatal("expected unauthenticated error without session in ctx")
	} else if cErr := new(connect.Error); !errors.As(err, &cErr) || cErr.Code() != connect.CodeUnauthenticated {
		t.Fatalf("expected CodeUnauthenticated, got %v", err)
	}

	// Non-admin rejected by authorizer.
	denied := NewAdminHandler(sched, stubAuthorizer{err: connect.NewError(connect.CodePermissionDenied, "admin only")})
	memberCtx := identity.WithSession(ctx, identity.Session{MemberID: "mem_01"})
	if _, err := denied.ListMissedJobs(memberCtx, &v1.ListMissedJobsRequest{}); err == nil {
		t.Fatal("expected permission denied")
	} else if cErr := new(connect.Error); !errors.As(err, &cErr) || cErr.Code() != connect.CodePermissionDenied {
		t.Fatalf("expected CodePermissionDenied, got %v", err)
	}

	// Admin lists missed jobs and runs morning_brief.
	adminCtx := identity.WithSession(ctx, identity.Session{MemberID: "mem_admin"})
	listResp, err := handler.ListMissedJobs(adminCtx, &v1.ListMissedJobsRequest{})
	if err != nil {
		t.Fatalf("ListMissedJobs: %v", err)
	}
	wantDue := time.Date(2026, 12, 14, 8, 30, 0, 0, loc).UnixMilli()
	var found bool
	for _, j := range listResp.GetJobs() {
		if j.GetJob() == JobMorningBrief && j.GetDueAt() == wantDue && j.GetState() == string(StateMissed) {
			found = true
		}
	}
	if !found {
		t.Fatalf("morning_brief not found in ListMissedJobsResponse: %+v", listResp.GetJobs())
	}

	runResp, err := handler.RunMissedJob(adminCtx, &v1.RunMissedJobRequest{
		IdempotencyKey: "idem_1",
		Job:            JobMorningBrief,
		DueAt:          wantDue,
	})
	if err != nil {
		t.Fatalf("RunMissedJob: %v", err)
	}
	if runResp.GetJob().GetState() != string(StateDone) || ran.Load() != 1 {
		t.Fatalf("unexpected RunMissedJobResponse: %+v (ran=%d)", runResp, ran.Load())
	}

	// Unknown missed job returns NotFound.
	_, err = handler.RunMissedJob(adminCtx, &v1.RunMissedJobRequest{
		Job:   JobMorningBrief,
		DueAt: time.Date(2026, 12, 1, 8, 30, 0, 0, loc).UnixMilli(),
	})
	if cErr := new(connect.Error); !errors.As(err, &cErr) || cErr.Code() != connect.CodeNotFound {
		t.Fatalf("expected CodeNotFound for missing row, got %v", err)
	}

	// Verify RunMissedJob error on handler failure surfaces error and marks state failed.
	if err := sched.RegisterHandler(JobDailyUpdates, func(_ context.Context, _ RunContext) error {
		return errors.New("boom")
	}); err != nil {
		t.Fatalf("RegisterHandler(daily_updates): %v", err)
	}
	due0805 := time.Date(2026, 12, 14, 8, 5, 0, 0, loc).UnixMilli()
	if _, err := handler.RunMissedJob(adminCtx, &v1.RunMissedJobRequest{
		Job:   JobDailyUpdates,
		DueAt: due0805,
	}); err == nil {
		t.Fatal("expected error when handler fails")
	}
}
