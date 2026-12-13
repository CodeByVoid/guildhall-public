// Package blob implements Guild Hall's content-addressed blob store and /blob HTTP endpoints.
//
// Blobs are stored on disk under <root>/<aa>/<bb>/<sha256> after streaming through a 256 KiB buffer
// into <root>/tmp/<ulid>, fsyncing, and atomically renaming. Metadata and reference counts live in
// SQLite table `blob` (migration 0002_v5.sql).
//
// Spec: Dev Plan §2.1, Master Plan Part 20 C1 & C9; built by WP-017 (Dev Plan §22).
package blob
