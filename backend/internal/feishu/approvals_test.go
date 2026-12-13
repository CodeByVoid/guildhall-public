package feishu_test

import (
	"context"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/CodeByVoid/guildhall/backend/internal/feishu"
	"github.com/CodeByVoid/guildhall/backend/internal/secrets"
	"github.com/CodeByVoid/guildhall/backend/internal/testkit"
)

type stubApproverDir struct {
	byRole map[string][]string
}

func (d *stubApproverDir) ListApproverOpenIDs(_ context.Context, role string) ([]string, error) {
	return append([]string(nil), d.byRole[role]...), nil
}

// TestWP110_Acceptance3_ReleaseApprovalResolvedStartsWaitingReleaseJob verifies WP-110 Acceptance 3:
//   - Red-line approvals route strictly to `executive` holders (Chairman/CTO) in Feishu.
//   - Release approvals route strictly to `release_manager` holders in Feishu.
//   - Resolving a release approval in FakeFeishu (via WebSocket event AND via polling watcher)
//     triggers OnApprovalResolved exactly once and starts the waiting `Held` release job!
func TestWP110_Acceptance3_ReleaseApprovalResolvedStartsWaitingReleaseJob(t *testing.T) {
	t.Parallel()

	clock := testkit.NewClock(time.Date(2026, 12, 13, 11, 0, 0, 0, time.UTC))
	srv := newFeishuTestServer(t, clock)

	approvers := &stubApproverDir{
		byRole: map[string][]string{
			"executive":       {"ou_chairman", "ou_cto"},
			"release_manager": {"ou_relmgr_1"},
		},
	}
	members := &stubMembers{
		byOpenID: map[string]feishu.MemberIdentity{
			"ou_chairman": {MemberID: "mem_chairman", OpenID: "ou_chairman", Name: "Chairman", Locale: feishu.LocaleZhHans, Active: true},
			"ou_relmgr_1": {MemberID: "mem_relmgr", OpenID: "ou_relmgr_1", Name: "ReleaseMgr", Locale: feishu.LocaleEN, Active: true},
		},
	}

	// Simulate two waiting release jobs in state "Held" that transition to "Running" on approval.
	var (
		mu          sync.Mutex
		jobStates   = map[string]string{"job_rel_ws": "Held", "job_rel_poll": "Held"}
		resolutions []feishu.ApprovalResolution
	)
	resolvedCh := make(chan feishu.ApprovalResolution, 4)

	conn, err := feishu.NewConnector(feishu.ConnectorConfig{
		APIBase:          srv.URL(),
		AppID:            srv.base.AppID(),
		AppSecret:        secrets.NewSecret(srv.base.AppSecret()),
		Now:              clock.Now,
		ReconnectInitial: 5 * time.Millisecond,
		ReconnectMax:     50 * time.Millisecond,
	}, feishu.ConnectorDeps{
		Members:   members,
		Approvers: approvers,
		Approvals: feishu.ApprovalHandlerFunc(func(_ context.Context, res feishu.ApprovalResolution) error {
			mu.Lock()
			resolutions = append(resolutions, res)
			if res.Kind == feishu.ApprovalKindRelease && res.Decision == feishu.ApprovalDecisionApproved && res.JobID != "" {
				if jobStates[res.JobID] == "Held" {
					jobStates[res.JobID] = "Running"
				}
			}
			mu.Unlock()
			resolvedCh <- res
			return nil
		}),
	})
	if err != nil {
		t.Fatalf("NewConnector: %v", err)
	}
	defer conn.Close()

	ctx, cancel := context.WithCancel(context.Background())
	runDone := make(chan error, 1)
	go func() {
		runDone <- conn.Consumer.Run(ctx)
	}()
	defer func() {
		cancel()
		<-runDone
	}()
	srv.WaitWSConnected(3 * time.Second)

	// 1. Red-line approval routes strictly to `executive` holders (Chairman + CTO) and masks planted keys.
	redRec, err := conn.Approvals.SubmitApproval(ctx, feishu.SubmitApprovalRequest{
		ApprovalID:      "apr_red_1",
		Kind:            feishu.ApprovalKindRedLine,
		Category:        "production_deploy",
		ThreadID:        "thr_1",
		OriginID:        "msg_1",
		RequesterOpenID: "ou_dev_1",
		RequesterName:   "Dev",
		Summary:         "Deploy prod with key sk-secret-planted-1234567890",
	})
	if err != nil {
		t.Fatalf("SubmitApproval red-line: %v", err)
	}
	remoteRed, ok := srv.GetApproval(redRec.InstanceCode)
	if !ok {
		t.Fatalf("red-line approval instance not recorded in FakeFeishu")
	}
	if !slices.Equal(remoteRed.ApproverIDs, []string{"ou_chairman", "ou_cto"}) {
		t.Fatalf("red-line approvers = %v, want [ou_chairman ou_cto]", remoteRed.ApproverIDs)
	}
	if strings.Contains(remoteRed.Summary, "sk-secret-planted-1234567890") {
		t.Fatalf("red-line approval summary leaked planted API key: %q", remoteRed.Summary)
	}

	// 2. Release approval #1 (resolved via WebSocket push event) starts waiting release job_rel_ws.
	waitCard := feishu.RenderApprovalWaitingCard(feishu.LocaleEN, conn.Links, feishu.ApprovalWaitingCardData{
		ApprovalID:   "apr_rel_ws",
		ThreadID:     "thr_rel_1",
		Category:     "release",
		ApproverRole: "release_manager",
		Summary:      "Release iOS 2.1.0",
		State:        "pending",
		Deadline:     clock.Now().Add(24 * time.Hour),
	})
	sentCard, err := conn.Client.SendCard(ctx, "open_id", "ou_relmgr_1", waitCard, "uuid-wait-card")
	if err != nil {
		t.Fatalf("SendCard waiting approval: %v", err)
	}

	relWS, err := conn.Approvals.SubmitApproval(ctx, feishu.SubmitApprovalRequest{
		ApprovalID:      "apr_rel_ws",
		Kind:            feishu.ApprovalKindRelease,
		Category:        "release",
		ThreadID:        "thr_rel_1",
		JobID:           "job_rel_ws",
		RequesterOpenID: "ou_dev_1",
		RequesterName:   "Dev",
		Summary:         "Release iOS 2.1.0 build 412",
		CardMessageID:   sentCard.MessageID,
		CardLocale:      feishu.LocaleEN,
	})
	if err != nil {
		t.Fatalf("SubmitApproval release (WS): %v", err)
	}
	remoteRelWS, _ := srv.GetApproval(relWS.InstanceCode)
	if !slices.Equal(remoteRelWS.ApproverIDs, []string{"ou_relmgr_1"}) {
		t.Fatalf("release approvers = %v, want [ou_relmgr_1]", remoteRelWS.ApproverIDs)
	}

	// Resolve in FakeFeishu with WebSocket push.
	srv.ResolveApproval(relWS.InstanceCode, "APPROVED", "ou_relmgr_1", "Looks good to ship", true)

	select {
	case res := <-resolvedCh:
		if res.ApprovalID != "apr_rel_ws" || res.JobID != "job_rel_ws" || res.Decision != feishu.ApprovalDecisionApproved {
			t.Fatalf("unexpected resolution: %+v", res)
		}
		if res.ApproverMemberID != "mem_relmgr" {
			t.Fatalf("ApproverMemberID = %q, want mem_relmgr", res.ApproverMemberID)
		}
	case <-time.After(3 * time.Second):
		t.Fatalf("timed out waiting for OnApprovalResolved from WS push")
	}
	// Wait for the WebSocket event ack so post-resolution card updates have completed.
	_ = srv.WaitAck(3 * time.Second)

	// Polling after WS push must be idempotent (must NOT fire OnApprovalResolved a second time).
	if err := conn.Approvals.PollPending(ctx); err != nil {
		t.Fatalf("PollPending: %v", err)
	}

	mu.Lock()
	wsState := jobStates["job_rel_ws"]
	resCount := len(resolutions)
	mu.Unlock()
	if wsState != "Running" {
		t.Fatalf("job_rel_ws state = %q, want Running", wsState)
	}
	if resCount != 1 {
		t.Fatalf("expected OnApprovalResolved called once for WS release, got %d", resCount)
	}

	// Verify the waiting card was updated in place to Approved.
	cards := srv.base.SentCards()
	if len(cards) != 1 || cards[0].UpdatedCount < 1 || !strings.Contains(cards[0].Content, "Approved") {
		t.Fatalf("expected waiting approval card updated in place to Approved, got %+v", cards)
	}

	// 3. Release approval #2 (resolved in FakeFeishu WITHOUT WS push) is picked up by PollPending.
	relPoll, err := conn.Approvals.SubmitApproval(ctx, feishu.SubmitApprovalRequest{
		ApprovalID: "apr_rel_poll",
		Kind:       feishu.ApprovalKindRelease,
		Category:   "release",
		ThreadID:   "thr_rel_2",
		JobID:      "job_rel_poll",
		Summary:    "Release Android 2.1.0",
	})
	if err != nil {
		t.Fatalf("SubmitApproval release (poll): %v", err)
	}
	srv.ResolveApproval(relPoll.InstanceCode, "APPROVED", "ou_relmgr_1", "Ship Android", false)
	if err := conn.Approvals.PollPending(ctx); err != nil {
		t.Fatalf("PollPending for release #2: %v", err)
	}

	mu.Lock()
	pollState := jobStates["job_rel_poll"]
	mu.Unlock()
	if pollState != "Running" {
		t.Fatalf("job_rel_poll state = %q, want Running after watcher poll", pollState)
	}

	// 4. Advance clock past 24 h deadline: pending red-line approval expires via PollPending.
	clock.Advance(25 * time.Hour)
	if err := conn.Approvals.PollPending(ctx); err != nil {
		t.Fatalf("PollPending expiry: %v", err)
	}
	expiredRec, ok := conn.Approvals.Get("apr_red_1")
	if !ok || expiredRec.State != string(feishu.ApprovalDecisionExpired) {
		t.Fatalf("expected apr_red_1 expired after 24h, got %+v", expiredRec)
	}
}
