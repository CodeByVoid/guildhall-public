// Package archive implements Guild Hall's per-project stage archive engine:
// canonical project stages, required documents and lead waivers, deterministic
// SHA-256-verified snapshot tarballs, forever-retained bare Git archive
// repositories (`$GH/archive/<project>.git`), V6 Git archive remote push
// integration (via internal/archive/remote and internal/outbox), scrubbed
// Feishu Doc exports via outbox, P6 release-notes reporter drafts with
// mandatory human edit/confirmation, and Connect ArchiveService RPCs.
//
// Spec: Master Plan 4.8, 7.14, 11.7, 16.2, Part 20 C22 (Q18, Q19, R40, D2);
// Dev Plan §2.3, §3.4 `archive`, §22 WP-301; contracts/proto/guildhall/v1/archive.proto.
//
// Invariants:
//   - Q18 forever retention: stage archives live under `$GH/archive/<project>.git`
//     (hard-coded deny list `deny_archive_forever` in internal/cleanup) and snapshot
//     tarballs are stored as `blob.ClassSnapshot` (never garbage-collected). Nothing
//     in this package ever deletes, rewrites, or force-pushes archive history.
//   - D2 private-thread isolation: private threads (titles, messages, decisions,
//     pull requests, or logs) are NEVER included in any stage archive, snapshot,
//     Feishu Doc export, or P6 release notes.
//   - No direct `os.RemoveAll` calls (enforced by forbidigo) and no direct writes
//     to SQLite table `alert` (alerts route exclusively through internal/alerts).
package archive
