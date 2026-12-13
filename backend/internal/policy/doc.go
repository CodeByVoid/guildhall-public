// Package policy implements Guild Hall's authorization, red-line, two-person, and nullable-budget
// policy engine (component C7).
//
// Spec: Master Plan Part 8.3–8.7, Part 14, Part 20.0 (R3, R6, R29, R30, R49, R50, R53, R56),
// Part 20 C7; Dev Plan §3.4 `policy`, §3.13, §16.11; ADR 0085.
// Built by WP-021 (core policy engine, YAML schema & versioned reload, red-line classifier,
// nullable budgets, V6-1 role matrix & two-person rules) and extended by WP-180.
//
// Package boundaries (Dev Plan §1):
//   - policy reads `role_grant`, `hub_owner`, `member`, `project_member`, and `policy_version`.
//   - policy NEVER reads `hub_setting` directly; it accepts a SettingsReader port owned by
//     internal/settings.
//   - policy NEVER writes secret values into audit details, errors, or policy YAML.
package policy
