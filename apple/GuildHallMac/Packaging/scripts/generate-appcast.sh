#!/usr/bin/env bash
# Guild Hall macOS Sparkle 2 appcast generator (WP-147, Dev Plan §7.9, Master Plan Part 20 R23 / Part 22).
#
# Generates a valid Sparkle RSS 2.0 `appcast.xml` served by guildd at `/updates/mac/appcast.xml` with:
#   - `sparkle:edSignature` (Ed25519 signature produced from RAM-disk key decrypted from
#     `apple/sparkle/guild-hall-ed25519.sops`, or an explicit `--ed-signature`)
#   - `sparkle:version` (hub monotonic build counter integer)
#   - `sparkle:shortVersionString` (devinfo registry SemVer marketing version)
#   - `length` (exact byte length of the signed & notarized `.dmg`)
#
# Never writes private keys to tracked paths or prints private key material to stdout/stderr.

set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
PACKAGING_DIR="$(cd "$SCRIPT_DIR/.." && pwd)"

DMG_PATH=""
SHORT_VERSION=""
BUILD_NUMBER=""
DMG_URL=""
FEED_URL=""
OUTPUT_PATH=""
TEMPLATE_PATH="$PACKAGING_DIR/appcast.xml.tmpl"
EXISTING_APPCAST=""
MIN_SYSTEM_VERSION="15.0"
RELEASE_NOTES_HTML="Signed and notarized Guild Hall for macOS update."
PUB_DATE=""
ED_SIGNATURE=""
ED_KEY_FILE=""

usage() {
  cat <<'EOF'
Usage: generate-appcast.sh --dmg <file.dmg> --version <X.Y.Z> --build <N> \
                           --dmg-url <https://...> --feed-url <https://.../updates/mac/appcast.xml> \
                           --output <appcast.xml> (--ed-key-file <path> | --ed-signature <b64>) [options]

Options:
  --dmg <path>                  Path to signed & notarized .dmg artifact (required)
  --version <X.Y.Z>             Marketing version from guild-devinfo registry (required)
  --build <integer>             Monotonic build number from guildd build_counters (required)
  --dmg-url <url>               Hub download URL for the .dmg (required)
  --feed-url <url>              Canonical appcast URL ending in /updates/mac/appcast.xml (required)
  --output <path>               Output path for generated appcast.xml (required)
  --ed-key-file <path>          RAM-disk Ed25519 private key (PKCS#8 PEM or raw Sparkle base64 seed)
  --ed-signature <base64>       Precomputed Sparkle Ed25519 base64 signature
  --template <path>             Path to appcast.xml.tmpl (default: ../appcast.xml.tmpl)
  --existing-appcast <path>     Optional existing appcast.xml to preserve previous <item> entries
  --min-system-version <ver>    Minimum macOS version (default: 15.0)
  --release-notes <html>        HTML release notes placed inside CDATA
  --pub-date <rfc2822>          Override RFC 2822 UTC pubDate
  -h, --help                    Show this help
EOF
}

while [[ $# -gt 0 ]]; do
  case "$1" in
    --dmg)
      DMG_PATH="${2:-}"
      shift 2
      ;;
    --version)
      SHORT_VERSION="${2:-}"
      shift 2
      ;;
    --build)
      BUILD_NUMBER="${2:-}"
      shift 2
      ;;
    --dmg-url)
      DMG_URL="${2:-}"
      shift 2
      ;;
    --feed-url)
      FEED_URL="${2:-}"
      shift 2
      ;;
    --output)
      OUTPUT_PATH="${2:-}"
      shift 2
      ;;
    --ed-key-file)
      ED_KEY_FILE="${2:-}"
      shift 2
      ;;
    --ed-signature)
      ED_SIGNATURE="${2:-}"
      shift 2
      ;;
    --template)
      TEMPLATE_PATH="${2:-}"
      shift 2
      ;;
    --existing-appcast)
      EXISTING_APPCAST="${2:-}"
      shift 2
      ;;
    --min-system-version)
      MIN_SYSTEM_VERSION="${2:-}"
      shift 2
      ;;
    --release-notes)
      RELEASE_NOTES_HTML="${2:-}"
      shift 2
      ;;
    --pub-date)
      PUB_DATE="${2:-}"
      shift 2
      ;;
    -h|--help)
      usage
      exit 0
      ;;
    *)
      echo "generate-appcast: unknown argument: $1" >&2
      usage >&2
      exit 2
      ;;
  esac
done

if [[ -z "$DMG_PATH" || -z "$SHORT_VERSION" || -z "$BUILD_NUMBER" || -z "$DMG_URL" || -z "$FEED_URL" || -z "$OUTPUT_PATH" ]]; then
  echo "generate-appcast: missing required arguments" >&2
  usage >&2
  exit 2
fi

if [[ ! -f "$DMG_PATH" ]]; then
  echo "generate-appcast: DMG file not found: $DMG_PATH" >&2
  exit 1
fi

if [[ ! -f "$TEMPLATE_PATH" ]]; then
  echo "generate-appcast: template file not found: $TEMPLATE_PATH" >&2
  exit 1
fi

if ! [[ "$SHORT_VERSION" =~ ^[0-9]+\.[0-9]+\.[0-9]+$ ]]; then
  echo "generate-appcast: --version must be SemVer MAJOR.MINOR.PATCH (got '$SHORT_VERSION')" >&2
  exit 2
fi

if ! [[ "$BUILD_NUMBER" =~ ^[1-9][0-9]*$ ]]; then
  echo "generate-appcast: --build must be a positive integer (got '$BUILD_NUMBER')" >&2
  exit 2
fi

if [[ -z "$ED_SIGNATURE" && -z "$ED_KEY_FILE" ]]; then
  echo "generate-appcast: either --ed-key-file or --ed-signature is required" >&2
  exit 2
fi

TMP_DIR="$(mktemp -d "${TMPDIR:-/tmp}/guildhall-appcast.XXXXXX")"
chmod 700 "$TMP_DIR"
cleanup() {
  if [[ -n "${TMP_DIR:-}" && -d "$TMP_DIR" ]]; then
    rm -rf "$TMP_DIR"
  fi
}
trap cleanup EXIT

# Compute Sparkle Ed25519 signature over the exact raw bytes of the DMG when --ed-key-file is supplied.
if [[ -z "$ED_SIGNATURE" ]]; then
  if [[ ! -f "$ED_KEY_FILE" ]]; then
    echo "generate-appcast: Ed25519 key file not found" >&2
    exit 1
  fi

  SIGN_UPDATE_BIN="${SPARKLE_SIGN_UPDATE:-}"
  if [[ -z "$SIGN_UPDATE_BIN" ]] && command -v sign_update >/dev/null 2>&1; then
    SIGN_UPDATE_BIN="$(command -v sign_update)"
  fi

  if [[ -n "$SIGN_UPDATE_BIN" && -x "$SIGN_UPDATE_BIN" ]]; then
    ED_SIGNATURE="$("$SIGN_UPDATE_BIN" -f "$ED_KEY_FILE" -p "$DMG_PATH" | tr -d '[:space:]')"
  else
    OPENSSL_BIN="${OPENSSL_BIN:-}"
    if [[ -z "$OPENSSL_BIN" ]]; then
      for candidate in /opt/homebrew/bin/openssl /usr/local/bin/openssl "$(command -v openssl 2>/dev/null || true)"; do
        if [[ -n "$candidate" && -x "$candidate" ]] && "$candidate" version 2>/dev/null | grep -q '^OpenSSL 3'; then
          OPENSSL_BIN="$candidate"
          break
        fi
      done
      if [[ -z "$OPENSSL_BIN" ]] && command -v openssl >/dev/null 2>&1; then
        OPENSSL_BIN="$(command -v openssl)"
      fi
    fi
    if [[ -z "$OPENSSL_BIN" || ! -x "$OPENSSL_BIN" ]]; then
      echo "generate-appcast: neither Sparkle sign_update nor openssl is available" >&2
      exit 1
    fi

    if grep -q 'BEGIN .*PRIVATE KEY' "$ED_KEY_FILE"; then
      ED_SIGNATURE="$("$OPENSSL_BIN" pkeyutl -sign -inkey "$ED_KEY_FILE" -rawin -in "$DMG_PATH" | "$OPENSSL_BIN" base64 -A)"
    else
      # Raw Sparkle Ed25519 base64 private key (32-byte seed or 64-byte seed||pub).
      # Wrap first 32 bytes in ASN.1 PKCS#8 DER header for Ed25519 (OID 1.3.101.112).
      DER_KEY="$TMP_DIR/sparkle-ed25519.der"
      umask 077
      {
        printf '\x30\x2e\x02\x01\x00\x30\x05\x06\x03\x2b\x65\x70\x04\x22\x04\x20'
        tr -d '[:space:]' < "$ED_KEY_FILE" | "$OPENSSL_BIN" base64 -d -A | head -c 32
      } > "$DER_KEY"
      ED_SIGNATURE="$("$OPENSSL_BIN" pkeyutl -sign -inkey "$DER_KEY" -keyform DER -rawin -in "$DMG_PATH" | "$OPENSSL_BIN" base64 -A)"
      rm -f "$DER_KEY"
    fi
  fi
fi

ED_SIGNATURE="$(printf '%s' "$ED_SIGNATURE" | tr -d '[:space:]')"
if [[ -z "$ED_SIGNATURE" ]]; then
  echo "generate-appcast: failed to produce non-empty Ed25519 signature" >&2
  exit 1
fi

DMG_LENGTH="$(stat -f '%z' "$DMG_PATH" 2>/dev/null || wc -c < "$DMG_PATH" | tr -d '[:space:]')"
if [[ -z "$DMG_LENGTH" || "$DMG_LENGTH" -le 0 ]]; then
  echo "generate-appcast: DMG length must be > 0 bytes" >&2
  exit 1
fi

if [[ -z "$PUB_DATE" ]]; then
  PUB_DATE="$(LC_ALL=C date -u '+%a, %d %b %Y %H:%M:%S +0000')"
fi

OUTPUT_DIR="$(dirname "$OUTPUT_PATH")"
mkdir -p "$OUTPUT_DIR"

# Render XML safely (escaping XML attributes/text and CDATA terminators; merging existing items if requested).
ruby -rrexml/document -e '
  template_path, output_path, existing_path, feed_url, short_ver, build_num,
    pub_date, min_sys, notes_html, dmg_url, dmg_len, ed_sig = ARGV

  def xml_escape(str)
    str.to_s
       .gsub("&", "&amp;")
       .gsub("<", "&lt;")
       .gsub(">", "&gt;")
       .gsub("\"", "&quot;")
       .gsub("\x27", "&apos;")
  end

  safe_cdata = notes_html.to_s.gsub("]]>", "]]]]><![CDATA[>")
  rendered = File.read(template_path)
    .gsub("{{FEED_URL}}", xml_escape(feed_url))
    .gsub("{{SHORT_VERSION}}", xml_escape(short_ver))
    .gsub("{{BUILD_NUMBER}}", xml_escape(build_num))
    .gsub("{{PUB_DATE}}", xml_escape(pub_date))
    .gsub("{{MIN_SYSTEM_VERSION}}", xml_escape(min_sys))
    .gsub("{{RELEASE_NOTES_HTML}}", safe_cdata)
    .gsub("{{DMG_URL}}", xml_escape(dmg_url))
    .gsub("{{DMG_LENGTH}}", xml_escape(dmg_len))
    .gsub("{{ED_SIGNATURE}}", xml_escape(ed_sig))

  new_doc = REXML::Document.new(rendered)
  new_channel = new_doc.elements["rss/channel"]
  raise "Invalid template: missing rss/channel" unless new_channel

  if !existing_path.empty? && File.file?(existing_path)
    existing_doc = REXML::Document.new(File.read(existing_path))
    existing_doc.elements.each("rss/channel/item") do |item|
      existing_build = item.elements["sparkle:version"]&.text&.strip
      if existing_build.nil? || existing_build.empty?
        existing_build = item.elements["enclosure"]&.attributes&.[]("sparkle:version")&.strip
      end
      next if existing_build == build_num
      new_channel.add_element(item.deep_clone)
    end
  end

  out_xml = +""
  formatter = REXML::Formatters::Pretty.new(2)
  formatter.compact = true
  out_xml << "<?xml version=\"1.0\" encoding=\"utf-8\"?>\n"
  formatter.write(new_doc.root, out_xml)
  out_xml << "\n"
  File.write(output_path, out_xml)
' \
  "$TEMPLATE_PATH" \
  "$OUTPUT_PATH" \
  "$EXISTING_APPCAST" \
  "$FEED_URL" \
  "$SHORT_VERSION" \
  "$BUILD_NUMBER" \
  "$PUB_DATE" \
  "$MIN_SYSTEM_VERSION" \
  "$RELEASE_NOTES_HTML" \
  "$DMG_URL" \
  "$DMG_LENGTH" \
  "$ED_SIGNATURE"

if command -v xmllint >/dev/null 2>&1; then
  xmllint --noout "$OUTPUT_PATH"
fi

echo "generate-appcast: wrote $OUTPUT_PATH (version=$SHORT_VERSION build=$BUILD_NUMBER length=$DMG_LENGTH)"
