package locks

import (
	"errors"
	"fmt"
)

// Canonical wire error reasons (contracts/errors.md, R1).
const (
	ReasonLockHeld          = "lock_held"
	ReasonStaleFencingToken = "stale_fencing_token"
)

var (
	// ErrLockHeld is failed_precondition/lock_held: the resource is held by an active lease.
	ErrLockHeld = errors.New(ReasonLockHeld)
	// ErrStaleFencingToken is failed_precondition/stale_fencing_token: the fencing token is
	// missing, expired, or superseded by a newer acquisition.
	ErrStaleFencingToken = errors.New(ReasonStaleFencingToken)
	// ErrNotFound reports that no active or expired lock exists for the resource.
	ErrNotFound = errors.New("lock not found")
)

// HeldError gives the active holder's metadata when ErrLockHeld is returned.
type HeldError struct {
	Resource       string
	HolderTurnID   string
	HolderBootID   string
	HolderPID      int
	FencingToken   int64
	LeaseExpiresAt int64 // ms UTC
}

func (e *HeldError) Error() string {
	return fmt.Sprintf("locks: %s: %q held by %s (token %d)", ReasonLockHeld, e.Resource, e.HolderTurnID, e.FencingToken)
}

// Unwrap lets callers match errors.Is(err, ErrLockHeld).
func (e *HeldError) Unwrap() error { return ErrLockHeld }

// Reason returns the canonical lower_snake wire reason from contracts/errors.md for err, or "".
func Reason(err error) string {
	switch {
	case errors.Is(err, ErrLockHeld):
		return ReasonLockHeld
	case errors.Is(err, ErrStaleFencingToken):
		return ReasonStaleFencingToken
	default:
		return ""
	}
}
