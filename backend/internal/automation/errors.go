package automation

import (
	"errors"
	"fmt"

	connect "connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connectproto"
	"google.golang.org/protobuf/proto"

	v1 "github.com/CodeByVoid/guildhall/backend/gen/guildhall/v1"
	"github.com/CodeByVoid/guildhall/backend/internal/identity"
	"github.com/CodeByVoid/guildhall/backend/internal/policy"
)

// Canonical wire error reasons from contracts/errors.md (all lower_snake, R1).
const (
	ReasonTokenExpired      = "token_expired"
	ReasonRole              = "role"
	ReasonPrivateThread     = "private_thread"
	ReasonRedLine           = "red_line"
	ReasonMemberDeactivated = "member_deactivated"
	ReasonVersionConflict   = "version_conflict"
	ReasonKillSwitch        = "kill_switch"
	ReasonTestRequired      = "test_required"
	ReasonTestRunning       = "test_running"
	ReasonBudgetCap         = "budget_cap"
	ReasonBackendDown       = "backend_down"
)

// Error is a domain error carrying a canonical Connect code and lower_snake reason
// (contracts/errors.md). It implements api.WireError structurally.
type Error struct {
	Code              connect.Code
	Reason            string
	Tag               string // internal discriminator when Reason == "" (never sent on wire)
	Message           string
	Params            map[string]string
	CurrentEntity     []byte
	CurrentEntityType string
	Cause             error
}

func (e *Error) Error() string {
	if e.Reason != "" {
		return fmt.Sprintf("automation: %s/%s: %s", e.Code, e.Reason, e.Message)
	}
	return fmt.Sprintf("automation: %s: %s", e.Code, e.Message)
}

func (e *Error) Unwrap() error { return e.Cause }

// WireCode implements api.WireError.
func (e *Error) WireCode() connect.Code { return e.Code }

// WireReason implements api.WireError.
func (e *Error) WireReason() string { return e.Reason }

// WireMessage implements api.WireError.
func (e *Error) WireMessage() string { return e.Message }

// Is matches another *Error when Code and Reason agree (plus Tag when target specifies one).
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
var (
	ErrUnauthenticated   = &Error{Code: connect.CodeUnauthenticated, Reason: ReasonTokenExpired, Message: "authentication required"}
	ErrRoleDenied        = &Error{Code: connect.CodePermissionDenied, Reason: ReasonRole, Message: "role does not allow this action"}
	ErrPrivateThread     = &Error{Code: connect.CodePermissionDenied, Reason: ReasonPrivateThread, Message: "private threads cannot be used in shared automations or meeting notes"}
	ErrRedLine           = &Error{Code: connect.CodePermissionDenied, Reason: ReasonRedLine, Message: "action matches a red line and requires Chairman Feishu approval"}
	ErrMemberDeactivated = &Error{Code: connect.CodePermissionDenied, Reason: ReasonMemberDeactivated, Message: "member is deactivated"}
	ErrInvalidArgument   = &Error{Code: connect.CodeInvalidArgument, Message: "invalid argument"}
	ErrNotFound          = &Error{Code: connect.CodeNotFound, Message: "not found"}
	ErrVersionConflict   = &Error{Code: connect.CodeAborted, Reason: ReasonVersionConflict, Message: "version conflict"}
	ErrKillSwitch        = &Error{Code: connect.CodeFailedPrecondition, Reason: ReasonKillSwitch, Message: "kill switch is active for this scope"}
	ErrTestRequired      = &Error{Code: connect.CodeFailedPrecondition, Reason: ReasonTestRequired, Message: "draft must pass a test run before publishing"}
	ErrTestRunning       = &Error{Code: connect.CodeFailedPrecondition, Reason: ReasonTestRunning, Message: "a test run is already running for this automation"}
	ErrBudgetCap         = &Error{Code: connect.CodeResourceExhausted, Reason: ReasonBudgetCap, Message: "budget cap reached"}
	ErrBackendDown       = &Error{Code: connect.CodeUnavailable, Reason: ReasonBackendDown, Message: "execution backend unavailable"}
	ErrInvalidTransition = &Error{Code: connect.CodeInvalidArgument, Tag: "invalid_transition", Message: "invalid automation state transition"}
	ErrAlreadyReviewed   = &Error{Code: connect.CodeInvalidArgument, Tag: "already_reviewed", Message: "proposal has already been reviewed"}
	ErrOwnerUnavailable  = &Error{Code: connect.CodeInvalidArgument, Tag: "owner_unavailable", Message: "automation owner is deactivated or lacks automation.manage role"}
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

func versionConflictError(cur *Automation, expected, actual int64) *Error {
	err := &Error{
		Code:    connect.CodeAborted,
		Reason:  ReasonVersionConflict,
		Message: fmt.Sprintf("expected version %d, current version is %d", expected, actual),
	}
	if cur != nil {
		if raw, merr := proto.Marshal(cur.ToProto()); merr == nil {
			err.CurrentEntity = raw
			err.CurrentEntityType = "guildhall.v1.Automation"
		}
	}
	return err
}

func policyDecisionToError(dec policy.Decision) error {
	if dec.Allowed {
		return nil
	}
	switch dec.Reason {
	case policy.ReasonMemberDeactivated:
		return newError(ErrMemberDeactivated, dec.Message, nil)
	case policy.ReasonPrivateThread:
		return newError(ErrPrivateThread, dec.Message, nil)
	case policy.ReasonRedLine:
		return newError(ErrRedLine, dec.Message, nil)
	case policy.ReasonKillSwitch:
		return newError(ErrKillSwitch, dec.Message, nil)
	case policy.ReasonBudgetCap:
		return newError(ErrBudgetCap, dec.Message, nil)
	default:
		if dec.Code == policy.CodeInvalidArgument {
			return newError(ErrInvalidArgument, dec.Message, nil)
		}
		if dec.Reason != "" && dec.Code == policy.CodePermissionDenied {
			return &Error{
				Code:    connect.CodePermissionDenied,
				Reason:  dec.Reason,
				Message: dec.Message,
			}
		}
		return newError(ErrRoleDenied, dec.Message, nil)
	}
}

// ReasonOf returns the canonical wire reason if err wraps an *automation.Error or *identity.Error.
func ReasonOf(err error) string {
	var ae *Error
	if errors.As(err, &ae) {
		return ae.Reason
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
	var ae *Error
	if errors.As(err, &ae) {
		out := connect.NewError(ae.Code, ae.Message)
		if ae.Cause != nil {
			out = out.WithCause(ae.Cause)
		}
		if ae.Reason != "" || len(ae.Params) > 0 || len(ae.CurrentEntity) > 0 {
			det := &v1.ErrorDetail{
				Reason:            ae.Reason,
				Message:           ae.Message,
				Params:            ae.Params,
				CurrentEntity:     ae.CurrentEntity,
				CurrentEntityType: ae.CurrentEntityType,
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
