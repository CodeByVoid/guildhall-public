package reports

import (
	"errors"
	"fmt"
	"strings"

	connect "connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connectproto"
	"google.golang.org/protobuf/proto"

	v1 "github.com/CodeByVoid/guildhall/backend/gen/guildhall/v1"
	"github.com/CodeByVoid/guildhall/backend/internal/api"
)

// Sentinel errors returned by package reports.
var (
	ErrPrivateThread     = errors.New("reports: private thread excluded")
	ErrNotFound          = errors.New("reports: not found")
	ErrInvalidArgument   = errors.New("reports: invalid argument")
	ErrVersionConflict   = errors.New("reports: version conflict")
	ErrMemoryGuard       = errors.New("reports: blocked by memory guard")
	ErrExclusiveWindow   = errors.New("reports: paused during exclusive window")
	ErrKillSwitch        = errors.New("reports: blocked by kill switch")
	ErrMemberTurnWaiting = errors.New("reports: yielded to waiting member turn")
	ErrSchemaValidation  = errors.New("reports: draft failed output schema validation")
	ErrTokenCapExceeded  = errors.New("reports: draft exceeded output token cap")
	ErrRunnerUnavailable = errors.New("reports: reporter runner unavailable")
	ErrMissed            = errors.New("reports: scheduled reporter run missed max delay window")
	ErrClosed            = errors.New("reports: service closed")
	ErrUnauthenticated   = errors.New("reports: authentication required")
	ErrRoleDenied        = errors.New("reports: caller roles do not permit this action")
	ErrMemberDeactivated = errors.New("reports: member account is deactivated")
)

// Error is a canonical wire-compatible reports error carrying a Connect code and lower_snake
// reason listed in contracts/errors.md (R1).
type Error struct {
	Code              connect.Code
	Reason            string
	Message           string
	Params            map[string]string
	CurrentEntity     []byte
	CurrentEntityType string
	Cause             error
}

var _ api.WireError = (*Error)(nil)

func (e *Error) Error() string {
	if e.Reason != "" {
		return fmt.Sprintf("reports: %s/%s: %s", e.Code, e.Reason, e.Message)
	}
	return fmt.Sprintf("reports: %s: %s", e.Code, e.Message)
}

func (e *Error) Unwrap() error          { return e.Cause }
func (e *Error) WireCode() connect.Code { return e.Code }
func (e *Error) WireReason() string     { return e.Reason }
func (e *Error) WireMessage() string    { return e.Message }

// ToConnectError converts e into a *connect.Error with guildhall.v1.ErrorDetail attached.
func (e *Error) ToConnectError() *connect.Error {
	if e == nil {
		return nil
	}
	ce := connect.NewError(e.Code, e.Message)
	if e.Cause != nil {
		ce = ce.WithCause(e.Cause)
	}
	if e.Reason != "" || len(e.CurrentEntity) > 0 || len(e.Params) > 0 {
		detail := &v1.ErrorDetail{
			Reason:            e.Reason,
			Message:           e.Message,
			Params:            e.Params,
			CurrentEntity:     e.CurrentEntity,
			CurrentEntityType: e.CurrentEntityType,
		}
		if ed, err := connectproto.NewErrorDetail(detail); err == nil {
			ce = ce.WithDetail(ed)
		}
	}
	return ce
}

// SchemaValidationError reports every schema violation found in a reporter draft so retry
// attempt #2 receives concrete, actionable validation feedback.
type SchemaValidationError struct {
	Kind       ReportKind
	Violations []string
	TokenCap   int
	TokensEst  int
}

func (e *SchemaValidationError) Error() string {
	if e == nil {
		return ""
	}
	return fmt.Sprintf("reports: %s schema invalid: %s", e.Kind, strings.Join(e.Violations, "; "))
}

// Unwrap allows errors.Is(err, ErrSchemaValidation) (and ErrTokenCapExceeded when over cap).
func (e *SchemaValidationError) Unwrap() error {
	if e != nil && e.TokenCap > 0 && e.TokensEst > e.TokenCap {
		return errors.Join(ErrSchemaValidation, ErrTokenCapExceeded)
	}
	return ErrSchemaValidation
}

// Feedback formats a deterministic retry instruction for attempt #2 without echoing untrusted text.
func (e *SchemaValidationError) Feedback() string {
	if e == nil || len(e.Violations) == 0 {
		return "Previous output failed JSON schema validation. Return strictly one raw JSON object matching the required schema."
	}
	var b strings.Builder
	b.WriteString("Your previous output was rejected by strict schema validation. Fix every violation below and return ONLY a valid raw JSON object (no markdown fences, no extra prose):\n")
	for _, v := range e.Violations {
		b.WriteString("- ")
		b.WriteString(v)
		b.WriteByte('\n')
	}
	if e.TokenCap > 0 && e.TokensEst > e.TokenCap {
		fmt.Fprintf(&b, "- Reduce output length to fit within token_cap=%d (estimated %d tokens).\n", e.TokenCap, e.TokensEst)
	}
	return b.String()
}

func errPrivateThread() *Error {
	return &Error{
		Code:    connect.CodePermissionDenied,
		Reason:  api.ReasonPrivateThread,
		Message: "private threads are accessible only to their creator",
		Cause:   ErrPrivateThread,
	}
}

func errNotFound(entity string) *Error {
	return &Error{
		Code:    connect.CodeNotFound,
		Message: fmt.Sprintf("%s not found", entity),
		Cause:   ErrNotFound,
	}
}

func errInvalidArgument(msg string) *Error {
	return &Error{
		Code:    connect.CodeInvalidArgument,
		Message: msg,
		Cause:   ErrInvalidArgument,
	}
}

func errBodyTooLarge(maxBytes int) *Error {
	return &Error{
		Code:    connect.CodeResourceExhausted,
		Reason:  api.ReasonBodyTooLarge,
		Message: fmt.Sprintf("text exceeds maximum size of %d bytes", maxBytes),
		Cause:   ErrInvalidArgument,
	}
}

func errVersionConflict(msg, entityType string, current proto.Message) *Error {
	var raw []byte
	if current != nil {
		raw, _ = proto.MarshalOptions{Deterministic: true}.Marshal(current)
	}
	return &Error{
		Code:              connect.CodeAborted,
		Reason:            api.ReasonVersionConflict,
		Message:           msg,
		CurrentEntity:     raw,
		CurrentEntityType: entityType,
		Cause:             ErrVersionConflict,
	}
}

func errMemoryGuard(level string) *Error {
	return &Error{
		Code:    connect.CodeResourceExhausted,
		Reason:  api.ReasonMemoryGuard,
		Message: fmt.Sprintf("reporter run blocked while memory guard is %s", level),
		Cause:   ErrMemoryGuard,
	}
}

func errKillSwitch(scope string) *Error {
	msg := "reporter run blocked by kill switch"
	if scope != "" {
		msg = fmt.Sprintf("reporter run blocked by kill switch (%s)", scope)
	}
	return &Error{
		Code:    connect.CodeFailedPrecondition,
		Reason:  api.ReasonKillSwitch,
		Message: msg,
		Cause:   ErrKillSwitch,
	}
}

func errExclusiveWindow() *Error {
	return &Error{
		Code:    connect.CodeFailedPrecondition,
		Reason:  "exclusive_window",
		Message: "reporter run paused during exclusive heavy-job window",
		Cause:   ErrExclusiveWindow,
	}
}

func errBackendUnavailable(msg string, cause error) *Error {
	return &Error{
		Code:    connect.CodeUnavailable,
		Reason:  api.ReasonBackendDown,
		Message: msg,
		Cause:   cause,
	}
}

func errUnauthenticated(msg string) *Error {
	if msg == "" {
		msg = "authentication required"
	}
	return &Error{
		Code:    connect.CodeUnauthenticated,
		Message: msg,
		Cause:   ErrUnauthenticated,
	}
}

func errRoleDenied(msg string) *Error {
	if msg == "" {
		msg = "caller roles do not allow this action at this scope"
	}
	return &Error{
		Code:    connect.CodePermissionDenied,
		Reason:  api.ReasonRole,
		Message: msg,
		Cause:   ErrRoleDenied,
	}
}

func errMemberDeactivated() *Error {
	return &Error{
		Code:    connect.CodePermissionDenied,
		Reason:  api.ReasonMemberDeactivated,
		Message: "deactivated accounts cannot access this resource",
		Cause:   ErrMemberDeactivated,
	}
}

// ToConnectError converts any reports error into a canonical *connect.Error.
func ToConnectError(err error) error {
	if err == nil {
		return nil
	}
	var ce *connect.Error
	if errors.As(err, &ce) {
		return ce
	}
	var re *Error
	if errors.As(err, &re) {
		return re.ToConnectError()
	}
	switch {
	case errors.Is(err, ErrUnauthenticated):
		return errUnauthenticated(err.Error()).ToConnectError()
	case errors.Is(err, ErrMemberDeactivated):
		return errMemberDeactivated().ToConnectError()
	case errors.Is(err, ErrPrivateThread):
		return errPrivateThread().ToConnectError()
	case errors.Is(err, ErrRoleDenied):
		return errRoleDenied(err.Error()).ToConnectError()
	case errors.Is(err, ErrNotFound):
		return errNotFound("resource").ToConnectError()
	case errors.Is(err, ErrInvalidArgument):
		return errInvalidArgument(err.Error()).ToConnectError()
	case errors.Is(err, ErrKillSwitch):
		return errKillSwitch("").ToConnectError()
	case errors.Is(err, ErrMemoryGuard):
		return errMemoryGuard("warn").ToConnectError()
	case errors.Is(err, ErrExclusiveWindow):
		return errExclusiveWindow().ToConnectError()
	case errors.Is(err, ErrRunnerUnavailable):
		return errBackendUnavailable(err.Error(), err).ToConnectError()
	default:
		return connect.NewError(connect.CodeInternal, err.Error())
	}
}
