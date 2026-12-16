# OASA VPS Deployment, Verification Results & Improvement Recommendations

**Date:** 2026-12-16  
**Target Host:** `<vps-ip>` (Debian GNU/Linux 13 `trixie`, 1 vCPU, 1.9 GiB RAM, 38 GiB disk)  
**Deployed Commit:** `5fc87de` (`origin/main` — *Serialize interrupted removal snapshots*)

---

## 1. Overall Results Summary

### 1.1 Repository & Local Workspace Reconciliation
Before deploying to the VPS, all local copies were compared against GitHub (`https://github.com/4r04x4t/oasa.git`):
- **`origin/main` (`5fc87de`)**: Latest upstream state. PR #10 (`settings-telegram`) was already merged (`f41325c`), followed by **48 additional commits** (PRs #11–#15 and subsequent offload/retention, FLAC repair, CI gate, live track timing, and status-title recovery fixes).
- **`~/oasa-work/integration`**: Was on branch `settings-telegram` (`9752f65`, 48 commits behind `origin/main`, plus 1 unmerged commit containing `HANDOFF.md` and `.claude/skills/`). Synced to `origin/main` (`5fc87de`) for the VPS build.
- **`/home/ot4/Documents/onlineaudiostreamarchiver`**: Not a git repository; an older Dec 9–10 snapshot of the Go code, though it still holds the uncommitted legacy Python fixes (`app/metadata_tracker.py`, `app/exporter.py`).

### 1.2 VPS Deployment & Toolchain
The VPS was previously an empty base Debian 13 installation with only `sshd` and `chronyd` running.
- Installed dependencies via `install.sh --install-deps --language hu -y`: `ffmpeg` (7.1.6 with `libopus`, `libmp3lame`, `flac`), `golang-go` (1.24.4), and `gcc` (14.2.0).
- Built `/usr/local/bin/oasa` natively on the VPS with `CGO_ENABLED=1` and `-tags sqlite_fts5`.
- Configured `oasa.service` (`systemd`, running as unprivileged user `oasa`, listening on `127.0.0.1:8000`, data in `/var/lib/oasa`, config in `/etc/oasa/oasa.env` mode `0640`).

### 1.3 Live Multi-Stream Verification (6 Concurrent Streams)
Six diverse streams were configured with 5-minute segments (`segment_minutes: 5`) to validate every capture path simultaneously:

| ID | Station | Stream / Codec | Mode | Status | Indexed Segments (2h) | Metadata Log Rows (2h) |
|---|---|---|---|---|---|---|
| 1 | **Park FM** | MP3 320 kbps (ICY) | `bypass` | `ok` (`recording`) | 24 (`120.00 min`) | 40 |
| 2 | **Danubius Radio** | MP3 320 kbps (ICY) | `bypass` | `ok` (`recording`) | 24 (`120.00 min`) | 77 |
| 3 | **Radio Record** | AAC-LC 96 kbps (ICY) | `bypass` | `ok` (`recording`) | 24 (`120.00 min`) | 72 |
| 4 | **Europa 2** | MP3 128 kbps | `metadata` only | `ok` (`tracking`) | N/A | 38 (+ `1.3 KB` `.txt`) |
| 5 | **Danubius Radio (FLAC)** | Ogg FLAC (re-encoded to standalone FLAC) | `bypass` (extra) | `ok` (`recording`) | 24 (`116.60 min`) | 64 |
| 6 | **Radio Record (HLS 112k)** | HLS `.m3u8` AAC 112 kbps | `bypass` (extra) | `ok` (`recording`) | 24 (`120.00 min`) | 71 |

**Observed Resource & Media Integrity Metrics:**
- **CPU & Throughput:** `2.48%`–`2.53%` steady-state CPU on 1 core across all 6 streams (`~2,007 kbps` input, `~1,907 kbps` output). Opus level-10 encoder benchmark: `43x` real-time on 1 core.
- **Memory & Storage:** `478 MiB` RSS of `1.9 GiB` RAM. At ~20 GB/day across 6 streams and `~31 GB` free (`37.1h` left < `72h` threshold), `storage_status` accurately switched to `"warning"`.
- **Container & Header Integrity (`ffprobe`):**
  - Finalized FLAC segment (`segment-000000000.flac`): valid standalone `flac` (`44100 Hz`, stereo, `300.095s`, `1065 kbps`).
  - Finalized HLS segment (`segment-000000000.aac`): valid `aac` (`44100 Hz`, stereo, `297.196s`, `113 kbps`).
  - Clip exports (`POST /api/exports/slice`): `copy` MP3 (`29.99s`) and `opus` from FLAC (`20.01s`) both completed cleanly and passed `ffprobe`.
- **Stream Finder & Observer:** `POST /api/stream-finder` on `https://parkfm.hu/` discovered both `/live.mp3` (320 kbps, ICY sample) and `/stream.mp3` (192 kbps); keyword search `"Danubius"` returned `Danubius Rádió`; `POST /api/observer/servers` added the Icecast host cleanly.
- **Long-Run Soak (2 Hours Completed):** `oasa.service` ran continuously for 2h 02m without crashes (`unindexable: 0`). On `Danubius Radio (FLAC)`, `media clock diverged from observed UTC` triggered cleanly at `13:09:06`, salvaged the partial segment (`salvaged: 1`), and reconnected in 1s.

### 1.4 External Integrations Status
- **Telegram (`<telegram-bot>`):** Active in `polling` mode, restricted to the configured allowlist/admin user. Before sending `/start` to `<telegram-bot>`, `POST /api/telegram/test` returned *"The test message could not be delivered"*; after sending `/start`, `POST /api/telegram/test` returned `{"status":"sent"}` and delivered the test alert.
- **Archive.org:** S3 keys configured (`uploads/overview` reports `archive_configured: true`, `keys_set: true`, queue `idle`; pause/resume verified). Public auto-upload remains disabled on live radio stations for rights safety.
- **Cloudflare (via `cf` CLI / Wrangler):**
  - Created private R2 bucket `oasa-soak-test` (`EEUR`, `Standard`).
  - Verified Workers AI `@cf/google/gemma-4-26b-a4b-it` via `cf ai run` (`1.009` neurons).
  - *Limitation:* `cf` uses a short-lived 1-hour OAuth token that lacks `user:tokens` permission (`403 Forbidden`), so it cannot mint static R2 S3 keys (`OASA_S3_ACCESS_KEY`/`OASA_S3_SECRET_KEY`) or a static `OASA_WORKERS_AI_TOKEN` for `/etc/oasa/oasa.env`.

---

## 2. What Is Worth Fixing & Improving

### Priority 0 — Immediate Operational & Configuration Fixes (Fixed in `vps-report-fixes`)

1. **[Fixed] Graceful Startup When Only One Workers AI Variable Is Set**
   - *Observed:* Setting `OASA_WORKERS_AI_ACCOUNT` without `OASA_WORKERS_AI_TOKEN` caused `oasa` to exit immediately (`status=1/FAILURE`), triggering systemd restart loops.
   - *Fix:* `parseTranscriptionSettings` now logs a warning, clears both fields, and disables Workers AI at startup instead of exiting, while `/api/settings` validation continues to reject incomplete pairs.

2. **[Fixed] Improve `POST /api/telegram/test` Error Feedback**
   - *Observed:* When an admin had not yet sent `/start` to the bot, `/api/telegram/test` returned a generic `"The test message could not be delivered"` without explaining why (`telegram.Client.call` also discarded Telegram's `description`).
   - *Fix:* `telegram.Client.call` now preserves Telegram's rejection description, and `sendTelegramTest` logs the error and returns an actionable `/start` hint when Telegram reports `"can't initiate conversation"`, `"chat not found"`, or `"bot was blocked"`.

3. **[Fixed] Fix `POST /api/stations` Validation for `mode: "bypass"`**
   - *Observed:* In `internal/server/stations.go`, `stationSettings.valid()` passed a hard-coded `"transcode"` argument to `recorder.LegacyEncoding("transcode", request.TranscodeCodec, request.Bitrate, "mp3")`, causing valid `mode: "bypass"` requests without `transcode_codec`/`bitrate` to fail with a generic `"Invalid station details"`. Omitted `retention_days` (`0`) also failed with the same generic error.
   - *Fix:* `bypass` mode now defaults omitted `transcode_codec`/`bitrate` to `"mp3"`/`"192k"` (and `createStation` defaults omitted `retention_days` to `30`), and `valid()` returns field-specific error messages.

4. **[Fixed] Supply Custom Identifiers via `install.sh --env-file` & Reverse-Proxy Docs**
   - *Observed:* `oasa` enforces loopback-only binding (`127.0.0.1:8000`) and generated random admin credentials when `/etc/oasa/oasa.env` did not exist.
   - *Fix:* Added `install.sh --env-file FILE` (with readability and loopback `OASA_LISTEN` checks), a reverse-proxy hint on completion, and Caddy/token/credential documentation in `docs/experimental-go.md` and `docs/experimental-go.hu.md`.

---

### Priority 1 — Repository & Codebase Hygiene

5. **Reconcile Local Repositories & Legacy Python Fixes**
   - *Observed:* Three separate locations existed (`origin/main`, `~/oasa-work/integration` on `settings-telegram`, and `/home/ot4/Documents/onlineaudiostreamarchiver` with uncommitted Python fixes).
   - *Recommendation:* Merge or cherry-pick `HANDOFF.md` and `.claude/skills/` (`9752f65`) into `main` if still wanted, and either commit or archive the Python fixes in `app/metadata_tracker.py` and `app/exporter.py` so no work is stranded outside git.

6. **Daily TXT Tracklist Output (By Design — Documented)**
   - *Observed:* On disk, `recordings/<slug>/metadata/YYYY-MM-DD.txt` is written only for titles-only (`capture=metadata`) stations, whereas audio-recording stations log to SQLite `metadata_logs` and generate the same TXT (`track list only` or `with timestamps`) on demand via **Archive → Titles of the day as a text file** or `/metalog`.
   - *Action Taken:* Documented explicitly in `docs/experimental-go.md` and `docs/experimental-go.hu.md`.

---

### Priority 2 — Feature & Quality Enhancements

7. **Stream Finder Coverage for JS-Rendered Sites & Station Catalogs**
   - Sites using client-side JS to construct stream URLs (e.g., `danubiusradio.hu`) or multi-channel catalogs (e.g., `radiorecord.ru`) are not fully discovered by static HTML scanning. Adding lightweight JSON/catalog extractors for common player patterns would improve discovery.

8. **Real-Service End-to-End Tests (with Static Tokens)**
   - Once static Cloudflare R2 S3 keys and a Workers AI API token are added to `/etc/oasa/oasa.env`, run live verification for:
     - R2 `r2-free` cap tracking, offload, and encrypted database backups against `oasa-soak-test`.
     - Workers AI real-audio transcription (including speech-over-music-bed accuracy) and LLM summarization.
     - Archive.org `check_limit` and Metadata Write API using a dedicated throwaway test item.

9. **CI & Test Suite Speed**
   - `internal/server` tests remain the slowest part of the Go gate (10–15 minutes on loaded machines). Splitting or parallelizing slow timer-based tests and ensuring the GitHub Actions CI gate runs with `sqlite_fts5` and `ffmpeg` keeps `main` continuously verified.

---

## 3. Accessing Credentials & Supplying Custom Identifiers at Install Time

### 3.1 Accessing Generated Admin Credentials
When `install.sh` runs on a fresh host without an existing `/etc/oasa/oasa.env` or `--env-file`, it generates a one-time random administrator account and writes it to `/etc/oasa/oasa.env` (permissions `0640`, owned by `root:oasa`):
- **Inspect on the VPS:**
  ```bash
  ssh root@<vps-ip> 'grep OASA_ADMIN /etc/oasa/oasa.env'
  ```
- **Connect to the Web UI (loopback-only):**
  ```bash
  ssh -N -L 8000:127.0.0.1:8000 root@<vps-ip>
  # Open http://127.0.0.1:8000/ in your browser
  ```
- **Post-login hardening:** After signing in for the first time, change the administrator password in the Web UI and delete the `OASA_ADMIN_ID` and `OASA_ADMIN_PASSWORD` lines from `/etc/oasa/oasa.env`.

### 3.2 Supplying Your Own Identifiers & Keys During Installation
`install.sh` never overwrites an existing `/etc/oasa/oasa.env`. To deploy with your own pre-chosen admin identifier, password, and integration keys from the start:

1. **Create an env file (for example `my.env`) with placeholders replaced:**
   ```bash
   cat <<'EOF' > my.env
   OASA_STORAGE=/var/lib/oasa
   OASA_LISTEN=127.0.0.1:8000
   OASA_LANGUAGE=hu
   OASA_SECURE_COOKIES=false

   # Custom initial admin (identifier must be exactly 16 characters, password >= 12 bytes)
   OASA_ADMIN_ID=<16-char-admin-id>
   OASA_ADMIN_PASSWORD=<12+-byte-password>

   # Optional integrations (replace placeholders with real values)
   OASA_TELEGRAM_TOKEN=<bot-token>
   OASA_TELEGRAM_MODE=polling
   OASA_TELEGRAM_USERS=<telegram-user-id>
   OASA_TELEGRAM_CHATS=<telegram-chat-id>
   OASA_TELEGRAM_ADMINS=<telegram-admin-id>
   OASA_ARCHIVE_ACCESS_KEY=<ia-s3-access-key>
   OASA_ARCHIVE_SECRET_KEY=<ia-s3-secret-key>
   OASA_WORKERS_AI_ACCOUNT=<cf-account-id>
   OASA_WORKERS_AI_TOKEN=<cf-api-token>
   EOF
   ```
2. **Run the installer with `--env-file`:**
   ```bash
   sudo ./install.sh --install-deps --language hu --env-file my.env -y
   ```
   The installer installs `my.env` to `/etc/oasa/oasa.env` (mode `0640`, `root:oasa`) and starts `oasa.service` with your custom credentials.
3. **Optional setting pinning:** Add `OASA_LOCKED_SETTINGS=OASA_TELEGRAM_TOKEN,...` if you want environment-supplied keys to remain locked against edits in the Web UI.
