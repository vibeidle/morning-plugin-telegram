import {
  getDaemonService,
  isValidArgToken,
  notifyView,
  parseJSON,
  runCtl,
  startDaemonService,
  stopDaemonService,
} from "./common.js";

const VALID_ACTIONS = new Set(["check", "apply"]);

export default function engineUpdate(input) {
  const action = input?.action;
  if (!VALID_ACTIONS.has(action)) {
    return { ok: false, code: "engine_update_action_invalid", error: "Unsupported engine update action." };
  }
  const args = ["update", action];
  if (typeof input?.channel === "string" && input.channel.trim() !== "") {
    if (!isValidArgToken(input.channel.trim())) {
      return { ok: false, code: "invalid_argument", error: "Invalid release channel name." };
    }
    args.push("--channel", input.channel.trim());
  }
  args.push("--json");

  const result = parseJSON(runCtl(args));
  if (result.ok === false) {
    return result;
  }

  let restarted = false;
  let service = getDaemonService();
  if (action === "apply" && result.updated === true) {
    const shouldRestart = Boolean(
      service &&
      (service.desiredState === "running" ||
        service.phase === "running" ||
        service.phase === "starting" ||
        service.phase === "restarting"),
    );
    if (shouldRestart) {
      try {
        stopDaemonService();
      } catch {
        // Ignore stop errors if the service already exited.
      }
      try {
        service = startDaemonService();
        restarted = true;
      } catch (err) {
        return {
          ...result,
          restarted: false,
          restartError: err?.message || "Engine updated, but restarting the managed service failed. Please restart manually.",
          service,
        };
      }
    }
    notifyView("engine-update", { op: action, version: result.version, restarted });
  }
  return {
    ...result,
    ...(action === "apply" ? { restarted, service } : {}),
  };
}
