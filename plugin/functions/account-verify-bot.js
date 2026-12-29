import { parseJSON, runCtl } from "./common.js";

export default function accountVerifyBot(input) {
  const botToken = typeof input?.botToken === "string" ? input.botToken.trim() : "";
  if (!botToken) {
    return { ok: false, code: "bot_token_required", error: "Please enter a valid Bot Token." };
  }
  return parseJSON(
    runCtl(["account", "verify-bot", "--stdin", "--json"], {
      stdin: { botToken },
      redactStdin: true,
    }),
  );
}
