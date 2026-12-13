package cloudrunner

import (
	"errors"
	"fmt"

	connect "connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connectproto"
	"google.golang.org/protobuf/proto"

	v1 "github.com/CodeByVoid/guildhall/backend/gen/guildhall/v1"
	"github.com/CodeByVoid/guildhall/backend/internal/identity"
)

// Canonical wire error reasons from contracts/errors.md (all lower_snake, R1).
const (
	ReasonTokenExpired          = "token_expired"
	ReasonRole                  = "role"
	ReasonMemberDeactivated     = "member_deactivated"
	ReasonDesktopRequired       = "desktop_required"
	ReasonSecretRequired        = "secret_required"
	ReasonURLInvalid            = "url_invalid"
	ReasonVersionConflict       = "version_conflict"
	ReasonRunnerUntested        = "runner_untested"
	ReasonTestRunning           = "test_running"
	ReasonSecretsLocked         = "secrets_locked"
	ReasonSigningNotAllowedHere = "signing_not_allowed_here"
)

// Error is a typed domain error carrying a canonical Connect code, lower_snake reason,
// optional field errors, and optional current entity payload for version conflicts.
// It structurally implements api.WireError.
type Error struct {
	Code              connect.Code
	Reason            string
	Message           string
	FieldErrors       []*v1.FieldError
	CurrentEntity     []byte
	CurrentEntityType string
	Cause             error
}

func (e *Error) Error() string {
	if e.Reason != "" {
		return fmt.Sprintf("cloudrunner: %s/%s: %s", e.Code, e.Reason, e.Message)
	}
	return fmt.Sprintf("cloudrunner: %s: %s", e.Code, e.Message)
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
	ErrUnauthenticated       = &Error{Code: connect.CodeUnauthenticated, Reason: ReasonTokenExpired, Message: "authentication required"}
	ErrRoleDenied            = &Error{Code: connect.CodePermissionDenied, Reason: ReasonRole, Message: "admin role required"}
	ErrMemberDeactivated     = &Error{Code: connect.CodePermissionDenied, Reason: ReasonMemberDeactivated, Message: "member is deactivated"}
	ErrDesktopRequired       = &Error{Code: connect.CodePermissionDenied, Reason: ReasonDesktopRequired, Message: "Continue on desktop"}
	ErrInvalidArgument       = &Error{Code: connect.CodeInvalidArgument, Message: "invalid argument"}
	ErrSecretRequired        = &Error{Code: connect.CodeInvalidArgument, Reason: ReasonSecretRequired, Message: "runner token is required"}
	ErrURLInvalid            = &Error{Code: connect.CodeInvalidArgument, Reason: ReasonURLInvalid, Message: "invalid repository identifier"}
	ErrNotFound              = &Error{Code: connect.CodeNotFound, Message: "cloud runner not found"}
	ErrAlreadyExists         = &Error{Code: connect.CodeAlreadyExists, Message: "cloud runner name already exists"}
	ErrVersionConflict       = &Error{Code: connect.CodeAborted, Reason: ReasonVersionConflict, Message: "version conflict"}
	ErrRunnerUntested        = &Error{Code: connect.CodeFailedPrecondition, Reason: ReasonRunnerUntested, Message: "run a passing test job before enabling this cloud runner"}
	ErrTestRunning           = &Error{Code: connect.CodeFailedPrecondition, Reason: ReasonTestRunning, Message: "a test job is already running for this cloud runner"}
	ErrSecretsLocked         = &Error{Code: connect.CodeFailedPrecondition, Reason: ReasonSecretsLocked, Message: "hub secrets store is locked"}
	ErrSigningNotAllowedHere = &Error{Code: connect.CodeFailedPrecondition, Reason: ReasonSigningNotAllowedHere, Message: "signing jobs may never run on a cloud runner"}
	ErrRunnerBusy            = &Error{Code: connect.CodeFailedPrecondition, Message: "cannot delete cloud runner while a job is running on it"}
	ErrSpendCapReached       = &Error{Code: connect.CodeFailedPrecondition, Message: "cloud runner monthly spend cap reached"}
	ErrRunnerDisabled        = &Error{Code: connect.CodeFailedPrecondition, Message: "cloud runner is disabled"}
	ErrNoDriver              = &Error{Code: connect.CodeFailedPrecondition, Message: "no driver registered for this cloud runner provider"}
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

func fieldError(field, reason, msg string) *Error {
	return &Error{
		Code:    connect.CodeInvalidArgument,
		Message: msg,
		FieldErrors: []*v1.FieldError{
			{
				Field:   field,
				Reason:  reason,
				Message: msg,
			},
		},
	}
}

func secretRequiredFieldError(field, msg string) *Error {
	return &Error{
		Code:    connect.CodeInvalidArgument,
		Reason:  ReasonSecretRequired,
		Message: msg,
		FieldErrors: []*v1.FieldError{
			{
				Field:   field,
				Reason:  ReasonSecretRequired,
				Message: msg,
			},
		},
	}
}

func urlInvalidFieldError(field, msg string) *Error {
	return &Error{
		Code:    connect.CodeInvalidArgument,
		Reason:  ReasonURLInvalid,
		Message: msg,
		FieldErrors: []*v1.FieldError{
			{
				Field:   field,
				Reason:  ReasonURLInvalid,
				Message: msg,
			},
		},
	}
}

func versionConflictError(current Runner) *Error {
	raw, _ := proto.Marshal(RunnerToProto(current))
	return &Error{
		Code:              connect.CodeAborted,
		Reason:            ReasonVersionConflict,
		Message:           fmt.Sprintf("cloud runner %s expected_version mismatch (current version %d)", current.ID, current.Version),
		CurrentEntity:     raw,
		CurrentEntityType: "guildhall.v1.CloudRunner",
	}
}

// ReasonOf returns the canonical wire reason if err wraps a *cloudrunner.Error or *identity.Error.
func ReasonOf(err error) string {
	var ce *Error
	if errors.As(err, &ce) {
		return ce.Reason
	}
	return identity.ReasonOf(err)
}

// ToConnectError converts a domain error into a *connect.Error carrying a guildhall.v1.ErrorDetail.
func ToConnectError(err error) *connect.Error {
	if err == nil {
		return nil
	}
	var connErr *connect.Error
	if errors.As(err, &connErr) {
		return connErr
	}
	var ce *Error
	if errors.As(err, &ce) {
		out := connect.NewError(ce.Code, ce.Message)
		if ce.Cause != nil {
			out = out.WithCause(ce.Cause)
		}
		if ce.Reason != "" || len(ce.FieldErrors) > 0 || len(ce.CurrentEntity) > 0 {
			det := &v1.ErrorDetail{
				Reason:            ce.Reason,
				Message:           ce.Message,
				FieldErrors:       ce.FieldErrors,
				CurrentEntity:     ce.CurrentEntity,
				CurrentEntityType: ce.CurrentEntityType,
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
