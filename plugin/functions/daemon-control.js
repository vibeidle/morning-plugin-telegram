import { notifyView, startDaemonService, stopDaemonService } from "./common.js";

const VALID_ACTIONS = new Set(["start", "stop", "restart"]);

export default function daemonControl(input) {
  const action = input?.action;
  if (!VALID_ACTIONS.has(action)) {
    return { ok: false, code: "daemon_action_invalid", error: "Unsupported daemon action." };
  }
  try {
    let service = null;
    if (action === "start") {
      service = startDaemonService();
    } else if (action === "stop") {
      service = stopDaemonService();
    } else {
      try {
        stopDaemonService();
      } catch {
        // Ignore stop errors when daemon has not been started before.
      }
      service = startDaemonService();
    }
    notifyView("daemon-control", { op: action });
    return { ok: true, action, service };
  } catch (err) {
    return {
      ok: false,
      code: err?.code || "service_control_failed",
      error: err?.message || "Daemon control action failed.",
    };
  }
}
