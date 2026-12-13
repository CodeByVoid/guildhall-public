<#
.SYNOPSIS
    Builds and optionally signs Guild Hall Windows MSIX x64 + ARM64 packages and bundle (WP-157).

.DESCRIPTION
    Implements Dev Plan §8.9, §21.7.6, §21.7.8, and R45:
    - Produces x64 and ARM64 MSIX packages plus a combined .msixbundle.
    - Preserves portable PDB symbols in a zip archive for WP-186 crash report symbolication.
    - Respects the active WindowsSigner provider:
        * none             -> appends Windows 11 unsigned OID, skips signtool.exe ("Unsigned")
        * self_signed_test -> signs with ephemeral PFX from devinfo, verifies /v ("Test-signed, internal only")
        * local_pfx        -> signs with ephemeral CA PFX + RFC 3161 timestamp, verifies /pa /v (no warning label)
        * external         -> refused immediately with `provider_not_implemented`
    - Renders and validates GuildHall.appinstaller targeting /updates/win/GuildHall.appinstaller.
    - NEVER embeds, logs, or hardcodes any certificate, PFX, or password.
#>
[CmdletBinding()]
param(
    [Parameter(Mandatory = $true)]
    [ValidatePattern('^[A-Za-z0-9.\-]+$')]
    [string]$TeamSlug,

    [Parameter(Mandatory = $true)]
    [ValidatePattern('^v?\d+\.\d+(\.\d+)?(\.\d+)?([-+].*)?$')]
    [string]$MarketingVersion,

    [Parameter(Mandatory = $true)]
    [ValidateRange(0, 2147483647)]
    [int]$BuildNumber,

    [Parameter(Mandatory = $true)]
    [ValidateSet('none', 'self_signed_test', 'local_pfx', 'external')]
    [string]$Provider,

    [Parameter(Mandatory = $true)]
    [string]$HubBaseUrl,

    [string]$PublisherSubject = '',

    # Path to ephemeral decrypted PFX in a signing job RAM disk / temp directory (never tracked in git).
    [string]$PfxPath = '',

    # Name of environment variable containing the ephemeral PFX password (never passed inline as plaintext arg).
    [string]$PfxPasswordEnvVar = 'GUILD_WIN_PFX_PASSWORD',

    # RFC 3161 timestamp server URL used only for production local_pfx signing.
    [string]$TimestampUrl = 'http://timestamp.digicert.com',

    [string]$OutputDir = (Join-Path (Split-Path -Parent (Split-Path -Parent $PSScriptRoot)) 'dist\msix'),

    [switch]$DryRun
)

Set-StrictMode -Version Latest
$ErrorActionPreference = 'Stop'

if ($Provider -eq 'external') {
    Write-Error 'provider_not_implemented: External Windows signing services are not available in v6 (see docs/signing/windows-external.md).'
    exit 2
}

$packagingRoot = Split-Path -Parent $PSScriptRoot
$windowsRoot = Split-Path -Parent $packagingRoot
$appProject = Join-Path $windowsRoot 'src\GuildHall.App\GuildHall.App.csproj'
$releaseProps = Join-Path $packagingRoot 'Package.Release.props'
$generateAppInstallerScript = Join-Path $PSScriptRoot 'generate-appinstaller.ps1'

if (-not (Test-Path -LiteralPath $appProject)) {
    throw "GuildHall.App.csproj not found: $appProject"
}

$UnsignedOid = 'OID.2.25.311729368913984317654407730594956997722=1'
$cleanVersion = $MarketingVersion.Trim().TrimStart('v', 'V')
$suffixPos = $cleanVersion.IndexOfAny([char[]]@('-', '+'))
if ($suffixPos -ge 0) { $cleanVersion = $cleanVersion.Substring(0, $suffixPos) }
$parts = $cleanVersion.Split('.')
$major = [int]$parts[0]
$minor = [int]$parts[1]
$patch = if ($parts.Length -ge 3) { [int]$parts[2] } else { 0 }
$revision = $BuildNumber % 65536
$msixVersion = "$major.$minor.$patch.$revision"
$identityName = "$TeamSlug.GuildHall"

$resolvedPublisher = switch ($Provider) {
    'none' {
        $baseSubj = if ([string]::IsNullOrWhiteSpace($PublisherSubject)) { 'CN=GuildHall Unsigned' } else { $PublisherSubject.Trim() }
        if ($baseSubj.Contains($UnsignedOid)) { $baseSubj } else { "$baseSubj, $UnsignedOid" }
    }
    'self_signed_test' {
        if ([string]::IsNullOrWhiteSpace($PublisherSubject)) { 'CN=Guild Hall Test, O=Guild Hall' } else { $PublisherSubject.Trim() }
    }
    'local_pfx' {
        if ([string]::IsNullOrWhiteSpace($PublisherSubject)) {
            throw 'local_pfx requires -PublisherSubject matching the CA certificate Subject from devinfo.'
        }
        $PublisherSubject.Trim()
    }
}

$needsSigning = ($Provider -eq 'self_signed_test' -or $Provider -eq 'local_pfx')
if ($needsSigning -and -not $DryRun) {
    if ([string]::IsNullOrWhiteSpace($PfxPath) -or -not (Test-Path -LiteralPath $PfxPath)) {
        throw "Provider '$Provider' requires an ephemeral decrypted PFX file path via -PfxPath."
    }
    $pfxSecretValue = [System.Environment]::GetEnvironmentVariable($PfxPasswordEnvVar)
    if ([string]::IsNullOrEmpty($pfxSecretValue)) {
        throw "Provider '$Provider' requires environment variable '$PfxPasswordEnvVar' to be populated ephemerally."
    }
}

New-Item -ItemType Directory -Force -Path $OutputDir | Out-Null
$bundleStageDir = Join-Path $OutputDir 'bundle_stage'
$symbolsStageDir = Join-Path $OutputDir 'symbols_stage'
New-Item -ItemType Directory -Force -Path $bundleStageDir | Out-Null
New-Item -ItemType Directory -Force -Path $symbolsStageDir | Out-Null

$archs = @(
    @{ Platform = 'x64'; Rid = 'win-x64' },
    @{ Platform = 'ARM64'; Rid = 'win-arm64' }
)

if (-not $DryRun) {
    foreach ($arch in $archs) {
        $archOut = Join-Path $OutputDir $arch.Platform
        New-Item -ItemType Directory -Force -Path $archOut | Out-Null

        Write-Output "Building MSIX for $($arch.Platform) ($($arch.Rid)) version=$msixVersion identity=$identityName..."
        & dotnet publish $appProject `
            -c Release `
            -p:Platform=$($arch.Platform) `
            -p:RuntimeIdentifier=$($arch.Rid) `
            -p:CustomAfterMicrosoftCommonProps=$releaseProps `
            -p:AppxPackageDir="$archOut\" `
            -p:AppxPackageSigningEnabled=false `
            -p:PackageVersion=$msixVersion `
            -p:ApplicationVersion=$msixVersion `
            -p:AppxManifestIdentityName=$identityName `
            -p:AppxManifestPublisher=$resolvedPublisher
        if ($LASTEXITCODE -ne 0) {
            throw "dotnet publish failed for $($arch.Platform) with exit code $LASTEXITCODE."
        }

        Get-ChildItem -Path $archOut -Recurse -Filter '*.msix' | ForEach-Object {
            Copy-Item -LiteralPath $_.FullName -Destination (Join-Path $bundleStageDir "GuildHall_$($msixVersion)_$($arch.Platform).msix") -Force
        }
        Get-ChildItem -Path $archOut -Recurse -Filter '*.pdb' | ForEach-Object {
            $symDest = Join-Path $symbolsStageDir $arch.Platform
            New-Item -ItemType Directory -Force -Path $symDest | Out-Null
            Copy-Item -LiteralPath $_.FullName -Destination (Join-Path $symDest $_.Name) -Force
        }
    }

    $bundlePath = Join-Path $OutputDir "GuildHall_$msixVersion.msixbundle"
    $makeAppx = Get-Command makeappx.exe -ErrorAction SilentlyContinue
    if ($null -eq $makeAppx) {
        throw 'makeappx.exe not found in PATH. Install Windows 11 SDK Build Tools.'
    }
    & $makeAppx.Source bundle /d $bundleStageDir /p $bundlePath /o
    if ($LASTEXITCODE -ne 0) {
        throw "makeappx.exe bundle failed with exit code $LASTEXITCODE."
    }

    # Sign packages & bundle only when provider is self_signed_test or local_pfx.
    if ($needsSigning) {
        $signTool = Get-Command signtool.exe -ErrorAction SilentlyContinue
        if ($null -eq $signTool) {
            throw 'signtool.exe not found in PATH. Install Windows 11 SDK Signing Tools.'
        }

        $targets = @($bundlePath) + @(Get-ChildItem -Path $bundleStageDir -Filter '*.msix' | Select-Object -ExpandProperty FullName)
        $pw = [System.Environment]::GetEnvironmentVariable($PfxPasswordEnvVar)
        try {
            foreach ($target in $targets) {
                $signArgs = @('sign', '/fd', 'SHA256', '/f', $PfxPath, '/p', $pw)
                if ($Provider -eq 'local_pfx') {
                    $signArgs += @('/tr', $TimestampUrl, '/td', 'SHA256')
                }
                $signArgs += $target
                & $signTool.Source @signArgs
                if ($LASTEXITCODE -ne 0) {
                    throw "signtool.exe sign failed for $target with exit code $LASTEXITCODE."
                }

                $verifyArgs = if ($Provider -eq 'local_pfx') { @('verify', '/pa', '/v', $target) } else { @('verify', '/v', $target) }
                & $signTool.Source @verifyArgs
                if ($LASTEXITCODE -ne 0) {
                    throw "signtool.exe verify failed for $target with exit code $LASTEXITCODE."
                }
            }
        }
        finally {
            # Clear secret reference from process scope immediately after signing.
            $pw = $null
        }
    }

    # Archive PDB symbols for WP-186 crash symbolication.
    $symbolsZip = Join-Path $OutputDir "GuildHall_${msixVersion}_symbols.zip"
    if (Test-Path -LiteralPath $symbolsZip) { Remove-Item -LiteralPath $symbolsZip -Force }
    if ((Get-ChildItem -Path $symbolsStageDir -Recurse -File | Measure-Object).Count -gt 0) {
        Compress-Archive -Path (Join-Path $symbolsStageDir '*') -DestinationPath $symbolsZip -Force
    }

    # Write SHA-256 checksums for download verification.
    $checksumLines = Get-ChildItem -Path $OutputDir -File |
        Where-Object { $_.Extension -in @('.msix', '.msixbundle', '.zip') } |
        Sort-Object Name |
        ForEach-Object {
            $hash = (Get-FileHash -LiteralPath $_.FullName -Algorithm SHA256).Hash.ToLowerInvariant()
            "$hash  $($_.Name)"
        }
    Set-Content -LiteralPath (Join-Path $OutputDir 'SHA256SUMS.txt') -Value $checksumLines -Encoding UTF8
}

# Always render & validate GuildHall.appinstaller and download-metadata.json.
& $generateAppInstallerScript `
    -TeamSlug $TeamSlug `
    -MarketingVersion $MarketingVersion `
    -BuildNumber $BuildNumber `
    -Provider $Provider `
    -HubBaseUrl $HubBaseUrl `
    -PublisherSubject $PublisherSubject `
    -OutputDir $OutputDir
if ($LASTEXITCODE -ne 0) {
    throw "generate-appinstaller.ps1 failed with exit code $LASTEXITCODE."
}

Write-Output "WP-157 MSIX packaging complete (provider=$Provider, identity=$identityName, version=$msixVersion, dryRun=$DryRun)."
