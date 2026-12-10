// Vercel (Node.js runtime): deploy the built vercel directory.
// Set OASA_TELEGRAM_SECRET, OASA_TELEGRAM_WORKER_SECRET and OASA_WORKER_URL
// as environment variables. Webhook URL: https://<project>.vercel.app/api/telegram
import { relay } from "../lib/relay.mjs";

export async function POST(request) {
  return relay(request, process.env);
}
