# guild-devinfo Credential & Recipient Rotation Runbook

Spec: Dev Plan §21.10, Master Plan Part 22.12 (v6).

Always run `devinfo verify --repo . --strict` before merging any rotation PR, then advance the hub pin in **P19 › Developer info and signing › Overview › Use latest devinfo**.

| Item | Cadence / Trigger | Procedure |
|---|---|---|
| Apple distribution / development certificates | Yearly (renew at T−30) | Start **P19 › Maintenance › Renew certificates** (two-person approval; solo-mode fallback on one-person hub). Update `expires` in `registry/credentials.yaml` via PR, advance pin, then revoke old cert after next release ships. |
| Apple provisioning profiles | Device/capability change or cert renewal | Start **P19 › Maintenance › Regenerate profiles** (`fastlane match <type> --force_for_new_devices`). |
| App Store Connect API key | Every 180 days or RM departure | Account Holder creates new key; add with `devinfo secret add --id apple/asc-api-keys/<KEY_ID> --kind asc-api-key --file ...` + `.meta.yaml`; update `team.yaml`; PR + pin; validate; revoke old key in ASC; remove old secret in a follow-up PR. |
| APNs auth key | On suspicion (max 2/team) | Create new key; `devinfo secret add`; switch `apns_key` in affected `registry/apps/<key>.yaml`; PR + pin; revoke old key after 24 h of healthy pushes. |
| Android upload keystore | Only on loss or compromise | Generate new PKCS12 keystore (`-validity 10000`), export PEM cert, request upload key reset in Play Console, then `devinfo secret rotate` keystore and props after confirmation; PR + pin. |
| Google Play service account | Every 180 days or RM departure | Create new JSON key in Google Cloud; `devinfo secret rotate --id android/play/<account>-service-account --file new.json`; delete local JSON; PR + pin; verify with Check access; delete old key in Google Cloud. |
| Windows production cert (`local_pfx`) | Per CA (renew at T−30) | Add new PFX + props via `devinfo secret add`, switch `windows.signing_cert` in app registry, PR + pin, run **Test signing** and **Confirm** in P19 › Windows, keep old secret until expiry then remove. |
| Windows test cert (`self_signed_test`) | Yearly (informational) | Trigger **Create test certificate** in P19 › Windows, merge PR + pin, import `.cer` on test machines, remove old secret after expiry. Provider `none` requires no cert. |
| `MATCH_PASSWORD` | Yearly or RM departure | Release manager runs `fastlane match change_password --git_branch match/<TEAM>` locally, then `devinfo secret rotate --id apple/match-password --from-stdin --yaml-key MATCH_PASSWORD`; push match branch, open main PR, advance pin. |
| Hub age identity | Yearly or hub rebuild | On hub: `guild-signer identity rotate`, run `devinfo recipients update --add hub=<new> --remove hub-old`, PR + pin, then `guild-signer identity delete-old`. |
| Member age identity (RM offboarding) | Immediate on departure / role revoke | Run **Remove a release manager** checklist in P19: revoke role & Git access, run `devinfo recipients update --remove rm-<name>` (which prints the exact rotation list from SOPS metadata), PR + pin, then rotate every listed secret (`MATCH_PASSWORD`, ASC keys, Play key, PFX passwords, test accounts). |
| Apple Developer Program membership | Yearly (T−30 reminder) | Owner renews membership and updates `apple.teams[].membership_expires` in `registry/team.yaml` via PR. |
