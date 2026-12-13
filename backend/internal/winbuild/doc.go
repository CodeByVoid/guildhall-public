// Package winbuild implements the shared pure-Go (CGO_ENABLED=0 safe) Windows build runner,
// toolchain prober, VM lifecycle controller, HTTP/TLS winagent server/client, and cross-platform
// remote node runtime for Guild Hall (Dev Plan §4.6, §20, Master Plan Part 20 C15 & Part 21,
// WP-117, WP-118, WP-190).
//
// Both `cmd/guild-winagent` (running inside a 16 GB standard / 24 GB+ plus Windows VM) and
// cross-built node-mode `cmd/guild-buildd` (Windows amd64/arm64 and Linux amd64/arm64) share
// this package's job runner so source unpacking, tool execution, TRX test parsing, MSIX
// packaging, artifact SHA-256 collection, log scrubbing, and ephemeral trusted signing stay in
// one audited implementation.
//
// Component: winbuild (WP-117, WP-118, WP-190).
package winbuild
