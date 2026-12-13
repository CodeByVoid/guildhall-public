// Package testkit provides reusable, deterministic in-repo fakes covering every external boundary
// of Guild Hall:
//
//   - FakeClock: thread-safe manual advancing clock for alert escalation (10/30/10 min) and window countdown tests.
//   - FakeHermes: loopback HTTP/SSE replay server implementing the Hermes API protocol and hermes.ProcessLauncher.
//   - FakeClaudeCode: Claude Code stream-json NDJSON stdout simulator.
//   - FakeCodex: Codex JSON-RPC 2.0 line-protocol stdio simulator.
//   - FakeACP: generic Agent Client Protocol (ACP) JSON-RPC 2.0 stdio simulator.
//   - FakeFeishu: loopback HTTP server for OAuth PKCE v2, Contacts v3, V6 Contacts search, IM messages/cards, and alert card ack callbacks.
//   - FakeGitHub: loopback HTTP server for GitHub App installation tokens, repos/PRs/statuses/teams, and V6 GitHub Actions cloud runners.
//   - FakeNode: build node simulator speaking guildhall.node.v1 binary protobuf frames (capabilities, heartbeats, accept/decline, log streaming, completion, disconnect).
//   - FakeAppStoreConnect & FakeAndroidPublisher: V6 read-only HTTP APIs for developer account checks (certificates, bundle IDs, packages/tracks).
//   - FakeUPS: V6 macOS `pmset -g batt` output generator & HubStatus UpsStatus converter.
//   - FakeS3 & FakeGitRemote: V6 storage target & archive remote fakes for backup/archive connectivity tests.
//
// Spec: Dev Plan §18.2, §3.10; built by WP-024 (Dev Plan §22).
package testkit
