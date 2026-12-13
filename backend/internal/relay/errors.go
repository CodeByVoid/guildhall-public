package relay

import (
	"errors"
	"fmt"
	"strconv"

	connect "connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connectproto"
	"google.golang.org/protobuf/proto"

	v1 "github.com/CodeByVoid/guildhall/backend/gen/guildhall/v1"
	"github.com/CodeByVoid/guildhall/backend/internal/api"
	"github.com/CodeByVoid/guildhall/backend/internal/outbox"
	"github.com/CodeByVoid/guildhall/backend/internal/policy"
)

// Sentinel errors for internal callers and TurnScheduler ports.
var (
	// ErrSteerUnsupported is returned by TurnScheduler.Steer when no turn is running in a steerable
	// state or the running turn's backend cannot accept mid-turn steering (maps to
	// failed_precondition/thread_busy_for_steer).
	ErrSteerUnsupported = errors.New("relay: steer unsupported")
)

// Error is a canonical relay error carrying a Connect code and lower_snake reason listed in
// contracts/errors.md (R1). It implements api.WireError and converts cleanly to a Connect v2
// error carrying guildhall.v1.ErrorDetail.
type Error struct {
	Code              connect.Code
	Reason            string
	Message           string
	Params            map[string]string
	FieldErrors       []*v1.FieldError
	CurrentEntity     []byte
	CurrentEntityType string
	Cause             error
}

var _ api.WireError = (*Error)(nil)

func (e *Error) Error() string {
	if e.Reason != "" {
		return fmt.Sprintf("relay: %s/%s: %s", e.Code, e.Reason, e.Message)
	}
	return fmt.Sprintf("relay: %s: %s", e.Code, e.Message)
}

func (e *Error) Unwrap() error          { return e.Cause }
func (e *Error) WireCode() connect.Code { return e.Code }
func (e *Error) WireReason() string     { return e.Reason }
func (e *Error) WireMessage() string    { return e.Message }

// Canonical relay error constructors — every (Code, Reason) pair MUST pass api.IsCanonicalReason.

func errUnauthenticated(msg string) *Error {
	return &Error{
		Code:    connect.CodeUnauthenticated,
		Reason:  api.ReasonTokenExpired,
		Message: msg,
	}
}

func errPrivateThread() *Error {
	return &Error{
		Code:    connect.CodePermissionDenied,
		Reason:  api.ReasonPrivateThread,
		Message: "private threads are accessible only to their creator",
	}
}

func errPermissionRole(msg string) *Error {
	return &Error{
		Code:    connect.CodePermissionDenied,
		Reason:  api.ReasonRole,
		Message: msg,
	}
}

func errInvalidArgument(msg string, fieldErrs ...*v1.FieldError) *Error {
	return &Error{
		Code:        connect.CodeInvalidArgument,
		Message:     msg,
		FieldErrors: fieldErrs,
	}
}

func errNotFound(entity string) *Error {
	return &Error{
		Code:    connect.CodeNotFound,
		Message: entity + " not found",
	}
}

func errClientMsgIDExists(existing *v1.Message) *Error {
	var raw []byte
	if existing != nil {
		raw, _ = proto.MarshalOptions{Deterministic: true}.Marshal(existing)
	}
	return &Error{
		Code:              connect.CodeAlreadyExists,
		Reason:            api.ReasonClientMsgID,
		Message:           "message with client_msg_id already exists",
		CurrentEntity:     raw,
		CurrentEntityType: "guildhall.v1.Message",
	}
}

func errVersionConflict(msg, entityType string, entity proto.Message) *Error {
	var raw []byte
	if entity != nil {
		raw, _ = proto.MarshalOptions{Deterministic: true}.Marshal(entity)
	}
	return &Error{
		Code:              connect.CodeAborted,
		Reason:            api.ReasonVersionConflict,
		Message:           msg,
		CurrentEntity:     raw,
		CurrentEntityType: entityType,
	}
}

func errThreadBusyForSteer(msg string) *Error {
	if msg == "" {
		msg = "steering is not possible right now"
	}
	return &Error{
		Code:    connect.CodeFailedPrecondition,
		Reason:  api.ReasonThreadBusyForSteer,
		Message: msg,
	}
}

func errKillSwitch() *Error {
	return &Error{
		Code:    connect.CodeFailedPrecondition,
		Reason:  api.ReasonKillSwitch,
		Message: "kill switch is active; agent work is paused",
	}
}

func errBodyTooLarge(maxBytes int) *Error {
	return &Error{
		Code:    connect.CodeResourceExhausted,
		Reason:  api.ReasonBodyTooLarge,
		Message: fmt.Sprintf("message text exceeds %d byte limit", maxBytes),
		Params: map[string]string{
			"max_bytes": strconv.Itoa(maxBytes),
		},
	}
}

func errQueueFull(maxQueued int) *Error {
	return &Error{
		Code:    connect.CodeResourceExhausted,
		Reason:  api.ReasonQueueFull,
		Message: fmt.Sprintf("thread queue reached limit of %d queued messages", maxQueued),
		Params: map[string]string{
			"max": strconv.Itoa(maxQueued),
		},
	}
}

func errBudgetCap(scopeKind, scopeID string, capMicro, spentMicro int64) *Error {
	return &Error{
		Code:    connect.CodeResourceExhausted,
		Reason:  api.ReasonBudgetCap,
		Message: fmt.Sprintf("%s budget cap reached (spent %d >= cap %d micro)", scopeKind, spentMicro, capMicro),
		Params: map[string]string{
			"scope_kind":  scopeKind,
			"scope_id":    scopeID,
			"cap_micro":   strconv.FormatInt(capMicro, 10),
			"spent_micro": strconv.FormatInt(spentMicro, 10),
		},
	}
}

func policyCodeToConnect(c policy.ErrorCode) connect.Code {
	switch c {
	case policy.CodePermissionDenied:
		return connect.CodePermissionDenied
	case policy.CodeInvalidArgument:
		return connect.CodeInvalidArgument
	case policy.CodeNotFound:
		return connect.CodeNotFound
	case policy.CodeAborted:
		return connect.CodeAborted
	case policy.CodeFailedPrecondition:
		return connect.CodeFailedPrecondition
	case policy.CodeResourceExhausted:
		return connect.CodeResourceExhausted
	default:
		return connect.CodeInternal
	}
}

func decisionToError(dec policy.Decision) *Error {
	code := policyCodeToConnect(dec.Code)
	reason := dec.Reason
	if code == connect.CodeInternal && reason == "" {
		code = connect.CodePermissionDenied
		reason = api.ReasonRole
	}
	msg := dec.Message
	if msg == "" {
		msg = "action denied by policy"
	}
	return &Error{
		Code:    code,
		Reason:  reason,
		Message: msg,
	}
}

func policyErrToRelayError(err error) *Error {
	var pe *policy.Error
	if errors.As(err, &pe) {
		return &Error{
			Code:    policyCodeToConnect(pe.Code),
			Reason:  pe.Reason,
			Message: pe.Message,
			Params:  pe.Params,
			Cause:   err,
		}
	}
	return &Error{
		Code:    connect.CodeInternal,
		Reason:  api.ReasonInternal,
		Message: "internal error",
		Cause:   err,
	}
}

func outboxErrToRelayError(err error) *Error {
	switch {
	case errors.Is(err, outbox.ErrNotFound):
		return errNotFound("side_effect")
	case errors.Is(err, outbox.ErrInvalidRequest), errors.Is(err, outbox.ErrInvalidTransition), errors.Is(err, outbox.ErrUnknownKind):
		return errInvalidArgument(err.Error())
	default:
		return &Error{
			Code:    connect.CodeInternal,
			Reason:  api.ReasonInternal,
			Message: "failed to resolve side effect",
			Cause:   err,
		}
	}
}

// toConnectError converts a relay/domain error into a Connect v2 error with canonical
// guildhall.v1.ErrorDetail so direct ThreadService calls and api.Server calls return identical wire errors.
func toConnectError(err error) *connect.Error {
	if err == nil {
		return nil
	}
	var ce *connect.Error
	if errors.As(err, &ce) {
		return ce
	}
	var re *Error
	if errors.As(err, &re) {
		if re.Code == connect.CodeInternal || !api.IsCanonicalReason(re.Code, re.Reason) {
			return internalConnectErr(err)
		}
		det := &v1.ErrorDetail{
			Reason:            re.Reason,
			Message:           re.Message,
			Params:            re.Params,
			FieldErrors:       re.FieldErrors,
			CurrentEntity:     re.CurrentEntity,
			CurrentEntityType: re.CurrentEntityType,
		}
		out := connect.NewError(re.Code, re.Message)
		if re.Cause != nil {
			out = out.WithCause(re.Cause)
		}
		if d, derr := connectproto.NewErrorDetail(det); derr == nil {
			out = out.WithDetail(d)
		}
		return out
	}
	var ae *api.Error
	if errors.As(err, &ae) {
		ce, _ := api.NormalizeError(ae, "")
		return ce
	}
	var pe *policy.Error
	if errors.As(err, &pe) {
		return toConnectError(policyErrToRelayError(pe))
	}
	var we api.WireError
	if errors.As(err, &we) {
		return toConnectError(&Error{
			Code:    we.WireCode(),
			Reason:  we.WireReason(),
			Message: we.WireMessage(),
			Cause:   err,
		})
	}
	return internalConnectErr(err)
}

func internalConnectErr(cause error) *connect.Error {
	out := connect.NewError(connect.CodeInternal, "internal error").WithCause(cause)
	if d, err := connectproto.NewErrorDetail(&v1.ErrorDetail{
		Reason:  api.ReasonInternal,
		Message: "internal error",
	}); err == nil {
		out = out.WithDetail(d)
	}
	return out
}
