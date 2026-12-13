// Package automation implements Guild Hall's automation engine (P10/P11), lifecycle state machine
// (Draft -> Testing -> Published -> Paused), triggers, autonomy governance (L0-L2/L3), step runner
// (Hermes runs + buildq job submission), P13 kill switch pause/resume, V6 Unlimited-by-default
// budgets, V6 handover ownership integration, and P8 meeting-notes proposals.
//
// Component: automation (Guild Hall backend)
// Spec: Master Plan 2.1 (P8, P13), 3.4 item 3, 7.13, 10.6, Part 20 C7; Dev Plan §2.3, §3.4, §22 WP-302.
// Building package: WP-302.
//
// Architectural invariants enforced by this package (Dev Plan §0.2, §16.10, AGENTS.md §3-§4):
//   - guildd makes NO direct model calls; reasoning steps execute as Hermes runs through the
//     injectable HermesRunner port, and sender identity is never placed in prompts or tool args.
//   - Build steps submit strictly through the BuildQueue port (*buildq.Queue), never bypassing
//     the hub's single-slot build queue.
//   - V6 Unlimited budgets (R50, Q6): automations have nil budget_cap_micro ("Unlimited") by
//     default; no budget warning, alert, or stop fires unless an explicit cap is configured.
//   - P13 kill switch immediately blocks automation intake and cancels running dispatches matching
//     the active kill-switch scope (all, project:<id>, member:<id>, or automation:<id>).
//   - P8 meeting notes ingest into pending proposals that strictly require a real active person
//     to confirm before applying to backlog/threads/decisions; private threads are never ingested.
//   - Package boundaries: never calls os.RemoveAll, never queries role_grant or hub_setting
//     directly, and routes all alerts through AlertRaiser (*alerts.Service).
package automation
