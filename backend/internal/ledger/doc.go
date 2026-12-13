// Package ledger implements Guild Hall's per-project daily log, usage & active-time ledger,
// prompt-text retention sweeper, P3 per-PR test reports, P10 Unlimited-by-default nullable budgets,
// P13 kill switch, and P14 retention accessors.
//
// Spec: Master Plan Part 2.1 (P3, P10, P13, P14), Part 16.3, Part 20.0 (R36, R38, R50, R52),
// Part 20 C26; Dev Plan §2.3, §3.4 `ledger`, §22 WP-127.
//
// Package boundary (AGENTS.md §4): internal/ledger NEVER reads or writes `hub_setting` directly;
// all hub settings (including `privacy.active_time.enabled`, `privacy.prompt_retention_days`, and
// `kill_switch`) go through internal/settings (`settings.Get[T]` / `Registry.Set`).
package ledger
