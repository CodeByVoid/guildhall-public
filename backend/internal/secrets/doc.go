// Package secrets implements encrypted secrets at rest for Guild Hall (Master Plan Part 10.4,
// Part 20 C8; Dev Plan §3.4, §16.5, §16.11; built by WP-019).
//
// Secrets are stored as authenticated XChaCha20-Poly1305 files under $GH/secrets/ using a per-file
// HKDF-SHA256 subkey derived from a 32-byte master key loaded once at startup from the macOS login
// keychain (service "guildhall.master_key", account "guildhall", matching `guildctl init`).
//
// Callers reference stored secrets by opaque secret_ref paths only. Raw secret values are carried
// strictly in Secret / Secrets types whose formatting, JSON/text marshaling, and slog.LogValuer
// methods always emit "[redacted]". When the keychain is locked or unavailable at startup, Store
// enters degraded "secrets locked" mode: non-secret metadata reads keep working while encrypt/decrypt
// fail with canonical error reason "secrets_locked" until Unlock succeeds.
package secrets
