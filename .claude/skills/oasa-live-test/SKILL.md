---
name: oasa-live-test
description: Run a throwaway local OASA instance against real radio streams to test stream finding, recording, metadata and tracklists, safely, without filling the disk. Use when asked to try OASA on real stations or URLs, to collect a tracklist from a stream, or to reproduce a recording or metadata bug live.
---

# OASA live test

## 1. Pick a disk with room first

Run `df -h /tmp $HOME`. If `/tmp` is tmpfs (RAM), do **not** record there: a
handful of streams writes about 1 MB/s, and FLAC writes much more. Put the
instance directory on a real disk with at least 5 GB free, after asking the
user which folder to use. Never delete other projects' temporary directories
to make room.

## 2. Build from a fixed commit, away from any checkout that others are editing

```bash
D=<chosen dir>; mkdir -p $D/src $D/data
git -C <oasa checkout> archive <commit> | tar -x -C $D/src
(cd $D/src && go build -o $D/oasa ./cmd/oasa)
```

## 3. Start it with local test credentials

The identifier must be exactly 16 characters and the password at least 12
bytes. Never print these credentials.

```bash
printf 'OASA_STORAGE=%s/data\nOASA_LISTEN=127.0.0.1:18501\nOASA_ADMIN_ID=%s\nOASA_ADMIN_PASSWORD=%s\nOASA_AUTOSTART=false\n' \
  "$D" "$(openssl rand -hex 8)" "$(openssl rand -hex 16)" > $D/env.test; chmod 600 $D/env.test
```

Run `cd $D && set -a && . ./env.test && set +a && exec ./oasa > server.log 2>&1`
as a background task.

## 4. Talk to it through a helper

Every request needs `Origin: http://127.0.0.1:18501`, and the session cookie
comes from `POST /api/auth/login {"identifier","password"}`. Write `api.sh
METHOD PATH [JSON]` to log in once, keep `cookies.txt`, and add the Origin
header.

- Finder: `POST /api/stream-finder {"page_url":"https://…"}` or
  `{"query":"name"}`.
- Stations: `POST /api/stations`. Extra streams: `POST
  /api/stations/{id}/streams`.
- Read `internal/server/stations.go` for the exact fields. Use the `copy`
  profile so audio is stored unchanged, and short segments (2 min) for tests.

## 5. Check the results

- Tracklist: `/api/timeshift/timeline?station_id=…&date=YYYY-MM-DD`, or
  `/api/timeshift/tracks/export`.
- Segments: run `ffprobe` on each file, then `ffmpeg -v error -i F -f null -`
  to find decode errors. Compare the audio duration with wall time.
- Cross-check titles with the site's own now-playing API, or with
  `curl -H 'Icy-MetaData: 1'`.

## 6. Stop and clean up

- Stop recordings through the API, then stop the server task.
- Kill leftover FFmpeg processes by PID. With `pkill -f`, use a bracket pattern
  (`'[f]fmpeg .*'"$D"`), because an unbracketed pattern also matches, and kills,
  your own shell.
- Keep the data only if the user wants it.

## Rules

- Keep everything local: no Archive.org, S3 or FTP uploads and no shares.
- Keep request rates modest.
- The user decides whether recording a given stream is lawful.
