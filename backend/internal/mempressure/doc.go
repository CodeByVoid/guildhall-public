// Package mempressure monitors host memory pressure, swap usage, compressed memory and daily
// swap-out wear against the active limits.Caps thresholds (R20, ADR 0030), and connects guard
// transitions to hub actions (idle executor stop, reporter/build holds, V6 turn.wait.memory
// pause, deduplicated hub_memory_pressure alerts, and swap-wear warnings/weekly summaries).
//
// Spec: Master Plan 5.3, 21.6, 21.12, Part 20 R20/R32/R48, C16/C23; Dev Plan §3.4, §19.5, §19.19;
// built by WP-023 and completed by WP-104 (Dev Plan §22).
package mempressure
