// Package release implements Guild Hall's WP-121 release pipeline (protected-branch/release-tag
// gating, pre-release `devinfo verify --app-repo`, R6 `release_manager` sign-off, crash-safe
// outbox store upload executors for Apple TestFlight/App Store, macOS notarization, and Google Play
// `supply`, plus the V6 Q39/R23 hub download page) and WP-122 signing maintenance & expiry monitor
// (two-person `StartSigningMaintenance` with solo-mode fallback, fixed-clock 06:00 expiry monitor +
// 09:00 Feishu notice delivery, V6 Windows informational expiry state, quarterly access review
// cards, and weekly report / P17 expiry summaries).
//
// Component: C17 / C12 / C19 / C20 coordination (`release`)
// Spec: Master Plan Part 11.3–11.4, Part 20.0 (R1, R6, R12, R23, R30, R32, R44, R45), Part 22;
// Dev Plan §21.9, §21.21, §21.22, §22 WP-121 & WP-122; ADR 0355.
package release
