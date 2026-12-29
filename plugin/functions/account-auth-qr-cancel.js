import { isValidArgToken, parseJSON, runCtl } from "./common.js";

export default function accountAuthQRCancel(input) {
  if (!isValidArgToken(input?.authSessionID)) {
    return { ok: false, code: "auth_flow_required", error: "A valid login session ID is required." };
  }
  return parseJSON(
    runCtl(["auth", "qr", "cancel", "--id", input.authSessionID, "--json"]),
  );
}
