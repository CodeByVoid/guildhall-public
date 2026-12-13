// Package devinfo implements the guild-devinfo repository verification engine,
// embedded JSON Schemas, SOPS/match inspection, app-repository cross-checks,
// registry mutation operations, and hub-side pin/verify/PR-poller/outbox plumbing
// shared by cmd/devinfo and guildd signing flows.
//
// Component: C17 signer/devinfo (Master Plan Part 20 C17, Part 22; Dev Plan §21).
// Built by: WP-027 (CLI & verification), WP-119 (hub pin, verify status, PR poller & proposal plumbing).
package devinfo
