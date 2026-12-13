# ops/devinfo/

Templates and runbooks for the private `guild-devinfo` repository (Master Plan Part 22, Dev Plan §21).

- **CLI source**: `backend/cmd/devinfo/` and `backend/internal/devinfo/` (built by WP-027; release binaries are attached to monorepo tags and never committed into `guild-devinfo`).
- **Bootstrap status**: Creating the live private `guild-devinfo` repository, GitHub App `guildhall-devinfo`, and branch protection rules is a `(person)` step tracked by **WP-026**. Run `devinfo verify --repo <path> --strict` once bootstrapped.
- **Zero plaintext secrets**: Never store real private keys, `.p8`, `.p12`, `.pfx`, `.jks`, passwords, or `AGE-SECRET-KEY-1...` identities in this directory or in plain text inside `guild-devinfo`.

## Files

- [BOOTSTRAP.md](BOOTSTRAP.md) — One-time team bootstrap runbook (Dev Plan §21.3, V6).
- [ROTATION.md](ROTATION.md) — Credential and age-identity rotation procedures (Dev Plan §21.10, Master Plan Part 22.12).
- [devinfo-verify.yml](devinfo-verify.yml) — Required CI verification workflow template (Dev Plan §21.6).

## Common CLI Commands

```sh
# Verify registry schemas, SOPS/match encryption, indices, recipients, and expiries
devinfo verify --repo /path/to/guild-devinfo --strict

# Cross-check an app repository (guild.yaml, Xcode bundle IDs & entitlements, Gradle applicationId)
devinfo verify --repo /path/to/guild-devinfo --app-repo /path/to/app-repo

# Scan a PR commit range for deleted plaintext secrets
devinfo verify --repo /path/to/guild-devinfo --scan-range origin/main..HEAD

# Scaffold a new app entry and sync generated app-repo identity files
devinfo app new <app-key> --display-en "..." --display-zh "..." --platforms ios,macos,android,windows --owner member:<id>
devinfo app sync --repo /path/to/guild-devinfo --app-repo /path/to/app-repo

# Manage Apple test devices
devinfo device add --udid <UDID> --model <MODEL> --type iphone --name "<NAME>" --owner member:<id>
devinfo device remove <UDID>

# Encrypt and rotate secrets via SOPS (.sops.yaml creation rules; never pass secret values on argv)
devinfo secret add --id apple/match-password --kind match-password --from-stdin --yaml-key MATCH_PASSWORD --owner member:<id> --used-by '*'
devinfo secret rotate --id apple/match-password --from-stdin --yaml-key MATCH_PASSWORD --expires never

# Update recipients and re-key SOPS files
devinfo recipients list --files
devinfo recipients update --add rm-lin=age1... --member member:lin
devinfo recipients updatekeys

# Inspect expiry schedule
devinfo expiries --windows-provider none
```
