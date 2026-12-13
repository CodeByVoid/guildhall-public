// Package nodes implements the remote build-node registry, dedicated Hub Node CA,
// TLS 1.3 / mTLS node channel listener (127.0.0.1:8483), enrollment & lifecycle
// operations, capability-checked single-slot remote job dispatch via git bundles,
// artifact/log blob streaming, and heartbeat liveness & offline alerting.
//
// Spec: Master Plan Part 20 C15, Part 20.0 (R7, R8, R9, R26, R27), Part 21.9;
// Dev Plan §20; built by WP-115 (Dev Plan §22).
package nodes
