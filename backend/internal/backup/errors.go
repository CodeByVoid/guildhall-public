package backup

import (
	"errors"
	"fmt"

	connect "connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connectproto"
	"google.golang.org/protobuf/proto"

	v1 "github.com/CodeByVoid/guildhall/backend/gen/guildhall/v1"
	"github.com/CodeByVoid/guildhall/backend/internal/backup/targets"
	"github.com/CodeByVoid/guildhall/backend/internal/identity"
	"github.com/CodeByVoid/guildhall/backend/internal/secrets"
	"github.com/CodeByVoid/guildhall/backend/internal/twoperson"
)

// Canonical wire error reasons from contracts/errors.md (all lower_snake, R1).
const (
	ReasonTokenExpired      = "token_expired"
	ReasonRole              = "role"
	ReasonSuperAdminOnly    = "super_admin_only"
	ReasonMemberDeactivated = "member_deactivated"
	ReasonDesktopRequired   = "desktop_required"
	ReasonURLInvalid        = "url_invalid"
	ReasonSecretRequired    = "secret_required"
	ReasonVersionConflict   = "version_conflict"
	ReasonTwoPersonPending  = "two_person_pending"
	ReasonTestRunning       = "test_running"
	ReasonSecretsLocked     = "secrets_locked"
)

// WireErr is a canonical domain error returned by internal/backup RPC and managed methods.
// It implements api.WireError structurally so api.NormalizeError preserves Connect code and reason.
type WireErr struct {
	Code              connect.Code
	Reason            string
	Message           string
	CurrentEntity     []byte
	CurrentEntityType string
	Cause             error
}

func (e *WireErr) Error() string {
	if e.Reason != "" {
		return fmt.Sprintf("backup: %s/%s: %s", e.Code, e.Reason, e.Message)
	}
	return fmt.Sprintf("backup: %s: %s", e.Code, e.Message)
}

func (e *WireErr) Unwrap() error { return e.Cause }

// WireCode implements api.WireError.
func (e *WireErr) WireCode() connect.Code { return e.Code }

// WireReason implements api.WireError.
func (e *WireErr) WireReason() string { return e.Reason }

// WireMessage implements api.WireError.
func (e *WireErr) WireMessage() string { return e.Message }

// Is matches another *WireErr when Code and Reason agree.
func (e *WireErr) Is(target error) bool {
	t, ok := target.(*WireErr)
	if !ok {
		return false
	}
	return e.Code == t.Code && e.Reason == t.Reason
}

// Sentinel wire errors for backup RPCs.
var (
	ErrUnauthenticated   = &WireErr{Code: connect.CodeUnauthenticated, Reason: ReasonTokenExpired, Message: "authentication required"}
	ErrRoleDenied        = &WireErr{Code: connect.CodePermissionDenied, Reason: ReasonRole, Message: "role does not allow backup target management"}
	ErrSuperAdminOnly    = &WireErr{Code: connect.CodePermissionDenied, Reason: ReasonSuperAdminOnly, Message: "this backup action requires super_admin"}
	ErrMemberDeactivated = &WireErr{Code: connect.CodePermissionDenied, Reason: ReasonMemberDeactivated, Message: "caller account is not active"}
	ErrDesktopRequired   = &WireErr{Code: connect.CodePermissionDenied, Reason: ReasonDesktopRequired, Message: "Continue on desktop"}
	ErrURLInvalid        = &WireErr{Code: connect.CodeInvalidArgument, Reason: ReasonURLInvalid, Message: "invalid backup target location or URL"}
	ErrSecretRequired    = &WireErr{Code: connect.CodeInvalidArgument, Reason: ReasonSecretRequired, Message: "backup target credential is required"}
	ErrInvalidArgument   = &WireErr{Code: connect.CodeInvalidArgument, Message: "invalid backup target argument"}
	ErrTwoPersonPending  = &WireErr{Code: connect.CodeFailedPrecondition, Reason: ReasonTwoPersonPending, Message: "a two-person request for this backup target is already pending"}
	ErrTestRunning       = &WireErr{Code: connect.CodeFailedPrecondition, Reason: ReasonTestRunning, Message: "a test for this backup target is already running"}
	ErrSecretsLocked     = &WireErr{Code: connect.CodeFailedPrecondition, Reason: ReasonSecretsLocked, Message: "hub secrets store is locked"}
)

func newWireErr(base *WireErr, msg string, cause error) *WireErr {
	if msg == "" {
		msg = base.Message
	}
	return &WireErr{
		Code:    base.Code,
		Reason:  base.Reason,
		Message: msg,
		Cause:   cause,
	}
}

func newTargetVersionConflictError(cur Target) *WireErr {
	raw, _ := proto.Marshal(TargetToProto(cur))
	return &WireErr{
		Code:              connect.CodeAborted,
		Reason:            ReasonVersionConflict,
		Message:           fmt.Sprintf("backup target %s expected_version mismatch (current version %d)", cur.ID, cur.Version),
		CurrentEntity:     raw,
		CurrentEntityType: "guildhall.v1.BackupTarget",
		Cause:             ErrVersionConflict,
	}
}

// ReasonOf returns the canonical wire reason for err if known.
func ReasonOf(err error) string {
	var we *WireErr
	if errors.As(err, &we) {
		return we.Reason
	}
	if r := twoperson.ReasonOf(err); r != "" {
		return r
	}
	if errors.Is(err, ErrVersionConflict) {
		return ReasonVersionConflict
	}
	if errors.Is(err, targets.ErrInvalidConfig) {
		return ReasonURLInvalid
	}
	if errors.Is(err, targets.ErrSecretRequired) {
		return ReasonSecretRequired
	}
	if errors.Is(err, secrets.ErrLocked) {
		return ReasonSecretsLocked
	}
	return identity.ReasonOf(err)
}

// ToConnectError maps backup domain and sentinel errors onto a canonical *connect.Error.
func ToConnectError(err error) *connect.Error {
	if err == nil {
		return nil
	}
	var ce *connect.Error
	if errors.As(err, &ce) {
		return ce
	}
	var we *WireErr
	if errors.As(err, &we) {
		out := connect.NewError(we.Code, we.Message)
		if we.Cause != nil {
			out = out.WithCause(we.Cause)
		}
		if we.Reason != "" || len(we.CurrentEntity) > 0 {
			det := &v1.ErrorDetail{
				Reason:            we.Reason,
				Message:           we.Message,
				CurrentEntity:     we.CurrentEntity,
				CurrentEntityType: we.CurrentEntityType,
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
	switch {
	case errors.Is(err, ErrNotFound):
		return connect.NewError(connect.CodeNotFound, err.Error()).WithCause(err)
	case errors.Is(err, ErrVersionConflict):
		return ToConnectError(&WireErr{Code: connect.CodeAborted, Reason: ReasonVersionConflict, Message: err.Error(), Cause: err})
	case errors.Is(err, ErrLastOffsiteTarget):
		return connect.NewError(connect.CodeFailedPrecondition, "cannot disable or delete the last enabled off-site backup target on a small-disk hub").WithCause(err)
	case errors.Is(err, targets.ErrSecretRequired):
		return ToConnectError(newWireErr(ErrSecretRequired, err.Error(), err))
	case errors.Is(err, targets.ErrInvalidConfig):
		return ToConnectError(newWireErr(ErrURLInvalid, err.Error(), err))
	case errors.Is(err, ErrInvalidConfig):
		return connect.NewError(connect.CodeInvalidArgument, err.Error()).WithCause(err)
	case errors.Is(err, secrets.ErrLocked):
		return ToConnectError(newWireErr(ErrSecretsLocked, "hub secrets keychain is locked", err))
	default:
		return connect.NewError(connect.CodeInternal, "internal error").WithCause(err)
	}
}
