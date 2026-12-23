// Drives every built relay adapter with one request and prints the status
// each returns, as JSON. Usage: node harness.mjs DIST SECRET BODY
import { pathToFileURL } from "node:url";
import { mkdirSync, writeFileSync } from "node:fs";
import { join } from "node:path";

const [dist, secret, body] = process.argv.slice(2);
const headers = { "content-type": "application/json", "x-telegram-bot-api-secret-token": secret };
const load = (file) => import(pathToFileURL(join(dist, file)).href);
const results = {};

results.cloudflare = (await (await load("cloudflare/worker.mjs")).default.fetch(
  new Request("https://w.example/", { method: "POST", headers, body }), process.env)).status;
results.vercel = (await (await load("vercel/api/telegram.mjs")).POST(
  new Request("https://v.example/api/telegram", { method: "POST", headers, body }))).status;
results.netlify = (await (await load("netlify/functions/telegram.mjs")).default(
  new Request("https://n.example/telegram/webhook", { method: "POST", headers, body }))).status;
results.lambda = (await (await load("aws-lambda/index.mjs")).handler({
  requestContext: { http: { method: "POST" } }, headers, isBase64Encoded: true, body: Buffer.from(body).toString("base64") })).statusCode;
results.digitalocean = (await (await load("digitalocean/packages/oasa/telegram/index.mjs")).main({
  __ow_method: "post", __ow_headers: headers, __ow_body: body })).statusCode;
let gcf = 0;
const res = { status(code) { gcf = code; return this; }, set() { return this; }, send() { return this; } };
await (await load("google-cloud/index.mjs")).telegram({ method: "POST", headers, rawBody: Buffer.from(body) }, res);
results.google = gcf;

// Telegram Serverless: a stand-in "sdk" module and the config file. A
// handler returns nothing, so the worker's answer is taken from its fetch.
const tg = join(dist, "telegram-serverless");
mkdirSync(join(tg, "node_modules", "sdk"), { recursive: true });
writeFileSync(join(tg, "node_modules", "sdk", "package.json"), '{"name":"sdk","type":"module","main":"index.js"}');
writeFileSync(join(tg, "node_modules", "sdk", "index.js"), "export const { fetch, tasks } = globalThis.telegramSDK;\n");
writeFileSync(join(tg, "tgcloud", "lib", "config.js"), `export const WORKER_URL = ${JSON.stringify(process.env.OASA_WORKER_URL)};
export const WEBHOOK_SECRET = ${JSON.stringify(process.env.OASA_TELEGRAM_SECRET)};
export const WORKER_SECRET = ${JSON.stringify(process.env.OASA_TELEGRAM_WORKER_SECRET)};\n`);
globalThis.telegramSDK = {
  fetch: async (...args) => {
    const response = await fetch(...args);
    results.telegram_serverless = response.status;
    return response;
  },
  tasks: { enqueue: async (name) => { throw new Error(`unexpected task ${name}`); } },
};
const update = JSON.parse(body);
await (await load("telegram-serverless/tgcloud/handlers/message.js")).default(update.message, { update });
console.log(JSON.stringify(results));
