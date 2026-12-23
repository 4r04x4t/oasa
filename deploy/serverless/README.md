# Serverless Telegram relays

OASA records on one always-running worker; serverless functions only
**relay Telegram webhook updates** to it. They keep no state and run nothing
in the background.

**Simplest option first:** with `OASA_TELEGRAM_MODE=polling` the worker
fetches updates from Telegram itself and needs no public address, relay or
webhook at all. Use a relay only if you want webhook delivery and your worker
is reachable over HTTPS (reverse proxy) but you do not want to expose it to
Telegram directly.

## How a relay works

Telegram → relay (checks `X-Telegram-Bot-Api-Secret-Token`) → worker
`https://<worker>/internal/telegram/enqueue` with `Authorization: Bearer
<worker secret>`. The worker queues the update durably before it answers.
The relay answers Telegram with 200 when the worker queued the update or
refused it for good (plain text, a sender who is not allowed). Anything else
makes Telegram send the update again, for up to 24 hours, and hold back the
later messages of that chat: a wrong secret is answered with 403 and a worker
that cannot be reached or cannot queue the update with 503.

Settings for every relay (platform environment variables or secrets):

| Variable | Value |
| --- | --- |
| `OASA_TELEGRAM_SECRET` | the worker's webhook secret (16–256 of `A-Z a-z 0-9 _ -`) |
| `OASA_TELEGRAM_WORKER_SECRET` | the worker's relay-to-worker secret (32+ characters, different) |
| `OASA_WORKER_URL` | HTTPS origin of the worker, e.g. `https://archive.example.org` |

On the worker: `OASA_TELEGRAM_MODE=webhook`, the same two secrets,
`OASA_TELEGRAM_WEBHOOK_URL=<relay URL>`; then press "Register webhook" in
Settings → Telegram. A misconfigured relay refuses every request.

## Build and deploy

`./build.sh [OUT]` assembles a self-contained folder per platform in `dist/`
(each with a copy of `relay.mjs`; no npm packages are needed):

| Platform | Folder | Deploy |
| --- | --- | --- |
| Cloudflare Workers | `dist/cloudflare` | copy `wrangler.toml.example` to `wrangler.toml`, `wrangler secret put …`, `wrangler deploy` |
| Vercel | `dist/vercel` | `vercel deploy`; webhook URL `…/api/telegram` |
| Netlify | `dist/netlify` | `netlify deploy`; webhook URL `…/telegram/webhook` |
| AWS Lambda | `dist/aws-lambda/oasa-telegram-relay.zip` | Node.js 20+, handler `index.handler`, function URL (auth NONE) or HTTP API |
| DigitalOcean Functions | `dist/digitalocean` | `.env` with the three values, `doctl serverless deploy dist/digitalocean` |
| Google Cloud Run functions | `dist/google-cloud` | see the `gcloud functions deploy` command in `index.mjs` |
| Telegram Serverless (tgcloud) | `dist/telegram-serverless` | see below |

### Telegram Serverless (core.telegram.org/bots/serverless)

Telegram runs the handlers next to the Bot API and manages the webhook, so no
webhook URL or webhook secret is involved. `tgcloud/handlers/message.js` and
`tgcloud/handlers/callback_query.js` forward `ctx.update` to the worker with
the SDK's `fetch`. **This template follows the documented interface but was
not run on Telegram's platform.**

1. In a tgcloud project for the bot (`@tgcloud/cli` 0.2.0 or later, linked
   with `npx tgcloud login`), copy the `tgcloud/` folder of
   `dist/telegram-serverless` into the project.
2. Copy `config.example.js` to `tgcloud/lib/config.js`, keep it out of git, and
   fill in the worker URL and both secrets; the platform documents no secrets
   store.
3. Deploy with `npx tgcloud push`.

- The platform's `fetch` reaches only ports 80 and 443. The worker URL must be
  HTTPS on the standard port 443, without a redirect.
- On the worker, use `OASA_TELEGRAM_MODE=webhook` with the same two secrets,
  but leave `OASA_TELEGRAM_WEBHOOK_URL` empty and do not press "Register
  webhook": that takes the bot away from Telegram Serverless
  (`npx tgcloud webhook sync` repairs it). Polling mode removes the webhook,
  so one bot cannot use both.
- An update the worker does not take is tried again by the task
  `tgcloud/tasks/retryUpdate.js`, ten times within about an hour. This covers
  a restart, a short outage or a secret that is being changed; after a longer
  one the update is lost. A repeated command can arrive after newer ones.
  Polling keeps undelivered updates for 24 hours and in order.

## Tests

`go test ./internal/relaytest` builds the folders and drives every adapter
with Node.js against the real worker endpoint: an allowed update is queued
once, a wrong secret is refused without contacting the worker, an update the
worker refuses is acknowledged but not queued, and a misconfigured relay fails
closed.
