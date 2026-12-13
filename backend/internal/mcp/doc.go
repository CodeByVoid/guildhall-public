// Package mcp implements the Guild Hall loopback MCP server and tools exposed to hub agents
// over Streamable HTTP at 127.0.0.1:8481/mcp (Master Plan Part 20 C6, Part 3.6, Part 11.3,
// Part 22; Dev Plan §3.4 `mcp`, §22 WP-105).
//
// Security invariants enforced on every call:
//   - Loopback-only HTTP listener (non-loopback bind addresses are strictly refused).
//   - Per-turn 32-byte opaque Bearer token verified against internal/turns.TokenStore; ended,
//     expired, unknown, deactivated, or kill-switched tokens are refused immediately with HTTP 401.
//   - Turn context (project, thread, initiator, co-senders, caller profile) is resolved purely
//     server-side from the token binding; sender identity is NEVER accepted from or echoed in
//     tool arguments or responses (Dev Plan §0.2 item 5).
//   - Caller profile filtering (`coordinator`, `coder`, `reporter`, `coordinator-staging`,
//     `executor`, `automation`) is enforced on both `tools/list` and `tools/call`.
//   - Multi-actor policy intersection across initiator and every co-sender is evaluated before
//     tool execution via internal/policy.
//   - Every external mutation (Feishu writes, Git push/PR/merge, approvals, devinfo registry PRs)
//     is planned as a durable outbox side-effect intent via internal/outbox, never executed directly.
//   - Every tool call (allowed and denied) appends a redacted audit record (`mcp.call`) scrubbing
//     secret keys, secret value patterns, and raw bearer tokens.
//
// Component: C6 (`mcp`). Built by WP-105.
package mcp
