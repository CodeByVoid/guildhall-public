// Package restoredrill implements Guild Hall's WP-506 [PROP-A6] monthly automated restore drill:
// first-Sunday scheduler computed dynamically from the configured exclusive window end + 30 min
// (falling back to 05:30 when disabled, with zero hardcoded exclusive-window times in user-visible
// strings), restoring the latest backup set into an injected scratch directory, running SQLite
// `PRAGMA integrity_check`, verifying the audit hash chain (`audit.VerifyDBPath`), counting core
// table rows, producing bilingual weekly report summaries, delegating scratch cleanup to an
// injected CleanupFunc (never calling `os.RemoveAll`), and routing failures via `alerts.Service.Raise`
// (`restore_drill_failed`).
//
// Component: C22 / C20 / C24 monthly restore drill (`restoredrill`)
// Spec: Master Plan Part 23.6 [PROP-A6], Part 20.0 (R12, R22, R32, R37); Dev Plan §22.8 WP-506; ADR 0440.
// Package boundaries (AGENTS.md §4): never calls `os.RemoveAll`, never writes directly to SQLite
// table `alert`, never reads `role_grant` or `hub_setting` directly, and never sends direct Feishu alerts.
package restoredrill
