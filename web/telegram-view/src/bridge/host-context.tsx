import {
  createContext,
  useCallback,
  useContext,
  useEffect,
  useMemo,
  useRef,
  useState,
  type ReactNode,
} from "react";
import { getMorningBridge, getMorningClient, getMorningKit } from "./kit";

export type NavMode = "chats" | "directory" | "search";

export interface TelegramRouteState {
  mode: NavMode;
  sessionID?: string;
  subsessionID?: string;
  messageID?: string;
  at?: string;
  searchQuery?: string;
}

function decodeParam(raw?: string): string | undefined {
  if (!raw) return undefined;
  const trimmed = raw.trim();
  if (!trimmed) return undefined;
  if (trimmed.startsWith('"') && trimmed.endsWith('"')) {
    try {
      const parsed = JSON.parse(trimmed);
      if (typeof parsed === "string") return parsed || undefined;
    } catch {
      // Fall through to raw string.
    }
  }
  return trimmed;
}

export function parseTelegramRoute(ctx: MorningViewContext): TelegramRouteState {
  const rawView = (ctx.view ?? "").trim();
  const params = ctx.params;
  const sessionFields = {
    sessionID: ctx.sessionID || undefined,
    subsessionID: decodeParam(params?.subsessionID),
    messageID: ctx.messageID || undefined,
    at: ctx.at || undefined,
  };

  if (rawView === "directory" || rawView === "contacts") {
    return { mode: "directory", ...sessionFields };
  }
  if (rawView === "search") {
    return { mode: "search", searchQuery: decodeParam(params?.q), ...sessionFields };
  }

  return {
    mode: "chats",
    ...sessionFields,
  };
}

export function buildSessionRoute(
  sessionID: string,
  options?: { subsessionID?: string; messageID?: string; at?: string },
): MorningViewRoute {
  const params: Record<string, string> = {};
  if (options?.subsessionID) params.subsessionID = options.subsessionID;
  return {
    sessionID,
    ...(options?.messageID ? { messageID: options.messageID } : {}),
    ...(options?.at ? { at: options.at } : {}),
    ...(Object.keys(params).length > 0 ? { params } : {}),
  };
}

export interface HostContextValue {
  context: MorningViewContext;
  channelID: string;
  locale: "zh-Hans" | "en";
  route: TelegramRouteState;
  contextRouteSeq: number;
  getContextRouteSeq: () => number;
  canWrite: boolean;
  isAdmin: boolean;
  subnavDocked: boolean;
  subnavOpen: boolean;
  viewVisible: boolean;
  isViewVisibleNow: () => boolean;
  setRoute: (route: MorningViewRoute, options?: MorningViewRouteOptions) => void;
  setHeader: (header: MorningViewHeaderSpec) => void;
  setSubnavOpen: (open: boolean) => void;
  openExternal: (url: string) => Promise<boolean>;
  openPage: (pageID: string, options?: MorningOpenPageOptions) => Promise<void>;
  copyText: (text: string) => Promise<void>;
  toast: MorningToastHelpers;
  subscribeActions: (fn: (event: MorningViewActionEvent) => void) => () => void;
}

const HostCtx = createContext<HostContextValue | null>(null);

function resolveLocaleTag(raw?: string): "zh-Hans" | "en" {
  const candidate = raw || (typeof navigator !== "undefined" ? navigator.language : "") || "en";
  return candidate.toLowerCase().startsWith("zh") ? "zh-Hans" : "en";
}

function contextRouteScopeKey(ctx: MorningViewContext): string {
  const parsed = parseTelegramRoute(ctx);
  if (!parsed.sessionID) return "";
  return `${ctx.channelID || "telegram"}:${parsed.sessionID}:${parsed.subsessionID ?? ""}:${parsed.messageID ?? ""}`;
}

function readDocumentVisible(): boolean {
  if (typeof document === "undefined") return true;
  return document.visibilityState === "visible";
}

function readBridgeVisibility(): MorningViewVisibility {
  const raw = getMorningBridge()?.visibility ?? getMorningKit()?.client?.visibility;
  return raw === "hidden" ? "hidden" : "visible";
}

export function HostContextProvider({ children }: { children: ReactNode }) {
  const [context, setContext] = useState<MorningViewContext>(() => getMorningClient().context ?? { slot: "page" });
  const [contextRouteSeq, setContextRouteSeq] = useState(0);
  const contextRouteSeqRef = useRef(0);
  const [docVisible, setDocVisible] = useState<boolean>(() => readDocumentVisible());
  const [hostVisibility, setHostVisibility] = useState<MorningViewVisibility>(() => readBridgeVisibility());
  const hostVisibilityRef = useRef<MorningViewVisibility>(hostVisibility);
  const hostVisibilitySubscribedRef = useRef<boolean>(false);
  const lastContextRouteKeyRef = useRef<string>(
    contextRouteScopeKey(getMorningClient().context ?? { slot: "page" }),
  );
  const lastHeaderJson = useRef<string>("");
  const actionListeners = useRef(new Set<(event: MorningViewActionEvent) => void>());

  useEffect(() => {
    const mc = getMorningClient();
    const initialHostVis = readBridgeVisibility();
    hostVisibilityRef.current = initialHostVis;
    setHostVisibility(initialHostVis);

    const onDocVisibilityChange = () => {
      setDocVisible(readDocumentVisible());
    };
    if (typeof document !== "undefined") {
      document.addEventListener("visibilitychange", onDocVisibilityChange);
    }

    const unsubVisibility =
      typeof mc.onVisibility === "function"
        ? mc.onVisibility((next) => {
            const normalized: MorningViewVisibility = next === "hidden" ? "hidden" : "visible";
            hostVisibilitySubscribedRef.current = true;
            hostVisibilityRef.current = normalized;
            setHostVisibility(normalized);
          })
        : () => {};

    const unsubContext = mc.onContext((next) => {
      const normalized = next ?? { slot: "page" };
      const nextRouteKey = contextRouteScopeKey(normalized);
      if (nextRouteKey !== lastContextRouteKeyRef.current) {
        lastContextRouteKeyRef.current = nextRouteKey;
        contextRouteSeqRef.current += 1;
        setContextRouteSeq(contextRouteSeqRef.current);
      }
      setContext(normalized);
    });
    const unsubAction =
      typeof mc.ui?.onAction === "function"
        ? mc.ui.onAction((event) => {
            actionListeners.current.forEach((fn) => {
              try {
                fn(event);
              } catch {
                // Ignore listener error.
              }
            });
          })
        : () => {};
    return () => {
      if (typeof document !== "undefined") {
        document.removeEventListener("visibilitychange", onDocVisibilityChange);
      }
      unsubVisibility();
      unsubContext();
      unsubAction();
    };
  }, []);

  const getContextRouteSeq = useCallback(() => contextRouteSeqRef.current, []);

  const isViewVisibleNow = useCallback((): boolean => {
    if (!readDocumentVisible()) return false;
    if (hostVisibilitySubscribedRef.current) {
      return hostVisibilityRef.current === "visible";
    }
    return readBridgeVisibility() === "visible";
  }, []);

  const viewVisible = docVisible && hostVisibility === "visible";

  const setRoute = useCallback((nextRoute: MorningViewRoute, options?: MorningViewRouteOptions) => {
    const mc = getMorningClient();
    if (!mc.available || typeof mc.ui?.setRoute !== "function") return;
    void mc.ui.setRoute(nextRoute, options).catch(() => {});
  }, []);

  const setHeader = useCallback((header: MorningViewHeaderSpec) => {
    const mc = getMorningClient();
    if (!mc.available || typeof mc.ui?.setHeader !== "function") return;
    const serialized = JSON.stringify(header);
    if (serialized === lastHeaderJson.current) return;
    lastHeaderJson.current = serialized;
    void mc.ui.setHeader(header).catch(() => {
      if (lastHeaderJson.current === serialized) lastHeaderJson.current = "";
    });
  }, []);

  const setSubnavOpen = useCallback((open: boolean) => {
    const mc = getMorningClient();
    if (!mc.available || typeof mc.ui?.setSubnavOpen !== "function") return;
    void mc.ui.setSubnavOpen(open).catch(() => {});
  }, []);

  const openExternal = useCallback((url: string): Promise<boolean> => {
    const mc = getMorningClient();
    if (!mc.available || typeof mc.openExternal !== "function") return Promise.resolve(false);
    return mc.openExternal(url).then(
      () => true,
      () => false,
    );
  }, []);

  const openPage = useCallback((pageID: string, options?: MorningOpenPageOptions): Promise<void> => {
    const mc = getMorningClient();
    if (typeof mc.ui?.openPage === "function") {
      return mc.ui.openPage(pageID, options);
    }
    if (typeof mc.openPage === "function") {
      return mc.openPage(pageID, options);
    }
    return Promise.resolve();
  }, []);

  const copyText = useCallback(async (text: string): Promise<void> => {
    const bridge = getMorningBridge();
    if (typeof bridge?.ui?.copyText === "function") {
      await bridge.ui.copyText(text);
      return;
    }
    if (typeof navigator !== "undefined" && navigator.clipboard?.writeText) {
      await navigator.clipboard.writeText(text);
    }
  }, []);

  const subscribeActions = useCallback((fn: (event: MorningViewActionEvent) => void) => {
    actionListeners.current.add(fn);
    return () => {
      actionListeners.current.delete(fn);
    };
  }, []);

  const route = useMemo(
    () =>
      parseTelegramRoute({
        slot: "page",
        view: context.view,
        subpath: context.subpath,
        params: context.params,
        sessionID: context.sessionID,
        messageID: context.messageID,
        at: context.at,
      }),
    [context.view, context.subpath, context.params, context.sessionID, context.messageID, context.at],
  );

  const channelID = context.channelID || "telegram";
  const locale = resolveLocaleTag(context.locale);
  const canWrite = context.canWrite !== false;
  const isAdmin = Boolean(context.isAdmin);
  const subnavDocked = context.subnav?.docked ?? context.layout?.subnav ?? true;
  const subnavOpen = context.subnav?.open ?? true;

  const value = useMemo<HostContextValue>(
    () => ({
      context,
      channelID,
      locale,
      route,
      contextRouteSeq,
      getContextRouteSeq,
      canWrite,
      isAdmin,
      subnavDocked,
      subnavOpen,
      viewVisible,
      isViewVisibleNow,
      setRoute,
      setHeader,
      setSubnavOpen,
      openExternal,
      openPage,
      copyText,
      toast: getMorningClient().toast,
      subscribeActions,
    }),
    [
      context,
      channelID,
      locale,
      route,
      contextRouteSeq,
      getContextRouteSeq,
      canWrite,
      isAdmin,
      subnavDocked,
      subnavOpen,
      viewVisible,
      isViewVisibleNow,
      setRoute,
      setHeader,
      setSubnavOpen,
      openExternal,
      openPage,
      copyText,
      subscribeActions,
    ],
  );

  return <HostCtx.Provider value={value}>{children}</HostCtx.Provider>;
}

export function useHostContext(): HostContextValue {
  const ctx = useContext(HostCtx);
  if (!ctx) throw new Error("useHostContext must be used inside HostContextProvider");
  return ctx;
}

export function useHostActions(handler: (event: MorningViewActionEvent) => void): void {
  const { subscribeActions } = useHostContext();
  const ref = useRef(handler);
  ref.current = handler;
  useEffect(() => subscribeActions((ev) => ref.current(ev)), [subscribeActions]);
}
