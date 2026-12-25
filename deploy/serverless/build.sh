#!/usr/bin/env bash
# Assembles a ready-to-deploy folder per platform in OUT (default ./dist):
# each one contains its adapter and a copy of relay.mjs.
#   ./build.sh [OUT]
set -euo pipefail
here=$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)
out=${1:-$here/dist}
rm -rf "$out"
mkdir -p "$out"
copy() { mkdir -p "$(dirname "$out/$2")"; cp "$here/$1" "$out/$2"; }

copy cloudflare/worker.mjs cloudflare/worker.mjs
copy cloudflare/wrangler.toml.example cloudflare/wrangler.toml.example
copy relay.mjs cloudflare/relay.mjs

copy vercel/api/telegram.mjs vercel/api/telegram.mjs
copy vercel/package.json vercel/package.json
copy relay.mjs vercel/lib/relay.mjs

copy netlify/functions/telegram.mjs netlify/functions/telegram.mjs
copy netlify/netlify.toml netlify/netlify.toml
copy relay.mjs netlify/lib/relay.mjs

copy aws-lambda/index.mjs aws-lambda/index.mjs
copy relay.mjs aws-lambda/relay.mjs
if command -v zip >/dev/null; then
	(cd "$out/aws-lambda" && zip -q oasa-telegram-relay.zip index.mjs relay.mjs)
fi

copy digitalocean/project.yml digitalocean/project.yml
copy digitalocean/packages/oasa/telegram/index.mjs digitalocean/packages/oasa/telegram/index.mjs
copy relay.mjs digitalocean/packages/oasa/telegram/relay.mjs

copy google-cloud/index.mjs google-cloud/index.mjs
copy google-cloud/package.json google-cloud/package.json
copy relay.mjs google-cloud/relay.mjs

for file in config.example.js tgcloud/handlers/message.js tgcloud/handlers/callback_query.js tgcloud/lib/forward.js tgcloud/tasks/retryUpdate.js; do
	copy "telegram-serverless/$file" "telegram-serverless/$file"
done
echo "Built into $out"
