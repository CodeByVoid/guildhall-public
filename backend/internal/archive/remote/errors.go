package remote

import (
	"errors"
	"fmt"

	connect "connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connectproto"
	"google.golang.org/protobuf/proto"

	v1 "github.com/CodeByVoid/guildhall/backend/gen/guildhall/v1"
	"github.com/CodeByVoid/guildhall/backend/internal/identity"
	"github.com/CodeByVoid/guildhall/backend/internal/secrets"
	"github.com/CodeByVoid/guildhall/backend/internal/twoperson"
)

// Canonical wire error reasons from contracts/errors.md (all lower_snake, R1).
const (
	ReasonTokenExpired           = "token_expired"
	ReasonRole                   = "role"
	ReasonSuperAdminOnly         = "super_admin_only"
	ReasonMemberDeactivated      = "member_deactivated"
	ReasonDesktopRequired        = "desktop_required"
	ReasonURLInvalid             = "url_invalid"
	ReasonSecretRequired         = "secret_required"
	ReasonTemplateMissingProject = "template_missing_project"
	ReasonVersionConflict        = "version_conflict"
	ReasonTwoPersonPending       = "two_person_pending"
	ReasonTestRunning            = "test_running"
	ReasonSecretsLocked          = "secrets_locked"
)

// Error is a canonical domain error returned by internal/archive/remote.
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
		return fmt.Sprintf("archive/remote: %s/%s: %s", e.Code, e.Reason, e.Message)
	}
	return fmt.Sprintf("archive/remote: %s: %s", e.Code, e.Message)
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
	ErrUnauthenticated        = &Error{Code: connect.CodeUnauthenticated, Reason: ReasonTokenExpired, Message: "authentication required"}
	ErrRoleDenied             = &Error{Code: connect.CodePermissionDenied, Reason: ReasonRole, Message: "role does not allow archive remote management"}
	ErrSuperAdminOnly         = &Error{Code: connect.CodePermissionDenied, Reason: ReasonSuperAdminOnly, Message: "changing archive remote credentials requires super_admin"}
	ErrMemberDeactivated      = &Error{Code: connect.CodePermissionDenied, Reason: ReasonMemberDeactivated, Message: "caller account is not active"}
	ErrDesktopRequired        = &Error{Code: connect.CodePermissionDenied, Reason: ReasonDesktopRequired, Message: "Continue on desktop"}
	ErrInvalidArgument        = &Error{Code: connect.CodeInvalidArgument, Message: "invalid archive remote configuration"}
	ErrURLInvalid             = &Error{Code: connect.CodeInvalidArgument, Reason: ReasonURLInvalid, Message: "invalid Git archive remote URL"}
	ErrSecretRequired         = &Error{Code: connect.CodeInvalidArgument, Reason: ReasonSecretRequired, Message: "authentication secret is required"}
	ErrTemplateMissingProject = &Error{Code: connect.CodeInvalidArgument, Reason: ReasonTemplateMissingProject, Message: "repo_per_project URL template must contain {project}"}
	ErrNotFound               = &Error{Code: connect.CodeNotFound, Message: "archive remote is not configured"}
	ErrVersionConflict        = &Error{Code: connect.CodeAborted, Reason: ReasonVersionConflict, Message: "archive remote version conflict"}
	ErrTwoPersonPending       = &Error{Code: connect.CodeFailedPrecondition, Reason: ReasonTwoPersonPending, Message: "a two-person request for archive remote credentials is already open"}
	ErrTestRunning            = &Error{Code: connect.CodeFailedPrecondition, Reason: ReasonTestRunning, Message: "an archive remote connectivity test is already running"}
	ErrSecretsLocked          = &Error{Code: connect.CodeFailedPrecondition, Reason: ReasonSecretsLocked, Message: "hub secrets store is locked"}
	ErrArchiveRemoteDiverged  = errors.New("archive_remote_diverged")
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

func newVersionConflictError(cur *Remote) *Error {
	var raw []byte
	if cur != nil {
		raw, _ = proto.Marshal(RemoteToProto(cur))
	}
	return &Error{
		Code:              connect.CodeAborted,
		Reason:            ReasonVersionConflict,
		Message:           fmt.Sprintf("archive remote expected_version mismatch (current version %d)", cur.Version),
		CurrentEntity:     raw,
		CurrentEntityType: "guildhall.v1.ArchiveRemote",
	}
}

// ReasonOf returns the canonical wire reason for err if known.
func ReasonOf(err error) string {
	var re *Error
	if errors.As(err, &re) {
		return re.Reason
	}
	if r := twoperson.ReasonOf(err); r != "" {
		return r
	}
	if errors.Is(err, secrets.ErrLocked) {
		return ReasonSecretsLocked
	}
	return identity.ReasonOf(err)
}

// ToConnectError converts domain errors into a *connect.Error with canonical guildhall.v1.ErrorDetail.
func ToConnectError(err error) *connect.Error {
	if err == nil {
		return nil
	}
	var ce *connect.Error
	if errors.As(err, &ce) {
		return ce
	}
	var re *Error
	if errors.As(err, &re) {
		out := connect.NewError(re.Code, re.Message)
		if re.Cause != nil {
			out = out.WithCause(re.Cause)
		}
		if re.Reason != "" || len(re.CurrentEntity) > 0 {
			det := &v1.ErrorDetail{
				Reason:            re.Reason,
				Message:           re.Message,
				CurrentEntity:     re.CurrentEntity,
				CurrentEntityType: re.CurrentEntityType,
			}
			if d, derr := connectproto.NewErrorDetail(det); derr == nil {
				out = out.WithDetail(d)
			}
		}
		return out
	}
	var te *twoperson.Error
	if errors.As(err, &te) {
		return twoperson.ToConnectError(err)
	}
	var ie *identity.Error
	if errors.As(err, &ie) {
		return identity.ToConnectError(err)
	}
	if errors.Is(err, secrets.ErrLocked) {
		return ToConnectError(newError(ErrSecretsLocked, "hub secrets keychain is locked", err))
	}
	return connect.NewError(connect.CodeInternal, "internal error").WithCause(err)
}
