package policy

import (
	"bytes"
	"crypto/sha256"
	_ "embed"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"reflect"
	"regexp"
	"sort"
	"strings"
	"time"

	"go.yaml.in/yaml/v3"

	"github.com/CodeByVoid/guildhall/backend/internal/identity"
)

//go:embed default_policy.yaml
var defaultPolicyYAML []byte

// DefaultFileName is the canonical filename tracked in table policy_version.
const DefaultFileName = "default.yaml"

// DefaultPolicyYAML returns a copy of the shipped default policy YAML (matching ops/policies/default.yaml).
func DefaultPolicyYAML() []byte {
	return append([]byte(nil), defaultPolicyYAML...)
}

// Bounds fixed by Dev Plan §3.13, R38, R39, and ADR 0085.
const (
	MinDiagnosticsRetentionDays = 7
	MaxDiagnosticsRetentionDays = 365
	MinPromptRetentionDays      = 30
	MaxPromptRetentionDays      = 730
)

// Hard-forbidden permissions that no policy YAML or role definition may ever grant (Master Plan 8.6).
var hardForbiddenPermissions = map[string]struct{}{
	"private.read_others":     {},
	"audit.disable":           {},
	"audit.delete":            {},
	"two_person.self_confirm": {},
}

// Owner-only permissions reserved exclusively for the hub_owner designation (Master Plan 8.5, R29).
var ownerOnlyPermissions = map[string]struct{}{
	"ownership.transfer": {},
	"breakglass":         {},
}

var ruleNamePattern = regexp.MustCompile(`^[a-z][a-z0-9_]*$`)

// Document is the strict YAML schema for ops/policies/default.yaml (and live guildhall-ops/policies/).
type Document struct {
	SchemaVersion int                            `yaml:"schema_version"`
	Settings      SettingsYAML                   `yaml:"settings"`
	Release       ReleaseYAML                    `yaml:"release"`
	TwoPerson     TwoPersonYAML                  `yaml:"two_person"`
	Roles         map[string]RolePolicyYAML      `yaml:"roles"`
	DataClasses   map[string]DataClassPolicyYAML `yaml:"data_classes"`
	Autonomy      map[string]AutonomyPolicyYAML  `yaml:"autonomy"`
	RedLines      []RedLineRuleYAML              `yaml:"red_lines"`
	Rules         []CustomRuleYAML               `yaml:"rules"`
}

// SettingsYAML holds typed v6 defaults (R38, R39, R49).
type SettingsYAML struct {
	Turn        TurnSettingsYAML        `yaml:"turn"`
	Diagnostics DiagnosticsSettingsYAML `yaml:"diagnostics"`
	Privacy     PrivacySettingsYAML     `yaml:"privacy"`
}

// TurnSettingsYAML holds turn.* defaults.
type TurnSettingsYAML struct {
	Queue TurnQueueSettingsYAML `yaml:"queue"`
}

// TurnQueueSettingsYAML holds turn.queue.* defaults (R49).
type TurnQueueSettingsYAML struct {
	MergeSameSender bool `yaml:"merge_same_sender"`
}

// DiagnosticsSettingsYAML holds diagnostics.* defaults (R39).
type DiagnosticsSettingsYAML struct {
	CrashReportsEnabled bool `yaml:"crash_reports_enabled"`
	RetentionDays       int  `yaml:"retention_days"`
}

// PrivacySettingsYAML holds privacy.* defaults (R38).
type PrivacySettingsYAML struct {
	PromptRetentionDays int  `yaml:"prompt_retention_days"`
	ActiveTimeEnabled   bool `yaml:"active_time_enabled"`
}

// ReleaseYAML configures release/upload sign-off and per-project overrides (R6).
type ReleaseYAML struct {
	SignoffTTL          string                         `yaml:"signoff_ttl"`
	StorePublishRedLine bool                           `yaml:"store_publish_red_line"`
	ProjectOverrides    map[string]ProjectOverrideYAML `yaml:"project_overrides,omitempty"`
}

// ProjectOverrideYAML overrides release/autonomy/data-class controls for one project_id.
type ProjectOverrideYAML struct {
	StorePublishRedLine *bool    `yaml:"store_publish_red_line,omitempty"`
	MaxAutonomy         string   `yaml:"max_autonomy,omitempty"`
	AllowedDataClasses  []string `yaml:"allowed_data_classes,omitempty"`
}

// TwoPersonYAML configures R30 two-person actions and solo-mode delay.
type TwoPersonYAML struct {
	TTL       string                         `yaml:"ttl"`
	SoloDelay string                         `yaml:"solo_delay"`
	Actions   map[string]TwoPersonActionYAML `yaml:"actions"`
}

// TwoPersonActionYAML configures one action in two_person.actions.
type TwoPersonActionYAML struct {
	InitiatorRoles     []string `yaml:"initiator_roles"`
	OwnerOnlyInitiator bool     `yaml:"owner_only_initiator,omitempty"`
	SecondRule         string   `yaml:"second_rule"`
	NeedsSuperAdmin    bool     `yaml:"needs_super_admin"`
	SoloFallback       bool     `yaml:"solo_fallback"`
}

// RolePolicyYAML defines one V6-1 role's scope kinds, includes chain, and direct permissions.
type RolePolicyYAML struct {
	ScopeKinds  []string `yaml:"scope_kinds"`
	Includes    []string `yaml:"includes"`
	Permissions []string `yaml:"permissions"`
}

// DataClassPolicyYAML defines vendor egress rules for one DataClass (Q4).
type DataClassPolicyYAML struct {
	AllowExternalVendors bool     `yaml:"allow_external_vendors"`
	AllowedVendors       []string `yaml:"allowed_vendors"`
}

// AutonomyPolicyYAML defines role & approval requirements for one autonomy level (L0..L3).
type AutonomyPolicyYAML struct {
	MinRole              string `yaml:"min_role"`
	RequiresApprovalRole string `yaml:"requires_approval_role,omitempty"`
	RedLineCategory      string `yaml:"red_line_category,omitempty"`
}

// RedLineRuleYAML defines one bilingual message-text classifier rule (Master Plan Part 14).
type RedLineRuleYAML struct {
	ID              string   `yaml:"id"`
	Category        string   `yaml:"category"`
	Enabled         bool     `yaml:"enabled"`
	DescriptionEN   string   `yaml:"description_en"`
	DescriptionZH   string   `yaml:"description_zh"`
	Patterns        []string `yaml:"patterns"`
	ExcludePatterns []string `yaml:"exclude_patterns,omitempty"`
}

// CustomRuleYAML defines an explicit named rule evaluated at C7 step 5 (denials emit policy:<name>).
type CustomRuleYAML struct {
	Name            string   `yaml:"name"`
	Effect          string   `yaml:"effect"`
	Actions         []string `yaml:"actions,omitempty"`
	Roles           []string `yaml:"roles,omitempty"`
	Projects        []string `yaml:"projects,omitempty"`
	DataClasses     []string `yaml:"data_classes,omitempty"`
	AutonomyLevels  []string `yaml:"autonomy_levels,omitempty"`
	HubProfiles     []string `yaml:"hub_profiles,omitempty"`
	RedLineCategory string   `yaml:"red_line_category,omitempty"`
	Reason          string   `yaml:"reason,omitempty"`
}

// CompiledPolicy is an immutable, pre-indexed policy snapshot swapped lock-free on reload (C7).
type CompiledPolicy struct {
	Doc             Document
	RawYAML         []byte
	SHA256          string
	SignoffTTL      time.Duration
	TwoPersonTTL    time.Duration
	SoloDelay       time.Duration
	TwoPersonRules  map[string]TwoPersonRule
	RoleDefs        map[Role]compiledRole
	RedLineRules    []compiledRedLineRule
	CustomRules     []CustomRuleYAML
	DataClassRules  map[DataClass]compiledDataClass
	AutonomyRules   map[AutonomyLevel]compiledAutonomy
	ProjectOverride map[string]compiledProjectOverride
}

type compiledRole struct {
	Role        Role
	ScopeKinds  map[string]struct{}
	Includes    []Role
	Permissions map[string]permGrantSpec
}

type permGrantSpec struct {
	Permission string
	Mode       string // "" (full allow), "read_only", "metadata_only", "project", "feishu_only", "two_person", "per_rule"
}

type compiledRedLineRule struct {
	ID              string
	Category        RedLineCategory
	Enabled         bool
	DescriptionEN   string
	DescriptionZH   string
	Patterns        []compiledPattern
	ExcludePatterns []*regexp.Regexp
}

type compiledPattern struct {
	Raw string
	Re  *regexp.Regexp
}

type compiledDataClass struct {
	AllowExternalVendors bool
	AllowAllVendors      bool
	AllowedVendors       map[string]struct{}
}

type compiledAutonomy struct {
	MinRole              Role
	RequiresApprovalRole Role
	RedLineCategory      RedLineCategory
}

type compiledProjectOverride struct {
	StorePublishRedLine *bool
	MaxAutonomy         AutonomyLevel
	AllowedDataClasses  map[DataClass]struct{}
}

// LoadFile reads, parses, validates, and compiles a policy YAML file from disk.
func LoadFile(path string) (*CompiledPolicy, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("policy: read %s: %w", path, err)
	}
	cp, err := ParseAndCompile(data)
	if err != nil {
		return nil, fmt.Errorf("policy: %s: %w", path, err)
	}
	return cp, nil
}

// ParseAndCompile strictly decodes YAML (rejecting unknown keys), validates every section and hard
// rule invariant, and compiles regexes and lookup tables into an immutable CompiledPolicy.
func ParseAndCompile(data []byte) (*CompiledPolicy, error) {
	if len(bytes.TrimSpace(data)) == 0 {
		return nil, SettingInvalidError("yaml", "policy YAML must not be empty", nil)
	}
	var doc Document
	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(true)
	if err := dec.Decode(&doc); err != nil {
		if errors.Is(err, io.EOF) {
			return nil, SettingInvalidError("yaml", "policy YAML must not be empty", err)
		}
		return nil, SettingInvalidError("yaml", fmt.Sprintf("parse policy YAML: %v", err), err)
	}
	// Reject trailing multi-document streams so a single YAML document is unambiguous.
	var extra any
	if err := dec.Decode(&extra); err != io.EOF {
		return nil, SettingInvalidError("yaml", "policy YAML must contain exactly one document", err)
	}
	return Compile(doc, data)
}

// Compile validates doc and produces an immutable CompiledPolicy.
func Compile(doc Document, raw []byte) (*CompiledPolicy, error) {
	if doc.SchemaVersion != 1 {
		return nil, SettingInvalidError("schema_version", fmt.Sprintf("unsupported schema_version %d (want 1)", doc.SchemaVersion), nil)
	}

	// Validate typed settings bounds (Dev Plan §3.13, R38, R39).
	if doc.Settings.Diagnostics.RetentionDays < MinDiagnosticsRetentionDays ||
		doc.Settings.Diagnostics.RetentionDays > MaxDiagnosticsRetentionDays {
		return nil, SettingInvalidError("diagnostics.retention_days",
			fmt.Sprintf("diagnostics.retention_days must be between %d and %d, got %d",
				MinDiagnosticsRetentionDays, MaxDiagnosticsRetentionDays, doc.Settings.Diagnostics.RetentionDays), nil)
	}
	if doc.Settings.Privacy.PromptRetentionDays < MinPromptRetentionDays ||
		doc.Settings.Privacy.PromptRetentionDays > MaxPromptRetentionDays {
		return nil, SettingInvalidError("privacy.prompt_retention_days",
			fmt.Sprintf("privacy.prompt_retention_days must be between %d and %d, got %d",
				MinPromptRetentionDays, MaxPromptRetentionDays, doc.Settings.Privacy.PromptRetentionDays), nil)
	}

	// Validate release section.
	signoffTTL, err := parsePositiveDuration("release.signoff_ttl", doc.Release.SignoffTTL)
	if err != nil {
		return nil, err
	}
	projOverrides := make(map[string]compiledProjectOverride, len(doc.Release.ProjectOverrides))
	for pid, ov := range doc.Release.ProjectOverrides {
		if strings.TrimSpace(pid) == "" {
			return nil, SettingInvalidError("release.project_overrides", "project override key must not be empty", nil)
		}
		co := compiledProjectOverride{StorePublishRedLine: ov.StorePublishRedLine}
		if ov.MaxAutonomy != "" {
			lvl := AutonomyLevel(ov.MaxAutonomy)
			if !ValidAutonomyLevel(lvl) {
				return nil, SettingInvalidError("release.project_overrides", fmt.Sprintf("project %q has invalid max_autonomy %q", pid, ov.MaxAutonomy), nil)
			}
			co.MaxAutonomy = lvl
		}
		if len(ov.AllowedDataClasses) > 0 {
			co.AllowedDataClasses = make(map[DataClass]struct{}, len(ov.AllowedDataClasses))
			for _, rawDC := range ov.AllowedDataClasses {
				dc := DataClass(rawDC)
				if !ValidDataClass(dc) {
					return nil, SettingInvalidError("release.project_overrides", fmt.Sprintf("project %q has invalid data_class %q", pid, rawDC), nil)
				}
				if dc == DataClassRestricted {
					return nil, newError(ErrHardRuleImmutable, fmt.Sprintf("project %q cannot allow restricted data class", pid), nil)
				}
				co.AllowedDataClasses[dc] = struct{}{}
			}
		}
		projOverrides[pid] = co
	}

	// Validate two-person section (R30).
	tpTTL, err := parsePositiveDuration("two_person.ttl", doc.TwoPerson.TTL)
	if err != nil {
		return nil, err
	}
	soloDelay, err := parsePositiveDuration("two_person.solo_delay", doc.TwoPerson.SoloDelay)
	if err != nil {
		return nil, err
	}
	if len(doc.TwoPerson.Actions) == 0 {
		return nil, SettingInvalidError("two_person.actions", "two_person.actions must not be empty", nil)
	}
	tpRules := make(map[string]TwoPersonRule, len(doc.TwoPerson.Actions))
	for action, cfg := range doc.TwoPerson.Actions {
		if !ruleNamePattern.MatchString(action) {
			return nil, SettingInvalidError("two_person.actions", fmt.Sprintf("invalid two-person action name %q", action), nil)
		}
		sr := SecondPersonRule(cfg.SecondRule)
		if !ValidSecondPersonRule(sr) {
			return nil, SettingInvalidError("two_person.actions", fmt.Sprintf("action %q has invalid second_rule %q", action, cfg.SecondRule), nil)
		}
		if action == TwoPersonOwnershipTransfer && cfg.SoloFallback {
			return nil, newError(ErrHardRuleImmutable, "ownership_transfer cannot enable solo_fallback", nil)
		}
		if len(cfg.InitiatorRoles) == 0 {
			return nil, SettingInvalidError("two_person.actions", fmt.Sprintf("action %q must specify initiator_roles", action), nil)
		}
		roles := make([]Role, 0, len(cfg.InitiatorRoles))
		for _, rs := range cfg.InitiatorRoles {
			r := Role(rs)
			if !identity.ValidRole(r) {
				return nil, SettingInvalidError("two_person.actions", fmt.Sprintf("action %q references unknown role %q", action, rs), nil)
			}
			roles = append(roles, r)
		}
		tpRules[action] = TwoPersonRule{
			Action:             action,
			InitiatorRoles:     roles,
			OwnerOnlyInitiator: cfg.OwnerOnlyInitiator,
			SecondRule:         sr,
			NeedsSuperAdmin:    cfg.NeedsSuperAdmin,
			SoloFallback:       cfg.SoloFallback,
			TTL:                tpTTL,
			SoloDelay:          soloDelay,
		}
	}

	// Validate roles section (all 9 V6-1 roles, no "owner" role, no hard-forbidden permissions, acyclic includes).
	if len(doc.Roles) == 0 {
		return nil, SettingInvalidError("roles", "roles section must not be empty", nil)
	}
	roleDefs := make(map[Role]compiledRole, len(doc.Roles))
	for roleName, rcfg := range doc.Roles {
		if roleName == "owner" {
			return nil, newError(ErrHardRuleImmutable, "owner is a hub_owner designation and cannot be defined as a role (R3, R29)", nil)
		}
		r := Role(roleName)
		if !identity.ValidRole(r) {
			return nil, SettingInvalidError("roles", fmt.Sprintf("unknown role %q", roleName), nil)
		}
		if len(rcfg.ScopeKinds) == 0 {
			return nil, SettingInvalidError("roles", fmt.Sprintf("role %q must define scope_kinds", roleName), nil)
		}
		scopeKinds := make(map[string]struct{}, len(rcfg.ScopeKinds))
		for _, sk := range rcfg.ScopeKinds {
			switch sk {
			case "all", "project", "department":
				scopeKinds[sk] = struct{}{}
			default:
				return nil, SettingInvalidError("roles", fmt.Sprintf("role %q has invalid scope_kind %q", roleName, sk), nil)
			}
		}
		includes := make([]Role, 0, len(rcfg.Includes))
		for _, inc := range rcfg.Includes {
			ir := Role(inc)
			if !identity.ValidRole(ir) {
				return nil, SettingInvalidError("roles", fmt.Sprintf("role %q includes unknown role %q", roleName, inc), nil)
			}
			if ir == r {
				return nil, SettingInvalidError("roles", fmt.Sprintf("role %q cannot include itself", roleName), nil)
			}
			includes = append(includes, ir)
		}
		perms := make(map[string]permGrantSpec, len(rcfg.Permissions))
		for _, rawPerm := range rcfg.Permissions {
			spec, err := parsePermSpec(rawPerm)
			if err != nil {
				return nil, SettingInvalidError("roles", fmt.Sprintf("role %q: %v", roleName, err), err)
			}
			if _, forbidden := hardForbiddenPermissions[spec.Permission]; forbidden {
				return nil, newError(ErrHardRuleImmutable, fmt.Sprintf("role %q cannot grant hard-forbidden permission %q", roleName, spec.Permission), nil)
			}
			if _, ownerOnly := ownerOnlyPermissions[spec.Permission]; ownerOnly {
				return nil, newError(ErrHardRuleImmutable, fmt.Sprintf("role %q cannot grant owner-only permission %q", roleName, spec.Permission), nil)
			}
			perms[spec.Permission] = spec
		}
		roleDefs[r] = compiledRole{
			Role:        r,
			ScopeKinds:  scopeKinds,
			Includes:    includes,
			Permissions: perms,
		}
	}
	if err := detectRoleCycles(roleDefs); err != nil {
		return nil, err
	}

	// Validate data_classes (Q4; restricted MUST never allow external vendors).
	dataClasses := make(map[DataClass]compiledDataClass, len(doc.DataClasses))
	for k, cfg := range doc.DataClasses {
		dc := DataClass(k)
		if !ValidDataClass(dc) {
			return nil, SettingInvalidError("data_classes", fmt.Sprintf("unknown data_class %q", k), nil)
		}
		if dc == DataClassRestricted && (cfg.AllowExternalVendors || len(cfg.AllowedVendors) > 0) {
			return nil, newError(ErrHardRuleImmutable, "data_class restricted can never allow external vendors", nil)
		}
		cdc := compiledDataClass{
			AllowExternalVendors: cfg.AllowExternalVendors,
			AllowedVendors:       make(map[string]struct{}, len(cfg.AllowedVendors)),
		}
		for _, v := range cfg.AllowedVendors {
			v = strings.ToLower(strings.TrimSpace(v))
			if v == "*" {
				cdc.AllowAllVendors = true
			} else if v != "" {
				cdc.AllowedVendors[v] = struct{}{}
			}
		}
		dataClasses[dc] = cdc
	}

	// Validate autonomy levels (L0..L3).
	autonomyRules := make(map[AutonomyLevel]compiledAutonomy, len(doc.Autonomy))
	for k, cfg := range doc.Autonomy {
		lvl := AutonomyLevel(k)
		if !ValidAutonomyLevel(lvl) {
			return nil, SettingInvalidError("autonomy", fmt.Sprintf("unknown autonomy level %q", k), nil)
		}
		ca := compiledAutonomy{}
		if cfg.MinRole != "" {
			r := Role(cfg.MinRole)
			if !identity.ValidRole(r) {
				return nil, SettingInvalidError("autonomy", fmt.Sprintf("autonomy %q has unknown min_role %q", k, cfg.MinRole), nil)
			}
			ca.MinRole = r
		}
		if cfg.RequiresApprovalRole != "" {
			r := Role(cfg.RequiresApprovalRole)
			if !identity.ValidRole(r) {
				return nil, SettingInvalidError("autonomy", fmt.Sprintf("autonomy %q has unknown requires_approval_role %q", k, cfg.RequiresApprovalRole), nil)
			}
			ca.RequiresApprovalRole = r
		}
		if cfg.RedLineCategory != "" {
			cat := RedLineCategory(cfg.RedLineCategory)
			if !ValidRedLineCategory(cat) {
				return nil, SettingInvalidError("autonomy", fmt.Sprintf("autonomy %q has unknown red_line_category %q", k, cfg.RedLineCategory), nil)
			}
			ca.RedLineCategory = cat
		}
		autonomyRules[lvl] = ca
	}

	// Compile red-line classifier rules eagerly so invalid regexes fail validation before swap.
	seenRedLineIDs := make(map[string]struct{}, len(doc.RedLines))
	compiledRedLines := make([]compiledRedLineRule, 0, len(doc.RedLines))
	for _, rl := range doc.RedLines {
		if !ruleNamePattern.MatchString(rl.ID) {
			return nil, SettingInvalidError("red_lines", fmt.Sprintf("invalid red-line rule id %q (must be lower_snake)", rl.ID), nil)
		}
		if _, dup := seenRedLineIDs[rl.ID]; dup {
			return nil, SettingInvalidError("red_lines", fmt.Sprintf("duplicate red-line rule id %q", rl.ID), nil)
		}
		seenRedLineIDs[rl.ID] = struct{}{}
		cat := RedLineCategory(rl.Category)
		if !ValidRedLineCategory(cat) {
			return nil, SettingInvalidError("red_lines", fmt.Sprintf("red-line rule %q has invalid category %q", rl.ID, rl.Category), nil)
		}
		if len(rl.Patterns) == 0 {
			return nil, SettingInvalidError("red_lines", fmt.Sprintf("red-line rule %q must define at least one pattern", rl.ID), nil)
		}
		pats := make([]compiledPattern, 0, len(rl.Patterns))
		for _, p := range rl.Patterns {
			if strings.TrimSpace(p) == "" {
				return nil, SettingInvalidError("red_lines", fmt.Sprintf("red-line rule %q has empty pattern", rl.ID), nil)
			}
			re, err := regexp.Compile(p)
			if err != nil {
				return nil, SettingInvalidError("red_lines", fmt.Sprintf("red-line rule %q invalid regex %q: %v", rl.ID, p, err), err)
			}
			pats = append(pats, compiledPattern{Raw: p, Re: re})
		}
		excl := make([]*regexp.Regexp, 0, len(rl.ExcludePatterns))
		for _, ep := range rl.ExcludePatterns {
			re, err := regexp.Compile(ep)
			if err != nil {
				return nil, SettingInvalidError("red_lines", fmt.Sprintf("red-line rule %q invalid exclude_pattern %q: %v", rl.ID, ep, err), err)
			}
			excl = append(excl, re)
		}
		compiledRedLines = append(compiledRedLines, compiledRedLineRule{
			ID:              rl.ID,
			Category:        cat,
			Enabled:         rl.Enabled,
			DescriptionEN:   rl.DescriptionEN,
			DescriptionZH:   rl.DescriptionZH,
			Patterns:        pats,
			ExcludePatterns: excl,
		})
	}

	// Validate custom rules.
	seenRuleNames := make(map[string]struct{}, len(doc.Rules))
	for _, cr := range doc.Rules {
		if !ruleNamePattern.MatchString(cr.Name) {
			return nil, SettingInvalidError("rules", fmt.Sprintf("invalid custom rule name %q (must be lower_snake)", cr.Name), nil)
		}
		if _, dup := seenRuleNames[cr.Name]; dup {
			return nil, SettingInvalidError("rules", fmt.Sprintf("duplicate custom rule name %q", cr.Name), nil)
		}
		seenRuleNames[cr.Name] = struct{}{}
		eff := Effect(cr.Effect)
		switch eff {
		case EffectAllow, EffectDeny, EffectRequireApproval, EffectRequireCard, EffectRequireTwoPerson:
		default:
			return nil, SettingInvalidError("rules", fmt.Sprintf("custom rule %q has invalid effect %q", cr.Name, cr.Effect), nil)
		}
		for _, act := range cr.Actions {
			if eff == EffectAllow {
				if _, forbidden := hardForbiddenPermissions[act]; forbidden {
					return nil, newError(ErrHardRuleImmutable, fmt.Sprintf("custom rule %q cannot allow hard-forbidden action %q", cr.Name, act), nil)
				}
				if _, ownerOnly := ownerOnlyPermissions[act]; ownerOnly {
					return nil, newError(ErrHardRuleImmutable, fmt.Sprintf("custom rule %q cannot allow owner-only action %q", cr.Name, act), nil)
				}
			}
		}
		for _, rs := range cr.Roles {
			if !identity.ValidRole(Role(rs)) {
				return nil, SettingInvalidError("rules", fmt.Sprintf("custom rule %q references unknown role %q", cr.Name, rs), nil)
			}
		}
		for _, dcs := range cr.DataClasses {
			if !ValidDataClass(DataClass(dcs)) {
				return nil, SettingInvalidError("rules", fmt.Sprintf("custom rule %q references unknown data_class %q", cr.Name, dcs), nil)
			}
		}
		for _, al := range cr.AutonomyLevels {
			if !ValidAutonomyLevel(AutonomyLevel(al)) {
				return nil, SettingInvalidError("rules", fmt.Sprintf("custom rule %q references unknown autonomy_level %q", cr.Name, al), nil)
			}
		}
		if cr.RedLineCategory != "" && !ValidRedLineCategory(RedLineCategory(cr.RedLineCategory)) {
			return nil, SettingInvalidError("rules", fmt.Sprintf("custom rule %q references unknown red_line_category %q", cr.Name, cr.RedLineCategory), nil)
		}
	}

	rawCopy := append([]byte(nil), raw...)
	if len(rawCopy) == 0 {
		var err error
		rawCopy, err = yaml.Marshal(doc)
		if err != nil {
			return nil, fmt.Errorf("policy: marshal document: %w", err)
		}
	}
	sum := sha256.Sum256(rawCopy)

	return &CompiledPolicy{
		Doc:             doc,
		RawYAML:         rawCopy,
		SHA256:          hex.EncodeToString(sum[:]),
		SignoffTTL:      signoffTTL,
		TwoPersonTTL:    tpTTL,
		SoloDelay:       soloDelay,
		TwoPersonRules:  tpRules,
		RoleDefs:        roleDefs,
		RedLineRules:    compiledRedLines,
		CustomRules:     append([]CustomRuleYAML(nil), doc.Rules...),
		DataClassRules:  dataClasses,
		AutonomyRules:   autonomyRules,
		ProjectOverride: projOverrides,
	}, nil
}

func parsePositiveDuration(field, raw string) (time.Duration, error) {
	if strings.TrimSpace(raw) == "" {
		return 0, SettingInvalidError(field, fmt.Sprintf("%s must not be empty", field), nil)
	}
	d, err := time.ParseDuration(raw)
	if err != nil || d <= 0 {
		return 0, SettingInvalidError(field, fmt.Sprintf("%s must be a positive duration, got %q", field, raw), err)
	}
	return d, nil
}

func parsePermSpec(raw string) (permGrantSpec, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return permGrantSpec{}, errors.New("empty permission entry")
	}
	perm, mode, hasColon := strings.Cut(raw, ":")
	perm = strings.TrimSpace(perm)
	mode = strings.TrimSpace(mode)
	if perm == "" {
		return permGrantSpec{}, fmt.Errorf("invalid permission %q", raw)
	}
	if hasColon {
		switch mode {
		case "read_only", "metadata_only", "project", "feishu_only", "two_person", "per_rule":
		default:
			return permGrantSpec{}, fmt.Errorf("unknown permission qualifier %q in %q", mode, raw)
		}
	}
	return permGrantSpec{Permission: perm, Mode: mode}, nil
}

func detectRoleCycles(defs map[Role]compiledRole) error {
	const (
		unvisited = 0
		visiting  = 1
		visited   = 2
	)
	state := make(map[Role]int, len(defs))
	var visit func(r Role) error
	visit = func(r Role) error {
		switch state[r] {
		case visiting:
			return SettingInvalidError("roles", fmt.Sprintf("role includes cycle detected involving %q", r), nil)
		case visited:
			return nil
		}
		state[r] = visiting
		if def, ok := defs[r]; ok {
			for _, inc := range def.Includes {
				if err := visit(inc); err != nil {
					return err
				}
			}
		}
		state[r] = visited
		return nil
	}
	roles := make([]Role, 0, len(defs))
	for r := range defs {
		roles = append(roles, r)
	}
	sort.Slice(roles, func(i, j int) bool { return roles[i] < roles[j] })
	for _, r := range roles {
		if err := visit(r); err != nil {
			return err
		}
	}
	return nil
}

// DocumentDiff records changed top-level fields between two policy Documents for policy.updated audits.
type DocumentDiff struct {
	ChangedSections []string       `json:"changed_sections"`
	SettingsChanges map[string]any `json:"settings_changes,omitempty"`
}

// ComputeDiff compares oldDoc and newDoc and produces a structured, secret-free audit diff.
func ComputeDiff(oldDoc, newDoc Document) DocumentDiff {
	var changed []string
	settingsChanges := make(map[string]any)

	if oldDoc.Settings.Turn.Queue.MergeSameSender != newDoc.Settings.Turn.Queue.MergeSameSender {
		settingsChanges["turn.queue.merge_same_sender"] = map[string]any{
			"old": oldDoc.Settings.Turn.Queue.MergeSameSender,
			"new": newDoc.Settings.Turn.Queue.MergeSameSender,
		}
	}
	if oldDoc.Settings.Diagnostics.CrashReportsEnabled != newDoc.Settings.Diagnostics.CrashReportsEnabled {
		settingsChanges["diagnostics.crash_reports.enabled"] = map[string]any{
			"old": oldDoc.Settings.Diagnostics.CrashReportsEnabled,
			"new": newDoc.Settings.Diagnostics.CrashReportsEnabled,
		}
	}
	if oldDoc.Settings.Diagnostics.RetentionDays != newDoc.Settings.Diagnostics.RetentionDays {
		settingsChanges["diagnostics.retention_days"] = map[string]any{
			"old": oldDoc.Settings.Diagnostics.RetentionDays,
			"new": newDoc.Settings.Diagnostics.RetentionDays,
		}
	}
	if oldDoc.Settings.Privacy.PromptRetentionDays != newDoc.Settings.Privacy.PromptRetentionDays {
		settingsChanges["privacy.prompt_retention_days"] = map[string]any{
			"old": oldDoc.Settings.Privacy.PromptRetentionDays,
			"new": newDoc.Settings.Privacy.PromptRetentionDays,
		}
	}
	if oldDoc.Settings.Privacy.ActiveTimeEnabled != newDoc.Settings.Privacy.ActiveTimeEnabled {
		settingsChanges["privacy.active_time.enabled"] = map[string]any{
			"old": oldDoc.Settings.Privacy.ActiveTimeEnabled,
			"new": newDoc.Settings.Privacy.ActiveTimeEnabled,
		}
	}
	if len(settingsChanges) > 0 {
		changed = append(changed, "settings")
	}
	if !reflect.DeepEqual(oldDoc.Release, newDoc.Release) {
		changed = append(changed, "release")
	}
	if !reflect.DeepEqual(oldDoc.TwoPerson, newDoc.TwoPerson) {
		changed = append(changed, "two_person")
	}
	if !reflect.DeepEqual(oldDoc.Roles, newDoc.Roles) {
		changed = append(changed, "roles")
	}
	if !reflect.DeepEqual(oldDoc.DataClasses, newDoc.DataClasses) {
		changed = append(changed, "data_classes")
	}
	if !reflect.DeepEqual(oldDoc.Autonomy, newDoc.Autonomy) {
		changed = append(changed, "autonomy")
	}
	if !reflect.DeepEqual(oldDoc.RedLines, newDoc.RedLines) {
		changed = append(changed, "red_lines")
	}
	if !reflect.DeepEqual(oldDoc.Rules, newDoc.Rules) {
		changed = append(changed, "rules")
	}
	return DocumentDiff{
		ChangedSections: changed,
		SettingsChanges: settingsChanges,
	}
}
