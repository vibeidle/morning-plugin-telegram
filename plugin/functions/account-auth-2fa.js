import { isValidArgToken, notifyView, parseJSON, runCtl } from "./common.js";

export default function accountAuth2FA(input) {
  if (!isValidArgToken(input?.authSessionID)) {
    return { ok: false, code: "auth_flow_required", error: "A valid login session ID is required." };
  }
  const password = typeof input?.password === "string" ? input.password : "";
  if (!password) {
    return { ok: false, code: "invalid_argument", error: "Please enter the two-factor authentication password." };
  }
  const result = parseJSON(
    runCtl(["auth", "2fa", "--id", input.authSessionID, "--stdin", "--json"], {
      stdin: { password },
      redactStdin: true,
    }),
  );
  if (result.ok !== false && result.state === "authorized") {
    notifyView("account-auth-2fa-authorized");
  }
  return result;
}
