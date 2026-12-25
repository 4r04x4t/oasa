# Free hosting for OASA

Checked against the providers' official pricing and limits pages on
2026-12-10. Free tiers change often; check the linked pages before you rely
on them. Whether you may record and archive a broadcast is your own
responsibility; OASA does not check rights.

There is no fully serverless way to run OASA: the recorder must run 24/7
with a local disk, while serverless platforms scale to zero and cap each run
(AWS Lambda 30 min, Cloud Run 60 min, Vercel 300 s). Serverless can host the
Telegram relay and, with limits, the web frontend.

## Recommended free setup

| Part | Where | Why |
| --- | --- | --- |
| Recorder + web interface | One **Oracle Cloud Always Free Ampere A1** VM (2 OCPU, 12 GB RAM, 200 GB disk, 10 TB/month egress) with `install.sh` | Free without an end date. Needs a card at sign-up. |
| Telegram | **Long polling** (`OASA_TELEGRAM_MODE=polling`) | Free Bot API; no relay, no public address. Telegram keeps undelivered updates for 24 hours. |
| Telegram webhooks (optional) | **Cloudflare Workers Free** (100,000 requests/day) with `deploy/serverless` | Permanent free plan, ready-made adapter. |
| Public archive | **Archive.org** | Free storage and bandwidth; items are public. |
| Private copies, database backups | **Backblaze B2** (10 GB, no card), **Oracle Object Storage** (20 GB, next to the VM) or **Cloudflare R2** (10 GB, free egress) | S3-compatible. |

**Oracle idle reclamation:** an Always Free instance may be reclaimed if, over
7 days, its 95th-percentile CPU, network and (A1) memory use are all below
20%. A light recorder can look idle. Community reports (not Oracle's
documentation) say a Pay As You Go account, which stays free within the
Always Free limits, is not reclaimed. Create the VM in your home region;
"out of host capacity" errors are common.
Source: https://docs.oracle.com/en-us/iaas/Content/FreeTier/freetier_topic-Always_Free_Resources.htm

## Telegram's own options

| Option | Free | Notes |
| --- | --- | --- |
| Bot API long polling | Yes, permanent | Best fit for OASA. https://core.telegram.org/bots/api#getting-updates |
| Telegram Serverless (tgcloud) | Not stated | No published pricing, quotas or handler timeout; very new (features added in October and December 2026). Usable as a relay (`deploy/serverless/telegram-serverless`), not for the recorder or frontend. It manages the bot's webhook, so the same bot cannot use `OASA_TELEGRAM_MODE=polling`: Telegram answers `getUpdates` only without a webhook, and OASA removes the webhook when it starts polling. https://core.telegram.org/bots/serverless |
| Local Bot API server | Free software, self-hosted | Only needed to send files above 50 MB through the bot. https://core.telegram.org/bots/api#using-a-local-bot-api-server |
| Channels as storage | No | The Bot Developer Terms forbid using bots as cloud storage. https://telegram.org/tos/bot-developers |

## Telegram webhook relays

| Platform | Free allowance | Notes |
| --- | --- | --- |
| Cloudflare Workers | 100,000 requests/day, 10 ms CPU per request | Best choice; network waiting does not count as CPU. https://developers.cloudflare.com/workers/platform/limits/ |
| Google Cloud Run functions | 2M requests/month | Needs a billing account. https://cloud.google.com/run/pricing |
| AWS Lambda | 1M requests and 400,000 GB-s/month | AWS's Free account plan closes after 6 months unless upgraded. https://aws.amazon.com/free/free-tier-faqs/ |
| DigitalOcean Functions | 90,000 GiB-s/month | Needs a card. https://docs.digitalocean.com/products/functions/details/pricing/ |
| Vercel Hobby | 1M invocations/month | Personal or non-commercial use only; the fair-use guidelines exclude "proxies". https://vercel.com/docs/plans/hobby |
| Netlify Free | 300 credits/month | A relay that waits about 1 s for the worker uses more than the allowance; running out pauses the team's sites. Not recommended. https://docs.netlify.com/build/functions/configuration/ |

## Web frontend elsewhere

| Platform | Free allowance | Notes |
| --- | --- | --- |
| Same VM as the recorder | — | Simplest; no extra limits. |
| Railway Free | $5 of usage/month (since 2026-12-04) | Sleeps when idle; 0.5 GB RAM. https://docs.railway.com/pricing/free-plan |
| Render Free | 750 instance-hours, 5 GB egress/month | Sleeps after 15 minutes; about 1 minute to wake. https://render.com/docs/free |
| Google Cloud Run | As above | Only 1 GiB/month free North America egress; audio playback uses it quickly. |
| Vercel / Netlify | — | Streamed responses are cut (300 s / 20 MB) and Vercel excludes proxies and media hot-linking. Not suitable. |

## Free storage

| Service | Free | Notes |
| --- | --- | --- |
| Archive.org | Free, public | At most 500 files or 500 GB per item and 5,000 files per day per account; answers "503 SlowDown" under load. OASA paces uploads accordingly. https://archive.org/developers/ias3.html |
| Backblaze B2 | 10 GB, egress up to 3× storage | No card for sign-up. https://www.backblaze.com/cloud-storage/pricing |
| Oracle Object Storage | 20 GB, 50,000 requests/month | Objects above 20 GB are deleted when the trial ends. |
| Cloudflare R2 | 10 GB, free egress | Price rises for new subscribers in 2027. https://developers.cloudflare.com/r2/pricing/ |
| Google Cloud Storage | 5 GB in three US regions | Needs a billing account. |

One 128 kbit/s stream is about 1.4 GB per day: free private storage holds days, not years. Keep the lasting copy on Archive.org and use private buckets for backups or a rolling window.

## Recent changes

Deno Deploy shuts down in April 2027 and Val Town on 2027-01-10; Koyeb has no
free plan for new users; Netlify's new billing starts 2026-12-16; Oracle's
free A1 is 2 OCPU/12 GB (older guides say 4/24); AWS moved to a credit-based
free plan for accounts opened from 2025-07-15.
