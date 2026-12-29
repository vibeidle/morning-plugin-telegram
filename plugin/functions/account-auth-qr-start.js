import { cleanOptionalCredentials, parseJSON, runCtl } from "./common.js";

export default function accountAuthQRStart(input) {
  const payload = cleanOptionalCredentials(input);
  return parseJSON(
    runCtl(["auth", "qr", "start", "--stdin", "--json"], {
      stdin: payload,
      redactStdin: true,
    }),
  );
}
