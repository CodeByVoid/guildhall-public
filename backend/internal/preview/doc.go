// Package preview implements Guild Hall's P2 preview environments (Master Plan 2.1 P2, 12.5;
// Dev Plan §22 WP-128).
//
// Component: preview environments (P2)
// Spec sections: Master Plan 2.1 (P2), 12.5 (preview retention), Part 8 (D2 private threads),
// Part 21.2/21.11 (disk-small vs disk-normal retention via limits.Caps)
// Building package: WP-128
//
// Responsibilities:
//   - Submitting `package-preview` build jobs at `background` priority through `internal/buildq`.
//   - Storing static web preview artifacts and manifests in `internal/blob` (`ClassPreview`) with
//     atomic reference counting in SQLite.
//   - Serving authenticated static web previews safely from blobs at `/preview/<thread>/` with
//     strict path traversal protection, `Content-Security-Policy` sandbox headers, and creator-only
//     enforcement on private threads (D2).
//   - Exposing Connect RPC `GetPreview` returning live preview URL, commit SHA, expiry time, and status.
//   - Running the retention sweeper: keeping previews while the branch is open plus 7 days on
//     `disk-normal` or 3 days on `disk-small` (from `limits.Caps`), releasing blob references on
//     expiry so `internal/cleanup` blob GC deletes unreferenced blobs without calling `os.RemoveAll`.
package preview
