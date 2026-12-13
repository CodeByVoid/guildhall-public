// Package observability implements Guild Hall's WP-505 [PROP-A5] hub observability metrics,
// bounded 24h/7d ring-buffer time series (queue wait, memory pressure, swap, compressed memory,
// turn latency, fan-out latency, disk usage, node state), and operational alert rule evaluation.
//
// Component: C24 hub observability and alerts (`observability`)
// Spec: Master Plan Part 23.5 [PROP-A5], Part 20 C24, R32; Dev Plan §22.8 WP-505; ADR 0440.
// Package boundaries (AGENTS.md §4): ALL alerts are raised and cleared strictly through
// `alerts.Service` (`hub_memory_pressure`, `disk_threshold`, `node_offline`, `queue_wait_high`,
// `swap_wear`, `watchdog_restart`); never writes directly to SQLite table `alert`, never reads
// `role_grant` or `hub_setting` directly, and never calls `os.RemoveAll`.
package observability
