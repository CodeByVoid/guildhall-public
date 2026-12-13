# Guild Hall Phase 4 Scale-Out Runbook

> **Applies to:** Guild Hall v6 (`guildd` + remote build nodes + cloud runners + optional separate control machine)  
> **Spec references:** Master Plan 13.6, Part 17 Phase 4, Part 20 C12/C15/C16, Part 21.14–21.15; Dev Plan §20, §22 (WP-402); Rules R7, R8, R9, R14, R26, R27, R42, R43, R56  
> **Hub root (`$GH`):** `/Users/guildhall/GuildHall` (user `guildhall`)

---

## 1. Scale-Out Triggers & Decision Matrix

Scale out **only when measured load crosses a trigger** (Master Plan 13.6, Part 21.14). Inspect Prometheus metrics on `http://127.0.0.1:9480/metrics` and **P18 › Health and alerts / Queue and nodes**:

| Trigger (Master Plan 13.6) | Threshold | Observation Window | First Action |
|---|---|---|---|
| Build queue wait | `guildhall_buildq_wait_seconds` p95 **> 15 min** | 5 consecutive working days | Stage 1: Add build node (`overflow: true`) or enable cloud runner |
| Hub memory pressure | `hub_memory_pressure` at `warn` or above **> 2 h/day** | Sustained multi-day | Stage 1 (offload heavy builds) -> Stage 2 (16 GB+ hub) |
| Hub disk pressure | Disk **> 80 %** after Level 2 clean-up | 3 consecutive days | Stage 1 (offload build caches) -> Stage 2 (`disk-normal` >= 512 GB) |
| Team growth | Active members **> 10** | Sustained | Stage 2 (16 GB+ hub) -> Stage 3 (`topology: control_only`) |

### Progressive Scale-Out Order (Never Skip Steps)

1. **Stage 1 (Cheapest relief):** Add one or more always-on build nodes (`guild-buildd --node`) via **P18 › Queue and nodes › Add build node** (`overflow: true`), or enable a GitHub Actions cloud runner (PROP-A3).
2. **Stage 2 (8 GB baseline -> 16 GB+ hub):** Restore the latest verified backup onto a 16 GB/24 GB Mac mini (`ops/runbooks/restore.md`). Keep the 8 GB Mac mini as the **WP-034 phase-exit reference machine** and/or repurpose it as an overflow build node.
3. **Stage 3 (Separate control machine — `topology: control_only`):** Dedicate one always-on machine exclusively to `guildd` + Hermes + database (`local_build_slots: 0`), routing **100 % of builds** to the remote build node pool and enabled cloud runners.
4. **Stage 4 (Database & HA scale-out):** If SQLite single-writer contention appears on a dedicated control machine (> 25 active members or sustained write latency > 50 ms p95), migrate storage behind `internal/store` interfaces to PostgreSQL over Tailscale TLS, then adopt active/standby `guildd`.

> **Non-negotiable invariants across every stage:**
> - **1 build job at a time per build node** (and at most 1 on the hub in `all_in_one`; **0** on the hub in `control_only`).
> - **Tailscale-only listeners:** `http.addr` and `metrics.listen` bind loopback only; Tailscale Funnel stays OFF.
> - **Signing isolation:** Signing jobs (`package` signed, `release`, `signing_maintenance`) run ONLY on the hub (in `all_in_one`) or on non-Linux nodes marked `trusted_signing: true` with a registered `guild-devinfo` age recipient — NEVER on Linux nodes and NEVER on cloud runners.
> - **WP-034 8 GB gate:** Every hub software release must continue passing the §19.11 lean load test on the 8 GB reference machine.

---

## 2. Stage 1 — Adding Overflow Build Nodes (macOS / Windows / Linux)

Use the in-app wizard in **P18 › Queue and nodes › Add build node** (WP-190). Never copy certificates or tokens by hand outside the wizard flow.

### 2.1 Prerequisites on the Candidate Node

- Joined to the team Tailscale tailnet (`tailscale status` healthy).
- Dedicated non-admin service user (`guildnode` on macOS/Linux, dedicated standard account on Windows).
- Toolchains matching `.guildhall/toolchains.yml` (Xcode + Simulator runtimes on macOS; MSBuild / Windows SDK on Windows; JDK + Android SDK on Linux/macOS).
- Free disk headroom **>= 30 %** (nodes automatically stop taking jobs at >= 85 % full, R26).

### 2.2 Registration & Overflow Activation

1. In **P18 › Queue and nodes**, click **Add build node**:
   - Choose OS (`macos`, `windows`, or `linux`), name (e.g. `mac-mini-build-02`), and owner member.
   - Copy the single-use registration command (valid 15 minutes, mTLS client certificate issued by the hub's node CA).
2. Run the setup command on the node (`ops/node-setup/macos.md`, `windows.md`, or `linux.md`), then run the wizard's **Smoke job** check.
3. Enable overflow routing for standard/compile/test jobs when hub wait grows:
   - In **P18 › Queue and nodes**, open the node row -> enable **`overflow: true`**.
   - Keep `trusted_signing: false` unless this node is physically secured and intended to run signed `package`/`release` jobs.
4. *(Optional, for signed builds on a trusted macOS/Windows node — requires `super_admin`)*:
   - Generate a node-local `age` identity inside the node's `guildsign` keychain (never exported).
   - Add the node's public `age1...` recipient to `guild-devinfo/keys/recipients.yaml` via an owner-reviewed PR and re-encrypt the required app secrets with `devinfo rekey`.
   - Pin the new `guild-devinfo` commit in **P19 › Developer info and signing**, then toggle `trusted_signing: true` on the node.

### 2.3 Multi-Node Pool Balancing Behaviour

`NodePoolBalancer` (`internal/scale/wp402_balancer.go`) distributes concurrent jobs across N heterogeneous nodes without ever double-booking a node slot:

- **Hard filters:** online + enabled + `!BusyLocal` + disk free > 15 % + exact capability/OS/kind match + `trusted_signing` when `NeedsSigning == true`.
- **Weighted affinity score:** combines warm project cache affinity (30), disk headroom (25), node health score (25), local queue depth (20), capability specificity (10 — keeping scarce `trusted_signing` / simulator nodes available for jobs that require them), and fair dispatch spreading.

---

## 3. Stage 1b — Cloud Runner Fallback (PROP-A3)

When no dedicated build node is available for heavy non-signing jobs (UI tests, Android emulator, Windows unsigned builds):

1. Open **P18 › Queue and nodes › Cloud runners** and click **Add cloud runner**.
2. Supply provider (`github_actions`), repository, runner labels (e.g. `macos-15`, `windows-latest`, `ubuntu-latest`), and write-only token (stored via `secrets.Put`, referenced by `secret_ref` only).
3. Leave `spend_cap_micro` empty (**Unlimited**, R50/Q6) unless leadership explicitly configures a cap.
4. Click **Test runner** and confirm the test job passes, then toggle **Enabled**.
5. **Priority rule:** online capable local build nodes always take priority over paid cloud runners; signing and hub-only jobs (`upload`, `maintenance`, `devinfo_verify`) **never** route to cloud runners.

---

## 4. Stage 2 — Upgrading from 8 GB Baseline to 16 GB+ Hub

1. Prepare the new 16 GB+ Mac mini using Dev Plan §6 host hardening (FileVault off in locked room, wired Gigabit Ethernet, Tailscale joined, UPS connected).
2. Follow `ops/runbooks/restore.md` Scenario B/C to restore the latest verified nightly set (`guild.db`, Hermes homes, audit segments) onto the new hub.
3. Verify audit hash chain and host posture:
   ```bash
   /Users/guildhall/GuildHall/bin/guildctl audit verify
   /Users/guildhall/GuildHall/bin/guildctl verify
   ```
4. Confirm `guildd` auto-detects `hub.profile: standard` (16 GB) or `plus` (24 GB+). Never override a profile above physical hardware (`PROFILE_EXCEEDS_HARDWARE`).
5. Repurpose the original 8 GB Mac mini as:
   - the **WP-034 lean acceptance reference machine**, and/or
   - an overflow macOS build node registered via Stage 1.

---

## 5. Stage 3 — Separate Control Machine Mode (`topology: control_only`)

When team concurrency (> 10 active members) or build contention persists even with overflow nodes, separate the control plane (`guildd` + Hermes + database) from all build execution.

### 5.1 Target Architecture

```text
[Clients over Tailscale] ---> [Control Machine: topology=control_only]
                                 - guildd (127.0.0.1:8480 behind Tailscale Serve)
                                 - Hermes (coordinator + reporter profiles)
                                 - SQLite WAL (or PostgreSQL over Tailscale TLS)
                                 - Local build slots: 0 (zero Xcode/Gradle/MSBuild!)
                                        |
              +-------------------------+-------------------------+
              | mTLS (Node CA)          | mTLS (Node CA)          | HTTPS (optional)
              v                         v                         v
     [macOS Trusted Nodes]     [Windows / Linux Nodes]     [Cloud Runners]
     (1 slot each, signing)    (1 slot each, non-signing)  (non-signing only)
```

### 5.2 Control-Machine Configuration Contract (`config/topology.yaml` / `guildd.yaml`)

```yaml
topology: control_only
local_build_slots: 0              # REQUIRED: must be 0 in control_only mode
http_addr: 127.0.0.1:8480         # loopback only; exposed solely via Tailscale Serve
metrics_listen: 127.0.0.1:9480    # loopback only; never exposed on tailnet
store_driver: sqlite              # or "postgres" (Stage 4)
require_external_builders: true
```

Validation rules enforced by `scale.ValidateControlTopology`:
- `local_build_slots` **MUST be `0`** when `topology == control_only` (startup refuses non-zero).
- `http_addr` and `metrics_listen` **MUST be loopback**.
- At least one registered build node or enabled cloud runner must exist before switching to `control_only`.
- At least one non-Linux `trusted_signing` build node with a registered `guild-devinfo` age recipient is strongly recommended (a warning `control_only_no_trusted_signing_node` is emitted if absent, and signing/upload jobs cannot execute until one is online).
- Memory caps continue to come strictly from `profile.Caps`; setting `topology: control_only` zeroes `BuildSlotBytes` (reclaiming 2.8 GB–4.5 GB of build headroom for control-plane stability) without raising any cap above `profile.Caps`.

### 5.3 Cutover Procedure (Target Downtime: < 10 minutes)

1. **Pre-flight:** Confirm >= 2 healthy online build nodes (including >= 1 `trusted_signing` macOS node for Apple signing/devinfo verification, plus Windows/Linux nodes for their platforms).
2. **Pause build intake** in **P18 › Queue and nodes** (or via emergency action) and wait for any running local hub job to finish.
3. **Drain and stop** `guild-buildd` on the control machine:
   ```bash
   export UID_GH="$(id -u guildhall)"
   launchctl bootout "gui/${UID_GH}" "$HOME/Library/LaunchAgents/com.guildhall.buildd.plist" || true
   ```
4. **Update control config** to `topology: control_only` with `local_build_slots: 0` and restart `guildd`.
5. **Resume build intake** and submit a smoke compile + test job for each platform (macOS, Android, Windows):
   - Verify **P08 › Builds** shows `route = node:<id>` (never `hub`).
   - Verify `guildhall_hub_build_jobs_running == 0` continuously on the control machine.
6. **Audit verification:** Run `guildctl audit verify` and confirm `OK`.

---

## 6. Stage 4 — Database Scale-Out (SQLite -> PostgreSQL)

Only perform Stage 4 if a dedicated `control_only` machine shows sustained SQLite write-lock contention. `guildd` talks to persistence strictly through `internal/store` interfaces (ADR 0420).

1. Provision PostgreSQL 16+ on the tailnet (or colocated on loopback) with TLS enabled (`sslmode=verify-full` for any non-loopback host).
2. Store the PostgreSQL password strictly through `secrets.Put` (`postgres_password_secret_ref: "secrets/postgres_password"`). **Never** place a raw password inside `postgres_dsn` — `ValidateControlTopology` rejects inline DSN passwords.
3. Freeze writes (pause queue + stop `guildd`), run an export/import verification pass from `guild.db` into PostgreSQL, and verify row counts + exact hash-chain continuity across every row of table `audit` (`seq = 1..N`).
4. Switch `store_driver: postgres`, start `guildd`, and confirm `guildctl audit verify` reports `OK` against the migrated database before opening traffic.
5. Keep the frozen `guild.db` snapshot quarantined for 14 days for instant rollback.

---

## 7. Verification & Rollback

### 7.1 Post-Change Verification (WP-402 Acceptance)

- [ ] Queue p95 wait returns **under 15 minutes** and stays under 15 minutes for **5 consecutive working days** (`guildhall_buildq_wait_seconds`).
- [ ] Zero double-booking: every build node executes at most **1** concurrent job (`max_concurrent_per_node <= 1`).
- [ ] In `control_only` mode: **0** build jobs execute on the control plane (`hub_dispatches == 0`), and all builds dispatch cleanly to nodes/cloud runners.
- [ ] Audit hash chain passes `guildctl audit verify` with zero mismatches.
- [ ] **WP-034 8 GB lean gate** passes on the 8 GB reference machine after any hub release (`go test -race` + lean load test).

### 7.2 Rollback

- **Overflow node issue:** Click **Drain** on the affected node in **P18 › Queue and nodes** (or mobile/H5 emergency action). Its running job finishes; new jobs automatically shift to remaining nodes or the hub.
- **`control_only` rollback to `all_in_one`:** Pause build queue -> switch config back to `topology: all_in_one`, `local_build_slots: 1` -> reload `com.guildhall.buildd.plist` -> restart `guildd` -> resume queue.
- **Database rollback:** Stop `guildd` -> restore `store_driver: sqlite` pointing to the quarantined pre-cutover `guild.db` (or latest verified hourly snapshot) -> run `guildctl audit verify` -> restart `guildd`.
