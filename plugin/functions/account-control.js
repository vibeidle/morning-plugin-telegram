import { isValidArgToken, notifyView, parseJSON, runCtl } from "./common.js";

const VALID_ACTIONS = new Set(["start", "stop", "reconnect", "remove", "logout", "reset"]);

export default function accountControl(input) {
  const action = input?.action;
  const id = input?.id;
  if (!VALID_ACTIONS.has(action)) {
    return { ok: false, code: "invalid_argument", error: "Unsupported account action." };
  }
  if (!isValidArgToken(id)) {
    return { ok: false, code: "account_id_required", error: "A valid account ID is required." };
  }
  if (action === "reset" && input?.force !== true) {
    return { ok: false, code: "invalid_argument", error: "Resetting local cache requires explicit confirmation (force: true)." };
  }
  const args = ["account", action, "--id", id];
  if (action === "remove" && input?.purge === true) {
    args.push("--purge");
  }
  if (action === "reset") {
    args.push("--force");
  }
  args.push("--json");
  const result = parseJSON(runCtl(args));
  if (result.ok !== false) {
    notifyView("account-control", { op: action, id });
  }
  return result;
}
