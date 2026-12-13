#!/usr/bin/env bash
# Guild Hall 8 GB Baseline Phase Exit Gate Check (WP-034, Dev Plan §19.11, Master Plan Part 21).
#
# Verifies that a valid, recent (<= 7 days), real 8 GB hardware `reference` load-test JSON report
# exists for the target phase, was run on a commit contained in the current release branch, never
# used tools/ballast on a larger machine, never raised any Master Plan Part 21 cap, and passed
# every required measure.
#
# Usage:
#   scripts/phase-gate-check.sh <phase> [--report <file>] [--report-dir <dir>] [--max-age-days 7] [--skip-git-check]
set -euo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
REPORT_DIR="${ROOT}/docs/decisions"
EXPLICIT_REPORT=""
MAX_AGE_DAYS=7
SKIP_GIT_CHECK=0

usage() {
  echo "usage: scripts/phase-gate-check.sh <phase:0-4> [--report <file>] [--report-dir <dir>] [--max-age-days N] [--skip-git-check]" >&2
  exit 2
}

if [[ $# -lt 1 ]]; then
  usage
fi

PHASE="$1"
shift

if [[ ! "${PHASE}" =~ ^[0-4]$ ]]; then
  echo "phase-gate-check: invalid phase '${PHASE}' (expected 0..4)" >&2
  exit 2
fi

while [[ $# -gt 0 ]]; do
  case "$1" in
    --report)
      [[ $# -ge 2 ]] || usage
      EXPLICIT_REPORT="$2"
      shift 2
      ;;
    --report=*)
      EXPLICIT_REPORT="${1#*=}"
      shift
      ;;
    --report-dir)
      [[ $# -ge 2 ]] || usage
      REPORT_DIR="$2"
      shift 2
      ;;
    --report-dir=*)
      REPORT_DIR="${1#*=}"
      shift
      ;;
    --max-age-days)
      [[ $# -ge 2 ]] || usage
      MAX_AGE_DAYS="$2"
      shift 2
      ;;
    --skip-git-check)
      SKIP_GIT_CHECK=1
      shift
      ;;
    -h|--help)
      usage
      ;;
    *)
      echo "phase-gate-check: unknown argument '$1'" >&2
      usage
      ;;
  esac
done

if ! command -v python3 >/dev/null 2>&1; then
  echo "phase-gate-check: python3 is required to validate JSON reports" >&2
  exit 1
fi

python3 - "${PHASE}" "${REPORT_DIR}" "${EXPLICIT_REPORT}" "${MAX_AGE_DAYS}" "${SKIP_GIT_CHECK}" "${ROOT}" <<'PY'
import datetime
import glob
import json
import os
import subprocess
import sys

phase = int(sys.argv[1])
report_dir = sys.argv[2]
explicit_report = sys.argv[3]
max_age_days = int(sys.argv[4])
skip_git_check = sys.argv[5] == "1"
repo_root = sys.argv[6]

# Master Plan Part 21.4-21.5 lean cap ceilings (never raisable per Dev Plan §0.2 item 17).
LEAN_CEILINGS = {
    "agent_turns_total": 6,
    "hermes_runs": 6,
    "hermes_processes": 2,
    "claude_processes": 1,
    "codex_processes": 1,
    "acp_processes": 1,
    "executor_processes_total": 2,
    "reporter_runs": 1,
    "build_jobs_on_hub": 1,
    "gomemlimit_bytes": 140 * 1024 * 1024,
    "window_heavy_budget_bytes": 4608 * 1024 * 1024,
}
MAX_8GB_HW_BYTES = 9 * 1024 * 1024 * 1024  # 9 GiB ceiling to reject 16 GB+ machines

def parse_ts(raw: str) -> datetime.datetime:
    if not raw:
        raise ValueError("empty timestamp")
    s = raw.strip()
    if s.endswith("Z"):
        s = s[:-1] + "+00:00"
    dt = datetime.datetime.fromisoformat(s)
    if dt.tzinfo is None:
        dt = dt.replace(tzinfo=datetime.timezone.utc)
    return dt.astimezone(datetime.timezone.utc)

def load_json(path: str):
    with open(path, "r", encoding="utf-8") as fh:
        return json.load(fh)

target_path = explicit_report
if not target_path:
    patterns = [
        os.path.join(report_dir, f"lean-loadtest-phase{phase}-*.json"),
        os.path.join(report_dir, "lean-loadtest-*.json"),
    ]
    candidates = []
    seen = set()
    for pat in patterns:
        for p in glob.glob(pat):
            ap = os.path.abspath(p)
            if ap in seen:
                continue
            seen.add(ap)
            try:
                data = load_json(ap)
            except Exception:
                continue
            if data.get("mode") != "reference":
                continue
            if data.get("phase") is not None and int(data.get("phase")) < phase:
                continue
            try:
                ts = parse_ts(data.get("finished_at") or data.get("started_at") or "")
            except Exception:
                ts = datetime.datetime.fromtimestamp(os.path.getmtime(ap), tz=datetime.timezone.utc)
            candidates.append((ts, ap))
    if not candidates:
        print(f"FAIL: no real-hub 'reference' lean loadtest report found for phase {phase} in {report_dir}")
        sys.exit(1)
    candidates.sort(key=lambda item: item[0], reverse=True)
    target_path = candidates[0][1]

if not os.path.isfile(target_path):
    print(f"FAIL: report file not found: {target_path}")
    sys.exit(1)

try:
    rep = load_json(target_path)
except Exception as exc:
    print(f"FAIL: could not parse JSON report {target_path}: {exc}")
    sys.exit(1)

failures = []

# 1. Must be real-hub reference mode (never ci-fake).
mode = rep.get("mode", "")
if mode != "reference":
    failures.append(f"report mode is {mode!r}; phase gate requires 'reference' (ci-fake is not valid gate evidence)")

# 2. Must be lean profile (8 GB baseline).
profile = rep.get("profile", "")
if profile != "lean":
    failures.append(f"report profile is {profile!r}; phase gate requires 'lean' (8 GB baseline)")

# 3. Phase coverage check.
rep_phase = rep.get("phase")
if rep_phase is None or int(rep_phase) < phase:
    failures.append(f"report phase is {rep_phase!r}; required >= {phase}")

# 4. Reject tools/ballast or non-8GB hardware (> 9 GiB RAM).
machine = rep.get("machine") or {}
if machine.get("ballast_used") is True:
    failures.append("report was produced with tools/ballast (rehearsal only; not valid gate evidence)")
mem_bytes = int(machine.get("mem_bytes") or 0)
if mem_bytes <= 0:
    failures.append("report missing machine.mem_bytes")
elif mem_bytes > MAX_8GB_HW_BYTES:
    gib = mem_bytes / (1024 ** 3)
    failures.append(f"machine.mem_bytes is {gib:.1f} GiB (> 9 GiB); gate must run on real 8 GB reference hardware, not 16 GB+ with ballast")

# 5. Report recency check (<= 7 days old).
now = datetime.datetime.now(datetime.timezone.utc)
ts_raw = rep.get("finished_at") or rep.get("started_at") or ""
try:
    rep_ts = parse_ts(ts_raw)
    age = now - rep_ts
    if age > datetime.timedelta(days=max_age_days):
        failures.append(f"report is {age.days}d {age.seconds // 3600}h old (max allowed: {max_age_days} days)")
    if age < -datetime.timedelta(hours=1):
        failures.append(f"report timestamp {ts_raw} is in the future")
except Exception as exc:
    failures.append(f"invalid finished_at timestamp {ts_raw!r}: {exc}")

# 6. Git commit ancestry check.
commit = (rep.get("git_commit") or "").strip()
if not skip_git_check:
    if not commit or commit == "unknown":
        failures.append("report missing git_commit")
    else:
        proc = subprocess.run(
            ["git", "-C", repo_root, "merge-base", "--is-ancestor", commit, "HEAD"],
            stdout=subprocess.PIPE,
            stderr=subprocess.PIPE,
            text=True,
        )
        if proc.returncode != 0:
            failures.append(f"report commit {commit} is not an ancestor of HEAD")

# 7. Caps ceiling check (refuse any raised Master Plan Part 21 budget line).
caps = rep.get("caps") or {}
if caps.get("caps_exceeded_profile") is True or int(caps.get("cap_refusals") or 0) > 0:
    failures.append("report recorded caps_exceeded_profile or cap_refusals > 0")
for key, ceiling in LEAN_CEILINGS.items():
    if key in caps and caps[key] is not None:
        val = int(caps[key])
        if val > ceiling:
            failures.append(f"cap {key}={val} exceeds Master Plan Part 21 lean ceiling {ceiling}")
if caps.get("codex_acp_share_slot") is False:
    failures.append("lean cap codex_acp_share_slot must be true")

# 8. Overall pass flag and every individual measure.
if rep.get("pass") is not True:
    failures.append("report top-level 'pass' is not true")

measures = rep.get("measures") or []
if not measures:
    failures.append("report contains no measures")
for m in measures:
    status = m.get("status", "")
    passed = m.get("pass", False)
    if status == "fail" or (not passed and status not in ("not_measured_in_ci", "skipped")):
        failures.append(f"measure {m.get('id')} FAILED: target={m.get('target')} actual={m.get('actual')}")
    if status == "not_measured_in_ci":
        failures.append(f"measure {m.get('id')} is marked 'not_measured_in_ci'; reference gate must measure all host rows")

if failures:
    print(f"FAIL: Phase {phase} 8 GB baseline gate check failed for {target_path}:")
    for f in failures:
        print(f"  - {f}")
    sys.exit(1)

print(
    f"PASS: Phase {phase} 8 GB baseline gate passed "
    f"(report={target_path}, commit={commit or 'skipped'}, finished_at={ts_raw}, measures={len(measures)})"
)
sys.exit(0)
PY
