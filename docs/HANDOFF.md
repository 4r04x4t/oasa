# OASA: status report and handoff prompt

Written 2026-12-10. It has three parts:

- Part 1: what was done.
- Part 2: what still needs doing.
- Part 3: a self-contained prompt for another programming model.

---

## Part 1: What was done

### Where everything is

| What | Where |
|---|---|
| Repository | https://github.com/4r04x4t/oasa (private, Go) |
| Branch | `settings-telegram`, pushed at `c429431`, 71 commits since `ce95d7a` |
| Pull request | https://github.com/4r04x4t/oasa/pull/10 (to `main`; open, mergeable; no CI in the repo) |
| Working checkout | `~/oasa-work/integration` (on `settings-telegram`, remote `github`) |
| Specs and research | `~/oasa-work/specs/` (`_addendum.md`, the per-feature `*.json`, `_critique.json`, `_archiveorg_limits.json`, `_go_txt_audit.md`, `_side_integration.json`) |
| Live test reports | `~/oasa-work/live/REPORT.md` and `discovery.json` (5 radio sites, 11 streams) |
| Project skills | `.claude/skills/` in the repository (`oasa-gate`, `oasa-i18n`, `oasa-live-test`, `oasa-feature-queue`) |
| This file | `docs/HANDOFF.md` in the repository |
| Legacy Python fixes | `~/Documents/onlineaudiostreamarchiver/app/metadata_tracker.py` and `app/exporter.py`, not under git; originals in `~/oasa-work/legacy-backup/` |

### Features delivered (all in PR #10)

1. **Settings page** for every runtime setting (144 keys).
   - Saved values override the environment. `OASA_LOCKED_SETTINGS` pins settings to the environment.
   - Secrets are write-only, and protected changes need the current password.
   - Apply restarts the worker in-process and keeps sessions.
2. **Telegram:**
   - long polling or webhook;
   - allowed users and chats, admins, a downloads policy;
   - many commands (`/stations`, `/metalog`, `/uploads`, `/ia*`, `/search`, `/top`, `/limits`, …).
3. **Serverless and cloud:**
   - relays for Cloudflare, Vercel, Netlify, AWS Lambda, DigitalOcean, Google Cloud and Telegram Serverless;
   - a one-container cloud image (Cloud Run, DO App Platform);
   - `OASA_STATIONS` and `OASA_SERVERS`;
   - `deploy/FREE-HOSTING.md`.
4. **Recording:**
   - custom User-Agent per stream;
   - time zone (display only) and location per station;
   - HE-AAC profile detection;
   - multi-stream stations.
5. **Recorder fixes from the live test:**
   - an adaptive media-clock tolerance for HLS and Ogg FLAC;
   - lossless FLAC re-encode, with standalone segment headers;
   - final-index retries;
   - `_txlock=immediate`;
   - no source tags in segments;
   - unindexable and duplicate segments;
   - a choosable extra-stream slug.
6. **Titles and tracklists:**
   - titles-only stations (`capture=metadata`): the audio is read and discarded, nothing is written;
   - a TXT log per station and UTC day, in "track list only" or "with timestamps" format;
   - titles from ICY, in-band ID3, Ogg comments and HLS (DATERANGE/ID3);
   - dedupe across reconnects, burst back-dating, blanks end tracks;
   - artist/title order and ignore lists, track durations;
   - crash-safe single-writer TXT.
7. **Stream finder:**
   - HLS parsing fixes, multi-channel grouping with a filter, title detection;
   - http/https dedupe, directory relevance;
   - onlinestream.live as a third directory.
8. **Icecast/SHOUTcast server observation:**
   - mounts, listeners and titles from public status pages;
   - titles-only stations fed from status pages, with no audio connection.
9. **Archive:**
   - clip formats, including copy;
   - visual timeline;
   - Telegram downloads;
   - programme guide (EPG, scraped pages, XMLTV/JSON, ID3);
   - play-count statistics.
10. **Storage and uploads:**
    - S3-compatible and FTP/FTPS destinations;
    - Archive.org auto-update and auto-upload: one queue, `check_limit`, SlowDown backoff, item spacing, daily file cap, three-layer duplicate detection, 403 handling;
    - archive indexes and per-day metadata files (tracks.json, programmes, XMLTV, CUE, in-file tags);
    - encrypted backups and offload;
    - config and station export/import;
    - archive management (rename, delete, move);
    - an uploads dashboard with "Copy stream URL".
11. **Data and storage caps:**
    - local, per destination (with an R2 free-tier preset) and monthly data in and out;
    - actions at the cap: stop, delete-oldest (safe) or offload.
12. **Threads and rate limits:** every concurrency and rate constant is now a setting, with defaults unchanged; inbound and outbound limiters; Telegram pacing.
13. **Transcription:**
    - a Cloudflare Workers AI engine with a daily Neuron budget;
    - automatic per-station rules (speech, programmes, all);
    - SRT, VTT and JSON output;
    - full-text search (FTS5 with an FTS4 fallback).
14. **LLM summaries and translation:**
    - providers: Workers AI, a local OpenAI-compatible server, or the Claude API (paid, never auto-selected);
    - prompt-injection guards.
15. **Security hardening:**
    - authorization audit of every route and Telegram command;
    - viewers can log out and change their own password;
    - password lockouts;
    - `/share` only in private admin chats;
    - SSRF guard (`internal/netguard`) on title connections.
16. **Legacy Python tracker** (`app/metadata_tracker.py`): the TXT tracklist defects are fixed (encoding, NUL bytes, quote parsing, line breaks, per-day files, DB/TXT independence, locking, torn lines), and all 62 tests pass. **Not committed anywhere.**

### How it was verified

- **Gate green at HEAD:**
  - `gofmt -l` empty;
  - `go build`, `go vet`, `go test -timeout 45m ./...`;
  - `go test -tags sqlite_fts5 ./internal/server/...`;
  - `node --check` on the web JS;
  - `go test -race` on recorder, metadata, telegram, netguard, server, limits and transcribe.
- **Live runs on real streams:** Park FM, Europa 2, Danubius MP3 and FLAC, Kiss FM, and three Radio Record channels including HLS. The tracklists were cross-checked against each station's own now-playing data.
- **Upgrade test:** a database created by `ce95d7a` opens with HEAD. Migrations run once, the data is intact, and `integrity_check` passes.
- **Browser check** in English and Hungarian.
- **Reviews:**
  - a five-angle adversarial review (26 confirmed findings fixed);
  - the authorization audit (7 gaps fixed);
  - review and fix rounds for each feature.

### Not verified against real services (fakes only)

Archive.org, S3/R2, FTP, Telegram Bot API limits, Cloudflare Workers AI and the Anthropic API. Speech detection was tested on synthetic audio only. Nothing was tried with old FFmpeg builds.

---

## Part 2: What still needs doing

### A. Waiting on the user

1. Review and merge PR #10. Auto-fix watches it: review comments and conflicts wake the session.
2. Decide on the real-service tests below. Development uses the free tier only, so each needs an explicit OK.
3. Decide whether to commit the legacy Python fixes, either to https://github.com/4r04x4t/radioarchiver (marked obsolete) or into this repo's legacy app, or to leave them.

### B. Tests against real services (free tier only, each needs the user's OK)

1. **Cloudflare R2:** a private test bucket with the `r2-free` preset. Test S3 copies, backups, offload and the caps with real request counts, then delete the bucket. The `cf` CLI is signed in; the token expires daily.
2. **Workers AI:** one real one-minute transcription and one summary, about 100 of the 10,000 free daily Neurons. Confirm the request shape and the error codes (3040, 4006, 5035).
3. **Telegram:** the user enters a test bot token on the settings page. Then test polling and the commands (`/stations`, `/metalog`, `/uploads`, `/limits`, `/search`), the downloads policy, pacing, and `/ia_keys` deleting the message.
4. **Archive.org:** only with the user's own keys and a throwaway item, because uploads are public. Check `check_limit`, the identifier check, the Metadata Write API and `x-archive-queue-derive`.
5. **24-hour soak run** on real stations, local only: midnight TXT rollover, daily render, indexes and metadata files, retention, caps.

### C. Known gaps and follow-ups

1. Danubius Ogg FLAC titles aren't split into artist and title.
2. HLS titles already in the playlist window at connect are all stamped at connect time.
3. On bursting Icecast servers, ICY titles can lead the recorded audio by the connect-burst length (~26 s). This is documented; only titles replayed in the burst are back-dated. A fix would align titles to the recorder's burst anchor.
4. An observed server's station returns to status-page titles only on the next title change after recovery.
5. The stream finder can't read site channel catalogs (radiorecord.ru) or stream URLs that JavaScript builds (danubiusradio.hu).
6. Speech detection is unvalidated on real radio (speech over a music bed).
7. Segments recorded before the FLAC fix keep FFmpeg's broken headers. A one-off repair command could rewrite them, but never files already uploaded.
8. The cloud image (`Dockerfile.cloud`) and `install.sh` haven't been rebuilt and smoke-tested with the new features (fts5 build tag, new settings, new workers).
9. There is no CI. A GitHub Actions workflow could run the gate with ffmpeg installed and `-timeout 45m`.
10. The `internal/server` tests take 10–15 minutes on a loaded machine. Speeding them up or splitting the package would help.
11. The web UI has only an optional browser test (`OASA_BROWSER_TEST=1`, `internal/server/testdata/ui.js`). There is no automated browser test in the gate.
12. Downgrade notes are in the CHANGELOG's "Database changes in this release". Older binaries ignore the new tables, but some new status values are unknown to them.

---

## Part 3: Handoff prompt for another programming model

Copy everything between the lines.

---

You are continuing development of **OASA (Online Audio Stream Archiver)**, a Go 24/7 audio-stream archiver. It records internet radio streams with FFmpeg, keeps a timeline and tracklists, and offers a web UI, a Telegram bot, and uploads to Archive.org, S3 and FTP.

### Repository and environment
- Private repo: `https://github.com/4r04x4t/oasa`.
- Working checkout: `~/oasa-work/integration`, branch `settings-telegram`, remote `github`.
- Open PR: #10 to `main`. Do not merge it yourself.
- Toolchain: Go module `onlineaudiostreamarchiver` (`go 1.24`; the local toolchain is go1.27), CGO with `go-sqlite3`, FFmpeg/ffprobe 9.1 (native AAC encoder only), Node (for `node --check` only), and `jq`.
- OS: Linux. `/tmp` is a small shared RAM disk that other projects fill. **Never put bulky data in `/tmp`.** Export `TMPDIR=$PWD/.tmp` (listed in `.git/info/exclude`), and put live-test data under `~/oasa-work/`.
- The package layout is:
  - `cmd/oasa` (the worker) and `cmd/oasa-frontend` (the stateless frontend);
  - `internal/` packages: `server` (HTTP, Telegram glue, most features), `recorder`, `metadata`, `archive`, `settings`, `telegram`, `streamfind`, `observer`, `epg`, `internetarchive`, `destination`, `backup`, `usage`, `limits`, `transcribe`, `llm`, `aibudget`, `trackstats`, `netguard`, `useragent`, `i18n`;
  - web UI in `internal/server/web/`;
  - deployments in `deploy/`.

### Read first
1. `CHANGELOG.md` (Unreleased, especially "Database changes in this release").
2. `docs/experimental-go.md`, the operator guide. Its Hungarian twin is `docs/experimental-go.hu.md`.
3. `~/oasa-work/specs/_addendum.md`, the binding design decisions. Start with "Common rules for every feature".
4. `~/oasa-work/live/REPORT.md`, the live-test findings.
5. The project skills in `.claude/skills/` (in the repository): `oasa-gate`, `oasa-i18n`, `oasa-live-test`, `oasa-feature-queue`.

### Hard rules (from the project brief and the owner)
- **Safety:**
  - Never upload audio publicly unless the station's rights confirmation is stored. Archive.org uploads are public.
  - Management APIs stay admin-only; the default listen address stays `127.0.0.1:8000`.
  - Never use real credentials unless the owner explicitly authorizes it.
  - Secrets are write-only in the API and UI, and are never logged.
- **Free tier only during development.** No paid plans, no Infrequent Access on R2, no Workers Paid. Before creating any cloud resource, confirm it fits a free tier, and ask the owner. Tests use `httptest` fakes only. Never call real Archive.org, S3, FTP, Telegram, Cloudflare or Anthropic from tests.
- **Data safety:** never lose or corrupt recordings. Deletion goes through retention tombstones (`deleteBatch`), needs `OASA_RETENTION_DELETE`, and never removes anything not verified at its destination. Never overwrite a verified uploaded file.
- **Archive.org pacing:** one upload at a time per account, `check_limit` before each PUT, SlowDown backoff of 30 s to 30 min, and the daily file cap. The research behind this is in `~/oasa-work/specs/_archiveorg_limits.json`.
- **Translations:** every user-facing string (Go bot and API errors, `t("…")` in JS, `data-i18n` in HTML, settings labels and help) needs a Hungarian entry in `internal/i18n/hungarian.go`.
  - Keys must match the English byte for byte, including placeholders.
  - Use the formal tone (magázó): "Válasszon…", "Adja meg…".
  - Use the term "átirat" for transcript.
  - Grep before adding a key, because duplicate keys don't compile.
- **Schema changes:** new columns go through `migrateAddedColumns`/`addColumnIfMissing` in `internal/server/database.go`, and new tables use `CREATE TABLE IF NOT EXISTS`. Never alter legacy tables destructively. Migrations must be idempotent on existing databases.
- **Docs:** keep English and Hungarian docs in step. Add every change to `CHANGELOG.md` under `## Unreleased` (Keep a Changelog 1.1.0), with exactly one "Database changes in this release" entry. Document limitations honestly.
- **Tool use:** use `jq`, `sed` and `grep` for ad-hoc inspection, not Python helper scripts. Kill processes by PID or with bracketed patterns (`pgrep -f '[f]fmpeg …'`); an unbracketed `pkill -f` kills its own shell.
- **Git:** commit only when green. End every commit message with the attribution line your instructions specify. Push only when the owner asks. Never force-push. Never merge PRs.

### The gate (run before every commit)
```bash
export TMPDIR=$PWD/.tmp
gofmt -l ./cmd ./internal                      # must print nothing
go build ./... && go vet ./...
go test -timeout 45m ./... 2>&1 | grep -v '^ok\|no test files'
go test -timeout 45m -tags sqlite_fts5 ./internal/server/... 2>&1 | grep -v '^ok\|no test files'
for f in internal/server/web/*.js; do node --check "$f"; done
go test -race -timeout 45m ./internal/recorder/... ./internal/metadata/... ./internal/telegram/... 2>&1 | grep -v '^ok'
```
Don't skip or delete tests to get green. When you change behaviour on purpose, update the test and say so in the commit body.

### Live testing
Follow `.claude/skills/oasa-live-test/SKILL.md` in the repository:
- Build from a fixed commit into `~/oasa-work/<dir>`.
- Run your own instance on a free loopback port, with fresh local test credentials in a mode-600 `env.test` (a 16-character identifier and a password of at least 12 bytes).
- Every request needs the header `Origin: http://127.0.0.1:<port>`.
- Real stream URLs are in `~/oasa-work/live/discovery.json`.
- The owner accepts the legal risk of recording these public streams locally. Keep everything local and never upload.

### Your task list, in priority order
1. **Keep PR #10 healthy.** Address review comments and merge conflicts: fix, gate, commit, push to `settings-telegram`.
2. **Add CI.** Add `.github/workflows/gate.yml`, which:
   - installs Go and ffmpeg;
   - runs the gate (with `-timeout 45m`, plus the fts5 build);
   - caches Go modules.

   Keep it free: GitHub Actions minutes on a private repo are limited, so run on `pull_request` and `push` to `main` only.
3. **Repair command for old FLAC segments:** a command that rewrites them as standalone files (reuse `internal/recorder/flacfinal.go`). It must skip any file the `segments` table records as uploaded or verified at a destination, and it needs a dry-run mode and tests.
4. **Align ICY titles on bursting Icecast servers** to the recorder's burst anchor (`absorbBurst` in `internal/recorder/manifest.go`), so titles no longer lead the audio by the burst (~26 s). Verify it live on Danubius MP3 against the FLAC mount's Ogg titles.
5. **Split Ogg FLAC titles** into artist and title (TITLE/ARTIST comments, or the `title_order` rules).
6. **Stamp HLS titles correctly at connect:** use the EXT-X-PROGRAM-DATE-TIME/DATERANGE start times instead of the connect time.
7. **Rebuild and smoke-test the cloud image** (`Dockerfile.cloud`, `deploy/cloud/`) and `install.sh` with the new build tag `sqlite_fts5` and the new settings, locally with Docker. Do not deploy anywhere.
8. **Speed up the `internal/server` tests:** find the slowest with `go test -json`, then parallelize or shorten timers. Do not weaken them.
9. **Only with the owner's explicit OK, tests against real services, free tier only:** an R2 bucket, one Workers AI call, a Telegram test bot (the owner enters the token), Archive.org with a throwaway item and the owner's keys.

### How to report
After each task, state:
- what changed (files and commits);
- what you verified, with real command output;
- what remains unverified;
- anything that needs the owner's decision.

Never claim something works unless you ran it.

---
