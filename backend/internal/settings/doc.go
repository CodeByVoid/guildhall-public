// Package settings implements the Guild Hall v6 hub and member settings registry:
// typed defaults, validation, optimistic versioning, atomic audit rows, event publishing,
// P14 retention summary, and Connect RPC handlers for SettingsService.
//
// Spec: Master Plan Part 20 C9, Part 20.0 (R12, R37, R38, R39, R42, R45, R49, R50, R52);
// Dev Plan §2.3, §3.4 `settings`, §3.13, §3.15; built by WP-127, WP-188.
//
// Package boundary (AGENTS.md §4): ONLY internal/settings reads or writes table `hub_setting`.
// All other packages read hub settings via `settings.Get[T]` or typed ports.
package settings
