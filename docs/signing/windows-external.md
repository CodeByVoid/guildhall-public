# Windows External Signing Provider (`external`) — Extension Point Specification

> **Status in Guild Hall v6:** Documented extension point only — **not implemented and not selectable in v6**.
> Selecting `external` via `SigningService.SetWindowsSigningProvider` or `SettingsService.UpdateSettings` returns `failed_precondition` with canonical error reason `provider_not_implemented`.
>
> **Normative references:** Master Plan Part 20.0 (R45), Master Plan Part 20 C17, Master Plan Part 22, Dev Plan §21.7.8, `contracts/errors.md`, WP-193.

---

## 1. Purpose

Guild Hall abstracts Windows Authenticode signing behind the `signer.WindowsSigner` Go interface (`backend/internal/signer/windows.go`) so teams can start with `none` (Unsigned) or `self_signed_test`, adopt `local_pfx` when a CA-issued code-signing certificate is obtained, and later plug in a cloud or hardware security module (HSM) signing service (such as Azure Trusted Signing, DigiCert KeyLocker, AWS KMS / CloudHSM, or a corporate signing gateway) without modifying `buildq`, `buildrun`, or client screens.

Under the `external` provider, **no private key material ever leaves the signing service** — neither the hub, nor a trusted Windows build node, nor `guild-devinfo` holds the private key. Only the SHA-256 Authenticode digest of the artifact crosses the wire.

---

## 2. Configuration Shape (`signing.windows.external`)

Saved only once a concrete `external` provider implementation is shipped in a future version. Secret credentials live strictly under `secrets/` (`secret_ref`) and are write-only in the UI and RPCs; they are never stored in `guild-devinfo`, never returned by any RPC, and never logged.

```yaml
# Hub setting: signing.windows.external (non-secret references only)
endpoint: https://sign.example.com/v1          # HTTPS only; TLS host/SPKI pinned on first passing TestWindowsSigning
auth:
  kind: mtls                                   # "mtls" | "oauth_client_credentials" | "api_key"
  secret_ref: secrets/winsign-external.json    # stored via internal/secrets; write-only in P19, never returned
key_id: "prod-authenticode-2026"               # identifier of the signing key at the external service
cert_chain_ref: windows/certs/prod-chain.meta.yaml  # public X.509 certificate chain (leaf first) in devinfo for /f and Expiry()
timestamp_url: https://timestamp.digicert.com  # RFC 3161 SHA-256 timestamp server URL
timeouts:
  connect_s: 10                                # TCP + TLS handshake timeout (seconds); hard ceiling 30 s
  request_s: 120                               # per-digest signing HTTP request timeout (seconds)
retries:
  max_attempts: 2                              # retry ONLY on 5xx or transport timeouts; NEVER retry 4xx
  backoff_s: [2, 8]                            # deterministic exponential backoff delays (seconds)
```

### Configuration Validation Rules

1. `endpoint` MUST use `https://` and MUST NOT embed userinfo (`user:pass@host`).
2. `auth.kind` MUST be one of `mtls`, `oauth_client_credentials`, or `api_key`.
3. `auth.secret_ref` MUST resolve through `internal/secrets` (never a raw token or private key inside `hub_setting` or `guild-devinfo`).
4. `cert_chain_ref` MUST point to a public non-secret `.meta.yaml` file at the pinned `guild-devinfo` commit containing the PEM/DER certificate chain (leaf first) with `ExtKeyUsageCodeSigning`.
5. `timestamp_url` MUST be a valid `http://` or `https://` RFC 3161 timestamp authority URL.

---

## 3. Digest-Signing Call Contract

Because the artifact binary (MSIX / EXE / DLL) can be tens or hundreds of megabytes, signing uses Authenticode digest signing so the artifact never leaves the build route (hub VM or trusted Windows node):

### Step-by-Step Flow

1. **Extract Authenticode digest** on the Windows build route (`guild-winagent`):
   ```powershell
   signtool.exe sign /dg "<ephemeral_dir>" /fd SHA256 /f "<leaf.cer>" "<artifact>"
   ```
   This produces `<ephemeral_dir>\<artifact>.dig` containing the base64-encoded SHA-256 Authenticode digest.

2. **Request remote signature** from `guild-signer` (`POST {endpoint}/sign`):
   - **Headers:**
     - `Content-Type: application/json`
     - `Idempotency-Key: <sha256(job_id + ":" + digest_b64)>`
     - Auth header or mTLS client certificate per `auth.kind`
   - **Request body (JSON):**
     ```json
     {
       "key_id": "prod-authenticode-2026",
       "digest_alg": "SHA256",
       "digest_b64": "<base64-encoded 32-byte SHA-256 Authenticode digest>",
       "artifact_name": "GuildHall.App.msix",
       "job_id": "job_01J...",
       "idempotency_key": "<hex sha256(job_id + ':' + digest_b64)>"
     }
     ```
   - **Success response (`200 OK`, JSON):**
     ```json
     {
       "signature_b64": "<base64-encoded PKCS#7 SignedData / raw digest signature>",
       "certificate_chain_pem": [
         "-----BEGIN CERTIFICATE-----\n...\n-----END CERTIFICATE-----"
       ],
       "audit_id": "ext-sign-9f8e7d6c"
     }
     ```
   - The returned `audit_id` (non-secret) is recorded alongside the artifact name in `signing_events.files_json` and the `signing.decrypt` / signing audit entry.

3. **Ingest signature** into the artifact on the Windows build route:
   Write `<signature_b64>` to `<ephemeral_dir>\<artifact>.dig.signed`, then run:
   ```powershell
   signtool.exe sign /di "<ephemeral_dir>" "<artifact>"
   ```

4. **Apply RFC 3161 timestamp**:
   ```powershell
   signtool.exe timestamp /tr "<timestamp_url>" /td SHA256 "<artifact>"
   ```

5. **Verify chain and timestamp** (identical to `local_pfx`):
   ```powershell
   signtool.exe verify /pa /v "<artifact>"
   ```

6. **Ephemeral cleanup**:
   Zero and delete `<ephemeral_dir>` immediately on both success and error paths.

---

## 4. Timeouts, Retries, and Crash Semantics

| Parameter | Default | Rule |
|---|---|---|
| Connect timeout (`connect_s`) | `10 s` (max `30 s`) | Bounds DNS + TCP + TLS handshake. |
| Request timeout (`request_s`) | `120 s` | Bounds a single `POST {endpoint}/sign` round-trip; always clamped by remaining build job timeout. |
| Retry count (`retries.max_attempts`) | `2` | Retries ONLY on HTTP `5xx`, HTTP `429` (respecting `Retry-After` if within budget), or transport timeout. |
| Backoff schedule | `2 s`, then `8 s` | Deterministic jittered backoff between retries. |
| HTTP `4xx` (except `429`) | **0 retries** | Fails immediately with `external_signing_refused`. |
| Crash during `Sign` | **No automatic replay** | Follows Guild Hall outbox rule (Master Plan Part 11.4): an interrupted signing job transitions to `Interrupted` and waits for human action; `idempotency_key` protects against accidental duplicate signatures on network retry within a single attempt. |

---

## 5. Error Mapping

All error reasons use canonical `lower_snake` names registered in `contracts/errors.md` (R1):

| Condition | Connect / Job Failure Reason | Job / RPC Outcome | Alert Ceiling |
|---|---|---|---|
| `external` selected in v6 (`SetWindowsSigningProvider` or `UpdateSettings`) | `provider_not_implemented` (`failed_precondition`) | RPC refused; active provider unchanged | None |
| `external` invoked via `WindowsSigner.Sign` / `Expiry` in v6 | `provider_not_implemented` | Job fails before preparing | None |
| External service returns HTTP `400`, `401`, `403`, `404`, `422` | `external_signing_refused` | Build job ends `Failed` (scrubbed error text, zero credentials) | `warning` max |
| External service returns `5xx` or times out after all retries | `external_signing_timeout` | Build job ends `Failed` | `warning` max |
| `signtool verify /pa` fails on returned signature | `windows_signing_test_failed` | Build job ends `Failed` | `warning` max |
| Leaf certificate in `cert_chain_ref` expired | `credential_expired` | Blocked before signing; tracked in `credential_expiries` | Normal T-30..T-1 expiry schedule |

---

## 6. Implementing the Extension Point (Post-v6)

Adding a real `external` provider requires changes in only one package plus the P19 config form:

1. Implement `signer.WindowsSigner` (`Kind() == "external"`):
   - `Sign(ctx, artifactPath)`: executes §3 above using credentials read via `internal/secrets` (wiped immediately) and scrubs all HTTP / `signtool` logs through `signer.LogScrubber`.
   - `Test(ctx)`: signs an ephemeral `guild-sign-probe.exe`, runs `signtool verify /pa /v`, verifies the timestamp server, deletes the probe, and returns `WindowsTestResult`.
   - `Expiry(ctx)`: parses the leaf X.509 certificate from `cert_chain_ref` (or the chain returned by the service) and returns its `NotAfter` so `credential_expiries` monitors it on the standard T−30, T−14, T−7, T−1 schedule.
2. Register the implementation in `signer.NewWindowsSigner` (`backend/internal/signer/windows.go`).
3. Allow `"external"` in `settings.validateWindowsProviderSetting` (`backend/internal/settings/registry.go`) and `WindowsSigningService.SetProvider` (`backend/internal/signer/windows_service.go`) once the implementation and end-to-end tests against a fake signing endpoint pass.
4. Enable the P19 › Developer info and signing › Windows selector option and config form.
