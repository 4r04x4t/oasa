// Copy to config.js (kept out of git) and fill in. Telegram Serverless has no
// documented secrets store, so the settings live in this deployed module.
export const WORKER_URL = "https://archive.example.org";
export const WEBHOOK_SECRET = "the same OASA_TELEGRAM_SECRET as the worker";
export const WORKER_SECRET = "the same OASA_TELEGRAM_WORKER_SECRET as the worker, at least 32 characters";
