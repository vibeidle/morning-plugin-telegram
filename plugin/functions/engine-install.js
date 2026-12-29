import { notifyView, parseJSON, runEngineInstall } from "./common.js";

export default function engineInstall(input) {
  const checkOnly = input?.checkOnly === true;
  const channel = typeof input?.channel === "string" && input.channel.trim() !== "" ? input.channel.trim() : undefined;
  const result = parseJSON(runEngineInstall({ checkOnly, channel }));
  if (!checkOnly && result.ok !== false) {
    notifyView("engine-install", { version: result.version });
  }
  return result;
}
