// Package flags implements Guild Hall's WP-518 [PROP-A18] feature flags subsystem:
// SQLite `flags` table (created via idempotent EnsureSchema), deterministic per-member / per-role /
// SHA-256 percentage bucketing evaluation, `WelcomeFlags` snapshot delivery for stream `Welcome`
// frames and `MeService.GetFeatureFlags`, and transactional `flags.changed` diff events published
// on each affected member's `me:<member_id>` stream topic.
//
// Component: C1 / C2 / C27 feature flags (`flags`)
// Spec: Master Plan Part 23.18 [PROP-A18], Part 20.0 (R16); Dev Plan §22.8 WP-518;
// contracts/proto/guildhall/v1/stream.proto (`Welcome.feature_flags`, `FlagsChanged`),
// contracts/proto/guildhall/v1/me.proto (`GetFeatureFlags`); ADR 0440.
// Package boundaries (AGENTS.md §4): resolves member roles strictly via *policy.Engine (never reads
// SQLite table `role_grant` directly), never writes to `alert`, never reads `hub_setting` directly,
// and never calls `os.RemoveAll`.
package flags
