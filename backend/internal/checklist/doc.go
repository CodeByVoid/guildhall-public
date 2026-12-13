// Package checklist implements V6 guided checklist wizards (`add_app`, `add_release_manager`,
// `remove_release_manager`) backed by YAML step definitions in `ops/checklists/`, SQLite tables
// `checklist_run` and `checklist_step`, automatic hub-side detectors, two-person last-RM revocation,
// and WP-183 handover item linkage (R44).
//
// Component: C17 (guided checklists)
// Spec: Master Plan Part 20 C17, Part 22.17–22.18; Dev Plan §21.20; built by WP-194.
//
// Package boundaries (AGENTS.md §4):
//   - Never writes to SQLite table `alert`.
//   - Never reads or writes SQLite table `hub_setting`; uses settings.Get[T].
//   - Never reads SQLite table `role_grant`; uses *policy.Engine and RoleManager port.
//   - Never calls os.RemoveAll.
//   - Never includes secret values in rendered commands, step details, logs, or audit rows.
package checklist
