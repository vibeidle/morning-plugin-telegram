import type { Query, QueryClient, QueryFilters } from "@tanstack/react-query";
import { useEffect, useRef } from "react";
import { getMorningBridge, getMorningClient } from "./kit";

/**
 * Tracks queries that already have a post-settle follow-up refresh booked so bursts of realtime
 * events during an in-flight read coalesce into a single follow-up read (matching Morning's
 * live-cache.ts `reread` contract, M5).
 */
const rereadingQueries = new WeakSet<Query>();

function rereadQuery(client: QueryClient, query: Query): void {
  if (query.state.fetchStatus === "idle") {
    void client.invalidateQueries({ queryKey: query.queryKey, exact: true });
    return;
  }
  if (rereadingQueries.has(query)) return;
  rereadingQueries.add(query);
  query.invalidate();
  const settle = () => {
    rereadingQueries.delete(query);
    if (query.state.fetchStatus !== "idle" && query.promise) {
      rereadQuery(client, query);
      return;
    }
    void client.invalidateQueries({ queryKey: query.queryKey, exact: true });
  };
  const running = query.promise;
  if (running) {
    void running.then(settle, settle);
  } else {
    queueMicrotask(settle);
  }
}

/**
 * Refreshes every cached query matching `filters`. Unlike bare `invalidateQueries` (which TanStack
 * Query deduplicates onto an already-running first read that predates the event), any query
 * currently in `fetchStatus === "fetching"` is marked stale immediately and re-read once its
 * in-flight request settles.
 */
export function refreshLive(client: QueryClient, filters: QueryFilters = {}): void {
  const matches = client.getQueryCache().findAll(filters);
  if (matches.length === 0) {
    void client.invalidateQueries(filters);
    return;
  }
  for (const query of matches) {
    rereadQuery(client, query);
  }
}

export type TelegramBridgeEvent = MorningViewEvent<Record<string, unknown>> & {
  channelID?: string;
  sessionID?: string;
};

export function extractEventChannelID(event: MorningViewEvent<Record<string, unknown>>): string {
  const data = event.data;
  if (data && typeof data.channelID === "string" && data.channelID) return data.channelID;
  return getMorningClient().context?.channelID ?? "";
}

export function extractEventSessionID(event: MorningViewEvent<Record<string, unknown>>): string | undefined {
  const data = event.data;
  if (!data) return undefined;
  if (typeof data.sessionID === "string" && data.sessionID) return data.sessionID;
  const msg = data.message;
  if (msg && typeof msg === "object" && !Array.isArray(msg)) {
    const sid = (msg as Record<string, unknown>).sessionID;
    if (typeof sid === "string" && sid) return sid;
  }
  return undefined;
}

/**
 * Subscribes to Morning host live events (`message.created`, `message.updated`, `message.deleted`,
 * `message.removed`, `channel.updated`, and `morning.resync`).
 */
export function useHostEvents(
  handlers: {
    onEvent: (event: TelegramBridgeEvent) => void;
    onResync?: (event: TelegramBridgeEvent) => void;
  },
  enabled = true,
): void {
  const onEventRef = useRef(handlers.onEvent);
  onEventRef.current = handlers.onEvent;
  const onResyncRef = useRef(handlers.onResync);
  onResyncRef.current = handlers.onResync;

  useEffect(() => {
    if (!enabled) return;
    const mc = getMorningClient();

    const dispatch = (raw: MorningViewEvent<Record<string, unknown>>) => {
      const enriched: TelegramBridgeEvent = {
        ...raw,
        channelID: extractEventChannelID(raw),
        sessionID: extractEventSessionID(raw),
      };
      if (raw.type === "morning.resync") {
        onResyncRef.current?.(enriched);
      } else {
        onEventRef.current(enriched);
      }
    };

    if (typeof mc.onEvents === "function") {
      return mc.onEvents<Record<string, unknown>>({
        onEvent: dispatch,
        onResync: (raw) =>
          onResyncRef.current?.({
            ...raw,
            data: (raw.data as Record<string, unknown> | undefined) ?? undefined,
            channelID: extractEventChannelID(raw as MorningViewEvent<Record<string, unknown>>),
          }),
      });
    }

    const onEventFn = mc.onEvent ?? getMorningBridge()?.onEvent;
    if (typeof onEventFn === "function") {
      return onEventFn<Record<string, unknown>>(dispatch);
    }
    return undefined;
  }, [enabled]);
}
