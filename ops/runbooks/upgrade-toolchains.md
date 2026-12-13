# Guild Hall Hub OS, Xcode & Toolchain Upgrade Policy and Runbook

> **Applies to:** Guild Hall v6 Mac mini hub (`lean` 8 GB baseline / `standard` 16 GB / `plus` 24 GB+) and macOS/Windows/Linux build nodes  
> **Spec references:** Master Plan Part 23.13 `[PROP-A13]`, Master Plan 11.6, Part 20 C12/C15/C23, Part 21; Dev Plan §6.3, §22 WP-513  
> **Owner roles:** `hubadmin` (macOS admin account on hub/nodes) + Guild Hall `admin` / `super_admin`  
> **Hub root (`$GH`):** `/Users/guildhall/GuildHall` · **Config:** `/Users/guildhall/GuildHall/config/guildd.yaml`

---

## 1. Upgrade Policy

1. **Monthly maintenance window:** Second Saturday of every month, **09:00–12:00 hub local time** (Master Plan 23.13).
   - Post the **P18 Maintenance Window** banner at least **24 hours ahead** (Friday 09:00 local time).
   - Security-only macOS updates may be applied in an extra ad-hoc window when an admin decides; follow the same drain, backup, verify, and record steps below.
2. **Never auto-update (binding rule, Master Plan 11.6 & 23.13):**
   - Automatic macOS OS updates, automatic App Store / Xcode updates, automatic Homebrew updates, and unattended toolchain upgrades MUST remain **disabled** on the hub and every build node.
   - All toolchain versions are pinned in `.mise.toml`, `ops/toolchains.lock.yaml`, and `Brewfile`, and change **only via reviewed pull request**.
3. **Node-first rollout order:**
   - Always upgrade **one build node first**, run the full contract conformance suite and smoke suite there, and upgrade the hub **only after every node check is green**.
   - **8 GB baseline (`lean`) hub without a build node:** run the suites on the hub immediately after the upgrade with a prepared rollback path (Time Machine is OFF on the hub; retain the previous Xcode `.xip` / `.app` archive for **30 days** so rollback is a deterministic reinstall).
4. **Exclusive-window coordination:**
   - Do not schedule upgrades to collide with an active heavy-job exclusive window (`{start}`–`{end}` from `buildq.exclusive_window`). Drain gracefully; never kill running coding turns or in-flight store uploads.

---

## 2. Verify "Never Auto-Update" Settings (Pre-Flight)

Run on both the target build node and the hub as `hubadmin` before every monthly window:

```bash
# 1. Confirm macOS automatic downloads and installs are OFF
defaults read /Library/Preferences/com.apple.SoftwareUpdate AutomaticCheckEnabled
defaults read /Library/Preferences/com.apple.SoftwareUpdate AutomaticDownload
defaults read /Library/Preferences/com.apple.SoftwareUpdate AutomaticallyInstallMacOSUpdates
defaults read /Library/Preferences/com.apple.commerce AutoUpdate

# Expected: 0 (or disabled) for automatic download/install keys.
# To enforce if drifted:
# sudo defaults write /Library/Preferences/com.apple.SoftwareUpdate AutomaticDownload -bool false
# sudo defaults write /Library/Preferences/com.apple.SoftwareUpdate AutomaticallyInstallMacOSUpdates -bool false
# sudo defaults write /Library/Preferences/com.apple.commerce AutoUpdate -bool false

# 2. Confirm Homebrew auto-update is disabled in hub/node shell environments
grep -E 'HOMEBREW_NO_AUTO_UPDATE=1' /Users/guildhall/.zprofile /Users/guildhall/.zshenv 2>/dev/null || echo "WARN: set export HOMEBREW_NO_AUTO_UPDATE=1"

# 3. Confirm Time Machine is OFF on the hub (Master Plan 11.6)
tmutil status | head -n 5
```

---

## 3. Pre-Flight Checklist (T−24h to T−0)

- [ ] **T−24h:** Post the P18 **Maintenance window** banner naming the window date, local start/end time, and on-duty contact.
- [ ] **Backups verified:** Confirm the latest nightly SQLite + Hermes + audit backup set completed cleanly and is readable off-site (`ops/runbooks/restore.md`).
- [ ] **Capture baseline versions** on the node and hub:
  ```bash
  sw_vers
  uname -m
  xcodebuild -version
  mise current
  go version
  ```
- [ ] **Stage previous Xcode for 30-day rollback:** Confirm the currently installed Xcode `.xip` (or signed archive) is stored in `/Users/hubadmin/Xcode-Archive/` (retained for 30 days).
- [ ] **Check release notes & compatibility:** Confirm target macOS, Xcode, Go, Buf, `golangci-lint`, `gitleaks`, Node, and pnpm versions satisfy minimum client OS rules (R28) and 8 GB baseline memory caps (Part 21.4).
- [ ] **Verify clean hub health** before touching anything:
  ```bash
  /Users/guildhall/GuildHall/bin/guildctl verify --config /Users/guildhall/GuildHall/config/guildd.yaml
  ```

---

## 4. Phase 1 — Upgrade a Build Node First

Perform all commands on a single build node (`node-<name>`) while the hub continues serving the team uninterrupted.

1. **Drain the build node** in **P18 › Queue and nodes** (or `AdminService.DrainBuildNode`) and wait until `running_job == none`.
2. **Apply OS / Xcode / toolchain updates on the node** as `hubadmin`:
   ```bash
   # macOS update (when scheduled; reboot if required):
   sudo softwareupdate --install "<exact-update-label>"

   # Xcode upgrade (from verified .xip downloaded manually):
   # xip -x Xcode_<ver>.xip && sudo mv Xcode.app /Applications/Xcode-<ver>.app
   sudo xcode-select --switch /Applications/Xcode-<ver>.app/Contents/Developer
   sudo xcodebuild -license accept
   xcodebuild -runFirstLaunch

   # Mise-pinned CLI toolchains (from candidate branch):
   HOMEBREW_NO_AUTO_UPDATE=1 mise install
   ```
3. **Verify node service reconnects** and reports updated toolchain capabilities in **P18 › Queue and nodes**:
   ```bash
   launchctl print "gui/$(id -u guildnode)/com.guildhall.buildnode" | head -n 20
   ```

---

## 5. Phase 2 — Run Conformance & Smoke Suites on the Upgraded Node

Queue every verification job at `maintenance` priority (C12 `buildq`) pinned to the upgraded node.

### 5.1 Contract Conformance Suite
- [ ] Run `make conformance` and verify zero diff in `contracts/conformance/` plus passing Go reducer tests (`go test -race ./internal/stream/reducers/...`).
- [ ] Run client conformance tests on the upgraded node (Swift `GuildKit`, Android `core:data`, Windows `GuildHall.Core`, Web/H5 TypeScript).

### 5.2 Smoke Suite (All Four Pillars — Master Plan 23.13)
- [ ] **Client builds:** One clean build of each shipped client target (macOS, iOS, Windows, Android, H5/web, tvOS).
- [ ] **Executor turns:** One smoke coding turn per configured backend (Hermes `coder`, Claude Code, Codex, ACP).
- [ ] **Signing `package` job:** One `package` job exercising `devinfo verify`, `guild-signer prepare`, temporary keychain + 64 MiB RAM disk, signed artifact output, and `guild-signer cleanup` (confirm zero leftover `/Volumes/guild-sign-*` mounts or `guild-job-*` keychains).
- [ ] **8 GB baseline gate (`WP-034`):** Confirm peak memory stays within Part 21.4 lines (heavy window budget ≤ 4.5 GB; `guildd` `GOMEMLIMIT` respected).

> **Go / No-Go Gate:** If **any** conformance or smoke item fails on the build node, **STOP**. Do **not** touch the hub. Roll back the node to the retained previous Xcode / toolchain version, record the failure in the execution log below, and re-enable the node.

---

## 6. Phase 3 — Upgrade the Hub (`hubadmin` + `guildctl upgrade`)

Only proceed after **every** Phase 2 check is green on the build node (or, for an 8 GB hub with no build node, after completing Phase 3 pre-flight backups and confirming the 30-day Xcode archive exists).

1. **Pause build intake and drain the hub (C23 supervision drain):**
   - Pause the build queue in **P18 › Queue and nodes**.
   - Allow active coding turns to finish gracefully (do **not** kill running turns; `guildctl upgrade` also drains running turns up to `--drain-timeout` before marking unfinished ones `Interrupted` with reason `upgrade`).
   - Confirm no `upload` outbox job is in `Executing` state.
2. **Apply OS / Xcode / toolchain updates on the hub** as `hubadmin`:
   ```bash
   # Apply scheduled macOS / Xcode / Brew / mise updates identically to the node.
   sudo xcode-select --switch /Applications/Xcode-<ver>.app/Contents/Developer
   sudo xcodebuild -license accept
   xcodebuild -runFirstLaunch
   HOMEBREW_NO_AUTO_UPDATE=1 mise install
   ```
3. **Build and stage updated Guild Hall binaries** (when Go or backend code changed):
   ```bash
   export STAGE_DIR="/tmp/guildhall-stage-$(date -u +%Y%m%d)"
   mkdir -p "${STAGE_DIR}"
   cd backend
   mise exec -- go build -o "${STAGE_DIR}/guildd" ./cmd/guildd
   mise exec -- go build -o "${STAGE_DIR}/guild-buildd" ./cmd/guild-buildd
   mise exec -- go build -o "${STAGE_DIR}/guildctl" ./cmd/guildctl
   mise exec -- go build -o "${STAGE_DIR}/devinfo" ./cmd/devinfo
   ```
   *(Note: `/opt/guildhall/bin/guild-signer` is root-owned per R2 and updated separately as `hubadmin` only when signer code changes, verifying keychain ACL intactness afterward.)*
4. **Upgrade hub services atomically via `guildctl upgrade`:**
   ```bash
   /Users/guildhall/GuildHall/bin/guildctl upgrade \
     --from "${STAGE_DIR}" \
     --config /Users/guildhall/GuildHall/config/guildd.yaml \
     --version "<release-or-toolchain-tag>" \
     --drain-timeout 10m \
     --verify-timeout 30s \
     --json
   ```
   Confirm the JSON output reports `"health_verified": true` and records the pre-upgrade SQLite `backup_path` under `$GH/backups/pre-upgrade/`.
5. **Run post-upgrade hub verification:**
   ```bash
   /Users/guildhall/GuildHall/bin/guildctl verify --config /Users/guildhall/GuildHall/config/guildd.yaml
   curl -fsS http://127.0.0.1:8480/healthz
   ```
6. **Re-run conformance and smoke suites on the hub** (Section 5 checklist), then resume the build queue in **P18 › Queue and nodes**.

---

## 7. Phase 4 — Update Toolchain Lockfiles via Pull Request

1. On a feature branch (e.g. `ops/toolchains-YYYY-MM`):
   - Update `.mise.toml`, `ops/toolchains.lock.yaml`, and `Brewfile` with the exact verified versions and paths.
   - Append the completed run record to Section 9 of this runbook (`ops/runbooks/upgrade-toolchains.md`).
2. Run repository checks:
   ```bash
   mise exec -- make lint test
   mise exec -- make conformance
   scripts/adr-index.sh --check
   ```
3. Open a pull request, pass all required checks (`guildhall/non-author-review`, `guildhall/secret-scan`, `guildhall/adr-cited` if any protected path changed), merge to `main`, and sync via `tools/mini-sync.sh`.
4. Clear the **P18 Maintenance window** banner and post a summary in the ops channel.

---

## 8. Rollback Procedure

| Layer | Rollback Command / Procedure |
|---|---|
| **Hub binaries (`guildd`, `guild-buildd`, `guildctl`)** | `/Users/guildhall/GuildHall/bin/guildctl rollback --config /Users/guildhall/GuildHall/config/guildd.yaml --restart --json` (swaps `$GH/bin.prev` back in and verifies `/healthz`). |
| **Xcode** | Remove the failing `/Applications/Xcode-<new>.app`, restore the retained previous Xcode from `/Users/hubadmin/Xcode-Archive/` (kept 30 days; Time Machine is off), run `sudo xcode-select --switch /Applications/Xcode-<prev>.app/Contents/Developer && sudo xcodebuild -license accept`. |
| **Mise / CLI toolchains** | Revert `.mise.toml` to the previous commit and run `mise install`. |
| **SQLite database** | Only if a schema or runtime corruption occurred: follow `ops/runbooks/restore.md` Scenario A using the pre-upgrade snapshot recorded in `guildctl upgrade`'s `backup_path`. |

---

## 9. Execution Records

### 9.1 Dry-Run Execution Template (Copy for Each Monthly Window)

```markdown
### Window Record — YYYY-MM-DD (Monthly / Security)

- **Operator (`hubadmin` / admin):** `<member>`
- **Window:** `YYYY-MM-DD HH:MM–HH:MM <tz>` (P18 banner posted: `<timestamp>`)
- **Hub profile:** `8 GB baseline (lean)` | `16 GB (standard)` | `24 GB+ (plus)`
- **Target build node:** `<node-name>` | `none (8 GB standalone hub)`
- **Auto-update check:** `PASS` (`AutomaticDownload=0`, `AutomaticallyInstallMacOSUpdates=0`, `HOMEBREW_NO_AUTO_UPDATE=1`)
- **Version changes:**
  - macOS: `<old>` -> `<new>`
  - Xcode: `<old>` -> `<new>` (previous Xcode archived until `YYYY-MM-DD`)
  - Go / Buf / golangci-lint / gitleaks / Node / pnpm: `<summary>`
- **Phase 2 (Node conformance + smoke):**
  - Conformance suite: `PASS` / `FAIL`
  - Client smoke builds: `PASS` / `FAIL`
  - Executor turns (Hermes / Claude / Codex / ACP): `PASS` / `FAIL`
  - Signing `package` job + cleanup: `PASS` / `FAIL`
  - 8 GB lean gate (`WP-034`): `PASS` / `FAIL`
- **Phase 3 (Hub `guildctl upgrade`):**
  - Pre-upgrade backup: `<backup_path>`
  - `guildctl upgrade` result: `health_verified=true` / `rolled_back`
  - `guildctl verify`: `PASS` / `FAIL`
- **Phase 4 (Lockfile PR):** `<PR URL or commit SHA>`
- **Notes / follow-ups:** `<notes>`
```

### 9.2 Recorded Dry-Run #1 — 2026-12-13 (Initial Runbook Verification)

- **Operator:** WP-513 bootstrap verification (offline dry-run on developer arm64 workstation; no live hub mutations)
- **Window:** `2026-12-13` (dry-run validation of toolchain probes, lockfile alignment, offline `guildctl verify`, and lint/test commands)
- **Verified Toolchain Snapshot (matches `.mise.toml`):**
  - Host OS: `macOS 27.2.1 (Build 26B131, arm64)`
  - Xcode: `Xcode 27.2 (Build 27B52)`
  - Go: `go1.26.5 darwin/arm64` (`.mise.toml`: `go = "1.26.5"`)
  - Buf: `1.69.0` (`.mise.toml`: `buf = "1.69.0"`)
  - golangci-lint: `2.10.1` (`.mise.toml`: `2.10.1`)
  - gitleaks: `8.30.1` (`.mise.toml`: `8.30.1`)
  - Node: `v24.16.0` (`.mise.toml`: `node = "24.16.0"`)
  - pnpm: `11.5.0` (`.mise.toml`: `pnpm = "11.5.0"`)
- **Verified Commands & Gates:**
  - `mise exec -- make lint`: `PASS` (0 issues across `go vet`, `golangci-lint`, `buf lint`, design token lint, i18n catalog lint)
  - `guildctl upgrade` / `guildctl rollback` CLI flags cross-checked against `backend/cmd/guildctl/upgrade.go` and `backend/cmd/guildctl/rollback.go`: `PASS`
  - Auto-update policy & 30-day Xcode archive rollback documented: `PASS`
- **Outcome:** `DRY-RUN PASS` — ready for first live monthly maintenance window (second Saturday, 09:00–12:00 hub local time) once the hub admin account is provisioned.
