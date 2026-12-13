package scale

import (
	"errors"
	"fmt"

	connect "connectrpc.com/connect/v2"

	"github.com/CodeByVoid/guildhall/backend/internal/policy"
)

// WireError implements internal/api.WireError without importing internal/api.
type WireError struct {
	Code    connect.Code
	Reason  string
	Message string
	Cause   error
}

func (e *WireError) Error() string {
	if e.Reason != "" {
		return fmt.Sprintf("scale: %s/%s: %s", e.Code, e.Reason, e.Message)
	}
	return fmt.Sprintf("scale: %s: %s", e.Code, e.Message)
}

func (e *WireError) Unwrap() error          { return e.Cause }
func (e *WireError) WireCode() connect.Code { return e.Code }
func (e *WireError) WireReason() string     { return e.Reason }
func (e *WireError) WireMessage() string    { return e.Message }

// Sentinel errors for WP-401 and WP-402.
var (
	ErrInvalidArgument = &WireError{Code: connect.CodeInvalidArgument, Reason: "invalid_argument", Message: "invalid argument"}
	ErrNotFound        = &WireError{Code: connect.CodeNotFound, Reason: "not_found", Message: "not found"}
	ErrPermission      = &WireError{Code: connect.CodePermissionDenied, Reason: policy.ReasonRole, Message: "permission denied"}
	ErrSelfGrant       = &WireError{Code: connect.CodePermissionDenied, Reason: policy.ReasonSelfGrant, Message: "member cannot grant an operational role to themselves"}
	ErrRedLineBlocked  = &WireError{Code: connect.CodePermissionDenied, Reason: policy.ReasonRedLine, Message: "action is a red line decided in Feishu"}
	ErrKillSwitch      = &WireError{Code: connect.CodeFailedPrecondition, Reason: policy.ReasonKillSwitch, Message: "kill switch halted execution"}
	ErrBatchState      = &WireError{Code: connect.CodeFailedPrecondition, Reason: "batch_invalid_state", Message: "batch is not in an executable state"}
	ErrNoSlotAvailable = &WireError{Code: connect.CodeResourceExhausted, Reason: "slot_busy", Message: "all matching build slots are busy"}
	ErrNoCapableNode   = &WireError{Code: connect.CodeFailedPrecondition, Reason: "no_capable_node", Message: "no capable build node or cloud runner is available"}
	ErrInvalidTopology = &WireError{Code: connect.CodeInvalidArgument, Reason: "setting_invalid:topology", Message: "invalid topology configuration"}
)

func wrapWire(base *WireError, msg string, cause error) error {
	return &WireError{
		Code:    base.Code,
		Reason:  base.Reason,
		Message: msg,
		Cause:   cause,
	}
}

// BudgetCapError returns a canonical `resource_exhausted/budget_cap` error wrapping policy.ErrBudgetCap.
func BudgetCapError(msg string) error {
	return &WireError{
		Code:    connect.CodeResourceExhausted,
		Reason:  policy.ReasonBudgetCap,
		Message: msg,
		Cause:   policy.ErrBudgetCap,
	}
}

// IsBudgetCapError reports whether err represents `resource_exhausted/budget_cap`.
func IsBudgetCapError(err error) bool {
	if errors.Is(err, policy.ErrBudgetCap) {
		return true
	}
	var we *WireError
	if errors.As(err, &we) {
		return we.Code == connect.CodeResourceExhausted && we.Reason == policy.ReasonBudgetCap
	}
	return false
}
