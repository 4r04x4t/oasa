// DigitalOcean Functions (web: raw): the raw request arrives in args.
import { relay } from "./relay.mjs";

export async function main(args) {
  const method = (args.__ow_method || "get").toUpperCase();
  const headers = args.__ow_headers || {};
  let body = args.__ow_body || "";
  if (args.__ow_isBase64Encoded) body = Buffer.from(body, "base64").toString("utf8");
  const request = new Request("https://do.invalid/", { method, headers, body: method === "POST" ? body : undefined });
  const response = await relay(request, process.env);
  return { statusCode: response.status, headers: { "content-type": "text/plain; charset=utf-8" }, body: await response.text() };
}
