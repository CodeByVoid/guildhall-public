// Package diagnostics implements crash-report intake, output-filter scrubbing,
// local-only symbolication (dSYM, ProGuard/R8, PDB, JS source maps), spike
// alerting, retention pruning, and the Member/Admin diagnostics RPC handlers.
//
// Component: diagnostics (Master Plan Part 20 C24/C27, Part 23·A15, R39;
// Dev Plan §2.3.1, §3.4, §3.13, §3.14; built by WP-186, ADR 0280).
package diagnostics
