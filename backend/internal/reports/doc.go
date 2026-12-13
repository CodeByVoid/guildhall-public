// Package reports implements Guild Hall's control-plane reporter pipeline, catch-up card
// scheduling and persistence, P1 evening handoff thread notes (WP-129), scheduled reports
// (08:05 personal daily updates, 08:30 morning brief, 18:00 daily lead report, Friday 17:00
// weekly report), and Connect RPC handlers for BriefService and TeamService (WP-201).
//
// Spec: Master Plan Part 16.1, Part 2.1 (P1, P5), Part 20 C26, Part 21.5–21.6;
// Dev Plan §2.3 (`BriefService`, `TeamService`), §3.4 (`reports`), §22 WP-129 & WP-201.
//
// Architectural invariants enforced by this package (Dev Plan §0.2, §16.10, AGENTS.md §3–§4):
//   - guildd makes NO model calls directly; every reporter run executes as a Hermes `reporter`
//     profile run through the injectable ReporterRunner port interface.
//   - Inputs are built deterministically from SQLite without any model call, NEVER include sender
//     identity in prompts or tool arguments, strictly exclude private threads (D2) from all briefs,
//     daily updates, lead/weekly reports, evening handoffs, and team dashboards, and scrub secret
//     patterns via feishu.OutputFilter.
//   - Reporter concurrency caps come strictly from limits.Caps (1 on lean, 2 on standard, 3 on plus);
//     config may lower a cap, never raise it.
//   - Memory guard Warn/Critical, exclusive window, waiting member turns, and P13 kill switch gate
//     reporter starts cleanly through port interfaces.
//   - Schema-invalid drafts are rejected and retried at most once with validation feedback; if both
//     attempts fail, the run fails cleanly and audits without corrupting any previously stored card.
//   - Budgets are nullable (Unlimited by default, Q6/R50): weekly reports omit budget lines entirely
//     unless an admin has explicitly configured a budget cap.
//   - Exclusive-window clock times are read dynamically via internal/settings (never hardcoded).
//   - Role/scope authorization flows through internal/policy (never direct `role_grant` reads) and
//     alerts route strictly through AlertSink -> internal/alerts (never direct `alert` writes).
package reports
