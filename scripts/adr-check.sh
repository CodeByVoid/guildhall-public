#!/usr/bin/env bash
# Guild Hall must-not-change ADR citation gate (WP-512 / PROP-A12).
# Fails if a PR/diff touches protected paths (ops/policies/, internal/cleanup/denylist.go,
# internal/profile/caps.go, internal/profile/profile.go, internal/locks/, trailer code)
# without citing a valid ADR-NNNN in the PR body or commit messages.
#
# Usage:
#   scripts/adr-check.sh --files <f1,f2> --body <text> [--verify-exists]
#   scripts/adr-check.sh --base <ref> --head <ref> [--body <text> | --body-file <file>] [--verify-exists]
#   scripts/adr-check.sh --self-test
set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
REPO_ROOT="$(cd "${SCRIPT_DIR}/.." && pwd)"
DECISIONS_DIR="${REPO_ROOT}/docs/decisions"
BASE_REF=""
HEAD_REF="HEAD"
PR_BODY_TEXT="${PR_BODY:-}"
BODY_FILE=""
VERIFY_EXISTS=0
SELF_TEST=0
CHANGED_FILES=()

while [[ $# -gt 0 ]]; do
  case "$1" in
    --files)
      IFS=',' read -r -a split_files <<< "$2"
      CHANGED_FILES+=("${split_files[@]}")
      shift 2
      ;;
    --file)
      CHANGED_FILES+=("$2")
      shift 2
      ;;
    --base)
      BASE_REF="$2"
      shift 2
      ;;
    --head)
      HEAD_REF="$2"
      shift 2
      ;;
    --body)
      PR_BODY_TEXT="$2"
      shift 2
      ;;
    --body-file)
      BODY_FILE="$2"
      shift 2
      ;;
    --decisions-dir)
      DECISIONS_DIR="$2"
      shift 2
      ;;
    --verify-exists)
      VERIFY_EXISTS=1
      shift
      ;;
    --self-test)
      SELF_TEST=1
      shift
      ;;
    -h|--help)
      echo "Usage: $0 [--files f1,f2 | --base ref --head ref] [--body text | --body-file path] [--verify-exists] [--self-test]"
      exit 0
      ;;
    *)
      echo "adr-check.sh: unknown argument: $1" >&2
      exit 2
      ;;
  esac
done

run_self_test() {
  echo "adr-check.sh: running WP-512 self-test..."
  # 1. Protected path WITHOUT ADR citation MUST fail.
  if "$0" --files "ops/policies/default.yaml" --body "routine tweak" --decisions-dir "${DECISIONS_DIR}" >/dev/null 2>&1; then
    echo "FAIL: protected path without ADR unexpectedly passed" >&2
    exit 1
  fi
  if "$0" --files "backend/internal/cleanup/denylist.go" --body "edit denylist" --decisions-dir "${DECISIONS_DIR}" >/dev/null 2>&1; then
    echo "FAIL: cleanup/denylist.go without ADR unexpectedly passed" >&2
    exit 1
  fi
  if "$0" --files "backend/internal/locks/locks.go" --body "edit locks" --decisions-dir "${DECISIONS_DIR}" >/dev/null 2>&1; then
    echo "FAIL: internal/locks/ without ADR unexpectedly passed" >&2
    exit 1
  fi
  if "$0" --files "backend/internal/git/trailers.go" --body "edit trailers" --decisions-dir "${DECISIONS_DIR}" >/dev/null 2>&1; then
    echo "FAIL: internal/git/trailers.go without ADR unexpectedly passed" >&2
    exit 1
  fi
  # 2. Protected path WITH valid existing ADR citation MUST pass.
  "$0" --files "ops/policies/default.yaml,backend/internal/profile/caps.go" --body "Authorized by ADR-0001" --decisions-dir "${DECISIONS_DIR}" --verify-exists >/dev/null
  # 3. Protected path WITH nonexistent ADR citation + --verify-exists MUST fail.
  if "$0" --files "backend/internal/profile/caps.go" --body "See ADR-9999" --decisions-dir "${DECISIONS_DIR}" --verify-exists >/dev/null 2>&1; then
    echo "FAIL: nonexistent ADR-9999 with --verify-exists unexpectedly passed" >&2
    exit 1
  fi
  # 4. Unprotected path WITHOUT ADR citation MUST pass.
  "$0" --files "README.md,backend/internal/sbom/cyclonedx.go" --body "normal feature" --decisions-dir "${DECISIONS_DIR}" >/dev/null
  # 5. ADR index check MUST pass when docs/decisions/INDEX.md exists.
  if [[ -f "${DECISIONS_DIR}/INDEX.md" ]]; then
    "${SCRIPT_DIR}/adr-index.sh" --dir "${DECISIONS_DIR}" --check >/dev/null
  fi
  echo "adr-check.sh: self-test PASS (protected path gate + ADR existence + index check)."
  exit 0
}

if [[ "${SELF_TEST}" -eq 1 ]]; then
  run_self_test
fi

if [[ -n "${BODY_FILE}" ]]; then
  PR_BODY_TEXT="$(cat "${BODY_FILE}")"
fi

if [[ ${#CHANGED_FILES[@]} -eq 0 && -n "${BASE_REF}" ]]; then
  while IFS= read -r line; do
    [[ -n "${line}" ]] && CHANGED_FILES+=("${line}")
  done < <(git -C "${REPO_ROOT}" diff --name-only "${BASE_REF}...${HEAD_REF}")
  if [[ -z "${PR_BODY_TEXT}" ]]; then
    PR_BODY_TEXT="$(git -C "${REPO_ROOT}" log --format=%B "${BASE_REF}..${HEAD_REF}")"
  fi
fi

if [[ ${#CHANGED_FILES[@]} -eq 0 ]]; then
  echo "guildhall/adr-cited: PASS (no changed files provided)."
  exit 0
fi

is_protected() {
  local raw="$1"
  local norm="${raw#./}"
  norm="${norm#/}"
  local stripped="${norm#backend/}"

  for candidate in "${norm}" "${stripped}"; do
    case "${candidate}" in
      ops/policies/*)
        echo "ops-policies|Policy defaults and red-line boundaries (Dev Plan §0.2, WP-512)"
        return 0
        ;;
      internal/cleanup/denylist.go)
        echo "cleanup-denylist|Hard-coded clean-up never-delete list (Master Plan 12.7, Dev Plan §0.2 item 12)"
        return 0
        ;;
      internal/profile/caps.go|internal/profile/profile.go)
        echo "profile-caps|Hub profile caps and 8 GB baseline memory budget (Master Plan Part 21.4-21.5)"
        return 0
        ;;
      internal/locks/*)
        echo "branch-locks|Branch lock lease/fencing/boot-ID protocol (Dev Plan §0.2 item 11)"
        return 0
        ;;
      internal/git/trailers.go|internal/git/hooks.go)
        echo "commit-trailers|Master Plan 9.2 commit attribution trailers and hooks (Dev Plan §0.2 item 6)"
        return 0
        ;;
    esac
  done
  return 1
}

MATCHED_LINES=()
for f in "${CHANGED_FILES[@]}"; do
  [[ -z "${f}" ]] && continue
  if info="$(is_protected "${f}")"; then
    MATCHED_LINES+=("${f}|${info}")
  fi
done

if [[ ${#MATCHED_LINES[@]} -eq 0 ]]; then
  echo "guildhall/adr-cited: PASS (no protected must-not-change paths modified)."
  exit 0
fi

# Extract ADR-NNNN citations (case-insensitive ADR-NNNN, ADR NNNN, or docs/decisions/NNNN-*.md).
CITED_IDS=()
while IFS= read -r id; do
  [[ -n "${id}" && "${id}" != "0000" ]] && CITED_IDS+=("${id}")
done < <(
  printf '%s\n' "${PR_BODY_TEXT}" | python3 -c '
import re, sys
txt = sys.stdin.read()
ids = set()
for m in re.finditer(r"(?i)\bADR[-\s]([0-9]{4})\b", txt):
    ids.add(m.group(1))
for m in re.finditer(r"docs/decisions/([0-9]{4})-[A-Za-z0-9._-]+\.md", txt):
    ids.add(m.group(1))
for i in sorted(ids):
    print(i)
'
)

print_remediation() {
  echo "guildhall/adr-cited: FAIL — protected must-not-change path(s) modified without a valid ADR citation." >&2
  echo "Touched protected path(s):" >&2
  for entry in "${MATCHED_LINES[@]}"; do
    IFS='|' read -r p rule rationale <<< "${entry}"
    echo "  - ${p} (rule: ${rule} — ${rationale})" >&2
  done
  echo "Action required (Dev Plan §22.1 rule 3, WP-512):" >&2
  echo "  1. Create or reference an ADR in docs/decisions/NNNN-<slug>.md (status 'proposed' if changing §0.2/§16.10)." >&2
  echo "  2. Regenerate docs/decisions/INDEX.md with scripts/adr-index.sh." >&2
  echo "  3. Cite ADR-NNNN (for example: ADR-0435) in the PR body or commit message." >&2
}

if [[ ${#CITED_IDS[@]} -eq 0 ]]; then
  print_remediation
  exit 1
fi

if [[ "${VERIFY_EXISTS}" -eq 1 ]]; then
  VALID_COUNT=0
  MISSING=()
  for id in "${CITED_IDS[@]}"; do
    if compgen -G "${DECISIONS_DIR}/${id}-*.md" >/dev/null 2>&1; then
      VALID_COUNT=$((VALID_COUNT + 1))
    else
      MISSING+=("ADR-${id}")
    fi
  done
  if [[ "${VALID_COUNT}" -eq 0 ]]; then
    echo "guildhall/adr-cited: FAIL — cited ADR(s) not found in ${DECISIONS_DIR}: ${MISSING[*]}" >&2
    print_remediation
    exit 1
  fi
fi

FORMATTED=()
for id in "${CITED_IDS[@]}"; do
  FORMATTED+=("ADR-${id}")
done
echo "guildhall/adr-cited: PASS — protected path(s) authorized by ${FORMATTED[*]}."
exit 0
