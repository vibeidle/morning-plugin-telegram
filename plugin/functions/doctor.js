import { parseJSON, runCtl } from "./common.js";

export default function doctor() {
  return parseJSON(runCtl(["doctor", "--json"]));
}
