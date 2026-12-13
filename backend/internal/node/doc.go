// Package node implements the remote build-node agent executed by `guild-buildd --node`
// (Master Plan Part 20 C15, Part 21, Dev Plan §20, WP-116).
//
// Responsibilities:
//   - Pinned TLS 1.3 enrollment (`POST /node/v1/register`) and 0600/0700 credential persistence
//     under `~/GuildHallNode/{jobs,cache,run,certs}`.
//   - macOS hardware, toolchain, simulator, and resource capability probing (`xcode:*`,
//     `sim:iOS-*`, `android-emulator:*`, `go:*`, `swift:*`, `jdk:*`, `gui:*`).
//   - Persistent mTLS WebSocket channel (`wss://<hub>:8483/node/v1/ws`, subprotocol
//     `guildhall.node.v1`) with 10 s heartbeats, health snapshots, certificate auto-renewal
//     (`/node/v1/renew`), reconnect with log resend, and graceful drain.
//   - Strict single-job execution via `internal/buildrun`, resumable git bundle + patch transfer,
//     200 ms scrubbed log batching, SHA-256 artifact uploads, device/daemon teardown, and clean
//     per-job workspace removal via `internal/cleanup.Deleter`.
//   - Disk guard (>= 85% used -> decline with `disk_low`), 30 GiB LRU cache pruning, and R9
//     signing guard (refuse signing jobs unless locally configured `trusted_signing: true` with
//     an executable signer binary; never accept `upload` jobs).
package node
