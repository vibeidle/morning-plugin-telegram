import { getDaemonService, MIN_ENGINE_VERSION, parseJSON, runCtl } from "./common.js";

export default function status() {
  const service = getDaemonService();
  const state = parseJSON(runCtl(["status", "--json"]));
  if (state.code === "not_installed") {
    return {
      ok: true,
      installed: false,
      code: "not_installed",
      minEngineVersion: MIN_ENGINE_VERSION,
      service,
      message: "telegram-engine is not installed.",
    };
  }
  if (state.ok === false) {
    return {
      ...state,
      installed: true,
      minEngineVersion: MIN_ENGINE_VERSION,
      service,
    };
  }
  return {
    ...state,
    installed: true,
    minEngineVersion: MIN_ENGINE_VERSION,
    service,
  };
}
