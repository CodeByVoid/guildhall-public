// Package backup implements Guild Hall's local SQLite snapshots, Hermes home snapshots,
// append-only audit segment copies, age-encrypted off-site target replication, connectivity /
// backup / restore tests, and the monthly automated restore drill (PROP-A6).
//
// Spec: Master Plan 11.7, Part 20 C22, Part 21.11; Dev Plan §0.2 items 24–25, §3.4 store &
// backup/targets, rules R12, R30, R40, R41, R52, R56; built by WP-124 (Dev Plan §22).
package backup
