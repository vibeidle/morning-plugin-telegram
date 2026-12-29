import type { QueryClient } from "@tanstack/react-query";
import {
  ApiError,
  extractErrorCode,
  fetchSessionDetail,
  isPlainObject,
  openSession,
} from "@/bridge/api";
import { getSessionTelegram, type Session } from "@/types/telegram";

export function isNotFoundError(err: unknown): boolean {
  if (err instanceof ApiError) {
    return err.status === 404 || err.code === "common.not_found" || err.code === "channel.not_found";
  }
  const code = extractErrorCode(err);
  if (code === "common.not_found" || code === "channel.not_found") return true;
  return isPlainObject(err) && err.status === 404;
}

export type OpenContactSessionResult =
  | { status: "opened"; sessionID: string }
  | { status: "read_only" };

/**
 * Unified contact DM opening flow shared by GlobalSearchResults, DirectorySidebar, and NewDirectChatDialog:
 * 1. Navigate immediately if the DM is already present in currently loaded `sessions`.
 * 2. Otherwise perform a read-only GET /sessions/{peerID} lookup first so existing DMs outside
 *    an active folder filter or pagination window open cleanly with zero write calls.
 * 3. Only when confirmed missing (404 or left membership), check `canWriteUpstream`:
 *    invoke `session.open` if writable, or return `{ status: "read_only" }` without any write call.
 */
export async function openOrLookupContactSession(opts: {
  peerID: string;
  channelID: string;
  sessions?: readonly Session[];
  canWriteUpstream: boolean;
  queryClient: QueryClient;
}): Promise<OpenContactSessionResult> {
  const { peerID, channelID, sessions, canWriteUpstream, queryClient } = opts;

  const loaded = sessions?.find((s) => s.id === peerID || s.contactID === peerID);
  if (loaded) {
    return { status: "opened", sessionID: loaded.id };
  }

  try {
    const res = await fetchSessionDetail(peerID);
    const existing = res?.data;
    const membership = existing ? getSessionTelegram(existing)?.membership : undefined;
    if (existing?.id && membership !== "left") {
      queryClient.setQueryData(["session-detail", channelID, existing.id], res);
      return { status: "opened", sessionID: existing.id };
    }
  } catch (err) {
    if (!isNotFoundError(err)) {
      throw err;
    }
  }

  if (!canWriteUpstream) {
    return { status: "read_only" };
  }

  const opened = await openSession({ peerID });
  const nextID = opened?.id || peerID;
  if (opened?.id) {
    const cached = { data: opened, fromBackup: false, seq: Date.now() };
    queryClient.setQueryData(["session-detail", channelID, opened.id], cached);
  }
  void queryClient.invalidateQueries({ queryKey: ["sessions", channelID] });
  return { status: "opened", sessionID: nextID };
}
