// Package signer implements component C17 (`signer`): hub-side single-use Ed25519
// signing tickets, InternalSignerService.GetSigningJob, signing_session and
// signing_events persistence with hash-chained audit recording, allowlist planning,
// pure-Go SOPS/age decryption, ephemeral 64 MiB RAM disk management, redactor
// fingerprint transport over mode-0600 Unix domain sockets, the signerd daemon,
// and the V6 pluggable WindowsSigner provider interface, self-signed test certificate
// proposal generator, and Windows signing RPCs (WP-193).
//
// Spec: Master Plan Part 20.0 (R2, R4, R5, R9, R10, R45), Part 20 C17, Part 22; Dev Plan §21.
// Built by WP-031 and WP-193 (extended by WP-120, WP-122, WP-192, WP-194).
package signer
