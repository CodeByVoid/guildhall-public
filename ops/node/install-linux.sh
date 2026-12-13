#!/usr/bin/env bash
# Guild Hall Linux Android-only build node installer (Dev Plan §20.20, Master Plan C15, WP-190).
#
# Installs cross-built `guild-buildd` (linux/amd64 or linux/arm64, node mode only), verifies
# JDK 21, Android SDK command-line tools (no emulator), Git, and Tailscale (`tag:guild-node`),
# enrolls the node over pinned TLS 1.3 using a one-time token, installs and enables the systemd
# service `guildhall-node.service`, and displays live node status.
#
# Note: Linux build nodes execute Android Gradle compile/test/assemble jobs only — never signing
# (`linux_node_no_signing`) and no Android emulator required.
set -euo pipefail

HUB_URL=""
TOKEN=""
HUB_PIN=""
NODE_NAME=""
NODE_USER="guildnode"
NODE_HOME=""
BIN_DIR=""
LOCAL_BINARY=""
DOWNLOAD_URL=""
BINARY_SHA256=""
UNIT_DIR="/etc/systemd/system"
SERVICE_NAME="guildhall-node.service"
ANDROID_HOME_DIR="${ANDROID_HOME:-${ANDROID_SDK_ROOT:-}}"
JAVA_HOME_DIR="${JAVA_HOME:-}"
CACHE_CAP_GB="30"
NO_START="0"
SKIP_CHECKS="0"
UNINSTALL="0"

usage() {
  cat <<'EOF'
Usage: install-linux.sh --hub <https://host:8483> --token <TOKEN> --pin <SHA256_PIN> [options]

Required (unless --uninstall):
  --hub <url>             Hub node channel URL (e.g. https://guildhall.ts.net:8483)
  --token <token>         One-time enrollment token from P18 Add build node
  --pin <pin>             Hub CA SPKI SHA-256 pin (aliases: --hub-pin, --ca-sha256)

Options:
  --name <name>           Display name for this build node (default: hostname)
  --user <user>           Dedicated Linux user for systemd service (default: guildnode)
  --home <dir>            Node work folder (default: /home/<user>/GuildNode)
  --bin-dir <dir>         Install directory for guild-buildd (default: <home>/bin)
  --binary <path>         Install from a local guild-buildd binary instead of downloading
  --download-url <url>    Explicit download URL for guild-buildd-linux-<arch>
  --binary-sha256 <hex>   Expected SHA-256 checksum of guild-buildd
  --android-home <dir>    Android SDK root (default: $ANDROID_HOME or /opt/android-sdk)
  --java-home <dir>       JDK 21 home directory (default: $JAVA_HOME or auto-detected)
  --unit-dir <dir>        Systemd unit directory (default: /etc/systemd/system)
  --cache-cap-gb <n>      Cache directory cap in GiB (default: 30)
  --no-start              Write systemd unit without running systemctl enable --now
  --skip-checks           Skip JDK 21, Android SDK, and Tailscale prerequisite checks
  --uninstall             Stop/remove systemd unit and delete local node certs and state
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
    --user)
      [[ $# -ge 2 ]] || die "--user requires a value"
      NODE_USER="$2"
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
    --android-home)
      [[ $# -ge 2 ]] || die "--android-home requires a value"
      ANDROID_HOME_DIR="$2"
      shift 2
      ;;
    --java-home)
      [[ $# -ge 2 ]] || die "--java-home requires a value"
      JAVA_HOME_DIR="$2"
      shift 2
      ;;
    --unit-dir)
      [[ $# -ge 2 ]] || die "--unit-dir requires a value"
      UNIT_DIR="$2"
      shift 2
      ;;
    --cache-cap-gb)
      [[ $# -ge 2 ]] || die "--cache-cap-gb requires a value"
      CACHE_CAP_GB="$2"
      shift 2
      ;;
    --no-start)
      NO_START="1"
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

if [[ -z "${NODE_HOME}" ]]; then
  NODE_HOME="/home/${NODE_USER}/GuildNode"
fi
if [[ -z "${BIN_DIR}" ]]; then
  BIN_DIR="${NODE_HOME}/bin"
fi
BIN_PATH="${BIN_DIR}/guild-buildd"

if [[ "${UNINSTALL}" == "1" ]]; then
  log "Uninstalling Linux build node (${SERVICE_NAME})..."
  if [[ -x "${BIN_PATH}" ]]; then
    "${BIN_PATH}" --node uninstall --home "${NODE_HOME}" --service-name "${SERVICE_NAME}" --unit-dir "${UNIT_DIR}"
  else
    if command -v systemctl >/dev/null 2>&1; then
      systemctl disable --now "${SERVICE_NAME}" >/dev/null 2>&1 || true
    fi
    rm -f "${UNIT_DIR}/${SERVICE_NAME}"
    if command -v systemctl >/dev/null 2>&1; then
      systemctl daemon-reload >/dev/null 2>&1 || true
    fi
    log "Removed systemd unit ${UNIT_DIR}/${SERVICE_NAME}"
  fi
  exit 0
fi

if [[ "${SKIP_CHECKS}" != "1" ]]; then
  [[ "$(uname -s)" == "Linux" ]] || die "install-linux.sh is only supported on Linux"
fi
[[ -n "${HUB_URL}" ]] || die "--hub is required"
[[ -n "${TOKEN}" ]] || die "--token is required"
[[ -n "${HUB_PIN}" ]] || die "--pin (or --ca-sha256 / --hub-pin) is required"

if [[ -z "${NODE_NAME}" ]]; then
  NODE_NAME="$(hostname -s 2>/dev/null || echo 'linux-android-node')"
fi

RAW_ARCH="$(uname -m)"
case "${RAW_ARCH}" in
  x86_64|amd64)  ARCH="amd64" ;;
  aarch64|arm64) ARCH="arm64" ;;
  *)             die "unsupported Linux architecture: ${RAW_ARCH} (expected x86_64 or aarch64)" ;;
esac

if [[ -z "${ANDROID_HOME_DIR}" && -d "/opt/android-sdk" ]]; then
  ANDROID_HOME_DIR="/opt/android-sdk"
fi

check_prerequisites() {
  log "Checking Linux Android-only build node prerequisites (Dev Plan §20.20, WP-190)..."

  if ! command -v git >/dev/null 2>&1; then
    die "git is required (sudo apt-get install -y git)"
  fi

  # 1. Temurin / OpenJDK 21.
  local java_bin="java"
  if [[ -n "${JAVA_HOME_DIR}" && -x "${JAVA_HOME_DIR}/bin/java" ]]; then
    java_bin="${JAVA_HOME_DIR}/bin/java"
  fi
  if ! command -v "${java_bin}" >/dev/null 2>&1; then
    die "JDK 21 is required (install Temurin JDK 21 and set JAVA_HOME)."
  fi
  local java_ver_out
  java_ver_out="$("${java_bin}" -version 2>&1 | head -n 1)"
  if [[ "${java_ver_out}" != *"\"21"* && "${java_ver_out}" != *" 21."* ]]; then
    warn "Detected Java (${java_ver_out}); Guild Hall Android builds are pinned to JDK 21."
  else
    log "JDK detected: ${java_ver_out}"
  fi

  # 2. Android SDK command-line tools (no emulator required).
  if [[ -z "${ANDROID_HOME_DIR}" || ! -d "${ANDROID_HOME_DIR}" ]]; then
    die "Android SDK directory not found. Install Android SDK command-line tools and set ANDROID_HOME (or pass --android-home)."
  fi
  local sdkmgr=""
  for cand in \
    "${ANDROID_HOME_DIR}/cmdline-tools/latest/bin/sdkmanager" \
    "${ANDROID_HOME_DIR}/cmdline-tools/bin/sdkmanager"; do
    if [[ -x "${cand}" ]]; then
      sdkmgr="${cand}"
      break
    fi
  done
  if [[ -z "${sdkmgr}" ]] && command -v sdkmanager >/dev/null 2>&1; then
    sdkmgr="$(command -v sdkmanager)"
  fi
  if [[ -z "${sdkmgr}" ]]; then
    die "Android sdkmanager not found under ${ANDROID_HOME_DIR}/cmdline-tools/latest/bin (see ops/node-setup/linux.md)."
  fi
  if [[ ! -d "${ANDROID_HOME_DIR}/platforms" ]] || ! ls "${ANDROID_HOME_DIR}/platforms"/android-* >/dev/null 2>&1; then
    die "No Android SDK platform installed under ${ANDROID_HOME_DIR}/platforms (run sdkmanager 'platforms;android-36' 'build-tools;36.0.0')."
  fi
  log "Android SDK command-line tools detected at ${ANDROID_HOME_DIR} (emulator not required)."

  # 3. Tailscale connected with tag:guild-node.
  if command -v tailscale >/dev/null 2>&1; then
    if tailscale status >/dev/null 2>&1; then
      log "Tailscale is connected."
    else
      warn "Tailscale is installed but not connected. Join with: sudo tailscale up --advertise-tags=tag:guild-node"
    fi
  else
    die "Tailscale CLI not found. Install Tailscale and join with tag:guild-node before enrolling."
  fi
}

ensure_node_user() {
  if [[ "$(id -u)" == "0" ]]; then
    if ! id -u "${NODE_USER}" >/dev/null 2>&1; then
      log "Creating dedicated non-sudo user '${NODE_USER}'..."
      useradd --create-home --shell /usr/sbin/nologin "${NODE_USER}"
    fi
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
      dl_url="${hub_base}/downloads/guild-buildd-linux-${ARCH}"
    fi
    log "Downloading guild-buildd for linux/${ARCH}..."
    local curl_args=(--fail --silent --show-error --location --proto '=https' --tlsv1.3 -o "${tmp_bin}")
    if [[ "${HUB_PIN}" == sha256//* ]]; then
      curl_args+=(--insecure --pinnedpubkey "${HUB_PIN}")
    fi
    curl "${curl_args[@]}" "${dl_url}" || die "failed to download guild-buildd from ${dl_url}"
  fi

  if [[ -n "${BINARY_SHA256}" ]]; then
    local expected_lower
    expected_lower="$(printf '%s' "${BINARY_SHA256}" | tr '[:upper:]' '[:lower:]')"
    printf '%s  %s\n' "${expected_lower}" "${tmp_bin}" | sha256sum -c - >/dev/null \
      || die "SHA-256 verification failed for guild-buildd"
    log "Verified guild-buildd SHA-256 checksum."
  fi

  chmod 755 "${tmp_bin}"
  mv "${tmp_bin}" "${BIN_PATH}"
  trap - RETURN
  log "Installed guild-buildd to ${BIN_PATH}"
}

write_systemd_unit() {
  mkdir -p "${UNIT_DIR}"
  local unit_path="${UNIT_DIR}/${SERVICE_NAME}"
  local env_lines="Environment=GUILDHALL_NODE_HOME=${NODE_HOME}"
  if [[ -n "${ANDROID_HOME_DIR}" ]]; then
    env_lines="${env_lines}"$'\n'"Environment=ANDROID_HOME=${ANDROID_HOME_DIR}"
    env_lines="${env_lines}"$'\n'"Environment=ANDROID_SDK_ROOT=${ANDROID_HOME_DIR}"
  fi
  if [[ -n "${JAVA_HOME_DIR}" ]]; then
    env_lines="${env_lines}"$'\n'"Environment=JAVA_HOME=${JAVA_HOME_DIR}"
  fi

  cat >"${unit_path}" <<EOF
[Unit]
Description=Guild Hall Build Node (Linux Android-only)
After=network-online.target tailscaled.service
Wants=network-online.target

[Service]
Type=simple
User=${NODE_USER}
Group=${NODE_USER}
${env_lines}
ExecStart=${BIN_PATH} --node run --home ${NODE_HOME}
Restart=on-failure
RestartSec=10
Nice=5
NoNewPrivileges=true

[Install]
WantedBy=multi-user.target
EOF
  chmod 644 "${unit_path}"
  log "Wrote systemd unit ${unit_path}"

  if [[ "${NO_START}" != "1" ]] && command -v systemctl >/dev/null 2>&1; then
    systemctl daemon-reload
    systemctl enable --now "${SERVICE_NAME}"
    log "Enabled and started ${SERVICE_NAME}"
  fi
}

if [[ "${SKIP_CHECKS}" != "1" ]]; then
  check_prerequisites
fi

ensure_node_user

mkdir -p "${NODE_HOME}/jobs" "${NODE_HOME}/cache" "${NODE_HOME}/run/logs" "${NODE_HOME}/certs"
chmod 700 "${NODE_HOME}/certs"

install_binary

if [[ "$(id -u)" == "0" ]] && id -u "${NODE_USER}" >/dev/null 2>&1; then
  chown -R "${NODE_USER}:${NODE_USER}" "${NODE_HOME}"
fi

log "Enrolling Linux Android-only node '${NODE_NAME}' with hub ${HUB_URL}..."
ENROLL_ENV=()
if [[ -n "${ANDROID_HOME_DIR}" ]]; then
  ENROLL_ENV+=(ANDROID_HOME="${ANDROID_HOME_DIR}" ANDROID_SDK_ROOT="${ANDROID_HOME_DIR}")
fi
if [[ -n "${JAVA_HOME_DIR}" ]]; then
  ENROLL_ENV+=(JAVA_HOME="${JAVA_HOME_DIR}")
fi

env "${ENROLL_ENV[@]}" "${BIN_PATH}" --node enroll \
  --home "${NODE_HOME}" \
  --hub "${HUB_URL}" \
  --token "${TOKEN}" \
  --pin "${HUB_PIN}" \
  --name "${NODE_NAME}" \
  --os linux \
  --cache-cap-gb "${CACHE_CAP_GB}"

if [[ "$(id -u)" == "0" ]] && id -u "${NODE_USER}" >/dev/null 2>&1; then
  chown -R "${NODE_USER}:${NODE_USER}" "${NODE_HOME}"
fi

write_systemd_unit

log "Verifying node status..."
env "${ENROLL_ENV[@]}" "${BIN_PATH}" --node status --home "${NODE_HOME}" --unit-dir "${UNIT_DIR}"
log "Done! Linux Android-only build node '${NODE_NAME}' is installed."
