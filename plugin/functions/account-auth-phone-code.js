import { isValidArgToken, notifyView, parseJSON, runCtl } from "./common.js";

export default function accountAuthPhoneCode(input) {
  if (!isValidArgToken(input?.authSessionID)) {
    return { ok: false, code: "auth_flow_required", error: "A valid login session ID is required." };
  }
  const code = typeof input?.code === "string" ? input.code.trim() : "";
  if (!code) {
    return { ok: false, code: "invalid_argument", error: "Please enter the verification code." };
  }
  const result = parseJSON(
    runCtl(["auth", "phone", "code", "--id", input.authSessionID, "--stdin", "--json"], {
      stdin: { code },
      redactStdin: true,
    }),
  );
  if (result.ok !== false && result.state === "authorized") {
    notifyView("account-auth-phone-authorized");
  }
  return result;
}
