import { useCallback, useEffect, useRef, useState, type RefObject } from "react";
import { hasMorningKV, kvDelete, kvGet, kvSet } from "@/bridge/api";

export const SUBNAV_SWAP_KV_KEY = "tg.ui.subnavSwap";

export type ViewportTier = "wide" | "laptop" | "compact";
export type InspectorLayoutMode = "docked" | "float";

export function resolveViewportTier(width: number): ViewportTier {
  if (width >= 1200) return "wide";
  if (width >= 920) return "laptop";
  return "compact";
}

function measureElementWidth(el: HTMLElement | null): number {
  if (el) {
    if (el.clientWidth > 0) return el.clientWidth;
    if (typeof el.getBoundingClientRect === "function") {
      const rectWidth = el.getBoundingClientRect().width;
      if (rectWidth > 0) return rectWidth;
    }
  }
  if (typeof window !== "undefined" && window.innerWidth > 0) {
    return window.innerWidth;
  }
  return 1280;
}

export interface InspectorLayoutController {
  containerWidth: number;
  viewportTier: ViewportTier;
  inspectorOpen: boolean;
  layoutMode: InspectorLayoutMode;
  composerRightClearance: boolean;
  floatBottomClearance: boolean;
  openInspector: () => void;
  closeInspector: () => void;
  toggleInspector: () => void;
}

/**
 * Manages the 3-tier responsive Channel View layout (Wide >= 1200px, Laptop 920..1199px, Compact < 920px)
 * and the `morning.kv` (`tg.ui.subnavSwap`) preference guard for 1280px subnav swapping (SPEC §5.1, M8).
 */
export function useInspectorLayout({
  containerRef,
  subnavOpen,
  setSubnavOpen,
}: {
  containerRef: RefObject<HTMLDivElement | null>;
  subnavOpen: boolean;
  setSubnavOpen: (open: boolean) => void;
}): InspectorLayoutController {
  const [containerWidth, setContainerWidth] = useState<number>(() =>
    measureElementWidth(containerRef.current),
  );
  const [inspectorOpen, setInspectorOpen] = useState(false);
  const [manualFloatOverride, setManualFloatOverride] = useState(false);

  const inspectorOpenRef = useRef(inspectorOpen);
  inspectorOpenRef.current = inspectorOpen;

  const subnavOpenRef = useRef(subnavOpen);
  const prevSubnavOpenRef = useRef(subnavOpen);
  subnavOpenRef.current = subnavOpen;

  const swapActiveRef = useRef(false);
  const swapInFlightRef = useRef(false);
  const swapOpSeqRef = useRef(0);
  const pendingSwapRef = useRef<Promise<void>>(Promise.resolve());
  const prevViewportTierRef = useRef<ViewportTier>(resolveViewportTier(containerWidth));
  const latestViewportTierRef = useRef<ViewportTier>(resolveViewportTier(containerWidth));

  const viewportTier = resolveViewportTier(containerWidth);

  // Measure container width via ResizeObserver with clean test fallback (clientWidth / rect / innerWidth).
  useEffect(() => {
    const el = containerRef.current;
    const updateWidth = (measured?: number) => {
      const next = measured && measured > 0 ? Math.round(measured) : Math.round(measureElementWidth(el));
      latestViewportTierRef.current = resolveViewportTier(next);
      setContainerWidth((prev) => (prev === next ? prev : next));
    };

    updateWidth();

    let ro: ResizeObserver | undefined;
    if (el && typeof ResizeObserver !== "undefined") {
      ro = new ResizeObserver((entries) => {
        const entryWidth = entries[0]?.contentRect?.width;
        updateWidth(entryWidth);
      });
      ro.observe(el);
    }

    const onWindowResize = () => updateWidth();
    window.addEventListener("resize", onWindowResize);

    return () => {
      ro?.disconnect();
      window.removeEventListener("resize", onWindowResize);
    };
  }, [containerRef]);

  // Initial mount self-heal (SPEC §5.1, M8):
  // If `tg.ui.subnavSwap` lingers in morning.kv across reload while Inspector is closed,
  // immediately restore setSubnavOpen(true) and delete the marker.
  useEffect(() => {
    let cancelled = false;
    void (async () => {
      const lingering = await kvGet(SUBNAV_SWAP_KV_KEY);
      if (cancelled || !lingering) return;
      if (!inspectorOpenRef.current) {
        setSubnavOpen(true);
        await kvDelete(SUBNAV_SWAP_KV_KEY);
      }
    })();
    return () => {
      cancelled = true;
    };
  }, [setSubnavOpen]);

  // While Inspector is open: if context.subnav.open transitions `false -> true`
  // (user manually clicked host toggle to expand subnav), immediately delete `tg.ui.subnavSwap`
  // and switch Inspector into custom non-modal right floating overlay.
  useEffect(() => {
    const prev = prevSubnavOpenRef.current;
    prevSubnavOpenRef.current = subnavOpen;
    if (inspectorOpen && !prev && subnavOpen) {
      swapActiveRef.current = false;
      void kvDelete(SUBNAV_SWAP_KV_KEY);
      if (viewportTier !== "wide") {
        setManualFloatOverride(true);
      }
    }
  }, [inspectorOpen, subnavOpen, viewportTier]);

  const performLaptopSubnavSwap = useCallback(() => {
    if (
      !inspectorOpenRef.current ||
      !subnavOpenRef.current ||
      swapActiveRef.current ||
      swapInFlightRef.current
    ) {
      return;
    }
    swapInFlightRef.current = true;
    const opSeq = ++swapOpSeqRef.current;
    const task = (async () => {
      try {
        // FIRST persist tg.ui.subnavSwap via morning.kv.set (NEVER sessionStorage).
        // ONLY collapse host subnav when kvSet succeeds (M2); if KV write fails or is absent,
        // keep user's subnav preference untouched and render Inspector as non-modal right float.
        const saved = await kvSet(SUBNAV_SWAP_KV_KEY, JSON.stringify({ previousOpen: true }));
        const liveTier = resolveViewportTier(Math.round(measureElementWidth(containerRef.current)));
        if (
          swapOpSeqRef.current !== opSeq ||
          !inspectorOpenRef.current ||
          liveTier !== "laptop" ||
          latestViewportTierRef.current !== "laptop"
        ) {
          const stillOwnsKey =
            swapOpSeqRef.current === opSeq || (!swapActiveRef.current && !swapInFlightRef.current);
          if (saved && stillOwnsKey) await kvDelete(SUBNAV_SWAP_KV_KEY);
          return;
        }
        if (!saved) {
          swapActiveRef.current = false;
          setManualFloatOverride(true);
          return;
        }
        swapActiveRef.current = true;
        setSubnavOpen(false);
      } finally {
        if (swapOpSeqRef.current === opSeq) {
          swapInFlightRef.current = false;
        }
      }
    })();
    pendingSwapRef.current = task;
  }, [containerRef, setSubnavOpen]);

  // Handle live viewport resizing while a right panel (Inspector or Comments Drawer) is already open:
  // - Resizing from wide (>=1200px) down to laptop (920..1199px) automatically swaps out the left list.
  // - Resizing from laptop back up to wide (>=1200px) restores the swapped left list, invalidates any in-flight swap, and clears manual override.
  useEffect(() => {
    const prevTier = prevViewportTierRef.current;
    prevViewportTierRef.current = viewportTier;
    if (!inspectorOpen || prevTier === viewportTier) return;
    if (viewportTier === "laptop") {
      if (subnavOpen && !manualFloatOverride && !swapActiveRef.current && !swapInFlightRef.current) {
        performLaptopSubnavSwap();
      }
      return;
    }
    if (viewportTier === "wide") {
      if (manualFloatOverride) {
        setManualFloatOverride(false);
      }
      swapOpSeqRef.current += 1;
      swapInFlightRef.current = false;
      if (swapActiveRef.current) {
        swapActiveRef.current = false;
        setSubnavOpen(true);
        void kvDelete(SUBNAV_SWAP_KV_KEY);
      }
      return;
    }
    if (viewportTier === "compact" && swapInFlightRef.current) {
      swapOpSeqRef.current += 1;
      swapInFlightRef.current = false;
    }
  }, [inspectorOpen, viewportTier, subnavOpen, manualFloatOverride, performLaptopSubnavSwap, setSubnavOpen]);

  const openInspector = useCallback(() => {
    const liveWidth = Math.round(measureElementWidth(containerRef.current));
    latestViewportTierRef.current = resolveViewportTier(liveWidth);
    setContainerWidth((prev) => (prev === liveWidth ? prev : liveWidth));
    const liveTier = resolveViewportTier(liveWidth);

    const wasAlreadyOpen = inspectorOpenRef.current;
    inspectorOpenRef.current = true;
    setInspectorOpen(true);

    if (wasAlreadyOpen) return;

    setManualFloatOverride(false);

    if (liveTier === "laptop" && subnavOpenRef.current) {
      performLaptopSubnavSwap();
    }
  }, [containerRef, performLaptopSubnavSwap]);

  const closeInspector = useCallback(() => {
    if (!inspectorOpenRef.current) return;
    inspectorOpenRef.current = false;
    swapInFlightRef.current = false;
    setInspectorOpen(false);
    setManualFloatOverride(false);

    const opSeq = ++swapOpSeqRef.current;
    const prevPending = pendingSwapRef.current;

    void (async () => {
      await prevPending.catch(() => {});
      if (swapOpSeqRef.current !== opSeq || inspectorOpenRef.current) return;

      if (hasMorningKV()) {
        const marker = await kvGet(SUBNAV_SWAP_KV_KEY);
        if (swapOpSeqRef.current !== opSeq || inspectorOpenRef.current) return;
        swapActiveRef.current = false;
        if (marker) {
          setSubnavOpen(true);
          await kvDelete(SUBNAV_SWAP_KV_KEY);
        }
      } else if (swapActiveRef.current) {
        swapActiveRef.current = false;
        setSubnavOpen(true);
      }
    })();
  }, [setSubnavOpen]);

  const toggleInspector = useCallback(() => {
    if (inspectorOpenRef.current) {
      closeInspector();
    } else {
      openInspector();
    }
  }, [closeInspector, openInspector]);

  const layoutMode: InspectorLayoutMode =
    viewportTier === "compact" || (viewportTier === "laptop" && manualFloatOverride)
      ? "float"
      : "docked";

  const composerRightClearance = inspectorOpen && layoutMode === "float" && containerWidth >= 680;
  const floatBottomClearance = inspectorOpen && layoutMode === "float" && containerWidth < 680;

  return {
    containerWidth,
    viewportTier,
    inspectorOpen,
    layoutMode,
    composerRightClearance,
    floatBottomClearance,
    openInspector,
    closeInspector,
    toggleInspector,
  };
}
