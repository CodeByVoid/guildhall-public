#!/usr/bin/env bash
# Guild Hall macOS DMG packager (WP-147, Dev Plan §7.8–§7.9, Master Plan Part 22.8).
# Packages a Developer ID–signed, hardened-runtime, notarized GuildHallMac.app into a
# compressed UDZO .dmg with an /Applications symlink, enforces the <= 40 MiB app bundle
# budget, optionally signs/notarizes/staples the .dmg itself, and writes a .sha256 sidecar.
#
# Never echoes or persists secret values or credential paths.

set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
PACKAGING_DIR="$(cd "$SCRIPT_DIR/.." && pwd)"

APP_PATH=""
OUTPUT_DMG=""
LAYOUT_JSON="$PACKAGING_DIR/dmg-layout.json"
VOLUME_NAME=""
SIGN_IDENTITY=""
NOTARIZE=0
ASC_KEY_PATH="${GUILD_ASC_KEY_PATH:-}"
ASC_KEY_ID="${GUILD_ASC_KEY_ID:-}"
ASC_ISSUER_ID="${GUILD_ASC_ISSUER_ID:-}"
SKIP_CODESIGN_VERIFY=0
CHECK_SIZE=1

usage() {
  cat <<'EOF'
Usage: package-dmg.sh --app <GuildHallMac.app> --output <GuildHall.dmg> [options]

Options:
  --app <path>                Path to signed GuildHallMac.app bundle (required)
  --output <path>             Destination .dmg path (required)
  --layout <path>             Path to dmg-layout.json (default: ../dmg-layout.json)
  --volume-name <name>        Override volume name from dmg-layout.json
  --sign-identity <identity>  Optional Developer ID identity to codesign the .dmg
  --notarize                  Notarize and staple the .dmg via xcrun notarytool & stapler
  --asc-key-path <path>       RAM-disk App Store Connect API .p8 key path (env: GUILD_ASC_KEY_PATH)
  --asc-key-id <id>           App Store Connect API key ID (env: GUILD_ASC_KEY_ID)
  --asc-issuer-id <uuid>      App Store Connect API issuer ID (env: GUILD_ASC_ISSUER_ID)
  --skip-codesign-verify      Skip codesign / hardened-runtime / spctl checks (local dry-run only)
  --no-size-check             Disable the 40 MiB app bundle budget check
  -h, --help                  Show this help
EOF
}

while [[ $# -gt 0 ]]; do
  case "$1" in
    --app)
      APP_PATH="${2:-}"
      shift 2
      ;;
    --output)
      OUTPUT_DMG="${2:-}"
      shift 2
      ;;
    --layout)
      LAYOUT_JSON="${2:-}"
      shift 2
      ;;
    --volume-name)
      VOLUME_NAME="${2:-}"
      shift 2
      ;;
    --sign-identity)
      SIGN_IDENTITY="${2:-}"
      shift 2
      ;;
    --notarize)
      NOTARIZE=1
      shift
      ;;
    --asc-key-path)
      ASC_KEY_PATH="${2:-}"
      shift 2
      ;;
    --asc-key-id)
      ASC_KEY_ID="${2:-}"
      shift 2
      ;;
    --asc-issuer-id)
      ASC_ISSUER_ID="${2:-}"
      shift 2
      ;;
    --skip-codesign-verify)
      SKIP_CODESIGN_VERIFY=1
      shift
      ;;
    --no-size-check)
      CHECK_SIZE=0
      shift
      ;;
    -h|--help)
      usage
      exit 0
      ;;
    *)
      echo "package-dmg: unknown argument: $1" >&2
      usage >&2
      exit 2
      ;;
  esac
done

if [[ -z "$APP_PATH" || -z "$OUTPUT_DMG" ]]; then
  echo "package-dmg: --app and --output are required" >&2
  usage >&2
  exit 2
fi

if [[ ! -d "$APP_PATH" ]]; then
  echo "package-dmg: app bundle not found: $APP_PATH" >&2
  exit 1
fi

if [[ ! -f "$LAYOUT_JSON" ]]; then
  echo "package-dmg: layout file not found: $LAYOUT_JSON" >&2
  exit 1
fi

# Read non-secret layout settings from dmg-layout.json via Python3 or Ruby fallback.
read_layout_field() {
  local field="$1"
  local default_val="$2"
  if command -v ruby >/dev/null 2>&1; then
    ruby -rjson -e '
      data = JSON.parse(File.read(ARGV[0]))
      val = data[ARGV[1]]
      puts(val.nil? ? ARGV[2] : val.to_s)
    ' "$LAYOUT_JSON" "$field" "$default_val"
  else
    printf '%s\n' "$default_val"
  fi
}

if [[ -z "$VOLUME_NAME" ]]; then
  VOLUME_NAME="$(read_layout_field "volume_name" "Guild Hall")"
fi
DMG_FORMAT="$(read_layout_field "format" "UDZO")"
ZLIB_LEVEL="$(read_layout_field "zlib_level" "9")"
MAX_BUNDLE_BYTES="$(read_layout_field "max_bundle_size_bytes" "41943040")"

# 1. Enforce DP §7.8 app bundle size budget (<= 40 MiB = 41,943,040 bytes).
if [[ "$CHECK_SIZE" -eq 1 ]]; then
  BUNDLE_KIB="$(du -sk "$APP_PATH" | awk '{print $1}')"
  BUNDLE_BYTES=$((BUNDLE_KIB * 1024))
  if (( BUNDLE_BYTES > MAX_BUNDLE_BYTES )); then
    echo "package-dmg: app bundle size (${BUNDLE_BYTES} bytes) exceeds budget (${MAX_BUNDLE_BYTES} bytes / 40 MiB)" >&2
    exit 1
  fi
fi

# 2. Verify code signature, Hardened Runtime flag, and Gatekeeper assessment before packaging.
if [[ "$SKIP_CODESIGN_VERIFY" -eq 0 ]]; then
  codesign --verify --deep --strict --verbose=2 "$APP_PATH"
  CODESIGN_INFO="$(codesign -dvv "$APP_PATH" 2>&1 || true)"
  if ! grep -Eq 'flags=.*runtime' <<<"$CODESIGN_INFO"; then
    echo "package-dmg: app bundle is missing Hardened Runtime (--options runtime)" >&2
    exit 1
  fi
  spctl -a -vv "$APP_PATH"
fi

# 3. Stage clean DMG payload with /Applications symlink.
STAGING_DIR="$(mktemp -d "${TMPDIR:-/tmp}/guildhall-dmg-stage.XXXXXX")"
cleanup() {
  if [[ -n "${STAGING_DIR:-}" && -d "$STAGING_DIR" ]]; then
    rm -rf "$STAGING_DIR"
  fi
}
trap cleanup EXIT

APP_BASENAME="$(basename "$APP_PATH")"
ditto "$APP_PATH" "$STAGING_DIR/$APP_BASENAME"
ln -s /Applications "$STAGING_DIR/Applications"

OUTPUT_DIR="$(dirname "$OUTPUT_DMG")"
mkdir -p "$OUTPUT_DIR"
rm -f "$OUTPUT_DMG"

hdiutil create \
  -volname "$VOLUME_NAME" \
  -srcfolder "$STAGING_DIR" \
  -ov \
  -format "$DMG_FORMAT" \
  -imagekey "zlib-level=$ZLIB_LEVEL" \
  "$OUTPUT_DMG"

# 4. Optionally codesign the DMG itself with Developer ID Application.
if [[ -n "$SIGN_IDENTITY" ]]; then
  codesign --force --timestamp --sign "$SIGN_IDENTITY" "$OUTPUT_DMG"
  codesign --verify --verbose=2 "$OUTPUT_DMG"
fi

# 5. Optionally notarize and staple the DMG using the RAM-disk ASC API key.
if [[ "$NOTARIZE" -eq 1 ]]; then
  if [[ -z "$ASC_KEY_PATH" || ! -f "$ASC_KEY_PATH" || -z "$ASC_KEY_ID" || -z "$ASC_ISSUER_ID" ]]; then
    echo "package-dmg: --notarize requires ASC key file, key ID, and issuer ID" >&2
    exit 1
  fi
  xcrun notarytool submit "$OUTPUT_DMG" \
    --key "$ASC_KEY_PATH" \
    --key-id "$ASC_KEY_ID" \
    --issuer "$ASC_ISSUER_ID" \
    --wait
  xcrun stapler staple "$OUTPUT_DMG"
  xcrun stapler validate "$OUTPUT_DMG"
  spctl -a -t open --context context:primary-signature -vv "$OUTPUT_DMG"
fi

# 6. Write SHA-256 sidecar matching guildd's DownloadCatalog format (`<sha256>  <filename>`).
DMG_BASENAME="$(basename "$OUTPUT_DMG")"
SHA256="$(shasum -a 256 "$OUTPUT_DMG" | awk '{print $1}')"
printf '%s  %s\n' "$SHA256" "$DMG_BASENAME" > "${OUTPUT_DMG}.sha256"

DMG_BYTES="$(stat -f '%z' "$OUTPUT_DMG")"
echo "package-dmg: wrote $OUTPUT_DMG (${DMG_BYTES} bytes, sha256=${SHA256})"
