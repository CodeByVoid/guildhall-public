// Package secretscan implements Guild Hall's secret-scanning engine, .gitleaks.toml
// configuration loader, unified-diff / git worktree scanner, optional gitleaks binary
// adapter, and commit/push refusal diagnostics.
//
// Component: C10 git / secretscan
// Spec: Master Plan Part 23.9 [PROP-A9]; Dev Plan §22 WP-509; contracts/errors.md (secret_detected).
// Built by: WP-509.
package secretscan
