package wall

import (
	"context"
	"net/http"
	"strings"

	connect "connectrpc.com/connect/v2"

	v1 "github.com/CodeByVoid/guildhall/backend/gen/guildhall/v1"
	"github.com/CodeByVoid/guildhall/backend/gen/guildhall/v1/guildhallv1connect"
	"github.com/CodeByVoid/guildhall/backend/internal/api"
	"github.com/CodeByVoid/guildhall/backend/internal/identity"
)

// Compile-time check that WallHandler satisfies the generated WallServiceHandler.
var _ guildhallv1connect.WallServiceHandler = (*WallHandler)(nil)

// WallHandler implements Connect guildhall.v1.WallService (wall bearer token only).
type WallHandler struct {
	svc *Service
}

// NewWallHandler constructs a Connect WallServiceHandler backed by svc.
func NewWallHandler(svc *Service) *WallHandler {
	return &WallHandler{svc: svc}
}

// RegisterWallService registers WallHandler on a Connect server.
func RegisterWallService(cs *connect.Server, svc *Service) {
	guildhallv1connect.RegisterWallServiceHandler(cs, NewWallHandler(svc))
}

// GetSnapshot implements WallService.GetSnapshot (wall token only, Dev Plan §2.2 step 7, WP-304).
func (h *WallHandler) GetSnapshot(
	ctx context.Context,
	_ *v1.WallServiceGetSnapshotRequest,
) (*v1.WallServiceGetSnapshotResponse, error) {
	ws, ok := api.WallSessionFromContext(ctx)
	if !ok || strings.TrimSpace(ws.WallID) == "" {
		return nil, ToConnectError(ErrUnauthenticated)
	}
	detail, err := h.svc.GetSnapshot(ctx, ws.WallID)
	if err != nil {
		return nil, ToConnectError(err)
	}
	return &v1.WallServiceGetSnapshotResponse{
		Snapshot: detail.Snapshot,
	}, nil
}

// AuthPairer adapts *Service onto identity.WallPairer so AuthService.PairWall delegates to wall
// while preserving canonical wall_on_hub error details and admin RBAC (WP-304, WP-320).
type AuthPairer struct {
	svc *Service
}

// NewAuthPairer constructs an identity.WallPairer backed by svc.
func NewAuthPairer(svc *Service) *AuthPairer {
	return &AuthPairer{svc: svc}
}

// PairWall implements identity.WallPairer.
func (p *AuthPairer) PairWall(ctx context.Context, req identity.WallPairInput) (identity.WallPairOutput, error) {
	actorID := p.svc.resolveActorID(ctx)
	isHubLocal := IsHubLocalFromContext(ctx) || p.svc.isHubLocalFromConnectHeaders(ctx)

	mode, err := ParseMode(req.Mode)
	if err != nil {
		return identity.WallPairOutput{}, ToConnectError(err)
	}
	in := PairWallInput{
		IdempotencyKey:  req.IdempotencyKey,
		PairingCode:     req.PairingCode,
		ActorID:         actorID,
		Name:            req.Name,
		Scope:           req.Scope,
		Mode:            mode,
		AmbientStart:    req.AmbientStart,
		AmbientStartSet: req.AmbientStart != nil,
		Language:        req.Language,
		AppVersion:      req.AppVersion,
		IsHubLocal:      isHubLocal,
	}
	res, err := p.svc.PairWall(ctx, in)
	if err != nil {
		return identity.WallPairOutput{}, ToConnectError(err)
	}
	api.MarkAuditRecorded(ctx)
	return identity.WallPairOutput{
		ID:           res.Device.ID,
		Name:         res.Device.Name,
		Scope:        res.Device.Scope,
		Mode:         string(res.Device.Mode),
		AmbientStart: cloneStringPtr(res.Device.AmbientStart),
		AppVersion:   res.Device.AppVersion,
		PairedBy:     res.Device.PairedBy,
		LastSeen:     cloneInt64Ptr(res.Device.LastSeen),
		RevokedAt:    cloneInt64Ptr(res.Device.RevokedAt),
		Version:      res.Device.Version,
		WallToken:    res.WallToken,
	}, nil
}

// AdminHandler implements the AdminService wall RPCs (`ListWalls`, `UpdateWall`, `RevokeWall`)
// matching guildhallv1connect.AdminServiceHandler verbatim, plus the WP-320 panel operations
// (`PairWall`, `ListWallDevices`, `UpdateWallDevice`, `RevokeWallDevice`, `GetWallPreview`,
// `CreatePairingCode`). Every admin method enforces `admin` or `super_admin` via policy.Engine.
type AdminHandler struct {
	svc *Service
}

// NewAdminHandler constructs a wall AdminHandler backed by svc.
func NewAdminHandler(svc *Service) *AdminHandler {
	return &AdminHandler{svc: svc}
}

// ListWalls implements AdminService.ListWalls (WP-320).
func (h *AdminHandler) ListWalls(
	ctx context.Context,
	_ *v1.ListWallsRequest,
) (*v1.ListWallsResponse, error) {
	actorID := h.svc.resolveActorID(ctx)
	if actorID == "" {
		return nil, ToConnectError(ErrUnauthenticated)
	}
	devs, err := h.svc.ListWallDevices(ctx, actorID)
	if err != nil {
		return nil, ToConnectError(err)
	}
	walls := make([]*v1.WallDevice, 0, len(devs))
	for _, d := range devs {
		walls = append(walls, d.ToProto())
	}
	return &v1.ListWallsResponse{Walls: walls}, nil
}

// UpdateWall implements AdminService.UpdateWall (WP-320).
func (h *AdminHandler) UpdateWall(
	ctx context.Context,
	req *v1.UpdateWallRequest,
) (*v1.UpdateWallResponse, error) {
	actorID := h.svc.resolveActorID(ctx)
	if actorID == "" {
		return nil, ToConnectError(ErrUnauthenticated)
	}
	in := UpdateWallInput{
		IdempotencyKey:  req.GetIdempotencyKey(),
		WallID:          req.GetWallId(),
		ExpectedVersion: req.GetExpectedVersion(),
	}
	if req.Name != nil {
		v := req.GetName()
		in.Name = &v
	}
	if req.Scope != nil {
		v := req.GetScope()
		in.Scope = &v
	}
	if req.GetMode() != v1.WallMode_WALL_MODE_UNSPECIFIED {
		m, err := ModeFromProto(req.GetMode())
		if err != nil {
			return nil, ToConnectError(err)
		}
		in.Mode = &m
	}
	if req.AmbientStart != nil {
		v := req.GetAmbientStart()
		in.AmbientStart = &v
		in.AmbientStartSet = true
	}

	dev, err := h.svc.UpdateWallDevice(ctx, actorID, in)
	if err != nil {
		return nil, ToConnectError(err)
	}
	api.MarkAuditRecorded(ctx)
	return &v1.UpdateWallResponse{Wall: dev.ToProto()}, nil
}

// RevokeWall implements AdminService.RevokeWall (WP-320).
func (h *AdminHandler) RevokeWall(
	ctx context.Context,
	req *v1.RevokeWallRequest,
) (*v1.RevokeWallResponse, error) {
	actorID := h.svc.resolveActorID(ctx)
	if actorID == "" {
		return nil, ToConnectError(ErrUnauthenticated)
	}
	dev, err := h.svc.RevokeWallDevice(ctx, actorID, RevokeWallInput{
		IdempotencyKey: req.GetIdempotencyKey(),
		WallID:         req.GetWallId(),
	})
	if err != nil {
		return nil, ToConnectError(err)
	}
	api.MarkAuditRecorded(ctx)
	return &v1.RevokeWallResponse{Wall: dev.ToProto()}, nil
}

// PairWall executes Connect-shaped PairWall directly through AdminHandler (enforcing admin/super_admin
// RBAC and the 8 GB lean wall_on_hub rule).
func (h *AdminHandler) PairWall(
	ctx context.Context,
	req *v1.PairWallRequest,
) (*v1.PairWallResponse, error) {
	actorID := h.svc.resolveActorID(ctx)
	isHubLocal := IsHubLocalFromContext(ctx) || h.svc.isHubLocalFromConnectHeaders(ctx)

	mode, err := ModeFromProto(req.GetMode())
	if err != nil {
		return nil, ToConnectError(err)
	}
	var amb *string
	if req.AmbientStart != nil {
		v := req.GetAmbientStart()
		amb = &v
	}
	res, err := h.svc.PairWall(ctx, PairWallInput{
		IdempotencyKey:  req.GetIdempotencyKey(),
		PairingCode:     req.GetPairingCode(),
		ActorID:         actorID,
		Name:            req.GetName(),
		Scope:           req.GetScope(),
		Mode:            mode,
		AmbientStart:    amb,
		AmbientStartSet: req.AmbientStart != nil,
		Language:        req.GetLanguage(),
		AppVersion:      req.GetAppVersion(),
		IsHubLocal:      isHubLocal,
	})
	if err != nil {
		return nil, ToConnectError(err)
	}
	api.MarkAuditRecorded(ctx)
	return &v1.PairWallResponse{
		Wall:      res.Device.ToProto(),
		WallToken: res.WallToken,
	}, nil
}

// ListWallDevices returns rich WP-320 WallDevice rows (with Kind, Status, ScopeProjectIDs,
// AmbientStart, AppVersion, LastSeen, RevokedAt) for P18 › Walls.
func (h *AdminHandler) ListWallDevices(ctx context.Context) ([]WallDevice, error) {
	actorID := h.svc.resolveActorID(ctx)
	if actorID == "" {
		return nil, ToConnectError(ErrUnauthenticated)
	}
	devs, err := h.svc.ListWallDevices(ctx, actorID)
	if err != nil {
		return nil, ToConnectError(err)
	}
	return devs, nil
}

// UpdateWallDevice updates a wall device using the rich WP-320 domain input.
func (h *AdminHandler) UpdateWallDevice(ctx context.Context, in UpdateWallInput) (WallDevice, error) {
	actorID := h.svc.resolveActorID(ctx)
	if actorID == "" {
		return WallDevice{}, ToConnectError(ErrUnauthenticated)
	}
	dev, err := h.svc.UpdateWallDevice(ctx, actorID, in)
	if err != nil {
		return WallDevice{}, ToConnectError(err)
	}
	api.MarkAuditRecorded(ctx)
	return dev, nil
}

// RevokeWallDevice revokes a wall device using the rich WP-320 domain input.
func (h *AdminHandler) RevokeWallDevice(ctx context.Context, in RevokeWallInput) (WallDevice, error) {
	actorID := h.svc.resolveActorID(ctx)
	if actorID == "" {
		return WallDevice{}, ToConnectError(ErrUnauthenticated)
	}
	dev, err := h.svc.RevokeWallDevice(ctx, actorID, in)
	if err != nil {
		return WallDevice{}, ToConnectError(err)
	}
	api.MarkAuditRecorded(ctx)
	return dev, nil
}

// GetWallPreview renders a low-frame-rate (1 fps) preview snapshot for P18 › Walls (WP-320).
func (h *AdminHandler) GetWallPreview(ctx context.Context, in PreviewInput) (WallPreview, error) {
	actorID := h.svc.resolveActorID(ctx)
	if actorID == "" {
		return WallPreview{}, ToConnectError(ErrUnauthenticated)
	}
	prev, err := h.svc.GetWallPreview(ctx, actorID, in)
	if err != nil {
		return WallPreview{}, ToConnectError(err)
	}
	return prev, nil
}

// CreatePairingCode generates a 6-character pairing code for a TV or web wall screen.
func (h *AdminHandler) CreatePairingCode(ctx context.Context, in CreatePairingCodeInput) (PairingCode, error) {
	if !in.IsHubLocal && (IsHubLocalFromContext(ctx) || h.svc.isHubLocalFromConnectHeaders(ctx)) {
		in.IsHubLocal = true
	}
	pc, err := h.svc.CreatePairingCode(ctx, in)
	if err != nil {
		return PairingCode{}, ToConnectError(err)
	}
	return pc, nil
}

// resolveActorID extracts the authenticated member ID from identity context, falling back to
// verifying the Connect Authorization Bearer header when called on a public procedure (PairWall).
func (s *Service) resolveActorID(ctx context.Context) string {
	if sess, ok := identity.SessionFromContext(ctx); ok && sess.MemberID != "" {
		return sess.MemberID
	}
	if s.tokens == nil {
		return ""
	}
	callInfo, ok := connect.CallInfoForServerContext(ctx)
	if !ok {
		return ""
	}
	tok, ok := identity.ExtractBearerToken(callInfo.RequestHeader().Get("Authorization"))
	if !ok {
		return ""
	}
	sess, err := s.tokens.VerifyAccessToken(ctx, tok)
	if err != nil {
		return ""
	}
	return sess.MemberID
}

func (s *Service) isHubLocalFromConnectHeaders(ctx context.Context) bool {
	callInfo, ok := connect.CallInfoForServerContext(ctx)
	if !ok {
		return false
	}
	hdr := callInfo.RequestHeader()
	if hdr == nil {
		return false
	}
	httpHdr := http.Header{}
	for _, k := range []string{"X-Guildhall-Hub-Local", "X-Forwarded-For", "X-Real-IP"} {
		if v := hdr.Get(k); v != "" {
			httpHdr.Set(k, v)
		}
	}
	return IsHubLocalHTTPRequest(&http.Request{Header: httpHdr}, s.cfg.HubLocalIPs)
}

// AdminServiceStub embeds UnimplementedAdminServiceHandler and routes ListWalls, UpdateWall,
// and RevokeWall to AdminHandler for standalone Connect registration in tests and wiring.
type AdminServiceStub struct {
	guildhallv1connect.UnimplementedAdminServiceHandler
	admin *AdminHandler
}

// NewAdminServiceStub wraps AdminHandler as a full guildhallv1connect.AdminServiceHandler.
func NewAdminServiceStub(svc *Service) *AdminServiceStub {
	return &AdminServiceStub{admin: NewAdminHandler(svc)}
}

func (a *AdminServiceStub) ListWalls(ctx context.Context, req *v1.ListWallsRequest) (*v1.ListWallsResponse, error) {
	return a.admin.ListWalls(ctx, req)
}

func (a *AdminServiceStub) UpdateWall(ctx context.Context, req *v1.UpdateWallRequest) (*v1.UpdateWallResponse, error) {
	return a.admin.UpdateWall(ctx, req)
}

func (a *AdminServiceStub) RevokeWall(ctx context.Context, req *v1.RevokeWallRequest) (*v1.RevokeWallResponse, error) {
	return a.admin.RevokeWall(ctx, req)
}

// WallDeviceFromProto extracts fields from *v1.WallDevice for caller convenience.
func WallDeviceFromProto(wd *v1.WallDevice) WallDevice {
	if wd == nil {
		return WallDevice{}
	}
	mode, err := ModeFromProto(wd.GetMode())
	if err != nil {
		mode = ModeFull
	}
	scope, ids, _ := NormalizeScope(wd.GetScope(), nil)
	out := WallDevice{
		ID:              wd.GetId(),
		Name:            wd.GetName(),
		Scope:           scope,
		ScopeProjectIDs: ids,
		Mode:            mode,
		AppVersion:      wd.GetAppVersion(),
		PairedBy:        wd.GetPairedBy(),
		Version:         wd.GetVersion(),
	}
	if wd.AmbientStart != nil {
		v := wd.GetAmbientStart()
		out.AmbientStart = &v
	}
	if wd.LastSeen != nil {
		v := wd.GetLastSeen()
		out.LastSeen = &v
	}
	if wd.RevokedAt != nil {
		v := wd.GetRevokedAt()
		out.RevokedAt = &v
		out.Status = StatusRevoked
	}
	return out
}
