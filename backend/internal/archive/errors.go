package archive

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
	ReasonTokenExpired      = "token_expired"
	ReasonRole              = "role"
	ReasonMemberDeactivated = "member_deactivated"
	ReasonVersionConflict   = "version_conflict"
	ReasonLockHeld          = "lock_held"
	ReasonBackendDown       = "backend_down"
)

// Error is a canonical domain error returned by internal/archive.
// It implements api.WireError structurally so api.NormalizeError preserves code and reason.
type Error struct {
	Code              connect.Code
	Reason            string
	Message           string
	CurrentEntity     []byte
	CurrentEntityType string
	Cause             error
}

func (e *Error) Error() string {
	if e.Reason != "" {
		return fmt.Sprintf("archive: %s/%s: %s", e.Code, e.Reason, e.Message)
	}
	return fmt.Sprintf("archive: %s: %s", e.Code, e.Message)
}

func (e *Error) Unwrap() error { return e.Cause }

// WireCode implements api.WireError.
func (e *Error) WireCode() connect.Code { return e.Code }

// WireReason implements api.WireError.
func (e *Error) WireReason() string { return e.Reason }

// WireMessage implements api.WireError.
func (e *Error) WireMessage() string { return e.Message }

// Is matches another *Error when Code and Reason match.
func (e *Error) Is(target error) bool {
	t, ok := target.(*Error)
	if !ok {
		return false
	}
	return e.Code == t.Code && e.Reason == t.Reason
}

// Sentinel domain errors (use with errors.Is).
var (
	ErrUnauthenticated           = &Error{Code: connect.CodeUnauthenticated, Reason: ReasonTokenExpired, Message: "authentication required"}
	ErrRoleDenied                = &Error{Code: connect.CodePermissionDenied, Reason: ReasonRole, Message: "role does not allow this stage archive action"}
	ErrMemberDeactivated         = &Error{Code: connect.CodePermissionDenied, Reason: ReasonMemberDeactivated, Message: "caller account is not active"}
	ErrInvalidArgument           = &Error{Code: connect.CodeInvalidArgument, Message: "invalid stage archive request"}
	ErrNotFound                  = &Error{Code: connect.CodeNotFound, Message: "stage archive entity not found"}
	ErrVersionConflict           = &Error{Code: connect.CodeAborted, Reason: ReasonVersionConflict, Message: "version conflict"}
	ErrAlreadyClosed             = &Error{Code: connect.CodeFailedPrecondition, Message: "stage is already closed"}
	ErrStageNotClosed            = &Error{Code: connect.CodeFailedPrecondition, Message: "stage is not closed"}
	ErrRequiredDocsMissing       = &Error{Code: connect.CodeFailedPrecondition, Message: "required stage documents are missing"}
	ErrHumanConfirmationRequired = &Error{Code: connect.CodeFailedPrecondition, Message: "release notes draft must be edited or explicitly confirmed by a person before publishing"}
	ErrSnapshotCorrupted         = &Error{Code: connect.CodeDataLoss, Message: "stage snapshot integrity verification failed"}
	ErrHashMismatch              = &Error{Code: connect.CodeInvalidArgument, Message: "blob sha256 does not match stored content"}
	ErrLockHeld                  = &Error{Code: connect.CodeFailedPrecondition, Reason: ReasonLockHeld, Message: "stage archive lock is held by another operation"}
	ErrOutboxUnavailable         = &Error{Code: connect.CodeFailedPrecondition, Message: "outbox engine is not configured"}
	ErrReporterUnavailable       = &Error{Code: connect.CodeUnavailable, Reason: ReasonBackendDown, Message: "reporter runner is not configured"}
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

func newVersionConflictError(msg string) *Error {
	return &Error{
		Code:    connect.CodeAborted,
		Reason:  ReasonVersionConflict,
		Message: msg,
	}
}

// ReasonOf returns the canonical wire reason for err if known.
func ReasonOf(err error) string {
	var ae *Error
	if errors.As(err, &ae) {
		return ae.Reason
	}
	return ""
}

// ToConnectError converts an internal/archive error into a *connect.Error carrying ErrorDetail.
func ToConnectError(err error) *connect.Error {
	if err == nil {
		return nil
	}
	var ce *connect.Error
	if errors.As(err, &ce) {
		return ce
	}
	var ae *Error
	if errors.As(err, &ae) {
		out := connect.NewError(ae.Code, ae.Message)
		if ae.Cause != nil {
			out = out.WithCause(ae.Cause)
		}
		if ae.Reason != "" || len(ae.CurrentEntity) > 0 {
			ed := &v1.ErrorDetail{
				Reason:            ae.Reason,
				Message:           ae.Message,
				CurrentEntity:     ae.CurrentEntity,
				CurrentEntityType: ae.CurrentEntityType,
			}
			if detail, derr := connectproto.NewErrorDetail(ed); derr == nil {
				out = out.WithDetail(detail)
			}
		}
		return out
	}
	var ie *identity.Error
	if errors.As(err, &ie) {
		return identity.ToConnectError(err)
	}
	return connect.NewError(connect.CodeInternal, "internal stage archive error").WithCause(err)
}

// unused import guard for proto if needed elsewhere.
var _ proto.Message = (*v1.ErrorDetail)(nil)
