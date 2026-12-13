// Package relay implements Guild Hall's ThreadService message relay, per-thread shared queue,
// steer/stop/continue/restart controls, private-thread creator isolation, R49 same-sender merge,
// multi-sender conflict hints, and thread feature RPCs (branch, rename, done, move to project,
// comments, reactions, decisions, starred prompts, catch-up cards, tags, history, side-effect
// resolution, and release sign-off).
//
// Spec: Master Plan 3.8, 4.1–4.2, 5.6, 7.1–7.2, Part 8, Part 20 C3 (`relay`);
// Dev Plan §0.2 items 5, 7, 22, 26, §0.4 R29/R49/R50, §3.4 `relay`; built by WP-101 (Dev Plan §22).
// Decisions: docs/decisions/0120-relay-storage-and-turn-scheduler-port.md.
package relay
