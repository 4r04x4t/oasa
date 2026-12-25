// OASA Telegram webhook relay for serverless platforms.
//
// Telegram calls this function; it checks Telegram's secret header and
// forwards the update to the always-on OASA worker, which queues it durably
// before answering. Recording never runs here. The function keeps no state.
//
// Configuration (environment variables / secrets of the platform):
//   OASA_TELEGRAM_SECRET         webhook secret, also set in OASA (16-256 of A-Z a-z 0-9 _ -)
//   OASA_TELEGRAM_WORKER_SECRET  relay-to-worker secret, also set in OASA (at least 32 characters)
//   OASA_WORKER_URL              HTTPS origin of the worker, e.g. https://archive.example.org
//
// The worker must run with OASA_TELEGRAM_MODE=webhook and the same two
// secrets; register the webhook (this function's URL) from the OASA settings
// page or with setWebhook and the webhook secret.

const SECRET_PATTERN = /^[A-Za-z0-9_-]{16,256}$/;
const MAX_UPDATE = 64 * 1024;

function equal(a, b) {
  // Constant-time comparison of two strings.
  const x = new TextEncoder().encode(String(a));
  const y = new TextEncoder().encode(String(b));
  let diff = x.length ^ y.length;
  for (let i = 0; i < Math.max(x.length, y.length); i++) diff |= (x[i] || 0) ^ (y[i] || 0);
  return diff === 0;
}

function text(status, body) {
  return new Response(body, { status, headers: { "content-type": "text/plain; charset=utf-8" } });
}

// config reads and checks the three settings; it returns null if any is
// missing or invalid, so a misconfigured relay fails closed.
export function config(env) {
  const secret = env.OASA_TELEGRAM_SECRET || "";
  const workerSecret = env.OASA_TELEGRAM_WORKER_SECRET || "";
  let worker;
  try {
    worker = new URL(env.OASA_WORKER_URL || "");
  } catch {
    return null;
  }
  if (!SECRET_PATTERN.test(secret) || workerSecret.length < 32 || workerSecret.length > 256 || /\s/.test(workerSecret) ||
      workerSecret === secret || worker.protocol !== "https:" || worker.username || worker.password || worker.search || worker.hash) {
    return null;
  }
  return { secret, workerSecret, endpoint: new URL("/internal/telegram/enqueue", worker).toString() };
}

// forward sends one update (raw JSON text) to the worker. It returns the
// status for Telegram: 200 when the worker queued the update or refused it for
// good, 400/403 when it refused the request itself (a wrong secret), and 503
// otherwise. Telegram sends an update again until the answer is 2xx, and holds
// back the later messages of its chat for up to a day.
export async function forward(settings, body) {
  let response;
  try {
    response = await fetch(settings.endpoint, {
      method: "POST",
      // Not "error": Cloudflare Workers refuses it before 2026-12-22. A redirect
      // answer is not followed and ends as 503 below.
      redirect: "manual",
      signal: AbortSignal.timeout(15000),
      headers: {
        "authorization": `Bearer ${settings.workerSecret}`,
        "x-telegram-bot-api-secret-token": settings.secret,
        "content-type": "application/json",
      },
      body,
    });
  } catch {
    return 503;
  }
  if (response.status === 200 && response.headers.get("x-oasa-telegram-accepted") === "1") return 200;
  if (response.status === 400 || response.status === 403) return response.status;
  return 503;
}

// relay handles a Fetch API request (Cloudflare Workers, Vercel, Netlify,
// and the adapters for AWS Lambda, DigitalOcean and Google Cloud).
export async function relay(request, env) {
  if (request.method !== "POST") return text(405, "method not allowed");
  const settings = config(env);
  if (!settings) return text(500, "relay is not configured");
  if (!equal(request.headers.get("x-telegram-bot-api-secret-token") || "", settings.secret)) return text(403, "forbidden");
  const body = await request.text();
  // Never accepted, so it must not hold back the messages after it.
  if (body.length > MAX_UPDATE) return text(200, "");
  const status = await forward(settings, body);
  return text(status, status === 200 ? "" : status === 503 ? "worker unavailable" : "update rejected");
}
