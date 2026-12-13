// Package locks provides branch, repository, devinfo and archive locks backed by SQLite with
// 60 s leases, 15 s heartbeats, monotonic fencing tokens and guildd boot IDs.
//
// Spec: Master Plan 11.2, Part 20 C18; Dev Plan §3.4, §16.3; built by WP-023 (Dev Plan §22).
package locks
