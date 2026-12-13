package checklist

import (
	"errors"

	connect "connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connectproto"

	v1 "github.com/CodeByVoid/guildhall/backend/gen/guildhall/v1"
	"github.com/CodeByVoid/guildhall/backend/internal/api"
)

// Canonical wire error reasons emitted by internal/checklist (contracts/errors.md, R1).
const (
	ReasonRole             = api.ReasonRole
	ReasonSuperAdminOnly   = api.ReasonSuperAdminOnly
	ReasonDesktopRequired  = api.ReasonDesktopRequired
	ReasonTwoPersonPending = api.ReasonTwoPersonPending
)

// FieldError describes one field-level validation error.
type FieldError struct {
	Field   string
	Reason  string
	Message string
}

// Sentinel domain errors for errors.Is checks.
var (
	ErrUnauthenticated  = errors.New("checklist: unauthenticated")
	ErrPermissionDenied = errors.New("checklist: permission denied")
	ErrSuperAdminOnly   = errors.New("checklist: super_admin required")
	ErrDesktopRequired  = errors.New("checklist: desktop client required")
	ErrInvalidArgument  = errors.New("checklist: invalid argument")
	ErrNotFound         = errors.New("checklist: not found")
	ErrAlreadyCompleted = errors.New("checklist: run already completed or cancelled")
	ErrTwoPersonPending = errors.New("checklist: two-person confirmation pending")
)

// Error is a structured domain error convertible to a canonical Connect error with ErrorDetail.
type Error struct {
	Sentinel    error
	Code        connect.Code
	Reason      string
	Message     string
	FieldErrors []FieldError
	Cause       error
}

func (e *Error) Error() string {
	if e == nil {
		return ""
	}
	if e.Message != "" {
		return e.Message
	}
	if e.Sentinel != nil {
		return e.Sentinel.Error()
	}
	if e.Cause != nil {
		return e.Cause.Error()
	}
	return "checklist error"
}

func (e *Error) Unwrap() error {
	if e == nil {
		return nil
	}
	if e.Sentinel != nil {
		return e.Sentinel
	}
	return e.Cause
}

func (e *Error) Is(target error) bool {
	if e == nil || target == nil {
		return false
	}
	return errors.Is(e.Sentinel, target) || (e.Cause != nil && errors.Is(e.Cause, target))
}

// WireCode implements api.WireError.
func (e *Error) WireCode() connect.Code { return e.Code }

// WireReason implements api.WireError.
func (e *Error) WireReason() string { return e.Reason }

// WireMessage implements api.WireError.
func (e *Error) WireMessage() string { return e.Message }

// ReasonOf returns the canonical wire error reason for err when present.
func ReasonOf(err error) string {
	var ce *Error
	if errors.As(err, &ce) {
		return ce.Reason
	}
	return ""
}

func newError(sentinel error, msg string, cause error) *Error {
	code, reason := classifySentinel(sentinel)
	if msg == "" && sentinel != nil {
		msg = sentinel.Error()
	}
	return &Error{
		Sentinel: sentinel,
		Code:     code,
		Reason:   reason,
		Message:  msg,
		Cause:    cause,
	}
}

func newFieldError(sentinel error, msg string, fields ...FieldError) *Error {
	e := newError(sentinel, msg, nil)
	e.FieldErrors = append([]FieldError(nil), fields...)
	return e
}

func classifySentinel(sentinel error) (connect.Code, string) {
	switch sentinel {
	case ErrUnauthenticated:
		return connect.CodeUnauthenticated, api.ReasonTokenExpired
	case ErrPermissionDenied:
		return connect.CodePermissionDenied, ReasonRole
	case ErrSuperAdminOnly:
		return connect.CodePermissionDenied, ReasonSuperAdminOnly
	case ErrDesktopRequired:
		return connect.CodePermissionDenied, ReasonDesktopRequired
	case ErrInvalidArgument:
		return connect.CodeInvalidArgument, ""
	case ErrNotFound:
		return connect.CodeNotFound, ""
	case ErrAlreadyCompleted:
		return connect.CodeFailedPrecondition, ""
	case ErrTwoPersonPending:
		return connect.CodeFailedPrecondition, ReasonTwoPersonPending
	default:
		return connect.CodeInternal, api.ReasonInternal
	}
}

// ToConnectError converts err into a canonical Connect error carrying guildhall.v1.ErrorDetail.
func ToConnectError(err error) *connect.Error {
	if err == nil {
		return nil
	}
	var ce *connect.Error
	if errors.As(err, &ce) {
		return ce
	}
	var e *Error
	if !errors.As(err, &e) {
		out := connect.NewError(connect.CodeInternal, err.Error()).WithCause(err)
		if d, derr := connectproto.NewErrorDetail(&v1.ErrorDetail{
			Reason:  api.ReasonInternal,
			Message: err.Error(),
		}); derr == nil {
			out = out.WithDetail(d)
		}
		return out
	}

	det := &v1.ErrorDetail{
		Reason:  e.Reason,
		Message: e.Message,
	}
	for _, fe := range e.FieldErrors {
		det.FieldErrors = append(det.FieldErrors, &v1.FieldError{
			Field:   fe.Field,
			Reason:  fe.Reason,
			Message: fe.Message,
		})
	}
	out := connect.NewError(e.Code, e.Message)
	if e.Cause != nil {
		out = out.WithCause(e.Cause)
	}
	if d, derr := connectproto.NewErrorDetail(det); derr == nil {
		out = out.WithDetail(d)
	}
	return out
}
