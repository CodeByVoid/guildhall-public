package signer

import (
	"errors"
	"fmt"

	connect "connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connectproto"

	v1 "github.com/CodeByVoid/guildhall/backend/gen/guildhall/v1"
)

// Canonical lower_snake wire error reasons (R1, contracts/errors.md).
const (
	ReasonSigningTicketInvalid        = "signing_ticket_invalid"
	ReasonDevinfoPinMissing           = "devinfo_pin_missing"
	ReasonDevinfoPinUnverified        = "devinfo_pin_unverified"
	ReasonDevinfoFetchFailed          = "devinfo_fetch_failed"
	ReasonDevinfoAppUnknown           = "devinfo_app_unknown"
	ReasonDevinfoPathNotAllowed       = "devinfo_path_not_allowed"
	ReasonSigningNotAllowed           = "signing_not_allowed"
	ReasonSigningNotAllowedHere       = "signing_not_allowed_here"
	ReasonSigningNodeNotTrusted       = "signing_node_not_trusted"
	ReasonSigningRefNotAllowed        = "signing_ref_not_allowed"
	ReasonSigningApprovalRequired     = "signing_approval_required"
	ReasonDeveloperAccountUnconfirmed = "developer_account_unconfirmed"
	ReasonSignerKeyUnavailable        = "signer_key_unavailable"
	ReasonSignerCleanupFailed         = "signer_cleanup_failed"
	ReasonCredentialExpired           = "credential_expired"
	ReasonProviderNotImplemented      = "provider_not_implemented"
	ReasonWindowsSigningTestFailed    = "windows_signing_test_failed"
	ReasonNoWindowsSigningRoute       = "no_windows_signing_route"
	ReasonMatchReadonlyFailed         = "match_readonly_failed"
	ReasonExternalSigningRefused      = "external_signing_refused"
	ReasonExternalSigningTimeout      = "external_signing_timeout"
	ReasonRole                        = "role"
	ReasonTokenExpired                = "token_expired"
)

// WireError carries a Connect code and canonical lower_snake reason (R1).
// It never holds secret material in Message or Cause.
type WireError struct {
	Code    connect.Code
	Reason  string
	Message string
	Cause   error
}

// Error implements error without exposing sensitive payloads.
func (e *WireError) Error() string {
	if e.Reason != "" {
		return fmt.Sprintf("signer: %s/%s: %s", e.Code, e.Reason, e.Message)
	}
	return fmt.Sprintf("signer: %s: %s", e.Code, e.Message)
}

// Unwrap returns the underlying cause for errors.Is / errors.As.
func (e *WireError) Unwrap() error { return e.Cause }

// WireCode returns the Connect RPC status code.
func (e *WireError) WireCode() connect.Code { return e.Code }

// WireReason returns the canonical lower_snake reason from contracts/errors.md.
func (e *WireError) WireReason() string { return e.Reason }

// WireMessage returns the safe human-readable error message.
func (e *WireError) WireMessage() string { return e.Message }

// Sentinel errors for callers using errors.Is.
var (
	ErrUnauthenticated             = &WireError{Code: connect.CodeUnauthenticated, Reason: ReasonTokenExpired, Message: "missing or invalid signer bearer token"}
	ErrSigningTicketInvalid        = &WireError{Code: connect.CodeFailedPrecondition, Reason: ReasonSigningTicketInvalid, Message: "signing ticket is missing, invalid, expired, or already redeemed"}
	ErrDevinfoPinMissing           = &WireError{Code: connect.CodeFailedPrecondition, Reason: ReasonDevinfoPinMissing, Message: "no devinfo pin is configured"}
	ErrDevinfoPinUnverified        = &WireError{Code: connect.CodeFailedPrecondition, Reason: ReasonDevinfoPinUnverified, Message: "devinfo pin has not passed verification"}
	ErrDevinfoFetchFailed          = &WireError{Code: connect.CodeUnavailable, Reason: ReasonDevinfoFetchFailed, Message: "failed to fetch pinned devinfo commit"}
	ErrDevinfoAppUnknown           = &WireError{Code: connect.CodeFailedPrecondition, Reason: ReasonDevinfoAppUnknown, Message: "app key not found in pinned devinfo registry"}
	ErrDevinfoPathNotAllowed       = &WireError{Code: connect.CodePermissionDenied, Reason: ReasonDevinfoPathNotAllowed, Message: "requested devinfo file path is not in the job allowlist"}
	ErrSigningNotAllowed           = &WireError{Code: connect.CodeFailedPrecondition, Reason: ReasonSigningNotAllowed, Message: "job is not eligible for signing"}
	ErrSigningNotAllowedHere       = &WireError{Code: connect.CodeFailedPrecondition, Reason: ReasonSigningNotAllowedHere, Message: "signing is not permitted on this execution target"}
	ErrSigningNodeNotTrusted       = &WireError{Code: connect.CodeFailedPrecondition, Reason: ReasonSigningNodeNotTrusted, Message: "build node does not have trusted_signing enabled"}
	ErrSignerKeyUnavailable        = &WireError{Code: connect.CodeFailedPrecondition, Reason: ReasonSignerKeyUnavailable, Message: "hub age identity is unavailable or keychain is locked"}
	ErrSignerCleanupFailed         = &WireError{Code: connect.CodeInternal, Reason: ReasonSignerCleanupFailed, Message: "signing session cleanup did not complete"}
	ErrProviderNotImpl             = &WireError{Code: connect.CodeFailedPrecondition, Reason: ReasonProviderNotImplemented, Message: "Windows signing provider external is not implemented in v6"}
	ErrWindowsSigningTestFailed    = &WireError{Code: connect.CodeFailedPrecondition, Reason: ReasonWindowsSigningTestFailed, Message: "Windows signing test failed or has not passed for the active provider"}
	ErrDeveloperAccountUnconfirmed = &WireError{Code: connect.CodeFailedPrecondition, Reason: ReasonDeveloperAccountUnconfirmed, Message: "developer account must be confirmed before running signing jobs"}
	ErrPermissionDenied            = &WireError{Code: connect.CodePermissionDenied, Reason: ReasonRole, Message: "caller lacks required role for this signing action"}
	ErrNotFound                    = &WireError{Code: connect.CodeNotFound, Message: "signing resource not found"}
	ErrInvalidArgument             = &WireError{Code: connect.CodeInvalidArgument, Message: "invalid signer request"}
)

func wrapWireError(base *WireError, msg string, cause error) *WireError {
	if msg == "" {
		msg = base.Message
	}
	return &WireError{
		Code:    base.Code,
		Reason:  base.Reason,
		Message: msg,
		Cause:   cause,
	}
}

// Is implements errors.Is matching on Code + Reason for WireError sentinels.
func (e *WireError) Is(target error) bool {
	t, ok := target.(*WireError)
	if !ok {
		return false
	}
	return e.Code == t.Code && e.Reason == t.Reason
}

// ReasonOf returns the canonical lower_snake reason of err, if any.
func ReasonOf(err error) string {
	var we *WireError
	if errors.As(err, &we) {
		return we.Reason
	}
	return ""
}

// ToConnectError converts err into a Connect v2 *connect.Error carrying ErrorDetail{Reason}.
func ToConnectError(err error) error {
	if err == nil {
		return nil
	}
	var ce *connect.Error
	if errors.As(err, &ce) {
		return ce
	}
	var we *WireError
	if errors.As(err, &we) {
		ce = connect.NewError(we.Code, we.Message)
		if we.Reason != "" {
			if det, derr := connectproto.NewErrorDetail(&v1.ErrorDetail{Reason: we.Reason, Message: we.Message}); derr == nil {
				ce = ce.WithDetail(det)
			}
		}
		return ce
	}
	ce = connect.NewError(connect.CodeInternal, "internal signer error")
	if det, derr := connectproto.NewErrorDetail(&v1.ErrorDetail{Reason: "internal", Message: "internal signer error"}); derr == nil {
		ce = ce.WithDetail(det)
	}
	return ce
}

// ReasonFromConnectError extracts the lower_snake ErrorDetail.Reason from a Connect error.
func ReasonFromConnectError(err error) string {
	var ce *connect.Error
	if !errors.As(err, &ce) {
		return ReasonOf(err)
	}
	for _, det := range ce.Details() {
		if msg, uerr := connectproto.UnmarshalErrorDetail(det); uerr == nil {
			if ed, ok := msg.(*v1.ErrorDetail); ok && ed.GetReason() != "" {
				return ed.GetReason()
			}
		}
	}
	return ""
}
