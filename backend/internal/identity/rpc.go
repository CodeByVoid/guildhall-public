package identity

import (
	"context"
	"errors"
	"fmt"
	"strings"

	connect "connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connectproto"
	"google.golang.org/protobuf/proto"

	v1 "github.com/CodeByVoid/guildhall/backend/gen/guildhall/v1"
	"github.com/CodeByVoid/guildhall/backend/gen/guildhall/v1/guildhallv1connect"
)

// AuthHandler adapts Service onto guildhallv1connect.AuthServiceHandler and also provides Connect
// RPC adapters for GetMe, ListRoles, GrantRole, and RevokeRole so api (WP-017) can delegate directly.
type AuthHandler struct {
	svc *Service
}

var _ guildhallv1connect.AuthServiceHandler = (*AuthHandler)(nil)

// NewAuthHandler wraps svc as a Connect v2 AuthServiceHandler.
func NewAuthHandler(svc *Service) *AuthHandler {
	return &AuthHandler{svc: svc}
}

// StartFeishuLogin implements guildhall.v1.AuthService/StartFeishuLogin.
func (h *AuthHandler) StartFeishuLogin(ctx context.Context, req *v1.StartFeishuLoginRequest) (*v1.StartFeishuLoginResponse, error) {
	rk, err := RedirectKindFromProto(req.GetRedirectKind())
	if err != nil {
		return nil, ToConnectError(err)
	}
	res, err := h.svc.StartFeishuLogin(ctx, StartFeishuLoginInput{
		Platform:     ClientKindFromProto(req.GetPlatform()),
		RedirectKind: rk,
		DeviceID:     req.GetDeviceId(),
		LoopbackPort: req.GetLoopbackPort(),
	})
	if err != nil {
		return nil, ToConnectError(err)
	}
	return &v1.StartFeishuLoginResponse{
		AuthorizeUrl: res.AuthorizeURL,
		State:        res.State,
		ExpiresAt:    res.ExpiresAt,
	}, nil
}

// CompleteLogin implements guildhall.v1.AuthService/CompleteLogin.
func (h *AuthHandler) CompleteLogin(ctx context.Context, req *v1.CompleteLoginRequest) (*v1.CompleteLoginResponse, error) {
	di := deviceInfoFromProto(req.GetDeviceInfo())
	res, err := h.svc.CompleteLogin(ctx, CompleteLoginInput{
		OneTimeCode:  req.GetOneTimeCode(),
		DeviceInfo:   di,
		CodeVerifier: req.GetCodeVerifier(),
	})
	if err != nil {
		return nil, ToConnectError(err)
	}
	out := &v1.CompleteLoginResponse{
		AccessToken:      res.AccessToken,
		AccessExpiresAt:  res.AccessExpiresAt,
		RefreshToken:     res.RefreshToken,
		RefreshExpiresAt: res.RefreshExpiresAt,
		MemberId:         res.MemberID,
		DeviceId:         res.DeviceID,
		Privacy: &v1.PrivacyState{
			CurrentVersion: res.Privacy.CurrentVersion,
			AckedVersion:   res.Privacy.AckedVersion,
		},
	}
	if res.ReauthAt != nil {
		out.ReauthAt = proto.Int64(*res.ReauthAt)
	}
	return out, nil
}

// Refresh implements guildhall.v1.AuthService/Refresh.
func (h *AuthHandler) Refresh(ctx context.Context, req *v1.RefreshRequest) (*v1.RefreshResponse, error) {
	var di *DeviceInfo
	if req.GetDeviceInfo() != nil {
		v := deviceInfoFromProto(req.GetDeviceInfo())
		di = &v
	}
	res, err := h.svc.Refresh(ctx, RefreshInput{
		RefreshToken: req.GetRefreshToken(),
		DeviceID:     req.GetDeviceId(),
		DeviceInfo:   di,
	})
	if err != nil {
		return nil, ToConnectError(err)
	}
	return &v1.RefreshResponse{
		AccessToken:      res.AccessToken,
		AccessExpiresAt:  res.AccessExpiresAt,
		RefreshToken:     res.RefreshToken,
		RefreshExpiresAt: res.RefreshExpiresAt,
	}, nil
}

// Logout implements guildhall.v1.AuthService/Logout.
func (h *AuthHandler) Logout(ctx context.Context, _ *v1.LogoutRequest) (*v1.LogoutResponse, error) {
	sess, err := h.requireSession(ctx)
	if err != nil {
		return nil, ToConnectError(err)
	}
	if err := h.svc.Logout(ctx, sess); err != nil {
		return nil, ToConnectError(err)
	}
	return &v1.LogoutResponse{}, nil
}

// ListDevices implements guildhall.v1.AuthService/ListDevices.
func (h *AuthHandler) ListDevices(ctx context.Context, req *v1.ListDevicesRequest) (*v1.ListDevicesResponse, error) {
	sess, err := h.requireSession(ctx)
	if err != nil {
		return nil, ToConnectError(err)
	}
	devs, err := h.svc.ListDevices(ctx, sess, req.GetMemberId())
	if err != nil {
		return nil, ToConnectError(err)
	}
	resp := &v1.ListDevicesResponse{Devices: make([]*v1.Device, 0, len(devs))}
	for _, d := range devs {
		resp.Devices = append(resp.Devices, DeviceToProto(d))
	}
	return resp, nil
}

// RevokeDevice implements guildhall.v1.AuthService/RevokeDevice.
func (h *AuthHandler) RevokeDevice(ctx context.Context, req *v1.RevokeDeviceRequest) (*v1.RevokeDeviceResponse, error) {
	sess, err := h.requireSession(ctx)
	if err != nil {
		return nil, ToConnectError(err)
	}
	dev, err := h.svc.RevokeDevice(ctx, sess, req.GetDeviceId())
	if err != nil {
		return nil, ToConnectError(err)
	}
	return &v1.RevokeDeviceResponse{Device: DeviceToProto(dev)}, nil
}

// PairWall delegates AuthService.PairWall to the configured WallPairer (WP-320).
func (h *AuthHandler) PairWall(ctx context.Context, req *v1.PairWallRequest) (*v1.PairWallResponse, error) {
	if h.svc.deps.WallPairer == nil {
		return nil, connect.NewError(connect.CodeUnimplemented, "AuthService.PairWall is wired by internal/wall (WP-320)")
	}
	mode := "full"
	switch req.GetMode() {
	case v1.WallMode_WALL_MODE_SUMMARY:
		mode = "summary"
	case v1.WallMode_WALL_MODE_AMBIENT:
		mode = "ambient"
	}
	var ambient *string
	if req.AmbientStart != nil {
		v := req.GetAmbientStart()
		ambient = &v
	}
	out, err := h.svc.deps.WallPairer.PairWall(ctx, WallPairInput{
		IdempotencyKey: req.GetIdempotencyKey(),
		PairingCode:    req.GetPairingCode(),
		Name:           req.GetName(),
		Scope:          req.GetScope(),
		Mode:           mode,
		AmbientStart:   ambient,
		Language:       req.GetLanguage(),
		AppVersion:     req.GetAppVersion(),
	})
	if err != nil {
		return nil, ToConnectError(err)
	}
	wallMode := v1.WallMode_WALL_MODE_FULL
	switch out.Mode {
	case "summary":
		wallMode = v1.WallMode_WALL_MODE_SUMMARY
	case "ambient":
		wallMode = v1.WallMode_WALL_MODE_AMBIENT
	}
	wd := &v1.WallDevice{
		Id:         out.ID,
		Name:       out.Name,
		Scope:      out.Scope,
		Mode:       wallMode,
		AppVersion: out.AppVersion,
		PairedBy:   out.PairedBy,
		Version:    out.Version,
	}
	if out.AmbientStart != nil {
		wd.AmbientStart = proto.String(*out.AmbientStart)
	}
	if out.LastSeen != nil {
		wd.LastSeen = proto.Int64(*out.LastSeen)
	}
	if out.RevokedAt != nil {
		wd.RevokedAt = proto.Int64(*out.RevokedAt)
	}
	return &v1.PairWallResponse{Wall: wd, WallToken: out.WallToken}, nil
}

// GetMe implements MeService.GetMe over Connect RPC.
func (h *AuthHandler) GetMe(ctx context.Context, _ *v1.GetMeRequest) (*v1.GetMeResponse, error) {
	sess, err := h.requireSession(ctx)
	if err != nil {
		return nil, ToConnectError(err)
	}
	res, err := h.svc.GetMe(ctx, sess)
	if err != nil {
		return nil, ToConnectError(err)
	}
	roles := make([]*v1.MyRole, 0, len(res.Roles))
	for _, g := range res.Roles {
		roles = append(roles, &v1.MyRole{
			Role:        RoleToProto(g.Role),
			Scope:       g.Scope,
			SourceGrant: RoleGrantToProto(g),
		})
	}
	return &v1.GetMeResponse{
		Member:                   MemberToProto(res.Member),
		Roles:                    roles,
		IsOwner:                  res.IsOwner,
		Privacy:                  &v1.PrivacyState{CurrentVersion: res.Privacy.CurrentVersion, AckedVersion: res.Privacy.AckedVersion},
		CrashReports:             res.CrashReports,
		CrashReportsAdminEnabled: res.CrashReportsAdminEnabled,
		Clock_24H:                res.Clock24h,
	}, nil
}

// ListRoles implements AdminService.ListRoles over Connect RPC.
func (h *AuthHandler) ListRoles(ctx context.Context, req *v1.ListRolesRequest) (*v1.ListRolesResponse, error) {
	sess, err := h.requireSession(ctx)
	if err != nil {
		return nil, ToConnectError(err)
	}
	if req.GetMemberId() == "" || req.GetMemberId() != sess.MemberID {
		grants, err := h.svc.RolesOf(ctx, sess.MemberID)
		if err != nil {
			return nil, ToConnectError(err)
		}
		if !isAdminLevel(grants) {
			return nil, ToConnectError(newError(ErrRoleDenied, "listing roles requires admin", nil))
		}
	}
	var roleFilter Role
	if req.GetRole() != v1.Role_ROLE_UNSPECIFIED {
		roleFilter, err = RoleFromProto(req.GetRole())
		if err != nil {
			return nil, ToConnectError(err)
		}
	}
	defs, grants, err := h.svc.ListRoles(ctx, ListRolesFilter{
		MemberID:       req.GetMemberId(),
		Role:           roleFilter,
		IncludeExpired: req.GetIncludeExpired(),
	})
	if err != nil {
		return nil, ToConnectError(err)
	}
	outDefs := make([]*v1.RoleDefinition, 0, len(defs))
	for _, d := range defs {
		inc := make([]v1.Role, 0, len(d.Includes))
		for _, r := range d.Includes {
			inc = append(inc, RoleToProto(r))
		}
		outDefs = append(outDefs, &v1.RoleDefinition{
			Role:        RoleToProto(d.Role),
			ScopeKinds:  append([]string(nil), d.ScopeKinds...),
			Includes:    inc,
			Permissions: append([]string(nil), d.Permissions...),
		})
	}
	outGrants := make([]*v1.RoleGrant, 0, len(grants))
	for _, g := range grants {
		outGrants = append(outGrants, RoleGrantToProto(g))
	}
	return &v1.ListRolesResponse{Definitions: outDefs, Grants: outGrants}, nil
}

// GrantRole implements AdminService.GrantRole over Connect RPC.
func (h *AuthHandler) GrantRole(ctx context.Context, req *v1.GrantRoleRequest) (*v1.GrantRoleResponse, error) {
	sess, err := h.requireSession(ctx)
	if err != nil {
		return nil, ToConnectError(err)
	}
	role, err := RoleFromProto(req.GetRole())
	if err != nil {
		return nil, ToConnectError(err)
	}
	var exp *int64
	if req.ExpiresAt != nil {
		v := req.GetExpiresAt()
		exp = &v
	}
	res, err := h.svc.GrantRoleWithResult(ctx, GrantRoleInput{
		ActorID:    sess.MemberID,
		MemberID:   req.GetMemberId(),
		Role:       role,
		Scope:      req.GetScope(),
		ExpiresAt:  exp,
		Reason:     req.GetReason(),
		ClientKind: sess.ClientKind,
	})
	if err != nil {
		return nil, ToConnectError(err)
	}
	resp := &v1.GrantRoleResponse{}
	if res.Grant != nil {
		resp.Grant = RoleGrantToProto(*res.Grant)
	}
	if res.TwoPerson != nil {
		resp.TwoPerson = TwoPersonPendingToProto(*res.TwoPerson)
	}
	return resp, nil
}

// RevokeRole implements AdminService.RevokeRole over Connect RPC.
func (h *AuthHandler) RevokeRole(ctx context.Context, req *v1.RevokeRoleRequest) (*v1.RevokeRoleResponse, error) {
	sess, err := h.requireSession(ctx)
	if err != nil {
		return nil, ToConnectError(err)
	}
	role, err := RoleFromProto(req.GetRole())
	if err != nil {
		return nil, ToConnectError(err)
	}
	res, err := h.svc.RevokeRoleWithResult(ctx, RevokeRoleInput{
		ActorID:    sess.MemberID,
		MemberID:   req.GetMemberId(),
		Role:       role,
		Scope:      req.GetScope(),
		Reason:     req.GetReason(),
		ClientKind: sess.ClientKind,
	})
	if err != nil {
		return nil, ToConnectError(err)
	}
	resp := &v1.RevokeRoleResponse{
		HandoverId: res.HandoverID,
	}
	if res.TwoPerson != nil {
		resp.TwoPerson = TwoPersonPendingToProto(*res.TwoPerson)
	}
	return resp, nil
}

// DeactivateMember implements AdminService.DeactivateMember over Connect RPC (R29, WP-180/181).
func (h *AuthHandler) DeactivateMember(ctx context.Context, req *v1.DeactivateMemberRequest) (*v1.DeactivateMemberResponse, error) {
	sess, err := h.requireSession(ctx)
	if err != nil {
		return nil, ToConnectError(err)
	}
	m, err := h.svc.DeactivateMember(ctx, DeactivateMemberInput{
		ActorID:     sess.MemberID,
		MemberID:    req.GetMemberId(),
		Reason:      req.GetReason(),
		ConfirmName: req.GetConfirmName(),
		ClientKind:  sess.ClientKind,
	})
	if err != nil {
		return nil, ToConnectError(err)
	}
	return &v1.DeactivateMemberResponse{Member: MemberToProto(m)}, nil
}

// TwoPersonPendingToProto converts a TwoPersonPending struct to *guildhallv1.TwoPersonPending.
func TwoPersonPendingToProto(p TwoPersonPending) *v1.TwoPersonPending {
	st := v1.TwoPersonState_TWO_PERSON_STATE_PENDING
	if p.State == "solo_delayed" {
		st = v1.TwoPersonState_TWO_PERSON_STATE_SOLO_DELAYED
	}
	out := &v1.TwoPersonPending{
		TwoPersonRequestId: p.RequestID,
		State:              st,
		ExpiresAt:          p.ExpiresAt,
	}
	if p.SoloDueAt != nil {
		out.SoloDueAt = proto.Int64(*p.SoloDueAt)
	}
	return out
}

// requireSession uses a Session placed in ctx by api auth middleware (WP-017) or, when called
// directly in standalone servers/tests, authenticates the Authorization: Bearer header from Connect
// server CallInfo.
func (h *AuthHandler) requireSession(ctx context.Context) (Session, error) {
	if sess, ok := SessionFromContext(ctx); ok {
		return sess, nil
	}
	call, ok := connect.CallInfoForServerContext(ctx)
	if !ok {
		return Session{}, newError(ErrTokenExpired, "missing authentication", nil)
	}
	authz := call.RequestHeader().Get("Authorization")
	tok, ok := ExtractBearerToken(authz)
	if !ok {
		return Session{}, newError(ErrTokenExpired, "missing bearer token", nil)
	}
	return h.svc.VerifyAccessToken(ctx, tok)
}

// ToConnectError converts an *identity.Error into a *connect.Error carrying a guildhall.v1.ErrorDetail
// with the canonical lower_snake reason (contracts/errors.md, R1). Non-domain errors map to
// CodeInternal without leaking internal details.
func ToConnectError(err error) *connect.Error {
	if err == nil {
		return nil
	}
	var ce *connect.Error
	if errors.As(err, &ce) {
		return ce
	}
	var ie *Error
	if !errors.As(err, &ie) {
		return connect.NewError(connect.CodeInternal, "internal error").WithCause(err)
	}
	code := connect.CodeInternal
	switch ie.Code {
	case CodeUnauthenticated:
		code = connect.CodeUnauthenticated
	case CodePermissionDenied:
		code = connect.CodePermissionDenied
	case CodeInvalidArgument:
		code = connect.CodeInvalidArgument
	case CodeNotFound:
		code = connect.CodeNotFound
	case CodeAlreadyExists:
		code = connect.CodeAlreadyExists
	case CodeAborted:
		code = connect.CodeAborted
	case CodeFailedPrecondition:
		code = connect.CodeFailedPrecondition
	case CodeUnavailable:
		code = connect.CodeUnavailable
	}
	out := connect.NewError(code, ie.Message).WithCause(err)
	if ie.Reason != "" {
		if det, derr := connectproto.NewErrorDetail(&v1.ErrorDetail{
			Reason:  ie.Reason,
			Message: ie.Message,
			Params:  ie.Params,
		}); derr == nil {
			out = out.WithDetail(det)
		}
	}
	return out
}

// RoleToProto maps a domain Role to guildhall.v1.Role.
func RoleToProto(r Role) v1.Role {
	switch r {
	case RoleMember:
		return v1.Role_ROLE_MEMBER
	case RoleBuilder:
		return v1.Role_ROLE_BUILDER
	case RoleDeveloper:
		return v1.Role_ROLE_DEVELOPER
	case RoleLead:
		return v1.Role_ROLE_LEAD
	case RoleDeptLead:
		return v1.Role_ROLE_DEPT_LEAD
	case RoleExecutive:
		return v1.Role_ROLE_EXECUTIVE
	case RoleReleaseManager:
		return v1.Role_ROLE_RELEASE_MANAGER
	case RoleAdmin:
		return v1.Role_ROLE_ADMIN
	case RoleSuperAdmin:
		return v1.Role_ROLE_SUPER_ADMIN
	default:
		return v1.Role_ROLE_UNSPECIFIED
	}
}

// RoleFromProto maps guildhall.v1.Role to a domain Role.
func RoleFromProto(r v1.Role) (Role, error) {
	switch r {
	case v1.Role_ROLE_MEMBER:
		return RoleMember, nil
	case v1.Role_ROLE_BUILDER:
		return RoleBuilder, nil
	case v1.Role_ROLE_DEVELOPER:
		return RoleDeveloper, nil
	case v1.Role_ROLE_LEAD:
		return RoleLead, nil
	case v1.Role_ROLE_DEPT_LEAD:
		return RoleDeptLead, nil
	case v1.Role_ROLE_EXECUTIVE:
		return RoleExecutive, nil
	case v1.Role_ROLE_RELEASE_MANAGER:
		return RoleReleaseManager, nil
	case v1.Role_ROLE_ADMIN:
		return RoleAdmin, nil
	case v1.Role_ROLE_SUPER_ADMIN:
		return RoleSuperAdmin, nil
	default:
		return "", newError(ErrInvalidArgument, fmt.Sprintf("unspecified or unknown role %v", r), nil)
	}
}

// ClientKindToProto maps a domain ClientKind to guildhall.v1.ClientKind.
func ClientKindToProto(k ClientKind) v1.ClientKind {
	switch k {
	case ClientKindMacOS:
		return v1.ClientKind_CLIENT_KIND_MACOS
	case ClientKindWindows:
		return v1.ClientKind_CLIENT_KIND_WINDOWS
	case ClientKindIOS:
		return v1.ClientKind_CLIENT_KIND_IOS
	case ClientKindIPadOS:
		return v1.ClientKind_CLIENT_KIND_IPADOS
	case ClientKindAndroid:
		return v1.ClientKind_CLIENT_KIND_ANDROID
	case ClientKindH5:
		return v1.ClientKind_CLIENT_KIND_H5
	case ClientKindTVOS:
		return v1.ClientKind_CLIENT_KIND_TVOS
	case ClientKindWebWall:
		return v1.ClientKind_CLIENT_KIND_WEB_WALL
	case ClientKindGuildctl:
		return v1.ClientKind_CLIENT_KIND_GUILDCTL
	default:
		return v1.ClientKind_CLIENT_KIND_UNSPECIFIED
	}
}

// ClientKindFromProto maps guildhall.v1.ClientKind to a domain ClientKind.
func ClientKindFromProto(k v1.ClientKind) ClientKind {
	switch k {
	case v1.ClientKind_CLIENT_KIND_MACOS:
		return ClientKindMacOS
	case v1.ClientKind_CLIENT_KIND_WINDOWS:
		return ClientKindWindows
	case v1.ClientKind_CLIENT_KIND_IOS:
		return ClientKindIOS
	case v1.ClientKind_CLIENT_KIND_IPADOS:
		return ClientKindIPadOS
	case v1.ClientKind_CLIENT_KIND_ANDROID:
		return ClientKindAndroid
	case v1.ClientKind_CLIENT_KIND_H5:
		return ClientKindH5
	case v1.ClientKind_CLIENT_KIND_TVOS:
		return ClientKindTVOS
	case v1.ClientKind_CLIENT_KIND_WEB_WALL:
		return ClientKindWebWall
	case v1.ClientKind_CLIENT_KIND_GUILDCTL:
		return ClientKindGuildctl
	default:
		return ClientKindUnspecified
	}
}

// RedirectKindFromProto maps guildhall.v1.RedirectKind to a domain RedirectKind.
func RedirectKindFromProto(rk v1.RedirectKind) (RedirectKind, error) {
	switch rk {
	case v1.RedirectKind_REDIRECT_KIND_APP_SCHEME:
		return RedirectKindAppScheme, nil
	case v1.RedirectKind_REDIRECT_KIND_LOOPBACK:
		return RedirectKindLoopback, nil
	case v1.RedirectKind_REDIRECT_KIND_H5:
		return RedirectKindH5, nil
	case v1.RedirectKind_REDIRECT_KIND_REAUTH:
		return RedirectKindReauth, nil
	default:
		return "", newError(ErrInvalidArgument, "redirect_kind is required", nil)
	}
}

// DeviceToProto converts a Device to *guildhallv1.Device.
func DeviceToProto(d Device) *v1.Device {
	out := &v1.Device{
		Id:           d.ID,
		MemberId:     d.MemberID,
		ClientKind:   ClientKindToProto(d.ClientKind),
		AppVersion:   d.AppVersion,
		DeviceName:   d.DeviceName,
		IsCurrent:    d.IsCurrent,
		HasReauthKey: d.HasReauthKey,
	}
	if d.LastSeen != nil {
		out.LastSeen = proto.Int64(*d.LastSeen)
	}
	if d.RevokedAt != nil {
		out.RevokedAt = proto.Int64(*d.RevokedAt)
	}
	return out
}

// RoleGrantToProto converts a RoleGrant to *guildhallv1.RoleGrant.
func RoleGrantToProto(g RoleGrant) *v1.RoleGrant {
	out := &v1.RoleGrant{
		MemberId:  g.MemberID,
		Role:      RoleToProto(g.Role),
		Scope:     g.Scope,
		GrantedBy: g.GrantedBy,
		GrantedAt: g.GrantedAt,
		Reason:    g.Reason,
		GrantId:   g.GrantID,
	}
	if g.ExpiresAt != nil {
		out.ExpiresAt = proto.Int64(*g.ExpiresAt)
	}
	return out
}

// MemberToProto converts a Member to *guildhallv1.Member.
func MemberToProto(m Member) *v1.Member {
	status := v1.MemberStatus_MEMBER_STATUS_UNSPECIFIED
	switch m.Status {
	case "invited":
		status = v1.MemberStatus_MEMBER_STATUS_INVITED
	case "active":
		status = v1.MemberStatus_MEMBER_STATUS_ACTIVE
	case "deactivated":
		status = v1.MemberStatus_MEMBER_STATUS_DEACTIVATED
	}
	grants := make([]*v1.RoleGrant, 0, len(m.Roles))
	for _, g := range m.Roles {
		grants = append(grants, RoleGrantToProto(g))
	}
	out := &v1.Member{
		Id:             m.ID,
		Name:           m.Name,
		Status:         status,
		FeishuOpenId:   m.FeishuOpenID,
		FeishuUnionId:  m.FeishuUnionID,
		Language:       m.Language,
		GitName:        m.GitName,
		GitEmail:       m.GitEmail,
		GithubLogin:    m.GitHubLogin,
		DepartmentId:   m.DepartmentID,
		DepartmentName: m.DepartmentName,
		ProvisionedBy:  m.ProvisionedBy,
		DeactivatedBy:  m.DeactivatedBy,
		Roles:          grants,
		ProjectIds:     append([]string(nil), m.ProjectIDs...),
		IsOwner:        m.IsOwner,
		Version:        m.Version,
	}
	if m.ProvisionedAt != nil {
		out.ProvisionedAt = proto.Int64(*m.ProvisionedAt)
	}
	if m.DeactivatedAt != nil {
		out.DeactivatedAt = proto.Int64(*m.DeactivatedAt)
	}
	if m.LastSignInAt != nil {
		out.LastSignInAt = proto.Int64(*m.LastSignInAt)
	}
	if m.FocusUntil != nil {
		out.FocusUntil = proto.Int64(*m.FocusUntil)
	}
	return out
}

func deviceInfoFromProto(di *v1.DeviceInfo) DeviceInfo {
	if di == nil {
		return DeviceInfo{}
	}
	return DeviceInfo{
		DeviceID:        strings.TrimSpace(di.GetDeviceId()),
		ClientKind:      ClientKindFromProto(di.GetClientKind()),
		AppVersion:      di.GetAppVersion(),
		BuildNumber:     di.GetBuildNumber(),
		OSVersion:       di.GetOsVersion(),
		DeviceName:      di.GetDeviceName(),
		Language:        di.GetLanguage(),
		ReauthPublicKey: di.GetReauthPublicKey(),
		PushToken:       di.GetPushToken(),
		PushProvider:    di.GetPushProvider().String(),
		LoopbackPort:    di.GetLoopbackPort(),
	}
}
