package policy

import (
	"regexp"
	"strings"
)

// ClassifyOption customizes red-line message classification.
type ClassifyOption func(*classifyConfig)

type classifyConfig struct {
	projectID string
}

// WithProject scopes classification to a project so per-project overrides (such as
// release.project_overrides.<id>.store_publish_red_line, R6) take effect.
func WithProject(projectID string) ClassifyOption {
	return func(c *classifyConfig) {
		c.projectID = projectID
	}
}

// ClassifyRedLine runs all enabled bilingual (EN + ZH) red-line rules in cp against text.
// Matched requests require Chairman approval in Feishu and never show an Approve button in Guild Hall
// (Dev Plan §0.2 item 13, Master Plan Part 14).
func ClassifyRedLine(cp *CompiledPolicy, text string, opts ...ClassifyOption) RedLineResult {
	if cp == nil || strings.TrimSpace(text) == "" {
		return RedLineResult{}
	}
	var cfg classifyConfig
	for _, opt := range opts {
		if opt != nil {
			opt(&cfg)
		}
	}

	storePublishRedLine := cp.StorePublishRedLine(cfg.projectID)
	var matches []RedLineMatch
	for _, rule := range cp.RedLineRules {
		active := rule.Enabled
		if rule.Category == RedLineStorePublish && storePublishRedLine {
			active = true
		}
		if !active {
			continue
		}
		if matchesAnyRegex(rule.ExcludePatterns, text) {
			continue
		}
		for _, p := range rule.Patterns {
			if found := p.Re.FindString(text); found != "" {
				matches = append(matches, RedLineMatch{
					RuleID:        rule.ID,
					Category:      rule.Category,
					Pattern:       p.Raw,
					MatchedText:   found,
					DescriptionEN: rule.DescriptionEN,
					DescriptionZH: rule.DescriptionZH,
				})
				break // one match per rule avoids duplicate hits from synonymous EN/ZH patterns
			}
		}
	}
	if len(matches) == 0 {
		return RedLineResult{}
	}
	highest := matches[0].Category
	for _, m := range matches[1:] {
		if redLinePriority(m.Category) > redLinePriority(highest) {
			highest = m.Category
		}
	}
	return RedLineResult{
		Matched:         true,
		HighestCategory: highest,
		Matches:         matches,
	}
}

// StorePublishRedLine reports whether store publishing is marked as a red line for projectID
// (falling back to the hub-wide release.store_publish_red_line setting, R6).
func (cp *CompiledPolicy) StorePublishRedLine(projectID string) bool {
	if cp == nil {
		return false
	}
	if projectID != "" {
		if ov, ok := cp.ProjectOverride[projectID]; ok && ov.StorePublishRedLine != nil {
			return *ov.StorePublishRedLine
		}
	}
	return cp.Doc.Release.StorePublishRedLine
}

func matchesAnyRegex(list []*regexp.Regexp, text string) bool {
	for _, re := range list {
		if re.MatchString(text) {
			return true
		}
	}
	return false
}

func redLinePriority(cat RedLineCategory) int {
	switch cat {
	case RedLineSecretExfiltration:
		return 60
	case RedLineDestructiveOps:
		return 50
	case RedLineOrgPolicyChange:
		return 40
	case RedLineLegalExternal:
		return 30
	case RedLineBudgetRaise:
		return 20
	case RedLineStorePublish:
		return 10
	default:
		return 0
	}
}
