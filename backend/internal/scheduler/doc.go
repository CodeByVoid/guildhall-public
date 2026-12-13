// Package scheduler implements the hub scheduler (Master Plan Part 20 C20, Dev Plan §3.4, §19.18;
// rules R11, R12, R16, R32, R37, R56; built by WP-125).
//
// Responsibilities:
//   - Owns every v4, v5 and v6 time trigger on the hub (fixed clock jobs, window-derived jobs,
//     monitors and polls) evaluated in the hub's local timezone.
//   - Dynamically recomputes window-relative schedules (`cleanup_nightly`, `cleanup_sunday`,
//     `restore_drill`, plus exclusive window open/close/notice) on `window.changed` without
//     moving any fixed clock job, refusing any fixed heavy job placed inside the exclusive window.
//   - Enforces the missed-run rule (Dev Plan §16.10, Master Plan 11.4 step 7): non-poll/monitor
//     jobs missed while the hub was stopped are recorded as `missed` in `schedule_run`, never
//     automatically run late, published as `schedule.missed` on topic `hub`, and surfaced via a
//     single `missed_schedule` (warning) alert through AlertSink.
//   - Exposes `ListMissedJobs`, `RunMissedJob`, `DismissMissedJob` and `ListSchedules` plus a
//     `recovery.Step` hook for Master Plan 11.4 step 7.
//
// Package boundaries (AGENTS.md §4):
//   - Never writes the `alert` table directly; uses AlertSink.
//   - Never reads `hub_setting` directly; accepts WindowConfig / SettingsPort.
//   - Never reads `role_grant` directly; uses AdminAuthorizer on the RPC adapter.
//   - Never calls `os.RemoveAll`.
//   - Never hardcodes exclusive-window clock times in user-visible strings.
package scheduler
