// Package limits: Per-module limits derived from Caps (no module hardcodes a cap).
//
// limits.yaml is the single source of every hub cap; `go generate ./internal/limits` writes
// tables.go from it. For(profile, disk class) returns the immutable Caps value that guildd hands to
// each capped module at construction; ApplyOverrides lowers caps from guildd.yaml and refuses any
// raise above the profile (Dev Plan §0.2 item 17).
//
// Spec: Master Plan Part 20 C16, Part 21; Dev Plan §19.4; built by WP-014 (Dev Plan §22).
// Decisions: docs/decisions/0030-hub-profile-caps.md.
package limits
