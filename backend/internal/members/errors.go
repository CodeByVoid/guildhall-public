package members

import (
	"errors"
	"fmt"

	connect "connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connectproto"
	"google.golang.org/protobuf/proto"

	v1 "github.com/CodeByVoid/guildhall/backend/gen/guildhall/v1"
	"github.com/CodeByVoid/guildhall/backend/internal/identity"
)

// Canonical wire error reasons from contracts/errors.md and ADR 0013 (all lower_snake, R1).
const (
	ReasonTokenExpired             = "token_expired"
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
	ReasonOwnerCannotBeDeactivated = "owner_cannot_be_deactivated"
	ReasonTransferTargetInvalid    = "transfer_target_invalid"
	ReasonTransferExpired          = "transfer_expired"
	ReasonOwnershipTransferPending = "ownership_transfer_pending"
	ReasonFeishuUnreachable        = "feishu_unreachable"
)

// Error is a domain error carrying a canonical Connect code and lower_snake reason
// (contracts/errors.md). It implements api.WireError structurally.
type Error struct {
	Code              connect.Code
	Reason            string
	Message           string
	Params            map[string]string
	CurrentEntity     []byte
	CurrentEntityType string
	Cause             error
}

func (e *Error) Error() string {
	if e.Reason != "" {
		return fmt.Sprintf("members: %s/%s: %s", e.Code, e.Reason, e.Message)
	}
	return fmt.Sprintf("members: %s: %s", e.Code, e.Message)
}

func (e *Error) Unwrap() error { return e.Cause }

// WireCode implements api.WireError.
func (e *Error) WireCode() connect.Code { return e.Code }

// WireReason implements api.WireError.
func (e *Error) WireReason() string { return e.Reason }

// WireMessage implements api.WireError.
func (e *Error) WireMessage() string { return e.Message }

// Is matches another *Error when Code and Reason agree so callers/tests can use errors.Is.
func (e *Error) Is(target error) bool {
	t, ok := target.(*Error)
	if !ok {
		return false
	}
	return e.Code == t.Code && e.Reason == t.Reason
}

// Sentinel errors for callers and tests (use errors.Is).
var (
	ErrUnauthenticated          = &Error{Code: connect.CodeUnauthenticated, Reason: ReasonTokenExpired, Message: "authentication required"}
	ErrReauthRequired           = &Error{Code: connect.CodeUnauthenticated, Reason: ReasonReauthRequired, Message: "re-authentication required"}
	ErrRoleDenied               = &Error{Code: connect.CodePermissionDenied, Reason: ReasonRole, Message: "role does not allow this action"}
	ErrMemberDeactivated        = &Error{Code: connect.CodePermissionDenied, Reason: ReasonMemberDeactivated, Message: "member is deactivated"}
	ErrSuperAdminOnly           = &Error{Code: connect.CodePermissionDenied, Reason: ReasonSuperAdminOnly, Message: "action requires super_admin"}
	ErrOwnerOnly                = &Error{Code: connect.CodePermissionDenied, Reason: ReasonOwnerOnly, Message: "action requires the hub owner"}
	ErrSelfConfirm              = &Error{Code: connect.CodePermissionDenied, Reason: ReasonSelfConfirm, Message: "initiator cannot confirm their own action"}
	ErrSelfGrant                = &Error{Code: connect.CodePermissionDenied, Reason: ReasonSelfGrant, Message: "a member cannot deactivate themselves"}
	ErrGrantNotAllowed          = &Error{Code: connect.CodePermissionDenied, Reason: ReasonGrantNotAllowed, Message: "caller may not grant that role at this scope"}
	ErrDesktopRequired          = &Error{Code: connect.CodePermissionDenied, Reason: ReasonDesktopRequired, Message: "Continue on desktop"}
	ErrInvalidArgument          = &Error{Code: connect.CodeInvalidArgument, Message: "invalid argument"}
	ErrNotFound                 = &Error{Code: connect.CodeNotFound, Message: "not found"}
	ErrVersionConflict          = &Error{Code: connect.CodeAborted, Reason: ReasonVersionConflict, Message: "version conflict"}
	ErrOwnerCannotBeDeactivated = &Error{Code: connect.CodeFailedPrecondition, Reason: ReasonOwnerCannotBeDeactivated, Message: "nobody can deactivate the hub owner"}
	ErrTransferTargetInvalid    = &Error{Code: connect.CodeFailedPrecondition, Reason: ReasonTransferTargetInvalid, Message: "ownership transfer target must be an active super_admin"}
	ErrTransferExpired          = &Error{Code: connect.CodeFailedPrecondition, Reason: ReasonTransferExpired, Message: "ownership transfer passed its 24 h expiry"}
	ErrOwnershipTransferPending = &Error{Code: connect.CodeFailedPrecondition, Reason: ReasonOwnershipTransferPending, Message: "another ownership transfer is already pending"}
	ErrFeishuUnreachable        = &Error{Code: connect.CodeUnavailable, Reason: ReasonFeishuUnreachable, Message: "Feishu is unreachable"}
)

func newError(base *Error, msg string, cause error) *Error {
	if msg == "" {
		msg = base.Message
	}
	return &Error{
		Code:    base.Code,
		Reason:  base.Reason,
		Message: msg,
		Cause:   cause,
	}
}

func versionConflictError(current identity.Member) *Error {
	raw, _ := proto.Marshal(identity.MemberToProto(current))
	return &Error{
		Code:              connect.CodeAborted,
		Reason:            ReasonVersionConflict,
		Message:           fmt.Sprintf("member %s expected_version mismatch (current version %d)", current.ID, current.Version),
		CurrentEntity:     raw,
		CurrentEntityType: "guildhall.v1.Member",
	}
}

// ReasonOf returns the canonical wire reason if err wraps a *members.Error or *identity.Error.
func ReasonOf(err error) string {
	var me *Error
	if errors.As(err, &me) {
		return me.Reason
	}
	return identity.ReasonOf(err)
}

// ToConnectError converts a domain error (*Error or *identity.Error) into a *connect.Error carrying
// a guildhall.v1.ErrorDetail with the canonical lower_snake reason (contracts/errors.md, R1).
func ToConnectError(err error) *connect.Error {
	if err == nil {
		return nil
	}
	var ce *connect.Error
	if errors.As(err, &ce) {
		return ce
	}
	var me *Error
	if errors.As(err, &me) {
		out := connect.NewError(me.Code, me.Message)
		if me.Cause != nil {
			out = out.WithCause(me.Cause)
		}
		if me.Reason != "" || len(me.CurrentEntity) > 0 || len(me.Params) > 0 {
			det := &v1.ErrorDetail{
				Reason:            me.Reason,
				Message:           me.Message,
				Params:            me.Params,
				CurrentEntity:     me.CurrentEntity,
				CurrentEntityType: me.CurrentEntityType,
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
