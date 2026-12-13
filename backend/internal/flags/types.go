package flags

import (
	"crypto/sha256"
	"encoding/binary"
	"fmt"
	"regexp"
	"strings"
)

const (
	// EventFlagsChanged is the canonical `me` topic event name (contracts/proto/guildhall/v1/stream.proto).
	EventFlagsChanged = "flags.changed"

	// AuditActionFlagChanged is the canonical audit event name (Master Plan Part 23.18).
	AuditActionFlagChanged = "flag.changed"
)

var reFlagKey = regexp.MustCompile(`^[a-z][a-z0-9._-]{1,63}$`)

// RoleRule enables or disables a flag for members holding Role.
type RoleRule struct {
	Role    string `json:"role"`
	Enabled bool   `json:"enabled"`
}

// Rules defines the Master Plan Part 23.18 flag evaluation rules in strict precedence order:
//  1. MemberOverrides[memberID]
//  2. RoleRules (first matching effective role wins)
//  3. Percentage (0..100, deterministic SHA-256(member_id + flag_key) % 100 < pct)
//  4. Flag.DefaultValue
type Rules struct {
	MemberOverrides map[string]bool `json:"member_overrides,omitempty"`
	RoleRules       []RoleRule      `json:"role_rules,omitempty"`
	Percentage      *int            `json:"percentage,omitempty"`
}

// Validate checks rule invariants (percentage in [0, 100], non-empty role names).
func (r Rules) Validate() error {
	if r.Percentage != nil && (*r.Percentage < 0 || *r.Percentage > 100) {
		return fmt.Errorf("flags: percentage must be in [0, 100], got %d", *r.Percentage)
	}
	for _, rr := range r.RoleRules {
		if strings.TrimSpace(rr.Role) == "" {
			return fmt.Errorf("flags: role_rule role must be non-empty")
		}
	}
	return nil
}

// Flag mirrors one row in the SQLite `flags` table (WP-518).
type Flag struct {
	Key          string `json:"key"`
	Description  string `json:"description"`
	DefaultValue bool   `json:"default_value"`
	Rules        Rules  `json:"rules"`
	Version      int64  `json:"version"`
	UpdatedBy    string `json:"updated_by"`
	UpdatedAtMs  int64  `json:"updated_at_ms"`
}

// ValidateKey validates a canonical lower_snake/dot/dash flag key.
func ValidateKey(key string) error {
	if !reFlagKey.MatchString(strings.TrimSpace(key)) {
		return fmt.Errorf("flags: invalid flag key %q (must match %s)", key, reFlagKey.String())
	}
	return nil
}

// Bucket returns a deterministic integer in [0, 99] computed as
// uint64(SHA-256(memberID + flagKey)[:8]) % 100 (Master Plan Part 23.18).
func Bucket(memberID, flagKey string) int {
	sum := sha256.Sum256([]byte(memberID + flagKey))
	return int(binary.BigEndian.Uint64(sum[:8]) % 100)
}

// Evaluate computes the boolean value of f for memberID holding memberRoles.
// Precedence: member override > role rule > percentage bucketing > default.
func (f Flag) Evaluate(memberID string, memberRoles []string) bool {
	if v, ok := f.Rules.MemberOverrides[memberID]; ok {
		return v
	}
	if len(f.Rules.RoleRules) > 0 && len(memberRoles) > 0 {
		roleSet := make(map[string]bool, len(memberRoles))
		for _, r := range memberRoles {
			roleSet[strings.ToLower(strings.TrimSpace(r))] = true
		}
		for _, rr := range f.Rules.RoleRules {
			if roleSet[strings.ToLower(strings.TrimSpace(rr.Role))] {
				return rr.Enabled
			}
		}
	}
	if f.Rules.Percentage != nil {
		return Bucket(memberID, f.Key) < *f.Rules.Percentage
	}
	return f.DefaultValue
}

// SetFlagInput specifies creating or updating a feature flag.
type SetFlagInput struct {
	Key          string
	Description  string
	DefaultValue bool
	Rules        Rules
	ActorID      string
}

// MemberDiff records one `me:<member_id>` `flags.changed` event emitted after a flag update.
type MemberDiff struct {
	MemberID    string          `json:"member_id"`
	Topic       string          `json:"topic"`
	EventSeq    int64           `json:"event_seq"`
	ChangedKeys map[string]bool `json:"changed_keys"`
	FullFlags   map[string]bool `json:"full_flags"`
}

// UpdateFlagResult is returned by Service.SetFlag and Service.DeleteFlag.
type UpdateFlagResult struct {
	Flag            Flag         `json:"flag"`
	NotifiedMembers []MemberDiff `json:"notified_members,omitempty"`
}
