// Package profile: Hub profile manager: lean/standard/plus detection and the immutable Caps.
//
// At guildd start (before the store opens and before recovery) Start reads hw.memsize and the data
// volume capacity, resolves hub.profile and hub.disk_class against the hardware (a forced value above
// the hardware is refused, logged, audited and alerted, and guildd starts in auto), builds the
// immutable limits.Caps with the guildd.yaml overrides that lower caps, and publishes hub.profile on
// the hub topic. SetHubProfile stores a new hub.profile and sets restart_needed; caps never change
// while guildd runs.
//
// The audit chain (WP-018), the stream hub (WP-016), alerts (WP-182) and the guildd.yaml writer
// (WP-013 config) are reached through the small ports in ports.go; guildd wires the real ones.
//
// Spec: Master Plan Part 20 C16, Part 21.2–21.5; Dev Plan §19.1–§19.4; built by WP-014 (Dev Plan §22).
// Decisions: docs/decisions/0030-hub-profile-caps.md.
package profile
