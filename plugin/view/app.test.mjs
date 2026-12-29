import assert from "node:assert/strict";
import fs from "node:fs";
import { createRequire } from "node:module";
import path from "node:path";
import test from "node:test";
import { fileURLToPath } from "node:url";

import * as server from "../functions/server.js";

const requireCJS = createRequire(import.meta.url);
const appScriptPath = path.join(path.dirname(fileURLToPath(import.meta.url)), "app.js");

const __dirname = path.dirname(fileURLToPath(import.meta.url));
const pluginRoot = path.resolve(__dirname, "..");
const repoRoot = path.resolve(pluginRoot, "..");
const contractDir = path.join(repoRoot, "testdata", "contract");

function loadJSON(filePath) {
  return JSON.parse(fs.readFileSync(filePath, "utf8"));
}

const ctlStatusFixture = loadJSON(path.join(contractDir, "ctl_status.json"));
const ctlAuthQRFixture = loadJSON(path.join(contractDir, "ctl_auth_qr.json"));
const ctlAuthPhoneFixture = loadJSON(path.join(contractDir, "ctl_auth_phone.json"));
const ctlProxyFixture = loadJSON(path.join(contractDir, "ctl_proxy.json"));
const indexHTMLSource = fs.readFileSync(path.join(__dirname, "index.html"), "utf8");

/* ---------------- Minimal Standards-Faithful DOM & Fake Clock Harness ---------------- */

class FakeEvent {
  constructor(type, init = {}) {
    this.type = type;
    this.bubbles = init.bubbles ?? true;
    this.detail = init.detail;
    this.key = init.key || "";
    this.isComposing = Boolean(init.isComposing);
    this.target = null;
    this.currentTarget = null;
    this.defaultPrevented = false;
  }
  preventDefault() {
    this.defaultPrevented = true;
  }
}

function toCamelCase(str) {
  return str.replace(/-([a-z])/g, (_, ch) => ch.toUpperCase());
}
function toKebabCase(str) {
  return str.replace(/[A-Z]/g, ch => `-${ch.toLowerCase()}`);
}

class FakeNode {
  constructor(nodeType, text = "") {
    this.nodeType = nodeType;
    this._text = text;
    this.parentNode = null;
  }
  get textContent() {
    return this._text;
  }
  set textContent(v) {
    this._text = String(v ?? "");
  }
  cloneNode() {
    return new FakeNode(this.nodeType, this._text);
  }
}

class FakeElement extends FakeNode {
  constructor(tagName, ownerDocument) {
    super(1, "");
    this.tagName = tagName.toUpperCase();
    this.ownerDocument = ownerDocument;
    this.attributes = new Map();
    this.childNodes = [];
    this.listeners = new Map();
    this.style = {};
    this._value = "";
    this.checked = false;
    this.disabled = false;
    this.focused = false;
    this.classList = {
      toggle: (name, force) => {
        const set = new Set((this.className || "").split(/\s+/).filter(Boolean));
        if (force === undefined) {
          if (set.has(name)) set.delete(name);
          else set.add(name);
        } else if (force) set.add(name);
        else set.delete(name);
        this.className = [...set].join(" ");
      },
    };
    const self = this;
    this.dataset = new Proxy(
      {},
      {
        get(_, prop) {
          if (typeof prop !== "string") return undefined;
          return self.getAttribute(`data-${toKebabCase(prop)}`) ?? undefined;
        },
        set(_, prop, val) {
          if (typeof prop === "string") {
            self.setAttribute(`data-${toKebabCase(prop)}`, String(val));
          }
          return true;
        },
      },
    );
    if (this.tagName === "TEMPLATE") {
      this.content = new FakeElement("#document-fragment", ownerDocument);
    }
  }

  get id() {
    return this.getAttribute("id") || "";
  }
  set id(val) {
    this.setAttribute("id", val);
  }
  get className() {
    return this.getAttribute("class") || "";
  }
  set className(val) {
    this.setAttribute("class", val);
  }
  get hidden() {
    return this.attributes.has("hidden");
  }
  set hidden(val) {
    if (val) this.attributes.set("hidden", "");
    else this.attributes.delete("hidden");
  }
  get value() {
    if (this.tagName === "SELECT") {
      const options = this.querySelectorAll("option");
      if (options.some(opt => opt.getAttribute("value") === this._value)) {
        return this._value;
      }
      return options[0]?.getAttribute("value") ?? "";
    }
    return this._value;
  }
  set value(val) {
    this._value = String(val ?? "");
  }
  get children() {
    return this.childNodes.filter(n => n.nodeType === 1);
  }
  get textContent() {
    return this.childNodes.map(n => n.textContent).join("");
  }
  set textContent(val) {
    this.childNodes = [];
    const str = String(val ?? "");
    if (str !== "") {
      const txt = new FakeNode(3, str);
      txt.parentNode = this;
      this.childNodes.push(txt);
    }
  }

  getAttribute(name) {
    return this.attributes.has(name) ? this.attributes.get(name) : null;
  }
  setAttribute(name, val) {
    const s = String(val ?? "");
    this.attributes.set(name, s);
    if (name === "value") this._value = s;
    if (name === "disabled") this.disabled = true;
    if (name === "checked") this.checked = true;
  }
  removeAttribute(name) {
    this.attributes.delete(name);
    if (name === "disabled") this.disabled = false;
  }
  hasAttribute(name) {
    return this.attributes.has(name);
  }

  append(...nodes) {
    for (const n of nodes) {
      if (n == null || n === false) continue;
      if (typeof n === "string") {
        const txt = new FakeNode(3, n);
        txt.parentNode = this;
        this.childNodes.push(txt);
      } else if (n.tagName === "#DOCUMENT-FRAGMENT") {
        for (const ch of [...n.childNodes]) {
          ch.parentNode = this;
          this.childNodes.push(ch);
        }
      } else {
        n.parentNode = this;
        this.childNodes.push(n);
      }
    }
  }
  prepend(...nodes) {
    const inserted = [];
    for (const n of nodes) {
      if (n == null || n === false) continue;
      if (n.tagName === "#DOCUMENT-FRAGMENT") {
        for (const ch of [...n.childNodes]) {
          ch.parentNode = this;
          inserted.push(ch);
        }
      } else {
        n.parentNode = this;
        inserted.push(n);
      }
    }
    this.childNodes.unshift(...inserted);
  }
  replaceChildren(...nodes) {
    this.childNodes = [];
    this.append(...nodes);
  }
  cloneNode(deep = false) {
    const copy = new FakeElement(this.tagName.toLowerCase(), this.ownerDocument);
    for (const [k, v] of this.attributes.entries()) copy.attributes.set(k, v);
    copy._value = this._value;
    copy.checked = this.checked;
    copy.disabled = this.disabled;
    if (deep) {
      for (const ch of this.childNodes) {
        const cloned = ch.cloneNode(true);
        cloned.parentNode = copy;
        copy.childNodes.push(cloned);
      }
    }
    return copy;
  }

  focus() {
    this.focused = true;
  }
  select() {}
  getBoundingClientRect() {
    return { width: 1200, height: 800 };
  }

  addEventListener(type, fn) {
    if (!this.listeners.has(type)) this.listeners.set(type, []);
    this.listeners.get(type).push(fn);
  }
  dispatchEvent(event) {
    if (!event.target) event.target = this;
    let cur = this;
    while (cur) {
      event.currentTarget = cur;
      for (const fn of cur.listeners.get(event.type) || []) {
        fn(event);
      }
      if (!event.bubbles) break;
      cur = cur.parentNode;
    }
    if (event.bubbles && this.ownerDocument) {
      event.currentTarget = this.ownerDocument;
      for (const fn of this.ownerDocument.listeners.get(event.type) || []) {
        fn(event);
      }
    }
    return !event.defaultPrevented;
  }
  click() {
    if (this.disabled) return;
    this.dispatchEvent(new FakeEvent("click", { bubbles: true }));
  }

  matches(selector) {
    const m = selector.match(/^([a-z0-9_-]*)(?:\[([a-z0-9_-]+)(?:="([^"]*)")?\])?$/i);
    if (!m) return false;
    const [, tag, attr, val] = m;
    if (tag && this.tagName !== tag.toUpperCase()) return false;
    if (attr) {
      if (!this.attributes.has(attr)) return false;
      if (val !== undefined && this.attributes.get(attr) !== val) return false;
    }
    return true;
  }
  closest(selector) {
    let cur = this;
    while (cur && cur.nodeType === 1) {
      if (cur.matches(selector)) return cur;
      cur = cur.parentNode;
    }
    return null;
  }
  querySelectorAll(selector) {
    const results = [];
    const walk = node => {
      for (const ch of node.childNodes) {
        if (ch.nodeType === 1) {
          if (ch.matches(selector)) results.push(ch);
          walk(ch);
        }
      }
    };
    walk(this);
    return results;
  }
  querySelector(selector) {
    return this.querySelectorAll(selector)[0] || null;
  }
}

const VOID_TAGS = new Set(["meta", "link", "input", "hr", "br", "img"]);

function parseHTMLIntoDocument(html) {
  const doc = {
    hidden: false,
    listeners: new Map(),
    documentElement: null,
    body: null,
    createElement(tag) {
      return new FakeElement(tag, doc);
    },
    createElementNS(_, tag) {
      return new FakeElement(tag, doc);
    },
    addEventListener(type, fn) {
      if (!this.listeners.has(type)) this.listeners.set(type, []);
      this.listeners.get(type).push(fn);
    },
    dispatchEvent(event) {
      for (const fn of this.listeners.get(event.type) || []) fn(event);
    },
    getElementById(id) {
      return this.documentElement.querySelector(`[id="${id}"]`);
    },
    querySelectorAll(sel) {
      return this.documentElement.querySelectorAll(sel);
    },
    querySelector(sel) {
      return this.documentElement.querySelector(sel);
    },
  };

  const root = new FakeElement("html", doc);
  doc.documentElement = root;
  const stack = [root];
  const tokenRe = /<!--[\s\S]*?-->|<\/([a-z0-9-]+)\s*>|<([a-z0-9-]+)([^>]*?)(\/?)>|([^<]+)/gi;
  for (const m of html.matchAll(tokenRe)) {
    const [raw, closeTag, openTag, attrStr, selfClose, text] = m;
    const parent = stack[stack.length - 1];
    if (raw.startsWith("<!--") || /^<!doctype/i.test(raw)) continue;
    if (closeTag) {
      const target = closeTag.toUpperCase();
      for (let i = stack.length - 1; i >= 1; i--) {
        if (stack[i].tagName === target || (stack[i].tagName === "#DOCUMENT-FRAGMENT" && target === "TEMPLATE")) {
          stack.length = i;
          break;
        }
      }
      continue;
    }
    if (openTag) {
      const lower = openTag.toLowerCase();
      if (lower === "html") continue;
      const elem = new FakeElement(lower, doc);
      if (lower === "body") doc.body = elem;
      const attrRe = /([a-z0-9_:-]+)(?:\s*=\s*"([^"]*)")?/gi;
      for (const am of (attrStr || "").matchAll(attrRe)) {
        elem.setAttribute(am[1], am[2] ?? "");
      }
      parent.append(elem);
      if (!selfClose && !VOID_TAGS.has(lower)) {
        if (lower === "template") stack.push(elem.content);
        else stack.push(elem);
      }
      continue;
    }
    if (text && text.trim() !== "") {
      parent.append(text);
    }
  }
  return doc;
}

function createFakeClock(startMs = Date.parse("2026-12-27T04:20:00Z")) {
  let now = startMs;
  let nextID = 1;
  const timers = new Map();
  const RealDate = Date;

  class MockDate extends RealDate {
    constructor(...args) {
      if (args.length === 0) super(now);
      else super(...args);
    }
    static now() {
      return now;
    }
  }

  return {
    MockDate,
    now: () => now,
    setTimeout(fn, ms = 0) {
      const id = nextID++;
      timers.set(id, { id, fn, delay: Math.max(0, ms), nextRun: now + Math.max(0, ms), interval: false });
      return id;
    },
    clearTimeout(id) {
      timers.delete(id);
    },
    setInterval(fn, ms = 0) {
      const id = nextID++;
      const delay = Math.max(1, ms);
      timers.set(id, { id, fn, delay, nextRun: now + delay, interval: true });
      return id;
    },
    clearInterval(id) {
      timers.delete(id);
    },
    activeIntervals() {
      return [...timers.values()].filter(t => t.interval);
    },
    async advance(ms) {
      const target = now + ms;
      while (true) {
        let earliest = null;
        for (const t of timers.values()) {
          if (t.nextRun <= target && (!earliest || t.nextRun < earliest.nextRun)) {
            earliest = t;
          }
        }
        if (!earliest) break;
        now = earliest.nextRun;
        if (earliest.interval) {
          earliest.nextRun = now + earliest.delay;
        } else {
          timers.delete(earliest.id);
        }
        earliest.fn();
        await flushMicrotasks();
      }
      now = target;
      await flushMicrotasks();
    },
  };
}

async function flushMicrotasks(rounds = 8) {
  for (let i = 0; i < rounds; i++) {
    await Promise.resolve();
  }
}

async function mountApp({ execHandler, callInterceptor, services = [], locale } = {}) {
  const doc = parseHTMLIntoDocument(indexHTMLSource);
  const clock = createFakeClock();
  const startCalls = [];
  const viewPosts = [];
  const callHistory = [];
  const setHeaderCalls = [];
  let visibilityCb = null;
  let eventCb = null;
  let contextCb = null;
  let jobSeq = 0;

  const mockBackendMorning = {
    views: {
      post(event, payload) {
        viewPosts.push({ event, payload });
        return { ok: true };
      },
    },
    exec: {
      start(input) {
        const jobID = `job_${++jobSeq}`;
        startCalls.push({ jobID, input });
        return { jobID };
      },
      wait({ jobID }) {
        const rec = startCalls.find(c => c.jobID === jobID);
        return execHandler(rec.input, rec);
      },
      listServices() {
        return services.map(s => ({ ...s }));
      },
      startService(input) {
        return {
          package: "telegram",
          name: input.name,
          argv: input.argv,
          desiredState: "running",
          phase: "running",
          restartCount: 0,
          startedAt: new Date(clock.now()).toISOString(),
          updatedAt: new Date(clock.now()).toISOString(),
        };
      },
      stopService(input) {
        return {
          package: "telegram",
          name: input.name,
          argv: [],
          desiredState: "stopped",
          phase: "stopped",
          restartCount: 0,
          updatedAt: new Date(clock.now()).toISOString(),
        };
      },
    },
  };

  const winListeners = new Map();
  const mockWindow = {
    innerWidth: 1200,
    addEventListener(type, fn) {
      if (!winListeners.has(type)) winListeners.set(type, []);
      winListeners.get(type).push(fn);
    },
    morning: {
      context: locale !== undefined ? { locale } : {},
      visibility: "visible",
      onContext(fn) {
        contextCb = fn;
        return () => {};
      },
      onVisibility(fn) {
        visibilityCb = fn;
        return () => {};
      },
      onEvent(fn) {
        eventCb = fn;
        return () => {};
      },
      ui: {
        setHeader: async spec => {
          setHeaderCalls.push(spec);
        },
        openPage: async () => {},
        copyText: async () => {},
      },
      async call(name, args = {}) {
        callHistory.push({ name, args });
        if (typeof callInterceptor === "function") {
          const intercepted = await callInterceptor(name, args, () => runRealServerHandler(name, args));
          if (intercepted !== undefined) return intercepted;
        }
        return runRealServerHandler(name, args);
      },
    },
  };

  function runRealServerHandler(name, args) {
    const prev = globalThis.morning;
    globalThis.morning = mockBackendMorning;
    try {
      return server[name](args);
    } finally {
      if (prev === undefined) delete globalThis.morning;
      else globalThis.morning = prev;
    }
  }

  const savedGlobals = {
    window: globalThis.window,
    document: globalThis.document,
    Date: globalThis.Date,
    setTimeout: globalThis.setTimeout,
    clearTimeout: globalThis.clearTimeout,
    setInterval: globalThis.setInterval,
    clearInterval: globalThis.clearInterval,
  };

  globalThis.window = mockWindow;
  globalThis.document = doc;
  globalThis.Date = clock.MockDate;
  globalThis.setTimeout = clock.setTimeout;
  globalThis.clearTimeout = clock.clearTimeout;
  globalThis.setInterval = clock.setInterval;
  globalThis.clearInterval = clock.clearInterval;

  delete requireCJS.cache[appScriptPath];
  requireCJS(appScriptPath);
  await flushMicrotasks();

  return {
    doc,
    clock,
    startCalls,
    callHistory,
    viewPosts,
    setHeaderCalls,
    byId: id => doc.getElementById(id),
    click(selector) {
      const node = selector.startsWith("#") ? doc.getElementById(selector.slice(1)) : doc.querySelector(selector);
      assert.ok(node, `expected element ${selector}`);
      node.click();
    },
    setInput(id, value) {
      const input = doc.getElementById(id);
      assert.ok(input, `expected input #${id}`);
      input.value = value;
      input.dispatchEvent(new FakeEvent("input", { bubbles: true }));
    },
    setSelect(id, value) {
      const sel = doc.getElementById(id);
      assert.ok(sel, `expected select #${id}`);
      sel.value = value;
      sel.dispatchEvent(new FakeEvent("change", { bubbles: true }));
    },
    setHostVisibility(state) {
      mockWindow.morning.visibility = state;
      visibilityCb?.(state);
    },
    setContext(nextCtx) {
      mockWindow.morning.context = { ...(mockWindow.morning.context || {}), ...nextCtx };
      contextCb?.(mockWindow.morning.context);
    },
    emitEvent(type) {
      eventCb?.({ type });
    },
    cleanup() {
      for (const fn of winListeners.get("pagehide") || []) fn();
      for (const [k, v] of Object.entries(savedGlobals)) {
        if (v === undefined) delete globalThis[k];
        else globalThis[k] = v;
      }
    },
  };
}

function makeDeferred() {
  let resolve;
  let reject;
  const promise = new Promise((res, rej) => {
    resolve = res;
    reject = rej;
  });
  return { promise, resolve, reject };
}

/* ---------------- M1–M8 Regression Tests ---------------- */

test("M1: proxy-test only sends useSavedSecret when target matches saved proxy, never across changed host/port/mode/username", async () => {
  const app = await mountApp({
    execHandler(input) {
      const cmd = input.argv.slice(5);
      if (cmd[0] === "status") return { status: "exited", exitCode: 0, stdout: JSON.stringify(ctlStatusFixture), stderr: "" };
      if (cmd[0] === "proxy" && cmd[1] === "get") return { status: "exited", exitCode: 0, stdout: JSON.stringify(ctlProxyFixture), stderr: "" };
      if (cmd[0] === "proxy" && cmd[1] === "test") return { status: "exited", exitCode: 0, stdout: JSON.stringify({ ok: true, reachable: true, latencyMs: 12 }), stderr: "" };
      return { status: "exited", exitCode: 0, stdout: JSON.stringify({ ok: true }), stderr: "" };
    },
  });
  try {
    app.click('[data-nav="proxy"]');
    await flushMicrotasks();

    // Unchanged target -> reuses saved secret
    app.click('[data-action="proxy-test"]');
    await flushMicrotasks();
    const sameTargetPayload = JSON.parse(app.startCalls.at(-1).input.stdin);
    assert.equal(sameTargetPayload.host, "127.0.0.1");
    assert.equal(sameTargetPayload.useSavedSecret, true);

    // Change host -> MUST NOT reuse saved secret
    app.setInput("proxy-host", "fixture.invalid");
    app.click('[data-action="proxy-test"]');
    await flushMicrotasks();
    const changedHostPayload = JSON.parse(app.startCalls.at(-1).input.stdin);
    assert.equal(changedHostPayload.host, "fixture.invalid");
    assert.equal(changedHostPayload.useSavedSecret, undefined);

    // Restore host, change port -> MUST NOT reuse saved secret
    app.setInput("proxy-host", "127.0.0.1");
    app.setInput("proxy-port", "1081");
    app.click('[data-action="proxy-test"]');
    await flushMicrotasks();
    assert.equal(JSON.parse(app.startCalls.at(-1).input.stdin).useSavedSecret, undefined);

    // Restore port, change username -> MUST NOT reuse saved secret
    app.setInput("proxy-port", "1080");
    app.setInput("proxy-username", "otheruser");
    app.click('[data-action="proxy-test"]');
    await flushMicrotasks();
    assert.equal(JSON.parse(app.startCalls.at(-1).input.stdin).useSavedSecret, undefined);

    // Restore username, change mode to http -> MUST NOT reuse saved secret
    app.setInput("proxy-username", "proxyuser");
    app.setSelect("proxy-mode", "http");
    app.click('[data-action="proxy-test"]');
    await flushMicrotasks();
    assert.equal(JSON.parse(app.startCalls.at(-1).input.stdin).useSavedSecret, undefined);
  } finally {
    app.cleanup();
  }
});

test("M2: failed background status refresh preserves single-account storage cleanup target and never widens to all accounts", async () => {
  let failStatus = false;
  let statusPayload = structuredClone(ctlStatusFixture);
  const app = await mountApp({
    execHandler(input) {
      const cmd = input.argv.slice(5);
      if (cmd[0] === "status") {
        if (failStatus) {
          return {
            status: "exited",
            exitCode: 1,
            stdout: "",
            stderr: JSON.stringify({ code: "service_unreachable", message: "control.sock unreachable" }),
          };
        }
        return { status: "exited", exitCode: 0, stdout: JSON.stringify(statusPayload), stderr: "" };
      }
      if (cmd[0] === "storage" && cmd[1] === "stats") {
        return { status: "exited", exitCode: 0, stdout: JSON.stringify({ ok: true, totalBytes: 100, dbBytes: 40, mediaCacheBytes: 60, accounts: [] }), stderr: "" };
      }
      if (cmd[0] === "storage" && cmd[1] === "clean") {
        return { status: "exited", exitCode: 0, stdout: JSON.stringify({ ok: true, freedBytes: 60, removedFiles: 2 }), stderr: "" };
      }
      return { status: "exited", exitCode: 0, stdout: JSON.stringify({ ok: true }), stderr: "" };
    },
  });
  try {
    app.click('[data-nav="storage"]');
    await flushMicrotasks();
    app.setSelect("clean-account", "bot:7123456");
    assert.equal(app.byId("clean-account").value, "bot:7123456");

    // Simulate background status failure
    failStatus = true;
    app.emitEvent("plugin.status.changed");
    await flushMicrotasks();
    assert.equal(app.byId("clean-account").value, "bot:7123456");

    // Control socket recovers; user clicks clean -> must include --account bot:7123456
    failStatus = false;
    app.click('[data-action="storage-clean"]');
    await flushMicrotasks();
    const cleanCall = app.startCalls.find(c => c.input.argv[5] === "storage" && c.input.argv[6] === "clean");
    assert.ok(cleanCall, "expected storage clean command");
    assert.deepEqual(cleanCall.input.argv.slice(5), [
      "storage",
      "clean",
      "--target",
      "media_cache",
      "--account",
      "bot:7123456",
      "--json",
    ]);

    // Authoritative status refresh drops bot:7123456 -> cleanup must be blocked, NOT expanded to all accounts
    const cleanCountBefore = app.startCalls.filter(c => c.input.argv[5] === "storage" && c.input.argv[6] === "clean").length;
    statusPayload = { ...ctlStatusFixture, accounts: [ctlStatusFixture.accounts[1]] };
    app.emitEvent("plugin.status.changed");
    await flushMicrotasks();
    assert.equal(app.byId("clean-account").value, "bot:7123456");
    app.click('[data-action="storage-clean"]');
    await flushMicrotasks();
    const cleanCountAfter = app.startCalls.filter(c => c.input.argv[5] === "storage" && c.input.argv[6] === "clean").length;
    assert.equal(cleanCountAfter, cleanCountBefore, "unconfirmed account must block cleanup");
    assert.equal(app.byId("storage-error").hidden, false);
  } finally {
    app.cleanup();
  }
});

test("M3: proxy-test keeps new password/secret in form so immediate proxy-save submits the exact same credential, then clears after save", async () => {
  const app = await mountApp({
    execHandler(input) {
      const cmd = input.argv.slice(5);
      if (cmd[0] === "status") return { status: "exited", exitCode: 0, stdout: JSON.stringify(ctlStatusFixture), stderr: "" };
      if (cmd[0] === "proxy" && cmd[1] === "get") return { status: "exited", exitCode: 0, stdout: JSON.stringify(ctlProxyFixture), stderr: "" };
      if (cmd[0] === "proxy" && cmd[1] === "test") return { status: "exited", exitCode: 0, stdout: JSON.stringify({ ok: true, reachable: true, latencyMs: 25 }), stderr: "" };
      if (cmd[0] === "proxy" && cmd[1] === "set") {
        return {
          status: "exited",
          exitCode: 0,
          stdout: JSON.stringify({ ok: true, proxy: { mode: "socks5", host: "10.0.0.2", port: 7890, username: "alice", hasPassword: true, hasSecret: false } }),
          stderr: "",
        };
      }
      return { status: "exited", exitCode: 0, stdout: JSON.stringify({ ok: true }), stderr: "" };
    },
  });
  try {
    app.click('[data-nav="proxy"]');
    await flushMicrotasks();

    app.setSelect("proxy-mode", "socks5");
    app.setInput("proxy-host", "10.0.0.2");
    app.setInput("proxy-port", "7890");
    app.setInput("proxy-username", "alice");
    app.setInput("proxy-password", "NEW_PROXY_PASS_42");

    app.click('[data-action="proxy-test"]');
    await flushMicrotasks();
    const testPayload = JSON.parse(app.startCalls.at(-1).input.stdin);
    assert.equal(testPayload.password, "NEW_PROXY_PASS_42");
    assert.equal(app.byId("proxy-password").value, "NEW_PROXY_PASS_42");

    app.click('[data-action="proxy-save"]');
    await flushMicrotasks();
    const setCall = app.startCalls.find(c => c.input.argv[5] === "proxy" && c.input.argv[6] === "set");
    assert.ok(setCall);
    assert.equal(JSON.parse(setCall.input.stdin).password, "NEW_PROXY_PASS_42");
    assert.equal(app.byId("proxy-password").value, "", "password must be cleared after save succeeds");

    // Also verify MTProxy secret survives proxy-test -> immediate proxy-save, then clears after save
    app.setSelect("proxy-mode", "mtproxy");
    app.setInput("proxy-host", "mt.example.invalid");
    app.setInput("proxy-port", "443");
    app.setInput("proxy-secret", "dd00112233445566778899aabbccddeeff");
    app.click('[data-action="proxy-test"]');
    await flushMicrotasks();
    assert.equal(JSON.parse(app.startCalls.at(-1).input.stdin).secret, "dd00112233445566778899aabbccddeeff");
    assert.equal(app.byId("proxy-secret").value, "dd00112233445566778899aabbccddeeff");
    app.click('[data-action="proxy-save"]');
    await flushMicrotasks();
    const mtSetCall = app.startCalls.filter(c => c.input.argv[5] === "proxy" && c.input.argv[6] === "set").at(-1);
    assert.equal(JSON.parse(mtSetCall.input.stdin).secret, "dd00112233445566778899aabbccddeeff");
    assert.equal(app.byId("proxy-secret").value, "", "mtproxy secret must be cleared after save succeeds");
  } finally {
    app.cleanup();
  }
});

test("M4: editing proxy fields clears stale test result; failed proxy-test exits loading state and shows error in visible panel without polluting wizard", async () => {
  let proxyTestMode = "timeout";
  const app = await mountApp({
    execHandler(input) {
      const cmd = input.argv.slice(5);
      if (cmd[0] === "status") return { status: "exited", exitCode: 0, stdout: JSON.stringify(ctlStatusFixture), stderr: "" };
      if (cmd[0] === "proxy" && cmd[1] === "get") return { status: "exited", exitCode: 0, stdout: JSON.stringify(ctlProxyFixture), stderr: "" };
      if (cmd[0] === "proxy" && cmd[1] === "test") {
        if (proxyTestMode === "timeout") {
          return { status: "exited", exitCode: 0, stdout: JSON.stringify({ ok: true, reachable: false, error: "timeout" }), stderr: "" };
        }
        return { status: "exited", exitCode: 1, stdout: "", stderr: JSON.stringify({ code: "service_unreachable", message: "daemon offline" }) };
      }
      if (cmd[0] === "storage" && cmd[1] === "stats") {
        return { status: "exited", exitCode: 0, stdout: JSON.stringify({ ok: true, totalBytes: 0, dbBytes: 0, mediaCacheBytes: 0, accounts: [] }), stderr: "" };
      }
      return { status: "exited", exitCode: 0, stdout: JSON.stringify({ ok: true }), stderr: "" };
    },
  });
  try {
    // Open add-account wizard on accounts tab, leave it open, then switch to proxy tab
    app.click('[data-nav="accounts"]');
    app.click('[data-action="toggle-add-wizard"]');
    app.click('[data-nav="proxy"]');
    await flushMicrotasks();

    // First test returns timeout
    app.click('[data-action="proxy-test"]');
    await flushMicrotasks();
    assert.equal(app.byId("proxy-test-result").hidden, false);
    assert.match(app.byId("proxy-test-result").textContent, /timeout/);

    // Editing host immediately clears stale result
    app.setInput("proxy-host", "127.0.0.2");
    assert.equal(app.byId("proxy-test-result").hidden, true);
    assert.equal(app.byId("proxy-test-result").textContent, "");

    // Second test fails with service_unreachable -> exits testing state & shows danger in proxy panel, NOT hidden wizard
    proxyTestMode = "error";
    app.click('[data-action="proxy-test"]');
    await flushMicrotasks();
    assert.equal(app.byId("proxy-test-result").hidden, false);
    assert.equal(app.byId("proxy-test-result").dataset.tone, "danger");
    assert.match(app.byId("proxy-test-result").textContent, /daemon offline/);
    assert.equal(app.byId("wizard-error").hidden, true);
  } finally {
    app.cleanup();
  }
});

test("M5: late qr-start after closing wizard is immediately cancelled with 0 timers; tab switch & host hidden pause/resume QR polling without duplicates", async () => {
  let deferredQRStart = null;
  let qrSeq = 0;
  const app = await mountApp({
    callInterceptor(name, args, runDefault) {
      if (name === "account-auth-qr-start" && deferredQRStart) {
        const p = deferredQRStart.promise;
        deferredQRStart = null;
        return p;
      }
      return runDefault();
    },
    execHandler(input) {
      const cmd = input.argv.slice(5);
      if (cmd[0] === "status") return { status: "exited", exitCode: 0, stdout: JSON.stringify(ctlStatusFixture), stderr: "" };
      if (cmd[0] === "auth" && cmd[1] === "qr" && cmd[2] === "start") {
        return {
          status: "exited",
          exitCode: 0,
          stdout: JSON.stringify({
            ...ctlAuthQRFixture.pending_scan,
            authSessionID: `auth_qr_${++qrSeq}`,
            expiresAt: "2026-12-27T04:25:00Z",
          }),
          stderr: "",
        };
      }
      if (cmd[0] === "auth" && cmd[1] === "qr" && cmd[2] === "poll") {
        return {
          status: "exited",
          exitCode: 0,
          stdout: JSON.stringify({ ...ctlAuthQRFixture.pending_scan, expiresAt: "2026-12-27T04:25:00Z" }),
          stderr: "",
        };
      }
      if (cmd[0] === "auth" && cmd[1] === "qr" && cmd[2] === "cancel") {
        return { status: "exited", exitCode: 0, stdout: JSON.stringify({ ok: true }), stderr: "" };
      }
      if (cmd[0] === "storage" && cmd[1] === "stats") {
        return { status: "exited", exitCode: 0, stdout: JSON.stringify({ ok: true, totalBytes: 0, dbBytes: 0, mediaCacheBytes: 0, accounts: [] }), stderr: "" };
      }
      return { status: "exited", exitCode: 0, stdout: JSON.stringify({ ok: true }), stderr: "" };
    },
  });
  try {
    app.click('[data-nav="accounts"]');
    app.click('[data-action="toggle-add-wizard"]');
    app.click('[data-wizard-tab="qr"]');

    // Defer qr-start, then close wizard before it resolves
    const lateStart = makeDeferred();
    deferredQRStart = lateStart;
    app.click('[data-action="qr-start"]');
    await flushMicrotasks();
    app.click('[data-action="close-add-wizard"]');
    await flushMicrotasks();

    // Now resolve late qr-start
    lateStart.resolve({
      ...ctlAuthQRFixture.pending_scan,
      authSessionID: "auth_qr_late",
      expiresAt: "2026-12-27T04:25:00Z",
    });
    await flushMicrotasks();

    const cancelCalls = app.callHistory.filter(c => c.name === "account-auth-qr-cancel" && c.args.authSessionID === "auth_qr_late");
    assert.equal(cancelCalls.length, 1, "late qr-start session must be cancelled immediately");
    const qrIntervalsAfterClose = app.clock.activeIntervals().filter(t => t.delay <= 2000);
    assert.equal(qrIntervalsAfterClose.length, 0, "no QR timers may run after closing wizard");
    await app.clock.advance(6000);
    assert.equal(app.callHistory.filter(c => c.name === "account-auth-qr-poll").length, 0);

    // Normal QR start -> switch to storage tab -> pause; switch back -> resume without duplicate timers; host hidden -> pause
    app.click('[data-action="toggle-add-wizard"]');
    app.click('[data-wizard-tab="qr"]');
    app.click('[data-action="qr-start"]');
    await flushMicrotasks();
    assert.equal(app.clock.activeIntervals().filter(t => t.delay <= 2000).length, 2, "expected 1s countdown + 2s poll timer");

    // Switch away to storage tab -> QR timers paused
    app.click('[data-nav="storage"]');
    await flushMicrotasks();
    assert.equal(app.clock.activeIntervals().filter(t => t.delay <= 2000).length, 0);
    await app.clock.advance(6000);
    assert.equal(app.callHistory.filter(c => c.name === "account-auth-qr-poll").length, 0);

    // Return to accounts tab -> resumes with at most 2 QR timers (1s + 2s)
    app.click('[data-nav="accounts"]');
    await flushMicrotasks();
    assert.equal(app.clock.activeIntervals().filter(t => t.delay <= 2000).length, 2);

    // Host hidden -> pauses again
    app.setHostVisibility("hidden");
    await flushMicrotasks();
    assert.equal(app.clock.activeIntervals().filter(t => t.delay <= 2000).length, 0);
    const pollsBeforeHidden = app.callHistory.filter(c => c.name === "account-auth-qr-poll").length;
    await app.clock.advance(6000);
    assert.equal(app.callHistory.filter(c => c.name === "account-auth-qr-poll").length, pollsBeforeHidden);

    // Host visible again -> resumes cleanly
    app.setHostVisibility("visible");
    await flushMicrotasks();
    assert.equal(app.clock.activeIntervals().filter(t => t.delay <= 2000).length, 2);
  } finally {
    app.cleanup();
  }
});

test("M6: local QR countdown expiry polls same flow without premature cancel; manual refresh after failed clears error and resumes polling to authorized", async () => {
  let qrStartCount = 0;
  let pollStep = 0;
  const app = await mountApp({
    execHandler(input) {
      const cmd = input.argv.slice(5);
      if (cmd[0] === "status") return { status: "exited", exitCode: 0, stdout: JSON.stringify(ctlStatusFixture), stderr: "" };
      if (cmd[0] === "auth" && cmd[1] === "qr" && cmd[2] === "start") {
        qrStartCount++;
        const exp = qrStartCount === 1 ? "2026-12-27T04:20:01Z" : "2026-12-27T04:25:00Z";
        return {
          status: "exited",
          exitCode: 0,
          stdout: JSON.stringify({
            ...ctlAuthQRFixture.pending_scan,
            authSessionID: `auth_qr_s${qrStartCount}`,
            qrURI: `tg://login?token=START_${qrStartCount}`,
            expiresAt: exp,
          }),
          stderr: "",
        };
      }
      if (cmd[0] === "auth" && cmd[1] === "qr" && cmd[2] === "poll") {
        pollStep++;
        if (pollStep === 1) {
          // Local countdown expired at t+3s -> backend rotated token in SAME flow
          return {
            status: "exited",
            exitCode: 0,
            stdout: JSON.stringify({
              ...ctlAuthQRFixture.pending_scan,
              authSessionID: "auth_qr_s1",
              qrURI: "tg://login?token=ROTATED_IN_SAME_FLOW",
              expiresAt: "2026-12-27T04:25:00Z",
            }),
            stderr: "",
          };
        }
        if (pollStep === 2) {
          return { status: "exited", exitCode: 0, stdout: JSON.stringify({ ...ctlAuthQRFixture.failed, authSessionID: "auth_qr_s1" }), stderr: "" };
        }
        if (pollStep === 3) {
          return { status: "exited", exitCode: 0, stdout: JSON.stringify({ ...ctlAuthQRFixture.need_password, authSessionID: "auth_qr_s2" }), stderr: "" };
        }
        return { status: "exited", exitCode: 0, stdout: JSON.stringify({ ...ctlAuthQRFixture.authorized, authSessionID: "auth_qr_s2" }), stderr: "" };
      }
      if (cmd[0] === "auth" && cmd[1] === "2fa") {
        return { status: "exited", exitCode: 0, stdout: JSON.stringify({ ...ctlAuthQRFixture.authorized, authSessionID: "auth_qr_s2" }), stderr: "" };
      }
      if (cmd[0] === "auth" && cmd[1] === "qr" && cmd[2] === "cancel") {
        return { status: "exited", exitCode: 0, stdout: JSON.stringify({ ok: true }), stderr: "" };
      }
      return { status: "exited", exitCode: 0, stdout: JSON.stringify({ ok: true }), stderr: "" };
    },
  });
  try {
    app.click('[data-nav="accounts"]');
    app.click('[data-action="toggle-add-wizard"]');
    app.click('[data-wizard-tab="qr"]');
    app.click('[data-action="qr-start"]');
    await flushMicrotasks();

    // Advance 1s (before 2s regular poll!) to hit local expiry branch -> must poll same flow without cancelling
    await app.clock.advance(1000);
    assert.equal(pollStep, 1, "local 1s expiry must directly trigger same-flow poll before 2s regular poll");
    assert.equal(app.callHistory.filter(c => c.name === "account-auth-qr-cancel").length, 0, "local QR expiry must not prematurely cancel flow");
    assert.equal(qrStartCount, 1);

    // Advance 1s to reach t+2s -> regular 2s pollStep 2 returns failed -> stops QR timers and shows error
    await app.clock.advance(1000);
    assert.equal(pollStep, 2);
    assert.equal(app.byId("wizard-error").hidden, false);
    assert.equal(app.clock.activeIntervals().filter(t => t.delay <= 2000).length, 0);

    // Click manual refresh -> clears error, starts auth_qr_s2, resumes polling
    app.click('[data-action="qr-refresh"]');
    await flushMicrotasks();
    assert.equal(qrStartCount, 2);
    assert.equal(app.byId("wizard-error").hidden, true, "refresh must clear stale failure error");
    assert.equal(app.clock.activeIntervals().filter(t => t.delay <= 2000).length, 2, "refresh must resume polling timers");

    // Advance 2s -> pollStep 3 transitions to need_password
    await app.clock.advance(2000);
    assert.equal(app.byId("wizard-2fa").hidden, false);
    app.setInput("twofa-password-input", "correct-2fa");
    app.click('[data-action="submit-2fa"]');
    await flushMicrotasks();
    assert.equal(app.byId("add-account-card").hidden, true, "authorized must close wizard");
  } finally {
    app.cleanup();
  }
});

test("M7: phone resend stays disabled during 60s cooldown; terminal failure restores start form alongside QR fallback", async () => {
  let phoneStartCount = 0;
  const app = await mountApp({
    execHandler(input) {
      const cmd = input.argv.slice(5);
      if (cmd[0] === "status") return { status: "exited", exitCode: 0, stdout: JSON.stringify(ctlStatusFixture), stderr: "" };
      if (cmd[0] === "auth" && cmd[1] === "phone" && cmd[2] === "start") {
        phoneStartCount++;
        return {
          status: "exited",
          exitCode: 0,
          stdout: JSON.stringify({ ...ctlAuthPhoneFixture.need_code_email, authSessionID: `auth_phone_${phoneStartCount}` }),
          stderr: "",
        };
      }
      if (cmd[0] === "auth" && cmd[1] === "phone" && cmd[2] === "resend") {
        return {
          status: "exited",
          exitCode: 0,
          stdout: JSON.stringify({ ok: true, authSessionID: "auth_phone_1", state: "need_code", codeType: "email", resendAfterSeconds: 60 }),
          stderr: "",
        };
      }
      if (cmd[0] === "auth" && cmd[1] === "phone" && cmd[2] === "code") {
        return { status: "exited", exitCode: 0, stdout: JSON.stringify(ctlAuthPhoneFixture.failed), stderr: "" };
      }
      return { status: "exited", exitCode: 0, stdout: JSON.stringify({ ok: true }), stderr: "" };
    },
  });
  try {
    app.click('[data-nav="accounts"]');
    app.click('[data-action="toggle-add-wizard"]');
    app.click('[data-wizard-tab="phone"]');
    app.setInput("phone-number-input", "+8613800138000");
    app.click('[data-action="phone-start"]');
    await flushMicrotasks();

    const resendBtn = app.byId("btn-phone-resend");
    assert.equal(resendBtn.disabled, true);
    assert.match(resendBtn.textContent, /60s/);

    // Advance 60s -> resend enabled
    await app.clock.advance(60000);
    assert.equal(resendBtn.disabled, false);

    // Click resend -> must stay disabled after handleAction finally block!
    app.click("#btn-phone-resend");
    await flushMicrotasks();
    assert.equal(resendBtn.disabled, true, "resend button must remain disabled during 60s countdown");
    assert.match(resendBtn.textContent, /60s/);
    // Clicking again must NOT fire second resend
    resendBtn.click();
    await flushMicrotasks();
    assert.equal(app.callHistory.filter(c => c.name === "account-auth-phone-resend").length, 1);

    // Submit code -> terminal email_setup_required failure restores start form AND keeps QR fallback
    app.setInput("phone-code-input", "12345");
    app.click('[data-action="phone-submit-code"]');
    await flushMicrotasks();
    assert.equal(app.byId("phone-fallback-qr").hidden, false);
    assert.equal(app.byId("phone-step-start").hidden, false, "start form must be restored on terminal failure");
    assert.equal(app.byId("phone-step-code").hidden, true, "code step must be hidden on terminal failure");

    // Switch to QR then back to phone -> user can start a fresh phone flow cleanly
    app.click('[data-action="switch-to-qr"]');
    app.click('[data-wizard-tab="phone"]');
    assert.equal(app.byId("phone-step-start").hidden, false);
    assert.equal(app.byId("phone-step-code").hidden, true);
    app.setInput("phone-number-input", "+8613800138001");
    app.click('[data-action="phone-start"]');
    await flushMicrotasks();
    assert.equal(phoneStartCount, 2);
    assert.equal(app.byId("phone-step-code").hidden, false);
  } finally {
    app.cleanup();
  }
});

test("M8: editing Bot Token, failed second verify, and late verify response never show stale verified Bot info", async () => {
  let deferredVerify = null;
  const app = await mountApp({
    callInterceptor(name, args, runDefault) {
      if (name === "account-verify-bot" && deferredVerify) {
        const p = deferredVerify.promise;
        deferredVerify = null;
        return p;
      }
      return runDefault();
    },
    execHandler(input) {
      const cmd = input.argv.slice(5);
      if (cmd[0] === "status") return { status: "exited", exitCode: 0, stdout: JSON.stringify(ctlStatusFixture), stderr: "" };
      if (cmd[0] === "account" && cmd[1] === "verify-bot") {
        const { botToken } = JSON.parse(input.stdin);
        if (botToken === "100:TOKEN_A") {
          return {
            status: "exited",
            exitCode: 0,
            stdout: JSON.stringify({
              ok: true,
              bot: { id: 100, username: "bot_a", firstName: "Bot A", canJoinGroups: true, canReadAllGroupMessages: true },
            }),
            stderr: "",
          };
        }
        return {
          status: "exited",
          exitCode: 1,
          stdout: "",
          stderr: JSON.stringify({ code: "auth_failed", message: "invalid bot token B" }),
        };
      }
      return { status: "exited", exitCode: 0, stdout: JSON.stringify({ ok: true }), stderr: "" };
    },
  });
  try {
    app.click('[data-nav="accounts"]');
    app.click('[data-action="toggle-add-wizard"]');

    // Verify Bot A -> shows Bot A
    app.setInput("bot-token-input", "100:TOKEN_A");
    app.click('[data-action="bot-verify"]');
    await flushMicrotasks();
    assert.equal(app.byId("bot-verify-result").hidden, false);
    assert.match(app.byId("bot-verify-result").textContent, /@bot_a/);

    // Edit input to Token B -> stale Bot A immediately disappears
    app.setInput("bot-token-input", "200:TOKEN_B");
    assert.equal(app.byId("bot-verify-result").hidden, true);
    assert.equal(app.byId("bot-verify-result").textContent, "");

    // Verify Token B fails -> Bot A stays cleared, error shows for B
    app.click('[data-action="bot-verify"]');
    await flushMicrotasks();
    assert.equal(app.byId("bot-verify-result").hidden, true);
    assert.equal(app.byId("wizard-error").hidden, false);
    assert.match(app.byId("wizard-error").textContent, /invalid bot token B/);

    // Late in-flight verify for Token C discarded after editing to Token D
    const lateVerify = makeDeferred();
    deferredVerify = lateVerify;
    app.setInput("bot-token-input", "300:TOKEN_C");
    app.click('[data-action="bot-verify"]');
    await flushMicrotasks();
    app.setInput("bot-token-input", "400:TOKEN_D");
    lateVerify.resolve({
      ok: true,
      bot: { id: 300, username: "bot_c", firstName: "Bot C", canJoinGroups: true, canReadAllGroupMessages: false },
    });
    await flushMicrotasks();
    assert.equal(app.byId("bot-verify-result").hidden, true, "stale late verify response must be discarded");
  } finally {
    app.cleanup();
  }
});

test("M6-race: stale in-flight poll rejection or need_password after QR refresh cannot stop or corrupt new session B", async () => {
  let startSeq = 0;
  let deferredPollA = null;
  let deferredStartB = null;
  const app = await mountApp({
    callInterceptor(name, args, runDefault) {
      if (name === "account-auth-qr-poll" && deferredPollA && args.authSessionID === "auth_qr_A") {
        const p = deferredPollA.promise;
        deferredPollA = null;
        return p;
      }
      if (name === "account-auth-qr-start" && deferredStartB) {
        const p = deferredStartB.promise;
        deferredStartB = null;
        return p;
      }
      return runDefault();
    },
    execHandler(input) {
      const cmd = input.argv.slice(5);
      if (cmd[0] === "status") return { status: "exited", exitCode: 0, stdout: JSON.stringify(ctlStatusFixture), stderr: "" };
      if (cmd[0] === "auth" && cmd[1] === "qr" && cmd[2] === "start") {
        startSeq++;
        const id = startSeq === 1 ? "auth_qr_A" : `auth_qr_B${startSeq}`;
        return {
          status: "exited",
          exitCode: 0,
          stdout: JSON.stringify({
            ...ctlAuthQRFixture.pending_scan,
            authSessionID: id,
            qrURI: `tg://login?token=${id}`,
            expiresAt: "2026-12-27T04:25:00Z",
          }),
          stderr: "",
        };
      }
      if (cmd[0] === "auth" && cmd[1] === "qr" && cmd[2] === "poll") {
        const id = cmd[4];
        return {
          status: "exited",
          exitCode: 0,
          stdout: JSON.stringify({
            ...ctlAuthQRFixture.pending_scan,
            authSessionID: id,
            qrURI: `tg://login?token=${id}`,
            expiresAt: "2026-12-27T04:25:00Z",
          }),
          stderr: "",
        };
      }
      if (cmd[0] === "auth" && cmd[1] === "qr" && cmd[2] === "cancel") {
        return { status: "exited", exitCode: 0, stdout: JSON.stringify({ ok: true }), stderr: "" };
      }
      return { status: "exited", exitCode: 0, stdout: JSON.stringify({ ok: true }), stderr: "" };
    },
  });
  try {
    // Path 1: Poll A in-flight -> click Refresh -> B2 starts -> Poll A fails with service_unreachable
    app.click('[data-nav="accounts"]');
    app.click('[data-action="toggle-add-wizard"]');
    app.click('[data-wizard-tab="qr"]');
    app.click('[data-action="qr-start"]');
    await flushMicrotasks();

    const pollA1 = makeDeferred();
    deferredPollA = pollA1;
    await app.clock.advance(2000); // fires in-flight poll for auth_qr_A

    // Click refresh while poll A is still in-flight -> B2 starts immediately
    app.click('[data-action="qr-refresh"]');
    await flushMicrotasks();
    assert.equal(app.clock.activeIntervals().filter(t => t.delay <= 2000).length, 2);

    // Late error from poll A arrives -> MUST NOT stop B2 timers or show stale error
    pollA1.resolve({ ok: false, code: "service_unreachable", error: "old poll A failed" });
    await flushMicrotasks();
    assert.equal(app.byId("wizard-error").hidden, true, "late poll A error must not pollute session B");
    assert.equal(app.clock.activeIntervals().filter(t => t.delay <= 2000).length, 2, "B timers must keep running");
    await app.clock.advance(2000);
    assert.ok(
      app.callHistory.some(c => c.name === "account-auth-qr-poll" && c.args.authSessionID === "auth_qr_B2"),
      "session B must continue polling normally",
    );

    // Path 2: Start fresh A -> Poll A in-flight -> click Refresh with deferred start B -> Poll A resolves need_password BEFORE B starts
    app.click('[data-action="qr-cancel"]');
    await flushMicrotasks();
    startSeq = 0;
    app.click('[data-action="qr-start"]');
    await flushMicrotasks();

    const pollA2 = makeDeferred();
    deferredPollA = pollA2;
    await app.clock.advance(2000);

    const startB = makeDeferred();
    deferredStartB = startB;
    app.click('[data-action="qr-refresh"]');
    await flushMicrotasks();

    // Poll A resolves need_password before B start completes
    pollA2.resolve({ ...ctlAuthQRFixture.need_password, authSessionID: "auth_qr_A", passwordHint: "favorite city" });
    await flushMicrotasks();
    assert.equal(app.byId("wizard-2fa").hidden, true, "stale poll A need_password must not open 2FA during refresh");

    // Now B start resolves pending_scan -> B displays its own QR and polls cleanly
    startB.resolve({
      ...ctlAuthQRFixture.pending_scan,
      authSessionID: "auth_qr_B_fresh",
      qrURI: "tg://login?token=B_FRESH",
      expiresAt: "2026-12-27T04:25:00Z",
    });
    await flushMicrotasks();
    assert.equal(app.byId("wizard-2fa").hidden, true);
    assert.equal(app.byId("qr-active-box").hidden, false);
    assert.equal(app.clock.activeIntervals().filter(t => t.delay <= 2000).length, 2);
  } finally {
    app.cleanup();
  }
});

test("M4-race: late proxy-test failure after edit is discarded; background status backfill clears stale proxy result", async () => {
  let deferredTest = null;
  let currentProxy = structuredClone(ctlProxyFixture.proxy);
  const app = await mountApp({
    callInterceptor(name, args, runDefault) {
      if (name === "proxy-test" && deferredTest) {
        const p = deferredTest.promise;
        deferredTest = null;
        return p;
      }
      return runDefault();
    },
    execHandler(input) {
      const cmd = input.argv.slice(5);
      if (cmd[0] === "status") {
        return { status: "exited", exitCode: 0, stdout: JSON.stringify({ ...ctlStatusFixture, proxy: currentProxy }), stderr: "" };
      }
      if (cmd[0] === "proxy" && cmd[1] === "get") {
        return { status: "exited", exitCode: 0, stdout: JSON.stringify({ ok: true, proxy: currentProxy }), stderr: "" };
      }
      if (cmd[0] === "proxy" && cmd[1] === "test") {
        const payload = JSON.parse(input.stdin);
        if (payload.host === "new.invalid") {
          return { status: "exited", exitCode: 1, stdout: "", stderr: JSON.stringify({ code: "proxy_error", message: "new.invalid refused" }) };
        }
        return { status: "exited", exitCode: 0, stdout: JSON.stringify({ ok: true, reachable: false, error: "timeout" }), stderr: "" };
      }
      return { status: "exited", exitCode: 0, stdout: JSON.stringify({ ok: true }), stderr: "" };
    },
  });
  try {
    app.click('[data-nav="proxy"]');
    await flushMicrotasks();

    // Path 1: Start proxy-test (deferred), edit host to new.invalid, then late error resolves -> must be discarded
    const lateTest = makeDeferred();
    deferredTest = lateTest;
    app.click('[data-action="proxy-test"]');
    await flushMicrotasks();

    app.setInput("proxy-host", "new.invalid");
    assert.equal(app.byId("proxy-test-result").hidden, true);

    lateTest.resolve({ ok: false, code: "service_unreachable", error: "old endpoint unavailable" });
    await flushMicrotasks();
    assert.equal(app.byId("proxy-test-result").hidden, true, "late proxy-test error must not reappear on edited config");
    assert.equal(app.byId("notice").hidden, true, "late proxy-test error must not trigger global notice");

    // Current config's own failure still displays normally
    app.click('[data-action="proxy-test"]');
    await flushMicrotasks();
    assert.equal(app.byId("proxy-test-result").hidden, false);
    assert.equal(app.byId("proxy-test-result").dataset.tone, "danger");
    assert.match(app.byId("proxy-test-result").textContent, /new\.invalid refused/);

    // Path 2: Clean (non-dirty) proxy form gets timeout result, then background status backfills different host -> clears stale result
    app.click('[data-action="proxy-save"]');
    await flushMicrotasks();
    // Test current saved proxy -> timeout
    currentProxy = { ...currentProxy, host: "10.0.0.5" };
    app.emitEvent("plugin.status.changed");
    await flushMicrotasks();
    app.click('[data-action="proxy-test"]');
    await flushMicrotasks();
    assert.equal(app.byId("proxy-test-result").hidden, false);
    assert.match(app.byId("proxy-test-result").textContent, /timeout/);

    // Background status changes host programmatically -> must clear stale timeout result
    currentProxy = { ...currentProxy, host: "10.9.9.9" };
    app.emitEvent("plugin.status.changed");
    await flushMicrotasks();
    assert.equal(app.byId("proxy-host").value, "10.9.9.9");
    assert.equal(app.byId("proxy-test-result").hidden, true, "programmatic proxy backfill must clear stale test result");
  } finally {
    app.cleanup();
  }
});

test("M8-race: late bot-verify failure after token edit or switching to QR tab is silently discarded", async () => {
  let deferredVerify = null;
  const app = await mountApp({
    callInterceptor(name, args, runDefault) {
      if (name === "account-verify-bot" && deferredVerify) {
        const p = deferredVerify.promise;
        deferredVerify = null;
        return p;
      }
      return runDefault();
    },
    execHandler(input) {
      const cmd = input.argv.slice(5);
      if (cmd[0] === "status") return { status: "exited", exitCode: 0, stdout: JSON.stringify(ctlStatusFixture), stderr: "" };
      if (cmd[0] === "account" && cmd[1] === "verify-bot") {
        return {
          status: "exited",
          exitCode: 1,
          stdout: "",
          stderr: JSON.stringify({ code: "auth_failed", message: "token B invalid" }),
        };
      }
      return { status: "exited", exitCode: 0, stdout: JSON.stringify({ ok: true }), stderr: "" };
    },
  });
  try {
    app.click('[data-nav="accounts"]');
    app.click('[data-action="toggle-add-wizard"]');

    // Path 1: Verify Token A -> edit to Token B -> Token A fails -> error must NOT appear for Token B
    const failA1 = makeDeferred();
    deferredVerify = failA1;
    app.setInput("bot-token-input", "100:TOKEN_A");
    app.click('[data-action="bot-verify"]');
    await flushMicrotasks();

    app.setInput("bot-token-input", "200:TOKEN_B");
    failA1.resolve({ ok: false, code: "auth_failed", error: "token A invalid" });
    await flushMicrotasks();
    assert.equal(app.byId("wizard-error").hidden, true, "late verify error for Token A must not pollute Token B");

    // Token B's own verify failure still displays normally
    app.click('[data-action="bot-verify"]');
    await flushMicrotasks();
    assert.equal(app.byId("wizard-error").hidden, false);
    assert.match(app.byId("wizard-error").textContent, /token B invalid/);

    // Path 2: Verify Token A -> switch wizard tab to QR -> Token A fails -> QR tab stays error-free
    const failA2 = makeDeferred();
    deferredVerify = failA2;
    app.setInput("bot-token-input", "100:TOKEN_A");
    app.click('[data-action="bot-verify"]');
    await flushMicrotasks();

    app.click('[data-wizard-tab="qr"]');
    failA2.resolve({ ok: false, code: "auth_failed", error: "token A invalid on qr" });
    await flushMicrotasks();
    assert.equal(app.byId("wizard-error").hidden, true, "late bot-verify error must not pollute QR wizard tab");
  } finally {
    app.cleanup();
  }
});

test("M5: expired phone-resend resets to phone start form with error and shows NO 'resent' toast", async () => {
  const app = await mountApp({
    execHandler(input) {
      const cmd = input.argv.slice(5);
      if (cmd[0] === "status") {
        return { status: "exited", exitCode: 0, stdout: JSON.stringify(ctlStatusFixture), stderr: "" };
      }
      if (cmd[0] === "auth" && cmd[1] === "phone" && cmd[2] === "start") {
        return {
          status: "exited",
          exitCode: 0,
          stdout: JSON.stringify({
            ok: true,
            authSessionID: "auth_phone_exp_1",
            state: "need_code",
            codeType: "app",
            resendAfterSeconds: 0,
          }),
          stderr: "",
        };
      }
      if (cmd[0] === "auth" && cmd[1] === "phone" && cmd[2] === "resend") {
        return {
          status: "exited",
          exitCode: 0,
          stdout: JSON.stringify({
            ok: true,
            authSessionID: "auth_phone_exp_1",
            state: "failed",
            code: "session_expired",
            error: "login session expired; please sign in again",
          }),
          stderr: "",
        };
      }
      return { status: "exited", exitCode: 0, stdout: JSON.stringify({ ok: true }), stderr: "" };
    },
  });
  try {
    app.click('[data-nav="accounts"]');
    app.click('[data-action="toggle-add-wizard"]');
    app.click('[data-wizard-tab="phone"]');
    app.setInput("phone-number-input", "+8613800138000");
    app.click('[data-action="phone-start"]');
    await flushMicrotasks();

    assert.equal(app.byId("phone-step-code").hidden, false);
    assert.equal(app.byId("phone-step-start").hidden, true);

    app.click('[data-action="phone-resend"]');
    await flushMicrotasks();

    // Must reset back to phone start form with concrete error and MUST NOT display "已重新发送登录验证码。" toast!
    assert.equal(app.byId("phone-step-start").hidden, false, "expired resend must reset to phone start step");
    assert.equal(app.byId("phone-step-code").hidden, true, "expired resend must hide code step");
    assert.equal(app.byId("wizard-error").hidden, false, "expired resend must show wizard error");
    assert.match(app.byId("wizard-error").textContent, /expired|失效/);
    const notice = app.byId("notice");
    assert.equal(notice.hidden || (!notice.textContent.includes("已重新发送登录验证码") && !notice.textContent.includes("Verification code resent")), true, "expired resend MUST NOT show resent toast");
  } finally {
    app.cleanup();
  }
});

/* ---------------- P1-1 / P1-2 / P1-8 / P1-9 Walkthrough Fix Tests ---------------- */

test("P1-2 & P1-1 & P1-8 overview: deduplicated host breadcrumb, daemon uptime, hidden redundant start/stop buttons, and clean Chinese phase labels", async () => {
  const services = [
    {
      package: "telegram",
      name: "daemon",
      argv: [],
      desiredState: "running",
      phase: "running",
      restartCount: 0,
      startedAt: "2026-12-27T02:06:00Z", // 2h 14m before fake clock 04:20:00Z
      updatedAt: "2026-12-27T04:19:00Z",
    },
  ];
  const app = await mountApp({
    locale: "zh-Hans",
    services,
    execHandler(input) {
      const cmd = input.argv.slice(5);
      if (cmd[0] === "status") return { status: "exited", exitCode: 0, stdout: JSON.stringify(ctlStatusFixture), stderr: "" };
      if (cmd[0] === "proxy" && cmd[1] === "get") return { status: "exited", exitCode: 0, stdout: JSON.stringify(ctlProxyFixture), stderr: "" };
      if (cmd[0] === "storage" && cmd[1] === "stats") return { status: "exited", exitCode: 0, stdout: JSON.stringify({ ok: true, totalBytes: 0, dbBytes: 0, mediaCacheBytes: 0, accounts: [] }), stderr: "" };
      return { status: "exited", exitCode: 0, stdout: JSON.stringify({ ok: true }), stderr: "" };
    },
  });
  try {
    // Breadcrumb has no redundant "Telegram · " prefix
    assert.deepEqual(app.setHeaderCalls.at(-1), { title: "概览" });
    app.click('[data-nav="accounts"]');
    await flushMicrotasks();
    assert.deepEqual(app.setHeaderCalls.at(-1), { title: "账号管理" });
    app.click('[data-nav="proxy"]');
    await flushMicrotasks();
    assert.deepEqual(app.setHeaderCalls.at(-1), { title: "网络代理" });
    app.click('[data-nav="storage"]');
    await flushMicrotasks();
    assert.deepEqual(app.setHeaderCalls.at(-1), { title: "存储与清理" });
    assert.equal(app.setHeaderCalls.some(c => String(c?.title || "").includes("Telegram ·")), false);

    // Overview daemon uptime, night-aligned emblem/pipeline/Stop+Restart buttons, and collapsible details panel
    app.click('[data-nav="overview"]');
    await flushMicrotasks();
    assert.equal(app.byId("engine-emblem").dataset.on, "1", "running engine lights up emblem");
    assert.equal(app.byId("engine-link-a").dataset.on, "1", "active accounts light up link A");
    assert.equal(app.byId("engine-link-b").dataset.on, "1", "morning connection lights up link B");
    assert.equal(app.byId("sidebar-engine-text").textContent, "引擎运行中");
    assert.equal(app.byId("sidebar-engine-ver").textContent, "v0.1.0-dev");
    assert.equal(app.byId("narrow-engine-label").textContent, "运行中");
    assert.equal(app.byId("daemon-uptime").hidden, false);
    assert.equal(app.byId("daemon-uptime").textContent, "已运行 2h 14m");
    assert.equal(app.byId("btn-daemon-start").hidden, true, "running daemon hides start button");
    assert.equal(app.byId("btn-daemon-stop").hidden, false);
    assert.equal(app.byId("btn-daemon-stop").dataset.variant, "primary");
    assert.equal(app.byId("btn-daemon-restart").hidden, false);
    assert.equal(app.byId("btn-daemon-restart").dataset.variant, "secondary");
    assert.equal(app.byId("daemon-details-panel").hidden, true, "ops KV details must be collapsed by default");
    app.click("#btn-daemon-details");
    assert.equal(app.byId("daemon-details-panel").hidden, false);
    assert.equal(app.byId("btn-daemon-details").getAttribute("aria-expanded"), "true");
    assert.equal(app.byId("kv-phase").textContent, "运行中");
    assert.equal(app.byId("kv-desired").textContent, "保持运行");
    app.click("#btn-daemon-details");
    assert.equal(app.byId("daemon-details-panel").hidden, true);
    assert.equal(app.byId("btn-daemon-details").getAttribute("aria-expanded"), "false");

    // Sub-minute uptime displays "<1m"
    services[0].startedAt = "2026-12-27T04:19:40Z";
    app.emitEvent("plugin.status.changed");
    await flushMicrotasks();
    assert.equal(app.byId("daemon-uptime").textContent, "已运行 <1m");

    // Stopped daemon dims emblem & pipeline links, hides stop & restart buttons, shows start button
    services[0].phase = "stopped";
    services[0].desiredState = "stopped";
    app.emitEvent("plugin.status.changed");
    await flushMicrotasks();
    assert.equal(app.byId("engine-emblem").dataset.on, "0");
    assert.equal(app.byId("engine-link-a").dataset.on, "0");
    assert.equal(app.byId("engine-link-b").dataset.on, "0");
    assert.equal(app.byId("sidebar-engine-text").textContent, "引擎已停止");
    assert.equal(app.byId("narrow-engine-label").textContent, "已停止");
    assert.equal(app.byId("btn-daemon-start").hidden, false);
    assert.equal(app.byId("btn-daemon-stop").hidden, true, "stopped daemon hides stop button");
    assert.equal(app.byId("btn-daemon-restart").hidden, true, "stopped daemon hides restart button");
    assert.equal(app.byId("daemon-uptime").hidden, true);
    assert.equal(app.byId("kv-phase").textContent, "已停止");
    assert.equal(app.byId("kv-desired").textContent, "已停止");
  } finally {
    app.cleanup();
  }
});

test("P1-1 & P1-8 accounts, storage bar, overview summary cards (no Doctor UI), and tab notice cleanup", async () => {
  const stoppedAccount = {
    ...ctlStatusFixture.accounts[1],
    connectionState: "stopped",
    enabled: false,
  };
  const customStatus = {
    ...ctlStatusFixture,
    accounts: [ctlStatusFixture.accounts[0], stoppedAccount],
  };
  const app = await mountApp({
    locale: "zh-Hans",
    services: [
      {
        package: "telegram",
        name: "daemon",
        argv: [],
        desiredState: "running",
        phase: "running",
        restartCount: 0,
        startedAt: "2026-12-27T02:06:00Z",
        updatedAt: "2026-12-27T04:19:00Z",
      },
    ],
    execHandler(input) {
      const cmd = input.argv.slice(5);
      if (cmd[0] === "status") return { status: "exited", exitCode: 0, stdout: JSON.stringify(customStatus), stderr: "" };
      if (cmd[0] === "account" && cmd[1] === "reconnect") return { status: "exited", exitCode: 0, stdout: JSON.stringify({ ok: true }), stderr: "" };
      if (cmd[0] === "proxy" && cmd[1] === "get") return { status: "exited", exitCode: 0, stdout: JSON.stringify(ctlProxyFixture), stderr: "" };
      if (cmd[0] === "storage" && cmd[1] === "stats") {
        return {
          status: "exited",
          exitCode: 0,
          stdout: JSON.stringify({
            ok: true,
            totalBytes: 700000000,
            dbBytes: 58271488,
            mediaCacheBytes: 654311424,
            accounts: [
              { accountID: "bot:7123456", dbBytes: 1048576, mediaBytes: 12582912 },
              { accountID: "user:987654321", dbBytes: 57222912, mediaBytes: 641728512 },
            ],
          }),
          stderr: "",
        };
      }
      return { status: "exited", exitCode: 0, stdout: JSON.stringify({ ok: true }), stderr: "" };
    },
  });
  try {
    // Overview auto-fetches storage-stats and renders storage, accounts pulse, proxy summary, and 0 Doctor UI
    assert.equal(app.doc.querySelector('[data-action="run-doctor"]'), null, "Doctor UI must not exist anywhere in the view");
    assert.equal(app.byId("overview-storage-total").textContent, "668 MB");
    assert.match(app.byId("overview-storage-breakdown").textContent, /数据库 55\.6 MB · 媒体 624 MB/);
    assert.equal(app.byId("overview-storage-bar").children.length, 2, "storage bar renders db and media segments");

    assert.match(app.byId("overview-accounts-summary").textContent, /共 2 个账号 · 1 个在线 · 1 个已停止/);
    const pulsePills = app.byId("overview-accounts-pulse").children;
    assert.equal(pulsePills.length, 2);
    assert.equal(pulsePills[0].dataset.tone, "success");
    assert.equal(pulsePills[1].dataset.tone, "off");
    assert.match(app.byId("overview-accounts-rows").textContent, /个人号.*1 已停止/);
    assert.match(app.byId("overview-accounts-rows").textContent, /Bot.*1 在线/);

    const proxyOverview = app.byId("overview-proxy-rows").textContent;
    assert.match(proxyOverview, /SOCKS5/);
    assert.match(proxyOverview, /127\.0\.0\.1:1080/);
    assert.match(proxyOverview, /已保存密码/);

    app.click('[data-nav="accounts"]');
    await flushMicrotasks();

    // Open Channel buttons use secondary variant; low-frequency actions live inside <details data-more-menu>
    const openBtns = app.doc.querySelectorAll('button[data-action="open-channel"]');
    assert.equal(openBtns.length, 2);
    for (const btn of openBtns) {
      assert.equal(btn.dataset.variant, "secondary", "Open Channel must use secondary variant");
    }
    const moreMenus = app.doc.querySelectorAll("details[data-more-menu]");
    assert.equal(moreMenus.length, 2);
    assert.ok(moreMenus[1].querySelector('button[data-op="reconnect"]'));
    assert.ok(moreMenus[1].querySelector('button[data-op="reset"]'));
    assert.ok(moreMenus[1].querySelector('button[data-op="logout"]'));
    assert.ok(moreMenus[1].querySelector('button[data-op="remove"]'));

    // Reconnect triggers Chinese action label in notice (never raw "reconnect")
    const reconnectBtn = moreMenus[0].querySelector('button[data-op="reconnect"]');
    reconnectBtn.click();
    await flushMicrotasks();
    assert.equal(app.byId("notice").hidden, false);
    assert.match(app.byId("notice").textContent, /重新连接/);
    assert.equal(app.byId("notice").textContent.includes("reconnect"), false);

    // Inline remove confirmation bar with --purge works from inside more menu
    const removeBtn = app.doc.querySelector('details[data-more-menu="bot:7123456"]').querySelector('button[data-op="remove"]');
    removeBtn.click();
    await flushMicrotasks();
    assert.ok(app.byId("purge-bot:7123456"), "purge checkbox should render in confirmation bar");

    // Switching tabs clears and hides stale notice
    app.click('[data-nav="storage"]');
    await flushMicrotasks();
    assert.equal(app.byId("notice").hidden, true, "switching tab must hide previous notice");
    assert.equal(app.byId("notice").textContent, "");

    // Storage page renders dual-segment bar + readable displayName + secondary ID (no artificial 2.0 GB quota cap, no Doctor block)
    assert.equal(app.byId("storage-bar").children.length, 2);
    const storageList = app.byId("storage-accounts-list");
    assert.equal(storageList.textContent.includes(ctlStatusFixture.accounts[0].displayName), true);
    assert.match(storageList.textContent, /bot:7123456/);
    assert.match(storageList.textContent, /Alice Chen \(@alice_chen\)/);
    assert.match(storageList.textContent, /媒体缓存 12\.0 MB/);
    assert.match(storageList.textContent, /媒体缓存 612 MB/);
    assert.equal(/2\.0 GB/.test(storageList.textContent), false, "unlimited local cache must not show a 2.0 GB cap");
    assert.equal(storageList.querySelectorAll('div[role="progressbar"]').length, 0);
    assert.equal(app.byId("panel-storage").querySelector('[data-action="run-doctor"]'), null, "Doctor must not live in Storage panel");
  } finally {
    app.cleanup();
  }
});

test("P1-9 add wizard: collapsed API credentials, structured Bot verify card with Privacy Mode warning, QR 1-2-3 steps, and phone change-number + delivery channels", async () => {
  const app = await mountApp({
    locale: "zh-Hans",
    execHandler(input) {
      const cmd = input.argv.slice(5);
      if (cmd[0] === "status") return { status: "exited", exitCode: 0, stdout: JSON.stringify(ctlStatusFixture), stderr: "" };
      if (cmd[0] === "account" && cmd[1] === "verify-bot") {
        const { botToken } = JSON.parse(input.stdin);
        if (botToken === "1:PRIVACY_ON") {
          return {
            status: "exited",
            exitCode: 0,
            stdout: JSON.stringify({
              ok: true,
              bot: { id: 7123456, username: "ops_bot", firstName: "Ops Bot", canJoinGroups: true, canReadAllGroupMessages: false },
            }),
            stderr: "",
          };
        }
        return {
          status: "exited",
          exitCode: 0,
          stdout: JSON.stringify({
            ok: true,
            bot: { id: 7123457, username: "open_bot", firstName: "Open Bot", canJoinGroups: false, canReadAllGroupMessages: true },
          }),
          stderr: "",
        };
      }
      if (cmd[0] === "auth" && cmd[1] === "phone" && cmd[2] === "start") {
        return {
          status: "exited",
          exitCode: 0,
          stdout: JSON.stringify({
            ok: true,
            authSessionID: "auth_phone_change_1",
            state: "need_code",
            codeType: "email",
            resendAfterSeconds: 60,
          }),
          stderr: "",
        };
      }
      if (cmd[0] === "auth" && cmd[1] === "qr" && cmd[2] === "cancel") {
        return { status: "exited", exitCode: 0, stdout: JSON.stringify({ ok: true }), stderr: "" };
      }
      return { status: "exited", exitCode: 0, stdout: JSON.stringify({ ok: true }), stderr: "" };
    },
  });
  try {
    app.click('[data-nav="accounts"]');
    app.click('[data-action="toggle-add-wizard"]');

    // API ID / API Hash and Import Session are intentionally NOT exposed in Admin UI
    assert.equal(app.doc.querySelectorAll("details[data-advanced-credentials]").length, 0);
    assert.equal(app.doc.querySelector('[data-wizard-tab="import"]'), null);
    assert.equal(app.byId("wizard-import"), null);

    // Bot verify with Privacy Mode ON -> canJoinGroups=是 + separate warning callout
    app.setInput("bot-token-input", "1:PRIVACY_ON");
    app.click('[data-action="bot-verify"]');
    await flushMicrotasks();
    const verifyBox = app.byId("bot-verify-result");
    assert.equal(verifyBox.hidden, false);
    assert.match(verifyBox.textContent, /Ops Bot/);
    assert.match(verifyBox.textContent, /@ops_bot/);
    assert.match(verifyBox.textContent, /可加入群组/);
    assert.match(verifyBox.textContent, /是/);
    assert.match(verifyBox.textContent, /Privacy Mode/);
    assert.match(verifyBox.textContent, /开启/);
    const warnCallout = verifyBox.querySelector('div[data-tone="warning"]');
    assert.ok(warnCallout, "Privacy Mode enabled must render separate warning callout");

    // Bot verify with Privacy Mode OFF & canJoinGroups=false -> no warning callout
    app.setInput("bot-token-input", "2:PRIVACY_OFF");
    app.click('[data-action="bot-verify"]');
    await flushMicrotasks();
    assert.match(verifyBox.textContent, /否/);
    assert.match(verifyBox.textContent, /关闭/);
    assert.equal(verifyBox.querySelector('div[data-tone="warning"]'), null, "Privacy Mode disabled should not show warning callout");

    // QR active area contains 1-2-3 steps
    const qrSteps = app.byId("qr-active-box").querySelectorAll("li");
    assert.equal(qrSteps.length, 3);
    assert.match(qrSteps[0].textContent, /打开手机 Telegram/);
    assert.match(qrSteps[1].textContent, /设置 › 设备 › 关联桌面设备/);
    assert.match(qrSteps[2].textContent, /扫描上方二维码/);

    // Phone code step shows masked phone, delivery channels, and change-number returns to start form
    app.click('[data-wizard-tab="phone"]');
    app.setInput("phone-number-input", "+8613800138000");
    app.click('[data-action="phone-start"]');
    await flushMicrotasks();

    assert.equal(app.byId("phone-step-code").hidden, false);
    assert.equal(app.byId("phone-masked-display").textContent, "+86138••••8000");
    assert.equal(app.byId("phone-masked-display").textContent.includes("13800138000"), false);
    const channelBox = app.byId("phone-code-channel");
    assert.match(channelBox.textContent, /Telegram App 内消息/);
    assert.match(channelBox.textContent, /短信 SMS/);
    assert.match(channelBox.textContent, /语音电话/);
    assert.match(channelBox.textContent, /邮箱验证码/);
    assert.equal(channelBox.querySelector('div[data-channel="email"]').dataset.active, "true");
    assert.equal(channelBox.querySelector('div[data-channel="sms"]').dataset.active, "false");

    // Click "更换手机号" -> cancels flow and returns to start form with input focused
    app.click('[data-action="phone-change-number"]');
    await flushMicrotasks();
    assert.equal(app.byId("phone-step-start").hidden, false);
    assert.equal(app.byId("phone-step-code").hidden, true);
    assert.equal(app.byId("phone-number-input").focused, true);
    assert.ok(
      app.callHistory.some(c => c.name === "account-auth-qr-cancel" && c.args.authSessionID === "auth_phone_change_1"),
      "changing phone number must cancel active auth session",
    );
  } finally {
    app.cleanup();
  }
});

test("system proxy mode renders detected effective proxy and hides manual fields", async () => {
  let lastProxyTestStdin = null;
  const app = await mountApp({
    locale: "zh-Hans",
    execHandler(input) {
      const cmd = input.argv.slice(5);
      if (cmd[0] === "status") {
        return {
          status: "exited",
          exitCode: 0,
          stdout: JSON.stringify({
            ...ctlStatusFixture,
            proxy: {
              mode: "system",
              hasPassword: false,
              hasSecret: false,
              effective: "http://127.0.0.1:6152 · socks5://127.0.0.1:6153",
            },
          }),
          stderr: "",
        };
      }
      if (cmd[0] === "proxy" && cmd[1] === "test") {
        lastProxyTestStdin = JSON.parse(input.stdin);
        return { status: "exited", exitCode: 0, stdout: JSON.stringify({ ok: true, reachable: true, latencyMs: 42 }), stderr: "" };
      }
      if (cmd[0] === "proxy" && cmd[1] === "set") {
        const req = JSON.parse(input.stdin);
        return {
          status: "exited",
          exitCode: 0,
          stdout: JSON.stringify({
            ok: true,
            proxy: {
              mode: req.mode,
              hasPassword: false,
              hasSecret: false,
              effective: req.mode === "system" ? "http://127.0.0.1:6152 · socks5://127.0.0.1:6153" : undefined,
            },
          }),
          stderr: "",
        };
      }
      return { status: "exited", exitCode: 0, stdout: JSON.stringify({ ok: true }), stderr: "" };
    },
  });

  try {
    await flushMicrotasks();
    app.click('[data-nav="proxy"]');
    await flushMicrotasks();
    assert.equal(app.byId("proxy-mode").value, "system");
    assert.equal(app.byId("proxy-endpoint-fields").hidden, true);
    assert.equal(app.byId("proxy-auth-fields").hidden, true);
    assert.equal(app.byId("proxy-secret-field").hidden, true);
    assert.equal(app.byId("proxy-system-note").hidden, false);
    assert.match(app.byId("proxy-system-note").textContent, /http:\/\/127\.0\.0\.1:6152 · socks5:\/\/127\.0\.0\.1:6153/);

    app.click('[data-action="proxy-test"]');
    await flushMicrotasks();
    assert.deepEqual(lastProxyTestStdin, { mode: "system" });
    assert.match(app.byId("proxy-test-result").textContent, /42 ms/);
  } finally {
    app.cleanup();
  }
});

test("i18n: defaults to English, live-switches on morning.onContext, translates error codes, and wires one-click outdated engine update", async () => {
  let currentVersion = "0.0.1";
  const services = [
    {
      package: "telegram",
      name: "daemon",
      argv: [],
      desiredState: "running",
      phase: "running",
      restartCount: 0,
      startedAt: "2026-12-27T02:06:00Z",
      updatedAt: "2026-12-27T04:19:00Z",
    },
  ];
  const app = await mountApp({
    services,
    callInterceptor(name, args, runDefault) {
      if (name === "status") {
        return {
          ...ctlStatusFixture,
          installed: true,
          version: currentVersion,
          minEngineVersion: "0.0.2",
          service: services[0],
        };
      }
      return runDefault();
    },
    execHandler(input) {
      const cmd = input.argv.slice(5);
      if (cmd[0] === "update" && cmd[1] === "apply") {
        currentVersion = "0.0.2";
        return {
          status: "exited",
          exitCode: 0,
          stdout: JSON.stringify({
            ok: true,
            previousVersion: "0.0.1",
            version: "0.0.2",
            binaryPath: "/home/u/.morning/bin/telegram-engine",
            updated: true,
            restartRequired: true,
          }),
          stderr: "",
        };
      }
      return { status: "exited", exitCode: 0, stdout: JSON.stringify({ ok: true }), stderr: "" };
    },
  });

  try {
    // 1. Default locale is English
    assert.equal(app.doc.documentElement.lang, "en");
    assert.deepEqual(app.setHeaderCalls.at(-1), { title: "Overview" });
    assert.equal(app.byId("daemon-phase-label").textContent, "Running");
    assert.equal(app.byId("daemon-uptime").textContent, "Up 2h 14m");
    assert.equal(app.byId("engine-min-version-warn").hidden, false);
    assert.match(app.byId("engine-min-version-text").textContent, /0\.0\.1.*0\.0\.2/);
    assert.equal(app.byId("btn-engine-min-update").textContent, "Update Engine");
    assert.equal(app.byId("btn-engine-apply").hidden, false, "Version card shows Update Engine when below minEngineVersion");

    // 2. Live switch to zh-Hans via morning.onContext updates static & dynamic labels + html[lang] + header
    app.setContext({ locale: "zh-Hans" });
    await flushMicrotasks();
    assert.equal(app.doc.documentElement.lang, "zh-Hans");
    assert.deepEqual(app.setHeaderCalls.at(-1), { title: "概览" });
    assert.equal(app.byId("daemon-phase-label").textContent, "运行中");
    assert.equal(app.byId("daemon-uptime").textContent, "已运行 2h 14m");
    assert.equal(app.byId("btn-engine-min-update").textContent, "更新引擎");
    assert.equal(app.byId("btn-engine-apply").textContent, "更新引擎");
    assert.match(app.byId("engine-min-version-text").textContent, /低于插件最低要求/);
    assert.equal(app.byId("sidebar-engine-text").textContent, "引擎运行中");
    assert.match(app.byId("overview-accounts-summary").textContent, /共 2 个账号/);
    assert.match(app.byId("overview-proxy-rows").textContent, /代理模式/);

    // 3. Clicking the outdated warning's one-click update button applies engine update and clears warning
    app.click("#btn-engine-min-update");
    await flushMicrotasks();
    assert.ok(
      app.callHistory.some(c => c.name === "engine-update" && c.args.action === "apply"),
      "outdated banner button must call engine-update apply",
    );
    assert.equal(app.byId("engine-min-version-warn").hidden, true, "warning hides once engine meets minEngineVersion");
    assert.equal(app.byId("btn-engine-apply").hidden, true, "Version card hides Update Engine once up to date");
    assert.match(app.byId("notice").textContent, /0\.0\.2/);

    // 4. Error code translation works in both zh-Hans and en
    app.click('[data-nav="accounts"]');
    app.click('[data-action="toggle-add-wizard"]');
    app.click('[data-action="bot-verify"]');
    await flushMicrotasks();
    assert.equal(app.byId("wizard-error").hidden, false);
    assert.match(app.byId("wizard-error").textContent, /请输入有效的 Bot Token/);

    // Switch back to English via morning.onContext -> existing wizard error re-renders immediately WITHOUT a second click
    app.setContext({ locale: "en" });
    await flushMicrotasks();
    assert.equal(app.doc.documentElement.lang, "en");
    assert.deepEqual(app.setHeaderCalls.at(-1), { title: "Accounts" });
    assert.equal(app.byId("wizard-error").hidden, false);
    assert.match(app.byId("wizard-error").textContent, /Please enter a valid Bot Token/);

    // Phone empty triggers phone_required localized in English
    app.click('[data-wizard-tab="phone"]');
    app.click('[data-action="phone-start"]');
    await flushMicrotasks();
    assert.match(app.byId("wizard-error").textContent, /international phone number/i);
  } finally {
    app.cleanup();
  }
});

test("M4: live locale switch re-renders visible wizard error, Bot verify card, and proxy test result immediately without re-clicking", async () => {
  let verifyBotCalls = 0;
  let proxyTestCalls = 0;
  const app = await mountApp({
    locale: "en",
    execHandler(input) {
      const cmd = input.argv.slice(5);
      if (cmd[0] === "status") {
        return {
          status: "exited",
          exitCode: 0,
          stdout: JSON.stringify({ ...ctlStatusFixture, proxy: { mode: "direct", hasPassword: false, hasSecret: false } }),
          stderr: "",
        };
      }
      if (cmd[0] === "account" && cmd[1] === "verify-bot") {
        verifyBotCalls++;
        return {
          status: "exited",
          exitCode: 0,
          stdout: JSON.stringify({
            ok: true,
            bot: {
              id: 777001,
              username: "ops_verify_bot",
              firstName: "Ops Verify Bot",
              canJoinGroups: true,
              canReadAllGroupMessages: false,
            },
          }),
          stderr: "",
        };
      }
      if (cmd[0] === "proxy" && cmd[1] === "get") {
        return {
          status: "exited",
          exitCode: 0,
          stdout: JSON.stringify({ ok: true, proxy: { mode: "direct", hasPassword: false, hasSecret: false } }),
          stderr: "",
        };
      }
      if (cmd[0] === "proxy" && cmd[1] === "test") {
        proxyTestCalls++;
        return {
          status: "exited",
          exitCode: 0,
          stdout: JSON.stringify({ ok: true, reachable: true, latencyMs: 27 }),
          stderr: "",
        };
      }
      return { status: "exited", exitCode: 0, stdout: JSON.stringify({ ok: true }), stderr: "" };
    },
  });

  try {
    // 1. Wizard error in en -> switch to zh-Hans without clicking again
    app.click('[data-nav="accounts"]');
    app.click('[data-action="toggle-add-wizard"]');
    app.click('[data-action="bot-verify"]');
    await flushMicrotasks();
    assert.equal(app.byId("wizard-error").hidden, false);
    assert.equal(app.byId("wizard-error").textContent, "Please enter a valid Bot Token.");

    app.setContext({ locale: "zh-Hans" });
    await flushMicrotasks();
    assert.equal(app.doc.documentElement.lang, "zh-Hans");
    assert.equal(app.byId("wizard-error").hidden, false);
    assert.equal(app.byId("wizard-error").textContent, "请输入有效的 Bot Token。");
    assert.equal(verifyBotCalls, 0);

    // 2. Bot verify card in zh-Hans -> switch to en without re-verifying (preserves input & result)
    app.setInput("bot-token-input", "777001:TEST_TOKEN_LIVE_LOCALE");
    app.click('[data-action="bot-verify"]');
    await flushMicrotasks();
    assert.equal(verifyBotCalls, 1);
    const verifyBox = app.byId("bot-verify-result");
    assert.equal(verifyBox.hidden, false);
    assert.match(verifyBox.textContent, /Token 有效/);
    assert.match(verifyBox.textContent, /可加入群组/);
    assert.match(verifyBox.textContent, /开启/);
    assert.match(verifyBox.textContent, /Privacy Mode 已开启/);

    app.setContext({ locale: "en" });
    await flushMicrotasks();
    assert.equal(verifyBotCalls, 1, "locale switch must not re-invoke account-verify-bot");
    assert.equal(app.byId("bot-token-input").value, "777001:TEST_TOKEN_LIVE_LOCALE");
    assert.equal(verifyBox.hidden, false);
    assert.match(verifyBox.textContent, /Valid Token/);
    assert.match(verifyBox.textContent, /Can Join Groups/);
    assert.match(verifyBox.textContent, /Yes/);
    assert.match(verifyBox.textContent, /Enabled/);
    assert.match(verifyBox.textContent, /Privacy Mode is enabled/);
    assert.doesNotMatch(verifyBox.textContent, /Token 有效|可加入群组|开启/);

    // 3. Proxy connection test result in en -> switch to zh-Hans without re-testing
    app.click('[data-nav="proxy"]');
    await flushMicrotasks();
    app.click('[data-action="proxy-test"]');
    await flushMicrotasks();
    assert.equal(proxyTestCalls, 1);
    const proxyResult = app.byId("proxy-test-result");
    assert.equal(proxyResult.hidden, false);
    assert.equal(proxyResult.textContent, "Connection test passed · 27 ms");

    app.setContext({ locale: "zh-Hans" });
    await flushMicrotasks();
    assert.equal(proxyTestCalls, 1, "locale switch must not re-invoke proxy-test");
    assert.equal(proxyResult.hidden, false);
    assert.equal(proxyResult.dataset.tone, "success");
    assert.equal(proxyResult.textContent, "连通测试通过 · 延迟 27 ms");

    // 4. Proxy local validation failure in en -> switch to zh-Hans before notice expires:
    //    both #proxy-test-result and #notice must immediately reflect zh-Hans without re-testing
    app.setContext({ locale: "en" });
    await flushMicrotasks();
    app.setSelect("proxy-mode", "socks5");
    app.setInput("proxy-host", "");
    app.click('[data-action="proxy-test"]');
    await flushMicrotasks();
    assert.equal(proxyTestCalls, 1, "local proxy validation failure must not call backend");
    const notice = app.byId("notice");
    assert.equal(proxyResult.hidden, false);
    assert.equal(proxyResult.textContent, "Connection test failed: Invalid proxy mode, host, or port.");
    assert.equal(notice.hidden, false);
    assert.equal(notice.textContent, "Invalid proxy mode, host, or port.");

    app.setContext({ locale: "zh-Hans" });
    await flushMicrotasks();
    assert.equal(proxyTestCalls, 1);
    assert.equal(proxyResult.hidden, false);
    assert.equal(proxyResult.textContent, "连通测试失败：代理模式、主机或端口无效。");
    assert.equal(notice.hidden, false);
    assert.equal(notice.textContent, "代理模式、主机或端口无效。");
  } finally {
    app.cleanup();
  }
});

test("M5: localized auth error codes cover too_many_attempts (code & 2FA terminal states) and classifier codes in zh-Hans and en", async () => {
  let codeAttempt = 0;
  let twoFAAttempt = 0;
  let phoneStartMode = "normal";
  const app = await mountApp({
    locale: "zh-Hans",
    execHandler(input) {
      const cmd = input.argv.slice(5);
      if (cmd[0] === "status") {
        return { status: "exited", exitCode: 0, stdout: JSON.stringify(ctlStatusFixture), stderr: "" };
      }
      if (cmd[0] === "auth" && cmd[1] === "phone" && cmd[2] === "start") {
        if (phoneStartMode === "phone_invalid") {
          return {
            status: "exited",
            exitCode: 0,
            stdout: JSON.stringify({ ok: true, authSessionID: "auth_p_inv", state: "failed", code: "phone_invalid", error: "PHONE_NUMBER_INVALID" }),
            stderr: "",
          };
        }
        if (phoneStartMode === "phone_banned") {
          return {
            status: "exited",
            exitCode: 0,
            stdout: JSON.stringify({ ok: true, authSessionID: "auth_p_ban", state: "failed", code: "phone_banned", error: "PHONE_NUMBER_BANNED" }),
            stderr: "",
          };
        }
        if (phoneStartMode === "flood_wait") {
          return {
            status: "exited",
            exitCode: 0,
            stdout: JSON.stringify({ ok: true, authSessionID: "auth_p_fw", state: "failed", code: "flood_wait", error: "FLOOD_WAIT_30" }),
            stderr: "",
          };
        }
        if (phoneStartMode === "2fa") {
          return {
            status: "exited",
            exitCode: 0,
            stdout: JSON.stringify({ ok: true, authSessionID: "auth_2fa_1", state: "need_password", passwordHint: "pet" }),
            stderr: "",
          };
        }
        return {
          status: "exited",
          exitCode: 0,
          stdout: JSON.stringify({ ok: true, authSessionID: "auth_code_5", state: "need_code", codeType: "app", resendAfterSeconds: 0 }),
          stderr: "",
        };
      }
      if (cmd[0] === "auth" && cmd[1] === "phone" && cmd[2] === "resend") {
        return {
          status: "exited",
          exitCode: 0,
          stdout: JSON.stringify({ ok: true, authSessionID: "auth_code_5", state: "need_code", codeType: "app", code: "resend_not_ready", error: "cannot resend yet" }),
          stderr: "",
        };
      }
      if (cmd[0] === "auth" && cmd[1] === "phone" && cmd[2] === "code") {
        codeAttempt++;
        if (codeAttempt === 5) {
          return {
            status: "exited",
            exitCode: 0,
            stdout: JSON.stringify({
              ok: true,
              authSessionID: "auth_code_5",
              state: "failed",
              code: "too_many_attempts",
              error: "too many invalid verification code attempts",
            }),
            stderr: "",
          };
        }
        if (codeAttempt === 6) {
          return {
            status: "exited",
            exitCode: 0,
            stdout: JSON.stringify({
              ok: true,
              authSessionID: "auth_code_5",
              state: "failed",
              code: "code_expired",
              error: "verification code expired",
            }),
            stderr: "",
          };
        }
        return {
          status: "exited",
          exitCode: 0,
          stdout: JSON.stringify({
            ok: true,
            authSessionID: "auth_code_5",
            state: "need_code",
            codeType: "app",
            code: "code_invalid",
            error: "verification code is invalid",
          }),
          stderr: "",
        };
      }
      if (cmd[0] === "auth" && cmd[1] === "2fa") {
        twoFAAttempt++;
        if (twoFAAttempt >= 2) {
          return {
            status: "exited",
            exitCode: 0,
            stdout: JSON.stringify({
              ok: true,
              authSessionID: "auth_2fa_1",
              state: "failed",
              code: "too_many_attempts",
              error: "too many invalid two-factor password attempts",
            }),
            stderr: "",
          };
        }
        return {
          status: "exited",
          exitCode: 0,
          stdout: JSON.stringify({
            ok: true,
            authSessionID: "auth_2fa_1",
            state: "need_password",
            code: "password_invalid",
            error: "incorrect two-factor password",
          }),
          stderr: "",
        };
      }
      return { status: "exited", exitCode: 0, stdout: JSON.stringify({ ok: true }), stderr: "" };
    },
  });

  try {
    app.click('[data-nav="accounts"]');
    app.click('[data-action="toggle-add-wizard"]');
    app.click('[data-wizard-tab="phone"]');
    app.setInput("phone-number-input", "+12025550100");
    app.click('[data-action="phone-start"]');
    await flushMicrotasks();

    // Resend not ready localized in zh-Hans
    app.click('[data-action="phone-resend"]');
    await flushMicrotasks();
    assert.match(app.byId("wizard-error").textContent, /暂不可重新发送验证码/);
    assert.doesNotMatch(app.byId("wizard-error").textContent, /cannot resend/i);

    // 4 invalid code attempts -> code_invalid in zh-Hans; 5th -> terminal too_many_attempts in zh-Hans (never raw English)
    for (let i = 1; i <= 4; i++) {
      app.setInput("phone-code-input", `0000${i}`);
      app.click('[data-action="phone-submit-code"]');
      await flushMicrotasks();
      assert.equal(app.byId("wizard-error").textContent, "验证码错误，请核对后重试。");
    }
    app.setInput("phone-code-input", "00005");
    app.click('[data-action="phone-submit-code"]');
    await flushMicrotasks();
    assert.equal(app.byId("wizard-error").hidden, false);
    assert.match(app.byId("wizard-error").textContent, /连续错误次数过多/);
    assert.doesNotMatch(app.byId("wizard-error").textContent, /too many invalid verification code attempts/i);

    // Live locale switch updates terminal too_many_attempts message to English too
    app.setContext({ locale: "en" });
    await flushMicrotasks();
    assert.match(app.byId("wizard-error").textContent, /Too many failed attempts/i);
    app.setContext({ locale: "zh-Hans" });
    await flushMicrotasks();

    // 6th code attempt via a fresh flow -> code_expired localized in zh-Hans
    app.click('[data-action="phone-start"]');
    await flushMicrotasks();
    app.setInput("phone-code-input", "99999");
    app.click('[data-action="phone-submit-code"]');
    await flushMicrotasks();
    assert.match(app.byId("wizard-error").textContent, /验证码已过期/);
    assert.doesNotMatch(app.byId("wizard-error").textContent, /verification code expired/i);

    // 2FA terminal too_many_attempts localized in zh-Hans
    phoneStartMode = "2fa";
    app.click('[data-action="phone-start"]');
    await flushMicrotasks();
    app.setInput("twofa-password-input", "wrong1");
    app.click('[data-action="submit-2fa"]');
    await flushMicrotasks();
    assert.equal(app.byId("wizard-error").textContent, "两步验证密码错误，请重新输入。");
    app.setInput("twofa-password-input", "wrong2");
    app.click('[data-action="submit-2fa"]');
    await flushMicrotasks();
    assert.match(app.byId("wizard-error").textContent, /连续错误次数过多/);
    assert.doesNotMatch(app.byId("wizard-error").textContent, /two-factor password attempts/i);

    // phone_invalid, phone_banned, flood_wait localized in zh-Hans
    for (const [mode, re] of [
      ["phone_invalid", /手机号格式无效/],
      ["phone_banned", /已被 Telegram 封禁/],
      ["flood_wait", /限流/],
    ]) {
      phoneStartMode = mode;
      app.click('[data-action="phone-start"]');
      await flushMicrotasks();
      assert.match(app.byId("wizard-error").textContent, re);
      assert.doesNotMatch(app.byId("wizard-error").textContent, /PHONE_NUMBER_|FLOOD_WAIT/i);
    }
  } finally {
    app.cleanup();
  }
});

test("night-aligned layout: minimal onboarding with target preview, 4-tab sidebar with engine footer, and overview dashboard", async () => {
  let installed = false;
  const app = await mountApp({
    locale: "en",
    callInterceptor(name, args, runDefault) {
      if (name === "engine-install" && args?.checkOnly === true) {
        return { ok: true, installed: false, checkOnly: true, version: "0.0.1", platform: "darwin/arm64" };
      }
      return runDefault();
    },
    execHandler(input) {
      if (!installed) {
        return { status: "exited", exitCode: 127, stdout: "", stderr: "" };
      }
      const cmd = input.argv.slice(5);
      if (cmd[0] === "status") return { status: "exited", exitCode: 0, stdout: JSON.stringify(ctlStatusFixture), stderr: "" };
      if (cmd[0] === "storage" && cmd[1] === "stats") {
        return {
          status: "exited",
          exitCode: 0,
          stdout: JSON.stringify({ ok: true, totalBytes: 134217728, dbBytes: 12582912, mediaCacheBytes: 121634816, accounts: [] }),
          stderr: "",
        };
      }
      return { status: "exited", exitCode: 0, stdout: JSON.stringify({ ok: true }), stderr: "" };
    },
  });
  try {
    // Onboarding view: minimal card with target version strip, Install + Re-check, and collapsed Manual Installation <details>
    assert.equal(app.byId("onboarding-view").hidden, false);
    assert.equal(app.byId("workspace-view").hidden, true);
    assert.equal(app.byId("btn-engine-install").textContent, "Install");
    assert.equal(app.byId("install-preview").hidden, false);
    assert.equal(app.byId("install-preview-text").textContent, "telegram-engine v0.0.1 · darwin/arm64");
    const manualDetails = app.byId("manual-install-details");
    assert.ok(manualDetails, "manual installation details element must exist");
    assert.equal(manualDetails.hasAttribute("open"), false, "manual installation details must be collapsed by default");

    // Live locale switch on onboarding view
    app.setContext({ locale: "zh-Hans" });
    await flushMicrotasks();
    assert.equal(app.byId("install-title").textContent, "安装 Telegram 引擎");
    assert.equal(app.byId("btn-engine-install").textContent, "安装");
    assert.match(manualDetails.textContent, /手动安装/);

    // Once installed, workspace renders 4-item sidebar with bottom engine-foot and overview cards
    installed = true;
    app.click('[data-action="recheck-install"]');
    await flushMicrotasks();
    assert.equal(app.byId("onboarding-view").hidden, true);
    assert.equal(app.byId("workspace-view").hidden, false);

    const navItems = app.byId("sidebar-nav").querySelectorAll("button[data-nav]");
    assert.deepEqual(
      navItems.map(n => n.dataset.nav),
      ["overview", "accounts", "proxy", "storage"],
    );
    assert.equal(app.byId("sidebar-engine-foot").dataset.nav, "overview");
    assert.equal(app.byId("sidebar-engine-ver").textContent, "v0.1.0-dev");
    assert.equal(app.byId("nav-accounts-count").hidden, false);
    assert.equal(app.byId("nav-accounts-count").textContent, "2");
    assert.equal(app.byId("nav-accounts-dot").hidden, false);
    assert.equal(app.byId("nav-accounts-dot").dataset.tone, "warning", "flood_wait account surfaces warning dot");
    assert.equal(app.byId("accounts-summary-badge").hidden, false);
    assert.equal(app.byId("accounts-summary-badge").textContent, "2 个账号 · 1 个在线");
    assert.equal(app.byId("overview-storage-total").textContent, "128 MB");

    // Clicking sidebar engine-foot from another tab returns to overview
    app.click('[data-nav="proxy"]');
    await flushMicrotasks();
    assert.equal(app.byId("panel-proxy").hidden, false);
    app.click("#sidebar-engine-foot");
    await flushMicrotasks();
    assert.equal(app.byId("panel-overview").hidden, false);

    app.setContext({ locale: "en" });
    await flushMicrotasks();
    assert.equal(app.byId("accounts-summary-badge").textContent, "2 accounts · 1 online");
    assert.equal(app.byId("sidebar-engine-text").textContent, "Engine Stopped");
    assert.match(app.byId("overview-storage-breakdown").textContent, /Database 12\.0 MB · Media 116 MB/);
  } finally {
    app.cleanup();
  }
});
