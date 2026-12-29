import { isValidArgToken, notifyView, parseJSON, runCtl } from "./common.js";

export default function accountAuthQRPoll(input) {
  if (!isValidArgToken(input?.authSessionID)) {
    return { ok: false, code: "auth_flow_required", error: "A valid login session ID is required." };
  }
  const result = parseJSON(
    runCtl(["auth", "qr", "poll", "--id", input.authSessionID, "--json"]),
  );
  if (result.ok !== false && result.state === "authorized") {
    notifyView("account-auth-qr-authorized");
  }
  return result;
}
