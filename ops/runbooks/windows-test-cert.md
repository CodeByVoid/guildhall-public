# Windows Test Certificate & Unsigned Sideloading Runbook

> **Applies to:** Guild Hall v6 Windows builds under `signing.windows.provider` modes `none` (default, **Unsigned**) and `self_signed_test` (**Test-signed, internal only**).
>
> **Audience:** Developers, QA testers, and release managers installing internal Guild Hall Windows builds (`.msix` / `.exe`) prior to purchasing a production CA code-signing certificate (`local_pfx`).
>
> **Spec references:** Master Plan Part 20.0 (R45), Part 22, Dev Plan §21.7.8, WP-193.

---

## 1. Mode A — Provider `none` (Default: Unsigned Builds)

On a fresh Guild Hall hub, `signing.windows.provider` defaults to `none`. Windows `package` and `release` builds succeed without any certificate or developer account confirmation and are labelled **Unsigned** (`未签名`) in P07, P19, and the download page.

> **Expected Windows warning:**
> *"Windows may warn before installing an unsigned app. This is expected for internal builds."*
> （安装未签名应用前，Windows 可能会发出警告。内部构建出现此提示属正常。）

### 1.1 One-Time Setup on Each Developer / Test Machine (Windows 11)

1. Open **Settings › System › For developers** (`ms-settings:developers`).
2. Turn **Developer Mode** **On** (required to sideload unsigned `.msix` packages).
3. Verify PowerShell execution permissions in an **Administrator PowerShell** window.

### 1.2 Installing an Unsigned `.msix` Package

1. Download the `.msix` artifact from the Guild Hall download page (tailnet only) and verify its SHA-256 checksum shown on the page:
   ```powershell
   Get-FileHash .\GuildHall.App.msix -Algorithm SHA256
   ```
2. Open **PowerShell as Administrator** and install with `-AllowUnsigned`:
   ```powershell
   Add-AppxPackage -Path .\GuildHall.App.msix -AllowUnsigned
   ```
   *(Guild Hall automatically adds the required unsigned MSIX publisher OID `OID.2.25.311729368913984317654407730594956997722=1` during packaging when provider is `none`.)*

3. For standalone unsigned `.exe` binaries, if Windows Defender SmartScreen prompts **"Windows protected your PC"**, verify the download came from your team's Guild Hall download page and its SHA-256 matches, then choose **More info › Run anyway**.

---

## 2. Mode B — Provider `self_signed_test` (Test-Signed, Internal Only)

When your team wants Authenticode-verified internal builds without a paid CA certificate yet, switch `signing.windows.provider` to `self_signed_test` in **Admin › Developer info and signing › Windows**.

### 2.1 Generating and Pinning the Hub Test Certificate (Release Manager / Admin)

1. In **Admin › Developer info and signing › Windows**, select **Self-signed test certificate** (`self_signed_test`) and trigger **Create test certificate** (a light job on the hub).
2. Guild Hall generates an in-memory RSA-3072 X.509 code-signing certificate (valid 365 days), wraps it in a PKCS#12 `.pfx` with a random 32-byte password, encrypts both with SOPS/age to your `guild-devinfo` recipients, wipes plaintext memory, and opens a `proposal/windows-test-cert-<YYYYMMDD>` PR in `guild-devinfo` containing:
   - `windows/certs/guild-hall-test.pfx.sops` *(SOPS/age-encrypted PKCS#12)*
   - `windows/certs/guild-hall-test.sops.yaml` *(SOPS/age-encrypted password)*
   - `windows/certs/guild-hall-test.cer` *(public X.509 DER certificate — safe to distribute to test machines)*
   - `windows/certs/guild-hall-test.meta.yaml` *(public subject, thumbprint, and expiry metadata)*
3. Wait for the `devinfo-verify` check on the PR to pass, have a release manager or owner review and merge the PR to `main`, and click **Use latest devinfo** in P19 to advance the hub pin.
4. Click **Test signing** (`TestWindowsSigning`) in P19 and confirm it reports **Test signing passed (Test-signed, internal only)**.
5. Subsequent Windows builds are labelled **Test-signed, internal only** (`测试签名，仅限内部`). The expiry timeline remains in the informational state **"No production certificate configured"** and never raises alerts above `info`.

### 2.2 Trusting `guild-hall-test.cer` on Windows Test Machines

Every Windows test machine must import the public `.cer` **once** so Windows trusts internal test-signed packages. Never distribute or decrypt `.pfx.sops` on developer or test machines.

#### Option 1: Administrator PowerShell (Recommended)

1. Download `guild-hall-test.cer` from **P19 › Developer info and signing › Windows › Download test certificate (.cer)** (or from the pinned `guild-devinfo` repository at `windows/certs/guild-hall-test.cer`).
2. Verify the certificate's SHA-1 thumbprint matches the thumbprint displayed in P19:
   ```powershell
   $cert = New-Object System.Security.Cryptography.X509Certificates.X509Certificate2(".\guild-hall-test.cer")
   $cert | Format-List Subject, Thumbprint, NotBefore, NotAfter
   ```
3. Open **PowerShell as Administrator** and import the certificate into the Local Machine **Trusted People** store (required for MSIX installation) and, if testing Authenticode `.exe` execution without SmartScreen untrusted-root prompts, into **Trusted Root Certification Authorities**:
   ```powershell
   # Required for MSIX sideloading (Dev Plan §21.7.8):
   Import-Certificate -FilePath .\guild-hall-test.cer -CertStoreLocation Cert:\LocalMachine\TrustedPeople

   # Optional — only on dedicated internal test machines if trusting self-signed .exe Authenticode chains:
   Import-Certificate -FilePath .\guild-hall-test.cer -CertStoreLocation Cert:\LocalMachine\Root
   ```
4. Verify the certificate is installed:
   ```powershell
   Get-ChildItem Cert:\LocalMachine\TrustedPeople | Where-Object { $_.Thumbprint -eq $cert.Thumbprint }
   ```
5. Install the test-signed `.msix` normally (no `-AllowUnsigned` flag needed):
   ```powershell
   Add-AppxPackage -Path .\GuildHall.App.msix
   ```

#### Option 2: Windows Certificate Manager GUI (`certlm.msc`)

1. Press `Win + R`, run `certlm.msc`, and accept the UAC prompt.
2. Right-click **Trusted People › Certificates › All Tasks › Import…**.
3. Select `guild-hall-test.cer`, verify it targets **Trusted People**, and complete the wizard.
4. Double-click the imported certificate and verify the **Thumbprint** under the **Details** tab matches P19.

### 2.3 Verifying a Test-Signed Artifact

On a Windows machine with the Windows SDK installed:

```powershell
# Inspect signature & confirm thumbprint matches P19:
signtool.exe verify /v .\GuildHall.App.msix

# On a test machine where guild-hall-test.cer was imported into Cert:\LocalMachine\Root:
signtool.exe verify /pa /v .\GuildHall.App.msix
```

### 2.4 Rotating or Removing the Test Certificate

The self-signed test certificate is valid for **365 days**. At T−30 days (informational notice only), generate a new test certificate via **Create test certificate**, merge the new `proposal/*` PR, advance the pin, and import the updated `guild-hall-test.cer` on test machines.

To remove an expired or retired test certificate from a Windows machine (Administrator PowerShell):

```powershell
$oldThumbprint = "<UPPERCASE_SHA1_THUMBPRINT>"
Get-ChildItem Cert:\LocalMachine\TrustedPeople\$oldThumbprint -ErrorAction SilentlyContinue | Remove-Item
Get-ChildItem Cert:\LocalMachine\Root\$oldThumbprint -ErrorAction SilentlyContinue | Remove-Item
```

---

## 3. Upgrading Later to Production CA Signing (`local_pfx`)

When your team purchases a CA-issued Windows code-signing certificate:

1. Encrypt the production `.pfx` and its password into `guild-devinfo` using `devinfo secret add` (see `ops/devinfo/BOOTSTRAP.md`), merge the PR, and advance the pin.
2. In **Admin › Developer info and signing › Windows**, switch the provider to **Certificate in devinfo (PFX)** (`local_pfx`), point to the devinfo path, and run **Test signing** (which verifies `signtool verify /pa /v` + RFC 3161 timestamping).
3. New Windows builds will be labelled **Signed** (`已签名`) and tracked in `credential_expiries` (T−30, T−14, T−7, T−1 notices).
4. Because the test certificate used the same `publisher_subject` DN (`CN=...`) as the production certificate, existing MSIX package family names remain compatible; members upgrading from an **Unsigned** build should uninstall the unsigned package first before installing the signed MSIX.
