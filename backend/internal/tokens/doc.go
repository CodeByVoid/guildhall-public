// Package tokens implements the Guild Hall token broker (Master Plan Part 20 C7/C8, R10;
// Dev Plan §3.4, §16.5, §16.9; built by WP-019).
//
// It implements identity.TokenBroker for per-member Feishu user OAuth tokens (encrypted at rest
// via internal/secrets, proactively refreshed >= 10 minutes before expiry with single-flight
// per-member locking, and handed out with a 5-minute TTL for in-process MCP tool calls) and
// brokers GitHub user tokens and narrow single-repository GitHub App installation tokens for the
// two isolated GitHub Apps ("Guild Hall Hub" and "guildhall-devinfo", R10).
//
// No plaintext token is ever written to SQLite, logs, audit rows, or executor environments.
package tokens
