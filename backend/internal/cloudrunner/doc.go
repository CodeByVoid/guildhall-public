// Package cloudrunner implements the V6 cloud runner registry, admin controls,
// smoke test runner, monthly spend tracking, and WP-503 CLOUD route execution engine
// (GitHub Actions driver + generic `other` provider port).
//
// Spec: Master Plan Part 20 C12 (`buildq` cloud runners), C26 (usage ledger),
// Part 21.8 (routing step b), Part 23·A3 (PROP-A3 approved, Q35); Dev Plan §22
// WP-191 and WP-503; ADR 0315.
package cloudrunner
