package notify

import (
	"errors"
	"fmt"

	connect "connectrpc.com/connect/v2"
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
		return fmt.Sprintf("notify: %s/%s: %s", e.Code, e.Reason, e.Message)
	}
	return fmt.Sprintf("notify: %s: %s", e.Code, e.Message)
}

func (e *WireError) Unwrap() error          { return e.Cause }
func (e *WireError) WireCode() connect.Code { return e.Code }
func (e *WireError) WireReason() string     { return e.Reason }
func (e *WireError) WireMessage() string    { return e.Message }

// Sentinel errors returned by internal/notify.
var (
	ErrInvalidArgument       = &WireError{Code: connect.CodeInvalidArgument, Reason: "invalid_argument", Message: "invalid push notification argument"}
	ErrNotFound              = &WireError{Code: connect.CodeNotFound, Reason: "not_found", Message: "device or notification not found"}
	ErrDeviceRevoked         = &WireError{Code: connect.CodeUnauthenticated, Reason: "device_revoked", Message: "device has been revoked"}
	ErrPermissionDenied      = &WireError{Code: connect.CodePermissionDenied, Reason: "role", Message: "permission denied"}
	ErrPrivateThread         = &WireError{Code: connect.CodePermissionDenied, Reason: "private_thread", Message: "private threads are accessible only to their creator"}
	ErrUnregisteredToken     = errors.New("notify: push token unregistered by provider")
	ErrKeyUnavailable        = errors.New("notify: push signing key unavailable")
	ErrProviderNotConfigured = errors.New("notify: push provider not configured")
	ErrDeliveryFailed        = errors.New("notify: push delivery failed")
)

func wrapWire(base *WireError, msg string, cause error) error {
	return &WireError{
		Code:    base.Code,
		Reason:  base.Reason,
		Message: msg,
		Cause:   cause,
	}
}
