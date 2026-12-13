#!/usr/bin/env bash
# Guild Hall Android Release APK Size Gate (Dev Plan §10.8, WP-214).
# Verifies that the built release APK is <= 15 MiB (15,728,640 bytes; binary sizes per Dev Plan §0).
set -euo pipefail

MAX_BYTES=15728640
APK_PATH=""

usage() {
  cat >&2 <<'EOF'
Usage: check-release-size.sh [--max-bytes <bytes>] [path/to/app-release.apk]

Verifies the release APK exists, is non-empty, and is <= 15 MiB (15,728,640 bytes).
When no APK path is provided, searches standard Guild Hall Android release output paths.
EOF
}

while [[ $# -gt 0 ]]; do
  case "$1" in
    --max-bytes)
      if [[ $# -lt 2 ]]; then
        echo "ERROR: --max-bytes requires a numeric argument" >&2
        exit 2
      fi
      MAX_BYTES="$2"
      shift 2
      ;;
    -h|--help)
      usage
      exit 0
      ;;
    *)
      if [[ -n "$APK_PATH" ]]; then
        echo "ERROR: unexpected extra argument: $1" >&2
        usage
        exit 2
      fi
      APK_PATH="$1"
      shift
      ;;
  esac
done

if ! [[ "$MAX_BYTES" =~ ^[0-9]+$ ]] || [[ "$MAX_BYTES" -le 0 ]]; then
  echo "ERROR: max bytes must be a positive integer (got '$MAX_BYTES')" >&2
  exit 2
fi

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
ANDROID_DIR="$(cd "${SCRIPT_DIR}/.." && pwd)"

if [[ -z "$APK_PATH" ]]; then
  for candidate in \
    "${ANDROID_DIR}/build/modules/app/outputs/apk/release/app-release.apk" \
    "${ANDROID_DIR}/build/modules/app/outputs/apk/release/app-release-unsigned.apk" \
    "${ANDROID_DIR}/app/build/outputs/apk/release/app-release.apk" \
    "${ANDROID_DIR}/app/build/outputs/apk/release/app-release-unsigned.apk"; do
    if [[ -f "$candidate" ]]; then
      APK_PATH="$candidate"
      break
    fi
  done
fi

if [[ -z "$APK_PATH" || ! -f "$APK_PATH" ]]; then
  echo "FAIL: release APK not found (checked default paths under ${ANDROID_DIR}). Run './gradlew :app:assembleRelease' first." >&2
  exit 1
fi

SIZE_BYTES="$(wc -c < "$APK_PATH" | tr -d '[:space:]')"
if ! [[ "$SIZE_BYTES" =~ ^[0-9]+$ ]] || [[ "$SIZE_BYTES" -le 0 ]]; then
  echo "FAIL: release APK is empty or unreadable: ${APK_PATH}" >&2
  exit 1
fi

SIZE_MIB="$(awk -v b="$SIZE_BYTES" 'BEGIN { printf "%.2f", b / 1048576.0 }')"
MAX_MIB="$(awk -v b="$MAX_BYTES" 'BEGIN { printf "%.2f", b / 1048576.0 }')"

if [[ "$SIZE_BYTES" -gt "$MAX_BYTES" ]]; then
  OVER_BYTES=$((SIZE_BYTES - MAX_BYTES))
  echo "FAIL: release APK exceeds budget: ${APK_PATH} is ${SIZE_BYTES} bytes (${SIZE_MIB} MiB), limit is ${MAX_BYTES} bytes (${MAX_MIB} MiB), over by ${OVER_BYTES} bytes." >&2
  exit 1
fi

HEADROOM_BYTES=$((MAX_BYTES - SIZE_BYTES))
HEADROOM_MIB="$(awk -v b="$HEADROOM_BYTES" 'BEGIN { printf "%.2f", b / 1048576.0 }')"
echo "PASS: release APK size OK: ${APK_PATH} = ${SIZE_BYTES} bytes (${SIZE_MIB} MiB) <= ${MAX_BYTES} bytes (${MAX_MIB} MiB); headroom ${HEADROOM_MIB} MiB."
