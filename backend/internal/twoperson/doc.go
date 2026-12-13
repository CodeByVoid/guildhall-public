// Package twoperson implements Guild Hall's store-backed two-person action workflow and
// 10-minute solo-mode delay (R6, R30, Master Plan 8.7 & Part 20 C7, Dev Plan §3.4 twoperson).
//
// Pending and completed requests are persisted in SQLite table `two_person_request` (migration
// 0003_v6, ADR 0125). Database-only actions execute atomically inside the same SQLite writer
// transaction as confirmation or solo-delay maturity.
//
// Spec: Master Plan 8.7, Part 20 C7; Dev Plan §3.4 twoperson; built by WP-180.
// Status: implemented (WP-180).
package twoperson
