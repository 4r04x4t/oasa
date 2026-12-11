#!/bin/bash
# OASA Alpine container: frontend is reachable only through the host port
# mapping; the worker remains on loopback inside the container.
set -euo pipefail

random() { head -c 64 /dev/urandom | base64 | tr -dc 'A-Za-z0-9' | head -c 48; }

export OASA_STORAGE=${OASA_STORAGE:-/data}
export OASA_LISTEN=127.0.0.1:8000
export OASA_SECURE_COOKIES=true
export OASA_BACKEND_SECRET=${OASA_BACKEND_SECRET:-$(random)}
if [[ -n ${OASA_TELEGRAM_TOKEN:-} && -n ${OASA_TELEGRAM_SECRET:-} && ${OASA_TELEGRAM_MODE:-webhook} == webhook ]]; then
	export OASA_TELEGRAM_WORKER_SECRET=${OASA_TELEGRAM_WORKER_SECRET:-$(random)}
fi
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
if [[ $stopping -eq 1 ]]; then
	exit 0
fi
exit "$status"
