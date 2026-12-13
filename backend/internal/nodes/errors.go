package nodes

import (
	"errors"
	"fmt"

	connect "connectrpc.com/connect/v2"
)

// Canonical wire error reasons from contracts/errors.md (R1, ADR 0013).
const (
	ReasonNodeNameTaken        = "node_name_taken"
	ReasonVersionConflict      = "version_conflict"
	ReasonNodeOffline          = "node_offline"
	ReasonNodeCertRevoked      = "node_cert_revoked"
	ReasonSigningNotAllowed    = "signing_not_allowed_here"
	ReasonBundleTooLarge       = "bundle_too_large"
	ReasonToolchainMissing     = "toolchain_missing"
	ReasonPrepareFailed        = "prepare_failed"
	ReasonPermissionRole       = "role"
	ReasonSuperAdminOnly       = "super_admin_only"
	ReasonRateLimit            = "rate_limit"
	ReasonSecretsLocked        = "secrets_locked"
	ReasonDiskGuard            = "disk_guard"
	ReasonReauthRequired       = "reauth_required"
	ReasonDesktopRequired      = "desktop_required"
	ReasonCapabilityMismatch   = "toolchain_missing"
	ReasonNodeBusy             = "node_offline"
	ReasonInvalidArgument      = ""
	ReasonInternal             = "internal"
	ReasonTokenInvalidHTTP     = "token_invalid"
	ReasonTokenExpiredHTTP     = "token_expired"
	ReasonTokenUsedHTTP        = "token_used"
	ReasonCSRInvalidHTTP       = "csr_invalid"
	ReasonNodeTooOldHTTP       = "node_too_old"
	ReasonNotTailnetHTTP       = "not_tailnet"
	ReasonWhoisTagMissingHTTP  = "whois_tag_missing"
	ReasonNodeRevokedHTTP      = "node_revoked"
	ReasonCertMismatchHTTP     = "cert_mismatch"
	ReasonClientCertRequired   = "client_cert_required"
	ReasonHashMismatchHTTP     = "hash_mismatch"
	ReasonArtifactTooLargeHTTP = "artifact_too_large"
)

// WireError implements internal/api.WireError structurally without importing internal/api.
type WireError struct {
	Code    connect.Code
	Reason  string
	Message string
	Cause   error
}

func (e *WireError) Error() string {
	if e.Reason != "" {
		return fmt.Sprintf("nodes: %s/%s: %s", e.Code, e.Reason, e.Message)
	}
	return fmt.Sprintf("nodes: %s: %s", e.Code, e.Message)
}

func (e *WireError) Unwrap() error          { return e.Cause }
func (e *WireError) WireCode() connect.Code { return e.Code }
func (e *WireError) WireReason() string     { return e.Reason }
func (e *WireError) WireMessage() string    { return e.Message }

// Sentinel domain errors for callers inspecting with errors.Is.
var (
	ErrNotFound           = &WireError{Code: connect.CodeNotFound, Message: "build node not found"}
	ErrNodeNameTaken      = &WireError{Code: connect.CodeAlreadyExists, Reason: ReasonNodeNameTaken, Message: "build node name is already in use"}
	ErrVersionConflict    = &WireError{Code: connect.CodeAborted, Reason: ReasonVersionConflict, Message: "build node was modified concurrently"}
	ErrPermissionDenied   = &WireError{Code: connect.CodePermissionDenied, Reason: ReasonPermissionRole, Message: "admin role required"}
	ErrSuperAdminOnly     = &WireError{Code: connect.CodePermissionDenied, Reason: ReasonSuperAdminOnly, Message: "super_admin role required"}
	ErrNodeOffline        = &WireError{Code: connect.CodeFailedPrecondition, Reason: ReasonNodeOffline, Message: "build node is offline or not assignable"}
	ErrNodeBusy           = errors.New("nodes: build node already running a job")
	ErrNodeRevoked        = errors.New("nodes: build node certificate is revoked")
	ErrCapabilityMismatch = &WireError{Code: connect.CodeFailedPrecondition, Reason: ReasonToolchainMissing, Message: "build node does not advertise required job kind or capabilities"}
	ErrSigningNotAllowed  = &WireError{Code: connect.CodeFailedPrecondition, Reason: ReasonSigningNotAllowed, Message: "signing or upload job is not allowed on this build node"}
	ErrBundleTooLarge     = &WireError{Code: connect.CodeFailedPrecondition, Reason: ReasonBundleTooLarge, Message: "git bundle exceeds 2 GiB limit"}
	ErrHubPinMismatch     = errors.New("nodes: hub TLS certificate pin mismatch")
	ErrJobDeclined        = errors.New("nodes: build node declined job offer")
	ErrOfferTimeout       = errors.New("nodes: build node did not accept job offer in time")
	ErrInvalidListenAddr  = errors.New("nodes: listen address must be loopback or allowed tailnet address, never wildcard or public")
	ErrArtifactMissing    = errors.New("nodes: declared job artifact was not uploaded")
	ErrTokenInvalid       = errors.New("nodes: enrollment token invalid")
	ErrTokenExpired       = errors.New("nodes: enrollment token expired")
	ErrTokenUsed          = errors.New("nodes: enrollment token already used")
	ErrCSRInvalid         = errors.New("nodes: invalid certificate signing request")
)

func invalidArg(msg string) error {
	return &WireError{Code: connect.CodeInvalidArgument, Message: msg}
}

func notFoundErr(nodeID string) error {
	return &WireError{Code: connect.CodeNotFound, Message: fmt.Sprintf("build node %q not found", nodeID), Cause: ErrNotFound}
}

func wrapWire(base *WireError, msg string, cause error) *WireError {
	return &WireError{
		Code:    base.Code,
		Reason:  base.Reason,
		Message: msg,
		Cause:   errors.Join(base, cause),
	}
}
