// Package cleanup implements Guild Hall's complete C21 clean-up manager:
//   - Hard-coded never-delete deny list and Delete(path) (the sole recursive remover in guildd).
//   - Clean-up policy parsing, validation, versioning, and disk-class resolution via limits.Caps.
//   - All clean-up levels: post-job, Level 1 (nightly), Level 2 (weekly), Level 3 (emergency),
//     and disk-threshold enforcement (70 / 80 / 85 / 90 / 95%) with hold/stop callbacks.
//   - Domain cleaners: build logs (full -> 2,000+2,000 trimmed -> delete), non-release artifacts,
//     previews, release off-site offload verification, DerivedData & package caches (LRU),
//     simulators, Android AVDs/caches, Homebrew admin LaunchAgent hook, rotated service logs,
//     blob GC with grace period, executor sessions, DB retention sweeps (client_error, prompt text),
//     and worktree / private scratch safety checks (dirty, stash, unpushed, active branch lock).
//   - P18 Storage, archive and backups data queries: run history, largest folders & project usage,
//     unsaved worktrees, retention summary, and audited manual runs.
//   - V6 alert hooks (cleanup_failed, disk_threshold) routed through internal/alerts (WP-182).
//
// Spec: Master Plan 12.4–12.7, Part 20 C21, Part 21.11; Dev Plan §0.2 items 12 & 24, §3.14, §5;
// built by WP-023 and completed by WP-123 (Dev Plan §22).
package cleanup
