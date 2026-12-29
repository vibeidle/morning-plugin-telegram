import fs from "node:fs";
import path from "node:path";
import { describe, expect, it } from "vitest";

const viewDir = path.resolve(__dirname, "..");

const FROZEN_33_TOKENS = new Set([
  "--morning-background",
  "--morning-foreground",
  "--morning-muted",
  "--morning-muted-foreground",
  "--morning-faint",
  "--morning-card",
  "--morning-card-foreground",
  "--morning-popover",
  "--morning-popover-foreground",
  "--morning-border",
  "--morning-border-subtle",
  "--morning-input",
  "--morning-ring",
  "--morning-hover",
  "--morning-active",
  "--morning-selected",
  "--morning-primary",
  "--morning-primary-foreground",
  "--morning-primary-soft",
  "--morning-destructive",
  "--morning-destructive-foreground",
  "--morning-destructive-soft",
  "--morning-success",
  "--morning-success-soft",
  "--morning-warning",
  "--morning-warning-soft",
  "--morning-scrim",
  "--morning-mark",
  "--morning-shadow-popover",
  "--morning-shadow-dialog",
  "--morning-radius-control",
  "--morning-radius-card",
  "--morning-radius-dialog",
]);

// Exact prototype --tg-* light/dark palette from morning.css (D-25)
const ALLOWED_HEX_OUTSIDE_THEME = new Set([
  "#087cae",
  "#0b6d99",
  "#e6f1f6",
  "#9ccbdf",
  "#fafafb",
  "#5bc0eb",
  "#7accf0",
  "#1f2d35",
  "#35586a",
  "#1c1c1f",
]);

function extractAtBlock(css: string, header: string): string {
  const start = css.indexOf(header);
  if (start < 0) return "";
  const openBrace = css.indexOf("{", start);
  if (openBrace < 0) return "";
  let depth = 0;
  for (let i = openBrace; i < css.length; i += 1) {
    if (css[i] === "{") depth += 1;
    else if (css[i] === "}") {
      depth -= 1;
      if (depth === 0) return css.slice(openBrace + 1, i);
    }
  }
  return "";
}

describe("Morning 33-token theme contract, Telegram brand allowance, and dependency hygiene", () => {
  it("index.css consumes only the 33 frozen --morning-* tokens and permits only #087cae / #5bc0eb outside @theme fallbacks", () => {
    const css = fs.readFileSync(path.join(viewDir, "src/index.css"), "utf8");
    expect(css).toContain("@custom-variant dark");
    expect(css).toContain("@custom-variant docked");
    expect(css).toContain("@custom-variant subnav");
    expect(css).toContain("@custom-variant wide");
    expect(css).toContain("--text-sm: 13px;");
    expect(css).toContain("--text-xs: 12px;");
    expect(css).not.toContain("tw-animate-css");
    expect(css).not.toContain("data-radix-popper-content-wrapper");

    const referenced = new Set(css.match(/--morning-[a-z0-9-]+/g) ?? []);
    expect(referenced.size).toBe(33);
    for (const token of referenced) {
      expect(FROZEN_33_TOKENS.has(token)).toBe(true);
    }

    // Verify Monochrome Ink fallbacks match morning/web/src/kit/core/tokens.ts
    expect(css).toContain("--color-primary: var(--morning-primary, light-dark(#1c1c21, #ededf1));");
    expect(css).toContain("--color-primary-foreground: var(--morning-primary-foreground, light-dark(#ffffff, #18181b));");
    expect(css).toContain("--color-selected: var(--morning-selected, light-dark(#ededf1, #2c2c32));");
    expect(css).toContain("--color-ring: var(--morning-ring, light-dark(#707079, #a1a1aa));");

    // Outside @theme inline fallback definitions, only Telegram brand light/dark hex values are permitted
    const themeBlock = extractAtBlock(css, "@theme inline");
    const nonThemeCss = css.replace(themeBlock, "");
    const hexColors = (nonThemeCss.match(/#[0-9a-fA-F]{3,8}\b/g) ?? []).map((c) => c.toLowerCase());
    expect(hexColors).toContain("#087cae");
    expect(hexColors).toContain("#5bc0eb");
    for (const hex of hexColors) {
      expect(ALLOWED_HEX_OUTSIDE_THEME.has(hex)).toBe(true);
    }

    // @layer base suppresses WebKit search cancel decoration
    const baseLayer = extractAtBlock(css, "@layer base");
    expect(baseLayer).toContain("-webkit-search-cancel-button");
    expect(baseLayer).toContain("-webkit-appearance: none;");
  });

  it("package.json and package-lock.json strictly forbid heavy or disallowed dependencies", () => {
    const pkg = fs.readFileSync(path.join(viewDir, "package.json"), "utf8");
    const lockPath = path.join(viewDir, "package-lock.json");
    const lock = fs.existsSync(lockPath) ? fs.readFileSync(lockPath, "utf8") : "";

    for (const forbidden of [
      "radix-ui",
      "@radix-ui",
      "lucide-react",
      "react-markdown",
      "remark-",
      "tw-animate-css",
    ]) {
      expect(pkg).not.toContain(forbidden);
      expect(lock).not.toContain(forbidden);
    }
  });

  it("all static <mk-icon name=... /> references use Morning Kit allowlisted icon names", () => {
    const ALLOWED_KIT_ICONS = new Set([
      "activity", "arrow-down", "arrow-left", "arrow-right", "arrow-up",
      "bell", "bell-off", "bookmark", "bot", "calendar", "chart-column",
      "check", "check-check", "chevron-down", "chevron-left", "chevron-right", "chevron-up",
      "circle-check", "clock", "cloud-off", "code", "compass", "copy", "corner-up-left",
      "cpu", "database", "download", "ellipsis", "ellipsis-vertical", "external-link",
      "file", "file-text", "film", "filter", "folder", "forward", "globe", "hash",
      "image", "image-off", "inbox", "info", "key-round", "layers", "layout-dashboard",
      "link-2", "list-filter", "loader-circle", "map-pin", "maximize-2", "menu",
      "message-square", "messages-square", "mic", "panel-left", "panel-right", "paperclip",
      "pause", "pin", "pin-off", "play", "plug", "plus", "puzzle", "refresh-cw", "reply",
      "rotate-ccw", "rotate-cw", "search", "send", "settings", "share-2", "shield",
      "shield-alert", "sliders-horizontal", "smile", "sparkles", "tag", "terminal",
      "trash", "triangle-alert", "upload", "user", "user-plus", "users", "volume-2",
      "volume-x", "wifi", "wifi-off", "wrench", "x", "zap", "zoom-in", "zoom-out",
      // Official aliases from morning/web/src/kit/icons/icons.ts
      "alert-triangle", "bar-chart-3", "check-circle", "check-circle-2", "close",
      "loader-2", "more-horizontal", "more-vertical", "mute", "refresh", "trash-2", "voice",
    ]);

    const srcDir = path.join(viewDir, "src");
    const files: string[] = [];
    const walk = (dir: string) => {
      for (const entry of fs.readdirSync(dir, { withFileTypes: true })) {
        const full = path.join(dir, entry.name);
        if (entry.isDirectory()) walk(full);
        else if (entry.name.endsWith(".tsx") && !entry.name.endsWith(".test.tsx")) files.push(full);
      }
    };
    walk(srcDir);

    const staticIconPattern = /<mk-icon[^>]*\bname="([^"]+)"/g;
    let count = 0;
    for (const file of files) {
      const content = fs.readFileSync(file, "utf8");
      for (const match of content.matchAll(staticIconPattern)) {
        count += 1;
        expect(ALLOWED_KIT_ICONS.has(match[1]), `Unregistered mk-icon "${match[1]}" in ${file}`).toBe(true);
      }
    }
    expect(count).toBeGreaterThan(10);
  });
});
