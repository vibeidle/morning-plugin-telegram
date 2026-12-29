#!/usr/bin/env bash
# Install or verify telegram-engine binary from the `engine-latest` GitHub Release engine-manifest.json.
set -euo pipefail

MANIFEST_URL="${TELEGRAM_ENGINE_MANIFEST_URL:-https://github.com/vibeidle/morning-plugin-telegram/releases/download/engine-latest/engine-manifest.json}"
INSTALL_DIR="${TELEGRAM_ENGINE_INSTALL_DIR:-${MORNING_HOME:-$HOME/.morning}/bin}"
CHANNEL="latest"
PIN_VERSION=""
CHECK_ONLY=0
AS_JSON=0

while [[ $# -gt 0 ]]; do
  case "$1" in
    --check)
      CHECK_ONLY=1
      shift
      ;;
    --json)
      AS_JSON=1
      shift
      ;;
    --channel)
      CHANNEL="${2:-latest}"
      shift 2
      ;;
    --version)
      PIN_VERSION="${2:-}"
      shift 2
      ;;
    --manifest-url)
      MANIFEST_URL="${2:-$MANIFEST_URL}"
      shift 2
      ;;
    --install-dir)
      INSTALL_DIR="${2:-$INSTALL_DIR}"
      shift 2
      ;;
    *)
      echo "Unknown argument: $1" >&2
      exit 2
      ;;
  esac
done

OS_RAW="$(uname -s)"
case "$OS_RAW" in
  Darwin) GOOS="darwin" ;;
  Linux)  GOOS="linux" ;;
  *)
    echo "Unsupported OS: $OS_RAW" >&2
    exit 1
    ;;
esac

ARCH_RAW="$(uname -m)"
case "$ARCH_RAW" in
  arm64|aarch64) GOARCH="arm64" ;;
  x86_64|amd64)  GOARCH="amd64" ;;
  *)
    echo "Unsupported architecture: $ARCH_RAW" >&2
    exit 1
    ;;
esac

PLATFORM="${GOOS}/${GOARCH}"
if [[ "$PLATFORM" == "darwin/amd64" ]]; then
  echo "Unsupported platform: darwin/amd64 (macOS requires Apple Silicon arm64)" >&2
  exit 1
fi
TMP_DIR="$(mktemp -d "${TMPDIR:-/tmp}/telegram-engine-install.XXXXXX")"
trap 'rm -rf "$TMP_DIR"' EXIT

# Honor macOS system proxy (scutil --proxy) when no proxy env vars are set and target is non-loopback.
CURL_PROXY_ARGS=()
is_loopback_url() {
  case "$1" in
    http://127.0.0.1*|http://localhost*|http://\[::1\]*|https://127.0.0.1*|https://localhost*|https://\[::1\]*)
      return 0 ;;
    *) return 1 ;;
  esac
}
detect_macos_proxy() {
  if [[ "$GOOS" != "darwin" ]]; then return; fi
  if [[ -n "${HTTPS_PROXY:-}${https_proxy:-}${HTTP_PROXY:-}${http_proxy:-}${ALL_PROXY:-}${all_proxy:-}" ]]; then
    return
  fi
  if ! command -v scutil >/dev/null 2>&1; then return; fi
  local out https_en https_host https_port http_en http_host http_port socks_en socks_host socks_port
  out="$(scutil --proxy 2>/dev/null || true)"
  https_en="$(printf '%s\n' "$out" | awk -F': *' '/HTTPSEnable/{print $2; exit}')"
  https_host="$(printf '%s\n' "$out" | awk -F': *' '/HTTPSProxy/{print $2; exit}')"
  https_port="$(printf '%s\n' "$out" | awk -F': *' '/HTTPSPort/{print $2; exit}')"
  http_en="$(printf '%s\n' "$out" | awk -F': *' '/HTTPEnable/{print $2; exit}')"
  http_host="$(printf '%s\n' "$out" | awk -F': *' '/HTTPProxy/{print $2; exit}')"
  http_port="$(printf '%s\n' "$out" | awk -F': *' '/HTTPPort/{print $2; exit}')"
  socks_en="$(printf '%s\n' "$out" | awk -F': *' '/SOCKSEnable/{print $2; exit}')"
  socks_host="$(printf '%s\n' "$out" | awk -F': *' '/SOCKSProxy/{print $2; exit}')"
  socks_port="$(printf '%s\n' "$out" | awk -F': *' '/SOCKSPort/{print $2; exit}')"
  if [[ "$https_en" == "1" && -n "$https_host" && -n "$https_port" ]]; then
    CURL_PROXY_ARGS=(--proxy "http://${https_host}:${https_port}")
  elif [[ "$http_en" == "1" && -n "$http_host" && -n "$http_port" ]]; then
    CURL_PROXY_ARGS=(--proxy "http://${http_host}:${http_port}")
  elif [[ "$socks_en" == "1" && -n "$socks_host" && -n "$socks_port" ]]; then
    CURL_PROXY_ARGS=(--proxy "socks5h://${socks_host}:${socks_port}")
  fi
}
detect_macos_proxy

curl_download() {
  local url="$1" out="$2"
  if is_loopback_url "$url" || [[ ${#CURL_PROXY_ARGS[@]} -eq 0 ]]; then
    curl -fsSL "$url" -o "$out"
  else
    curl -fsSL "${CURL_PROXY_ARGS[@]}" "$url" -o "$out"
  fi
}

# Retry once after a short delay on HTTP 404 to ride out the brief clobber window on engine-latest.
curl_download_manifest() {
  local url="$1" out="$2" http_code
  local curl_opts=(-sSL -o "$out" -w '%{http_code}')
  if ! is_loopback_url "$url" && [[ ${#CURL_PROXY_ARGS[@]} -gt 0 ]]; then
    curl_opts=("${CURL_PROXY_ARGS[@]}" "${curl_opts[@]}")
  fi
  http_code="$(curl "${curl_opts[@]}" "$url")"
  if [[ "$http_code" == "404" ]]; then
    sleep 1.5
    http_code="$(curl "${curl_opts[@]}" "$url")"
  fi
  if [[ "$http_code" != "200" ]]; then
    echo "Failed to fetch engine manifest from $url (HTTP $http_code)" >&2
    exit 1
  fi
}

json_escape() {
  printf '%s' "$1" | sed -e 's/\\/\\\\/g' -e 's/"/\\"/g' -e 's/	/\\t/g'
}

parse_manifest_tsv() {
  local manifest_path="$1" platform="$2" channel="$3" pin_version="$4"
  if command -v jq >/dev/null 2>&1; then
    jq -r --arg plat "$platform" --arg ch "$channel" --arg pin "$pin_version" '
      if .schemaVersion != 1 then error("Unsupported engine manifest schemaVersion: \(.schemaVersion)") else . end
      | ($pin | ltrimstr("v")) as $p
      | (if ($p | length) > 0 then $p else ((.channels[$ch] // "") | ltrimstr("v")) end) as $ver
      | if ($ver | length) == 0 then error("Channel \($ch) not found in engine manifest") else . end
      | (.versions[$ver] // error("Version \($ver) not found in engine manifest")) as $entry
      | ($entry.assets[$plat] // error("Platform \($plat) not found in engine manifest version \($ver)")) as $asset
      | ($asset.url // "") as $url
      | (($asset.sha256 // "") | ascii_downcase) as $sha
      | if ($url | length) == 0 or ($sha | length) != 64 then error("Invalid asset url or sha256") else . end
      | [$ver, $url, $sha, ($entry.publishedAt // "")] | @tsv
    ' "$manifest_path"
    return
  fi
  if [[ "$GOOS" == "darwin" ]] && command -v osascript >/dev/null 2>&1; then
    osascript -l JavaScript - "$manifest_path" "$platform" "$channel" "$pin_version" <<'JXA'
function run(argv) {
  ObjC.import("Foundation");
  var path = argv[0], platform = argv[1], channel = argv[2], pin = argv[3];
  var nsStr = $.NSString.stringWithContentsOfFileEncodingError(path, $.NSUTF8StringEncoding, null);
  if (!nsStr) throw new Error("Failed to read manifest file");
  var m = JSON.parse(ObjC.unwrap(nsStr));
  if (m.schemaVersion !== 1) throw new Error("Unsupported engine manifest schemaVersion: " + m.schemaVersion);
  var ver = pin ? pin.replace(/^v/, "").trim() : String((m.channels || {})[channel] || "").replace(/^v/, "").trim();
  if (!ver) throw new Error("Channel '" + channel + "' not found in engine manifest");
  var entry = (m.versions || {})[ver];
  if (!entry || typeof entry !== "object") throw new Error("Version '" + ver + "' not found in engine manifest");
  var asset = (entry.assets || {})[platform];
  if (!asset || typeof asset !== "object") throw new Error("Platform '" + platform + "' not found in engine manifest version " + ver);
  var url = String(asset.url || "").trim();
  var sha = String(asset.sha256 || "").trim().toLowerCase();
  var pub = String(entry.publishedAt || "").trim();
  if (!url || sha.length !== 64) throw new Error("Invalid asset url or sha256 in engine manifest");
  return [ver, url, sha, pub].join("\t");
}
JXA
    return
  fi
  if command -v python3 >/dev/null 2>&1; then
    python3 - "$manifest_path" "$platform" "$channel" "$pin_version" <<'PY'
import json, sys
manifest_path, platform, channel, pin_version = sys.argv[1:5]
with open(manifest_path, "r", encoding="utf-8") as fh:
    m = json.load(fh)
if m.get("schemaVersion") != 1:
    sys.stderr.write(f"Unsupported engine manifest schemaVersion: {m.get('schemaVersion')}\n")
    sys.exit(1)
ver = pin_version.lstrip("v").strip() if pin_version else str((m.get("channels") or {}).get(channel, "")).lstrip("v").strip()
if not ver:
    sys.stderr.write(f"Channel {channel!r} not found in engine manifest\n")
    sys.exit(1)
entry = (m.get("versions") or {}).get(ver)
if not isinstance(entry, dict):
    sys.stderr.write(f"Version {ver!r} not found in engine manifest\n")
    sys.exit(1)
asset = (entry.get("assets") or {}).get(platform)
if not isinstance(asset, dict):
    sys.stderr.write(f"Platform {platform!r} not found in engine manifest version {ver}\n")
    sys.exit(1)
url = str(asset.get("url", "")).strip()
sha = str(asset.get("sha256", "")).strip().lower()
pub = str(entry.get("publishedAt", "")).strip()
if not url or len(sha) != 64:
    sys.stderr.write("Invalid asset url or sha256 in engine manifest\n")
    sys.exit(1)
print(f"{ver}\t{url}\t{sha}\t{pub}")
PY
    return
  fi
  echo "Need jq, osascript (macOS), or python3 to parse engine manifest." >&2
  exit 1
}

MANIFEST_FILE="$TMP_DIR/manifest.json"
curl_download_manifest "$MANIFEST_URL" "$MANIFEST_FILE"

PARSED_LINE="$(parse_manifest_tsv "$MANIFEST_FILE" "$PLATFORM" "$CHANNEL" "$PIN_VERSION")"
IFS=$'\t' read -r RESOLVED_VERSION RESOLVED_URL RESOLVED_SHA256 RESOLVED_PUBLISHED_AT <<< "$PARSED_LINE"

TARGET_BIN="$INSTALL_DIR/telegram-engine"

if [[ "$CHECK_ONLY" -eq 1 ]]; then
  if [[ "$AS_JSON" -eq 1 ]]; then
    printf '{"ok":true,"installed":false,"checkOnly":true,"version":"%s","platform":"%s","publishedAt":"%s","binaryPath":"%s","assetURL":"%s"}\n' \
      "$(json_escape "$RESOLVED_VERSION")" \
      "$(json_escape "$PLATFORM")" \
      "$(json_escape "$RESOLVED_PUBLISHED_AT")" \
      "$(json_escape "$TARGET_BIN")" \
      "$(json_escape "$RESOLVED_URL")"
  else
    echo "telegram-engine $RESOLVED_VERSION ($PLATFORM) -> $TARGET_BIN"
  fi
  exit 0
fi

ARCHIVE_FILE="$TMP_DIR/archive.tar.gz"
curl_download "$RESOLVED_URL" "$ARCHIVE_FILE"

if command -v shasum >/dev/null 2>&1; then
  ACTUAL_SHA="$(shasum -a 256 "$ARCHIVE_FILE" | awk '{print $1}')"
elif command -v sha256sum >/dev/null 2>&1; then
  ACTUAL_SHA="$(sha256sum "$ARCHIVE_FILE" | awk '{print $1}')"
elif command -v openssl >/dev/null 2>&1; then
  ACTUAL_SHA="$(openssl dgst -sha256 "$ARCHIVE_FILE" | awk '{print $NF}')"
else
  echo "Need shasum, sha256sum, or openssl to verify SHA-256." >&2
  exit 1
fi

if [[ "$ACTUAL_SHA" != "$RESOLVED_SHA256" ]]; then
  echo "SHA-256 mismatch: got $ACTUAL_SHA, want $RESOLVED_SHA256" >&2
  exit 1
fi

EXTRACT_DIR="$TMP_DIR/extract"
mkdir -p "$EXTRACT_DIR"
tar -xzf "$ARCHIVE_FILE" -C "$EXTRACT_DIR"

FOUND_BIN="$(find "$EXTRACT_DIR" -maxdepth 3 -type f -name telegram-engine | head -n 1 || true)"
if [[ -z "$FOUND_BIN" ]]; then
  echo "telegram-engine binary not found inside archive" >&2
  exit 1
fi

mkdir -p "$INSTALL_DIR"
STAGED_BIN="$INSTALL_DIR/.telegram-engine.new.$$"
cp "$FOUND_BIN" "$STAGED_BIN"
chmod 0755 "$STAGED_BIN"
mv "$STAGED_BIN" "$TARGET_BIN"

if [[ "$AS_JSON" -eq 1 ]]; then
  printf '{"ok":true,"installed":true,"version":"%s","platform":"%s","publishedAt":"%s","binaryPath":"%s"}\n' \
    "$(json_escape "$RESOLVED_VERSION")" \
    "$(json_escape "$PLATFORM")" \
    "$(json_escape "$RESOLVED_PUBLISHED_AT")" \
    "$(json_escape "$TARGET_BIN")"
else
  echo "Installed telegram-engine $RESOLVED_VERSION ($PLATFORM) to $TARGET_BIN"
fi
