// Package alerts is the single creator and lifecycle owner of Guild Hall alert rows
// (`alerts.Raise`, `alerts.Clear`, deduplication, on-duty routing, persisted escalation
// deadlines, inbox RPCs, Feishu card acknowledgement, and metrics).
//
// Spec: Master Plan Part 20 C24 & C25, R32; Dev Plan §3.4, §3.14, §22 WP-182.
// Package boundaries (AGENTS.md §4): ONLY internal/alerts writes to SQLite table `alert`;
// never reads `role_grant` or `hub_setting` directly; never calls `os.RemoveAll`.
package alerts
