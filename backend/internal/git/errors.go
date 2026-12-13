package git

import (
	"errors"
	"fmt"
	"strings"

	"github.com/CodeByVoid/guildhall/backend/internal/locks"
)

// Canonical lower_snake wire error reasons (contracts/errors.md, R1, Master Plan C10, Dev Plan §21.11.1).
const (
	ReasonStaleFencingToken    = locks.ReasonStaleFencingToken // "stale_fencing_token"
	ReasonUnrecordedCommit     = "unrecorded_commit"
	ReasonSecretDetected       = "secret_detected"
	ReasonSigningNotConfigured = "signing_not_configured"
)

// Canonical worktree cap waiting reason & user-visible detail (Master Plan C10, Dev Plan §22 WP-107).
const (
	WaitReasonDisk          = "disk"
	WaitDetailWorktreeLimit = "Worktree limit reached"
)

var (
	// ErrUnrecordedCommit is failed_precondition/unrecorded_commit: one or more commits in the
	// push range lack a matching commit_record row or carry tampered trailers.
	ErrUnrecordedCommit = errors.New(ReasonUnrecordedCommit)

	// ErrSigningNotConfigured is returned when signing is requested for a repository without
	// guild.yaml or without a matching platform signing block (Dev Plan §21.11.1).
	ErrSigningNotConfigured = errors.New(ReasonSigningNotConfigured)

	// ErrNotFound reports a missing repository, thread worktree, or commit_record row.
	ErrNotFound = errors.New("git: not found")

	// ErrInvalidArgument reports invalid caller input.
	ErrInvalidArgument = errors.New("git: invalid argument")

	// ErrInvalidTrailer reports commit trailers that do not match the expected turn attribution.
	ErrInvalidTrailer = errors.New("git: invalid commit trailers")

	// ErrInvalidGuildYAML reports a schema or validation error in guild.yaml.
	ErrInvalidGuildYAML = errors.New("git: invalid guild.yaml")

	// ErrWorktreeDirty reports an attempt to remove a worktree with uncommitted, stashed, or
	// unpushed changes without Force=true.
	ErrWorktreeDirty = errors.New("git: worktree has uncommitted or unpushed changes")

	// ErrBundleTooLarge reports a git bundle exceeding R26's 2 GiB cap.
	ErrBundleTooLarge = errors.New("git: bundle_too_large")
)

// UnrecordedCommitError details which commits in a push range failed verification against
// commit_record and Master Plan 9.2 trailers.
type UnrecordedCommitError struct {
	RepositoryID string
	Branch       string
	SHAs         []string
	Reasons      map[string]string
}

func (e *UnrecordedCommitError) Error() string {
	parts := make([]string, 0, len(e.SHAs))
	for _, sha := range e.SHAs {
		if r := e.Reasons[sha]; r != "" {
			parts = append(parts, sha+" ("+r+")")
		} else {
			parts = append(parts, sha)
		}
	}
	return fmt.Sprintf("git: %s on %s/%s: %s",
		ReasonUnrecordedCommit, e.RepositoryID, e.Branch, strings.Join(parts, ", "))
}

// Unwrap allows errors.Is(err, ErrUnrecordedCommit).
func (e *UnrecordedCommitError) Unwrap() error { return ErrUnrecordedCommit }

// TrailerMismatchError explains why a commit's trailers failed Master Plan 9.2 verification.
type TrailerMismatchError struct {
	Detail string
}

func (e *TrailerMismatchError) Error() string {
	return "git: trailer verification failed: " + e.Detail
}

// Unwrap allows errors.Is(err, ErrInvalidTrailer).
func (e *TrailerMismatchError) Unwrap() error { return ErrInvalidTrailer }

// Reason returns the canonical lower_snake wire error reason for err, or "".
func Reason(err error) string {
	switch {
	case errors.Is(err, locks.ErrStaleFencingToken):
		return ReasonStaleFencingToken
	case errors.Is(err, ErrUnrecordedCommit):
		return ReasonUnrecordedCommit
	case errors.Is(err, ErrSigningNotConfigured):
		return ReasonSigningNotConfigured
	default:
		return locks.Reason(err)
	}
}
