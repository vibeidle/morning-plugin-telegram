import { render, screen } from "@testing-library/react";
import { afterEach, describe, expect, it, vi } from "vitest";
import { App } from "./App";

function setWindowMorning(bridge?: MorningViewBridge) {
  if (bridge) {
    Object.defineProperty(window, "morning", { configurable: true, writable: true, value: bridge });
  } else {
    Reflect.deleteProperty(window, "morning");
  }
}

describe("Fail-fast missing morning-kit guard", () => {
  afterEach(() => {
    setWindowMorning();
    Reflect.deleteProperty(window, "morningKit");
    vi.restoreAllMocks();
  });

  it("renders localized Chinese alert without mounting any <mk-*> elements when window.morningKit is absent", () => {
    expect((window as { morningKit?: unknown }).morningKit).toBeUndefined();
    setWindowMorning({ context: { slot: "page", locale: "zh-CN" } } as unknown as MorningViewBridge);

    const { container } = render(<App />);

    const alert = screen.getByRole("alert");
    expect(alert).toHaveTextContent("此通道视图需要更新版本的 Morning");
    expect(alert).toHaveTextContent("window.morningKit");
    expect(container.querySelector("mk-split-pane, mk-scroll-view, mk-composer, mk-avatar, mk-icon")).toBeNull();
  });

  it("renders English fail-fast alert when host locale is en and window.morningKit is absent", () => {
    expect((window as { morningKit?: unknown }).morningKit).toBeUndefined();
    setWindowMorning({ context: { slot: "page", locale: "en" } } as unknown as MorningViewBridge);

    render(<App />);

    const alert = screen.getByRole("alert");
    expect(alert).toHaveTextContent("This Channel view requires a newer version of Morning");
  });
});
