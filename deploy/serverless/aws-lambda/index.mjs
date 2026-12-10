// AWS Lambda (Node.js 20+), behind a Lambda function URL or an API Gateway
// HTTP API (payload format 2.0). Handler: index.handler. Upload this file
// as the zip made by build.sh (it contains relay.mjs). Set
// OASA_TELEGRAM_SECRET, OASA_TELEGRAM_WORKER_SECRET and OASA_WORKER_URL as
// environment variables.
import { relay } from "./relay.mjs";

export async function handler(event) {
  const method = event.requestContext?.http?.method || event.httpMethod || "GET";
  const body = event.body ? (event.isBase64Encoded ? Buffer.from(event.body, "base64").toString("utf8") : event.body) : undefined;
  const request = new Request("https://lambda.invalid/", { method, headers: event.headers || {}, body: method === "POST" ? body : undefined });
  const response = await relay(request, process.env);
  return { statusCode: response.status, headers: { "content-type": "text/plain; charset=utf-8" }, body: await response.text() };
}
