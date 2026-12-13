#Requires -Version 5.1
<#
.SYNOPSIS
    Guild Hall Windows build node installer (Dev Plan §20.11, Master Plan C15, WP-118).

.DESCRIPTION
    Run in an elevated PowerShell ("Run as administrator").
    Verifies Visual Studio Build Tools (MSBuild), Windows App SDK / Windows SDK (MakeAppx),
    .NET LTS SDK, Git, and Tailscale (`tag:guild-node`), prepares C:\GuildNode with strict ACLs,
    installs `guild-buildd.exe` (with SHA-256 verification and Unblock-File), enrolls the node
    with the hub over pinned TLS 1.3 using a one-time token, registers and starts the Windows
    service `GuildHallNode`, and displays live node status.

.EXAMPLE
    .\install-windows.ps1 `
        -Hub "https://guildhall.tailnet.ts.net:8483" `
        -Token "gnt_..." `
        -Pin "sha256:..." `
        -Name "Alice Win11"
#>

[CmdletBinding()]
param(
    [string]$Hub = "",
    [string]$Token = "",
    [Alias("HubPin", "CaSha256")]
    [string]$Pin = "",
    [string]$Name = $env:COMPUTERNAME,
    [string]$HomeDir = "C:\GuildNode",
    [string]$BinDir = "",
    [string]$BinaryPath = "",
    [string]$DownloadUrl = "",
    [string]$BinarySha256 = "",
    [string]$ServiceName = "GuildHallNode",
    [string]$ServiceAccount = ".\guildnode",
    [int]$CacheCapGB = 30,
    [switch]$TrustedSigning,
    [switch]$NoStart,
    [switch]$SkipChecks,
    [switch]$Uninstall
)

Set-StrictMode -Version Latest
$ErrorActionPreference = "Stop"

function Write-Info([string]$Message) {
    Write-Host "[guild-buildnode] $Message"
}

function Write-WarnLine([string]$Message) {
    Write-Warning "[guild-buildnode] $Message"
}

function Fail([string]$Message) {
    throw "[guild-buildnode] ERROR: $Message"
}

function Test-IsAdministrator {
    $identity = [Security.Principal.WindowsIdentity]::GetCurrent()
    $principal = New-Object Security.Principal.WindowsPrincipal($identity)
    return $principal.IsInRole([Security.Principal.WindowsBuiltInRole]::Administrator)
}

function Get-NodeArch {
    $arch = $env:PROCESSOR_ARCHITECTURE
    if ($env:PROCESSOR_ARCHITEW6432) {
        $arch = $env:PROCESSOR_ARCHITEW6432
    }
    switch ($arch.ToUpperInvariant()) {
        "AMD64" { return "amd64" }
        "ARM64" { return "arm64" }
        default { Fail "Unsupported Windows architecture: $arch (expected AMD64 or ARM64)" }
    }
}

if ([string]::IsNullOrWhiteSpace($BinDir)) {
    $BinDir = Join-Path $HomeDir "bin"
}
$InstalledExe = Join-Path $BinDir "guild-buildd.exe"

if (-not $SkipChecks -and -not (Test-IsAdministrator)) {
    Fail "This script must be run in an elevated PowerShell ('Run as administrator')."
}

# Handle clean uninstall.
if ($Uninstall) {
    Write-Info "Uninstalling Guild Hall Windows build node '$ServiceName'..."
    if (Test-Path $InstalledExe) {
        & $InstalledExe --node uninstall --home $HomeDir --service-name $ServiceName
        if ($LASTEXITCODE -ne 0) {
            Write-WarnLine "guild-buildd --node uninstall exited with $LASTEXITCODE; continuing service cleanup."
        }
    }
    $existingSvc = Get-Service -Name $ServiceName -ErrorAction SilentlyContinue
    if ($existingSvc) {
        if ($existingSvc.Status -ne "Stopped") {
            Stop-Service -Name $ServiceName -Force -ErrorAction SilentlyContinue
        }
        & sc.exe delete $ServiceName | Out-Null
    }
    Write-Info "Uninstall complete."
    exit 0
}

if ([string]::IsNullOrWhiteSpace($Hub))   { Fail "-Hub is required (e.g. https://guildhall.ts.net:8483)" }
if ([string]::IsNullOrWhiteSpace($Token)) { Fail "-Token is required (one-time token from P18 Add build node)" }
if ([string]::IsNullOrWhiteSpace($Pin))   { Fail "-Pin (or -HubPin / -CaSha256) is required" }

$Arch = Get-NodeArch

function Test-Prerequisites {
    Write-Info "Checking Windows build node prerequisites (Dev Plan §20.11, WP-118)..."

    # 1. Visual Studio Build Tools with MSBuild workload via vswhere.exe.
    $vswhere = Join-Path ${env:ProgramFiles(x86)} "Microsoft Visual Studio\Installer\vswhere.exe"
    if (-not (Test-Path $vswhere)) {
        Fail "Visual Studio Build Tools not found (missing $vswhere). Install Visual Studio Build Tools with MSBuild and Windows App SDK workloads."
    }
    $vsPath = & $vswhere -latest -products * -requires Microsoft.Component.MSBuild -property installationPath
    if ([string]::IsNullOrWhiteSpace($vsPath)) {
        Fail "Visual Studio Build Tools is missing the MSBuild component (Microsoft.Component.MSBuild)."
    }
    Write-Info "Visual Studio Build Tools detected: $vsPath"

    $msbuildCandidates = @(
        (Join-Path $vsPath "MSBuild\Current\Bin\amd64\MSBuild.exe"),
        (Join-Path $vsPath "MSBuild\Current\Bin\arm64\MSBuild.exe"),
        (Join-Path $vsPath "MSBuild\Current\Bin\MSBuild.exe")
    )
    $msbuildFound = $msbuildCandidates | Where-Object { Test-Path $_ } | Select-Object -First 1
    if (-not $msbuildFound) {
        Fail "MSBuild.exe not found under $vsPath."
    }
    Write-Info "MSBuild detected: $msbuildFound"

    # 2. Windows App SDK / Windows SDK (MakeAppx.exe for MSIX packaging).
    $kitsBin = Join-Path ${env:ProgramFiles(x86)} "Windows Kits\10\bin"
    $makeAppx = $null
    if (Test-Path $kitsBin) {
        $makeAppx = Get-ChildItem -Path $kitsBin -Filter "makeappx.exe" -Recurse -ErrorAction SilentlyContinue | Select-Object -First 1
    }
    if (-not $makeAppx) {
        $cmdMakeAppx = Get-Command makeappx.exe -ErrorAction SilentlyContinue
        if ($cmdMakeAppx) { $makeAppx = $cmdMakeAppx }
    }
    if (-not $makeAppx) {
        Fail "Windows SDK / Windows App SDK packaging tools (makeappx.exe) not found. Install the Windows 11 SDK and Windows App SDK workload."
    }
    Write-Info "Windows SDK / Windows App SDK MakeAppx detected: $($makeAppx.FullName)"

    # 3. .NET LTS SDK (`dotnet --list-sdks`).
    $dotnetCmd = Get-Command dotnet -ErrorAction SilentlyContinue
    if (-not $dotnetCmd) {
        Fail ".NET LTS SDK not found on PATH. Install .NET LTS SDK (e.g. winget install --id Microsoft.DotNet.SDK.10 -e)."
    }
    $sdks = & dotnet --list-sdks
    if (-not $sdks -or $sdks.Count -eq 0) {
        Fail "No .NET SDKs detected via 'dotnet --list-sdks'. Install a .NET LTS SDK."
    }
    $hasLTS = $false
    foreach ($line in $sdks) {
        if ($line -match '^(8|10)\.\d+\.\d+') {
            $hasLTS = $true
        }
    }
    if (-not $hasLTS) {
        Write-WarnLine "Installed .NET SDKs ($($sdks -join '; ')) do not include an even-numbered LTS SDK (8.x or 10.x)."
    } else {
        Write-Info ".NET LTS SDK detected: $($sdks -join '; ')"
    }

    # 4. Git for Windows.
    if (-not (Get-Command git -ErrorAction SilentlyContinue)) {
        Fail "Git for Windows not found on PATH. Install Git for Windows before enrolling."
    }
    Write-Info "Git detected: $(& git --version)"

    # 5. Tailscale connected with tag:guild-node.
    if (-not (Get-Command tailscale -ErrorAction SilentlyContinue)) {
        Fail "Tailscale CLI not found. Install Tailscale and join with: tailscale up --advertise-tags=tag:guild-node"
    }
    try {
        $tsStatus = & tailscale status --json | ConvertFrom-Json
        if ($tsStatus.BackendState -ne "Running") {
            Write-WarnLine "Tailscale backend state is '$($tsStatus.BackendState)'. Join with: tailscale up --advertise-tags=tag:guild-node"
        } else {
            Write-Info "Tailscale connected as $($tsStatus.Self.HostName)."
        }
    } catch {
        Write-WarnLine "Could not query Tailscale status; verify tag:guild-node is active."
    }
}

function Initialize-NodeDirectories {
    Write-Info "Preparing node directories under $HomeDir..."
    foreach ($sub in @($HomeDir, $BinDir, (Join-Path $HomeDir "jobs"), (Join-Path $HomeDir "cache"), (Join-Path $HomeDir "run\logs"), (Join-Path $HomeDir "certs"))) {
        New-Item -ItemType Directory -Force -Path $sub | Out-Null
    }

    if (Test-IsAdministrator) {
        # Restrict ACLs to SYSTEM, Administrators, and the dedicated service account (Dev Plan §20.11 step 4).
        $acctName = $ServiceAccount.TrimStart(".\")
        $acctExists = Get-LocalUser -Name $acctName -ErrorAction SilentlyContinue
        if ($acctExists) {
            & icacls $HomeDir /inheritance:r /grant:r "${acctName}:(OI)(CI)F" "Administrators:(OI)(CI)F" "SYSTEM:(OI)(CI)F" | Out-Null
        } else {
            & icacls $HomeDir /inheritance:r /grant:r "Administrators:(OI)(CI)F" "SYSTEM:(OI)(CI)F" | Out-Null
            Write-WarnLine "Local user '$acctName' not found; ACLs granted to Administrators and SYSTEM only."
        }
    }
}

function Install-BuilddBinary {
    $tmpPath = Join-Path $BinDir ".guild-buildd.tmp.exe"
    if (Test-Path $tmpPath) {
        Remove-Item -Force $tmpPath
    }

    if (-not [string]::IsNullOrWhiteSpace($BinaryPath)) {
        if (-not (Test-Path $BinaryPath)) {
            Fail "Local binary not found: $BinaryPath"
        }
        Copy-Item -Path $BinaryPath -Destination $tmpPath -Force
    } else {
        $dlUrl = $DownloadUrl
        if ([string]::IsNullOrWhiteSpace($dlUrl)) {
            $hubBase = $Hub.TrimEnd("/")
            $dlUrl = "$hubBase/downloads/guild-buildd-windows-$Arch.exe"
        }
        Write-Info "Downloading guild-buildd.exe for windows/$Arch..."
        if ($Pin -like "sha256//*") {
            & curl.exe --fail --silent --show-error --insecure --pinnedpubkey $Pin -o $tmpPath $dlUrl
            if ($LASTEXITCODE -ne 0) {
                Fail "Failed to download guild-buildd.exe with pinnedpubkey from $dlUrl"
            }
        } else {
            Invoke-WebRequest -Uri $dlUrl -OutFile $tmpPath -UseBasicParsing
        }
    }

    if (-not [string]::IsNullOrWhiteSpace($BinarySha256)) {
        $actual = (Get-FileHash -Path $tmpPath -Algorithm SHA256).Hash.ToUpperInvariant()
        $expected = $BinarySha256.Trim().ToUpperInvariant()
        if ($actual -ne $expected) {
            Remove-Item -Force $tmpPath
            Fail "SHA-256 verification failed for guild-buildd.exe (got $actual, want $expected)"
        }
        Write-Info "Verified guild-buildd.exe SHA-256 checksum."
    }

    Unblock-File -Path $tmpPath -ErrorAction SilentlyContinue
    Move-Item -Path $tmpPath -Destination $InstalledExe -Force
    Write-Info "Installed guild-buildd.exe to $InstalledExe"
}

if (-not $SkipChecks) {
    Test-Prerequisites
}

Initialize-NodeDirectories
Install-BuilddBinary

# Enroll node (never print the one-time token).
Write-Info "Enrolling Windows build node '$Name' with hub $Hub..."
$enrollArgs = @(
    "--node", "enroll",
    "--home", $HomeDir,
    "--hub", $Hub,
    "--token", $Token,
    "--pin", $Pin,
    "--name", $Name,
    "--os", "windows",
    "--cache-cap-gb", "$CacheCapGB"
)
if ($TrustedSigning) {
    $enrollArgs += "--trusted-signing"
}
& $InstalledExe @enrollArgs
if ($LASTEXITCODE -ne 0) {
    Fail "Node enrollment failed with exit code $LASTEXITCODE"
}

# Register and start the Windows service `GuildHallNode`.
Write-Info "Registering Windows service '$ServiceName'..."
$svcArgs = @(
    "--node", "service", "install",
    "--home", $HomeDir,
    "--binary", $InstalledExe,
    "--service-name", $ServiceName
)
if ($NoStart) {
    $svcArgs += "--no-start"
}

$acctName = $ServiceAccount.TrimStart(".\")
if (Get-LocalUser -Name $acctName -ErrorAction SilentlyContinue) {
    $svcArgs += @("--account", $ServiceAccount)
}

& $InstalledExe @svcArgs
if ($LASTEXITCODE -ne 0) {
    Fail "Windows service registration failed with exit code $LASTEXITCODE"
}

Write-Info "Verifying node status..."
& $InstalledExe --node status --home $HomeDir --service-name $ServiceName
Write-Info "Done! Windows build node '$Name' is installed."
