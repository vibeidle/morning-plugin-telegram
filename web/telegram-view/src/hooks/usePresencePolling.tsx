import { useQuery } from "@tanstack/react-query";
import {
  createContext,
  useCallback,
  useContext,
  useEffect,
  useMemo,
  useState,
  type ReactNode,
} from "react";
import { fetchPeerPresence } from "@/bridge/api";
import type { UserPresence } from "@/types/telegram";

const PRESENCE_POLL_INTERVAL_MS = 45_000;
const PRESENCE_BATCH_SIZE = 200;

interface PresenceContextValue {
  presenceMap: Record<string, UserPresence>;
  registerIDs: (sourceKey: string, ids: readonly string[]) => void;
  unregisterIDs: (sourceKey: string) => void;
}

const PresenceCtx = createContext<PresenceContextValue>({
  presenceMap: {},
  registerIDs: () => {},
  unregisterIDs: () => {},
});

function arraysEqual(a: readonly string[], b: readonly string[]): boolean {
  if (a.length !== b.length) return false;
  for (let i = 0; i < a.length; i += 1) {
    if (a[i] !== b[i]) return false;
  }
  return true;
}

export function PresenceProvider({
  channelID,
  enabled,
  baseUserIDs,
  children,
}: {
  channelID: string;
  enabled: boolean;
  baseUserIDs: readonly string[];
  children: ReactNode;
}) {
  const [registeredBySource, setRegisteredBySource] = useState<Record<string, readonly string[]>>({});
  const [presenceMap, setPresenceMap] = useState<Record<string, UserPresence>>({});
  const [isVisible, setIsVisible] = useState<boolean>(() =>
    typeof document === "undefined" ? true : document.visibilityState !== "hidden",
  );

  useEffect(() => {
    if (typeof document === "undefined") return;
    const onVisibilityChange = () => {
      setIsVisible(document.visibilityState !== "hidden");
    };
    document.addEventListener("visibilitychange", onVisibilityChange);
    return () => document.removeEventListener("visibilitychange", onVisibilityChange);
  }, []);

  // Reset cached presence when channel switches or polling is disabled (e.g. offline / Bot mode).
  useEffect(() => {
    if (!enabled) {
      setPresenceMap({});
    }
  }, [channelID, enabled]);

  const registerIDs = useCallback((sourceKey: string, ids: readonly string[]) => {
    const clean = Array.from(new Set(ids.map((id) => id.trim()).filter(Boolean)));
    setRegisteredBySource((prev) => {
      const existing = prev[sourceKey];
      if (existing && arraysEqual(existing, clean)) return prev;
      return { ...prev, [sourceKey]: clean };
    });
  }, []);

  const unregisterIDs = useCallback((sourceKey: string) => {
    setRegisteredBySource((prev) => {
      if (!(sourceKey in prev)) return prev;
      const next = { ...prev };
      delete next[sourceKey];
      return next;
    });
  }, []);

  // Deduplicate all active user IDs (prioritizing active Inspector / Popover / Directory ahead of
  // sidebar DM sessions) and chunk into <=200-ID batches per poll tick (M6) so paginated members
  // beyond 200 are never dropped.
  const prioritizedUserIDs = useMemo(() => {
    const seen = new Set<string>();
    const out: string[] = [];
    const push = (raw: string) => {
      const clean = raw.trim();
      if (!clean || seen.has(clean)) return;
      seen.add(clean);
      out.push(clean);
    };
    const prioritySources = ["user-popover", "inspector", "directory-contacts"];
    for (const key of prioritySources) {
      for (const id of registeredBySource[key] ?? []) push(id);
    }
    for (const [key, list] of Object.entries(registeredBySource)) {
      if (prioritySources.includes(key)) continue;
      for (const id of list) push(id);
    }
    for (const id of baseUserIDs) push(id);
    return out;
  }, [baseUserIDs, registeredBySource]);

  const idSignature = useMemo(
    () => [...prioritizedUserIDs].sort().join(","),
    [prioritizedUserIDs],
  );

  const presenceQuery = useQuery({
    queryKey: ["peer-presence", channelID, idSignature],
    enabled: enabled && isVisible && prioritizedUserIDs.length > 0,
    refetchInterval: enabled && isVisible ? PRESENCE_POLL_INTERVAL_MS : false,
    refetchIntervalInBackground: false,
    staleTime: 30_000,
    retry: false,
    queryFn: async () => {
      const merged: Record<string, UserPresence> = {};
      for (let offset = 0; offset < prioritizedUserIDs.length; offset += PRESENCE_BATCH_SIZE) {
        const batch = prioritizedUserIDs.slice(offset, offset + PRESENCE_BATCH_SIZE);
        const res = await fetchPeerPresence(batch);
        Object.assign(merged, res.items);
      }
      return { items: merged };
    },
  });

  useEffect(() => {
    const incoming = presenceQuery.data?.items;
    if (!incoming || Object.keys(incoming).length === 0) return;
    setPresenceMap((prev) => ({ ...prev, ...incoming }));
  }, [presenceQuery.data]);

  const value = useMemo<PresenceContextValue>(
    () => ({
      presenceMap,
      registerIDs,
      unregisterIDs,
    }),
    [presenceMap, registerIDs, unregisterIDs],
  );

  return <PresenceCtx.Provider value={value}>{children}</PresenceCtx.Provider>;
}

export function usePresenceMap(): Record<string, UserPresence> {
  return useContext(PresenceCtx).presenceMap;
}

export function useRegisterPresenceIDs(sourceKey: string, ids: readonly string[]): void {
  const { registerIDs, unregisterIDs } = useContext(PresenceCtx);
  const signature = ids.join(",");

  useEffect(() => {
    const next = signature ? signature.split(",").filter(Boolean) : [];
    registerIDs(sourceKey, next);
  }, [sourceKey, signature, registerIDs]);

  useEffect(() => {
    return () => {
      unregisterIDs(sourceKey);
    };
  }, [sourceKey, unregisterIDs]);
}
