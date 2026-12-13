<#
.SYNOPSIS
    Renders and validates GuildHall.appinstaller from GuildHall.appinstaller.tmpl (WP-157).

.DESCRIPTION
    Generates the tailnet-hosted /updates/win/GuildHall.appinstaller XML file and download-page
    metadata JSON respecting the active WindowsSigner provider (`none`, `self_signed_test`,
    `local_pfx`, or `external` which is refused with `provider_not_implemented`).
    Contains zero hardcoded certificates, secrets, or credentials.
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

    [string]$TemplatePath = (Join-Path (Split-Path -Parent $PSScriptRoot) 'GuildHall.appinstaller.tmpl'),

    [Parameter(Mandatory = $true)]
    [string]$OutputDir
)

Set-StrictMode -Version Latest
$ErrorActionPreference = 'Stop'

$UnsignedOid = 'OID.2.25.311729368913984317654407730594956997722=1'

if ($Provider -eq 'external') {
    Write-Error 'provider_not_implemented: External Windows signing services are not available in v6 (see docs/signing/windows-external.md).'
    exit 2
}

$parsedHub = $null
if (-not [System.Uri]::TryCreate($HubBaseUrl, [System.UriKind]::Absolute, [ref]$parsedHub)) {
    throw "HubBaseUrl must be an absolute URI: '$HubBaseUrl'."
}
if ($parsedHub.Scheme -ne 'https' -and -not $parsedHub.IsLoopback) {
    throw "HubBaseUrl must use https (or localhost for testing): '$HubBaseUrl'."
}

$cleanVersion = $MarketingVersion.Trim().TrimStart('v', 'V')
$suffixPos = $cleanVersion.IndexOfAny([char[]]@('-', '+'))
if ($suffixPos -ge 0) {
    $cleanVersion = $cleanVersion.Substring(0, $suffixPos)
}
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

$baseClean = $HubBaseUrl.TrimEnd('/')
$appInstallerUri = "$baseClean/updates/win/GuildHall.appinstaller"
$mainBundleUri = "$baseClean/updates/win/GuildHall_$msixVersion.msixbundle"

if (-not (Test-Path -LiteralPath $TemplatePath)) {
    throw "AppInstaller template not found: $TemplatePath"
}

$template = Get-Content -LiteralPath $TemplatePath -Raw -Encoding UTF8
$rendered = $template `
    -replace '\{\{APPINSTALLER_URI\}\}', ([System.Security.SecurityElement]::Escape($appInstallerUri)) `
    -replace '\{\{VERSION\}\}', ([System.Security.SecurityElement]::Escape($msixVersion)) `
    -replace '\{\{IDENTITY_NAME\}\}', ([System.Security.SecurityElement]::Escape($identityName)) `
    -replace '\{\{PUBLISHER\}\}', ([System.Security.SecurityElement]::Escape($resolvedPublisher)) `
    -replace '\{\{MAIN_BUNDLE_URI\}\}', ([System.Security.SecurityElement]::Escape($mainBundleUri))

# Validate XML well-formedness and mandatory WP-157 AppInstaller elements.
[xml]$xmlDoc = $rendered
if ($xmlDoc.DocumentElement.LocalName -ne 'AppInstaller') {
    throw "Invalid AppInstaller XML root: $($xmlDoc.DocumentElement.LocalName)"
}
if (-not $xmlDoc.DocumentElement.Uri.EndsWith('/updates/win/GuildHall.appinstaller')) {
    throw "AppInstaller Uri must end with /updates/win/GuildHall.appinstaller: $($xmlDoc.DocumentElement.Uri)"
}
if ($null -eq $xmlDoc.DocumentElement.MainBundle -or $null -eq $xmlDoc.DocumentElement.UpdateSettings.OnLaunch) {
    throw 'AppInstaller XML missing MainBundle or UpdateSettings/OnLaunch.'
}

New-Item -ItemType Directory -Force -Path $OutputDir | Out-Null
$appInstallerOut = Join-Path $OutputDir 'GuildHall.appinstaller'
[System.IO.File]::WriteAllText($appInstallerOut, $rendered, [System.Text.UTF8Encoding]::new($false))

$smartScreenEn = 'Windows may warn before installing an unsigned app. This is expected for internal builds.'
$smartScreenZh = '安装未签名应用前，Windows 可能会发出警告。内部构建出现此提示属正常。'

$metadata = switch ($Provider) {
    'none' {
        @{
            provider = 'none'
            identityName = $identityName
            publisher = $resolvedPublisher
            version = $msixVersion
            architectures = @('x64', 'ARM64')
            labelEn = 'Unsigned'
            labelZh = '未签名'
            smartScreenEn = $smartScreenEn
            smartScreenZh = $smartScreenZh
            requiresAllowUnsigned = $true
            supportsAutoAppInstallerUpdate = $false
            appInstallerUri = $appInstallerUri
            mainBundleUri = $mainBundleUri
        }
    }
    'self_signed_test' {
        @{
            provider = 'self_signed_test'
            identityName = $identityName
            publisher = $resolvedPublisher
            version = $msixVersion
            architectures = @('x64', 'ARM64')
            labelEn = 'Test-signed, internal only'
            labelZh = '测试签名，仅限内部'
            smartScreenEn = $smartScreenEn
            smartScreenZh = $smartScreenZh
            requiresAllowUnsigned = $false
            supportsAutoAppInstallerUpdate = $true
            appInstallerUri = $appInstallerUri
            mainBundleUri = $mainBundleUri
        }
    }
    'local_pfx' {
        @{
            provider = 'local_pfx'
            identityName = $identityName
            publisher = $resolvedPublisher
            version = $msixVersion
            architectures = @('x64', 'ARM64')
            labelEn = ''
            labelZh = ''
            smartScreenEn = $null
            smartScreenZh = $null
            requiresAllowUnsigned = $false
            supportsAutoAppInstallerUpdate = $true
            appInstallerUri = $appInstallerUri
            mainBundleUri = $mainBundleUri
        }
    }
}

$metaOut = Join-Path $OutputDir 'download-metadata.json'
$metadata | ConvertTo-Json -Depth 4 | Set-Content -LiteralPath $metaOut -Encoding UTF8

Write-Output "Generated $appInstallerOut and $metaOut (provider=$Provider, version=$msixVersion)."
