#!/usr/bin/env bash
# Local convenience build script for telegram-engine.
# Reads TELEGRAM_BUILTIN_API_ID / TELEGRAM_BUILTIN_API_HASH / TELEGRAM_VERSION from:
#   1. Already-exported shell environment variables, OR
#   2. Optional gitignored `.env.local` in the repository root.
# Builds a pure-Go (CGO_ENABLED=0) binary with random-mask XOR credential injection,
# verifies zero plaintext leakage via `strings`, and installs atomically to
# `${MORNING_HOME:-$HOME/.morning}/bin/telegram-engine`.
set -euo pipefail

REPO_ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
ENV_FILE="$REPO_ROOT/.env.local"
if [[ -f "$ENV_FILE" ]]; then
  set -a
  # shellcheck disable=SC1090
  source "$ENV_FILE"
  set +a
fi

TARGET_BIN="${1:-${MORNING_HOME:-$HOME/.morning}/bin/telegram-engine}"
if [[ -n "${TELEGRAM_VERSION:-}" ]]; then
  VERSION="$TELEGRAM_VERSION"
else
  EXACT_TAG="$(git -C "$REPO_ROOT" describe --tags --exact-match 2>/dev/null || true)"
  if [[ "$EXACT_TAG" =~ ^(engine/)?v([0-9]+\.[0-9]+\.[0-9]+.*)$ ]]; then
    VERSION="${BASH_REMATCH[2]}"
  else
    VERSION="0.0.0-dev"
  fi
fi

LDFLAGS=""
if [[ -n "${TELEGRAM_BUILTIN_API_ID:-}" && -n "${TELEGRAM_BUILTIN_API_HASH:-}" ]]; then
  LDFLAGS="$(TELEGRAM_BUILTIN_API_ID="$TELEGRAM_BUILTIN_API_ID" \
    TELEGRAM_BUILTIN_API_HASH="$TELEGRAM_BUILTIN_API_HASH" \
    TELEGRAM_VERSION="$VERSION" \
    bash "$REPO_ROOT/scripts/gen-creds-ldflags.sh")"
else
  LDFLAGS="-X github.com/vibeidle/morning-plugin-telegram/internal/version.Version=$VERSION"
  echo "Note: TELEGRAM_BUILTIN_API_ID / TELEGRAM_BUILTIN_API_HASH not set; building without builtin credentials." >&2
fi

mkdir -p "$(dirname "$TARGET_BIN")"
TMP_BIN="${TARGET_BIN}.new.$$"
trap 'rm -f "$TMP_BIN"' EXIT

(cd "$REPO_ROOT" && CGO_ENABLED=0 go build -ldflags "$LDFLAGS" -o "$TMP_BIN" ./cmd/telegram-engine)

if [[ -n "${TELEGRAM_BUILTIN_API_ID:-}" && -n "${TELEGRAM_BUILTIN_API_HASH:-}" ]]; then
  LEAK_COUNT="$(strings "$TMP_BIN" | grep -Fce "$TELEGRAM_BUILTIN_API_ID" -e "$TELEGRAM_BUILTIN_API_HASH" || true)"
  if [[ "${LEAK_COUNT:-0}" -gt 0 ]]; then
    echo "error: plaintext credentials detected in built binary!" >&2
    exit 1
  fi
fi

chmod +x "$TMP_BIN"
mv "$TMP_BIN" "$TARGET_BIN"
echo "Built $TARGET_BIN (version=$VERSION, builtin_creds=$( [[ -n "${TELEGRAM_BUILTIN_API_ID:-}" ]] && echo yes || echo no ))"
