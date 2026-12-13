package main

import (
	"context"
	"errors"
	"fmt"

	connect "connectrpc.com/connect/v2"
	"google.golang.org/protobuf/proto"

	v1 "github.com/CodeByVoid/guildhall/backend/gen/guildhall/v1"
	"github.com/CodeByVoid/guildhall/backend/gen/guildhall/v1/guildhallv1connect"
	"github.com/CodeByVoid/guildhall/backend/internal/alerts"
	"github.com/CodeByVoid/guildhall/backend/internal/api"
	archiveremote "github.com/CodeByVoid/guildhall/backend/internal/archive/remote"
	"github.com/CodeByVoid/guildhall/backend/internal/backup"
	"github.com/CodeByVoid/guildhall/backend/internal/cloudrunner"
	"github.com/CodeByVoid/guildhall/backend/internal/diagnostics"
	"github.com/CodeByVoid/guildhall/backend/internal/handover"
	"github.com/CodeByVoid/guildhall/backend/internal/identity"
	"github.com/CodeByVoid/guildhall/backend/internal/ledger"
	"github.com/CodeByVoid/guildhall/backend/internal/limits"
	"github.com/CodeByVoid/guildhall/backend/internal/members"
	"github.com/CodeByVoid/guildhall/backend/internal/onduty"
	"github.com/CodeByVoid/guildhall/backend/internal/policy"
	"github.com/CodeByVoid/guildhall/backend/internal/privacy"
	"github.com/CodeByVoid/guildhall/backend/internal/profile"
	"github.com/CodeByVoid/guildhall/backend/internal/providers"
	"github.com/CodeByVoid/guildhall/backend/internal/scheduler"
	"github.com/CodeByVoid/guildhall/backend/internal/twoperson"
	"github.com/CodeByVoid/guildhall/backend/internal/wall"
)

func (d *daemon) registerRPCServices(srv *api.Server, roles api.RoleChecker) {
	d.registerAllHubRPCServices(srv, roles)
}

// providerAdminAuth enforces V6-1 admin role (admin or super_admin at scope "all") for providers.AdminHandler,
// returning providers.ErrRoleDenied so providers.ToConnectError emits canonical permission_denied/role.
type providerAdminAuth struct {
	roles api.RoleChecker
}

func (a providerAdminAuth) RequireAdmin(ctx context.Context, sess identity.Session) error {
	if sess.MemberID == "" {
		return providers.ErrUnauthenticated
	}
	ok, err := a.roles.HasRole(ctx, sess.MemberID, identity.RoleAdmin, identity.ScopeAll)
	if err != nil {
		return err
	}
	if !ok {
		return providers.ErrRoleDenied
	}
	return nil
}

// meServiceHandler mounts MeService RPCs (WP-015 GetMe, WP-185 Privacy Notice, WP-186 My Diagnostics) on /rpc/.
type meServiceHandler struct {
	guildhallv1connect.UnimplementedMeServiceHandler
	auth    *identity.AuthHandler
	privacy *privacy.MeHandler
	diagMe  *diagnostics.MeHandler
}

func (h *meServiceHandler) GetMe(ctx context.Context, req *v1.GetMeRequest) (*v1.GetMeResponse, error) {
	return h.auth.GetMe(ctx, req)
}

func (h *meServiceHandler) GetPrivacyNotice(ctx context.Context, req *v1.GetPrivacyNoticeRequest) (*v1.GetPrivacyNoticeResponse, error) {
	if h.privacy != nil {
		return h.privacy.GetPrivacyNotice(ctx, req)
	}
	return nil, connect.NewError(connect.CodeUnimplemented, "privacy service unavailable")
}

func (h *meServiceHandler) AckPrivacyNotice(ctx context.Context, req *v1.AckPrivacyNoticeRequest) (*v1.AckPrivacyNoticeResponse, error) {
	if h.privacy != nil {
		return h.privacy.AckPrivacyNotice(ctx, req)
	}
	return nil, connect.NewError(connect.CodeUnimplemented, "privacy service unavailable")
}

func (h *meServiceHandler) SetMyCrashReporting(ctx context.Context, req *v1.SetMyCrashReportingRequest) (*v1.SetMyCrashReportingResponse, error) {
	return h.diagMe.SetMyCrashReporting(ctx, req)
}

func (h *meServiceHandler) ListMyDiagnostics(ctx context.Context, req *v1.ListMyDiagnosticsRequest) (*v1.ListMyDiagnosticsResponse, error) {
	return h.diagMe.ListMyDiagnostics(ctx, req)
}

func (h *meServiceHandler) DeleteMyDiagnostic(ctx context.Context, req *v1.DeleteMyDiagnosticRequest) (*v1.DeleteMyDiagnosticResponse, error) {
	return h.diagMe.DeleteMyDiagnostic(ctx, req)
}

func (h *meServiceHandler) DeleteAllMyDiagnostics(ctx context.Context, req *v1.DeleteAllMyDiagnosticsRequest) (*v1.DeleteAllMyDiagnosticsResponse, error) {
	return h.diagMe.DeleteAllMyDiagnostics(ctx, req)
}

// adminServiceHandler mounts all completed AdminService RPCs across Phase 0–4 on /rpc/.
type adminServiceHandler struct {
	guildhallv1connect.UnimplementedAdminServiceHandler
	daemon      *daemon
	roles       api.RoleChecker
	auth        *identity.AuthHandler
	prov        *providers.AdminHandler
	pol         *policy.AdminHandler
	tp          *twoperson.AdminHandler
	alerts      *alerts.AdminHandler
	onduty      *onduty.AdminHandler
	handover    *handover.AdminHandler
	members     *members.AdminHandler
	privacy     *privacy.AdminHandler
	diagnostics *diagnostics.AdminHandler
	cloud       *cloudrunner.AdminHandler
	archRemote  *archiveremote.AdminHandler
	backup      *backup.AdminHandler
	sched       *scheduler.AdminHandler
	wall        *wall.AdminHandler
	ledger      *ledger.AdminHandler
}

// ---------- Hub Status, On-Duty, Kill Switch & Profile ----------

func (h *adminServiceHandler) GetHubStatus(ctx context.Context, _ *v1.GetHubStatusRequest) (*v1.GetHubStatusResponse, error) {
	if err := api.RequireRole(ctx, h.roles, identity.RoleAdmin, identity.ScopeAll); err != nil {
		return nil, err
	}
	return h.daemon.statusAgg.GetHubStatusResponse(ctx), nil
}

func (h *adminServiceHandler) GetOnDutyNow(ctx context.Context, _ *v1.GetOnDutyNowRequest) (*v1.GetOnDutyNowResponse, error) {
	sess, ok := identity.SessionFromContext(ctx)
	if !ok || sess.MemberID == "" {
		return nil, api.ErrUnauthenticated(api.ReasonTokenExpired, "authentication required")
	}
	isAdmin := false
	if h.roles != nil {
		if okAdmin, err := h.roles.HasRole(ctx, sess.MemberID, identity.RoleAdmin, identity.ScopeAll); err == nil && okAdmin {
			isAdmin = true
		}
	}
	return &v1.GetOnDutyNowResponse{
		OnDuty: h.daemon.statusAgg.OnDutyNow(ctx, isAdmin),
	}, nil
}

func (h *adminServiceHandler) KillSwitch(ctx context.Context, req *v1.KillSwitchRequest) (*v1.KillSwitchResponse, error) {
	scope := req.GetScope()
	if scope == "" {
		scope = "all"
	}
	// Master Plan R29/R36: releasing scope "all" requires super_admin; other kill switch calls require admin.
	if !req.GetOn() && scope == "all" {
		if err := api.RequireRole(ctx, h.roles, identity.RoleSuperAdmin, identity.ScopeAll); err != nil {
			return nil, err
		}
	} else {
		if err := api.RequireRole(ctx, h.roles, identity.RoleAdmin, identity.ScopeAll); err != nil {
			return nil, err
		}
	}
	sess, _ := identity.SessionFromContext(ctx)
	snap, err := h.daemon.killSwitch.Set(ctx, sess.MemberID, req.GetOn(), scope, req.GetIncludeBuildIntake())
	if err != nil {
		return nil, err
	}
	api.MarkAuditRecorded(ctx)
	return &v1.KillSwitchResponse{
		Status: &v1.KillSwitchStatus{
			On:                 snap.On,
			Scope:              snap.Scope,
			IncludeBuildIntake: snap.IncludeBuildIntake,
		},
	}, nil
}

func (h *adminServiceHandler) GetHubProfile(ctx context.Context, _ *v1.GetHubProfileRequest) (*v1.GetHubProfileResponse, error) {
	if err := api.RequireRole(ctx, h.roles, identity.RoleAdmin, identity.ScopeAll); err != nil {
		return nil, err
	}
	hp := h.daemon.profMgr.HubProfile()
	entries := h.daemon.profMgr.Caps().Entries()
	capsMap := make(map[string]string, len(entries))
	for _, e := range entries {
		k := e.Key
		if k == "" {
			k = e.Name
		}
		capsMap[k] = fmt.Sprint(e.Value)
	}
	return &v1.GetHubProfileResponse{
		Profile: hubProfileToProto(hp),
		Caps:    capsMap,
	}, nil
}

func (h *adminServiceHandler) SetHubProfile(ctx context.Context, req *v1.SetHubProfileRequest) (*v1.SetHubProfileResponse, error) {
	if err := api.RequireRole(ctx, h.roles, identity.RoleAdmin, identity.ScopeAll); err != nil {
		return nil, err
	}
	sess, _ := identity.SessionFromContext(ctx)
	val, err := profileNameFromProto(req.GetName())
	if err != nil {
		return nil, err
	}
	hp, err := h.daemon.profMgr.SetHubProfile(ctx, sess.MemberID, val)
	if err != nil {
		if errors.Is(err, profile.ErrBadConfig) {
			return nil, api.ErrInvalidArgument("", err.Error())
		}
		return nil, err
	}
	api.MarkAuditRecorded(ctx)
	h.daemon.refreshHubStatus()
	return &v1.SetHubProfileResponse{
		Profile: hubProfileToProto(hp),
	}, nil
}

// ---------- Branch Locks ----------

func (h *adminServiceHandler) ListLocks(ctx context.Context, _ *v1.ListLocksRequest) (*v1.ListLocksResponse, error) {
	if err := api.RequireRole(ctx, h.roles, identity.RoleAdmin, identity.ScopeAll); err != nil {
		return nil, err
	}
	list, err := h.daemon.locksMgr.List(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]*v1.Lock, 0, len(list))
	for _, l := range list {
		out = append(out, &v1.Lock{
			Resource:       l.Resource,
			HolderTurnId:   l.HolderTurnID,
			HolderBootId:   l.HolderBootID,
			FencingToken:   l.FencingToken,
			LeaseExpiresAt: l.LeaseExpiresAt,
			HeartbeatAt:    l.HeartbeatAt,
			Expired:        l.Expired,
		})
	}
	return &v1.ListLocksResponse{Locks: out}, nil
}

func (h *adminServiceHandler) ReleaseExpiredLock(ctx context.Context, req *v1.ReleaseExpiredLockRequest) (*v1.ReleaseExpiredLockResponse, error) {
	if err := api.RequireRole(ctx, h.roles, identity.RoleAdmin, identity.ScopeAll); err != nil {
		return nil, err
	}
	if req.GetResource() == "" {
		return nil, api.ErrInvalidArgument("", "resource is required")
	}
	sess, _ := identity.SessionFromContext(ctx)
	if err := h.daemon.locksMgr.ReleaseExpired(ctx, sess.MemberID, req.GetResource(), req.GetFencingToken()); err != nil {
		return nil, err
	}
	api.MarkAuditRecorded(ctx)
	return &v1.ReleaseExpiredLockResponse{}, nil
}

// ---------- Policies ----------

func (h *adminServiceHandler) GetPolicies(ctx context.Context, _ *v1.GetPoliciesRequest) (*v1.GetPoliciesResponse, error) {
	if err := api.RequireRole(ctx, h.roles, identity.RoleAdmin, identity.ScopeAll); err != nil {
		return nil, err
	}
	keys := h.daemon.policyEng.GetPolicyKeys(ctx)
	out := make([]*v1.Policy, 0, len(keys))
	for _, k := range keys {
		out = append(out, policyKeyToProto(k))
	}
	return &v1.GetPoliciesResponse{Policies: out}, nil
}

func (h *adminServiceHandler) UpdatePolicy(ctx context.Context, req *v1.UpdatePolicyRequest) (*v1.UpdatePolicyResponse, error) {
	if err := api.RequireRole(ctx, h.roles, identity.RoleAdmin, identity.ScopeAll); err != nil {
		return nil, err
	}
	sess, _ := identity.SessionFromContext(ctx)
	updated, err := h.daemon.policyEng.UpdatePolicyKey(ctx, policy.UpdatePolicyKeyInput{
		ActorID:         sess.MemberID,
		Key:             req.GetKey(),
		ValueJSON:       req.GetValueJson(),
		ExpectedVersion: req.GetExpectedVersion(),
	})
	if err != nil {
		return nil, policyToAPIError(err)
	}
	api.MarkAuditRecorded(ctx)
	return &v1.UpdatePolicyResponse{Policy: policyKeyToProto(updated)}, nil
}

// ---------- Roles, Effective Permissions & Two-Person Actions (WP-015, WP-180) ----------

func (h *adminServiceHandler) ListRoles(ctx context.Context, req *v1.ListRolesRequest) (*v1.ListRolesResponse, error) {
	return h.auth.ListRoles(ctx, req)
}

func (h *adminServiceHandler) GrantRole(ctx context.Context, req *v1.GrantRoleRequest) (*v1.GrantRoleResponse, error) {
	resp, err := h.auth.GrantRole(ctx, req)
	if err == nil {
		api.MarkAuditRecorded(ctx)
	}
	return resp, err
}

func (h *adminServiceHandler) RevokeRole(ctx context.Context, req *v1.RevokeRoleRequest) (*v1.RevokeRoleResponse, error) {
	resp, err := h.auth.RevokeRole(ctx, req)
	if err == nil {
		api.MarkAuditRecorded(ctx)
	}
	return resp, err
}

func (h *adminServiceHandler) DeactivateMember(ctx context.Context, req *v1.DeactivateMemberRequest) (*v1.DeactivateMemberResponse, error) {
	resp, err := h.auth.DeactivateMember(ctx, req)
	if err == nil {
		api.MarkAuditRecorded(ctx)
	}
	return resp, err
}

func (h *adminServiceHandler) GetEffectivePermissions(ctx context.Context, req *v1.GetEffectivePermissionsRequest) (*v1.GetEffectivePermissionsResponse, error) {
	return h.pol.GetEffectivePermissions(ctx, req)
}

func (h *adminServiceHandler) ListTwoPersonActions(ctx context.Context, req *v1.ListTwoPersonActionsRequest) (*v1.ListTwoPersonActionsResponse, error) {
	return h.tp.ListTwoPersonActions(ctx, req)
}

func (h *adminServiceHandler) ConfirmTwoPersonAction(ctx context.Context, req *v1.ConfirmTwoPersonActionRequest) (*v1.ConfirmTwoPersonActionResponse, error) {
	resp, err := h.tp.ConfirmTwoPersonAction(ctx, req)
	if err == nil {
		api.MarkAuditRecorded(ctx)
	}
	return resp, err
}

func (h *adminServiceHandler) CancelTwoPersonAction(ctx context.Context, req *v1.CancelTwoPersonActionRequest) (*v1.CancelTwoPersonActionResponse, error) {
	resp, err := h.tp.CancelTwoPersonAction(ctx, req)
	if err == nil {
		api.MarkAuditRecorded(ctx)
	}
	return resp, err
}

// ---------- Organizations, Providers, Model Bindings & Budgets (WP-019) ----------

func (h *adminServiceHandler) ListOrganizations(ctx context.Context, req *v1.ListOrganizationsRequest) (*v1.ListOrganizationsResponse, error) {
	return h.prov.ListOrganizations(ctx, req)
}

func (h *adminServiceHandler) SaveOrganization(ctx context.Context, req *v1.SaveOrganizationRequest) (*v1.SaveOrganizationResponse, error) {
	resp, err := h.prov.SaveOrganization(ctx, req)
	if err == nil {
		api.MarkAuditRecorded(ctx)
	}
	return resp, err
}

func (h *adminServiceHandler) ListProviderAccounts(ctx context.Context, req *v1.ListProviderAccountsRequest) (*v1.ListProviderAccountsResponse, error) {
	return h.prov.ListProviderAccounts(ctx, req)
}

func (h *adminServiceHandler) SaveProviderAccount(ctx context.Context, req *v1.SaveProviderAccountRequest) (*v1.SaveProviderAccountResponse, error) {
	resp, err := h.prov.SaveProviderAccount(ctx, req)
	if err == nil {
		api.MarkAuditRecorded(ctx)
	}
	return resp, err
}

func (h *adminServiceHandler) StartProviderLogin(ctx context.Context, req *v1.StartProviderLoginRequest) (*v1.StartProviderLoginResponse, error) {
	resp, err := h.prov.StartProviderLogin(ctx, req)
	if err == nil {
		api.MarkAuditRecorded(ctx)
	}
	return resp, err
}

func (h *adminServiceHandler) RecordTermsCheck(ctx context.Context, req *v1.RecordTermsCheckRequest) (*v1.RecordTermsCheckResponse, error) {
	resp, err := h.prov.RecordTermsCheck(ctx, req)
	if err == nil {
		api.MarkAuditRecorded(ctx)
	}
	return resp, err
}

func (h *adminServiceHandler) TestProviderAccount(ctx context.Context, req *v1.TestProviderAccountRequest) (*v1.TestProviderAccountResponse, error) {
	resp, err := h.prov.TestProviderAccount(ctx, req)
	if err == nil {
		api.MarkAuditRecorded(ctx)
	}
	return resp, err
}

func (h *adminServiceHandler) ListModelBindings(ctx context.Context, req *v1.ListModelBindingsRequest) (*v1.ListModelBindingsResponse, error) {
	return h.prov.ListModelBindings(ctx, req)
}

func (h *adminServiceHandler) SaveModelBinding(ctx context.Context, req *v1.SaveModelBindingRequest) (*v1.SaveModelBindingResponse, error) {
	resp, err := h.prov.SaveModelBinding(ctx, req)
	if err == nil {
		api.MarkAuditRecorded(ctx)
	}
	return resp, err
}

func (h *adminServiceHandler) ListBudgets(ctx context.Context, req *v1.ListBudgetsRequest) (*v1.ListBudgetsResponse, error) {
	return h.prov.ListBudgets(ctx, req)
}

func (h *adminServiceHandler) SaveBudget(ctx context.Context, req *v1.SaveBudgetRequest) (*v1.SaveBudgetResponse, error) {
	resp, err := h.prov.SaveBudget(ctx, req)
	if err == nil {
		api.MarkAuditRecorded(ctx)
	}
	return resp, err
}

// ---------- Proto / Error conversion helpers ----------

func hubProfileToProto(hp profile.HubProfile) *v1.HubProfile {
	return &v1.HubProfile{
		Name:          profileNameToProto(hp.Name),
		MemoryBytes:   int64(hp.MemoryBytes), //nolint:gosec // physical RAM fits int64
		DiskClass:     string(hp.DiskClass),
		Forced:        hp.Forced,
		RestartNeeded: hp.RestartNeeded,
		DisplayName:   hp.DisplayName,
		DisplayKey:    hp.DisplayKey,
		Detected:      profileNameToProto(hp.AutoName),
	}
}

func profileNameToProto(n limits.Name) v1.ProfileName {
	switch n {
	case limits.Lean:
		return v1.ProfileName_PROFILE_NAME_LEAN
	case limits.Standard:
		return v1.ProfileName_PROFILE_NAME_STANDARD
	case limits.Plus:
		return v1.ProfileName_PROFILE_NAME_PLUS
	default:
		return v1.ProfileName_PROFILE_NAME_UNSPECIFIED
	}
}

func profileNameFromProto(p v1.ProfileName) (string, error) {
	switch p {
	case v1.ProfileName_PROFILE_NAME_UNSPECIFIED:
		return "auto", nil
	case v1.ProfileName_PROFILE_NAME_LEAN:
		return string(limits.Lean), nil
	case v1.ProfileName_PROFILE_NAME_STANDARD:
		return string(limits.Standard), nil
	case v1.ProfileName_PROFILE_NAME_PLUS:
		return string(limits.Plus), nil
	default:
		return "", api.ErrInvalidArgument("", fmt.Sprintf("unknown profile name %v", p))
	}
}

func policyKeyToProto(k policy.PolicyKeyState) *v1.Policy {
	out := &v1.Policy{
		Key:         k.Key,
		ValueJson:   k.ValueJSON,
		DefaultJson: k.DefaultJSON,
		Version:     k.Version,
		UpdatedBy:   k.UpdatedBy,
	}
	if k.UpdatedAt > 0 {
		out.UpdatedAt = proto.Int64(k.UpdatedAt)
	}
	return out
}

func policyToAPIError(err error) error {
	if err == nil {
		return nil
	}
	var pe *policy.Error
	if !errors.As(err, &pe) {
		return err
	}
	code := connect.CodeInternal
	switch pe.Code {
	case policy.CodePermissionDenied:
		code = connect.CodePermissionDenied
	case policy.CodeInvalidArgument:
		code = connect.CodeInvalidArgument
	case policy.CodeNotFound:
		code = connect.CodeNotFound
	case policy.CodeAborted:
		code = connect.CodeAborted
	case policy.CodeFailedPrecondition:
		code = connect.CodeFailedPrecondition
	case policy.CodeResourceExhausted:
		code = connect.CodeResourceExhausted
	}
	ae := api.NewError(code, pe.Reason, pe.Message).WithCause(err)
	if len(pe.Params) > 0 {
		ae = ae.WithParams(pe.Params)
	}
	return ae
}
