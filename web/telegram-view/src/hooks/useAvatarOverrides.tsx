import { createContext, useCallback, useContext, useEffect, useMemo, useState, type ReactNode } from "react";

export interface AvatarOverride {
  url?: string;
  epoch: number;
}

interface AvatarOverridesContextValue {
  reconnectEpoch: number;
  notifyAvatarResolved: (peerID: string, avatarURL?: string) => void;
  getAvatarOverride: (peerID?: string) => AvatarOverride;
}

const DEFAULT_OVERRIDE: AvatarOverride = { epoch: 0 };

const AvatarOverridesContext = createContext<AvatarOverridesContextValue>({
  reconnectEpoch: 0,
  notifyAvatarResolved: () => {},
  getAvatarOverride: () => DEFAULT_OVERRIDE,
});

export function AvatarOverridesProvider({
  channelID,
  reconnectEpoch = 0,
  children,
}: {
  channelID: string;
  reconnectEpoch?: number;
  children: ReactNode;
}) {
  const [overrides, setOverrides] = useState<Map<string, AvatarOverride>>(() => new Map());

  useEffect(() => {
    setOverrides(new Map());
  }, [channelID]);

  const notifyAvatarResolved = useCallback((peerID: string, avatarURL?: string) => {
    const cleanID = peerID.trim();
    if (!cleanID) return;
    const cleanURL = avatarURL?.trim() || undefined;
    setOverrides((prev) => {
      const next = new Map(prev);
      const existing = prev.get(cleanID);
      next.set(cleanID, {
        url: cleanURL ?? existing?.url,
        epoch: (existing?.epoch ?? 0) + 1,
      });
      return next;
    });
  }, []);

  const getAvatarOverride = useCallback(
    (peerID?: string): AvatarOverride => {
      const cleanID = peerID?.trim();
      if (!cleanID) return DEFAULT_OVERRIDE;
      return overrides.get(cleanID) ?? DEFAULT_OVERRIDE;
    },
    [overrides],
  );

  const value = useMemo<AvatarOverridesContextValue>(
    () => ({ reconnectEpoch, notifyAvatarResolved, getAvatarOverride }),
    [reconnectEpoch, notifyAvatarResolved, getAvatarOverride],
  );

  return (
    <AvatarOverridesContext.Provider value={value}>
      {children}
    </AvatarOverridesContext.Provider>
  );
}

export function useAvatarOverrides(): AvatarOverridesContextValue {
  return useContext(AvatarOverridesContext);
}
