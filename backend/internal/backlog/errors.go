package backlog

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
	ReasonTokenExpired      = "token_expired"
	ReasonRole              = "role"
	ReasonPrivateThread     = "private_thread"
	ReasonVersionConflict   = "version_conflict"
	ReasonFeishuUnreachable = "feishu_unreachable"
)

// Error is a structured backlog domain error carrying a canonical Connect code, lower_snake
// reason, and optional serialized CurrentEntity for aborted/version_conflict responses.
// It implements internal/api.WireError structurally.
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
		return fmt.Sprintf("backlog: %s/%s: %s", e.Code, e.Reason, e.Message)
	}
	return fmt.Sprintf("backlog: %s: %s", e.Code, e.Message)
}

func (e *Error) Unwrap() error { return e.Cause }

// WireCode satisfies internal/api.WireError.
func (e *Error) WireCode() connect.Code { return e.Code }

// WireReason satisfies internal/api.WireError.
func (e *Error) WireReason() string { return e.Reason }

// WireMessage satisfies internal/api.WireError.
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
	ErrUnauthenticated   = &Error{Code: connect.CodeUnauthenticated, Reason: ReasonTokenExpired, Message: "authentication required"}
	ErrPermissionDenied  = &Error{Code: connect.CodePermissionDenied, Reason: ReasonRole, Message: "permission denied"}
	ErrPrivateThread     = &Error{Code: connect.CodePermissionDenied, Reason: ReasonPrivateThread, Message: "private threads cannot be mirrored to Feishu"}
	ErrInvalidArgument   = &Error{Code: connect.CodeInvalidArgument, Message: "invalid argument"}
	ErrNotFound          = &Error{Code: connect.CodeNotFound, Message: "not found"}
	ErrVersionConflict   = &Error{Code: connect.CodeAborted, Reason: ReasonVersionConflict, Message: "version conflict"}
	ErrFeishuUnreachable = &Error{Code: connect.CodeUnavailable, Reason: ReasonFeishuUnreachable, Message: "Feishu is unreachable"}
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

func itemVersionConflictError(current Item, expected int64) *Error {
	raw, _ := proto.Marshal(current.ToProto())
	return &Error{
		Code:              connect.CodeAborted,
		Reason:            ReasonVersionConflict,
		Message:           fmt.Sprintf("backlog item %s version conflict: expected %d, current is %d", current.ID, expected, current.Version),
		CurrentEntity:     raw,
		CurrentEntityType: "guildhall.v1.BacklogItem",
	}
}

func cardVersionConflictError(current BoardCard, expected int64) *Error {
	raw, _ := proto.Marshal(current.ToProto())
	return &Error{
		Code:              connect.CodeAborted,
		Reason:            ReasonVersionConflict,
		Message:           fmt.Sprintf("board card %s version conflict: expected %d, current is %d", current.BacklogItemID, expected, current.Version),
		CurrentEntity:     raw,
		CurrentEntityType: "guildhall.v1.BoardCard",
	}
}

// ReasonOf returns the canonical wire error reason for err, if any.
func ReasonOf(err error) string {
	var be *Error
	if errors.As(err, &be) {
		return be.Reason
	}
	return identity.ReasonOf(err)
}

// ToConnectError maps a backlog or identity domain error onto a *connect.Error carrying a
// canonical guildhall.v1.ErrorDetail (including CurrentEntity for aborted/version_conflict).
func ToConnectError(err error) *connect.Error {
	if err == nil {
		return nil
	}
	var ce *connect.Error
	if errors.As(err, &ce) {
		return ce
	}
	var be *Error
	if errors.As(err, &be) {
		out := connect.NewError(be.Code, be.Message)
		if be.Cause != nil {
			out = out.WithCause(be.Cause)
		}
		if be.Reason != "" || len(be.CurrentEntity) > 0 || len(be.Params) > 0 {
			det := &v1.ErrorDetail{
				Reason:            be.Reason,
				Message:           be.Message,
				Params:            be.Params,
				CurrentEntity:     be.CurrentEntity,
				CurrentEntityType: be.CurrentEntityType,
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
