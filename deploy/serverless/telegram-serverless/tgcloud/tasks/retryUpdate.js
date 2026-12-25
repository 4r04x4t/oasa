// Tries an update again that the OASA worker did not take (lib/forward.js).
import { forward } from "../lib/forward.js";

export default async function (input) {
  await forward(input.update, input.retries);
}
