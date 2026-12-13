// Package scale implements Phase 4 enterprise governance and scale-out primitives:
//   - WP-401: Fine-grained operational role delegation (`build_operator`, `security_auditor`,
//     `dept_admin`) atop `policy.Engine` preserving all V6 invariants, nullable per-department
//     monthly quotas (`nil` = Unlimited, 80% warning via `alerts.Service`, 100% enforcement
//     returning `resource_exhausted/budget_cap`, audited `setting.changed`), and L3 autonomy
//     batch execution with red-line checks, P13 kill-switch immediate halt, per-item hash-chained
//     audit trail, and isolated rollback/reporting.
//   - WP-402: Multi-node weighted affinity pool balancer (`NodePoolBalancer`) preserving the
//     1-slot-per-node and 1-slot-hub invariants, Master Plan 13.6 scale-out trigger evaluation,
//     and separate control-machine topology mode (`topology: control_only`) config validation and
//     runtime wiring.
//
// Spec: Master Plan Part 13.6, Part 17 Phase 4, Part 20 C7/C12/C15, Part 21; Dev Plan §20, §22
// (WP-401, WP-402).
// Built by WP-401 and WP-402.
package scale
