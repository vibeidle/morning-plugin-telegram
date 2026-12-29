import { parseJSON, runCtl } from "./common.js";

export default function proxyGet() {
  return parseJSON(runCtl(["proxy", "get", "--json"]));
}
