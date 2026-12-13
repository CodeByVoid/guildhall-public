#!/usr/bin/env bash
# Guild Hall macOS build node installer (Dev Plan §20.10, Master Plan C15, WP-116).
#
# Installs `guild-buildd`, verifies Xcode/Command Line Tools and Tailscale, enrolls this Mac
# against the Guild Hall hub over pinned TLS 1.3, installs and loads the user LaunchAgent
# `com.guildhall.buildnode`, and prints live node status.
set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
DEFAULT_TEMPLATE="${SCRIPT_DIR}/com.guildhall.buildnode.plist.tmpl"

HUB_URL=""
TOKEN=""
HUB_PIN=""
NODE_NAME=""
NODE_HOME="${GUILDHALL_NODE_HOME:-${HOME}/GuildHallNode}"
BIN_DIR=""
LOCAL_BINARY=""
DOWNLOAD_URL=""
BINARY_SHA256=""
PLIST_TEMPLATE="${DEFAULT_TEMPLATE}"
PLIST_DIR="${HOME}/Library/LaunchAgents"
CACHE_CAP_GB="30"
SKIP_CHECKS="0"
NO_LOAD="0"
UNINSTALL="0"

usage() {
  cat <<'EOF'
Usage: install-mac.sh --hub <https://host:8483> --token <TOKEN> --pin <SHA256_PIN> [options]

Required (unless --uninstall):
  --hub <url>             Hub node channel URL (e.g. https://guildhall.ts.net:8483)
  --token <token>         One-time enrollment token from P18 Add build node
  --pin <pin>             Hub CA SPKI SHA-256 pin (aliases: --hub-pin, --ca-sha256)

Options:
  --name <name>           Display name for this build node (default: macOS hostname)
  --home <dir>            Node work folder (default: ~/GuildHallNode)
  --bin-dir <dir>         Install directory for guild-buildd (default: <home>/bin)
  --binary <path>         Install from a local guild-buildd binary instead of downloading
  --download-url <url>    Explicit download URL for guild-buildd-darwin-<arch>
  --binary-sha256 <hex>   Expected SHA-256 checksum of the guild-buildd binary
  --plist-template <path> Path to com.guildhall.buildnode.plist.tmpl
  --plist-dir <dir>       LaunchAgents directory (default: ~/Library/LaunchAgents)
  --cache-cap-gb <n>      Cache cap in GiB (default: 30)
  --no-load               Write LaunchAgent plist without calling launchctl bootstrap
  --skip-checks           Skip Xcode/CLT and Tailscale prerequisite checks
  --uninstall             Unload LaunchAgent and remove node certs and state
  -h, --help              Show this help message
EOF
}

log() {
  printf '[guild-buildnode] %s\n' "$*"
}

warn() {
  printf '[guild-buildnode] WARNING: %s\n' "$*" >&2
}

die() {
  printf '[guild-buildnode] ERROR: %s\n' "$*" >&2
  exit 1
}

while [[ $# -gt 0 ]]; do
  case "$1" in
    --hub)
      [[ $# -ge 2 ]] || die "--hub requires a value"
      HUB_URL="$2"
      shift 2
      ;;
    --token)
      [[ $# -ge 2 ]] || die "--token requires a value"
      TOKEN="$2"
      shift 2
      ;;
    --pin|--hub-pin|--ca-sha256)
      [[ $# -ge 2 ]] || die "$1 requires a value"
      HUB_PIN="$2"
      shift 2
      ;;
    --name)
      [[ $# -ge 2 ]] || die "--name requires a value"
      NODE_NAME="$2"
      shift 2
      ;;
    --home)
      [[ $# -ge 2 ]] || die "--home requires a value"
      NODE_HOME="$2"
      shift 2
      ;;
    --bin-dir)
      [[ $# -ge 2 ]] || die "--bin-dir requires a value"
      BIN_DIR="$2"
      shift 2
      ;;
    --binary)
      [[ $# -ge 2 ]] || die "--binary requires a value"
      LOCAL_BINARY="$2"
      shift 2
      ;;
    --download-url)
      [[ $# -ge 2 ]] || die "--download-url requires a value"
      DOWNLOAD_URL="$2"
      shift 2
      ;;
    --binary-sha256)
      [[ $# -ge 2 ]] || die "--binary-sha256 requires a value"
      BINARY_SHA256="$2"
      shift 2
      ;;
    --plist-template)
      [[ $# -ge 2 ]] || die "--plist-template requires a value"
      PLIST_TEMPLATE="$2"
      shift 2
      ;;
    --plist-dir)
      [[ $# -ge 2 ]] || die "--plist-dir requires a value"
      PLIST_DIR="$2"
      shift 2
      ;;
    --cache-cap-gb)
      [[ $# -ge 2 ]] || die "--cache-cap-gb requires a value"
      CACHE_CAP_GB="$2"
      shift 2
      ;;
    --no-load)
      NO_LOAD="1"
      shift
      ;;
    --skip-checks)
      SKIP_CHECKS="1"
      shift
      ;;
    --uninstall)
      UNINSTALL="1"
      shift
      ;;
    -h|--help)
      usage
      exit 0
      ;;
    *)
      die "unknown option: $1"
      ;;
  esac
done

if [[ -z "${BIN_DIR}" ]]; then
  BIN_DIR="${NODE_HOME}/bin"
fi
BIN_PATH="${BIN_DIR}/guild-buildd"

if [[ "${UNINSTALL}" == "1" ]]; then
  if [[ -x "${BIN_PATH}" ]]; then
    "${BIN_PATH}" --node uninstall --home "${NODE_HOME}" --plist-dir "${PLIST_DIR}"
  else
    launchctl bootout "gui/$(id -u)/com.guildhall.buildnode" >/dev/null 2>&1 || true
    rm -f "${PLIST_DIR}/com.guildhall.buildnode.plist"
    log "LaunchAgent com.guildhall.buildnode removed (binary not found at ${BIN_PATH})"
  fi
  exit 0
fi

[[ "$(uname -s)" == "Darwin" ]] || die "install-mac.sh is only supported on macOS"
[[ -n "${HUB_URL}" ]] || die "--hub is required"
[[ -n "${TOKEN}" ]] || die "--token is required"
[[ -n "${HUB_PIN}" ]] || die "--pin (or --ca-sha256 / --hub-pin) is required"

if [[ -z "${NODE_NAME}" ]]; then
  NODE_NAME="$(scutil --get ComputerName 2>/dev/null || hostname -s || echo 'mac-build-node')"
fi

RAW_ARCH="$(uname -m)"
case "${RAW_ARCH}" in
  arm64|aarch64) ARCH="arm64" ;;
  x86_64)        ARCH="amd64" ;;
  *)             die "unsupported macOS architecture: ${RAW_ARCH}" ;;
esac

check_prerequisites() {
  log "Checking macOS prerequisites..."

  if ! command -v git >/dev/null 2>&1; then
    die "git is required (install Xcode Command Line Tools: xcode-select --install)"
  fi

  if ! xcode-select -p >/dev/null 2>&1; then
    die "Xcode or Command Line Tools not installed. Run: xcode-select --install"
  fi
  log "Developer directory: $(xcode-select -p)"

  if command -v xcodebuild >/dev/null 2>&1 && xcodebuild -version >/dev/null 2>&1; then
    XCODE_VER="$(xcodebuild -version | head -n 1)"
    log "Xcode detected: ${XCODE_VER}"
  else
    warn "Full Xcode.app is not active; iOS/tvOS simulator and UI-test jobs will not be advertised until Xcode is installed and license accepted."
  fi

  if command -v tailscale >/dev/null 2>&1; then
    if tailscale status >/dev/null 2>&1; then
      log "Tailscale is connected."
    else
      warn "Tailscale is installed but not connected. Join your tailnet with: tailscale up --advertise-tags=tag:guild-node"
    fi
  else
    die "Tailscale CLI not found. Install Tailscale and join with tag:guild-node before enrolling."
  fi
}

install_binary() {
  mkdir -p "${BIN_DIR}"
  local tmp_bin
  tmp_bin="$(mktemp "${BIN_DIR}/.guild-buildd.tmp.XXXXXX")"
  trap 'rm -f "${tmp_bin:-}"' RETURN

  if [[ -n "${LOCAL_BINARY}" ]]; then
    [[ -f "${LOCAL_BINARY}" ]] || die "local binary not found: ${LOCAL_BINARY}"
    cp "${LOCAL_BINARY}" "${tmp_bin}"
  else
    local dl_url="${DOWNLOAD_URL}"
    if [[ -z "${dl_url}" ]]; then
      local hub_base="${HUB_URL%/}"
      dl_url="${hub_base}/downloads/guild-buildd-darwin-${ARCH}"
    fi
    log "Downloading guild-buildd for darwin/${ARCH}..."
    local curl_args=(--fail --silent --show-error --location --proto '=https' --tlsv1.3 -o "${tmp_bin}")
    if [[ "${HUB_PIN}" == sha256//* ]]; then
      curl_args+=(--insecure --pinnedpubkey "${HUB_PIN}")
    fi
    curl "${curl_args[@]}" "${dl_url}" || die "failed to download guild-buildd from ${dl_url}"
  fi

  if [[ -n "${BINARY_SHA256}" ]]; then
    local expected_lower
    expected_lower="$(printf '%s' "${BINARY_SHA256}" | tr '[:upper:]' '[:lower:]')"
    printf '%s  %s\n' "${expected_lower}" "${tmp_bin}" | shasum -a 256 -c - >/dev/null \
      || die "SHA-256 verification failed for guild-buildd"
    log "Verified guild-buildd SHA-256 checksum."
  fi

  chmod 755 "${tmp_bin}"
  mv "${tmp_bin}" "${BIN_PATH}"
  trap - RETURN
  log "Installed guild-buildd to ${BIN_PATH}"
}

if [[ "${SKIP_CHECKS}" != "1" ]]; then
  check_prerequisites
fi

# Prepare node work folder layout (~/GuildHallNode/{jobs,cache,run,certs}) & disable Spotlight indexing.
mkdir -p "${NODE_HOME}/jobs" "${NODE_HOME}/cache" "${NODE_HOME}/run/logs" "${NODE_HOME}/certs"
chmod 700 "${NODE_HOME}/certs"
touch "${NODE_HOME}/.metadata_never_index"

install_binary

log "Enrolling node '${NODE_NAME}' with hub ${HUB_URL}..."
"${BIN_PATH}" --node enroll \
  --home "${NODE_HOME}" \
  --hub "${HUB_URL}" \
  --token "${TOKEN}" \
  --pin "${HUB_PIN}" \
  --name "${NODE_NAME}" \
  --cache-cap-gb "${CACHE_CAP_GB}"

log "Installing macOS LaunchAgent com.guildhall.buildnode..."
SERVICE_ARGS=(--node service install --home "${NODE_HOME}" --binary "${BIN_PATH}" --plist-dir "${PLIST_DIR}")
if [[ -f "${PLIST_TEMPLATE}" ]]; then
  SERVICE_ARGS+=(--template "${PLIST_TEMPLATE}")
fi
if [[ "${NO_LOAD}" == "1" ]]; then
  SERVICE_ARGS+=(--no-load)
fi
"${BIN_PATH}" "${SERVICE_ARGS[@]}"

INSTALLED_PLIST="${PLIST_DIR}/com.guildhall.buildnode.plist"
if command -v plutil >/dev/null 2>&1 && [[ -f "${INSTALLED_PLIST}" ]]; then
  plutil -lint "${INSTALLED_PLIST}" >/dev/null || die "plutil -lint failed on ${INSTALLED_PLIST}"
  log "Validated plist with plutil -lint: ${INSTALLED_PLIST}"
fi

log "Verifying node status..."
"${BIN_PATH}" --node status --home "${NODE_HOME}"
log "Done! Build node '${NODE_NAME}' is installed."
