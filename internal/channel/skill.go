package channel

const telegramSkillMarkdown = `# Telegram Channel (Bot HTTPS)

This channel connects a Telegram Bot account (` + "`bot:<bot_id>`" + `) to morning using the Telegram Bot API over HTTPS.

## Standard Capabilities (Tier t2)
- Read channel profile, bot commands, and connection health via ` + "`channel.info`" + `.
- Browse chats with ` + "`session.list`" + ` (filterable by ` + "`contactID`" + `, ` + "`groupID`" + `, ` + "`chatType`" + `, ` + "`archived`" + `, and ` + "`pinned`" + `), ` + "`session.get`" + `, and forum topics via ` + "`subsession.get`" + `.
- Read and search messages via ` + "`message.list`" + `, ` + "`message.get`" + `, and ` + "`message.search`" + `.
- Send text, single media attachments, or 2..10 item media albums via ` + "`message.send`" + `.
- Resolve and fetch media attachments via ` + "`file.resolve`" + ` and ` + "`/files/*`" + `.

## Extension Tools (Unprefixed)
- ` + "`account.health`" + ` (read-only): Returns engine, connection state, privacy mode flag, proxy kind, session/message counts, and media cache usage/quota.
- ` + "`message.edit`" + `: Edits a previously sent bot text or caption message.
- ` + "`message.delete`" + `: Deletes one or more messages in a chat.
- ` + "`message.react`" + `: Sets or removes an emoji/custom-emoji reaction on a message.
- ` + "`message.context`" + ` (read-only): Fetches a hole-safe message context window around, before, or after a target message ID.
- ` + "`message.pinned`" + ` (read-only): Hydrates the current pinned message from Bot API ` + "`getChat`" + ` (60s cache with strict General vs forum topic isolation) with local fallback.
- ` + "`message.forward`" + `: Forwards one or more messages (including out-of-coverage source IDs) to another chat or forum topic via Bot API ` + "`forwardMessage`" + `.
- ` + "`message.pin`" + `: Pins or unpins a message in a chat via Bot API ` + "`pinChatMessage`" + ` / ` + "`unpinChatMessage`" + `.
- ` + "`topic.list`" + ` (read-only): Lists known Forum topics for a supergroup session.
- ` + "`peer.profile`" + ` (read-only): Hydrates peer profile metadata via Bot API ` + "`getChat`" + ` + ` + "`getChatMemberCount`" + ` (` + "`scope: \"bot_limited\"`" + `, 60s cache) with local SQLite fallback.
- ` + "`group.members`" + ` (read-only): Hydrates group/supergroup/channel administrators via Bot API ` + "`getChatAdministrators`" + ` + ` + "`getChatMemberCount`" + ` (` + "`scope: \"admins_only\"`" + `) with role/bot/search filtering, pagination, and local fallback.
- ` + "`peer.shared_counts`" + ` (read-only): Counts locally observed shared media categories (` + "`scope: \"local_since_join\"`" + `) for a session or forum topic.
- ` + "`peer.shared_media`" + ` (read-only): Paginates locally observed shared media, photos, videos, files, links, music, voice notes, GIFs, or polls (` + "`scope: \"local_since_join\"`" + `).
- ` + "`search.chat`" + ` (read-only): Runs combined multi-filter local in-chat search over messages observed since the bot joined (` + "`source: \"local\"`" + `).
- ` + "`session.leave`" + `: Leaves a group, supergroup, or channel via Bot API ` + "`leaveChat`" + ` while preserving local history.

## Forum Topics & Limits
- Forum General topic (` + "`message_thread_id` = 0 or 1" + `) lives on the main timeline (` + "`subsessionID: \"\"`" + `). Other topics use ` + "`topic:<thread_id>`" + `.
- Bot HTTPS accounts only retain messages observed or sent after joining (no historical backfill; ` + "`history_exhausted = true`" + `).
- Media limits: Bot API HTTPS supports downloads up to 20 MiB, photo uploads up to 10 MiB, other uploads up to 50 MiB, and albums of 2..10 items.
`
