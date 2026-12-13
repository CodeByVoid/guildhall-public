// Package config: guildd boot configuration (guildd.yaml) as a typed, validated struct.
//
// Spec: Dev Plan R2, §3.3, §3.13; Master Plan Part 20 (conventions: hub config) and C16; built by
// WP-013 (Dev Plan §22).
//
// guildd.yaml holds only what guildd needs before the database opens (paths, listen address, log
// settings, hub.profile, hub.disk_class). Admin-editable settings live in the settings registry
// (internal/settings), never here. Unknown keys are refused so a typo cannot silently fall back to a
// default; each package that adds a key adds its field here (ADR 0023).
package config
