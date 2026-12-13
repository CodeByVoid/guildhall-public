// Package recovery implements start-up crash recovery (Master Plan 11.4, WP-023, WP-111) and
// UPS power monitoring with clean power-loss drain (Master Plan 11.6, Part 20 C23, Part 23.14 A14,
// WP-514).
//
// Start-up recovery runs all nine Master Plan 11.4 steps in strict deterministic order before
// guildd opens HTTP or WebSocket listeners:
//  1. SQLite integrity check (PRAGMA quick_check), WAL verification, and audit tail check.
//  2. Boot ID validation and expiry of all locks held by previous boot IDs.
//  3. Termination of lingering executor processes from previous boots and transition of
//     Starting/Running/Steering turns to Interrupted with Confirmed/Uncertain side-effect lists.
//  4. Build job recovery: V5/V6 30 s reconnect window for guild-buildd and previously-online
//     build nodes to reclaim running non-signing jobs; unclaimed jobs and all signing/upload jobs
//     become Interrupted (never auto-re-run); guild-signer cleanup --all-interrupted tears down
//     any leftover RAM disks and temporary keychains; held exclusive window caps are restored to
//     normal profile caps.
//  5. Outbox crash recovery: every Executing side_effect transitions strictly to Uncertain
//     (never re-executed automatically); Planned rows remain Planned.
//  6. Interrupted thread queue hold and deterministic Interrupted banner assembly (Confirmed vs
//     Uncertain side effects), leaving non-interrupted thread queues untouched, plus optional
//     Feishu status card refresh.
//  7. Missed scheduled jobs reconciliation (recorded as Missed, never run late).
//  8. Hash-chained hub.recovered audit entry and recovery alert via the alerts port.
//  9. Transition Recovering() to false and invoke OnReady so HTTP/WS listeners open.
//
// Spec: Master Plan 11.4, 11.6, Part 20 C19/C23, Part 23.14 A14; Dev Plan §3.4, §3.10, §16.4,
// §20.9; built by WP-023, WP-111, WP-514 (Dev Plan §22).
package recovery
