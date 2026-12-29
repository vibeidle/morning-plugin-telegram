import { isValidArgToken, notifyView, parseJSON, runCtl } from "./common.js";

const VALID_TARGETS = new Set(["media_cache", "temp_files"]);

export default function storageClean(input) {
  if (!VALID_TARGETS.has(input?.target)) {
    return { ok: false, code: "invalid_argument", error: "Unsupported cleanup target." };
  }
  const args = ["storage", "clean", "--target", input.target];
  if (input?.olderThanDays !== undefined && input.olderThanDays !== null) {
    if (!Number.isInteger(input.olderThanDays) || input.olderThanDays < 0) {
      return { ok: false, code: "invalid_argument", error: "Retention days must be a non-negative integer." };
    }
    args.push("--older-than-days", String(input.olderThanDays));
  }
  if (input?.account !== undefined && input.account !== "") {
    if (!isValidArgToken(input.account)) {
      return { ok: false, code: "account_id_required", error: "Invalid account ID." };
    }
    args.push("--account", input.account);
  }
  args.push("--json");
  const result = parseJSON(runCtl(args));
  if (result.ok !== false) {
    notifyView("storage-clean", { target: input.target });
  }
  return result;
}
