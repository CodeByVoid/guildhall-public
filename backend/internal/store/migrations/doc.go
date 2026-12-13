// Package migrations: Embedded forward-only SQL migrations (0001_init, 0002_v5, 0003_v6).
//
// Spec: Master Plan Part 20 C9; Dev Plan §3.5, §3.5.1; built by WP-013 (Dev Plan §22).
// Files are named NNNN_name.sql. A file is never edited after it ships: the store records each
// file's SHA-256 in schema_migrations and refuses to start when an applied file changed. Later
// packages add new files (0004_…) instead.
package migrations
