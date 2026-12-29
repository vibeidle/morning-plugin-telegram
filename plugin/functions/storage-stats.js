import { isValidArgToken, parseJSON, runCtl } from "./common.js";

export default function storageStats(input) {
  const args = ["storage", "stats"];
  if (input?.account !== undefined && input.account !== "") {
    if (!isValidArgToken(input.account)) {
      return { ok: false, code: "account_id_required", error: "Invalid account ID." };
    }
    args.push("--account", input.account);
  }
  args.push("--json");
  return parseJSON(runCtl(args));
}
