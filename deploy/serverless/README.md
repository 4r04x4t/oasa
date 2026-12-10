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
The relay answers Telegram with 200 when queued, 400/403 when the worker
refuses the update for good, and 503 otherwise, so Telegram retries.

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
webhook URL or webhook secret is involved. `handlers/message.js` and
`handlers/callback_query.js` forward `ctx.update` to the worker with the
SDK's `fetch`. Copy `lib/config.example.js` to `lib/config.js` (kept out of
git) and fill in the worker URL and both secrets; the platform documents no
secrets store. **This template follows the documented interface but was not
run on Telegram's platform.** Telegram's documentation does not say whether
a failing handler is retried, so updates can be lost while the worker is
unreachable; polling does not have that problem.

## Tests

`go test ./internal/relaytest` builds the folders and drives every adapter
with Node.js against the real worker endpoint: an allowed update is queued
once, a wrong secret is refused without contacting the worker, a refused
sender is passed on as a refusal, and a misconfigured relay fails closed.
