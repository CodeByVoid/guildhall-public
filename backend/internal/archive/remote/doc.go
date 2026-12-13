// Package remote implements Guild Hall's Git archive remote configuration store,
// ed25519 deploy key generation, 6-check connectivity test runner (DNS, TCP/TLS or
// SSH host key pinning, authentication, read via git ls-remote, and write probe push/delete),
// fast-forward-only archive pusher, lag monitoring with alerts, two-person credential
// replacement, and Connect RPC AdminService handlers.
//
// Spec: Master Plan 7.14, 11.7, 12.7, Part 20 C22; Dev Plan §22 WP-189, rules R1, R30, R40, R52.
// Built by WP-189.
package remote
