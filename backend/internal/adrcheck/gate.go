package adrcheck

import (
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"sort"
	"strings"

	"go.yaml.in/yaml/v3"
)

// PRCheckContext is the required commit status name for WP-512 (Master Plan 23.12).
const PRCheckContext = "guildhall/adr-cited"

// ErrADRRequired is returned when a diff touches a must-not-change path without a valid ADR citation.
var ErrADRRequired = errors.New("adr_citation_required")

// ProtectedRule defines a path pattern under Dev Plan §0.2 / §16.10 / §22.1 rule 3 / WP-512.
type ProtectedRule struct {
	Name      string `yaml:"name" json:"name"`
	Pattern   string `yaml:"pattern" json:"pattern"`
	Kind      string `yaml:"kind" json:"kind"` // "prefix" | "exact" | "glob"
	Rationale string `yaml:"rationale" json:"rationale"`
}

// ProtectedMatch records a changed path that matched a ProtectedRule.
type ProtectedMatch struct {
	Path      string `json:"path"`
	RuleName  string `json:"rule_name"`
	Pattern   string `json:"pattern"`
	Rationale string `json:"rationale"`
}

// CheckRequest supplies the changed files and PR/commit metadata for WP-512 evaluation.
type CheckRequest struct {
	ChangedFiles []string
	PRBody       string
	CommitMsgs   []string
	Rules        []ProtectedRule // defaults to DefaultProtectedRules() when empty
	DecisionsDir string          // optional docs/decisions directory for existence validation
	VerifyExists bool            // when true and DecisionsDir != "", cited ADR-NNNN must exist on disk
}

// CheckReport is the structured result of evaluating the WP-512 protected-path ADR gate.
type CheckReport struct {
	OK               bool             `json:"ok"`
	Context          string           `json:"context"`
	ProtectedMatches []ProtectedMatch `json:"protected_matches,omitempty"`
	CitedADRs        []string         `json:"cited_adrs,omitempty"`
	MissingADRs      []string         `json:"missing_adrs,omitempty"`
	Summary          string           `json:"summary"`
	Remediation      string           `json:"remediation,omitempty"`
}

// GateError wraps ErrADRRequired with the full CheckReport and actionable remediation text.
type GateError struct {
	Report *CheckReport
}

func (e *GateError) Error() string {
	if e.Report == nil {
		return ErrADRRequired.Error()
	}
	if e.Report.Remediation != "" {
		return e.Report.Summary + "\n" + e.Report.Remediation
	}
	return e.Report.Summary
}

func (e *GateError) Unwrap() error { return ErrADRRequired }

// DefaultProtectedRules returns the canonical WP-512 must-not-change path rules
// (Dev Plan §22 WP-512, Master Plan Part 23.12, Dev Plan §0.2 & §22.1 rule 3).
func DefaultProtectedRules() []ProtectedRule {
	return []ProtectedRule{
		{
			Name:      "ops-policies",
			Pattern:   "ops/policies/",
			Kind:      "prefix",
			Rationale: "Policy defaults, role rules, and red-line boundaries (Dev Plan §0.2, WP-512)",
		},
		{
			Name:      "cleanup-denylist",
			Pattern:   "internal/cleanup/denylist.go",
			Kind:      "exact",
			Rationale: "Hard-coded clean-up never-delete list (Master Plan 12.7, Dev Plan §0.2 item 12)",
		},
		{
			Name:      "profile-caps",
			Pattern:   "internal/profile/caps.go",
			Kind:      "exact",
			Rationale: "Hub profile caps table and 8 GB baseline memory budget (Master Plan Part 21.5, Dev Plan §0.2 items 16–17)",
		},
		{
			Name:      "profile-table",
			Pattern:   "internal/profile/profile.go",
			Kind:      "exact",
			Rationale: "Hub profile caps and memory limits implementation (Master Plan Part 21.4–21.5, Dev Plan §0.2 items 16–17)",
		},
		{
			Name:      "branch-locks",
			Pattern:   "internal/locks/",
			Kind:      "prefix",
			Rationale: "Branch lock protocol: 60s lease, 15s heartbeat, fencing tokens, boot IDs (Dev Plan §0.2 item 11)",
		},
		{
			Name:      "commit-trailers",
			Pattern:   "internal/git/trailers.go",
			Kind:      "exact",
			Rationale: "Master Plan 9.2 commit attribution trailer keys and validation (Dev Plan §0.2 item 6, §16.10)",
		},
		{
			Name:      "commit-trailer-hooks",
			Pattern:   "internal/git/hooks.go",
			Kind:      "exact",
			Rationale: "Worktree commit attribution hooks enforcing Master Plan 9.2 trailers (Dev Plan §0.2 item 6)",
		},
	}
}

type mustNotChangeFile struct {
	ProtectedPaths []ProtectedRule `yaml:"protected_paths"`
}

// LoadProtectedRulesYAML reads custom must-not-change rules from a YAML file (e.g. ops/must-not-change.yaml).
func LoadProtectedRulesYAML(path string) ([]ProtectedRule, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("adrcheck: read rules %q: %w", path, err)
	}
	var doc mustNotChangeFile
	if err := yaml.Unmarshal(raw, &doc); err != nil {
		return nil, fmt.Errorf("adrcheck: parse rules %q: %w", path, err)
	}
	return doc.ProtectedPaths, nil
}

var (
	reADRCite     = regexp.MustCompile(`(?i)\bADR[-\s]([0-9]{4})\b`)
	reADRFileCite = regexp.MustCompile(`docs/decisions/([0-9]{4})-[a-zA-Z0-9._-]+\.md`)
)

// ExtractADRReferences extracts deduplicated, sorted canonical ADR-NNNN citations from text.
func ExtractADRReferences(texts ...string) []string {
	seen := make(map[string]struct{})
	for _, t := range texts {
		for _, m := range reADRCite.FindAllStringSubmatch(t, -1) {
			if m[1] != "0000" {
				seen["ADR-"+m[1]] = struct{}{}
			}
		}
		for _, m := range reADRFileCite.FindAllStringSubmatch(t, -1) {
			if m[1] != "0000" {
				seen["ADR-"+m[1]] = struct{}{}
			}
		}
	}
	out := make([]string, 0, len(seen))
	for id := range seen {
		out = append(out, id)
	}
	sort.Strings(out)
	return out
}

// Evaluate checks ChangedFiles against protected rules and verifies an ADR-NNNN reference
// is cited (and optionally exists in DecisionsDir) whenever any protected path is modified.
func Evaluate(req CheckRequest) (*CheckReport, error) {
	rules := req.Rules
	if len(rules) == 0 {
		rules = DefaultProtectedRules()
	}

	var matches []ProtectedMatch
	for _, rawPath := range req.ChangedFiles {
		norm := normalizeRepoPath(rawPath)
		if norm == "" {
			continue
		}
		for _, rule := range rules {
			if matchesRule(norm, rule) {
				matches = append(matches, ProtectedMatch{
					Path:      norm,
					RuleName:  rule.Name,
					Pattern:   rule.Pattern,
					Rationale: rule.Rationale,
				})
				break
			}
		}
	}

	sort.Slice(matches, func(i, j int) bool {
		return matches[i].Path < matches[j].Path
	})

	allTexts := make([]string, 0, 1+len(req.CommitMsgs))
	allTexts = append(allTexts, req.PRBody)
	allTexts = append(allTexts, req.CommitMsgs...)
	cited := ExtractADRReferences(allTexts...)

	rep := &CheckReport{
		Context:          PRCheckContext,
		ProtectedMatches: matches,
		CitedADRs:        cited,
	}

	if len(matches) == 0 {
		rep.OK = true
		rep.Summary = "No protected must-not-change paths modified."
		return rep, nil
	}

	if len(cited) == 0 {
		rep.OK = false
		rep.Summary = fmt.Sprintf("Protected path(s) modified without an ADR citation (%d path(s) matched).", len(matches))
		rep.Remediation = formatRemediation(matches, nil)
		return rep, &GateError{Report: rep}
	}

	if req.VerifyExists && strings.TrimSpace(req.DecisionsDir) != "" {
		existing, err := ScanDecisionsDir(req.DecisionsDir)
		if err != nil {
			return nil, err
		}
		existSet := make(map[string]bool, len(existing))
		for _, rec := range existing {
			existSet["ADR-"+rec.ID] = true
		}
		var validCited, missing []string
		for _, c := range cited {
			if existSet[c] {
				validCited = append(validCited, c)
			} else {
				missing = append(missing, c)
			}
		}
		rep.MissingADRs = missing
		if len(validCited) == 0 {
			rep.OK = false
			rep.Summary = fmt.Sprintf("Cited ADR reference(s) do not exist in %s: %s", req.DecisionsDir, strings.Join(missing, ", "))
			rep.Remediation = formatRemediation(matches, missing)
			return rep, &GateError{Report: rep}
		}
	}

	rep.OK = true
	rep.Summary = fmt.Sprintf("Protected path change authorized by %s (%d protected path(s)).",
		strings.Join(cited, ", "), len(matches))
	return rep, nil
}

func normalizeRepoPath(p string) string {
	s := strings.TrimSpace(filepath.ToSlash(p))
	s = strings.TrimPrefix(s, "./")
	s = strings.TrimPrefix(s, "/")
	if s == "" || s == "." {
		return ""
	}
	return path.Clean(s)
}

func matchesRule(normPath string, rule ProtectedRule) bool {
	pat := strings.TrimPrefix(filepath.ToSlash(strings.TrimSpace(rule.Pattern)), "./")
	// Check both full monorepo path (e.g. "backend/internal/locks/locks.go") and
	// backend-relative path (e.g. "internal/locks/locks.go").
	candidates := []string{normPath}
	if trimmed, ok := strings.CutPrefix(normPath, "backend/"); ok {
		candidates = append(candidates, trimmed)
	}

	for _, c := range candidates {
		switch strings.ToLower(strings.TrimSpace(rule.Kind)) {
		case "prefix":
			if strings.HasPrefix(c, pat) || c+"/" == pat {
				return true
			}
		case "glob":
			if ok, err := path.Match(pat, c); err == nil && ok {
				return true
			}
		default: // "exact"
			if c == pat {
				return true
			}
		}
	}
	return false
}

func formatRemediation(matches []ProtectedMatch, missingADRs []string) string {
	var b strings.Builder
	b.WriteString("Touched must-not-change path(s):\n")
	for _, m := range matches {
		fmt.Fprintf(&b, "  - %s (rule: %s — %s)\n", m.Path, m.RuleName, m.Rationale)
	}
	if len(missingADRs) > 0 {
		fmt.Fprintf(&b, "Missing ADR file(s) under docs/decisions/: %s\n", strings.Join(missingADRs, ", "))
	}
	b.WriteString("Action required (Dev Plan §22.1 rule 3, WP-512):\n")
	b.WriteString("  1. Add or reference an ADR in docs/decisions/NNNN-<slug>.md (status `proposed` if changing §0.2/§16.10 until a person edits the Master Plan).\n")
	b.WriteString("  2. Regenerate the index with `scripts/adr-index.sh`.\n")
	b.WriteString("  3. Cite `ADR-NNNN` (e.g. `ADR-0435`) in the PR body or commit message.\n")
	return b.String()
}
