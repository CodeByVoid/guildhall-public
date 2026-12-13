// Package releasecut implements Guild Hall's WP-501 [PROP-A1] release and versioning standard:
// release channels (dev, staging, prod) mapped to store tracks, `guildctl release cut <app> <version>`
// backend orchestration enforcing a single shared marketing version across all platforms in
// `registry/apps/<app>.yaml`, verifying V6 developer accounts are `confirmed`, issuing monotonically
// increasing hub build numbers from `build_counters`, tagging `v<version>`, submitting one `release`
// job per platform, and building the bilingual Feishu release checklist card.
//
// Component: C17 / C12 / C34 release cutting (`releasecut`)
// Spec: Master Plan Part 23.1 [PROP-A1], Part 22 (versioning, environments, build numbers),
// Part 20.0 (R1, R22, R24, R44); Dev Plan §22.8 WP-501; ADR 0440.
// Package boundaries (AGENTS.md §4): never writes to SQLite table `alert`, never reads `role_grant`
// or `hub_setting` directly, never calls `os.RemoveAll`, and never sends direct Feishu alert cards.
package releasecut
