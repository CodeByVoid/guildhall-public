// Package hubstatus aggregates live hub operational state into canonical HubStatus frames
// (AdminService.GetHubStatus, connection-wide stream HubStatus frames, and the P18 status strip),
// enforces per-member affects_me filtering and admin vs. non-admin redaction, hosts the loopback-only
// /local-admin emergency diagnostics console, and provides the external watchdog monitor engine.
//
// Spec: Master Plan Part 11.5, Part 20.0 (R16, R46, R48), Part 20 C23/C24, Part 21;
// Dev Plan §2.4, §3.6, §3.9, §22 WP-130 (and WP-196 contract); ADR 0235.
package hubstatus
