# morning-plugin-telegram — Agent Notes

- Add AGPLv3-compatible dependencies only on first real use.
- User-facing copy and docs always use lowercase `morning`.
- Use synthetic fixtures only in tests (no real Telegram servers, external networks, real accounts, or real `HOME`, and no tight `<=1s` / `<10ms` wall-clock assertions).
- Never push, tag a release, deploy, or touch real user data without explicit authorization.
