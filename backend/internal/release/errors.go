package release

import (
	"context"
	"errors"
	"fmt"

	connect "connectrpc.com/connect/v2"

	"github.com/CodeByVoid/guildhall/backend/internal/api"
)

// WireError carries a canonical Connect error code and lower_snake reason (contracts/errors.md, R1).
type WireError struct {
	Code    connect.Code
	Reason  string
	Message string
	Cause   error
}

func (e *WireError) Error() string {
	if e.Reason != "" {
		return fmt.Sprintf("release: %s/%s: %s", e.Code, e.Reason, e.Message)
	}
	return fmt.Sprintf("release: %s: %s", e.Code, e.Message)
}

func (e *WireError) Unwrap() error          { return e.Cause }
func (e *WireError) WireCode() connect.Code { return e.Code }
func (e *WireError) WireReason() string     { return e.Reason }
func (e *WireError) WireMessage() string    { return e.Message }

// Canonical sentinel errors aligned with contracts/errors.md (R1, ADR 0013).
var (
	ErrUnauthenticated = &WireError{
		Code:    connect.CodeUnauthenticated,
		Reason:  api.ReasonTokenExpired,
		Message: "authentication required",
	}
	ErrPermissionDenied = &WireError{
		Code:    connect.CodePermissionDenied,
		Reason:  api.ReasonRole,
		Message: "permission denied",
	}
	ErrReleaseManagerRequired = &WireError{
		Code:    connect.CodePermissionDenied,
		Reason:  api.ReasonReleaseManagerRequired,
		Message: "the release_manager role is required",
	}
	ErrSelfConfirm = &WireError{
		Code:    connect.CodePermissionDenied,
		Reason:  api.ReasonSelfConfirm,
		Message: "initiator cannot confirm their own two-person action",
	}
	ErrDesktopRequired = &WireError{
		Code:    connect.CodePermissionDenied,
		Reason:  api.ReasonDesktopRequired,
		Message: "action requires a desktop client",
	}
	ErrRedLine = &WireError{
		Code:    connect.CodePermissionDenied,
		Reason:  api.ReasonRedLine,
		Message: "red-line store publish requires Chairman Feishu approval",
	}
	ErrInvalidArgument = &WireError{
		Code:    connect.CodeInvalidArgument,
		Message: "invalid release request",
	}
	ErrNotFound = &WireError{
		Code:    connect.CodeNotFound,
		Message: "resource not found",
	}
	ErrSigningNotAllowed = &WireError{
		Code:    connect.CodeFailedPrecondition,
		Reason:  api.ReasonSigningNotAllowed,
		Message: "release and signing jobs are only allowed on protected branches or release tags",
	}
	ErrDevinfoPinUnverified = &WireError{
		Code:    connect.CodeFailedPrecondition,
		Reason:  api.ReasonDevinfoPinUnverified,
		Message: "devinfo pin is missing or unverified",
	}
	ErrDevinfoVerifyFailed = &WireError{
		Code:    connect.CodeFailedPrecondition,
		Reason:  api.ReasonDevinfoPinUnverified,
		Message: "pre-release devinfo verify --app-repo check failed",
	}
	ErrDeveloperAccountUnconfirmed = &WireError{
		Code:    connect.CodeFailedPrecondition,
		Reason:  api.ReasonDeveloperAccountUnconfirmed,
		Message: "developer account must be confirmed before running release or upload jobs",
	}
	ErrChannelDisabled = &WireError{
		Code:    connect.CodeFailedPrecondition,
		Reason:  api.ReasonChannelDisabled,
		Message: "Google Play internal testing channel is disabled (distribution.android.play_internal=false)",
	}
	ErrNoReleaseManager = &WireError{
		Code:    connect.CodeFailedPrecondition,
		Reason:  api.ReasonNoReleaseManager,
		Message: "no active release_manager grant exists on this hub",
	}
	ErrSignOffRequired = &WireError{
		Code:    connect.CodeFailedPrecondition,
		Reason:  api.ReasonSignoffRequired,
		Message: "release or upload job is Held awaiting release_manager sign-off",
	}
	ErrProviderNotImplemented = &WireError{
		Code:    connect.CodeFailedPrecondition,
		Reason:  api.ReasonProviderNotImplemented,
		Message: "Windows signing provider 'external' is not implemented in v6",
	}
	ErrTwoPersonPending = &WireError{
		Code:    connect.CodeFailedPrecondition,
		Reason:  api.ReasonTwoPersonPending,
		Message: "a signing maintenance two-person request is already open",
	}
	ErrCredentialExpired = &WireError{
		Code:    connect.CodeFailedPrecondition,
		Reason:  api.ReasonDevinfoPinUnverified,
		Message: "a required signing credential has expired",
	}
)

func wrapWireError(sentinel *WireError, msg string, cause error) error {
	if msg == "" {
		msg = sentinel.Message
	}
	return &WireError{
		Code:    sentinel.Code,
		Reason:  sentinel.Reason,
		Message: msg,
		Cause:   errors.Join(sentinel, cause),
	}
}

// ReasonOf extracts the canonical lower_snake wire reason from err if available.
func ReasonOf(err error) string {
	if err == nil {
		return ""
	}
	var we *WireError
	if errors.As(err, &we) {
		return we.Reason
	}
	type reasoner interface {
		WireReason() string
	}
	var r reasoner
	if errors.As(err, &r) {
		return r.WireReason()
	}
	return ""
}

// ToConnectError converts any release error into a normalized Connect error carrying ErrorDetail.
func ToConnectError(ctx context.Context, err error) *connect.Error {
	if err == nil {
		return nil
	}
	var ce *connect.Error
	if errors.As(err, &ce) {
		return ce
	}
	corrID := api.CorrelationIDFromContext(ctx)
	var we *WireError
	if errors.As(err, &we) {
		ae := api.NewError(we.Code, we.Reason, we.Message).WithCause(err)
		out, _ := api.NormalizeError(ae, corrID)
		return out
	}
	type wireErr interface {
		WireCode() connect.Code
		WireReason() string
		WireMessage() string
	}
	var ext wireErr
	if errors.As(err, &ext) {
		ae := api.NewError(ext.WireCode(), ext.WireReason(), ext.WireMessage()).WithCause(err)
		out, _ := api.NormalizeError(ae, corrID)
		return out
	}
	ae := api.NewError(connect.CodeInternal, api.ReasonInternal, "release operation failed").WithCause(err)
	out, _ := api.NormalizeError(ae, corrID)
	return out
}
