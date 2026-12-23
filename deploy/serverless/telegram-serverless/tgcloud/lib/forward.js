// Telegram Serverless (tgcloud): Telegram runs this next to the Bot API and
// manages the webhook itself, so no webhook URL or secret header is
// involved here. Each update is forwarded to the OASA worker's relay
// endpoint. NOT TESTED on Telegram's platform: written against its
// documented interface (handlers get ctx.update; fetch and tasks come from
// "sdk"; the runtime has no URL global and no timers).
import { fetch, tasks } from "sdk";
import { WORKER_URL, WEBHOOK_SECRET, WORKER_SECRET } from "./config.js";

// Seconds before each new try, about an hour in all. The platform repeats
// nothing itself. Trying longer could run an old command, such as
// /stop_recording, long after newer ones.
const RETRY_DELAYS = [10, 30, 60, 120, 300, 600, 600, 600, 600, 600];

async function send(update) {
  if (!/^https:\/\/[^\/?#@\s]+\/?$/.test(WORKER_URL)) throw new Error("WORKER_URL must be the HTTPS origin of the worker");
  const response = await fetch(WORKER_URL.replace(/\/$/, "") + "/internal/telegram/enqueue", {
    method: "POST",
    headers: {
      "authorization": `Bearer ${WORKER_SECRET}`,
      "x-telegram-bot-api-secret-token": WEBHOOK_SECRET,
      "content-type": "application/json",
    },
    body: JSON.stringify(update),
  });
  if (response.status === 200 && response.headers.get("x-oasa-telegram-accepted") === "1") return;
  if (response.status !== 400 && response.status !== 403) throw new Error(`the OASA worker answered ${response.status}`);
  // Refused for good: trying again would not help.
  console.warn(`The OASA worker refused update ${update.update_id}: ${response.status}`);
}

// forward sends one update to the worker, which queues the same update only
// once. A failed update is handed to tasks/retryUpdate.js for a later try.
export async function forward(update, retries = 0) {
  try {
    await send(update);
  } catch (error) {
    if (retries >= RETRY_DELAYS.length) throw error;
    console.warn(`Update ${update.update_id} will be sent again: ${error.message}`);
    await tasks.enqueue("retryUpdate", { update, retries: retries + 1 }, { delay: RETRY_DELAYS[retries] });
  }
}
