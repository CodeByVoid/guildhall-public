package members_test

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	connect "connectrpc.com/connect/v2"
	"google.golang.org/protobuf/proto"

	v1 "github.com/CodeByVoid/guildhall/backend/gen/guildhall/v1"
	"github.com/CodeByVoid/guildhall/backend/internal/feishu"
	"github.com/CodeByVoid/guildhall/backend/internal/identity"
	"github.com/CodeByVoid/guildhall/backend/internal/members"
	"github.com/CodeByVoid/guildhall/backend/internal/outbox"
	"github.com/CodeByVoid/guildhall/backend/internal/secrets"
	"github.com/CodeByVoid/guildhall/backend/internal/store"
	"github.com/CodeByVoid/guildhall/backend/internal/testkit"
)

func TestUpdateMemberValidationLanguageR22AndVersionConflict(t *testing.T) {
	h := newWP181Harness(t, nil)
	ctx := context.Background()
	h.seedOrgAndProject("org_1", "prj_a")
	h.seedOrgAndProject("org_1", "prj_b")

	ownerU := testkit.FeishuUser{OpenID: "ou_owner", UnionID: "on_owner", Name: "Owner", Locale: "en"}
	devU := testkit.FeishuUser{OpenID: "ou_dev", UnionID: "on_dev", Name: "Dev", Locale: "en"}

	if _, err := h.idSvc.InitOwner(ctx, identity.InitOwnerInput{
		OrgName: "Guild", FeishuOpenID: ownerU.OpenID, FeishuUnionID: ownerU.UnionID, Name: ownerU.Name, Language: "en",
	}); err != nil {
		t.Fatal(err)
	}
	ownerLogin, err := h.signIn(ownerU, v1.ClientKind_CLIENT_KIND_MACOS)
	if err != nil {
		t.Fatal(err)
	}
	ownerCtx := h.bearerCtx(ownerLogin.GetAccessToken())

	prov, err := h.adminCli.ProvisionMember(ownerCtx, &v1.ProvisionMemberRequest{
		IdempotencyKey: "u-prov",
		FeishuOpenId:   devU.OpenID,
		FeishuUnionId:  devU.UnionID,
		Name:           devU.Name,
		Language:       proto.String("en"),
		ProjectIds:     []string{"prj_a"},
		SendInvite:     proto.Bool(false),
	})
	if err != nil {
		t.Fatal(err)
	}
	devID := prov.GetMember().GetId()
	v1Num := prov.GetMember().GetVersion()

	// R22: zh-CN normalizes to zh-Hans; department and project_ids update atomically.
	updResp, err := h.adminCli.UpdateMember(ownerCtx, &v1.UpdateMemberRequest{
		IdempotencyKey:  "u-upd-1",
		MemberId:        devID,
		ExpectedVersion: v1Num,
		Patch: &v1.MemberPatch{
			Name:          proto.String("Dev Updated"),
			DepartmentId:  proto.String("od_mobile"),
			Language:      proto.String("zh-CN"),
			SetProjectIds: true,
			ProjectIds:    []string{"prj_b", "prj_a", "prj_b"},
		},
	})
	if err != nil {
		t.Fatalf("UpdateMember: %v", err)
	}
	m := updResp.GetMember()
	if m.GetName() != "Dev Updated" || m.GetDepartmentId() != "od_mobile" || m.GetLanguage() != "zh-Hans" {
		t.Fatalf("unexpected updated member: %+v", m)
	}
	if len(m.GetProjectIds()) != 2 || m.GetProjectIds()[0] != "prj_a" || m.GetProjectIds()[1] != "prj_b" {
		t.Fatalf("unexpected project_ids: %+v", m.GetProjectIds())
	}
	if m.GetVersion() != v1Num+1 {
		t.Fatalf("version = %d, want %d", m.GetVersion(), v1Num+1)
	}

	// Unsupported language rejected with invalid_argument.
	_, err = h.adminCli.UpdateMember(ownerCtx, &v1.UpdateMemberRequest{
		IdempotencyKey:  "u-upd-bad-lang",
		MemberId:        devID,
		ExpectedVersion: m.GetVersion(),
		Patch:           &v1.MemberPatch{Language: proto.String("fr-FR")},
	})
	assertConnectErr(t, err, connect.CodeInvalidArgument, "")

	// Stale expected_version fails with aborted/version_conflict carrying serialized current Member.
	_, err = h.adminCli.UpdateMember(ownerCtx, &v1.UpdateMemberRequest{
		IdempotencyKey:  "u-upd-conflict",
		MemberId:        devID,
		ExpectedVersion: v1Num, // stale!
		Patch:           &v1.MemberPatch{Language: proto.String("en")},
	})
	det := assertConnectErr(t, err, connect.CodeAborted, members.ReasonVersionConflict)
	if det.GetCurrentEntityType() != "guildhall.v1.Member" || len(det.GetCurrentEntity()) == 0 {
		t.Fatalf("expected CurrentEntity in version_conflict detail, got %+v", det)
	}
	var curProto v1.Member
	if err := proto.Unmarshal(det.GetCurrentEntity(), &curProto); err != nil {
		t.Fatalf("unmarshal CurrentEntity: %v", err)
	}
	if curProto.GetVersion() != m.GetVersion() || curProto.GetName() != "Dev Updated" {
		t.Fatalf("unexpected CurrentEntity: %+v", &curProto)
	}

	h.verifyAuditChain()
}

func TestListMembersScopingFiltersAndPagination(t *testing.T) {
	h := newWP181Harness(t, &harnessOpts{
		deptProjs: map[string][]string{"od_eng": {"prj_a"}},
	})
	ctx := context.Background()
	h.seedOrgAndProject("org_1", "prj_a")
	h.seedOrgAndProject("org_1", "prj_b")

	ownerU := testkit.FeishuUser{OpenID: "ou_o", UnionID: "on_o", Name: "Owner", Locale: "en"}
	leadU := testkit.FeishuUser{OpenID: "ou_lead", UnionID: "on_lead", Name: "Lead A", Locale: "en"}
	devAU := testkit.FeishuUser{OpenID: "ou_deva", UnionID: "on_deva", Name: "Dev Alpha", Locale: "en"}
	devBU := testkit.FeishuUser{OpenID: "ou_devb", UnionID: "on_devb", Name: "Dev Beta", Locale: "en"}

	if _, err := h.idSvc.InitOwner(ctx, identity.InitOwnerInput{
		OrgName: "Guild", FeishuOpenID: ownerU.OpenID, FeishuUnionID: ownerU.UnionID, Name: ownerU.Name, Language: "en",
	}); err != nil {
		t.Fatal(err)
	}
	ownerLogin, err := h.signIn(ownerU, v1.ClientKind_CLIENT_KIND_MACOS)
	if err != nil {
		t.Fatal(err)
	}
	ownerCtx := h.bearerCtx(ownerLogin.GetAccessToken())

	provLead, err := h.adminCli.ProvisionMember(ownerCtx, &v1.ProvisionMemberRequest{
		IdempotencyKey: "l-lead",
		FeishuOpenId:   leadU.OpenID,
		FeishuUnionId:  leadU.UnionID,
		Name:           leadU.Name,
		Roles:          []*v1.RoleGrantInput{{Role: v1.Role_ROLE_LEAD, Scope: "project:prj_a"}},
		ProjectIds:     []string{"prj_a"},
		SendInvite:     proto.Bool(false),
	})
	if err != nil {
		t.Fatal(err)
	}
	provDevA, err := h.adminCli.ProvisionMember(ownerCtx, &v1.ProvisionMemberRequest{
		IdempotencyKey: "l-deva",
		FeishuOpenId:   devAU.OpenID,
		FeishuUnionId:  devAU.UnionID,
		Name:           devAU.Name,
		DepartmentId:   proto.String("od_eng"),
		Roles:          []*v1.RoleGrantInput{{Role: v1.Role_ROLE_DEVELOPER, Scope: "project:prj_a"}},
		ProjectIds:     []string{"prj_a"},
		SendInvite:     proto.Bool(false),
	})
	if err != nil {
		t.Fatal(err)
	}
	provDevB, err := h.adminCli.ProvisionMember(ownerCtx, &v1.ProvisionMemberRequest{
		IdempotencyKey: "l-devb",
		FeishuOpenId:   devBU.OpenID,
		FeishuUnionId:  devBU.UnionID,
		Name:           devBU.Name,
		DepartmentId:   proto.String("od_ops"),
		Roles:          []*v1.RoleGrantInput{{Role: v1.Role_ROLE_DEVELOPER, Scope: "project:prj_b"}},
		ProjectIds:     []string{"prj_b"},
		SendInvite:     proto.Bool(false),
	})
	if err != nil {
		t.Fatal(err)
	}

	leadLogin, err := h.signIn(leadU, v1.ClientKind_CLIENT_KIND_MACOS)
	if err != nil {
		t.Fatal(err)
	}
	devALogin, err := h.signIn(devAU, v1.ClientKind_CLIENT_KIND_MACOS)
	if err != nil {
		t.Fatal(err)
	}

	// Project lead of prj_a sees prj_a members (Lead A + Dev Alpha), not Dev Beta; cannot search Feishu candidates.
	leadList, err := h.adminCli.ListMembers(h.bearerCtx(leadLogin.GetAccessToken()), &v1.AdminServiceListMembersRequest{})
	if err != nil {
		t.Fatalf("lead ListMembers: %v", err)
	}
	if len(leadList.GetMembers()) != 2 {
		t.Fatalf("lead should see 2 prj_a members, got %d", len(leadList.GetMembers()))
	}
	_, err = h.adminCli.ListMembers(h.bearerCtx(leadLogin.GetAccessToken()), &v1.AdminServiceListMembersRequest{
		Query:                   "x",
		IncludeFeishuCandidates: true,
	})
	assertConnectErr(t, err, connect.CodePermissionDenied, members.ReasonRole)

	// Regular developer sees only themselves.
	devList, err := h.adminCli.ListMembers(h.bearerCtx(devALogin.GetAccessToken()), &v1.AdminServiceListMembersRequest{})
	if err != nil {
		t.Fatalf("dev ListMembers: %v", err)
	}
	if len(devList.GetMembers()) != 1 || devList.GetMembers()[0].GetId() != provDevA.GetMember().GetId() {
		t.Fatalf("regular member should see only self, got %+v", devList.GetMembers())
	}

	// Admin filters by state=INVITED and pagination (page_size=2).
	invOnly, err := h.adminCli.ListMembers(ownerCtx, &v1.AdminServiceListMembersRequest{
		State: []v1.MemberStatus{v1.MemberStatus_MEMBER_STATUS_INVITED},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(invOnly.GetMembers()) != 1 || invOnly.GetMembers()[0].GetId() != provDevB.GetMember().GetId() {
		t.Fatalf("expected only Dev Beta invited, got %+v", invOnly.GetMembers())
	}

	page1, err := h.adminCli.ListMembers(ownerCtx, &v1.AdminServiceListMembersRequest{PageSize: 2})
	if err != nil || len(page1.GetMembers()) != 2 || page1.GetNextPageToken() == "" {
		t.Fatalf("page1 = (%d, %q), err=%v", len(page1.GetMembers()), page1.GetNextPageToken(), err)
	}
	page2, err := h.adminCli.ListMembers(ownerCtx, &v1.AdminServiceListMembersRequest{
		PageSize:  2,
		PageToken: page1.GetNextPageToken(),
	})
	if err != nil || len(page2.GetMembers()) != 2 || page2.GetNextPageToken() != "" {
		t.Fatalf("page2 = (%d, %q), err=%v", len(page2.GetMembers()), page2.GetNextPageToken(), err)
	}
	_ = provLead
}

func TestResendInviteAndCancelOwnershipTransferAndH5Reauth(t *testing.T) {
	h := newWP181Harness(t, nil)
	ctx := context.Background()

	ownerU := testkit.FeishuUser{OpenID: "ou_o", UnionID: "on_o", Name: "Owner", Locale: "en"}
	invU := testkit.FeishuUser{OpenID: "ou_inv", UnionID: "on_inv", Name: "Invited User", Locale: "zh-Hans"}
	sa2U := testkit.FeishuUser{OpenID: "ou_sa2", UnionID: "on_sa2", Name: "SuperTwo", Locale: "en"}

	initRes, err := h.idSvc.InitOwner(ctx, identity.InitOwnerInput{
		OrgName: "Guild", FeishuOpenID: ownerU.OpenID, FeishuUnionID: ownerU.UnionID, Name: ownerU.Name, Language: "en",
	})
	if err != nil {
		t.Fatal(err)
	}
	ownerLogin, err := h.signIn(ownerU, v1.ClientKind_CLIENT_KIND_MACOS)
	if err != nil {
		t.Fatal(err)
	}
	ownerCtx := h.bearerCtx(ownerLogin.GetAccessToken())

	// Provision invited user -> sends first card.
	prov, err := h.adminCli.ProvisionMember(ownerCtx, &v1.ProvisionMemberRequest{
		IdempotencyKey: "r-prov",
		FeishuOpenId:   invU.OpenID,
		FeishuUnionId:  invU.UnionID,
		Name:           invU.Name,
		Language:       proto.String("zh-Hans"),
	})
	if err != nil {
		t.Fatal(err)
	}
	invID := prov.GetMember().GetId()

	// Immediate resend within 60 m is refused.
	if _, err := h.membersSvc.ResendInvite(ctx, initRes.Member.ID, invID, identity.ClientKindMacOS); !errors.Is(err, members.ErrInvalidArgument) {
		t.Fatalf("expected ErrInvalidArgument on immediate resend, got %v", err)
	}

	// After 61 minutes, resend updates first card to "Invite resent" and sends a second card.
	h.clock.Advance(61 * time.Minute)
	if _, err := h.membersSvc.ResendInvite(ctx, initRes.Member.ID, invID, identity.ClientKindMacOS); err != nil {
		t.Fatalf("ResendInvite after 61m: %v", err)
	}
	cards := h.feishuSrv.SentCards()
	if len(cards) != 2 {
		t.Fatalf("expected 2 invite cards after resend, got %d", len(cards))
	}
	if cards[0].UpdatedCount != 1 || !strings.Contains(cards[0].Content, "Invite resent") {
		t.Fatalf("expected first invite card updated to Invite resent, got %+v", cards[0])
	}

	// Provision sa2 and test CancelOwnershipTransfer + H5 reauth requirement on AcceptOwnershipTransfer.
	ownerRef, err := h.authCli.Refresh(ctx, &v1.RefreshRequest{
		RefreshToken: ownerLogin.GetRefreshToken(),
		DeviceId:     ownerLogin.GetDeviceId(),
	})
	if err != nil {
		t.Fatal(err)
	}
	ownerCtx = h.bearerCtx(ownerRef.GetAccessToken())

	provSA2, err := h.adminCli.ProvisionMember(ownerCtx, &v1.ProvisionMemberRequest{
		IdempotencyKey: "r-sa2",
		FeishuOpenId:   sa2U.OpenID,
		FeishuUnionId:  sa2U.UnionID,
		Name:           sa2U.Name,
		SendInvite:     proto.Bool(false),
	})
	if err != nil {
		t.Fatal(err)
	}
	sa2ID := provSA2.GetMember().GetId()
	if err := h.st.Tx(ctx, func(w *store.Writer) error {
		_, err := w.ExecContext(ctx,
			`INSERT INTO role_grant (member_id, role, scope, granted_by, at, reason) VALUES (?, 'super_admin', 'all', ?, ?, 'setup')`,
			sa2ID, initRes.Member.ID, h.clock.Now().UnixMilli())
		return err
	}); err != nil {
		t.Fatal(err)
	}

	// sa2 signs in on H5 (without REAUTH, so ReauthAt is nil).
	sa2H5Login, err := h.signIn(sa2U, v1.ClientKind_CLIENT_KIND_H5)
	if err != nil {
		t.Fatal(err)
	}

	tr1, err := h.adminCli.StartOwnershipTransfer(ownerCtx, &v1.StartOwnershipTransferRequest{
		IdempotencyKey: "r-tr-1",
		ToMemberId:     sa2ID,
	})
	if err != nil {
		t.Fatal(err)
	}

	// H5 accept without fresh re-auth fails with unauthenticated/reauth_required.
	_, err = h.adminCli.AcceptOwnershipTransfer(h.bearerCtx(sa2H5Login.GetAccessToken()), &v1.AcceptOwnershipTransferRequest{
		IdempotencyKey: "r-h5-accept-noreauth",
		TransferId:     tr1.GetTransfer().GetId(),
	})
	assertConnectErr(t, err, connect.CodeUnauthenticated, members.ReasonReauthRequired)

	// Owner cancels pending transfer; a new transfer can then start cleanly.
	cancelled, err := h.membersSvc.CancelOwnershipTransfer(ctx, members.CancelOwnershipTransferInput{
		ActorID:    initRes.Member.ID,
		ClientKind: identity.ClientKindMacOS,
		TransferID: tr1.GetTransfer().GetId(),
		Reason:     "changed mind",
	})
	if err != nil || cancelled.State != members.OwnershipTransferCancelled {
		t.Fatalf("CancelOwnershipTransfer = (%+v, %v)", cancelled, err)
	}
	tr2, err := h.adminCli.StartOwnershipTransfer(ownerCtx, &v1.StartOwnershipTransferRequest{
		IdempotencyKey: "r-tr-2",
		ToMemberId:     sa2ID,
	})
	if err != nil || tr2.GetTransfer().GetId() == tr1.GetTransfer().GetId() {
		t.Fatalf("StartOwnershipTransfer after cancel: (%+v, %v)", tr2, err)
	}
	h.verifyAuditChain()
}

type stubHandoverStarter struct {
	called bool
	input  members.HandoverStartInput
}

func (s *stubHandoverStarter) StartHandoverTx(_ context.Context, _ *store.Writer, in members.HandoverStartInput) (string, error) {
	s.called = true
	s.input = in
	return "hnd_custom_wp183", nil
}

func TestCustomHandoverHookAndOutboxPlanner(t *testing.T) {
	hndHook := &stubHandoverStarter{}
	h := newWP181Harness(t, &harnessOpts{handover: hndHook})
	ctx := context.Background()

	// Build a second members.Service sharing the store with an outbox.Engine planner attached.
	obEng, err := outbox.New(h.st, outbox.Config{Now: h.clock.Now})
	if err != nil {
		t.Fatalf("outbox.New: %v", err)
	}
	memWithOutbox, err := members.New(h.st, h.idSvc, members.Config{}, members.Deps{
		Outbox:   members.NewFeishuOutboxPlanner(obEng),
		Handover: hndHook,
		Audit:    members.NewAuditLogSink(h.auditLog),
		Now:      h.clock.Now,
	})
	if err != nil {
		t.Fatalf("members.New with outbox: %v", err)
	}

	ownerU := testkit.FeishuUser{OpenID: "ou_o", UnionID: "on_o", Name: "Owner", Locale: "en"}
	initRes, err := h.idSvc.InitOwner(ctx, identity.InitOwnerInput{
		OrgName: "Guild", FeishuOpenID: ownerU.OpenID, FeishuUnionID: ownerU.UnionID, Name: ownerU.Name, Language: "en",
	})
	if err != nil {
		t.Fatal(err)
	}

	prov, err := memWithOutbox.ProvisionMember(ctx, members.ProvisionMemberInput{
		ActorID:       initRes.Member.ID,
		ClientKind:    identity.ClientKindMacOS,
		FeishuOpenID:  "ou_ob_user",
		FeishuUnionID: "on_ob_user",
		Name:          "Outbox User",
		Language:      "en",
	})
	if err != nil {
		t.Fatalf("ProvisionMember with outbox: %v", err)
	}

	// Verify durable side_effect row planned in SQLite outbox.
	var sfxCount int
	if err := h.st.Read(ctx, func(r *store.Reader) error {
		return r.QueryRowContext(ctx,
			`SELECT COUNT(*) FROM side_effect WHERE origin_kind = 'member_invite' AND origin_id = ?`,
			prov.Member.ID).Scan(&sfxCount)
	}); err != nil {
		t.Fatal(err)
	}
	if sfxCount != 1 {
		t.Fatalf("expected 1 outbox side_effect row for invite card, got %d", sfxCount)
	}

	// Verify custom HandoverStarter hook receives revoked grants/projects and returns custom ID.
	deactRes, err := memWithOutbox.DeactivateMember(ctx, members.DeactivateMemberInput{
		ActorID:     initRes.Member.ID,
		ClientKind:  identity.ClientKindMacOS,
		MemberID:    prov.Member.ID,
		Reason:      "hook test",
		ConfirmName: "Outbox User",
	})
	if err != nil {
		t.Fatalf("DeactivateMember with custom handover hook: %v", err)
	}
	if !hndHook.called || deactRes.HandoverID != "hnd_custom_wp183" {
		t.Fatalf("expected custom handover hook called, got called=%v id=%q", hndHook.called, deactRes.HandoverID)
	}
	if hndHook.input.MemberID != prov.Member.ID || hndHook.input.Reason != "deactivation" {
		t.Fatalf("unexpected handover hook input: %+v", hndHook.input)
	}
}

func TestBilingualCardPayloadsValidFeishuJSON(t *testing.T) {
	links := members.DeepLinkConfig{HubOrigin: "https://hub.example.ts.net"}
	for _, loc := range []string{"en", "zh-Hans"} {
		inv := members.BuildInviteCard(loc, links, members.InviteCardData{
			AdminName: "Wei",
			Roles:     []string{"developer (project:alpha)"},
			Projects:  []string{"alpha"},
		})
		raw, err := json.Marshal(inv)
		if err != nil {
			t.Fatalf("marshal invite card (%s): %v", loc, err)
		}
		if err := feishu.ValidateCardJSON(raw); err != nil {
			t.Fatalf("validate invite card (%s): %v", loc, err)
		}
		for _, want := range []string{
			"You have been added to Guild Hall by Wei. Open Guild Hall to sign in.",
			"Wei 已将你加入 Guild Hall。请打开 Guild Hall 登录。",
			"Open Guild Hall",
		} {
			if !strings.Contains(string(raw), want) {
				t.Fatalf("invite card (%s) missing %q", loc, want)
			}
		}

		tr := members.BuildOwnershipTransferCard(loc, links, members.OwnershipTransferCardData{
			TransferID: "otr_01TEST",
			FromName:   "Taylor",
			ExpiresAt:  time.Date(2026, 12, 14, 10, 0, 0, 0, time.UTC),
		})
		rawTr, err := json.Marshal(tr)
		if err != nil {
			t.Fatalf("marshal transfer card (%s): %v", loc, err)
		}
		if err := feishu.ValidateCardJSON(rawTr); err != nil {
			t.Fatalf("validate transfer card (%s): %v", loc, err)
		}
		for _, want := range []string{
			"Taylor wants to make you the owner of this hub. Accept within 24 hours in Guild Hall.",
			"Taylor 希望将本中枢的所有者身份转给你，请在 24 小时内在 Guild Hall 中接受。",
			"Open in Guild Hall",
		} {
			if !strings.Contains(string(rawTr), want) {
				t.Fatalf("transfer card (%s) missing %q", loc, want)
			}
		}
	}
}

func TestFeishuClientAdaptersSweeperLoopAndDeactivatedIdempotency(t *testing.T) {
	h := newWP181Harness(t, nil)
	ctx := context.Background()

	// Wire a real *feishu.Client against FakeFeishu to exercise NewFeishuClientContacts & NewFeishuClientCardSender.
	fCli, err := feishu.NewClient(feishu.ClientConfig{
		APIBase:   h.feishuSrv.URL(),
		AppID:     h.feishuSrv.AppID(),
		AppSecret: secrets.NewSecret(h.feishuSrv.AppSecret()),
		Now:       h.clock.Now,
	})
	if err != nil {
		t.Fatalf("feishu.NewClient: %v", err)
	}

	memSvc, err := members.New(h.st, h.idSvc, members.Config{
		ContactsCacheTTL:     60 * time.Second,
		OwnershipTransferTTL: 24 * time.Hour,
	}, members.Deps{
		Contacts: members.NewFeishuClientContacts(fCli),
		Cards:    members.NewFeishuClientCardSender(fCli),
		Audit:    members.NewAuditLogSink(h.auditLog),
		Now:      h.clock.Now,
	})
	if err != nil {
		t.Fatalf("members.New with feishu.Client adapters: %v", err)
	}

	ownerU := testkit.FeishuUser{OpenID: "ou_o", UnionID: "on_o", Name: "Owner", Email: "owner@guild.example", Locale: "en"}
	candU := testkit.FeishuUser{
		OpenID: "ou_cand", UnionID: "on_cand", Name: "Candidate Lin",
		Email: "cand@guild.example", DepartmentID: "od_design", DepartmentName: "Design", Locale: "zh-Hans",
	}
	h.feishuSrv.AddUser(ownerU)
	h.feishuSrv.AddUser(candU)

	initRes, err := h.idSvc.InitOwner(ctx, identity.InitOwnerInput{
		OrgName: "Guild", FeishuOpenID: ownerU.OpenID, FeishuUnionID: ownerU.UnionID, Name: ownerU.Name, Language: "en",
	})
	if err != nil {
		t.Fatal(err)
	}

	// Search by email via *feishu.Client adapter.
	res, err := memSvc.ListMembers(ctx, members.ListMembersInput{
		ActorID:                 initRes.Member.ID,
		FeishuQuery:             "cand@guild.example",
		IncludeFeishuCandidates: true,
	})
	if err != nil {
		t.Fatalf("ListMembers via feishu.Client contacts: %v", err)
	}
	if len(res.FeishuCandidates) != 1 || res.FeishuCandidates[0].OpenID != candU.OpenID {
		t.Fatalf("expected candidate from feishu.Client adapter, got %+v", res.FeishuCandidates)
	}

	// Provision via *feishu.Client card sender adapter -> card sent and passes feishu output filter.
	prov, err := memSvc.ProvisionMember(ctx, members.ProvisionMemberInput{
		ActorID:       initRes.Member.ID,
		ClientKind:    identity.ClientKindMacOS,
		FeishuOpenID:  candU.OpenID,
		FeishuUnionID: candU.UnionID,
		Name:          candU.Name,
		Language:      "zh-Hans",
	})
	if err != nil {
		t.Fatalf("ProvisionMember via feishu.Client card sender: %v", err)
	}
	if !prov.Created || prov.InviteMessageID == "" {
		t.Fatalf("expected created=true with message ID, got %+v", prov)
	}
	if len(h.feishuSrv.SentCards()) != 1 {
		t.Fatalf("expected 1 sent card via feishu.Client, got %d", len(h.feishuSrv.SentCards()))
	}

	// Deactivate then repeat ProvisionMember -> idempotently returns existing deactivated member without auto-reactivating.
	if _, err := memSvc.DeactivateMember(ctx, members.DeactivateMemberInput{
		ActorID:     initRes.Member.ID,
		ClientKind:  identity.ClientKindMacOS,
		MemberID:    prov.Member.ID,
		Reason:      "offboard",
		ConfirmName: candU.Name,
	}); err != nil {
		t.Fatal(err)
	}
	repeat, err := memSvc.ProvisionMember(ctx, members.ProvisionMemberInput{
		ActorID:       initRes.Member.ID,
		ClientKind:    identity.ClientKindMacOS,
		FeishuOpenID:  candU.OpenID,
		FeishuUnionID: candU.UnionID,
		Name:          candU.Name,
	})
	if err != nil {
		t.Fatalf("repeat ProvisionMember on deactivated: %v", err)
	}
	if repeat.Created || repeat.Member.ID != prov.Member.ID || repeat.Member.Status != "deactivated" {
		t.Fatalf("expected existing deactivated member returned unchanged, got %+v", repeat)
	}

	// Verify GetPendingOwnershipTransfer returns nil when none is pending, and sweeper loop shuts down cleanly.
	pending, err := memSvc.GetPendingOwnershipTransfer(ctx)
	if err != nil || pending != nil {
		t.Fatalf("GetPendingOwnershipTransfer = (%+v, %v), want (nil, nil)", pending, err)
	}
	sweepCtx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() {
		memSvc.RunOwnershipTransferSweeper(sweepCtx, 10*time.Millisecond)
		close(done)
	}()
	time.Sleep(25 * time.Millisecond)
	cancel()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatalf("RunOwnershipTransferSweeper did not exit on context cancel")
	}
}
