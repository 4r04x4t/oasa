// Google Cloud Run functions / Cloud Functions (Node.js 20+), entry point
// "telegram":
//   gcloud functions deploy oasa-telegram --gen2 --runtime=nodejs20 --trigger-http \
//     --allow-unauthenticated --entry-point=telegram --source=. \
//     --set-env-vars=OASA_WORKER_URL=https://archive.example.org \
//     --set-secrets=OASA_TELEGRAM_SECRET=oasa-telegram-secret:latest,OASA_TELEGRAM_WORKER_SECRET=oasa-worker-secret:latest
// ("--allow-unauthenticated" is needed because Telegram cannot sign in;
// the webhook secret protects the function.)
import { relay } from "./relay.mjs";

export async function telegram(req, res) {
  const body = req.rawBody ? req.rawBody.toString("utf8") : typeof req.body === "string" ? req.body : JSON.stringify(req.body || {});
  const request = new Request("https://gcf.invalid/", { method: req.method, headers: req.headers, body: req.method === "POST" ? body : undefined });
  const response = await relay(request, process.env);
  res.status(response.status).set("content-type", "text/plain; charset=utf-8").send(await response.text());
}
