// Package devaccounts implements V6 developer account management (Apple, Google Play, live Windows
// signing provider summary), read-only vendor access checks, confirmation & build signing gate
// (buildrun.DeveloperAccountChecker / buildq.DeveloperAccountChecker), devinfo Git remote
// configuration with ordered 6-check connectivity verification, and read-only GitHub team mirror
// drift detection (R23, R40, R44, R45).
//
// Component: C17 (devaccounts & devinfo remote)
// Spec: Master Plan Part 20 C17, Part 22.14–22.16; Dev Plan §21.16–§21.22; built by WP-192.
//
// Package boundaries (AGENTS.md §4):
//   - Never writes to SQLite table `alert`; always uses AlertRaiser (wired to *alerts.Service).
//   - Never reads or writes SQLite table `hub_setting`; uses settings.Get[T] / settings.Registry.Set.
//   - Never reads SQLite table `role_grant`; uses *policy.Engine and ReleaseManagerLister.
//   - Never calls os.RemoveAll; uses Deleter port / bottom-up os.Remove cleanup.
//   - Never stores or emits secret values in RPC responses, logs, SQLite columns, or audit details.
package devaccounts
