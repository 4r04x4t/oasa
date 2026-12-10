// Telegram Serverless (tgcloud): Telegram runs this next to the Bot API and
// manages the webhook itself, so no webhook URL or secret header is
// involved here. Each update is forwarded to the OASA worker's relay
// endpoint. NOT TESTED on Telegram's platform: written against its
// documented interface (handlers get ctx.update; fetch comes from "sdk").
// The documentation does not say whether failed handlers are retried, so a
// worker outage can lose updates; long polling (OASA_TELEGRAM_MODE=polling)
// avoids that.
import { fetch } from "sdk";
import { WORKER_URL, WEBHOOK_SECRET, WORKER_SECRET } from "./config.js";

export async function forward(ctx) {
  const response = await fetch(new URL("/internal/telegram/enqueue", WORKER_URL).toString(), {
    method: "POST",
    headers: {
      "authorization": `Bearer ${WORKER_SECRET}`,
      "x-telegram-bot-api-secret-token": WEBHOOK_SECRET,
      "content-type": "application/json",
    },
    body: JSON.stringify(ctx.update),
  });
  if (response.status !== 200) {
    throw new Error(`OASA worker answered ${response.status}`);
  }
}
