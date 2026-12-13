# backend/

Go module `github.com/CodeByVoid/guildhall/backend`: guildd and every hub-side binary.

Spec: Dev Plan §3, §4, §5, §19, §20, §21; Master Plan Part 20 C1–C26.

- `cmd/`: guildd, guild-buildd, guildctl, guild-shim, guild-winagent, guild-signer, devinfo.
- `internal/<pkg>/doc.go` names the component, its spec section and the WP that builds it.
- `gen/` is written by `make gen` and git-ignored.
- Package rules (Dev Plan §1): only `alerts` creates alerts; only `settings` reads `hub_setting`; only `policy` reads `role_grant`; only `cleanup` deletes trees; secrets only through `secrets.Put` and `secret_ref`.
