// Package turns implements the per-thread turn scheduler, profile-capped slot pools,
// priority admission queue, per-turn MCP token store, branch-lock supervision,
// inactivity/duration guards, V6 nullable budget metering, and exclusive-window pause gate.
//
// Spec: Master Plan 5.3, 7.3, 11.2, Part 20 C4 (`turns`), Part 21 (caps);
// Dev Plan §3.4 `turns`, §19, §0.2 items 5/16/17/26, R13/R14/R19/R46–R50/R56;
// built by WP-102 (Dev Plan §22), ADR 0120, ADR 0140.
// Status: implemented (WP-102).
package turns
