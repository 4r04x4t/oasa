#!/bin/bash
# OASA cloud container: the worker listens on loopback only; oasa-frontend
# serves the platform's public port ($PORT) in front of it and relays
# Telegram webhooks. The platform terminates TLS. If either process stops,
# the container stops and the platform restarts it.
set -euo pipefail

random() { head -c 64 /dev/urandom | base64 | tr -dc 'A-Za-z0-9' | head -c 48; }

export OASA_STORAGE=${OASA_STORAGE:-/data}
export OASA_LISTEN=127.0.0.1:8000
export OASA_SECURE_COOKIES=true
# Shared only inside this container, so a fresh value per start is enough.
export OASA_BACKEND_SECRET=${OASA_BACKEND_SECRET:-$(random)}
if [[ -n ${OASA_TELEGRAM_TOKEN:-} && -n ${OASA_TELEGRAM_SECRET:-} && ${OASA_TELEGRAM_MODE:-webhook} == webhook ]]; then
	export OASA_TELEGRAM_WORKER_SECRET=${OASA_TELEGRAM_WORKER_SECRET:-$(random)}
fi
# The container wiring above wins over values saved in the web interface.
export OASA_LOCKED_SETTINGS="OASA_LISTEN,OASA_SECURE_COOKIES,OASA_BACKEND_SECRET,OASA_TELEGRAM_WORKER_SECRET${OASA_LOCKED_SETTINGS:+,$OASA_LOCKED_SETTINGS}"
mkdir -p "$OASA_STORAGE"

/usr/local/bin/oasa &
worker=$!
OASA_BACKEND_URL=http://127.0.0.1:8000 OASA_FRONTEND_LISTEN="0.0.0.0:${PORT:-8080}" \
	OASA_TELEGRAM_SECRET=${OASA_TELEGRAM_WORKER_SECRET:+${OASA_TELEGRAM_SECRET:-}} \
	/usr/local/bin/oasa-frontend &
frontend=$!

stopping=0
stop() { kill -TERM "$worker" "$frontend" 2>/dev/null || true; }
trap 'stopping=1; stop' TERM INT
status=0
wait -n "$worker" "$frontend" || status=$?
stop
wait "$worker" "$frontend" 2>/dev/null || true
# A requested shutdown is a clean exit; otherwise report the failure so the
# platform restarts the container.
if [[ $stopping -eq 1 ]]; then
	exit 0
fi
exit "$status"
