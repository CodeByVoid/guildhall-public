package policy

import (
	"errors"
	"fmt"
	"strings"
)

// ErrorCode is the transport-independent status class matching contracts/errors.md.
type ErrorCode string

const (
	CodePermissionDenied   ErrorCode = "permission_denied"
	CodeInvalidArgument    ErrorCode = "invalid_argument"
	CodeNotFound           ErrorCode = "not_found"
	CodeAborted            ErrorCode = "aborted"
	CodeFailedPrecondition ErrorCode = "failed_precondition"
	CodeResourceExhausted  ErrorCode = "resource_exhausted"
	CodeInternal           ErrorCode = "internal"
)

// Canonical wire error reasons from contracts/errors.md and ADR 0013 (all lower_snake, R1).
// Aliases (two_person_required, self_approval, not_release_manager, setting_version_conflict, etc.)
// are never emitted.
const (
	ReasonRole                     = "role"
	ReasonPrivateThread            = "private_thread"
	ReasonRedLine                  = "red_line"
	ReasonPolicyPrefix             = "policy:"
	ReasonMemberDeactivated        = "member_deactivated"
	ReasonSuperAdminOnly           = "super_admin_only"
	ReasonOwnerOnly                = "owner_only"
	ReasonSelfConfirm              = "self_confirm"
	ReasonSelfGrant                = "self_grant"
	ReasonGrantNotAllowed          = "grant_not_allowed"
	ReasonReleaseManagerRequired   = "release_manager_required"
	ReasonVersionConflict          = "version_conflict"
	ReasonKillSwitch               = "kill_switch"
	ReasonSignoffRequired          = "signoff_required"
	ReasonOwnerProtected           = "owner_protected"
	ReasonOwnerCannotBeDeactivated = "owner_cannot_be_deactivated"
	ReasonLastSuperAdmin           = "last_super_admin"
	ReasonNoReleaseManager         = "no_release_manager"
	ReasonTwoPersonPending         = "two_person_pending"
	ReasonDesktopRequired          = "desktop_required"
	ReasonBudgetCap                = "budget_cap"
	ReasonSettingInvalidPrefix     = "setting_invalid:"
)

// Error is a domain error carrying a canonical wire code and lower_snake reason (contracts/errors.md).
type Error struct {
	Code           ErrorCode
	Reason         string
	Message        string
	Params         map[string]string
	CurrentVersion int64
	Cause          error
}

func (e *Error) Error() string {
	if e.Reason != "" {
		return fmt.Sprintf("policy: %s/%s: %s", e.Code, e.Reason, e.Message)
	}
	return fmt.Sprintf("policy: %s: %s", e.Code, e.Message)
}

func (e *Error) Unwrap() error { return e.Cause }

// Is matches another *Error when Code and Reason agree (or prefix-match for parameterized reasons
// such as policy:<name> and setting_invalid:<key>), enabling errors.Is against sentinel errors.
func (e *Error) Is(target error) bool {
	t, ok := target.(*Error)
	if !ok {
		return false
	}
	if e.Code != t.Code {
		return false
	}
	if t.Reason == "" {
		return true
	}
	if strings.HasSuffix(t.Reason, ":") {
		return strings.HasPrefix(e.Reason, t.Reason)
	}
	return e.Reason == t.Reason
}

// Sentinel errors for callers and tests (match with errors.Is).
var (
	ErrRoleDenied               = &Error{Code: CodePermissionDenied, Reason: ReasonRole, Message: "role does not allow this action"}
	ErrPrivateThread            = &Error{Code: CodePermissionDenied, Reason: ReasonPrivateThread, Message: "private threads are accessible only to their creator"}
	ErrRedLine                  = &Error{Code: CodePermissionDenied, Reason: ReasonRedLine, Message: "action is a red line decided in Feishu"}
	ErrPolicyRule               = &Error{Code: CodePermissionDenied, Reason: ReasonPolicyPrefix, Message: "named policy rule refused the action"}
	ErrMemberDeactivated        = &Error{Code: CodePermissionDenied, Reason: ReasonMemberDeactivated, Message: "member is not active"}
	ErrSuperAdminOnly           = &Error{Code: CodePermissionDenied, Reason: ReasonSuperAdminOnly, Message: "action requires super_admin"}
	ErrOwnerOnly                = &Error{Code: CodePermissionDenied, Reason: ReasonOwnerOnly, Message: "action requires the hub owner"}
	ErrSelfConfirm              = &Error{Code: CodePermissionDenied, Reason: ReasonSelfConfirm, Message: "initiator cannot confirm their own two-person action"}
	ErrSelfGrant                = &Error{Code: CodePermissionDenied, Reason: ReasonSelfGrant, Message: "member cannot grant a role to themselves"}
	ErrGrantNotAllowed          = &Error{Code: CodePermissionDenied, Reason: ReasonGrantNotAllowed, Message: "caller may not grant or revoke that role at this scope"}
	ErrReleaseManagerRequired   = &Error{Code: CodePermissionDenied, Reason: ReasonReleaseManagerRequired, Message: "action requires the release_manager role"}
	ErrVersionConflict          = &Error{Code: CodeAborted, Reason: ReasonVersionConflict, Message: "policy version conflict"}
	ErrKillSwitch               = &Error{Code: CodeFailedPrecondition, Reason: ReasonKillSwitch, Message: "kill switch blocks this action"}
	ErrSignoffRequired          = &Error{Code: CodeFailedPrecondition, Reason: ReasonSignoffRequired, Message: "release sign-off required"}
	ErrOwnerProtected           = &Error{Code: CodeFailedPrecondition, Reason: ReasonOwnerProtected, Message: "owner's super_admin grant cannot be revoked before transferring ownership"}
	ErrOwnerCannotBeDeactivated = &Error{Code: CodeFailedPrecondition, Reason: ReasonOwnerCannotBeDeactivated, Message: "the hub owner cannot be deactivated before transferring ownership"}
	ErrLastSuperAdmin           = &Error{Code: CodeFailedPrecondition, Reason: ReasonLastSuperAdmin, Message: "cannot revoke the last super_admin"}
	ErrNoReleaseManager         = &Error{Code: CodeFailedPrecondition, Reason: ReasonNoReleaseManager, Message: "no active member holds release_manager"}
	ErrTwoPersonPending         = &Error{Code: CodeFailedPrecondition, Reason: ReasonTwoPersonPending, Message: "the same two-person action is already pending confirmation"}
	ErrDesktopRequired          = &Error{Code: CodePermissionDenied, Reason: ReasonDesktopRequired, Message: "this action requires a desktop client"}
	ErrBudgetCap                = &Error{Code: CodeResourceExhausted, Reason: ReasonBudgetCap, Message: "budget cap reached"}
	ErrInvalidPolicy            = &Error{Code: CodeInvalidArgument, Reason: ReasonSettingInvalidPrefix, Message: "invalid policy"}
	ErrInvalidArgument          = &Error{Code: CodeInvalidArgument, Message: "invalid argument"}
	ErrNotFound                 = &Error{Code: CodeNotFound, Message: "not found"}
	ErrHardRuleImmutable        = &Error{Code: CodeInvalidArgument, Reason: "setting_invalid:hard_rule", Message: "compiled hard rules cannot be overridden by policy YAML"}
)

func newError(base *Error, msg string, cause error) *Error {
	return &Error{
		Code:    base.Code,
		Reason:  base.Reason,
		Message: msg,
		Cause:   cause,
	}
}

// PolicyDeniedError creates a permission_denied/policy:<name> error (contracts/errors.md).
func PolicyDeniedError(ruleName, msg string) *Error {
	return &Error{
		Code:    CodePermissionDenied,
		Reason:  ReasonPolicyPrefix + ruleName,
		Message: msg,
	}
}

// SettingInvalidError creates an invalid_argument/setting_invalid:<key> error (contracts/errors.md).
func SettingInvalidError(key, msg string, cause error) *Error {
	return &Error{
		Code:    CodeInvalidArgument,
		Reason:  ReasonSettingInvalidPrefix + key,
		Message: msg,
		Cause:   cause,
	}
}

// ReasonOf returns the canonical wire reason if err wraps a *policy.Error.
func ReasonOf(err error) string {
	var pe *Error
	if errors.As(err, &pe) {
		return pe.Reason
	}
	return ""
}

// CodeOf returns the ErrorCode if err wraps a *policy.Error.
func CodeOf(err error) ErrorCode {
	var pe *Error
	if errors.As(err, &pe) {
		return pe.Code
	}
	return ""
}
