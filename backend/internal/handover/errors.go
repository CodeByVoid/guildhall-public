package handover

import (
	"errors"
	"fmt"

	connect "connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connectproto"

	v1 "github.com/CodeByVoid/guildhall/backend/gen/guildhall/v1"
	"github.com/CodeByVoid/guildhall/backend/internal/identity"
)

// Canonical wire error reasons from contracts/errors.md (all lower_snake, R1).
const (
	ReasonTokenExpired           = "token_expired"
	ReasonRole                   = "role"
	ReasonMemberDeactivated      = "member_deactivated"
	ReasonSuperAdminOnly         = "super_admin_only"
	ReasonDesktopRequired        = "desktop_required"
	ReasonReleaseManagerRequired = "release_manager_required"
)

// Error is a domain error carrying a canonical Connect code and lower_snake reason
// (contracts/errors.md). It implements api.WireError structurally.
type Error struct {
	Code    connect.Code
	Reason  string
	Tag     string // internal discriminator when Reason == "" (never sent on wire)
	Message string
	Params  map[string]string
	Cause   error
}

func (e *Error) Error() string {
	if e.Reason != "" {
		return fmt.Sprintf("handover: %s/%s: %s", e.Code, e.Reason, e.Message)
	}
	return fmt.Sprintf("handover: %s: %s", e.Code, e.Message)
}

func (e *Error) Unwrap() error { return e.Cause }

// WireCode implements api.WireError.
func (e *Error) WireCode() connect.Code { return e.Code }

// WireReason implements api.WireError.
func (e *Error) WireReason() string { return e.Reason }

// WireMessage implements api.WireError.
func (e *Error) WireMessage() string { return e.Message }

// Is matches another *Error when Code and Reason agree (plus Tag when target specifies one)
// so callers/tests can use errors.Is cleanly.
func (e *Error) Is(target error) bool {
	t, ok := target.(*Error)
	if !ok {
		return false
	}
	if e.Code != t.Code || e.Reason != t.Reason {
		return false
	}
	if t.Tag != "" {
		return e.Tag == t.Tag
	}
	return true
}

// Sentinel errors for callers and tests (use errors.Is).
// Every (Code, Reason) pair is canonical in contracts/errors.md and accepted by api.Server.
var (
	ErrUnauthenticated        = &Error{Code: connect.CodeUnauthenticated, Reason: ReasonTokenExpired, Message: "authentication required"}
	ErrRoleDenied             = &Error{Code: connect.CodePermissionDenied, Reason: ReasonRole, Message: "role does not allow this action"}
	ErrMemberDeactivated      = &Error{Code: connect.CodePermissionDenied, Reason: ReasonMemberDeactivated, Message: "member is deactivated"}
	ErrSuperAdminOnly         = &Error{Code: connect.CodePermissionDenied, Reason: ReasonSuperAdminOnly, Message: "waiving a handover item requires super_admin"}
	ErrDesktopRequired        = &Error{Code: connect.CodePermissionDenied, Reason: ReasonDesktopRequired, Message: "Continue on desktop"}
	ErrReleaseManagerRequired = &Error{Code: connect.CodePermissionDenied, Reason: ReasonReleaseManagerRequired, Message: "action requires release_manager"}
	ErrInvalidArgument        = &Error{Code: connect.CodeInvalidArgument, Message: "invalid argument"}
	ErrNotFound               = &Error{Code: connect.CodeNotFound, Message: "not found"}
	ErrAlreadyResolved        = &Error{Code: connect.CodeInvalidArgument, Tag: "already_resolved", Message: "handover item is already resolved"}
	ErrChecklistIncomplete    = &Error{Code: connect.CodeInvalidArgument, Tag: "checklist_incomplete", Message: "remove_release_manager checklist is not yet completed"}
)

func newError(base *Error, msg string, cause error) *Error {
	if msg == "" {
		msg = base.Message
	}
	return &Error{
		Code:    base.Code,
		Reason:  base.Reason,
		Tag:     base.Tag,
		Message: msg,
		Cause:   cause,
	}
}

// ReasonOf returns the canonical wire reason if err wraps a *handover.Error or *identity.Error.
func ReasonOf(err error) string {
	var he *Error
	if errors.As(err, &he) {
		return he.Reason
	}
	return identity.ReasonOf(err)
}

// ToConnectError converts a domain error into a *connect.Error carrying a guildhall.v1.ErrorDetail
// with the canonical lower_snake reason (contracts/errors.md, R1).
func ToConnectError(err error) *connect.Error {
	if err == nil {
		return nil
	}
	var ce *connect.Error
	if errors.As(err, &ce) {
		return ce
	}
	var he *Error
	if errors.As(err, &he) {
		out := connect.NewError(he.Code, he.Message)
		if he.Cause != nil {
			out = out.WithCause(he.Cause)
		}
		if he.Reason != "" || len(he.Params) > 0 {
			det := &v1.ErrorDetail{
				Reason:  he.Reason,
				Message: he.Message,
				Params:  he.Params,
			}
			if d, derr := connectproto.NewErrorDetail(det); derr == nil {
				out = out.WithDetail(d)
			}
		}
		return out
	}
	var ie *identity.Error
	if errors.As(err, &ie) {
		return identity.ToConnectError(err)
	}
	return connect.NewError(connect.CodeInternal, "internal error").WithCause(err)
}

func isMobileOrH5Client(kind identity.ClientKind) bool {
	switch kind {
	case identity.ClientKindIOS, identity.ClientKindIPadOS, identity.ClientKindAndroid, identity.ClientKindH5:
		return true
	default:
		return false
	}
}
