# Guild Hall error reasons

Every RPC error is a Connect error code plus a `reason` in `ErrorDetail` (`common.proto`). On the wire,
in `build_job.end_reason` and in Connect error details, a reason is **lower_snake** (R1). Documents may
write the same name in UPPER_SNAKE for readability (`PROFILE_EXCEEDS_HARDWARE` is
`profile_exceeds_hardware`). Every reason the backend emits is listed here; adding one is an additive
contract change (Dev Plan §2.5). Clients map each reason to an i18n text and show upper-case codes only
where the v5 design does.

Sources: Dev Plan §2.2, §2.3.1, §2.6, §4, §19–§21, WP-008 steps 4 and 5; Master Plan Part 20 C1, C9,
C17, C35; R1, R13, R14, R23, R44, R50, R56.

Format: `reason` | meaning | raised by. A reason with a parameter is written `name:<param>`.

## unauthenticated

| Reason | Meaning | Raised by |
|---|---|---|
| `token_expired` | Access token expired or roles changed (`roles_version`); the client refreshes. | api (C1) |
| `device_revoked` | Device revoked, or an old refresh token was reused (theft detection). | api, identity |
| `reauth_required` | Mobile or H5 emergency action (or a two-person approval there) without a fresh re-authentication proof (§2.2 step 9). | api reauth gate |

## permission_denied

| Reason | Meaning | Raised by |
|---|---|---|
| `role` | The caller's roles do not allow the method at that scope. | policy (C7) |
| `private_thread` | A private thread is creator-only for every role, owner and super_admin included. | policy, stream |
| `red_line` | The action is a red line decided in the Chairman's Feishu flow. | policy |
| `policy:<name>` | A named policy rule refused the action. | policy |
| `not_provisioned` | The Feishu user has no member row ("Ask an admin to add you to Guild Hall"). | identity |
| `member_deactivated` | The member is deactivated. | identity |
| `super_admin_only` | The action needs `super_admin` (for example granting `admin`). | policy |
| `owner_only` | The action needs the owner (for example starting an ownership transfer). | policy |
| `self_confirm` | The initiator tried to confirm their own two-person action. | twoperson |
| `self_grant` | A member tried to grant a role to themselves (outside solo mode and first run). | policy |
| `grant_not_allowed` | The caller may not grant or revoke that role at that scope. | policy |
| `desktop_required` | Admin-grade mutation from iOS, iPadOS, Android or H5 that is not an emergency action ("Continue on desktop"). | api client gate |
| `release_manager_required` | The action needs the `release_manager` role (release sign-off, signing screens). | policy |
| `devinfo_path_not_allowed` | `devinfo.propose_registry_change` touched a path outside the allowed list. | mcp, signer |

## invalid_argument

| Reason | Meaning | Raised by |
|---|---|---|
| `setting_invalid:<key>` | A setting value failed validation; `field_errors` lists the fields. | settings |
| `window_invalid` | Exclusive window value invalid; `field_errors[].reason` is `too_short`, `too_long`, `start_equals_end` or `bad_days`. | settings, buildq |
| `url_invalid` | A remote URL is not a valid Git, S3 or HTTPS URL. | archive/remote, backup/targets, devinfo |
| `secret_required` | The chosen auth kind needs a write-only secret that was not sent. | archive/remote, backup/targets, cloudrunner |
| `template_missing_project` | Archive URL template without `{project}` (layout `repo_per_project`). | archive/remote |

## not_found

No reasons; the message names the entity kind.

## already_exists

| Reason | Meaning | Raised by |
|---|---|---|
| `client_msg_id` | A message with this `client_msg_id` exists; the original message is returned. | relay |
| `node_name_taken` | A build node with this name exists. | nodes |

## aborted

| Reason | Meaning | Raised by |
|---|---|---|
| `version_conflict` | `expected_version` is stale; the detail carries the current entity. | every versioned edit, settings |

## failed_precondition

| Reason | Meaning | Raised by |
|---|---|---|
| `thread_busy_for_steer` | Steering is not possible right now. | relay |
| `lock_held` | The branch lock is held by another turn. | locks |
| `stale_fencing_token` | A git or outbox operation used an expired lock's fencing token. | locks, git |
| `unrecorded_commit` | A pushed commit was not recorded by the post-commit hook. | git |
| `secret_detected` | gitleaks found a secret in the patch. | git |
| `client_too_old` | The client is older than the minimum version; the detail carries the update URL. | api version gate |
| `hub_recovering` | Recovery (Master Plan 11.4) is still running. | api |
| `secrets_locked` | The login keychain is locked or unavailable; reads continue in degraded mode until an admin unlocks it (Dev Plan §16.5, ADR 0080). | secrets, providers, tokens |
| `kill_switch` | The kill switch blocks the action. | turns, buildq |
| `terms_check_missing` | A subscription account bound to a multi-member project lacks a recorded terms check. | providers |
| `profile_limit` | The action exceeds a cap of the hub profile. | profile, limits |
| `profile_exceeds_hardware` | A forced profile is larger than the hardware (start-up and SetHubProfile). | profile |
| `no_windows_builder` | A Windows job has no Windows VM or Windows node able to run it. | buildq |
| `no_trusted_windows_signer` | A Windows signing job has no trusted Windows node. | buildq, signer |
| `no_windows_signing_route` | The selected Windows provider cannot sign anywhere on this hub (8 GB without a trusted Windows node). | signer |
| `no_heavy_builder` | A `node_required` job on an 8 GB hub with no capable node and no enabled cloud runner; fails at submit. | buildq |
| `heavy_window` | A heavy job waits for the exclusive window or a build node (wait reason; "Waiting for the heavy-job window ({start}) or a build node"). | buildq |
| `node_offline` | The pinned node is offline (wait reason and job end reason). | buildq, nodes |
| `signing_not_allowed` | A signing kind on a ref that is not a protected branch or release tag. | buildq, signer |
| `signing_not_allowed_here` | A signing job routed to a slot that may not sign (untrusted node, cloud runner, `upload` on a node). | buildq, nodes |
| `devinfo_pin_unverified` | The devinfo pin has no passed verify for the commit a signing job needs. | signer |
| `signoff_required` | A `release` or `upload` job is Held until a release manager signs off (R6). | buildq |
| `developer_account_unconfirmed` | A signing job for a platform whose developer account is not `confirmed`; the detail carries `platform` and a link to P19 › Developer info and signing. | devaccounts, buildq |
| `channel_disabled` | `upload_to: play-internal` while Google Play internal testing is off. | buildq |
| `privacy_ack_required` | The member has not acknowledged the current privacy notice. | api privacy gate |
| `crash_reports_off` | Crash report refused: the admin master switch is off or the member opted out. | diagnostics |
| `owner_cannot_be_deactivated` | Nobody can deactivate the owner. | members |
| `owner_protected` | The owner's `super_admin` grant cannot be revoked before an ownership transfer. | policy |
| `last_super_admin` | Revoking the last `super_admin` is refused. | policy |
| `transfer_target_invalid` | The ownership transfer target is not an active `super_admin`. | members |
| `transfer_expired` | The ownership transfer passed its 24 h expiry. | members |
| `ownership_transfer_pending` | Another ownership transfer is already pending. | members |
| `two_person_pending` | The same two-person action already waits for confirmation. | twoperson |
| `runner_untested` | Enabling a cloud runner without a passed test. | cloudrunner |
| `check_required` | Confirming a developer account without a passed check in the last 24 h. | devaccounts |
| `check_stale` | The last passed check is older than allowed. | devaccounts |
| `test_required` | Finishing setup step 8 or 9 without a passed test in the last hour. | setup |
| `test_running` | A test of the same subject is already running. | owner of the subject |
| `provider_not_implemented` | Windows signing provider `external` selected in v6. | signer |
| `wall_on_hub` | Wall pairing or `/wall/` from the hub itself on an 8 GB hub; clients show `admin.walls.onHub`, never the code. | auth, wall |
| `no_heavy_jobs` | "Run heavy jobs now" while no job waits for the window. | buildq |
| `window_not_needed` | "Run heavy jobs now" while the window is not needed. | buildq |
| `no_release_manager` | A release job while nobody holds `release_manager`. | buildq |

## resource_exhausted

| Reason | Meaning | Raised by |
|---|---|---|
| `rate_limit` | A token bucket is empty; `retry_after_ms` is set. | api |
| `budget_cap` | A budget cap is reached. Fires **only** when a cap is set on that scope (R50); with every budget Unlimited it never occurs. | providers, turns |
| `quota` | A provider quota is exhausted. | providers |
| `disk_guard` | The disk guard pauses intake. | disk, buildq |
| `memory_guard` | The memory guard pauses intake. | mempressure |
| `body_too_large` | RPC body over 4 MiB. | api |
| `queue_full` | Too many queued messages in a thread. | relay |

## unavailable

| Reason | Meaning | Raised by |
|---|---|---|
| `backend_down` | The executor backend is not available. | turns |
| `hermes_starting` | Hermes is starting. | adapters |
| `feishu_unreachable` | Feishu cannot be reached. | feishu |
| `store_busy` | The store write queue is full; retry after `retry_after_ms`. | store |

## deadline_exceeded, internal

No reasons. `internal` is logged with a correlation ID shown to the user.

## Build job end and wait reasons

`build_job.end_reason` and `build_job.waiting_reason` use the same lower_snake names. Besides the
`failed_precondition` reasons above that also end or hold jobs (`no_windows_builder`,
`no_trusted_windows_signer`, `no_heavy_builder`, `developer_account_unconfirmed`, `signing_not_allowed`,
`devinfo_pin_unverified`, `heavy_window`, `node_offline`):

| Reason | Meaning |
|---|---|
| `memory_budget_exceeded` | The job was killed by the memory budget (R56). |
| `bundle_too_large` | The git bundle for a node is larger than 2 GiB. |
| `toolchain_missing` | The pinned toolchain is not installed on the slot. |
| `prepare_failed` | Source snapshot, VM start or bundle transfer failed. |
| `power` | Waiting: the hub is on UPS battery. |
| `exclusive_window` | Turn wait reason: coding turns wait for the end of the window. |
| `devinfo_pin_missing` | No devinfo pin exists. |
| `devinfo_fetch_failed` | The devinfo fetch failed and the job needs a newer commit. |
| `devinfo_verify_failed` | Devinfo verify failed at the pinned commit. |
| `devinfo_app_unknown` | The app key is not in the devinfo registry. |
| `match_readonly_failed` | `match` in read-only mode could not fetch certificates and profiles. |
| `credential_expired` | A needed certificate, profile or key has expired. |
| `signing_ticket_invalid` | The single-use signing ticket was missing, used or forged. |
| `signing_approval_required` | A release or upload has no approval or sign-off. |
| `signing_ref_not_allowed` | The commit is not on a protected branch or release tag. |
| `signing_node_not_trusted` | A signing job reached a node without `trusted_signing`. |
| `signer_key_unavailable` | The hub age identity could not be read. |
| `signer_cleanup_failed` | Signing clean-up (RAM disk, temporary keychain) did not finish. |
| `windows_signing_test_failed` | The Windows provider's last Test signing did not pass, or the provider changed since. |
| `node_cert_revoked` | The node's certificate was revoked while it held the job. |
| `external_signing_refused` | Windows provider `external` refused the request (extension point). |
| `external_signing_timeout` | Windows provider `external` did not answer in time (extension point). |

## Aliases (never emitted)

Some spec sections spell the same condition differently. The backend emits only the canonical reason;
clients treat an alias as its canonical reason. ADR 0013 records the choice.

| Alias | Canonical | Where the alias appears |
|---|---|---|
| `privacy_notice_required` | `privacy_ack_required` | WP-008 step 5 [A], WP-185 |
| `two_person_required` | `self_confirm` | WP-008 step 5 [A], WP-180 acceptance (c) |
| `self_approval` | `self_confirm` | Master Plan C1 |
| `transfer_pending` | `ownership_transfer_pending` | Master Plan C7 |
| `account_deactivated` | `member_deactivated` | Master Plan C7, C9 |
| `check_not_passed` | `check_required` | Master Plan C1 |
| `last_check_failed` | `check_required` | Master Plan Part 22 |
| `provider_not_available` | `provider_not_implemented` | Master Plan Part 22 |
| `windows_provider_not_implemented` | `provider_not_implemented` | Dev Plan §21.22 [A] |
| `step_up_required` | `reauth_required` | Master Plan C7 |
| `setting_version_conflict` | `version_conflict` (code `aborted`) | Master Plan C7, C9 |
| `failed_precondition/version_conflict` | `aborted/version_conflict` | Master Plan C9 |
| `not_release_manager` | `release_manager_required` | Master Plan C35 |
| `play_channel_disabled` | `channel_disabled` (RPC errors) | Dev Plan §21.22 [A] |
