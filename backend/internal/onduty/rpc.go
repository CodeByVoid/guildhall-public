package onduty

import (
	"context"

	connect "connectrpc.com/connect/v2"

	v1 "github.com/CodeByVoid/guildhall/backend/gen/guildhall/v1"
	"github.com/CodeByVoid/guildhall/backend/internal/api"
	"github.com/CodeByVoid/guildhall/backend/internal/identity"
)

// AdminHandler exposes Connect RPC methods for AdminService on-duty endpoints:
// GetOnDutyRoster, SaveOnDutyRoster, and GetOnDutyNow (contracts/proto/guildhall/v1/onduty.proto).
type AdminHandler struct {
	svc *Service
}

// NewAdminHandler wraps svc as a Connect RPC adapter for AdminService.
func NewAdminHandler(svc *Service) *AdminHandler {
	return &AdminHandler{svc: svc}
}

// GetOnDutyRoster implements AdminService.GetOnDutyRoster.
func (h *AdminHandler) GetOnDutyRoster(
	ctx context.Context,
	req *v1.GetOnDutyRosterRequest,
) (*v1.GetOnDutyRosterResponse, error) {
	sess, err := h.requireSession(ctx)
	if err != nil {
		return nil, ToConnectError(err)
	}
	res, err := h.svc.GetOnDutyRoster(ctx, sess.MemberID, req.GetRosterId())
	if err != nil {
		return nil, ToConnectError(err)
	}
	resp := &v1.GetOnDutyRosterResponse{
		Slots: make([]*v1.OnDutySlot, 0, len(res.Slots)),
	}
	if res.Roster != nil {
		resp.Roster = RosterToProto(*res.Roster)
	}
	for _, sl := range res.Slots {
		resp.Slots = append(resp.Slots, SlotToProto(sl))
	}
	return resp, nil
}

// SaveOnDutyRoster implements AdminService.SaveOnDutyRoster.
func (h *AdminHandler) SaveOnDutyRoster(
	ctx context.Context,
	req *v1.SaveOnDutyRosterRequest,
) (*v1.SaveOnDutyRosterResponse, error) {
	sess, err := h.requireSession(ctx)
	if err != nil {
		return nil, ToConnectError(err)
	}
	pr := req.GetRoster()
	if pr == nil {
		return nil, ToConnectError(fieldError("roster", "required", "roster is required"))
	}
	rotation, err := RotationFromProto(pr.GetRotation())
	if err != nil {
		return nil, ToConnectError(err)
	}

	slots := make([]Slot, 0, len(req.GetSlots()))
	for _, ps := range req.GetSlots() {
		if ps == nil {
			continue
		}
		kind, kerr := SlotKindFromProto(ps.GetKind())
		if kerr != nil {
			return nil, ToConnectError(kerr)
		}
		slots = append(slots, Slot{
			ID:       ps.GetId(),
			RosterID: ps.GetRosterId(),
			MemberID: ps.GetMember().GetMemberId(),
			Kind:     kind,
			StartsAt: ps.GetStartsAt(),
			EndsAt:   ps.GetEndsAt(),
		})
	}

	res, err := h.svc.SaveOnDutyRoster(ctx, SaveRosterInput{
		ActorID:        sess.MemberID,
		ClientKind:     string(sess.ClientKind),
		DeviceID:       sess.DeviceID,
		IdempotencyKey: req.GetIdempotencyKey(),
		Roster: Roster{
			ID:                     pr.GetId(),
			Name:                   pr.GetName(),
			Timezone:               pr.GetTimezone(),
			Rotation:               rotation,
			HandoffTime:            pr.GetHandoffTime(),
			Enabled:                pr.GetEnabled(),
			Version:                pr.GetVersion(),
			WeeklyStartDate:        pr.GetWeeklyStartDate(),
			WeeklyPrimaryMemberIDs: append([]string(nil), pr.GetWeeklyPrimaryMemberIds()...),
			WeeklyBackupMemberIDs:  append([]string(nil), pr.GetWeeklyBackupMemberIds()...),
		},
		Slots:           slots,
		ExpectedVersion: req.GetExpectedVersion(),
	})
	if err != nil {
		return nil, ToConnectError(err)
	}
	api.MarkAuditRecorded(ctx)

	outSlots := make([]*v1.OnDutySlot, 0, len(res.Slots))
	for _, sl := range res.Slots {
		outSlots = append(outSlots, SlotToProto(sl))
	}
	return &v1.SaveOnDutyRosterResponse{
		Roster: RosterToProto(res.Roster),
		Slots:  outSlots,
	}, nil
}

// GetOnDutyNow implements AdminService.GetOnDutyNow.
// Any signed-in active member may call it; non-admins receive the primary's name only (no backup).
func (h *AdminHandler) GetOnDutyNow(
	ctx context.Context,
	_ *v1.GetOnDutyNowRequest,
) (*v1.GetOnDutyNowResponse, error) {
	sess, err := h.requireSession(ctx)
	if err != nil {
		return nil, ToConnectError(err)
	}
	nowState, isAdmin, err := h.svc.GetOnDutyNowForMember(ctx, sess.MemberID)
	if err != nil {
		return nil, ToConnectError(err)
	}
	return &v1.GetOnDutyNowResponse{
		OnDuty: NowToProtoForCaller(nowState, isAdmin),
	}, nil
}

func (h *AdminHandler) requireSession(ctx context.Context) (identity.Session, error) {
	if sess, ok := identity.SessionFromContext(ctx); ok {
		return sess, nil
	}
	if h.svc.deps.Sessions == nil {
		return identity.Session{}, newError(ErrUnauthenticated, "missing authentication", nil)
	}
	call, ok := connect.CallInfoForServerContext(ctx)
	if !ok {
		return identity.Session{}, newError(ErrUnauthenticated, "missing authentication", nil)
	}
	tok, ok := identity.ExtractBearerToken(call.RequestHeader().Get("Authorization"))
	if !ok {
		return identity.Session{}, newError(ErrUnauthenticated, "missing bearer token", nil)
	}
	return h.svc.deps.Sessions.VerifyAccessToken(ctx, tok)
}
