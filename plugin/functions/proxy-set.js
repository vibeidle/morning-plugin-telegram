import { cleanProxyPayload, notifyView, parseJSON, runCtl } from "./common.js";

const VALID_MODES = new Set(["system", "direct", "socks5", "http", "mtproxy"]);

export default function proxySet(input) {
  if (!VALID_MODES.has(input?.mode)) {
    return { ok: false, code: "proxy_url_invalid", error: "Unsupported proxy mode." };
  }
  const payload = cleanProxyPayload(input);
  if (payload.mode !== "system" && payload.mode !== "direct") {
    if (!payload.host || !payload.port || payload.port > 65535) {
      return { ok: false, code: "proxy_url_invalid", error: "Invalid proxy host or port." };
    }
  }
  const result = parseJSON(
    runCtl(["proxy", "set", "--stdin", "--json"], {
      stdin: payload,
      redactStdin: true,
    }),
  );
  if (result.ok !== false) {
    notifyView("proxy-set");
  }
  return result;
}
