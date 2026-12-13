package identity

import (
	"errors"
	"fmt"
)

// ErrorCode is the transport-independent status class mapped to Connect codes by ToConnectError.
type ErrorCode string

const (
	CodeUnauthenticated    ErrorCode = "unauthenticated"
	CodePermissionDenied   ErrorCode = "permission_denied"
	CodeInvalidArgument    ErrorCode = "invalid_argument"
	CodeNotFound           ErrorCode = "not_found"
	CodeAlreadyExists      ErrorCode = "already_exists"
	CodeAborted            ErrorCode = "aborted"
	CodeFailedPrecondition ErrorCode = "failed_precondition"
	CodeUnavailable        ErrorCode = "unavailable"
)

// Canonical wire error reasons from contracts/errors.md and ADR 0013 (all lower_snake, R1).
const (
	ReasonTokenExpired             = "token_expired"
	ReasonDeviceRevoked            = "device_revoked"
	ReasonReauthRequired           = "reauth_required"
	ReasonRole                     = "role"
	ReasonNotProvisioned           = "not_provisioned"
	ReasonMemberDeactivated        = "member_deactivated"
	ReasonSuperAdminOnly           = "super_admin_only"
	ReasonOwnerOnly                = "owner_only"
	ReasonSelfConfirm              = "self_confirm"
	ReasonSelfGrant                = "self_grant"
	ReasonGrantNotAllowed          = "grant_not_allowed"
	ReasonDesktopRequired          = "desktop_required"
	ReasonVersionConflict          = "version_conflict"
	ReasonOwnerProtected           = "owner_protected"
	ReasonOwnerCannotBeDeactivated = "owner_cannot_be_deactivated"
	ReasonLastSuperAdmin           = "last_super_admin"
	ReasonTransferTargetInvalid    = "transfer_target_invalid"
	ReasonTransferExpired          = "transfer_expired"
	ReasonOwnershipTransferPending = "ownership_transfer_pending"
	ReasonTwoPersonPending         = "two_person_pending"
	ReasonFeishuUnreachable        = "feishu_unreachable"
)

// Error is a domain error carrying a canonical wire code and lower_snake reason (contracts/errors.md).
type Error struct {
	Code    ErrorCode
	Reason  string
	Message string
	Params  map[string]string
	Cause   error
}

func (e *Error) Error() string {
	if e.Reason != "" {
		return fmt.Sprintf("identity: %s/%s: %s", e.Code, e.Reason, e.Message)
	}
	return fmt.Sprintf("identity: %s: %s", e.Code, e.Message)
}

func (e *Error) Unwrap() error { return e.Cause }

// Is matches another *Error when Code and Reason agree, enabling errors.Is against the sentinel errors.
func (e *Error) Is(target error) bool {
	t, ok := target.(*Error)
	if !ok {
		return false
	}
	return e.Code == t.Code && e.Reason == t.Reason
}

// Sentinel errors for callers and tests (use errors.Is).
var (
	ErrTokenExpired             = &Error{Code: CodeUnauthenticated, Reason: ReasonTokenExpired, Message: "access token expired or invalid"}
	ErrDeviceRevoked            = &Error{Code: CodeUnauthenticated, Reason: ReasonDeviceRevoked, Message: "device revoked"}
	ErrReauthRequired           = &Error{Code: CodeUnauthenticated, Reason: ReasonReauthRequired, Message: "re-authentication required"}
	ErrRoleDenied               = &Error{Code: CodePermissionDenied, Reason: ReasonRole, Message: "role does not allow this action"}
	ErrNotProvisioned           = &Error{Code: CodePermissionDenied, Reason: ReasonNotProvisioned, Message: "Ask an admin to add you to Guild Hall."}
	ErrMemberDeactivated        = &Error{Code: CodePermissionDenied, Reason: ReasonMemberDeactivated, Message: "member is deactivated"}
	ErrSuperAdminOnly           = &Error{Code: CodePermissionDenied, Reason: ReasonSuperAdminOnly, Message: "action requires super_admin"}
	ErrOwnerOnly                = &Error{Code: CodePermissionDenied, Reason: ReasonOwnerOnly, Message: "action requires the hub owner"}
	ErrSelfConfirm              = &Error{Code: CodePermissionDenied, Reason: ReasonSelfConfirm, Message: "initiator cannot confirm their own action"}
	ErrSelfGrant                = &Error{Code: CodePermissionDenied, Reason: ReasonSelfGrant, Message: "cannot grant or revoke your own role"}
	ErrGrantNotAllowed          = &Error{Code: CodePermissionDenied, Reason: ReasonGrantNotAllowed, Message: "caller may not grant or revoke that role at this scope"}
	ErrDesktopRequired          = &Error{Code: CodePermissionDenied, Reason: ReasonDesktopRequired, Message: "this action requires a desktop client"}
	ErrVersionConflict          = &Error{Code: CodeAborted, Reason: ReasonVersionConflict, Message: "expected_version does not match current entity version"}
	ErrOwnerProtected           = &Error{Code: CodeFailedPrecondition, Reason: ReasonOwnerProtected, Message: "cannot revoke super_admin from the hub owner before transferring ownership"}
	ErrOwnerCannotBeDeactivated = &Error{Code: CodeFailedPrecondition, Reason: ReasonOwnerCannotBeDeactivated, Message: "nobody can deactivate the hub owner"}
	ErrLastSuperAdmin           = &Error{Code: CodeFailedPrecondition, Reason: ReasonLastSuperAdmin, Message: "cannot revoke the last super_admin"}
	ErrTransferTargetInvalid    = &Error{Code: CodeFailedPrecondition, Reason: ReasonTransferTargetInvalid, Message: "ownership transfer target must be an active super_admin"}
	ErrTransferExpired          = &Error{Code: CodeFailedPrecondition, Reason: ReasonTransferExpired, Message: "ownership transfer has expired"}
	ErrOwnershipTransferPending = &Error{Code: CodeFailedPrecondition, Reason: ReasonOwnershipTransferPending, Message: "another ownership transfer is already pending"}
	ErrTwoPersonPending         = &Error{Code: CodeFailedPrecondition, Reason: ReasonTwoPersonPending, Message: "the same two-person action already waits for confirmation"}
	ErrFeishuUnreachable        = &Error{Code: CodeUnavailable, Reason: ReasonFeishuUnreachable, Message: "Feishu is unreachable"}
	ErrInvalidArgument          = &Error{Code: CodeInvalidArgument, Message: "invalid argument"}
	ErrNotFound                 = &Error{Code: CodeNotFound, Message: "not found"}
	ErrAlreadyInitialized       = &Error{Code: CodeAlreadyExists, Message: "hub owner already initialized"}
	ErrAlreadyExists            = &Error{Code: CodeAlreadyExists, Message: "already exists"}
)

func newError(base *Error, msg string, cause error) *Error {
	return &Error{
		Code:    base.Code,
		Reason:  base.Reason,
		Message: msg,
		Cause:   cause,
	}
}

// ReasonOf returns the canonical wire reason if err wraps an *Error.
func ReasonOf(err error) string {
	var ie *Error
	if errors.As(err, &ie) {
		return ie.Reason
	}
	return ""
}
