package outbox

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"net"
	"time"
)

// Sentinel errors returned by outbox operations.
var (
	ErrNotFound          = errors.New("outbox: side effect not found")
	ErrUnknownKind       = errors.New("outbox: unknown side effect kind")
	ErrInvalidRequest    = errors.New("outbox: invalid request")
	ErrInvalidTransition = errors.New("outbox: invalid state transition")
	ErrDuplicateIdemKey  = errors.New("outbox: duplicate idempotency key")
	ErrNoExecutor        = errors.New("outbox: no executor registered for kind")
	ErrNoChecker         = errors.New("outbox: no checker registered for kind")
	ErrTargetBlocked     = errors.New("outbox: target blocked by earlier uncertain side effect")
	ErrTargetBusy        = errors.New("outbox: target already executing another side effect")
	ErrUncertain         = errors.New("outbox: remote outcome uncertain")
	ErrTLSHandshake      = errors.New("outbox: tls handshake failed")
	ErrStopped           = errors.New("outbox: engine stopped")
)

// TargetBlockedError reports that a non-notice intent cannot start because an earlier intent on
// the same target is Uncertain (Master Plan C19: "Waiting for a person to check an earlier step").
type TargetBlockedError struct {
	Target       string
	BlockerID    string
	BlockerState State
}

func (e *TargetBlockedError) Error() string {
	return fmt.Sprintf("outbox: target %q blocked by %s (%s)", e.Target, e.BlockerID, e.BlockerState)
}

func (e *TargetBlockedError) Unwrap() error {
	if e.BlockerState == StateExecuting {
		return ErrTargetBusy
	}
	return ErrTargetBlocked
}

// RetryableError signals an error that is safe to retry automatically according to C19.
// NoEffect MUST be true only when the error proves the remote did not execute the side effect
// (e.g. dial error, DNS failure, TLS handshake failure, HTTP 429).
type RetryableError struct {
	Err        error
	NoEffect   bool
	RetryAfter time.Duration
}

func (e *RetryableError) Error() string {
	if e.Err == nil {
		return "outbox: retryable error"
	}
	return e.Err.Error()
}

func (e *RetryableError) Unwrap() error { return e.Err }

// HTTPStatusError represents an HTTP status failure returned by a remote API executor.
type HTTPStatusError struct {
	StatusCode int
	Body       string
	RetryAfter time.Duration
}

func (e *HTTPStatusError) Error() string {
	if e.Body != "" {
		return fmt.Sprintf("http status %d: %s", e.StatusCode, e.Body)
	}
	return fmt.Sprintf("http status %d", e.StatusCode)
}

// UncertainError explicitly marks an execution outcome as Uncertain (e.g. timeout or connection
// drop after the request left the hub). Never automatically retried.
type UncertainError struct {
	Err error
}

func (e *UncertainError) Error() string {
	if e.Err == nil {
		return ErrUncertain.Error()
	}
	return fmt.Sprintf("%s: %v", ErrUncertain.Error(), e.Err)
}

func (e *UncertainError) Unwrap() error {
	if e.Err == nil {
		return ErrUncertain
	}
	return errors.Join(ErrUncertain, e.Err)
}

// PermanentError signals a terminal remote refusal (e.g. HTTP 4xx, validation/auth refusal,
// duplicate store upload). Never retried; moves immediately to Failed.
type PermanentError struct {
	Err error
}

func (e *PermanentError) Error() string {
	if e.Err == nil {
		return "outbox: permanent failure"
	}
	return e.Err.Error()
}

func (e *PermanentError) Unwrap() error { return e.Err }

type errorDisposition int

const (
	dispositionFailed errorDisposition = iota
	dispositionUncertain
	dispositionRetryNoEffect
	dispositionRetry5xxIdem
)

type classifiedError struct {
	disposition errorDisposition
	retryAfter  time.Duration
}

// classifyError applies Master Plan C19 failure classification rules:
//  1. Explicit PermanentError -> Failed immediately.
//  2. Explicit UncertainError / ErrUncertain -> Uncertain immediately.
//  3. Explicit RetryableError -> retry when NoEffect (or 5xx+idem), else Failed/Uncertain.
//  4. HTTPStatusError: 429 -> retry (no effect, honors RetryAfter); 5xx -> retry ONLY when
//     spec.RetryOn5xxWithIdemKey && hasIdemKey, otherwise Uncertain (remote may have acted);
//     4xx -> Failed.
//  5. Pre-send transport errors (DNS, TCP dial, TLS handshake) -> retry (proven no effect).
//  6. Timeouts after send (context.DeadlineExceeded, post-dial net.Error.Timeout) or
//     context.Canceled -> Uncertain immediately (remote may have acted).
//  7. Any other error -> Failed.
func classifyError(err error, spec KindSpec, hasIdemKey bool) classifiedError {
	if err == nil {
		return classifiedError{disposition: dispositionFailed}
	}

	var perm *PermanentError
	if errors.As(err, &perm) {
		return classifiedError{disposition: dispositionFailed}
	}

	var unc *UncertainError
	if errors.As(err, &unc) || errors.Is(err, ErrUncertain) {
		return classifiedError{disposition: dispositionUncertain}
	}

	var retryable *RetryableError
	if errors.As(err, &retryable) {
		if retryable.NoEffect {
			return classifiedError{disposition: dispositionRetryNoEffect, retryAfter: retryable.RetryAfter}
		}
		if spec.RetryOn5xxWithIdemKey && hasIdemKey {
			return classifiedError{disposition: dispositionRetry5xxIdem, retryAfter: retryable.RetryAfter}
		}
		return classifiedError{disposition: dispositionUncertain}
	}

	var httpErr *HTTPStatusError
	if errors.As(err, &httpErr) {
		switch {
		case httpErr.StatusCode == 429:
			return classifiedError{disposition: dispositionRetryNoEffect, retryAfter: httpErr.RetryAfter}
		case httpErr.StatusCode >= 500 && httpErr.StatusCode <= 599:
			if spec.RetryOn5xxWithIdemKey && hasIdemKey {
				return classifiedError{disposition: dispositionRetry5xxIdem, retryAfter: httpErr.RetryAfter}
			}
			return classifiedError{disposition: dispositionUncertain}
		default:
			return classifiedError{disposition: dispositionFailed}
		}
	}

	// Pre-send network errors prove no request bytes reached the remote handler (C19).
	if isProvenNoEffectNetError(err) {
		return classifiedError{disposition: dispositionRetryNoEffect}
	}

	// Timeouts after send or context cancellation leave the remote outcome unknown (C19 [DC]).
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
		return classifiedError{disposition: dispositionUncertain}
	}
	var netErr net.Error
	if errors.As(err, &netErr) && netErr.Timeout() {
		return classifiedError{disposition: dispositionUncertain}
	}

	return classifiedError{disposition: dispositionFailed}
}

func isProvenNoEffectNetError(err error) bool {
	if errors.Is(err, ErrTLSHandshake) {
		return true
	}
	var dnsErr *net.DNSError
	if errors.As(err, &dnsErr) {
		return true
	}
	var opErr *net.OpError
	if errors.As(err, &opErr) && opErr.Op == "dial" {
		return true
	}
	var recErr tls.RecordHeaderError
	if errors.As(err, &recErr) {
		return true
	}
	var certErr x509.CertificateInvalidError
	if errors.As(err, &certErr) {
		return true
	}
	var unknownAuth x509.UnknownAuthorityError
	if errors.As(err, &unknownAuth) {
		return true
	}
	var hostErr x509.HostnameError
	return errors.As(err, &hostErr)
}
