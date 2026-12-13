# guild-devinfo Bootstrap Runbook

Spec: Dev Plan §21.3, Master Plan Part 22 (v6).

> **Note:** Steps marked **(person)** require an organization admin, `super_admin`, or `release_manager` with access to the Git host and developer consoles (WP-026, WP-028, WP-029, WP-030). No developer account holder or Git host is hardcoded in Guild Hall v6.

## 1. Roles (person)

1. In Guild Hall **P19 › Roles**, an `admin` or `super_admin` grants `release_manager` (scope `all`) to each release manager (no default holders in v6).
2. Creating GitHub teams (`@<org>/release-managers`, `@<org>/owners`) is optional; if disabled, render `CODEOWNERS` with individual handles using `devinfo codeowners render`.

## 2. Create and Scaffold the Private Repository (person)

1. Create a private repository on your Git host (default suggestion on GitHub: `<org>/guild-devinfo` with wiki and issues disabled).
2. Scaffold the layout locally:
   ```sh
   devinfo init --org <org> --team-domain <domain> --owner member:<id> --out guild-devinfo
   ```
3. Render `CODEOWNERS` (team mode or personal handles):
   ```sh
   devinfo codeowners render --repo guild-devinfo --release-managers @alice,@bob --owners @owner
   ```
4. Protect `main`: require PR + 1 CODEOWNERS approval, dismiss stale reviews, signed commits, required status check `devinfo-verify`, no force-push or deletion.
5. Protect `match/*`: no force-push or deletion, required status check `devinfo-verify`.
6. On GitHub, create and install the dedicated `guildhall-devinfo` GitHub App on `guild-devinfo` only (`contents: write`, `pull_requests: write`, `statuses: write`, restricted by ruleset to `proposal/*` and `match/*`). Configure and test the remote in **P19 › Developer info and signing › Devinfo repository**.

## 3. Configure Age Recipients

1. Each release manager generates a YubiKey-backed age identity (or FileVault-protected `age-keygen -o ~/.config/guild/age-identity.txt`, mode `0600`) and shares only the public `age1...` recipient.
2. Owner generates an offline break-glass identity (`age-keygen`), prints it for the physical safe, deletes the file, and keeps only the public `age1...` recipient.
3. On the hub, initialize the hub identity via `/opt/guildhall/bin/guild-signer identity init` (WP-028) and capture the printed `age1...` public recipient.
4. Populate `keys/recipients.yaml` and regenerate `.sops.yaml`:
   ```sh
   devinfo recipients update --repo guild-devinfo \
     --add hub=<age1...> \
     --add rm-<name>=<age1...> --member member:<id> \
     --add break-glass=<age1...>
   ```

## 4. Seed Encrypted Secrets (person)

1. **MATCH_PASSWORD** (piped via stdin; never passed on argv):
   ```sh
   openssl rand -base64 32 | devinfo secret add --repo guild-devinfo \
     --id apple/match-password --kind match-password \
     --from-stdin --yaml-key MATCH_PASSWORD \
     --owner member:<id> --expires never --rotate-every 365d --used-by '*'
   ```
2. **App Store Connect API keys** (`.p8` encrypted via `--file`, paired with non-secret `.meta.yaml`, then securely delete the local `.p8`). Confirm the Apple developer account in **P19 › Developer info and signing › Apple**.
3. **Android upload keystore** (`keytool -genkeypair -storetype PKCS12 -keyalg RSA -keysize 4096 -validity 10000`), encrypted with `devinfo secret add --kind android-upload-keystore` and `--kind android-keystore-props`. Play service account JSON is needed only when enabling Play internal testing (`distribution.android.play_internal`).
4. **Windows signing (v6)**: defaults to provider `none` ("Unsigned"); no certificate purchase is required at bootstrap. Optionally create a `self_signed_test` certificate in P19 or add a production PFX later (`local_pfx`).

## 5. Register Apps & Pin

1. Register each app:
   ```sh
   devinfo app new guild-hall --repo guild-devinfo \
     --display-en "Guild Hall" --display-zh "百工坊" \
     --platforms ios,macos,tvos,android,windows --owner member:<id>
   ```
2. Run verification locally before opening the PR:
   ```sh
   devinfo verify --repo guild-devinfo --strict
   ```
3. After merge, an admin clicks **Use latest devinfo** in **P19 › Developer info and signing › Overview** to verify and pin `main`.
