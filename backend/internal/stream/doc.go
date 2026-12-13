// Package stream implements the Guild Hall WebSocket hub: single connection per device on `/stream`
// (subprotocol `guildhall.v1`), `Hello`/`Welcome` authentication, per-topic in-memory ring buffers
// sized from `limits.Caps`, SQLite replay and snapshot fallback, per-connection byte-bounded send
// queues with slow-consumer `Resync` and 4008 close, 50 ms delta coalescing into `Batch` frames,
// presence/typing maps, `HubStatus` broadcast and filtering, and live `RevokeDevice`/`ReauthorizeMember`.
//
// Spec: Master Plan Part 20 C2, 3.8, 5.5; Dev Plan §2.4, §3.4 `stream`; built by WP-016 (Dev Plan §22).
// Status: implemented (WP-016).
package stream
