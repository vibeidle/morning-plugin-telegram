import assert from "node:assert/strict";
import fs from "node:fs";
import path from "node:path";
import test from "node:test";
import { fileURLToPath } from "node:url";

import * as server from "./server.js";
import { DAEMON_SERVICE_NAME, resolveAndExec } from "./common.js";

const __dirname = path.dirname(fileURLToPath(import.meta.url));
const pluginRoot = path.resolve(__dirname, "..");
const repoRoot = path.resolve(pluginRoot, "..");
const contractDir = path.join(repoRoot, "testdata", "contract");

function loadJSON(filePath) {
  return JSON.parse(fs.readFileSync(filePath, "utf8"));
}

const manifest = loadJSON(path.join(pluginRoot, "plugin.json"));
const ctlStatusFixture = loadJSON(path.join(contractDir, "ctl_status.json"));
const ctlAuthQRFixture = loadJSON(path.join(contractDir, "ctl_auth_qr.json"));
const ctlAuthPhoneFixture = loadJSON(path.join(contractDir, "ctl_auth_phone.json"));
const ctlProxyFixture = loadJSON(path.join(contractDir, "ctl_proxy.json"));

const FROZEN_MORNING_TOKENS = new Set([
  "background",
  "foreground",
  "muted",
  "muted-foreground",
  "faint",
  "card",
  "card-foreground",
  "popover",
  "popover-foreground",
  "border",
  "border-subtle",
  "input",
  "ring",
  "hover",
  "active",
  "selected",
  "primary",
  "primary-foreground",
  "primary-soft",
  "destructive",
  "destructive-foreground",
  "destructive-soft",
  "success",
  "success-soft",
  "warning",
  "warning-soft",
  "scrim",
  "mark",
  "shadow-popover",
  "shadow-dialog",
  "radius-control",
  "radius-card",
  "radius-dialog",
]);

const SENSITIVE_HANDLERS = [
  "account-verify-bot",
  "account-add-bot",
  "account-auth-qr-start",
  "account-auth-phone-start",
  "account-auth-phone-code",
  "account-auth-2fa",
  "proxy-set",
  "proxy-test",
];

function createMockHost({ execHandler, services = [], context } = {}) {
  const startCalls = [];
  const startServiceCalls = [];
  const stopServiceCalls = [];
  const viewPosts = [];
  const logCalls = [];
  let jobSeq = 0;
  let currentServices = services.map(s => ({ ...s }));

  const host = {
    ...(context ? { context } : {}),
    log(...args) {
      logCalls.push(args);
    },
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
        if (typeof execHandler === "function") {
          return execHandler(rec.input, rec);
        }
        return { status: "exited", exitCode: 0, stdout: JSON.stringify({ ok: true }), stderr: "" };
      },
      listServices() {
        return currentServices.map(s => ({ ...s }));
      },
      startService(input) {
        startServiceCalls.push(input);
        const now = "2026-12-27T04:00:00Z";
        const svc = {
          package: "telegram",
          name: input.name,
          argv: input.argv,
          desiredState: "running",
          phase: "running",
          restartCount: 0,
          startedAt: now,
          updatedAt: now,
        };
        currentServices = currentServices.filter(s => s.name !== input.name);
        currentServices.push(svc);
        return { ...svc };
      },
      stopService(input) {
        stopServiceCalls.push(input);
        const now = "2026-12-27T04:01:00Z";
        const existing = currentServices.find(s => s.name === input.name);
        const svc = {
          package: "telegram",
          name: input.name,
          argv: existing?.argv || [],
          desiredState: "stopped",
          phase: "stopped",
          restartCount: existing?.restartCount || 0,
          updatedAt: now,
        };
        currentServices = currentServices.filter(s => s.name !== input.name);
        currentServices.push(svc);
        return { ...svc };
      },
    },
  };

  return { host, startCalls, startServiceCalls, stopServiceCalls, viewPosts, logCalls };
}

function withMockHost(opts, fn) {
  const mock = createMockHost(opts);
  const prev = globalThis.morning;
  globalThis.morning = mock.host;
  try {
    return fn(mock);
  } finally {
    if (prev === undefined) delete globalThis.morning;
    else globalThis.morning = prev;
  }
}

test("manifest metadata, UI declarations, M1 readOnly=false, and redactInput=true rules", () => {
  assert.equal(manifest.name, "telegram");
  assert.equal(manifest.version, "0.0.1");
  assert.deepEqual(manifest.engines, { morning: ">=0.0.4" });
  assert.equal(manifest.title, "Telegram");
  assert.deepEqual(manifest.titles, { en: "Telegram", "zh-Hans": "Telegram" });
  assert.equal(typeof manifest.description, "string");
  assert.equal(typeof manifest.descriptions?.en, "string");
  assert.equal(typeof manifest.descriptions?.["zh-Hans"], "string");
  assert.equal(manifest.homepage, "https://github.com/vibeidle/morning-plugin-telegram");
  assert.equal(manifest.repository, "https://github.com/vibeidle/morning-plugin-telegram");
  const expectedTelegramIcon = {
    viewBox: "0 0 24 24",
    mode: "fill",
    path: "M11.944 0A12 12 0 0 0 0 12a12 12 0 0 0 12 12 12 12 0 0 0 12-12A12 12 0 0 0 12 0a12 12 0 0 0-.056 0zm4.962 7.224c.1-.002.321.023.465.14a.506.506 0 0 1 .171.325c.016.093.036.306.02.472-.18 1.898-.962 6.502-1.36 8.627-.168.9-.499 1.201-.82 1.23-.696.065-1.225-.46-1.9-.902-1.056-.693-1.653-1.124-2.678-1.8-1.185-.78-.417-1.21.258-1.91.177-.184 3.247-2.977 3.307-3.23.007-.032.014-.15-.056-.212s-.174-.041-.249-.024c-.106.024-1.793 1.14-5.061 3.345-.48.33-.913.49-1.302.48-.428-.008-1.252-.241-1.865-.44-.752-.245-1.349-.374-1.297-.789.027-.216.325-.437.893-.663 3.498-1.524 5.83-2.529 6.998-3.014 3.332-1.386 4.025-1.627 4.476-1.635z",
  };
  assert.deepEqual(manifest.icon, expectedTelegramIcon);
  assert.equal(manifest.visibility, "admin");
  assert.deepEqual(manifest.permissions, ["exec"]);
  assert.deepEqual(manifest.docs, ["README.md"]);

  assert.equal(fs.existsSync(path.join(pluginRoot, "README.md")), true);
  assert.equal(fs.existsSync(path.join(pluginRoot, "README.zh-CN.md")), true);
  assert.equal(fs.existsSync(path.join(pluginRoot, "CHANGELOG.md")), true);

  assert.equal(manifest.ui.pages.length, 1);
  assert.deepEqual(manifest.ui.pages[0], {
    id: "main",
    entry: "view/index.html",
    assets: ["view/app.js", "view/style.css"],
    title: "Telegram",
    titles: { en: "Telegram", "zh-Hans": "Telegram" },
    icon: expectedTelegramIcon,
    keepAlive: true,
  });

  assert.deepEqual(manifest.ui.actions, [
    {
      id: "manage-telegram",
      placement: "channel.header",
      channelTypes: ["telegram"],
      title: "Manage Telegram",
      titles: {
        en: "Manage Telegram",
        "zh-Hans": "管理 Telegram",
        "zh-CN": "管理 Telegram",
      },
      icon: expectedTelegramIcon,
      open: "main",
    },
  ]);

  const readmeEn = fs.readFileSync(path.join(pluginRoot, "README.md"), "utf8");
  const readmeZh = fs.readFileSync(path.join(pluginRoot, "README.zh-CN.md"), "utf8");
  for (const [label, doc] of [
    ["plugin/README.md", readmeEn],
    ["plugin/README.zh-CN.md", readmeZh],
  ]) {
    assert.equal(/\bMorning\b/.test(doc), false, `${label} must use lowercase morning`);
    assert.equal(
      /morning\.exec\.startService|MORNING_PLUGIN_DATA_DIR|redactStdin|scutil|ctl CLI/i.test(doc),
      false,
      `${label} should remain user-facing without internal ops/dev jargon`,
    );
  }

  assert.equal(manifest.ui.server.entry, "functions/server.js");

  const declaredHandlers = Object.keys(manifest.ui.server.handlers).sort();
  const exportedHandlers = Object.keys(server).sort();
  assert.deepEqual(exportedHandlers, declaredHandlers);
  assert.equal(declaredHandlers.length, 20);

  // M1 iron law: every exec-calling handler must declare readOnly: false
  for (const name of declaredHandlers) {
    const meta = manifest.ui.server.handlers[name];
    assert.equal(meta.readOnly, false, `handler ${name} must declare readOnly: false`);
  }

  // Sensitive handlers must declare redactInput: true
  for (const name of SENSITIVE_HANDLERS) {
    assert.equal(
      manifest.ui.server.handlers[name]?.redactInput,
      true,
      `sensitive handler ${name} must declare redactInput: true`,
    );
  }

  // server.js must not use export *
  const serverSource = fs.readFileSync(path.join(__dirname, "server.js"), "utf8");
  assert.equal(/\bexport\s*\*/.test(serverSource), false, "functions/server.js must not use export *");

  // style.css stays compact (<= 350 lines) and view never delegates QR rendering to external services
  const styleCss = fs.readFileSync(path.join(pluginRoot, "view", "style.css"), "utf8");
  const styleLines = styleCss.split(/\r?\n/).length;
  assert.ok(styleLines <= 350, `plugin/view/style.css has ${styleLines} lines, want <= 350`);

  const appJs = fs.readFileSync(path.join(pluginRoot, "view", "app.js"), "utf8");
  assert.equal(
    /api\.qrserver\.com|chart\.googleapis\.com|quickchart\.io/i.test(appJs),
    false,
    "QR codes must be rendered locally offline, never via external QR APIs",
  );
});

test("view/style.css respects <=350 lines, 33 frozen --morning-* tokens, no :root, no light-dark(, no hardcoded colors", () => {
  const cssPath = path.join(pluginRoot, "view", "style.css");
  const css = fs.readFileSync(cssPath, "utf8");
  const lines = css.split(/\r?\n/);
  assert.ok(lines.length <= 350, `view/style.css has ${lines.length} lines, max 350`);
  assert.equal(/:root\b/.test(css), false, "view/style.css must not override :root");
  assert.equal(/light-dark\s*\(/.test(css), false, "view/style.css must not hardcode light-dark(");
  assert.equal(/#[0-9a-fA-F]{3,8}\b/.test(css), false, "view/style.css must not contain hardcoded hex colors");
  assert.equal(/\brgba?\s*\(/.test(css), false, "view/style.css must not contain hardcoded rgb/rgba colors");

  const tokenRe = /--morning-([a-z0-9-]+)/g;
  const unknown = [];
  for (const match of css.matchAll(tokenRe)) {
    if (!FROZEN_MORNING_TOKENS.has(match[1])) {
      unknown.push(`--morning-${match[1]}`);
    }
  }
  assert.deepEqual(unknown, [], `non-frozen tokens found: ${unknown.join(", ")}`);
});

test("view/app.js uses offline QR SVG rendering, channel openPage, night-aligned layout, and never fabricates PID or Doctor UI", () => {
  const appJS = fs.readFileSync(path.join(pluginRoot, "view", "app.js"), "utf8");
  const indexHTML = fs.readFileSync(path.join(pluginRoot, "view", "index.html"), "utf8");
  const urls = appJS.match(/https?:\/\/[^\s"'`<>]+/gi) || [];
  const externalUrls = urls.filter(u => u !== "http://www.w3.org/2000/svg");
  assert.deepEqual(externalUrls, [], `view/app.js must not call external HTTP URLs: ${externalUrls.join(", ")}`);
  assert.match(appJS, /function encodeQRMatrix\(/);
  assert.match(appJS, /function buildQRSvgElement\(/);
  assert.match(appJS, /window\.morning\.ui\.openPage\(`channel:\$\{chID\}`\)/);
  assert.equal(/\bPID\b/.test(indexHTML), false, "view/index.html must not fabricate PID field");
  assert.match(indexHTML, /<html lang="en">/);
  assert.match(indexHTML, /\$MORNING_HOME\/bin\/telegram-engine/);
  assert.match(indexHTML, /<mk-split-pane\b/);
  assert.match(indexHTML, /<h2 class="page-title" data-i18n="daemon\.cardTitle">Telegram Engine<\/h2>/);
  assert.equal(/class="sidebar-brand"/.test(indexHTML), false, "sidebar must not duplicate host header with .sidebar-brand");
  assert.equal(/class="nav-group-title"/.test(indexHTML), false, "sidebar must not include noisy group titles");
  assert.match(indexHTML, /id="sidebar-engine-foot"/);
  assert.match(indexHTML, /id="narrow-engine-badge"/);
  assert.match(indexHTML, /class="path"/);
  assert.match(indexHTML, /id="overview-storage-card"/);
  assert.match(indexHTML, /id="overview-accounts-card"/);
  assert.match(indexHTML, /id="overview-proxy-card"/);
  assert.match(indexHTML, /id="storage-bar"/);
  assert.match(indexHTML, /<details id="manual-install-details"/);
  assert.match(indexHTML, /<div id="daemon-details-panel" class="engine-details-body" hidden>/);
  assert.equal(/run-doctor|doctor-checks-list|doctor-error/.test(indexHTML), false, "Doctor UI must be removed from view/index.html");
  assert.equal(/run-doctor|DOCTOR_CHECK_LABELS/.test(appJS), false, "Doctor UI must be removed from view/app.js");
  assert.equal(/telegram-engine daemon/.test(indexHTML), false, "daemon heading should be localized");
  assert.equal((indexHTML.match(/<details class="advanced-credentials"/g) || []).length, 0, "API credentials must not be exposed in Admin UI");
  assert.equal(/wizard-import|import-session/.test(indexHTML), false, "Import Session must not be exposed in Admin UI");
  assert.match(indexHTML, /class="qr-steps"/);
  assert.match(indexHTML, /data-action="phone-change-number"/);
  assert.match(appJS, /ACCOUNT_ACTION_LABELS/);
  assert.match(appJS, /ERROR_CODE_MESSAGES/);
  assert.equal(/Telegram · /.test(appJS), false, "syncHostHeader must not duplicate Telegram prefix");
});

test("status handler aligns with testdata/contract/ctl_status.json and PR #0b listServices fields", () => {
  withMockHost(
    {
      services: [
        {
          package: "telegram",
          name: DAEMON_SERVICE_NAME,
          argv: ["/bin/sh", "-c", resolveAndExec, "telegram-engine", "daemon"],
          desiredState: "running",
          phase: "running",
          restartCount: 1,
          startedAt: "2026-12-27T04:00:00Z",
          updatedAt: "2026-12-27T04:05:00Z",
          digestMismatch: false,
          pid: 99999, // extraneous field must be stripped
          env: { SECRET: "never-echo" },
        },
      ],
      execHandler(input) {
        assert.deepEqual(input.argv.slice(3), ["telegram-engine", "ctl", "status", "--json"]);
        assert.equal(input.argv.includes("--data-dir"), false);
        return {
          status: "exited",
          exitCode: 0,
          stdout: JSON.stringify(ctlStatusFixture),
          stderr: "",
        };
      },
    },
    () => {
      const res = server.status();
      assert.equal(res.ok, true);
      assert.equal(res.installed, true);
      assert.equal(res.version, ctlStatusFixture.version);
      assert.equal(res.daemonReachable, true);
      assert.equal(res.morningConnected, true);
      assert.equal(res.accounts.length, 2);
      assert.equal(res.accounts[0].accountType, "bot");
      assert.equal(res.accounts[1].accountType, "user");
      assert.equal(res.accounts[1].mediaCacheBytes, 641728512);
      assert.equal(res.accounts[1].mediaQuotaBytes, 0);
      assert.deepEqual(res.proxy, ctlStatusFixture.proxy);

      // Verify PR #0b managed service projection has no pid or env
      assert.equal(res.service.name, "daemon");
      assert.equal(res.service.phase, "running");
      assert.equal(res.service.restartCount, 1);
      assert.equal("pid" in res.service, false);
      assert.equal("env" in res.service, false);
    },
  );
});

test("status maps exit 127 and failed_to_start to not_installed without crashing", () => {
  for (const sim of [
    { status: "exited", exitCode: 127, stdout: "", stderr: "" },
    { status: "failed_to_start", exitCode: undefined, stdout: "", stderr: "exec failed" },
  ]) {
    withMockHost(
      {
        execHandler: () => sim,
      },
      () => {
        const res = server.status();
        assert.equal(res.ok, true);
        assert.equal(res.installed, false);
        assert.equal(res.code, "not_installed");
        assert.equal(res.service, null);
      },
    );
  }
});

test("status surfaces structured stderr JSON error on non-zero exit (service_unreachable)", () => {
  withMockHost(
    {
      execHandler: () => ({
        status: "exited",
        exitCode: 1,
        stdout: "",
        stderr: JSON.stringify({
          code: "service_unreachable",
          message: "daemon.lock is held but control.sock is unreachable",
          hint: "restart daemon",
        }),
      }),
    },
    () => {
      const res = server.status();
      assert.equal(res.ok, false);
      assert.equal(res.installed, true);
      assert.equal(res.code, "service_unreachable");
      assert.equal(res.hint, "restart daemon");
    },
  );
});

test("daemon-control uses exact PR #0b startService/stopService signatures and posts status.changed", () => {
  withMockHost({}, mock => {
    const started = server["daemon-control"]({ action: "start" });
    assert.equal(started.ok, true);
    assert.equal(mock.startServiceCalls.length, 1);
    assert.deepEqual(Object.keys(mock.startServiceCalls[0]).sort(), ["argv", "name"]);
    assert.equal(mock.startServiceCalls[0].name, "daemon");
    assert.deepEqual(mock.startServiceCalls[0].argv, ["/bin/sh", "-c", resolveAndExec, "telegram-engine", "daemon"]);
    assert.equal("restartPolicy" in mock.startServiceCalls[0], false);
    assert.equal("redactEnv" in mock.startServiceCalls[0], false);
    assert.equal(mock.startServiceCalls[0].argv.includes("--data-dir"), false);

    const stopped = server["daemon-control"]({ action: "stop" });
    assert.equal(stopped.ok, true);
    assert.equal(mock.stopServiceCalls.length, 1);
    assert.deepEqual(mock.stopServiceCalls[0], { name: "daemon" });
    assert.equal("remove" in mock.stopServiceCalls[0], false);

    const restarted = server["daemon-control"]({ action: "restart" });
    assert.equal(restarted.ok, true);
    assert.equal(mock.stopServiceCalls.length, 2);
    assert.equal(mock.startServiceCalls.length, 2);

    assert.equal(mock.viewPosts.length, 3);
    assert.equal(mock.viewPosts[0].event, "status.changed");
  });
});

test("all 9 sensitive handlers redactStdin=true, pass JSON over stdin, and leak 0 secrets into argv/logs", () => {
  const cases = [
    {
      name: "account-verify-bot",
      input: { botToken: "999888:SECRET_BOT_TOKEN_VERIFY" },
      secrets: ["999888:SECRET_BOT_TOKEN_VERIFY"],
      expectCmd: ["account", "verify-bot", "--stdin", "--json"],
      stdout: { ok: true, bot: { id: 999888, username: "demo_bot", firstName: "Demo", canJoinGroups: true, canReadAllGroupMessages: false } },
    },
    {
      name: "account-add-bot",
      input: { botToken: "999888:SECRET_BOT_TOKEN_ADD", label: "Ops Bot" },
      secrets: ["999888:SECRET_BOT_TOKEN_ADD"],
      expectCmd: ["account", "add-bot", "--stdin", "--json"],
      stdout: { ok: true, account: ctlStatusFixture.accounts[0] },
    },
    {
      name: "account-auth-qr-start",
      input: { label: "Alice", apiID: 123456, apiHash: "SECRET_QR_API_HASH_XYZ" },
      secrets: ["SECRET_QR_API_HASH_XYZ"],
      expectCmd: ["auth", "qr", "start", "--stdin", "--json"],
      stdout: ctlAuthQRFixture.pending_scan,
    },
    {
      name: "account-auth-phone-start",
      input: { phone: "+8613900001234", label: "Alice", apiID: 123456, apiHash: "SECRET_PHONE_API_HASH" },
      secrets: ["+8613900001234", "SECRET_PHONE_API_HASH"],
      expectCmd: ["auth", "phone", "start", "--stdin", "--json"],
      stdout: ctlAuthPhoneFixture.need_code_email,
    },
    {
      name: "account-auth-phone-code",
      input: { authSessionID: "auth_phone_02", code: "543219" },
      secrets: ["543219"],
      expectCmd: ["auth", "phone", "code", "--id", "auth_phone_02", "--stdin", "--json"],
      stdout: ctlAuthPhoneFixture.need_password,
    },
    {
      name: "account-auth-2fa",
      input: { authSessionID: "auth_phone_02", password: "SUPER_SECRET_2FA_PASSWORD!" },
      secrets: ["SUPER_SECRET_2FA_PASSWORD!"],
      expectCmd: ["auth", "2fa", "--id", "auth_phone_02", "--stdin", "--json"],
      stdout: ctlAuthPhoneFixture.authorized,
    },
    {
      name: "proxy-set",
      input: { mode: "socks5", host: "127.0.0.1", port: 1080, username: "proxyuser", password: "SECRET_PROXY_PASSWORD_99" },
      secrets: ["SECRET_PROXY_PASSWORD_99"],
      expectCmd: ["proxy", "set", "--stdin", "--json"],
      stdout: ctlProxyFixture,
    },
    {
      name: "proxy-test",
      input: { mode: "mtproxy", host: "proxy.local", port: 443, secret: "SECRET_MTPROXY_HEX_CAFEBABE", useSavedSecret: false },
      secrets: ["SECRET_MTPROXY_HEX_CAFEBABE"],
      expectCmd: ["proxy", "test", "--stdin", "--json"],
      stdout: { ok: true, reachable: true, latencyMs: 42 },
    },
  ];

  for (const tc of cases) {
    withMockHost(
      {
        execHandler: () => ({
          status: "exited",
          exitCode: 0,
          stdout: JSON.stringify(tc.stdout),
          stderr: "",
        }),
      },
      mock => {
        const res = server[tc.name](tc.input);
        assert.equal(res.ok, true, `${tc.name} should return ok: true`);
        assert.equal(mock.startCalls.length, 1, `${tc.name} should invoke morning.exec.start once`);
        const callInput = mock.startCalls[0].input;
        assert.equal(callInput.redactStdin, true, `${tc.name} must set redactStdin: true`);
        assert.deepEqual(callInput.argv.slice(5), tc.expectCmd, `${tc.name} argv mismatch`);
        assert.equal(callInput.argv.includes("--data-dir"), false);

        const argvSerialized = JSON.stringify(callInput.argv);
        const logsSerialized = JSON.stringify(mock.logCalls);
        const parsedStdin = JSON.parse(callInput.stdin);
        assert.equal(typeof parsedStdin, "object");

        for (const secret of tc.secrets) {
          assert.equal(argvSerialized.includes(secret), false, `${tc.name} leaked secret into argv`);
          assert.equal(logsSerialized.includes(secret), false, `${tc.name} leaked secret into logs`);
          assert.equal(callInput.stdin.includes(secret), true, `${tc.name} must pass secret via stdin JSON`);
        }
      },
    );
  }
});

test("QR flow handles expired refresh, need_password, password_invalid retry, and authorized view notification", () => {
  const responses = [
    ctlAuthQRFixture.pending_scan,
    { ok: true, authSessionID: "auth_qr_01", state: "expired" },
    { ...ctlAuthQRFixture.pending_scan, authSessionID: "auth_qr_02", qrURI: "tg://login?token=REFRESHED_TOKEN" },
    { ...ctlAuthQRFixture.need_password, authSessionID: "auth_qr_02" },
    { ...ctlAuthQRFixture.password_invalid, authSessionID: "auth_qr_02" },
    { ...ctlAuthQRFixture.authorized, authSessionID: "auth_qr_02" },
  ];
  let idx = 0;

  withMockHost(
    {
      execHandler: () => ({
        status: "exited",
        exitCode: 0,
        stdout: JSON.stringify(responses[idx++]),
        stderr: "",
      }),
    },
    mock => {
      const s1 = server["account-auth-qr-start"]({});
      assert.equal(s1.state, "pending_scan");
      assert.equal(s1.qrURI, ctlAuthQRFixture.pending_scan.qrURI);

      const p1 = server["account-auth-qr-poll"]({ authSessionID: s1.authSessionID });
      assert.equal(p1.state, "expired");

      const s2 = server["account-auth-qr-start"]({});
      assert.equal(s2.authSessionID, "auth_qr_02");

      const p2 = server["account-auth-qr-poll"]({ authSessionID: s2.authSessionID });
      assert.equal(p2.state, "need_password");
      assert.equal(p2.passwordHint, "favorite city");

      const bad2fa = server["account-auth-2fa"]({ authSessionID: s2.authSessionID, password: "wrong-password" });
      assert.equal(bad2fa.ok, true);
      assert.equal(bad2fa.state, "need_password");
      assert.equal(bad2fa.code, "password_invalid");
      assert.equal(mock.viewPosts.length, 0);

      const ok2fa = server["account-auth-2fa"]({ authSessionID: s2.authSessionID, password: "correct-password" });
      assert.equal(ok2fa.state, "authorized");
      assert.equal(ok2fa.account.id, "user:987654321");
      assert.equal(mock.viewPosts.length, 1);
      assert.equal(mock.viewPosts[0].payload.action, "account-auth-2fa-authorized");
    },
  );
});

test("phone login handles email codeType, code_invalid retry, resend, cancel, and email_setup_required failure", () => {
  const responses = [
    ctlAuthPhoneFixture.need_code_email,
    ctlAuthPhoneFixture.code_invalid,
    { ok: true, authSessionID: "auth_phone_02", state: "need_code", codeType: "email", resendAfterSeconds: 60 },
    { ok: true },
    ctlAuthPhoneFixture.failed,
  ];
  let idx = 0;

  withMockHost(
    {
      execHandler: () => ({
        status: "exited",
        exitCode: 0,
        stdout: JSON.stringify(responses[idx++]),
        stderr: "",
      }),
    },
    mock => {
      const started = server["account-auth-phone-start"]({ phone: "+8613800001111" });
      assert.equal(started.state, "need_code");
      assert.equal(started.codeType, "email");

      const wrongCode = server["account-auth-phone-code"]({ authSessionID: started.authSessionID, code: "00000" });
      assert.equal(wrongCode.ok, true);
      assert.equal(wrongCode.state, "need_code");
      assert.equal(wrongCode.code, "code_invalid");

      const resent = server["account-auth-phone-resend"]({ authSessionID: started.authSessionID });
      assert.equal(resent.resendAfterSeconds, 60);

      const cancelled = server["account-auth-qr-cancel"]({ authSessionID: started.authSessionID });
      assert.equal(cancelled.ok, true);

      const failed = server["account-auth-phone-start"]({ phone: "+8613800002222" });
      assert.equal(failed.state, "failed");
      assert.equal(failed.code, "email_setup_required");
      assert.equal(mock.startCalls.length, 5);
    },
  );
});

test("account-control, proxy-get, storage-stats, storage-clean, and doctor forward exact ctl flags", () => {
  withMockHost(
    {
      execHandler(input) {
        const cmd = input.argv.slice(5);
        if (cmd[0] === "proxy" && cmd[1] === "get") {
          return { status: "exited", exitCode: 0, stdout: JSON.stringify(ctlProxyFixture), stderr: "" };
        }
        if (cmd[0] === "storage" && cmd[1] === "stats") {
          return {
            status: "exited",
            exitCode: 0,
            stdout: JSON.stringify({
              ok: true,
              totalBytes: 700000000,
              dbBytes: 58271488,
              mediaCacheBytes: 641728512,
              accounts: [{ accountID: "user:987654321", dbBytes: 58271488, mediaBytes: 641728512 }],
            }),
            stderr: "",
          };
        }
        if (cmd[0] === "storage" && cmd[1] === "clean") {
          return { status: "exited", exitCode: 0, stdout: JSON.stringify({ ok: true, freedBytes: 1048576, removedFiles: 3 }), stderr: "" };
        }
        if (cmd[0] === "doctor") {
          return {
            status: "exited",
            exitCode: 0,
            stdout: JSON.stringify({ ok: true, overall: "ready", checks: [{ id: "socket_path", status: "ready", summary: "ok" }] }),
            stderr: "",
          };
        }
        return { status: "exited", exitCode: 0, stdout: JSON.stringify({ ok: true }), stderr: "" };
      },
    },
    mock => {
      // reset without force must fail locally before spawning
      const badReset = server["account-control"]({ id: "bot:7123456", action: "reset" });
      assert.equal(badReset.ok, false);
      assert.equal(badReset.code, "invalid_argument");
      assert.equal(mock.startCalls.length, 0);

      // reset with force: true
      const okReset = server["account-control"]({ id: "bot:7123456", action: "reset", force: true });
      assert.equal(okReset.ok, true);
      assert.deepEqual(mock.startCalls.at(-1).input.argv.slice(5), ["account", "reset", "--id", "bot:7123456", "--force", "--json"]);

      // remove with purge: true
      const okRemove = server["account-control"]({ id: "bot:7123456", action: "remove", purge: true });
      assert.equal(okRemove.ok, true);
      assert.deepEqual(mock.startCalls.at(-1).input.argv.slice(5), ["account", "remove", "--id", "bot:7123456", "--purge", "--json"]);

      // proxy-get matches contract fixture
      const pGet = server["proxy-get"]();
      assert.deepEqual(pGet, ctlProxyFixture);

      // proxy-test passes useSavedSecret when requested
      const pTest = server["proxy-test"]({ mode: "socks5", host: "127.0.0.1", port: 1080, useSavedSecret: true });
      assert.equal(pTest.ok, true);
      assert.deepEqual(JSON.parse(mock.startCalls.at(-1).input.stdin), {
        mode: "socks5",
        host: "127.0.0.1",
        port: 1080,
        useSavedSecret: true,
      });

      // storage-stats with account filter
      const stStats = server["storage-stats"]({ account: "user:987654321" });
      assert.equal(stStats.ok, true);
      assert.deepEqual(mock.startCalls.at(-1).input.argv.slice(5), ["storage", "stats", "--account", "user:987654321", "--json"]);

      // storage-clean with olderThanDays and account
      const stClean = server["storage-clean"]({ target: "media_cache", olderThanDays: 7, account: "user:987654321" });
      assert.equal(stClean.ok, true);
      assert.equal(stClean.freedBytes, 1048576);
      assert.deepEqual(mock.startCalls.at(-1).input.argv.slice(5), [
        "storage",
        "clean",
        "--target",
        "media_cache",
        "--older-than-days",
        "7",
        "--account",
        "user:987654321",
        "--json",
      ]);

      // doctor
      const doc = server.doctor();
      assert.equal(doc.overall, "ready");
      assert.deepEqual(mock.startCalls.at(-1).input.argv.slice(5), ["doctor", "--json"]);
    },
  );
});

test("engine-install and engine-update check/apply restart running managed service", () => {
  withMockHost(
    {
      services: [
        {
          package: "telegram",
          name: DAEMON_SERVICE_NAME,
          argv: ["/bin/sh", "-c", resolveAndExec, "telegram-engine", "daemon"],
          desiredState: "running",
          phase: "running",
          restartCount: 0,
          updatedAt: "2026-12-27T10:00:00Z",
        },
      ],
      execHandler(input) {
        if (input.argv[0] === "/bin/bash") {
          return {
            status: "exited",
            exitCode: 0,
            stdout: JSON.stringify({ ok: true, installed: true, version: "0.0.1", platform: "darwin/arm64" }),
            stderr: "",
          };
        }
        const cmd = input.argv.slice(5);
        if (cmd[0] === "update" && cmd[1] === "check") {
          return {
            status: "exited",
            exitCode: 0,
            stdout: JSON.stringify({ ok: true, currentVersion: "0.0.1", latestVersion: "0.0.2", updateAvailable: true }),
            stderr: "",
          };
        }
        if (cmd[0] === "update" && cmd[1] === "apply") {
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
    },
    (mock) => {
      const inst = server["engine-install"]({});
      assert.equal(inst.ok, true);
      assert.equal(inst.version, "0.0.1");
      assert.equal(mock.startCalls.at(-1).input.argv[0], "/bin/bash");

      const chk = server["engine-update"]({ action: "check" });
      assert.equal(chk.updateAvailable, true);
      assert.equal(chk.latestVersion, "0.0.2");
      assert.deepEqual(mock.startCalls.at(-1).input.argv.slice(5), ["update", "check", "--json"]);

      const applied = server["engine-update"]({ action: "apply" });
      assert.equal(applied.ok, true);
      assert.equal(applied.updated, true);
      assert.equal(applied.restarted, true);
      assert.equal(mock.stopServiceCalls.length, 1);
      assert.equal(mock.startServiceCalls.length, 1);
      assert.equal(mock.viewPosts.at(-1).event, "status.changed");
    },
  );
});

test("Windows host uses direct telegram-engine.exe candidates without /bin/sh and hardened PowerShell installer", () => {
  withMockHost(
    {
      context: { os: "windows", arch: "amd64", homeDir: "C:\\Users\\Alice" },
      execHandler(input) {
        assert.notEqual(input.argv[0], "/bin/sh", "Windows host must never invoke /bin/sh");
        assert.notEqual(input.argv[0], "/bin/bash", "Windows host must never invoke /bin/bash");
        if (input.argv[0] === "powershell.exe") {
          assert.equal(input.argv.includes("-NonInteractive"), true);
          return {
            status: "exited",
            exitCode: 0,
            stdout: JSON.stringify({ ok: true, installed: true, version: "0.0.1", platform: "windows/amd64" }),
            stderr: "",
          };
        }
        // Simulate first candidate missing, falling back to PATH candidate
        if (input.argv[0] === "C:\\Users\\Alice\\.morning\\bin\\telegram-engine.exe") {
          return { status: "failed_to_start", exitCode: undefined, stdout: "", stderr: "not found" };
        }
        if (input.argv[0] === "telegram-engine.exe" && input.argv[1] === "version") {
          return { status: "exited", exitCode: 0, stdout: JSON.stringify({ version: "0.0.1" }), stderr: "" };
        }
        if (input.argv[0] === "telegram-engine.exe" && input.argv[1] === "ctl") {
          return { status: "exited", exitCode: 0, stdout: JSON.stringify(ctlStatusFixture), stderr: "" };
        }
        return { status: "exited", exitCode: 0, stdout: JSON.stringify({ ok: true }), stderr: "" };
      },
    },
    (mock) => {
      const st = server.status();
      assert.equal(st.ok, true);
      assert.equal(st.installed, true);
      assert.equal(mock.startCalls[0].input.argv[0], "C:\\Users\\Alice\\.morning\\bin\\telegram-engine.exe");
      assert.equal(mock.startCalls[1].input.argv[0], "telegram-engine.exe");
      assert.deepEqual(mock.startCalls[1].input.argv.slice(1), ["ctl", "status", "--json"]);

      const started = server["daemon-control"]({ action: "start" });
      assert.equal(started.ok, true);
      assert.deepEqual(mock.startServiceCalls[0].argv, ["telegram-engine.exe", "daemon"]);

      const inst = server["engine-install"]({ checkOnly: true });
      assert.equal(inst.ok, true);
      assert.equal(mock.startCalls.at(-1).input.argv[0], "powershell.exe");
    },
  );
});

test("standardized validation and control error codes return English defaults without spawning exec", () => {
  withMockHost({}, mock => {
    const cases = [
      [server["daemon-control"]({ action: "reload" }), "daemon_action_invalid"],
      [server["engine-update"]({ action: "downgrade" }), "engine_update_action_invalid"],
      [server["proxy-set"]({ mode: "ftp" }), "proxy_url_invalid"],
      [server["proxy-set"]({ mode: "socks5", host: "", port: 1080 }), "proxy_url_invalid"],
      [server["proxy-test"]({ mode: "http", host: "127.0.0.1", port: 99999 }), "proxy_url_invalid"],
      [server["account-control"]({ action: "start", id: "" }), "account_id_required"],
      [server["storage-stats"]({ account: "-bad" }), "account_id_required"],
      [server["storage-clean"]({ target: "media_cache", account: "-bad" }), "account_id_required"],
      [server["account-add-bot"]({ botToken: "   " }), "bot_token_required"],
      [server["account-verify-bot"]({}), "bot_token_required"],
      [server["account-auth-phone-start"]({ phone: "" }), "phone_required"],
      [server["account-auth-qr-poll"]({}), "auth_flow_required"],
      [server["account-auth-qr-cancel"]({}), "auth_flow_required"],
      [server["account-auth-phone-code"]({ code: "12345" }), "auth_flow_required"],
      [server["account-auth-phone-resend"]({}), "auth_flow_required"],
      [server["account-auth-2fa"]({ password: "secret" }), "auth_flow_required"],
    ];
    for (const [res, wantCode] of cases) {
      assert.equal(res.ok, false, `expected failure for ${wantCode}`);
      assert.equal(res.code, wantCode);
      assert.equal(/[\u4e00-\u9fff]/.test(res.error || ""), false, `expected English default for ${wantCode}, got: ${res.error}`);
    }
    assert.equal(mock.startCalls.length, 0, "local validation must reject before invoking exec");
  });
});
