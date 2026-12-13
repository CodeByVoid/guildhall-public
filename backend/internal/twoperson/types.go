package twoperson

import (
	"fmt"
	"strings"
	"time"

	"github.com/CodeByVoid/guildhall/backend/internal/identity"
	"github.com/CodeByVoid/guildhall/backend/internal/policy"
)

// Default timings from R30, Master Plan 8.7 & C7, and Dev Plan §3.4.
const (
	DefaultTTL           = 24 * time.Hour
	DefaultSoloDelay     = 10 * time.Minute
	DefaultSweepInterval = 60 * time.Second
)

// State represents the persisted lifecycle state of a two_person_request row (migration 0003_v6).
type State string

const (
	StatePending     State = "pending"
	StateConfirmed   State = "confirmed"
	StateCancelled   State = "cancelled"
	StateExpired     State = "expired"
	StateSoloDelayed State = "solo_delayed"
	StateDone        State = "done"
	StateFailed      State = "failed"
)

// ValidState reports whether st is one of the 7 valid two_person_request.state values.
func ValidState(st State) bool {
	switch st {
	case StatePending, StateConfirmed, StateCancelled, StateExpired, StateSoloDelayed, StateDone, StateFailed:
		return true
	default:
		return false
	}
}

// Canonical two-person action identifiers matching migration 0003_v6, members.proto, and R30.
const (
	ActionGrantSuperAdmin           = policy.TwoPersonGrantSuperAdmin
	ActionRevokeSuperAdmin          = policy.TwoPersonRevokeSuperAdmin
	ActionOwnershipTransfer         = policy.TwoPersonOwnershipTransfer
	ActionSigningMaintenance        = policy.TwoPersonSigningMaintenance
	ActionDeleteOrganization        = policy.TwoPersonDeleteOrganization
	ActionRotateHubAgeIdentity      = policy.TwoPersonRotateHubAgeIdentity
	ActionReplaceArchiveCredentials = policy.TwoPersonReplaceArchiveCredentials
	ActionReplaceBackupCredentials  = policy.TwoPersonReplaceBackupCredentials
	ActionRevokeLastReleaseManager  = policy.TwoPersonRevokeLastReleaseManager
)

// NormalizeAction maps action names (including WP-180 aliases such as change_archive_credentials
// and change_backup_credentials, ADR 0125) onto the canonical DB action string.
func NormalizeAction(action string) (string, bool) {
	return policy.NormalizeTwoPersonAction(action, policy.Target{})
}

// Request is one row in SQLite table `two_person_request` with resolved display metadata.
type Request struct {
	ID              string
	Action          string
	Target          string
	Summary         string
	Reason          string
	Payload         map[string]any
	InitiatorID     string
	InitiatorName   string
	InitiatedAt     int64
	ExpiresAt       int64
	NeedsSuperAdmin bool
	State           State
	SecondID        string
	SecondName      string
	SecondAt        *int64
	SoloDueAt       *int64
	Result          string
}

// RequestInput specifies a new two-person action request.
type RequestInput struct {
	Action                  string
	Target                  string
	Summary                 string
	Reason                  string
	Payload                 map[string]any // NEVER secret values — secret_ref only
	InitiatorID             string
	ClientKind              identity.ClientKind
	SoloConfirmed           bool
	RequireSoloConfirmation bool // when true, solo mode requires SoloConfirmed == true
}

// ConfirmInput specifies a second-person confirmation attempt on a pending request.
type ConfirmInput struct {
	RequestID  string
	ActorID    string
	ClientKind identity.ClientKind
}

// CancelInput specifies cancelling a pending or solo_delayed request.
type CancelInput struct {
	RequestID  string
	ActorID    string
	Reason     string
	ClientKind identity.ClientKind
}

// DeclineInput specifies an eligible second person declining a pending request.
type DeclineInput struct {
	RequestID  string
	ActorID    string
	Reason     string
	ClientKind identity.ClientKind
}

// ListFilter filters List results by request state.
type ListFilter struct {
	States []State
}

// SweepReport summarizes one pass of Manager.Sweep (expired pending requests + matured solo executions).
type SweepReport struct {
	ExpiredIDs      []string
	SoloExecutedIDs []string
	SoloFailedIDs   []string
}

// safePayloadMetadataKeys are explicitly allowed even though their names contain substrings like
// "secret" or "key" (matching internal/audit/redact.go safe metadata rules).
var safePayloadMetadataKeys = map[string]struct{}{
	"secret_ref":      {},
	"secret_set":      {},
	"new_secret_ref":  {},
	"old_secret_ref":  {},
	"public_key":      {},
	"ssh_public_key":  {},
	"host_key_pin":    {},
	"setting_key":     {},
	"idempotency_key": {},
	"recipient_key":   {},
	"target_key":      {},
}

// forbiddenSecretSubstrings reject raw credential fields from ever being persisted in payload_json.
var forbiddenSecretSubstrings = []string{
	"secret",
	"password",
	"passphrase",
	"private_key",
	"api_key",
	"access_token",
	"refresh_token",
	"auth_token",
	"age_identity",
	"keystore",
	"pfx",
}

// ValidatePayloadNoSecrets verifies recursively that payload carries no raw secret fields
// (Dev Plan §3.5.1, AGENTS.md §5: only secret_ref may be stored in two_person_request.payload_json).
func ValidatePayloadNoSecrets(payload map[string]any) error {
	for k, v := range payload {
		lower := strings.ToLower(strings.TrimSpace(k))
		if _, safe := safePayloadMetadataKeys[lower]; !safe {
			for _, bad := range forbiddenSecretSubstrings {
				if strings.Contains(lower, bad) {
					return newError(ErrInvalidArgument, fmt.Sprintf("payload key %q may not store secret material; use secret_ref", k), nil)
				}
			}
		}
		if nested, ok := v.(map[string]any); ok {
			if err := ValidatePayloadNoSecrets(nested); err != nil {
				return err
			}
		}
	}
	return nil
}

type storedPayloadEnvelope struct {
	Summary string         `json:"_summary,omitempty"`
	Reason  string         `json:"_reason,omitempty"`
	Data    map[string]any `json:"data,omitempty"`
}

func isMobileOrH5Client(kind identity.ClientKind) bool {
	switch kind {
	case identity.ClientKindIOS, identity.ClientKindIPadOS, identity.ClientKindAndroid, identity.ClientKindH5:
		return true
	default:
		return false
	}
}
