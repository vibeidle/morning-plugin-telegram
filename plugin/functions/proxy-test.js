import { cleanProxyPayload, parseJSON, runCtl } from "./common.js";

const VALID_MODES = new Set(["system", "direct", "socks5", "http", "mtproxy"]);

export default function proxyTest(input) {
  if (!VALID_MODES.has(input?.mode)) {
    return { ok: false, code: "proxy_url_invalid", error: "Unsupported proxy mode." };
  }
  const payload = cleanProxyPayload(input, { allowUseSavedSecret: true });
  if (payload.mode !== "system" && payload.mode !== "direct") {
    if (!payload.host || !payload.port || payload.port > 65535) {
      return { ok: false, code: "proxy_url_invalid", error: "Invalid proxy host or port." };
    }
  }
  return parseJSON(
    runCtl(["proxy", "test", "--stdin", "--json"], {
      stdin: payload,
      redactStdin: true,
    }),
  );
}
