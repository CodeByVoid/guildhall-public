package twoperson_test

import (
	"context"
	"errors"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	connect "connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connectproto"

	v1 "github.com/CodeByVoid/guildhall/backend/gen/guildhall/v1"
	"github.com/CodeByVoid/guildhall/backend/internal/audit"
	"github.com/CodeByVoid/guildhall/backend/internal/identity"
	"github.com/CodeByVoid/guildhall/backend/internal/policy"
	"github.com/CodeByVoid/guildhall/backend/internal/store"
	"github.com/CodeByVoid/guildhall/backend/internal/twoperson"
)

type fakeClock struct {
	mu  sync.Mutex
	now time.Time
}

func newFakeClock(t time.Time) *fakeClock { return &fakeClock{now: t.UTC()} }
func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}
func (c *fakeClock) Advance(d time.Duration) {
	c.mu.Lock()
	c.now = c.now.Add(d)
	c.mu.Unlock()
}

type fakeTPNotifier struct {
	mu           sync.Mutex
	requested    []tpReqNotice
	soloStarted  []twoperson.Request
	soloExecuted []twoperson.Request
	resolved     []tpResolvedNotice
}

type tpReqNotice struct {
	req      twoperson.Request
	eligible []string
}

type tpResolvedNotice struct {
	req     twoperson.Request
	outcome string
}

func (n *fakeTPNotifier) NotifyTwoPersonRequested(_ context.Context, req twoperson.Request, eligible []string) error {
	n.mu.Lock()
	n.requested = append(n.requested, tpReqNotice{req: req, eligible: append([]string(nil), eligible...)})
	n.mu.Unlock()
	return nil
}
func (n *fakeTPNotifier) NotifySoloStarted(_ context.Context, req twoperson.Request) error {
	n.mu.Lock()
	n.soloStarted = append(n.soloStarted, req)
	n.mu.Unlock()
	return nil
}
func (n *fakeTPNotifier) NotifySoloExecuted(_ context.Context, req twoperson.Request) error {
	n.mu.Lock()
	n.soloExecuted = append(n.soloExecuted, req)
	n.mu.Unlock()
	return nil
}
func (n *fakeTPNotifier) NotifyTwoPersonResolved(_ context.Context, req twoperson.Request, outcome string) error {
	n.mu.Lock()
	n.resolved = append(n.resolved, tpResolvedNotice{req: req, outcome: outcome})
	n.mu.Unlock()
	return nil
}

type auditAdapter struct {
	log *audit.Log
}

var _ twoperson.TxAuditSink = auditAdapter{}

func (a auditAdapter) Record(ctx context.Context, ev twoperson.AuditEvent) error {
	actor := ev.Actor
	if actor == "" {
		actor = "system"
	}
	_, err := a.log.Append(ctx, audit.Entry{
		Actor:   actor,
		Action:  ev.Action,
		Target:  ev.Target,
		Details: ev.Detail,
	})
	return err
}

func (a auditAdapter) RecordTx(ctx context.Context, w *store.Writer, ev twoperson.AuditEvent) error {
	actor := ev.Actor
	if actor == "" {
		actor = "system"
	}
	_, err := a.log.AppendTx(ctx, w, audit.Entry{
		Actor:   actor,
		Action:  ev.Action,
		Target:  ev.Target,
		Details: ev.Detail,
	})
	return err
}

type idAuditAdapter struct{ log *audit.Log }

func (a idAuditAdapter) Record(ctx context.Context, ev identity.AuditEvent) error {
	actor := ev.Actor
	if actor == "" {
		actor = "system"
	}
	_, err := a.log.Append(ctx, audit.Entry{
		Actor:   actor,
		Action:  ev.Action,
		Target:  ev.Target,
		Details: ev.Detail,
	})
	return err
}

type fakeRoleNotifier struct {
	mu      sync.Mutex
	notices []identity.RoleNotice
}

func (n *fakeRoleNotifier) NotifyRoleChanged(_ context.Context, notice identity.RoleNotice) error {
	n.mu.Lock()
	n.notices = append(n.notices, notice)
	n.mu.Unlock()
	return nil
}

func (n *fakeRoleNotifier) snapshot() []identity.RoleNotice {
	n.mu.Lock()
	defer n.mu.Unlock()
	return append([]identity.RoleNotice(nil), n.notices...)
}

type tpHarness struct {
	t        *testing.T
	store    *store.Store
	auditLog *audit.Log
	clock    *fakeClock
	pol      *policy.Engine
	idSvc    *identity.Service
	mgr      *twoperson.Manager
	tpNotif  *fakeTPNotifier
	idNotif  *fakeRoleNotifier
	reauth   *fakeReauth
}

type fakeReauth struct {
	mu      sync.Mutex
	members map[string]int64
	devices []string
}

func (r *fakeReauth) RevokeDevice(_ context.Context, deviceID string) error {
	r.mu.Lock()
	r.devices = append(r.devices, deviceID)
	r.mu.Unlock()
	return nil
}

func (r *fakeReauth) ReauthorizeMember(_ context.Context, memberID string, rolesVersion int64) error {
	r.mu.Lock()
	if r.members == nil {
		r.members = make(map[string]int64)
	}
	r.members[memberID] = rolesVersion
	r.mu.Unlock()
	return nil
}

func newTPHarness(t *testing.T, deptProjects map[string][]string) *tpHarness {
	t.Helper()
	ctx := context.Background()
	dir := t.TempDir()
	sizes, err := store.SizesForProfile("lean")
	if err != nil {
		t.Fatal(err)
	}
	st, err := store.Open(ctx, store.Options{
		Path:      filepath.Join(dir, "guild.db"),
		BackupDir: filepath.Join(dir, "backups"),
	}.WithSizes(sizes))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })

	clk := newFakeClock(time.Date(2026, 12, 13, 10, 0, 0, 0, time.UTC))
	al, err := audit.Open(st, audit.Options{Now: clk.Now})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = al.Close() })

	var polDept policy.DepartmentProjectsResolver
	var idDept identity.DepartmentProjectsResolver
	if deptProjects != nil {
		polDept = policy.DepartmentProjectsFunc(func(_ context.Context, deptID string) ([]string, error) {
			return append([]string(nil), deptProjects[deptID]...), nil
		})
		idDept = identity.DepartmentProjectsFunc(func(_ context.Context, deptID string) ([]string, error) {
			return append([]string(nil), deptProjects[deptID]...), nil
		})
	}

	pol, err := policy.New(ctx, policy.Options{
		Store:              st,
		DepartmentProjects: polDept,
		Now:                clk.Now,
	})
	if err != nil {
		t.Fatal(err)
	}

	idNotif := &fakeRoleNotifier{}
	reauth := &fakeReauth{}
	sessionKey := make([]byte, 32)
	for i := range sessionKey {
		sessionKey[i] = byte(i + 1)
	}
	idSvc, err := identity.New(ctx, st, identity.ServiceConfig{
		SessionKey: sessionKey,
	}, identity.Deps{
		Audit:              idAuditAdapter{al},
		Reauthorizer:       reauth,
		Notifier:           idNotif,
		DepartmentProjects: idDept,
		Now:                clk.Now,
	})
	if err != nil {
		t.Fatal(err)
	}

	tpNotif := &fakeTPNotifier{}
	mgr, err := twoperson.New(st, pol, twoperson.Options{
		Audit:    auditAdapter{al},
		Notifier: tpNotif,
		Now:      clk.Now,
	})
	if err != nil {
		t.Fatal(err)
	}
	twoperson.RegisterIdentityExecutors(mgr, idSvc)
	idSvc.SetTwoPerson(twoperson.NewIdentityCoordinator(mgr))

	return &tpHarness{
		t:        t,
		store:    st,
		auditLog: al,
		clock:    clk,
		pol:      pol,
		idSvc:    idSvc,
		mgr:      mgr,
		tpNotif:  tpNotif,
		idNotif:  idNotif,
		reauth:   reauth,
	}
}

func (h *tpHarness) seedMember(id, name string, isOwner bool, grants ...identity.RoleGrant) {
	h.t.Helper()
	ctx := context.Background()
	nowMs := h.clock.Now().UnixMilli()
	err := h.store.Tx(ctx, func(w *store.Writer) error {
		if _, err := w.ExecContext(ctx,
			`INSERT INTO member (id, feishu_open_id, name, status) VALUES (?, ?, ?, 'active')`,
			id, "ou_"+id, name); err != nil {
			return err
		}
		if isOwner {
			if _, err := w.ExecContext(ctx,
				`INSERT INTO hub_owner (id, member_id, since) VALUES (1, ?, ?)`,
				id, nowMs); err != nil {
				return err
			}
		}
		for _, g := range grants {
			var expVal any
			if g.ExpiresAt != nil {
				expVal = *g.ExpiresAt
			}
			grantedBy := g.GrantedBy
			if grantedBy == "" {
				grantedBy = "seed"
			}
			at := g.GrantedAt
			if at == 0 {
				at = nowMs
			}
			if _, err := w.ExecContext(ctx,
				`INSERT INTO role_grant (member_id, role, scope, granted_by, at, expires_at, reason) VALUES (?, ?, ?, ?, ?, ?, ?)`,
				id, string(g.Role), g.Scope, grantedBy, at, expVal, g.Reason); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		h.t.Fatalf("seedMember %s: %v", id, err)
	}
}

func (h *tpHarness) countAudit(action string) int {
	h.t.Helper()
	var n int
	if err := h.store.Read(context.Background(), func(r *store.Reader) error {
		return r.QueryRowContext(context.Background(), `SELECT COUNT(*) FROM audit WHERE action = ?`, action).Scan(&n)
	}); err != nil {
		h.t.Fatalf("count audit %s: %v", action, err)
	}
	return n
}

func (h *tpHarness) countHubEvent(eventType string) int {
	h.t.Helper()
	var n int
	if err := h.store.Read(context.Background(), func(r *store.Reader) error {
		return r.QueryRowContext(context.Background(), `SELECT COUNT(*) FROM event WHERE topic = 'hub' AND type = ?`, eventType).Scan(&n)
	}); err != nil {
		h.t.Fatalf("count hub event %s: %v", eventType, err)
	}
	return n
}

func (h *tpHarness) verifyAuditChain() {
	h.t.Helper()
	if _, err := audit.Verify(context.Background(), h.store); err != nil {
		h.t.Fatalf("audit hash chain verification failed: %v", err)
	}
}

func TestTwoPersonAllNineActionsAndSecondPersonRules(t *testing.T) {
	h := newTPHarness(t, nil)
	ctx := context.Background()

	// Seed rich roster: owner+super_admin, super_admin2, admin1, admin2, rm1, rm2, plain member.
	h.seedMember("mem_owner", "Owner", true,
		identity.RoleGrant{Role: identity.RoleMember, Scope: "all"},
		identity.RoleGrant{Role: identity.RoleSuperAdmin, Scope: "all"},
	)
	h.seedMember("mem_sa2", "SuperAdmin2", false,
		identity.RoleGrant{Role: identity.RoleMember, Scope: "all"},
		identity.RoleGrant{Role: identity.RoleSuperAdmin, Scope: "all"},
	)
	h.seedMember("mem_admin1", "Admin1", false,
		identity.RoleGrant{Role: identity.RoleMember, Scope: "all"},
		identity.RoleGrant{Role: identity.RoleAdmin, Scope: "all"},
	)
	h.seedMember("mem_admin2", "Admin2", false,
		identity.RoleGrant{Role: identity.RoleMember, Scope: "all"},
		identity.RoleGrant{Role: identity.RoleAdmin, Scope: "all"},
	)
	h.seedMember("mem_rm1", "RM1", false,
		identity.RoleGrant{Role: identity.RoleMember, Scope: "all"},
		identity.RoleGrant{Role: identity.RoleReleaseManager, Scope: "all"},
	)
	h.seedMember("mem_rm2", "RM2", false,
		identity.RoleGrant{Role: identity.RoleMember, Scope: "all"},
		identity.RoleGrant{Role: identity.RoleReleaseManager, Scope: "all"},
	)

	var executed []string
	for _, action := range []string{
		twoperson.ActionOwnershipTransfer,
		twoperson.ActionSigningMaintenance,
		twoperson.ActionDeleteOrganization,
		twoperson.ActionRotateHubAgeIdentity,
		twoperson.ActionReplaceArchiveCredentials,
		twoperson.ActionReplaceBackupCredentials,
	} {
		act := action
		h.mgr.RegisterExecutor(act, twoperson.ActionExecutorFunc(func(_ context.Context, _ *store.Writer, req twoperson.Request) (string, func(context.Context), error) {
			executed = append(executed, act+":"+req.Target)
			return "ok:" + act, nil, nil
		}))
	}

	cases := []struct {
		name          string
		action        string
		wantCanonAct  string
		target        string
		initiator     string
		badConfirmer  string
		badReason     string
		goodConfirmer string
		needsSuper    bool
	}{
		{
			name:          "rotate_hub_age_identity (*)",
			action:        twoperson.ActionRotateHubAgeIdentity,
			wantCanonAct:  twoperson.ActionRotateHubAgeIdentity,
			target:        "hub",
			initiator:     "mem_owner",
			badConfirmer:  "mem_admin1",
			badReason:     twoperson.ReasonSuperAdminOnly,
			goodConfirmer: "mem_sa2",
			needsSuper:    true,
		},
		{
			name:          "change_archive_credentials alias (*)",
			action:        "change_archive_credentials",
			wantCanonAct:  twoperson.ActionReplaceArchiveCredentials,
			target:        "archive:default",
			initiator:     "mem_sa2",
			badConfirmer:  "mem_admin1",
			badReason:     twoperson.ReasonSuperAdminOnly,
			goodConfirmer: "mem_owner",
			needsSuper:    true,
		},
		{
			name:          "change_backup_credentials alias (*)",
			action:        "change_backup_credentials",
			wantCanonAct:  twoperson.ActionReplaceBackupCredentials,
			target:        "bkt_01",
			initiator:     "mem_owner",
			badConfirmer:  "mem_admin2",
			badReason:     twoperson.ReasonSuperAdminOnly,
			goodConfirmer: "mem_sa2",
			needsSuper:    true,
		},
		{
			name:          "delete_organization (admin_level)",
			action:        twoperson.ActionDeleteOrganization,
			wantCanonAct:  twoperson.ActionDeleteOrganization,
			target:        "org_01",
			initiator:     "mem_admin1",
			badConfirmer:  "mem_rm1",
			badReason:     twoperson.ReasonRole,
			goodConfirmer: "mem_admin2",
			needsSuper:    false,
		},
		{
			name:          "signing_maintenance (R6: rm or owner)",
			action:        twoperson.ActionSigningMaintenance,
			wantCanonAct:  twoperson.ActionSigningMaintenance,
			target:        "match/apple",
			initiator:     "mem_rm1",
			badConfirmer:  "mem_sa2", // R6/ADR 0085: non-owner super_admin without release_manager refused!
			badReason:     twoperson.ReasonReleaseManagerRequired,
			goodConfirmer: "mem_rm2",
			needsSuper:    false,
		},
		{
			name:          "ownership_transfer (target accepts)",
			action:        twoperson.ActionOwnershipTransfer,
			wantCanonAct:  twoperson.ActionOwnershipTransfer,
			target:        "mem_sa2",
			initiator:     "mem_owner",
			badConfirmer:  "mem_admin1",
			badReason:     twoperson.ReasonRole,
			goodConfirmer: "mem_sa2",
			needsSuper:    false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req, err := h.mgr.Request(ctx, twoperson.RequestInput{
				Action:      tc.action,
				Target:      tc.target,
				Reason:      "routine two-person test",
				InitiatorID: tc.initiator,
				ClientKind:  identity.ClientKindMacOS,
			})
			if err != nil {
				t.Fatalf("Request(%s): %v", tc.action, err)
			}
			if req.Action != tc.wantCanonAct || req.State != twoperson.StatePending || req.NeedsSuperAdmin != tc.needsSuper {
				t.Fatalf("unexpected request: %+v", req)
			}

			// Duplicate open request rejected with two_person_pending.
			_, err = h.mgr.Request(ctx, twoperson.RequestInput{
				Action:      tc.action,
				Target:      tc.target,
				Reason:      "duplicate",
				InitiatorID: tc.initiator,
			})
			if !errors.Is(err, twoperson.ErrTwoPersonPending) || twoperson.ReasonOf(err) != twoperson.ReasonTwoPersonPending {
				t.Fatalf("duplicate Request err = %v, want ErrTwoPersonPending", err)
			}

			// Initiator self-confirm ALWAYS refused with canonical self_confirm (ADR 0013).
			_, err = h.mgr.Confirm(ctx, twoperson.ConfirmInput{
				RequestID:  req.ID,
				ActorID:    tc.initiator,
				ClientKind: identity.ClientKindMacOS,
			})
			if !errors.Is(err, twoperson.ErrSelfConfirm) || twoperson.ReasonOf(err) != "self_confirm" {
				t.Fatalf("self Confirm err = %v (reason %q), want self_confirm", err, twoperson.ReasonOf(err))
			}

			// Mobile/H5 confirmation refused with desktop_required (R30/R36).
			for _, mobile := range []identity.ClientKind{identity.ClientKindIOS, identity.ClientKindIPadOS, identity.ClientKindAndroid, identity.ClientKindH5} {
				_, err = h.mgr.Confirm(ctx, twoperson.ConfirmInput{
					RequestID:  req.ID,
					ActorID:    tc.goodConfirmer,
					ClientKind: mobile,
				})
				if !errors.Is(err, twoperson.ErrDesktopRequired) || twoperson.ReasonOf(err) != "desktop_required" {
					t.Fatalf("mobile (%s) Confirm err = %v, want desktop_required", mobile, err)
				}
			}

			// Ineligible confirmer refused with expected canonical reason.
			_, err = h.mgr.Confirm(ctx, twoperson.ConfirmInput{
				RequestID:  req.ID,
				ActorID:    tc.badConfirmer,
				ClientKind: identity.ClientKindMacOS,
			})
			if twoperson.ReasonOf(err) != tc.badReason {
				t.Fatalf("bad confirmer err = %v (reason %q), want %q", err, twoperson.ReasonOf(err), tc.badReason)
			}

			// Eligible confirmer succeeds and runs executor atomically.
			done, err := h.mgr.Confirm(ctx, twoperson.ConfirmInput{
				RequestID:  req.ID,
				ActorID:    tc.goodConfirmer,
				ClientKind: identity.ClientKindMacOS,
			})
			if err != nil {
				t.Fatalf("good Confirm(%s): %v", tc.action, err)
			}
			if done.State != twoperson.StateDone || done.SecondID != tc.goodConfirmer || done.SecondAt == nil {
				t.Fatalf("confirmed request state = %+v", done)
			}
		})
	}

	if len(executed) != len(cases) {
		t.Fatalf("executed %d actions, want %d: %v", len(executed), len(cases), executed)
	}
	h.verifyAuditChain()
}

func TestTwoPersonExpiryDeclineSecretRejectionAndConcurrentConfirmRace(t *testing.T) {
	h := newTPHarness(t, nil)
	ctx := context.Background()

	h.seedMember("mem_owner", "Owner", true,
		identity.RoleGrant{Role: identity.RoleMember, Scope: "all"},
		identity.RoleGrant{Role: identity.RoleSuperAdmin, Scope: "all"},
	)
	h.seedMember("mem_sa2", "SuperAdmin2", false,
		identity.RoleGrant{Role: identity.RoleMember, Scope: "all"},
		identity.RoleGrant{Role: identity.RoleSuperAdmin, Scope: "all"},
	)
	h.seedMember("mem_sa3", "SuperAdmin3", false,
		identity.RoleGrant{Role: identity.RoleMember, Scope: "all"},
		identity.RoleGrant{Role: identity.RoleSuperAdmin, Scope: "all"},
	)

	// 1. Secret values in payload are rejected; secret_ref is allowed.
	if _, err := h.mgr.Request(ctx, twoperson.RequestInput{
		Action:      twoperson.ActionReplaceArchiveCredentials,
		Target:      "archive",
		Payload:     map[string]any{"api_key": "sk-secret-value"},
		InitiatorID: "mem_owner",
	}); !errors.Is(err, twoperson.ErrInvalidArgument) {
		t.Fatalf("secret payload err = %v, want ErrInvalidArgument", err)
	}

	// 2. Request expires after 24 hours; Sweep transitions to expired and audits two_person.expired.
	expReq, err := h.mgr.Request(ctx, twoperson.RequestInput{
		Action:      twoperson.ActionReplaceArchiveCredentials,
		Target:      "archive",
		Payload:     map[string]any{"secret_ref": "secrets/archive/token"},
		InitiatorID: "mem_owner",
	})
	if err != nil {
		t.Fatalf("Request with secret_ref: %v", err)
	}
	h.clock.Advance(24*time.Hour + time.Minute)
	rep, err := h.mgr.Sweep(ctx)
	if err != nil {
		t.Fatalf("Sweep: %v", err)
	}
	if len(rep.ExpiredIDs) != 1 || rep.ExpiredIDs[0] != expReq.ID {
		t.Fatalf("Sweep ExpiredIDs = %v, want [%s]", rep.ExpiredIDs, expReq.ID)
	}
	gotExp, err := h.mgr.Get(ctx, expReq.ID)
	if err != nil || gotExp.State != twoperson.StateExpired {
		t.Fatalf("expired request = %+v, err = %v", gotExp, err)
	}
	if h.countAudit("two_person.expired") == 0 || h.countHubEvent("twoperson.expired") == 0 {
		t.Fatalf("expected two_person.expired audit and twoperson.expired hub event")
	}

	// 3. Decline flow audits two_person.declined and cancels execution.
	decReq, err := h.mgr.Request(ctx, twoperson.RequestInput{
		Action:      twoperson.ActionRotateHubAgeIdentity,
		Target:      "hub",
		InitiatorID: "mem_owner",
	})
	if err != nil {
		t.Fatalf("Request rotate: %v", err)
	}
	declined, err := h.mgr.Decline(ctx, twoperson.DeclineInput{
		RequestID:  decReq.ID,
		ActorID:    "mem_sa2",
		Reason:     "wait until maintenance window",
		ClientKind: identity.ClientKindMacOS,
	})
	if err != nil {
		t.Fatalf("Decline: %v", err)
	}
	if declined.State != twoperson.StateCancelled || h.countAudit("two_person.declined") == 0 {
		t.Fatalf("declined = %+v, audit count = %d", declined, h.countAudit("two_person.declined"))
	}

	// 4. Concurrent confirmations execute the underlying action AT MOST ONCE (Master Plan C7).
	var execCount atomic.Int32
	h.mgr.RegisterExecutor(twoperson.ActionRotateHubAgeIdentity, twoperson.ActionExecutorFunc(
		func(_ context.Context, _ *store.Writer, _ twoperson.Request) (string, func(context.Context), error) {
			execCount.Add(1)
			return "rotated", nil, nil
		},
	))
	raceReq, err := h.mgr.Request(ctx, twoperson.RequestInput{
		Action:      twoperson.ActionRotateHubAgeIdentity,
		Target:      "hub",
		InitiatorID: "mem_owner",
	})
	if err != nil {
		t.Fatalf("Request race: %v", err)
	}

	confirmers := []string{"mem_sa2", "mem_sa3", "mem_sa2", "mem_sa3", "mem_sa2", "mem_sa3"}
	var wg sync.WaitGroup
	var okCount atomic.Int32
	for _, cid := range confirmers {
		wg.Add(1)
		go func(actor string) {
			defer wg.Done()
			if _, cerr := h.mgr.Confirm(ctx, twoperson.ConfirmInput{
				RequestID:  raceReq.ID,
				ActorID:    actor,
				ClientKind: identity.ClientKindMacOS,
			}); cerr == nil {
				okCount.Add(1)
			}
		}(cid)
	}
	wg.Wait()
	if okCount.Load() != 1 || execCount.Load() != 1 {
		t.Fatalf("concurrent confirm: ok=%d exec=%d, want 1 and 1", okCount.Load(), execCount.Load())
	}
	h.verifyAuditChain()
}

func TestTwoPersonConnectRPCHandler(t *testing.T) {
	h := newTPHarness(t, nil)
	ctx := context.Background()

	h.seedMember("mem_owner", "Owner", true,
		identity.RoleGrant{Role: identity.RoleMember, Scope: "all"},
		identity.RoleGrant{Role: identity.RoleSuperAdmin, Scope: "all"},
	)
	h.seedMember("mem_sa2", "SuperAdmin2", false,
		identity.RoleGrant{Role: identity.RoleMember, Scope: "all"},
		identity.RoleGrant{Role: identity.RoleSuperAdmin, Scope: "all"},
	)
	h.seedMember("mem_target", "Target", false,
		identity.RoleGrant{Role: identity.RoleMember, Scope: "all"},
	)

	// Initiate via identity.AuthHandler.GrantRole (super_admin -> pending two-person).
	authH := identity.NewAuthHandler(h.idSvc)
	tpH := twoperson.NewAdminHandler(h.mgr)

	ownerCtx := identity.WithSession(ctx, identity.Session{MemberID: "mem_owner", ClientKind: identity.ClientKindMacOS})
	grantResp, err := authH.GrantRole(ownerCtx, &v1.GrantRoleRequest{
		MemberId: "mem_target",
		Role:     v1.Role_ROLE_SUPER_ADMIN,
		Scope:    "all",
		Reason:   "Promote target to super_admin",
	})
	if err != nil {
		t.Fatalf("GrantRole(super_admin) RPC: %v", err)
	}
	if grantResp.GetGrant() != nil || grantResp.GetTwoPerson() == nil {
		t.Fatalf("expected TwoPersonPending without immediate Grant, got %+v", grantResp)
	}
	reqID := grantResp.GetTwoPerson().GetTwoPersonRequestId()

	// ListTwoPersonActions returns the pending request.
	sa2Ctx := identity.WithSession(ctx, identity.Session{MemberID: "mem_sa2", ClientKind: identity.ClientKindMacOS})
	listResp, err := tpH.ListTwoPersonActions(sa2Ctx, &v1.ListTwoPersonActionsRequest{
		State: []v1.TwoPersonState{v1.TwoPersonState_TWO_PERSON_STATE_PENDING},
	})
	if err != nil {
		t.Fatalf("ListTwoPersonActions: %v", err)
	}
	if len(listResp.GetRequests()) != 1 || listResp.GetRequests()[0].GetId() != reqID {
		t.Fatalf("ListTwoPersonActions = %+v, want [%s]", listResp.GetRequests(), reqID)
	}

	// Self-confirm via Connect RPC returns CodePermissionDenied + canonical ErrorDetail.Reason == "self_confirm".
	_, err = tpH.ConfirmTwoPersonAction(ownerCtx, &v1.ConfirmTwoPersonActionRequest{RequestId: reqID})
	assertConnectError(t, err, connect.CodePermissionDenied, "self_confirm")

	// Mobile confirm via Connect RPC returns desktop_required.
	sa2MobileCtx := identity.WithSession(ctx, identity.Session{MemberID: "mem_sa2", ClientKind: identity.ClientKindIOS})
	_, err = tpH.ConfirmTwoPersonAction(sa2MobileCtx, &v1.ConfirmTwoPersonActionRequest{RequestId: reqID})
	assertConnectError(t, err, connect.CodePermissionDenied, "desktop_required")

	// Second super_admin confirms on desktop -> target now holds super_admin!
	confResp, err := tpH.ConfirmTwoPersonAction(sa2Ctx, &v1.ConfirmTwoPersonActionRequest{RequestId: reqID})
	if err != nil {
		t.Fatalf("ConfirmTwoPersonAction: %v", err)
	}
	if confResp.GetRequest().GetState() != v1.TwoPersonState_TWO_PERSON_STATE_DONE {
		t.Fatalf("confirmed state = %v, want DONE", confResp.GetRequest().GetState())
	}
	roles, err := h.idSvc.RolesOf(ctx, "mem_target")
	if err != nil {
		t.Fatal(err)
	}
	hasSA := false
	for _, g := range roles {
		if g.Role == identity.RoleSuperAdmin && g.Scope == "all" {
			hasSA = true
		}
	}
	if !hasSA {
		t.Fatalf("target should hold super_admin after confirmation, got %+v", roles)
	}
	h.verifyAuditChain()
}

func assertConnectError(t *testing.T, err error, wantCode connect.Code, wantReason string) {
	t.Helper()
	if err == nil {
		t.Fatalf("got nil error, want (%v, %q)", wantCode, wantReason)
	}
	var ce *connect.Error
	if !errors.As(err, &ce) {
		t.Fatalf("expected *connect.Error, got %T: %v", err, err)
	}
	if ce.Code() != wantCode {
		t.Fatalf("connect code = %v, want %v (err=%v)", ce.Code(), wantCode, err)
	}
	gotReason := ""
	for _, d := range ce.Details() {
		if msg, derr := connectproto.UnmarshalErrorDetail(d); derr == nil {
			if ed, ok := msg.(*v1.ErrorDetail); ok {
				gotReason = ed.GetReason()
				break
			}
		}
	}
	if gotReason != wantReason {
		t.Fatalf("ErrorDetail.Reason = %q, want %q", gotReason, wantReason)
	}
}
