# Guild Hall Windows MSIX Packaging & Auto-Update (WP-157)

This directory contains the Windows 11 (`x64` & `ARM64`) MSIX packaging configuration, `.appinstaller` template, and PowerShell build/release scripts for **WP-157** (Dev Plan §8.9, §21.7.6, §21.7.8, Master Plan R45).

## Files

| File | Purpose |
|---|---|
| `GuildHall.appinstaller.tmpl` | AppInstaller XML template targeting the tailnet hub path `/updates/win/GuildHall.appinstaller` with `OnLaunch`, `AutomaticBackgroundTask`, and `ForceUpdateFromAnyVersion`. |
| `Package.Release.props` | MSBuild release properties for `x64` and `ARM64` MSIX builds, self-contained Windows App SDK deployment, portable PDB symbol preservation (WP-186), and `AppxPackageSigningEnabled=false` (signing runs exclusively via `WindowsSigner`). |
| `scripts/package-msix.ps1` | Builds `x64` & `ARM64` MSIX packages, creates `GuildHall_<version>.msixbundle`, applies the active `WindowsSigner` provider, archives PDBs, writes `SHA256SUMS.txt`, and renders `GuildHall.appinstaller`. |
| `scripts/generate-appinstaller.ps1` | Renders and XML-validates `GuildHall.appinstaller` and emits `download-metadata.json` with localized download-page labels and SmartScreen notices. |

## Identity & Versioning

- **Package identity**: `<Team>.GuildHall` (never hardcoded to a single organization).
- **MSIX version**: `MAJOR.MINOR.PATCH.<build % 65536>`.
- **Architectures**: `x64` (`win-x64`) and `ARM64` (`win-arm64`), bundled into `GuildHall_<version>.msixbundle`.
- **Minimum OS**: Windows 11 23H2 (`10.0.22621.0`).

## Signing Providers (`WindowsSigner` — WP-193, R45)

Secrets, certificates, and passwords are **never** stored in this repository or passed as tracked MSBuild properties. During a signing job, `guildsign` decrypts PFX credentials into an ephemeral RAM disk / environment variable and wipes them immediately after `signtool.exe` exits.

| Provider | Publisher | Download Page Label | Install & Update Behaviour |
|---|---|---|---|
| `none` *(default)* | Appends `OID.2.25.311729368913984317654407730594956997722=1` | `Unsigned` / `未签名` + SmartScreen note | Sideload with `Add-AppxPackage -AllowUnsigned` (Developer Mode). |
| `self_signed_test` | Test certificate subject from `guild-devinfo` | `Test-signed, internal only` / `测试签名，仅限内部` + SmartScreen note | Import public `guild-hall-test.cer` into `Cert:\LocalMachine\TrustedPeople`; supports `.appinstaller` auto-updates. |
| `local_pfx` | CA certificate subject from `guild-devinfo` | *(none)* | Signed with `signtool.exe` + RFC 3161 timestamp (`signtool verify /pa /v`); zero warning banner; automatic `.appinstaller` updates. |
| `external` | Refused (`provider_not_implemented`) | *(unselectable in v6)* | Reserved extension point; see `docs/signing/windows-external.md`. |

## Examples

### Render & Validate `.appinstaller` (Unsigned default)

```powershell
.\windows\packaging\scripts\generate-appinstaller.ps1 `
    -TeamSlug GuildTeam `
    -MarketingVersion 0.1.0 `
    -BuildNumber 42 `
    -Provider none `
    -HubBaseUrl https://hub.example.ts.net `
    -OutputDir .\dist\msix
```

### Full Release Package (`local_pfx` inside ephemeral `guildsign` job)

```powershell
# $env:GUILD_WIN_PFX_PASSWORD and $ramDiskPfx are populated ephemerally by guildsign
.\windows\packaging\scripts\package-msix.ps1 `
    -TeamSlug GuildTeam `
    -MarketingVersion 0.1.0 `
    -BuildNumber 42 `
    -Provider local_pfx `
    -HubBaseUrl https://hub.example.ts.net `
    -PublisherSubject "CN=Guild Team Ltd, O=Guild Team Ltd" `
    -PfxPath $ramDiskPfx `
    -PfxPasswordEnvVar GUILD_WIN_PFX_PASSWORD `
    -OutputDir .\dist\msix
```

## Related Runbooks

- `ops/runbooks/windows-test-cert.md` — Unsigned sideloading and trusting `guild-hall-test.cer`
- `docs/signing/windows-external.md` — Reserved external HSM / Trusted Signing extension contract
