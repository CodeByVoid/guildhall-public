# Guild Hall Hub Restore Runbook

> **Applies to:** Guild Hall v6 (`guildd` + SQLite + Hermes homes + hash-chained audit segments)  
> **Spec references:** Master Plan 11.4, 11.7, Part 20 C22, Part 21.11, Part 22.10; Rules R2, R12, R40, R41, R56  
> **Hub root (`$GH`):** `/Users/guildhall/GuildHall` (user `guildhall`)

---

## 1. Recovery Objectives & What Is Backed Up

| Scope | Schedule | Local retention (`disk-normal` / `disk-small`) | Off-site target retention | RPO | RTO |
|---|---|---|---|---|---|
| SQLite database (`db/guild.db`) | Hourly at `:15` (`VACUUM INTO`) | 24 / 12 | Local only | **1 hour** (same hub) | **<= 2 hours** (same hub) |
| Full nightly set (`guild.db` + Hermes + audit segments) | Daily at `03:00` | 7 / 3 | 7 daily (`age`-encrypted) | **24 hours** (off-site) | **~4 hours** (prepared spare Mac) / ~1 working day (new Mac) |
| Full weekly set | Sunday at `03:10` | 4 / 2 | 4 weekly (`age`-encrypted) | 7 days | <= 2 hours |
| Hermes homes (`hermes/memories`, `hermes/skills`) | Nightly | 7 snapshots | Included in nightly/weekly set | 24 hours | <= 2 hours |
| Audit daily segments (`audit/YYYY/MM/DD.jsonl`) | Nightly | Kept locally (never-delete list) | **Append-only, never pruned** | 24 hours | <= 2 hours |
| Stage archives (`archive/`) | After every stage close + nightly `03:40` | Kept forever (never-delete list) | Git archive remote (**kept forever**) | Near real-time | Minutes (`git clone`) |
| Config (`config/guildd.yaml`, plists, policies) | Managed in Git | Private `guildhall-ops` repo | Private `guildhall-ops` repo | Commit-granular | Minutes |

> **Important security notes:**
> - Off-site sets are encrypted using the `age-encryption.org/v1` X25519 format to the **hub backup key**, the **owner's offline break-glass key**, and any optional extra target recipients.
> - **Never** store raw credentials, age private keys (`AGE-SECRET-KEY-1...`), or keychain passwords in logs, tickets, or tracked repos.
> - The hub's `guild-devinfo` age identity is **never exported**; after a full hub rebuild, create a new hub identity and add it via an owner PR on `guild-devinfo` (`keys/recipients.yaml`, Master Plan Part 22.10).

---

## 2. Pre-Restore Triage & Stopping Hub Services (Target: 0–15 min)

Run every command on the hub Mac mini as the `guildhall` user (or via `sudo -u guildhall` from an admin terminal).

```bash
export GH="/Users/guildhall/GuildHall"
export UID_GH="$(id -u guildhall)"
export TS="$(date -u +%Y%m%dT%H%M%SZ)"
```

1. **Stop `guildd`, `guild-buildd`, and any running Hermes servers cleanly:**
   ```bash
   launchctl bootout "gui/${UID_GH}" "$HOME/Library/LaunchAgents/com.guildhall.guildd.plist" || true
   launchctl bootout "gui/${UID_GH}" "$HOME/Library/LaunchAgents/com.guildhall.buildd.plist" || true
   for plist in "$HOME"/Library/LaunchAgents/com.guildhall.hermes.*.plist; do
     [ -e "$plist" ] && launchctl bootout "gui/${UID_GH}" "$plist" || true
   done
   ```
2. **Confirm no `guildd` process holds `guild.db` open:**
   ```bash
   pgrep -fl "guildd|guild-buildd" || echo "All hub processes stopped"
   ```
3. **Quarantine the existing database and WAL/SHM files before touching anything** (never overwrite in place without a forensic copy):
   ```bash
   mkdir -p "$GH/backups/drills/pre-restore-${TS}"
   for f in guild.db guild.db-wal guild.db-shm; do
     [ -f "$GH/db/$f" ] && cp -p "$GH/db/$f" "$GH/backups/drills/pre-restore-${TS}/$f"
   done
   ```
4. **Create a clean scratch directory** (using the `scratch-` prefix under `$GH/backups/drills/` so `cleanup.Deleter` can remove it cleanly afterward):
   ```bash
   export SCRATCH="$GH/backups/drills/scratch-restore-${TS}"
   mkdir -m 0700 -p "$SCRATCH/extracted"
   ```

---

## 3. Fetching & Decrypting the Backup Set (Target: 15–45 min)

Choose the scenario matching the incident.

### Scenario A: Same-Hub Restore from a Local Snapshot

1. **List available local sets (newest first):**
   ```bash
   ls -1dt "$GH"/backups/hourly/bks_* "$GH"/backups/daily/bks_* "$GH"/backups/weekly/bks_* 2>/dev/null | head -n 20
   ```
2. **Preferred CLI path** (decrypts if needed, verifies checksums + `PRAGMA integrity_check` + audit chain before placing files):
   ```bash
   "$GH/bin/guildctl" restore --set "<set_id>" --to "$GH"
   ```
3. **Manual fallback (hourly snapshot without encrypted bundle):**
   ```bash
   export SET_DIR="$GH/backups/hourly/<set_id>"
   cp -p "$SET_DIR/manifest.json" "$SET_DIR/guild.db" "$SCRATCH/extracted/"
   ```
   For a local `daily`/`weekly` set with `bundle.tar.gz.age`, decrypt using Scenario C step 2 below.

### Scenario B: Restore from an Off-Site Backup Target

Every off-site target stores sets under `guildhall/<hub_id>/sets/<tier>/<set_id>/` (`bundle.tar.gz.age` and `manifest.json`), break-glass bootstrap metadata at `guildhall/<hub_id>/backup-bootstrap.age`, and append-only audit segments under `guildhall/<hub_id>/audit/YYYY/MM/DD.jsonl.age`.

**Preferred CLI path (when `guildd` config and target row are known):**
```bash
"$GH/bin/guildctl" restore --from-target "<target_id>" --set "<set_id>" --to "$GH"
```

**Manual fetch per target kind:**

1. **`external_disk` (USB/Thunderbolt drive):**
   ```bash
   export MOUNT="/Volumes/GuildBackup"
   # Confirm the expected volume UUID before reading!
   diskutil info "$MOUNT" | grep "Volume UUID"
   ls -1dt "$MOUNT"/guildhall/<hub_id>/sets/daily/bks_* | head -n 5
   cp -p "$MOUNT/guildhall/<hub_id>/sets/daily/<set_id>/bundle.tar.gz.age" "$SCRATCH/"
   cp -p "$MOUNT/guildhall/<hub_id>/sets/daily/<set_id>/manifest.json" "$SCRATCH/remote-manifest.json"
   ```
2. **`nas` (SMB or NFS share — mount temporarily, copy, unmount immediately):**
   ```bash
   mkdir -m 0700 -p "$GH/run/mnt/restore"
   # SMB example (prompts for password interactively — never pass password on command line):
   mount_smbfs "//guildhall@nas.local/backups" "$GH/run/mnt/restore"
   # Or NFS example:
   # mount_nfs -o resvport,soft nas.local:/export/backups "$GH/run/mnt/restore"

   cp -p "$GH/run/mnt/restore/guildhall/<hub_id>/sets/daily/<set_id>/bundle.tar.gz.age" "$SCRATCH/"
   cp -p "$GH/run/mnt/restore/guildhall/<hub_id>/sets/daily/<set_id>/manifest.json" "$SCRATCH/remote-manifest.json"
   umount "$GH/run/mnt/restore"
   ```
3. **`s3` (S3-compatible bucket: AWS S3, MinIO, Cloudflare R2, Backblaze B2):**
   ```bash
   # Export AWS_ACCESS_KEY_ID and AWS_SECRET_ACCESS_KEY in your interactive shell (never in shell history).
   aws s3 ls "s3://<bucket>/<prefix>/guildhall/<hub_id>/sets/daily/" --endpoint-url "<endpoint>"
   aws s3 cp "s3://<bucket>/<prefix>/guildhall/<hub_id>/sets/daily/<set_id>/bundle.tar.gz.age" \
     "$SCRATCH/bundle.tar.gz.age" --endpoint-url "<endpoint>"
   aws s3 cp "s3://<bucket>/<prefix>/guildhall/<hub_id>/sets/daily/<set_id>/manifest.json" \
     "$SCRATCH/remote-manifest.json" --endpoint-url "<endpoint>"
   ```
4. **`git` (small encrypted sets on orphan branches):**
   ```bash
   git ls-remote --heads "<repo_url>" "refs/heads/backups/<hub_id>/sets/*"
   git clone --depth 1 --branch "backups/<hub_id>/sets/daily/<set_id>" "<repo_url>" "$SCRATCH/git-set"
   if [ -f "$SCRATCH/git-set/bundle.tar.gz.age.parts.json" ]; then
     cat "$SCRATCH"/git-set/bundle.tar.gz.age.part* > "$SCRATCH/bundle.tar.gz.age"
   else
     cp -p "$SCRATCH/git-set/bundle.tar.gz.age" "$SCRATCH/bundle.tar.gz.age"
   fi
   cp -p "$SCRATCH/git-set/manifest.json" "$SCRATCH/remote-manifest.json"
   ```

### Scenario C: Full Hub Loss / Break-Glass Decryption on a Replacement Mac Mini

1. **Verify the downloaded ciphertext against `remote-manifest.json`:**
   ```bash
   shasum -a 256 "$SCRATCH/bundle.tar.gz.age"
   cat "$SCRATCH/remote-manifest.json"
   # Confirm the SHA-256 hex digest and byte size match exactly.
   ```
2. **Decrypt using the owner's offline break-glass `age` identity** (kept offline on encrypted removable media / paper backup, Master Plan Part 22):
   ```bash
   # Optional: inspect bootstrap metadata on a bare replacement Mac mini
   age -d -i /Volumes/BreakGlass/breakglass.key "$SCRATCH/backup-bootstrap.age"

   # Decrypt and extract the backup bundle into scratch (never write plaintext bundle outside $SCRATCH)
   age -d -i /Volumes/BreakGlass/breakglass.key "$SCRATCH/bundle.tar.gz.age" \
     | tar -xzf - -C "$SCRATCH/extracted"
   ```
   > Eject the break-glass media immediately once decryption finishes.
3. **Prepare the replacement hub host (Dev Plan §6):**
   - Restore `/Users/guildhall/GuildHall/config/guildd.yaml` and launchd plists from the private `guildhall-ops` repo.
   - Unlock or initialize the `guildhall` login keychain (`guildhall.master_key`) and re-enter write-only provider/target credentials if the old login keychain was lost.
   - Generate a **new** hub age identity (`guildhall.devinfo.age`) and submit an owner PR to `guild-devinfo` (`keys/recipients.yaml`) to remove the lost hub's recipient and add the replacement hub's recipient (Master Plan Part 22.10).

---

## 4. Mandatory Verification Before Starting Services (Target: 45–75 min)

**Do NOT move files into `$GH/db/` or start `guildd` until every check below passes.**

1. **Verify SHA-256 of every file listed in `$SCRATCH/extracted/manifest.json`:**
   ```bash
   (cd "$SCRATCH/extracted" && python3 -c '
   import hashlib, json, sys
   m = json.load(open("manifest.json"))
   for f in m["files"]:
       h = hashlib.sha256(open(f["path"], "rb").read()).hexdigest()
       assert h == f["sha256"], f"MISMATCH {f[\"path\"]}: {h} != {f[\"sha256\"]}"
   print(f"OK: verified {len(m[\"files\"])} files for set {m[\"set_id\"]}")
   ')
   ```
2. **Run SQLite integrity and foreign-key checks:**
   ```bash
   sqlite3 "file:$SCRATCH/extracted/guild.db?mode=ro" "PRAGMA integrity_check;"
   # MUST print exactly: ok

   sqlite3 "file:$SCRATCH/extracted/guild.db?mode=ro" "PRAGMA foreign_key_check;"
   # MUST print zero lines.
   ```
3. **Compare the 10 key table row counts against `manifest.json`:**
   ```bash
   sqlite3 "file:$SCRATCH/extracted/guild.db?mode=ro" "
     SELECT 'organization', COUNT(*) FROM organization UNION ALL
     SELECT 'member',       COUNT(*) FROM member       UNION ALL
     SELECT 'project',      COUNT(*) FROM project      UNION ALL
     SELECT 'thread',       COUNT(*) FROM thread       UNION ALL
     SELECT 'message',      COUNT(*) FROM message      UNION ALL
     SELECT 'event',        COUNT(*) FROM event        UNION ALL
     SELECT 'turn',         COUNT(*) FROM turn         UNION ALL
     SELECT 'build_job',    COUNT(*) FROM build_job    UNION ALL
     SELECT 'audit',        COUNT(*) FROM audit        UNION ALL
     SELECT 'backup_target',COUNT(*) FROM backup_target;
   "
   ```
4. **Verify the audit hash chain across the restored SQLite database AND daily JSONL segments:**
   ```bash
   "$GH/bin/guildctl" audit verify \
     --db "$SCRATCH/extracted/guild.db" \
     --audit-dir "$SCRATCH/extracted/audit" \
     --require-segments
   ```
   - If a segment file is missing for the last partial day while the SQLite `audit` chain itself is valid, rebuild it after placing files:
     ```bash
     "$GH/bin/guildctl" audit rebuild-segment --config "$GH/config/guildd.yaml" YYYY-MM-DD
     ```
5. **Verify Hermes snapshot archive readability & file count (when present):**
   ```bash
   if [ -f "$SCRATCH/extracted/hermes.tar.gz" ]; then
     tar -tzf "$SCRATCH/extracted/hermes.tar.gz" | wc -l
   fi
   ```

---

## 5. Placing Verified Data & Starting Services (Target: 75–95 min)

1. **Install verified SQLite database (removing any stale `-wal`/`-shm` files first!):**
   ```bash
   rm -f "$GH/db/guild.db-wal" "$GH/db/guild.db-shm"
   install -m 0600 "$SCRATCH/extracted/guild.db" "$GH/db/guild.db"
   ```
2. **Restore Hermes homes (if present in the set):**
   ```bash
   if [ -f "$SCRATCH/extracted/hermes.tar.gz" ]; then
     mkdir -m 0700 -p "$GH/hermes"
     tar -xzf "$SCRATCH/extracted/hermes.tar.gz" -C "$GH/hermes"
   fi
   ```
3. **Restore audit daily segment files (if present in the set):**
   ```bash
   if [ -d "$SCRATCH/extracted/audit" ]; then
     mkdir -m 0750 -p "$GH/audit"
     cp -Rp "$SCRATCH/extracted/audit/." "$GH/audit/"
   fi
   ```
4. **Restore stage archives from the Git archive remote (only on full hub loss):**
   - Clone each project's archive repository (or `archive/{project}` branch for `single_repo` layout) back into `$GH/archive/<project>.git`.
5. **Remove scratch folder:**
   ```bash
   # Remove the ephemeral scratch-<id> directory once verified data is in place.
   rm -rf "$SCRATCH"
   ```
6. **Start hub services via launchd:**
   ```bash
   launchctl bootstrap "gui/${UID_GH}" "$HOME/Library/LaunchAgents/com.guildhall.guildd.plist"
   launchctl bootstrap "gui/${UID_GH}" "$HOME/Library/LaunchAgents/com.guildhall.buildd.plist"
   ```

---

## 6. Post-Restore Smoke Checks & Expected Recovery (Target: 95–120 min)

1. **Verify hub liveness and configuration:**
   ```bash
   curl -fsS http://127.0.0.1:8480/healthz
   "$GH/bin/guildctl" verify --config "$GH/config/guildd.yaml"
   "$GH/bin/guildctl" audit verify --config "$GH/config/guildd.yaml"
   ```
2. **Confirm expected startup recovery behavior (Master Plan 11.4):**
   - **Turns:** Any turn that was running at backup time is marked `Interrupted` and waits for a person to choose **Continue** or **Restart** — nothing replays automatically.
   - **Outbox side effects:** Any `Executing` external side effect becomes `Uncertain` (no automatic replay of Feishu posts, Git pushes, or store uploads). Inspect P18 / affected threads and resolve via **Check and mark done**, **Run again**, or **Discard**.
   - **Schedules:** Missed scheduled jobs appear under P18 › Health and alerts › Missed schedules with **Run now** or **Dismiss**.
   - **Locks:** Stale branch/repo locks from the previous `boot_id` are expired automatically on startup.
3. **Verify off-site targets:** Open **P18 › Storage, archive and backups** and run **Test connection** on each configured `backup_target` (and **Test connection** on the Git archive remote).

---

## 7. Timed Restore Drill Checklist (RTO <= 2 Hours)

### Automated Monthly Drill (`PROP-A6`)
- Scheduled automatically on the **first Sunday of every month at `{end} + 30 min`** (derived from `buildq.exclusive_window` per R12/R56; `05:30` when the window is disabled).
- Restores the latest encrypted set from each enabled off-site target into `$GH/backups/drills/scratch-<id>/`, verifies manifest SHA-256, `PRAGMA integrity_check == ok`, 10 key table row counts, `audit.VerifyDBPath`, and Hermes file count, deletes scratch through `cleanup.Deleter`, and saves a durable report at `$GH/backups/drills/<drl_id>.json`.
- Any failure raises a critical `restore_drill_failed` alert routed to the on-duty person.

### Manual Timed Drill Checklist (Complete Quarterly or Before Phase Exit)

| Phase | Target Window | Checklist Item | Pass / Fail | Elapsed |
|---|---|---|---|---|
| 1. Triage & Stop | 0–15 min | Services stopped, damaged `db/guild.db*` quarantined, scratch dir created | [ ] | ___ min |
| 2. Fetch & Decrypt | 15–45 min | Latest encrypted set fetched from off-site target; decrypted with break-glass key (`age -d`) | [ ] | ___ min |
| 3. Integrity Gates | 45–75 min | Manifest SHA-256 100% pass; `PRAGMA integrity_check == ok`; `foreign_key_check` 0 rows; 10 table counts match; `guildctl audit verify --require-segments` OK; Hermes file count matches | [ ] | ___ min |
| 4. Place & Boot | 75–95 min | Restored files placed into target dir (or scratch hub); `guildd` & `guild-buildd` boot cleanly | [ ] | ___ min |
| 5. Smoke & Sign-Off | 95–120 min | `/healthz` OK; `guildctl verify` OK; `Test connection` passes on targets; scratch dir removed; break-glass media ejected | [ ] | ___ min |

- **Drill Date (UTC):** `YYYY-MM-DD`
- **Operator:** `<name>`
- **Backup Set ID & Target:** `bks_...` / `<target_name>` (`external_disk` | `nas` | `s3` | `git`)
- **Total Measured RTO:** `___ minutes` (**Gate: <= 120 minutes**)
- **Audit Chain Head Verified:** `seq=___ hash=___`
- **Issues / Follow-ups:** `<none or link>`
