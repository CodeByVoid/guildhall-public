package devaccounts

import (
	"errors"

	connect "connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connectproto"
	"google.golang.org/protobuf/proto"

	v1 "github.com/CodeByVoid/guildhall/backend/gen/guildhall/v1"
	"github.com/CodeByVoid/guildhall/backend/internal/api"
)

// Canonical wire error reasons emitted by devaccounts (contracts/errors.md, R1).
const (
	ReasonRole                        = api.ReasonRole
	ReasonSuperAdminOnly              = api.ReasonSuperAdminOnly
	ReasonReleaseManagerRequired      = api.ReasonReleaseManagerRequired
	ReasonDesktopRequired             = api.ReasonDesktopRequired
	ReasonURLInvalid                  = api.ReasonURLInvalid
	ReasonSecretRequired              = api.ReasonSecretRequired
	ReasonVersionConflict             = api.ReasonVersionConflict
	ReasonDeveloperAccountUnconfirmed = api.ReasonDeveloperAccountUnconfirmed
	ReasonCheckRequired               = api.ReasonCheckRequired
	ReasonCheckStale                  = api.ReasonCheckStale
	ReasonTestRunning                 = api.ReasonTestRunning
	ReasonChannelDisabled             = api.ReasonChannelDisabled
)

// FieldError describes one field-level validation failure carried in ErrorDetail.field_errors.
type FieldError struct {
	Field   string
	Reason  string
	Message string
}

// Sentinel domain errors for errors.Is checks.
var (
	ErrUnauthenticated             = errors.New("devaccounts: unauthenticated")
	ErrPermissionDenied            = errors.New("devaccounts: permission denied")
	ErrSuperAdminOnly              = errors.New("devaccounts: super_admin required")
	ErrDesktopRequired             = errors.New("devaccounts: desktop client required")
	ErrInvalidArgument             = errors.New("devaccounts: invalid argument")
	ErrURLInvalid                  = errors.New("devaccounts: invalid remote URL")
	ErrSecretRequired              = errors.New("devaccounts: secret required")
	ErrNotFound                    = errors.New("devaccounts: not found")
	ErrAlreadyExists               = errors.New("devaccounts: already exists")
	ErrVersionConflict             = errors.New("devaccounts: version conflict")
	ErrCheckRequired               = errors.New("devaccounts: passing check required before confirm")
	ErrCheckStale                  = errors.New("devaccounts: last passed check is older than 24h")
	ErrTestRunning                 = errors.New("devaccounts: check or test already running")
	ErrDeveloperAccountUnconfirmed = errors.New("devaccounts: developer account not confirmed")
)

// Error is a structured domain error convertible to a canonical Connect error with ErrorDetail.
type Error struct {
	Sentinel      error
	Code          connect.Code
	Reason        string
	Message       string
	FieldErrors   []FieldError
	Params        map[string]string
	Link          string
	CurrentEntity proto.Message
	Cause         error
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
	return "devaccounts error"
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
	err := newError(sentinel, msg, nil)
	err.FieldErrors = append([]FieldError(nil), fields...)
	return err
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
	case ErrURLInvalid:
		return connect.CodeInvalidArgument, ReasonURLInvalid
	case ErrSecretRequired:
		return connect.CodeInvalidArgument, ReasonSecretRequired
	case ErrInvalidArgument:
		return connect.CodeInvalidArgument, ""
	case ErrNotFound:
		return connect.CodeNotFound, ""
	case ErrAlreadyExists:
		return connect.CodeAlreadyExists, ""
	case ErrVersionConflict:
		return connect.CodeAborted, ReasonVersionConflict
	case ErrCheckRequired:
		return connect.CodeFailedPrecondition, ReasonCheckRequired
	case ErrCheckStale:
		return connect.CodeFailedPrecondition, ReasonCheckStale
	case ErrTestRunning:
		return connect.CodeFailedPrecondition, ReasonTestRunning
	case ErrDeveloperAccountUnconfirmed:
		return connect.CodeFailedPrecondition, ReasonDeveloperAccountUnconfirmed
	default:
		return connect.CodeInternal, api.ReasonInternal
	}
}

// WireCode implements api.WireError.
func (e *Error) WireCode() connect.Code { return e.Code }

// WireReason implements api.WireError.
func (e *Error) WireReason() string { return e.Reason }

// WireMessage implements api.WireError.
func (e *Error) WireMessage() string { return e.Message }

// ReasonOf extracts the canonical wire error reason from err when present.
func ReasonOf(err error) string {
	var de *Error
	if errors.As(err, &de) {
		return de.Reason
	}
	return ""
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

	var de *Error
	if !errors.As(err, &de) {
		ce = connect.NewError(connect.CodeInternal, err.Error()).WithCause(err)
		if d, derr := connectproto.NewErrorDetail(&v1.ErrorDetail{
			Reason:  api.ReasonInternal,
			Message: err.Error(),
		}); derr == nil {
			ce = ce.WithDetail(d)
		}
		return ce
	}

	detail := &v1.ErrorDetail{
		Reason:  de.Reason,
		Message: de.Message,
		Params:  de.Params,
		Link:    de.Link,
	}
	for _, fe := range de.FieldErrors {
		detail.FieldErrors = append(detail.FieldErrors, &v1.FieldError{
			Field:   fe.Field,
			Reason:  fe.Reason,
			Message: fe.Message,
		})
	}
	if de.CurrentEntity != nil {
		if raw, merr := proto.Marshal(de.CurrentEntity); merr == nil {
			detail.CurrentEntity = raw
			detail.CurrentEntityType = string(de.CurrentEntity.ProtoReflect().Descriptor().FullName())
		}
	}

	ce = connect.NewError(de.Code, de.Message)
	if de.Cause != nil {
		ce = ce.WithCause(de.Cause)
	}
	if d, derr := connectproto.NewErrorDetail(detail); derr == nil {
		ce = ce.WithDetail(d)
	}
	return ce
}
