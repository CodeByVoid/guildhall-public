// Package store: SQLite: single writer goroutine, reader pool, PRAGMAs per profile.
//
// Spec: Master Plan Part 20 C9 and 3.3; Dev Plan §3.4 `store`, §3.5; built by WP-013 (Dev Plan §22).
//
// One writer goroutine owns the only write connection. Callers hand it work through Tx; requests run
// in arrival order, each inside its own savepoint, and are committed in groups: a group that carries
// events stays open until 10 ms have passed or 64 events were appended, a group without events
// commits as soon as the queue is empty (ADR 0022). Reads use a pool of read-only connections.
// Migrations in package migrations are applied at Open, forward only.
package store
