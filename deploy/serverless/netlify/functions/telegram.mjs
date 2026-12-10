// Netlify Functions: deploy the built netlify directory (netlify.toml sets the functions directory).
// Set OASA_TELEGRAM_SECRET, OASA_TELEGRAM_WORKER_SECRET and OASA_WORKER_URL
// as environment variables. Webhook URL: https://<site>.netlify.app/telegram/webhook
import { relay } from "../lib/relay.mjs";

export default async (request) => relay(request, process.env);

export const config = { path: "/telegram/webhook" };
