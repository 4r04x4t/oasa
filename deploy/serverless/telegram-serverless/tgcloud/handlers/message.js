import { forward } from "../lib/forward.js";

export default async function (payload, ctx) {
  await forward(ctx.update);
}
