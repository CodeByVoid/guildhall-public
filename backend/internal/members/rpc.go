package members

import (
	"context"
	"fmt"

	connect "connectrpc.com/connect/v2"
	"google.golang.org/protobuf/proto"

	v1 "github.com/CodeByVoid/guildhall/backend/gen/guildhall/v1"
	"github.com/CodeByVoid/guildhall/backend/internal/api"
	"github.com/CodeByVoid/guildhall/backend/internal/identity"
)

// AdminHandler exposes Connect RPC adapters for all WP-181 AdminService member and ownership
// methods (ListMembers, ProvisionMember, UpdateMember, DeactivateMember, ReactivateMember,
// StartOwnershipTransfer, AcceptOwnershipTransfer — contracts/proto/guildhall/v1/members.proto).
type AdminHandler struct {
	svc *Service
}

// NewAdminHandler wraps svc as a Connect RPC adapter for AdminService.
func NewAdminHandler(svc *Service) *AdminHandler {
	return &AdminHandler{svc: svc}
}

// ListMembers implements AdminService.ListMembers.
func (h *AdminHandler) ListMembers(
	ctx context.Context,
	req *v1.AdminServiceListMembersRequest,
) (*v1.AdminServiceListMembersResponse, error) {
	sess, err := h.requireSession(ctx)
	if err != nil {
		return nil, ToConnectError(err)
	}
	states := make([]string, 0, len(req.GetState()))
	for _, st := range req.GetState() {
		if st == v1.MemberStatus_MEMBER_STATUS_UNSPECIFIED {
			continue
		}
		s, err := MemberStatusFromProto(st)
		if err != nil {
			return nil, ToConnectError(err)
		}
		states = append(states, s)
	}
	var roleFilter identity.Role
	if req.GetRole() != v1.Role_ROLE_UNSPECIFIED {
		roleFilter, err = identity.RoleFromProto(req.GetRole())
		if err != nil {
			return nil, ToConnectError(err)
		}
	}
	res, err := h.svc.ListMembers(ctx, ListMembersInput{
		ActorID:                 sess.MemberID,
		States:                  states,
		Query:                   req.GetQuery(),
		Role:                    roleFilter,
		ProjectID:               req.GetProjectId(),
		DepartmentID:            req.GetDepartmentId(),
		IncludeFeishuCandidates: req.GetIncludeFeishuCandidates(),
		PageToken:               req.GetPageToken(),
		PageSize:                int(req.GetPageSize()),
	})
	if err != nil {
		return nil, ToConnectError(err)
	}
	outMembers := make([]*v1.Member, 0, len(res.Members))
	for _, m := range res.Members {
		outMembers = append(outMembers, identity.MemberToProto(m))
	}
	outCandidates := make([]*v1.FeishuCandidate, 0, len(res.FeishuCandidates))
	for _, c := range res.FeishuCandidates {
		outCandidates = append(outCandidates, FeishuCandidateToProto(c))
	}
	return &v1.AdminServiceListMembersResponse{
		Members:          outMembers,
		FeishuCandidates: outCandidates,
		NextPageToken:    res.NextPageToken,
	}, nil
}

// ProvisionMember implements AdminService.ProvisionMember.
func (h *AdminHandler) ProvisionMember(
	ctx context.Context,
	req *v1.ProvisionMemberRequest,
) (*v1.ProvisionMemberResponse, error) {
	sess, err := h.requireSession(ctx)
	if err != nil {
		return nil, ToConnectError(err)
	}
	roles := make([]RoleGrantSpec, 0, len(req.GetRoles()))
	for _, rg := range req.GetRoles() {
		if rg == nil {
			continue
		}
		role, err := identity.RoleFromProto(rg.GetRole())
		if err != nil {
			return nil, ToConnectError(err)
		}
		var exp *int64
		if rg.ExpiresAt != nil {
			v := rg.GetExpiresAt()
			exp = &v
		}
		roles = append(roles, RoleGrantSpec{
			Role:      role,
			Scope:     rg.GetScope(),
			ExpiresAt: exp,
		})
	}
	var sendInvite *bool
	if req.SendInvite != nil {
		v := req.GetSendInvite()
		sendInvite = &v
	}
	res, err := h.svc.ProvisionMember(ctx, ProvisionMemberInput{
		ActorID:       sess.MemberID,
		ClientKind:    sess.ClientKind,
		FeishuOpenID:  req.GetFeishuOpenId(),
		FeishuUnionID: req.GetFeishuUnionId(),
		Name:          req.GetName(),
		DepartmentID:  req.GetDepartmentId(),
		Language:      req.GetLanguage(),
		Roles:         roles,
		ProjectIDs:    req.GetProjectIds(),
		SendInvite:    sendInvite,
	})
	if err != nil {
		return nil, ToConnectError(err)
	}
	api.MarkAuditRecorded(ctx)
	return &v1.ProvisionMemberResponse{
		Member: identity.MemberToProto(res.Member),
	}, nil
}

// UpdateMember implements AdminService.UpdateMember.
func (h *AdminHandler) UpdateMember(
	ctx context.Context,
	req *v1.UpdateMemberRequest,
) (*v1.UpdateMemberResponse, error) {
	sess, err := h.requireSession(ctx)
	if err != nil {
		return nil, ToConnectError(err)
	}
	in := UpdateMemberInput{
		ActorID:         sess.MemberID,
		ClientKind:      sess.ClientKind,
		MemberID:        req.GetMemberId(),
		ExpectedVersion: req.GetExpectedVersion(),
	}
	if p := req.GetPatch(); p != nil {
		if p.Name != nil {
			v := p.GetName()
			in.Name = &v
		}
		if p.DepartmentId != nil {
			v := p.GetDepartmentId()
			in.DepartmentID = &v
		}
		if p.Language != nil {
			v := p.GetLanguage()
			in.Language = &v
		}
		if p.GetSetProjectIds() {
			in.SetProjectIDs = true
			in.ProjectIDs = append([]string(nil), p.GetProjectIds()...)
		}
	}
	updated, err := h.svc.UpdateMember(ctx, in)
	if err != nil {
		return nil, ToConnectError(err)
	}
	api.MarkAuditRecorded(ctx)
	return &v1.UpdateMemberResponse{
		Member: identity.MemberToProto(updated),
	}, nil
}

// DeactivateMember implements AdminService.DeactivateMember.
func (h *AdminHandler) DeactivateMember(
	ctx context.Context,
	req *v1.DeactivateMemberRequest,
) (*v1.DeactivateMemberResponse, error) {
	sess, err := h.requireSession(ctx)
	if err != nil {
		return nil, ToConnectError(err)
	}
	res, err := h.svc.DeactivateMember(ctx, DeactivateMemberInput{
		ActorID:     sess.MemberID,
		ClientKind:  sess.ClientKind,
		MemberID:    req.GetMemberId(),
		Reason:      req.GetReason(),
		ConfirmName: req.GetConfirmName(),
	})
	if err != nil {
		return nil, ToConnectError(err)
	}
	api.MarkAuditRecorded(ctx)
	return &v1.DeactivateMemberResponse{
		Member:     identity.MemberToProto(res.Member),
		HandoverId: res.HandoverID,
	}, nil
}

// ReactivateMember implements AdminService.ReactivateMember.
func (h *AdminHandler) ReactivateMember(
	ctx context.Context,
	req *v1.ReactivateMemberRequest,
) (*v1.ReactivateMemberResponse, error) {
	sess, err := h.requireSession(ctx)
	if err != nil {
		return nil, ToConnectError(err)
	}
	updated, err := h.svc.ReactivateMember(ctx, ReactivateMemberInput{
		ActorID:    sess.MemberID,
		ClientKind: sess.ClientKind,
		MemberID:   req.GetMemberId(),
		Reason:     req.GetReason(),
	})
	if err != nil {
		return nil, ToConnectError(err)
	}
	api.MarkAuditRecorded(ctx)
	return &v1.ReactivateMemberResponse{
		Member: identity.MemberToProto(updated),
	}, nil
}

// StartOwnershipTransfer implements AdminService.StartOwnershipTransfer.
func (h *AdminHandler) StartOwnershipTransfer(
	ctx context.Context,
	req *v1.StartOwnershipTransferRequest,
) (*v1.StartOwnershipTransferResponse, error) {
	sess, err := h.requireSession(ctx)
	if err != nil {
		return nil, ToConnectError(err)
	}
	tr, err := h.svc.StartOwnershipTransfer(ctx, StartOwnershipTransferInput{
		ActorID:    sess.MemberID,
		ClientKind: sess.ClientKind,
		ToMemberID: req.GetToMemberId(),
	})
	if err != nil {
		return nil, ToConnectError(err)
	}
	api.MarkAuditRecorded(ctx)
	return &v1.StartOwnershipTransferResponse{
		Transfer: OwnershipTransferToProto(tr),
	}, nil
}

// AcceptOwnershipTransfer implements AdminService.AcceptOwnershipTransfer.
// Allowed on desktop without re-auth, and on mobile/H5 with fresh re-authentication proof (Master Plan C1).
func (h *AdminHandler) AcceptOwnershipTransfer(
	ctx context.Context,
	req *v1.AcceptOwnershipTransferRequest,
) (*v1.AcceptOwnershipTransferResponse, error) {
	sess, err := h.requireSession(ctx)
	if err != nil {
		return nil, ToConnectError(err)
	}
	if isMobileOrH5Client(sess.ClientKind) {
		if rerr := api.RequireFreshReauth(ctx, h.svc.now(), api.DefaultReauthTTL); rerr != nil {
			return nil, ToConnectError(newError(ErrReauthRequired, "mobile or H5 ownership acceptance requires fresh re-authentication", rerr))
		}
	}
	res, err := h.svc.AcceptOwnershipTransfer(ctx, AcceptOwnershipTransferInput{
		ActorID:    sess.MemberID,
		ClientKind: sess.ClientKind,
		TransferID: req.GetTransferId(),
	})
	if err != nil {
		return nil, ToConnectError(err)
	}
	api.MarkAuditRecorded(ctx)
	return &v1.AcceptOwnershipTransferResponse{
		Owner:    HubOwnerToProto(res.Owner),
		Transfer: OwnershipTransferToProto(res.Transfer),
	}, nil
}

// requireSession uses a Session placed in ctx by api auth middleware (WP-017) or, when called
// directly in standalone servers/tests, authenticates the Authorization: Bearer header from Connect
// server CallInfo.
func (h *AdminHandler) requireSession(ctx context.Context) (identity.Session, error) {
	if sess, ok := identity.SessionFromContext(ctx); ok {
		return sess, nil
	}
	call, ok := connect.CallInfoForServerContext(ctx)
	if !ok {
		return identity.Session{}, newError(ErrUnauthenticated, "missing authentication", nil)
	}
	tok, ok := identity.ExtractBearerToken(call.RequestHeader().Get("Authorization"))
	if !ok {
		return identity.Session{}, newError(ErrUnauthenticated, "missing bearer token", nil)
	}
	return h.svc.identity.VerifyAccessToken(ctx, tok)
}

// MemberStatusFromProto converts guildhall.v1.MemberStatus to a canonical DB status string.
func MemberStatusFromProto(st v1.MemberStatus) (string, error) {
	switch st {
	case v1.MemberStatus_MEMBER_STATUS_INVITED:
		return "invited", nil
	case v1.MemberStatus_MEMBER_STATUS_ACTIVE:
		return "active", nil
	case v1.MemberStatus_MEMBER_STATUS_DEACTIVATED:
		return "deactivated", nil
	default:
		return "", newError(ErrInvalidArgument, fmt.Sprintf("unknown member status %v", st), nil)
	}
}

// FeishuCandidateToProto converts a FeishuContact to *guildhallv1.FeishuCandidate.
func FeishuCandidateToProto(c FeishuContact) *v1.FeishuCandidate {
	return &v1.FeishuCandidate{
		OpenId:         c.OpenID,
		UnionId:        c.UnionID,
		Name:           c.Name,
		Email:          c.Email,
		DepartmentId:   c.DepartmentID,
		DepartmentName: c.DepartmentName,
	}
}

// OwnershipTransferStateToProto converts a transfer state string to guildhall.v1.OwnershipTransferState.
func OwnershipTransferStateToProto(st string) v1.OwnershipTransferState {
	switch st {
	case OwnershipTransferPending:
		return v1.OwnershipTransferState_OWNERSHIP_TRANSFER_STATE_PENDING
	case OwnershipTransferAccepted:
		return v1.OwnershipTransferState_OWNERSHIP_TRANSFER_STATE_ACCEPTED
	case OwnershipTransferCancelled:
		return v1.OwnershipTransferState_OWNERSHIP_TRANSFER_STATE_CANCELLED
	case OwnershipTransferExpired:
		return v1.OwnershipTransferState_OWNERSHIP_TRANSFER_STATE_EXPIRED
	default:
		return v1.OwnershipTransferState_OWNERSHIP_TRANSFER_STATE_UNSPECIFIED
	}
}

// OwnershipTransferToProto converts an OwnershipTransfer to *guildhallv1.OwnershipTransfer.
func OwnershipTransferToProto(tr OwnershipTransfer) *v1.OwnershipTransfer {
	out := &v1.OwnershipTransfer{
		Id:        tr.ID,
		From:      &v1.MemberRef{MemberId: tr.FromID, Name: tr.FromName},
		To:        &v1.MemberRef{MemberId: tr.ToID, Name: tr.ToName},
		StartedAt: tr.StartedAt,
		ExpiresAt: tr.ExpiresAt,
		State:     OwnershipTransferStateToProto(tr.State),
	}
	if tr.ResolvedAt != nil {
		out.ResolvedAt = proto.Int64(*tr.ResolvedAt)
	}
	return out
}

// HubOwnerToProto converts a HubOwner to *guildhallv1.HubOwner.
func HubOwnerToProto(o HubOwner) *v1.HubOwner {
	return &v1.HubOwner{
		Member:          &v1.MemberRef{MemberId: o.MemberID, Name: o.MemberName},
		Since:           o.Since,
		TransferredFrom: o.TransferredFrom,
	}
}
