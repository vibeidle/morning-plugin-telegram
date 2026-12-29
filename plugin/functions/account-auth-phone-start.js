import { cleanOptionalCredentials, notifyView, parseJSON, runCtl } from "./common.js";

export default function accountAuthPhoneStart(input) {
  const phone = typeof input?.phone === "string" ? input.phone.trim() : "";
  if (!phone) {
    return { ok: false, code: "phone_required", error: "Please enter a valid phone number with country code." };
  }
  const payload = {
    phone,
    ...cleanOptionalCredentials(input),
  };
  const result = parseJSON(
    runCtl(["auth", "phone", "start", "--stdin", "--json"], {
      stdin: payload,
      redactStdin: true,
    }),
  );
  if (result.ok !== false && result.state === "authorized") {
    notifyView("account-auth-phone-authorized");
  }
  return result;
}
