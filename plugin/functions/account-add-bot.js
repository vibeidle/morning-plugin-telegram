import { notifyView, parseJSON, runCtl } from "./common.js";

export default function accountAddBot(input) {
  const botToken = typeof input?.botToken === "string" ? input.botToken.trim() : "";
  if (!botToken) {
    return { ok: false, code: "bot_token_required", error: "Please enter a valid Bot Token." };
  }
  const payload = { botToken };
  if (typeof input?.label === "string" && input.label.trim() !== "") {
    payload.label = input.label.trim();
  }
  const result = parseJSON(
    runCtl(["account", "add-bot", "--stdin", "--json"], {
      stdin: payload,
      redactStdin: true,
    }),
  );
  if (result.ok !== false) {
    notifyView("account-add-bot");
  }
  return result;
}
