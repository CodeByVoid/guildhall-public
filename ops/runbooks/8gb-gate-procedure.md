# 8 GB Baseline Gate Procedure (WP-034 / WP-171)

**Spec authority:** Master Plan Part 21.4–21.5 & 21.16 (rules R14, R18, R19, R20, R46, R47, R56); Development Plan §18.6, §19.11, and §22 WP-034 / WP-171.

> **IMPORTANT:** The 8 GB Mac mini (`lean` profile, display name **"8 GB baseline"**) is the reference design and the mandatory exit gate for every phase (Phase 0 through Phase 4). A rehearsal run using `tools/ballast` on a 16 GB or larger Mac mini is **NEVER valid gate evidence** and is automatically rejected by `scripts/phase-gate-check.sh`.

---

## 1. Prerequisites

1. **Reference Hardware:** Dedicated 8 GB Apple Silicon Mac mini (M1/M2, `hw.memsize == 8589934592`) provisioned per Dev Plan §6 and §19.10.
2. **Release Candidate Build:** Install the release-candidate `guildd`, `guildctl`, `guild-buildd`, `guild-shim`, and `guild-signer` built from a commit on the target release branch.
3. **Nightly CI Green:** Confirm the last **3 consecutive nightly runs** of `.github/workflows/lean-loadtest.yml` (`lean-gate-nightly`) on `main` are green.
4. **No Extra Services or Ballast:**
   - Stop any non-Guild Hall user applications (no browsers, no Xcode IDE, no TV wall running on the hub).
   - Ensure `tools/ballast` is **NOT** running and `GUILDHALL_BALLAST` is unset.

---

## 2. Pre-Flight Baseline Check

Run on the 8 GB reference hub:

```bash
# 1. Verify the lean OS diet (Spotlight off, login items, no Xcode/browser/Docker)
ops/hub-setup/12-lean-diet.sh --verify

# 2. Verify hub profile resolution, caps, and idle memory baseline
# Pass criterion (Dev Plan §19.10 step 11): idle used memory <= 2.6 GB + 0.25 GB (guildd + SQLite)
guildctl verify --profile
```

Confirm:
- Active profile reports `lean` (`8 GB baseline`).
- No `CAP_EXCEEDS_PROFILE` or `PROFILE_EXCEEDS_HARDWARE` warnings.
- Idle memory baseline is within budget before starting the load run.

---

## 3. Running the Reference Gate Scenarios

### Run A — Interactive Plane Under Full Lean Caps (2 Hours, With One Remote Build Node Online)

Connect one remote macOS build node (for Phase 1+) so heavy jobs route off-hub during Run A, and run Scenario A with 10 simulated members × 3 devices (30 WS connections) + 1 remote web wall, 6 concurrent agent turns (4 Hermes + 1 Claude Code + alternating Codex / ACP in the shared 2nd slot), and 1 continuous standard-class hub build job:

```bash
DATE="$(date -u +%Y-%m-%d)"
PHASE=1   # set 0..4 for the phase being reviewed

./tools/loadtest \
  --profile lean \
  --target hub \
  --url http://127.0.0.1:8480 \
  --phase "${PHASE}" \
  --mode reference \
  --duration 2h \
  --report "docs/decisions/lean-loadtest-phase${PHASE}-${DATE}.json"
```

### Run B — No Remote Node & Exclusive Window Heavy Job (30 Minutes)

Disconnect/drain remote nodes so heavy jobs queue for the exclusive window, then exercise:
1. Manual trigger via **"Run heavy jobs now"** (`AdminService.RunHeavyJobsNow`) — confirm coding turns drain gracefully (never killed), Hermes coordinator chat continues streaming live, and the heavy job completes within the **4.5 GB** window budget (`OS 2.6 + guildd 0.15 + SQLite 0.1 + Hermes 0.35 + heavy job 4.5 = 7.7 GB`).
2. Scheduled nightly window open (configured dynamically via P18 › Queue and nodes — never hardcoded times) running a second `fits` heavy job to completion.

### Run C — Shared 2nd Executor Slot With ACP (WP-171 / WP-303)

Verify that running an ACP backend in the shared 2nd executor slot (with Codex idle/waiting) keeps `peak(codex + acp) <= 1`, displays `turn.wait.sharedSlot` when contended, starts the queued backend within 10 s after the holder finishes, and meets all interactive latency and memory budgets.

---

## 4. Verdict & Phase Gate Verification

Validate the JSON report and run the automated phase gate script:

```bash
# 1. Inspect pass/fail summary for every §19.11 row
./tools/loadtest verdict "docs/decisions/lean-loadtest-phase${PHASE}-${DATE}.json"

# 2. Run the automated phase exit gate (enforces mode=reference, <= 7 days old,
#    8 GB hardware, no ballast, commit in release branch, no raised caps, all measures pass)
scripts/phase-gate-check.sh "${PHASE}" --report "docs/decisions/lean-loadtest-phase${PHASE}-${DATE}.json"
```

Attach the JSON report and the `phase-gate-check.sh` output to `docs/reviews/phase-${PHASE}.md`.

---

## 5. Failure Remediation Policy (Binding — Dev Plan §0.2 Item 16 & §19.11)

If **any** measure in the pass table fails on the 8 GB reference hub:

1. **DO NOT raise any memory budget line** in Master Plan Part 21.4 or `backend/internal/limits/limits.yaml`.
2. **DO NOT substitute a 16 GB run** (with or without `tools/ballast`) as gate evidence.
3. **Fix by lowering a concurrency/cache cap** in `backend/internal/limits/limits.yaml` (or reducing allocation/latency in the offending component), regenerate `tables.go`, re-deploy to the 8 GB reference hub, and re-run the entire gate procedure from Step 2 until `scripts/phase-gate-check.sh` exits `0`.
4. If a heavy job type exceeds **4.5 GB** peak resident footprint, mark it `node_required: true` per WP-035 rather than raising the window budget.
