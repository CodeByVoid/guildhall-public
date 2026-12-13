package wall

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"strings"

	connect "connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connectproto"
	"google.golang.org/protobuf/proto"

	v1 "github.com/CodeByVoid/guildhall/backend/gen/guildhall/v1"
	"github.com/CodeByVoid/guildhall/backend/internal/api"
)

// Error is a canonical domain error for internal/wall carrying lower_snake wire reasons
// matching contracts/errors.md (R1) and implementing api.WireError.
type Error struct {
	Code              connect.Code
	Reason            string
	Message           string
	Params            map[string]string
	Link              string
	CurrentEntity     []byte
	CurrentEntityType string
	Cause             error
}

var _ api.WireError = (*Error)(nil)

func (e *Error) Error() string {
	if e.Reason != "" {
		return fmt.Sprintf("wall: %s/%s: %s", e.Code, e.Reason, e.Message)
	}
	return fmt.Sprintf("wall: %s: %s", e.Code, e.Message)
}

func (e *Error) Unwrap() error          { return e.Cause }
func (e *Error) WireCode() connect.Code { return e.Code }
func (e *Error) WireReason() string     { return e.Reason }
func (e *Error) WireMessage() string    { return e.Message }

// Is matches sentinel *Error values by (Code, Reason).
func (e *Error) Is(target error) bool {
	t, ok := target.(*Error)
	if !ok {
		return false
	}
	return e.Code == t.Code && e.Reason == t.Reason
}

// Sentinel domain errors for errors.Is checks.
var (
	ErrUnauthenticated = &Error{
		Code:    connect.CodeUnauthenticated,
		Reason:  api.ReasonTokenExpired,
		Message: "authentication required",
	}
	ErrDeviceRevoked = &Error{
		Code:    connect.CodeUnauthenticated,
		Reason:  api.ReasonDeviceRevoked,
		Message: "wall device has been revoked",
	}
	ErrPermissionDenied = &Error{
		Code:    connect.CodePermissionDenied,
		Reason:  api.ReasonRole,
		Message: "admin or super_admin role is required",
	}
	ErrNotFound = &Error{
		Code:    connect.CodeNotFound,
		Message: "wall device not found",
	}
	ErrInvalidArgument = &Error{
		Code:    connect.CodeInvalidArgument,
		Message: "invalid wall request",
	}
	ErrInvalidPairingCode = &Error{
		Code:    connect.CodeInvalidArgument,
		Message: "This code is not valid. Codes last 10 minutes; check the TV for a new one.",
	}
	ErrVersionConflict = &Error{
		Code:    connect.CodeAborted,
		Reason:  api.ReasonVersionConflict,
		Message: "wall device version conflict",
	}
	ErrWallOnHub = &Error{
		Code:   connect.CodeFailedPrecondition,
		Reason: api.ReasonWallOnHub,
		// Friendly guidance message; never includes raw error code text (WP-320 step 4).
		Message: "The wall runs on an Apple TV or in a browser on another computer, not on this hub, so the hub keeps its memory for agents.",
	}
)

func newInvalidArg(msg string) *Error {
	return &Error{
		Code:    connect.CodeInvalidArgument,
		Message: msg,
	}
}

func newNotFound(wallID string) *Error {
	return &Error{
		Code:    connect.CodeNotFound,
		Message: fmt.Sprintf("wall device %q not found", wallID),
	}
}

func newVersionConflict(cur WallDevice) *Error {
	raw, _ := proto.Marshal(cur.ToProto())
	return &Error{
		Code:              connect.CodeAborted,
		Reason:            api.ReasonVersionConflict,
		Message:           fmt.Sprintf("wall device %q has version %d", cur.ID, cur.Version),
		CurrentEntity:     raw,
		CurrentEntityType: "guildhall.v1.WallDevice",
	}
}

// NewWallOnHubError builds the canonical failed_precondition/wall_on_hub error with guidance
// metadata (`wall.pair.onHub` and hub web wall URL) and friendly non-code user text (Part 21, WP-320).
func NewWallOnHubError(wallURL string) *Error {
	u := strings.TrimSpace(wallURL)
	if u == "" {
		u = DefaultHubWebWallURL
	}
	return &Error{
		Code:   connect.CodeFailedPrecondition,
		Reason: api.ReasonWallOnHub,
		Message: fmt.Sprintf(
			"The wall runs on an Apple TV or in a browser on another computer, not on this hub, so the hub keeps its memory for agents. Install Guild Hall TV on the Apple TV, or open %s in a browser on another computer, then enter the code it shows.",
			u,
		),
		Params: map[string]string{
			"guidance_key": GuidanceKeyPairOnHub,
			"wallUrl":      u,
			"wall_url":     u,
		},
		Link: u,
	}
}

// ToConnectError converts a wall domain error into a local *connect.Error carrying a canonical
// *v1.ErrorDetail (preserving Params, Link, and CurrentEntity through both identity.ToConnectError
// and api.NormalizeError).
func ToConnectError(err error) *connect.Error {
	if err == nil {
		return nil
	}
	var ce *connect.Error
	if errors.As(err, &ce) {
		return ce
	}
	var we *Error
	if !errors.As(err, &we) {
		return connect.NewError(connect.CodeInternal, "internal error").WithCause(err)
	}
	// Do not attach `we` itself as Cause because api.NormalizeError checks api.WireError
	// before local *connect.Error and would strip Params/Link/CurrentEntity.
	out := connect.NewError(we.Code, we.Message)
	if we.Cause != nil {
		out = out.WithCause(we.Cause)
	}
	det := &v1.ErrorDetail{
		Reason:            we.Reason,
		Message:           we.Message,
		Params:            we.Params,
		Link:              we.Link,
		CurrentEntity:     we.CurrentEntity,
		CurrentEntityType: we.CurrentEntityType,
	}
	if d, derr := connectproto.NewErrorDetail(det); derr == nil {
		out = out.WithDetail(d)
	}
	return out
}

type hubLocalCtxKey struct{}

// WithHubLocal marks ctx as originating from the hub host itself (loopback or hub tailnet IP).
func WithHubLocal(ctx context.Context, isHubLocal bool) context.Context {
	return context.WithValue(ctx, hubLocalCtxKey{}, isHubLocal)
}

// IsHubLocalFromContext reports whether ctx was tagged as originating from the hub host itself.
func IsHubLocalFromContext(ctx context.Context) bool {
	v, ok := ctx.Value(hubLocalCtxKey{}).(bool)
	return ok && v
}

// IsHubLocalHTTPRequest reports whether an HTTP request originates from the hub itself:
// loopback (`127.0.0.1`, `::1`), `X-Forwarded-For` / `X-Real-IP` matching loopback or any of
// hubIPs (Master Plan C33: loopback or forwarded source address equal to hub's own tailnet address).
func IsHubLocalHTTPRequest(r *http.Request, hubIPs []netip.Addr) bool {
	if r == nil {
		return false
	}
	if strings.EqualFold(strings.TrimSpace(r.Header.Get("X-Guildhall-Hub-Local")), "true") {
		return true
	}

	candidates := make([]string, 0, 3)
	if xff := strings.TrimSpace(r.Header.Get("X-Forwarded-For")); xff != "" {
		first := strings.TrimSpace(strings.Split(xff, ",")[0])
		if first != "" {
			candidates = append(candidates, first)
		}
	}
	if xri := strings.TrimSpace(r.Header.Get("X-Real-IP")); xri != "" {
		candidates = append(candidates, xri)
	}
	if len(candidates) == 0 && r.RemoteAddr != "" {
		candidates = append(candidates, r.RemoteAddr)
	}

	for _, raw := range candidates {
		addr, ok := parseAddr(raw)
		if !ok {
			continue
		}
		if addr.IsLoopback() {
			return true
		}
		for _, hip := range hubIPs {
			if addr.Unmap() == hip.Unmap() {
				return true
			}
		}
	}
	return false
}

func parseAddr(raw string) (netip.Addr, bool) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return netip.Addr{}, false
	}
	if host, _, err := net.SplitHostPort(s); err == nil {
		s = host
	}
	s = strings.TrimPrefix(s, "[")
	s = strings.TrimSuffix(s, "]")
	addr, err := netip.ParseAddr(s)
	if err != nil {
		return netip.Addr{}, false
	}
	return addr.Unmap(), true
}
