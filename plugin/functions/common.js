export const DAEMON_SERVICE_NAME = "daemon";
export const MIN_ENGINE_VERSION = "0.0.1";
export const ENGINE_INSTALL_SH_URL = "https://raw.githubusercontent.com/vibeidle/morning-plugin-telegram/main/scripts/install.sh";
export const ENGINE_INSTALL_PS1_URL = "https://raw.githubusercontent.com/vibeidle/morning-plugin-telegram/main/scripts/install.ps1";

export const resolveAndExec =
  'if [ -n "$MORNING_HOME" ] && [ -x "$MORNING_HOME/bin/telegram-engine" ]; then exec "$MORNING_HOME/bin/telegram-engine" "$@"; elif [ -x "$HOME/.morning/bin/telegram-engine" ]; then exec "$HOME/.morning/bin/telegram-engine" "$@"; elif command -v telegram-engine >/dev/null 2>&1; then exec telegram-engine "$@"; else exit 127; fi';

export function isWindowsHost() {
  if (globalThis.morning?.context?.os === "windows") return true;
  return typeof globalThis.morning?.platform === "string" && globalThis.morning.platform.toLowerCase().startsWith("win");
}

function joinPath(isWin, base, ...segments) {
  if (typeof base !== "string" || base.trim() === "") return "";
  if (isWin) {
    const trimmed = base.replace(/\//g, "\\").replace(/\\+$/, "");
    if (!trimmed) return "";
    return [trimmed, ...segments].join("\\");
  }
  const trimmed = base.replace(/\/+$/, "");
  return `${trimmed}/${segments.join("/")}`;
}

export function engineCandidates(isWin = isWindowsHost(), homeDir = globalThis.morning?.context?.homeDir || "") {
  const bin = isWin ? "telegram-engine.exe" : "telegram-engine";
  const raw = [
    joinPath(isWin, homeDir, ".morning", "bin", bin),
    bin,
  ];
  const seen = new Set();
  const candidates = [];
  for (const candidate of raw) {
    if (!candidate) continue;
    const key = isWin ? candidate.toLowerCase() : candidate;
    if (seen.has(key)) continue;
    seen.add(key);
    candidates.push(candidate);
  }
  return candidates;
}

function resolveWindowsEngineBin() {
  const candidates = engineCandidates(true);
  if (candidates.length <= 1 || typeof globalThis.morning?.exec?.start !== "function") {
    return candidates[0] || "telegram-engine.exe";
  }
  for (const candidate of candidates) {
    try {
      const res = waitForJob(morning.exec.start({ argv: [candidate, "version", "--json"] }));
      if (res && res.status !== "failed_to_start") {
        return candidate;
      }
    } catch {
      // Try next candidate.
    }
  }
  return candidates[0] || "telegram-engine.exe";
}

export function daemonArgv() {
  if (isWindowsHost()) {
    return [resolveWindowsEngineBin(), "daemon"];
  }
  return ["/bin/sh", "-c", resolveAndExec, "telegram-engine", "daemon"];
}

export function installPowerShellCommand(options = {}) {
  const flags = ["-Json"];
  if (options?.checkOnly === true) flags.push("-Check");
  if (isValidArgToken(options?.channel)) flags.push("-Channel", options.channel);
  return `$ProgressPreference='SilentlyContinue';$ErrorActionPreference='Stop';$u=New-Object System.Text.UTF8Encoding($false);try{[Console]::OutputEncoding=$u}catch{};try{[Net.ServicePointManager]::SecurityProtocol=[Net.ServicePointManager]::SecurityProtocol -bor 3072;[string]$s=Invoke-RestMethod -UseBasicParsing -Uri '${ENGINE_INSTALL_PS1_URL}';& ([scriptblock]::Create($s.TrimStart([char]0xFEFF))) ${flags.join(" ")};if($LASTEXITCODE){exit $LASTEXITCODE}}catch{$w=New-Object System.IO.StreamWriter([Console]::OpenStandardError(),$u);$w.WriteLine($_.Exception.Message);$w.Flush();exit 1}`;
}

export function runEngineInstall(options = {}) {
  const args = ["--json"];
  if (options?.checkOnly === true) args.push("--check");
  if (isValidArgToken(options?.channel)) args.push("--channel", options.channel);

  let argv;
  if (isWindowsHost()) {
    argv = [
      "powershell.exe",
      "-NoProfile",
      "-NonInteractive",
      "-ExecutionPolicy",
      "Bypass",
      "-Command",
      installPowerShellCommand(options),
    ];
  } else {
    const cmd = `set -o pipefail; curl -fsSL '${ENGINE_INSTALL_SH_URL}' | /bin/bash -s -- "$@"`;
    argv = ["/bin/bash", "-c", cmd, "telegram-engine-install", ...args];
  }
  const started = morning.exec.start({ argv });
  return waitForJob(started);
}

function waitForJob(started) {
  let result;
  do {
    result = morning.exec.wait({ jobID: started.jobID, timeoutSeconds: 2 });
  } while (result.status === "running");
  return result;
}

export function isValidArgToken(value) {
  return (
    typeof value === "string" &&
    value.length > 0 &&
    !value.startsWith("-") &&
    !/[\u0000-\u001f\u007f]/.test(value)
  );
}

export function runCtl(args, options = {}) {
  const execOpts = {};
  if (options?.stdin !== undefined) {
    execOpts.stdin = typeof options.stdin === "string" ? options.stdin : JSON.stringify(options.stdin);
  }
  if (options?.redactStdin === true) {
    execOpts.redactStdin = true;
  }

  if (isWindowsHost()) {
    const candidates = engineCandidates(true);
    let last;
    for (const candidate of candidates) {
      last = waitForJob(morning.exec.start({ argv: [candidate, "ctl", ...args], ...execOpts }));
      if (last.status !== "failed_to_start") return last;
    }
    return last;
  }

  const started = morning.exec.start({
    argv: ["/bin/sh", "-c", resolveAndExec, "telegram-engine", "ctl", ...args],
    ...execOpts,
  });
  return waitForJob(started);
}

function tryParseErrorJSON(stderr) {
  if (typeof stderr !== "string" || stderr.trim() === "") return null;
  const trimmed = stderr.trim();
  try {
    const parsed = JSON.parse(trimmed);
    if (parsed && typeof parsed === "object") return parsed;
  } catch {}
  const lines = trimmed.split(/\r?\n/);
  for (let i = lines.length - 1; i >= 0; i--) {
    const line = lines[i].trim();
    if (!line.startsWith("{")) continue;
    try {
      const parsed = JSON.parse(line);
      if (parsed && typeof parsed === "object") return parsed;
    } catch {}
  }
  return null;
}

export function parseJSON(result) {
  const { status, exitCode, stdout, stderr } = result || {};
  if (status === "failed_to_start" || exitCode === 127) {
    return {
      ok: false,
      code: "not_installed",
      error: "telegram-engine executable not found.",
      exitCode: exitCode ?? 127,
    };
  }
  if (status !== "exited" || exitCode !== 0) {
    const parsed = tryParseErrorJSON(stderr);
    if (parsed && (parsed.message || parsed.error || parsed.code)) {
      return {
        ok: false,
        code: parsed.code || "command_failed",
        error: parsed.message || parsed.error || "telegram-engine command failed.",
        ...(parsed.hint ? { hint: parsed.hint } : {}),
        ...(parsed.detail ? { detail: parsed.detail } : {}),
        exitCode,
      };
    }
    return {
      ok: false,
      code: "command_failed",
      error: (stderr && stderr.trim()) || `telegram-engine command failed (${status || "unknown"}).`,
      exitCode,
    };
  }
  try {
    return JSON.parse(stdout);
  } catch {
    return {
      ok: false,
      code: "invalid_json",
      error: "telegram-engine command did not return valid JSON.",
      exitCode: 0,
    };
  }
}

export function pickServiceFields(svc) {
  if (!svc || typeof svc !== "object") return null;
  const snapshot = {
    package: svc.package,
    name: svc.name,
    argv: Array.isArray(svc.argv) ? svc.argv : [],
    desiredState: svc.desiredState,
    phase: svc.phase,
    restartCount: typeof svc.restartCount === "number" ? svc.restartCount : 0,
    updatedAt: svc.updatedAt,
  };
  if (typeof svc.cwd === "string" && svc.cwd !== "") snapshot.cwd = svc.cwd;
  if (typeof svc.failure === "string" && svc.failure !== "") snapshot.failure = svc.failure;
  if (typeof svc.startedAt === "string" && svc.startedAt !== "") snapshot.startedAt = svc.startedAt;
  if (svc.digestMismatch === true) snapshot.digestMismatch = true;
  return snapshot;
}

export function getDaemonService() {
  if (typeof globalThis.morning?.exec?.listServices !== "function") {
    return null;
  }
  try {
    const services = morning.exec.listServices();
    if (!Array.isArray(services)) return null;
    const found = services.find(item => item && item.name === DAEMON_SERVICE_NAME);
    return pickServiceFields(found);
  } catch {
    return null;
  }
}

export function startDaemonService() {
  const svc = morning.exec.startService({
    name: DAEMON_SERVICE_NAME,
    argv: daemonArgv(),
  });
  return pickServiceFields(svc);
}

export function stopDaemonService() {
  const svc = morning.exec.stopService({
    name: DAEMON_SERVICE_NAME,
  });
  return pickServiceFields(svc);
}

export function cleanOptionalCredentials(input) {
  const payload = {};
  if (typeof input?.label === "string" && input.label.trim() !== "") {
    payload.label = input.label.trim();
  }
  if (typeof input?.apiID === "number" && Number.isInteger(input.apiID) && input.apiID > 0) {
    payload.apiID = input.apiID;
  }
  if (typeof input?.apiHash === "string" && input.apiHash.trim() !== "") {
    payload.apiHash = input.apiHash.trim();
  }
  return payload;
}

export function cleanProxyPayload(input, { allowUseSavedSecret = false } = {}) {
  const payload = { mode: input?.mode || "system" };
  if (payload.mode === "system" || payload.mode === "direct") return payload;
  if (typeof input?.host === "string" && input.host.trim() !== "") {
    payload.host = input.host.trim();
  }
  if (typeof input?.port === "number" && Number.isInteger(input.port) && input.port > 0) {
    payload.port = input.port;
  }
  if (typeof input?.username === "string" && input.username.trim() !== "") {
    payload.username = input.username.trim();
  }
  if (typeof input?.password === "string" && input.password !== "") {
    payload.password = input.password;
  }
  if (typeof input?.secret === "string" && input.secret.trim() !== "") {
    payload.secret = input.secret.trim();
  }
  if (allowUseSavedSecret && input?.useSavedSecret === true) {
    payload.useSavedSecret = true;
  }
  return payload;
}

export function notifyView(action, extra = {}) {
  try {
    globalThis.morning?.views?.post?.("status.changed", { action, ...extra });
  } catch {
    // Ignore best-effort view notification failures.
  }
}
