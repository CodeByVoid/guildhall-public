package privacy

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
// Note: `privacy_notice_required` is an alias in contracts/errors.md and is NEVER emitted;
// the canonical wire reason is strictly `privacy_ack_required`.
const (
	ReasonTokenExpired       = "token_expired"
	ReasonRole               = "role"
	ReasonDesktopRequired    = "desktop_required"
	ReasonVersionConflict    = "version_conflict"
	ReasonPrivacyAckRequired = "privacy_ack_required"
)

// FieldError describes one invalid field on an invalid_argument error.
type FieldError struct {
	Field   string
	Reason  string
	Message string
}

// Error is a canonical domain error carrying a Connect code and lower_snake reason
// (contracts/errors.md, ADR 0013). It implements api.WireError structurally.
type Error struct {
	Code              connect.Code
	Reason            string
	Message           string
	FieldErrors       []FieldError
	Params            map[string]string
	CurrentEntity     []byte
	CurrentEntityType string
	Cause             error
}

func (e *Error) Error() string {
	if e.Reason != "" {
		return fmt.Sprintf("privacy: %s/%s: %s", e.Code, e.Reason, e.Message)
	}
	return fmt.Sprintf("privacy: %s: %s", e.Code, e.Message)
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

// Sentinel domain errors for callers and tests (use errors.Is).
var (
	ErrUnauthenticated    = &Error{Code: connect.CodeUnauthenticated, Reason: ReasonTokenExpired, Message: "authentication required"}
	ErrRoleDenied         = &Error{Code: connect.CodePermissionDenied, Reason: ReasonRole, Message: "admin or super_admin role is required"}
	ErrDesktopRequired    = &Error{Code: connect.CodePermissionDenied, Reason: ReasonDesktopRequired, Message: "Continue on desktop"}
	ErrInvalidArgument    = &Error{Code: connect.CodeInvalidArgument, Message: "invalid argument"}
	ErrNotFound           = &Error{Code: connect.CodeNotFound, Message: "privacy notice not found"}
	ErrVersionConflict    = &Error{Code: connect.CodeAborted, Reason: ReasonVersionConflict, Message: "privacy notice version conflict"}
	ErrPrivacyAckRequired = &Error{Code: connect.CodeFailedPrecondition, Reason: ReasonPrivacyAckRequired, Message: "privacy notice acknowledgement required"}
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

func invalidArgError(msg string, fields ...FieldError) *Error {
	return &Error{
		Code:        connect.CodeInvalidArgument,
		Message:     msg,
		FieldErrors: fields,
	}
}

func versionConflictError(current Notice) *Error {
	raw, _ := proto.Marshal(current.ToProto())
	return &Error{
		Code:              connect.CodeAborted,
		Reason:            ReasonVersionConflict,
		Message:           fmt.Sprintf("privacy notice based_on_version mismatch (current version %d)", current.Version),
		CurrentEntity:     raw,
		CurrentEntityType: "guildhall.v1.PrivacyNotice",
	}
}

// ReasonOf returns the canonical wire reason if err wraps a *privacy.Error or *identity.Error.
func ReasonOf(err error) string {
	var pe *Error
	if errors.As(err, &pe) {
		return pe.Reason
	}
	return identity.ReasonOf(err)
}

// ToConnectError converts a domain error (*Error or *identity.Error) into a *connect.Error carrying
// a canonical guildhall.v1.ErrorDetail (contracts/errors.md, R1, ADR 0013).
func ToConnectError(err error) *connect.Error {
	if err == nil {
		return nil
	}
	var ce *connect.Error
	if errors.As(err, &ce) {
		return ce
	}
	var pe *Error
	if errors.As(err, &pe) {
		out := connect.NewError(pe.Code, pe.Message)
		if pe.Cause != nil {
			out = out.WithCause(pe.Cause)
		}
		if pe.Reason != "" || len(pe.FieldErrors) > 0 || len(pe.CurrentEntity) > 0 || len(pe.Params) > 0 {
			det := &v1.ErrorDetail{
				Reason:            pe.Reason,
				Message:           pe.Message,
				Params:            pe.Params,
				CurrentEntity:     pe.CurrentEntity,
				CurrentEntityType: pe.CurrentEntityType,
			}
			for _, fe := range pe.FieldErrors {
				det.FieldErrors = append(det.FieldErrors, &v1.FieldError{
					Field:   fe.Field,
					Reason:  fe.Reason,
					Message: fe.Message,
				})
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
