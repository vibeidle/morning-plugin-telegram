#!/usr/bin/env bash
# Generates Go -ldflags for CI/release builds with XOR-obfuscated default Telegram API credentials.
# Never writes secrets to disk or source files.
#
# Usage:
#   LDFLAGS="$(TELEGRAM_BUILTIN_API_ID=... TELEGRAM_BUILTIN_API_HASH=... bash scripts/gen-creds-ldflags.sh)"
#   CGO_ENABLED=0 go build -ldflags "$LDFLAGS" -o telegram-engine ./cmd/telegram-engine
set -euo pipefail

PKG="github.com/vibeidle/morning-plugin-telegram/internal/config"
VER_PKG="github.com/vibeidle/morning-plugin-telegram/internal/version"

FLAGS=()
if [[ -n "${TELEGRAM_VERSION:-}" ]]; then
  FLAGS+=("-X" "${VER_PKG}.Version=${TELEGRAM_VERSION}")
fi

if [[ -n "${TELEGRAM_BUILTIN_API_ID:-}" || -n "${TELEGRAM_BUILTIN_API_HASH:-}" ]]; then
  if [[ -z "${TELEGRAM_BUILTIN_API_ID:-}" || -z "${TELEGRAM_BUILTIN_API_HASH:-}" ]]; then
    echo "error: both TELEGRAM_BUILTIN_API_ID and TELEGRAM_BUILTIN_API_HASH must be set together" >&2
    exit 1
  fi
  read -r BLOB_HEX MASK_HEX < <(python3 -c '
import os, secrets, sys
api_id = os.environ["TELEGRAM_BUILTIN_API_ID"].strip()
api_hash = os.environ["TELEGRAM_BUILTIN_API_HASH"].strip()
if not api_id.isdigit() or int(api_id) <= 0 or not api_hash:
    sys.exit("invalid api_id or api_hash")
plain = f"{api_id}:{api_hash}".encode("utf-8")
mask = secrets.token_bytes(len(plain))
blob = bytes(a ^ b for a, b in zip(plain, mask))
print(blob.hex(), mask.hex())
')
  FLAGS+=("-X" "${PKG}.builtinCredsBlobHex=${BLOB_HEX}")
  FLAGS+=("-X" "${PKG}.builtinCredsMaskHex=${MASK_HEX}")
fi

printf '%s\n' "${FLAGS[*]}"
