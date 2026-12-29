# Changelog

All notable changes to `morning-plugin-telegram` will be documented in this file.

## [Unreleased]

### Added
- Pure-Go (`CGO_ENABLED=0`) `telegram-engine` supporting Telegram Bot API and personal account MTProto (`gotd/td`) over morning Channel protocol v1.
- Per-account SQLite v4 WAL storage with Postbox-style `history_holes` tracking, FTS5 trigram search, server-authoritative read/unread sync, and bounded 8-chunk parallel sparse media caching.
- Embedded React/TypeScript Channel View (`web/telegram-view/`) with unified bidirectional scrolling, forum topics, replies & quotes, polls, reactions, clickable `@username`/`t.me/` links, and `@`/`/` autocomplete.
- Zero-build morning Admin Plugin (`plugin/`) with overview dashboard, one-click engine install/update, offline SVG QR & phone/2FA login, global proxy settings, storage stats/cleanup, and live `en`/`zh-Hans` localization.
- Two-track GitHub Release workflows (`v*` plugin releases and `engine/v*` + `engine-latest` engine releases).
