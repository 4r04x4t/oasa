# OASA – experimental Go version

Magyarul: [experimental-go.hu.md](experimental-go.hu.md)

**Not ready for production.** The recorder, recovery and the deployment
boundaries are experimental; short local tests do not prove continuous
operation. The old Python server is not safe for public use.
Do not run the two versions on the same data store at the same time.

## Installation

`install.sh` installs OASA on Linux as a systemd service. Run it from the
source directory; `./install.sh --help` lists the options.

```sh
./install.sh --dry-run          # print every step, change nothing, no root needed
sudo ./install.sh               # install or upgrade
sudo ./install.sh --uninstall   # remove service and program, keep data
```

What it does:

1. Checks for FFmpeg and ffprobe with the `libopus` and `libmp3lame`
   encoders, Go 1.24+ and a C compiler. Missing packages are only installed
   with `--install-deps` (apt, dnf or pacman); otherwise it stops and says
   what is missing. `--binary FILE` installs a prebuilt binary instead of
   building.
2. Builds `oasa` with CGO (as the invoking user when run with `sudo`).
3. Creates the `oasa` system user (no login shell), `/var/lib/oasa` (mode
   0750, owned by `oasa`) and `/etc/oasa` (0750, `root:oasa`).
4. Installs the binary to `/usr/local/bin/oasa`, replacing it atomically.
5. Creates `/etc/oasa/oasa.env` (0640, `root:oasa`) **only if it does not
   exist**, with the data store, the listen address, the FFmpeg paths, the
   language (`--language CODE`) and `OASA_SECURE_COOKIES=false`. For a new,
   empty data store it generates a 16-character administrator identifier and
   a 24-character password, writes them to the file and shows them once.
   With an existing database (for example a migrated one) no administrator
   is generated.
6. Writes `/etc/systemd/system/oasa.service` from
   [deploy/oasa.service](../deploy/oasa.service) with the chosen paths and
   user (hardened: `NoNewPrivileges`, `ProtectSystem=strict`, `ProtectHome`,
   write access only to the data store, no capabilities, a system-call filter
   and no access to kernel settings), with the daily backup timer, enables and
   starts it (not with
   `--no-start`), and waits until it answers on the listen address.

Running it again upgrades: the binary and unit are replaced and the service
restarted; the data store and configuration are kept unchanged. Options that
you do not give again keep their installed values: `--prefix`,
`--config-dir` and `--user` come from the installed unit, the data store and
listen address from `OASA_STORAGE` and `OASA_LISTEN` in `oasa.env`. The unit
therefore also follows a data store that you changed in `oasa.env`. Another
`--data-dir` than the one in `oasa.env` is refused. After `--uninstall` the
unit is gone, so give `--prefix`, `--config-dir` and `--user` again. Uninstalling
never deletes recordings, the database or the configuration; it prints their
paths. Options: `--prefix`, `--data-dir`, `--config-dir`, `--user`,
`--listen` (loopback only), `--language`, `--env-file FILE`, `--binary`, `--install-deps`,
`--no-start`, `--dry-run`, `--root DIR` (stage into a directory without user,
ownership or systemd changes, for packaging and tests) and `-y`.

The unit's `ProtectHome` hides `/home`, `/root` and `/run/user` from the
service, so the installer refuses a `--data-dir` or `--prefix` there. If the
large disk is mounted on `/home`, bind-mount a directory of it, for example
`/home/radio/oasa` to `/srv/oasa`, and install with `--data-dir /srv/oasa`.
Your own drop-in (`systemctl edit oasa`) with another `ProtectHome` value
lifts the refusal and survives upgrades.

### Upgrading, going back and local backups

Before an upgrade restarts the service, the installer copies the database to
`local-backups` in the data directory, and it keeps the replaced program as
`/usr/local/bin/oasa.previous`. If the new version does not work:

```sh
sudo install -m 0755 /usr/local/bin/oasa.previous /usr/local/bin/oasa
sudo systemctl restart oasa.service
```

If the older program then refuses the database, or data is wrong, also
restore the copy made before the upgrade (below).

The timer `oasa-backup.timer` copies the database every day with
`oasa backup DIR [--keep N]`; the newest 14 are kept. The command works while
OASA runs, checks the copy and writes it readable only by the service user,
because it holds password hashes and saved keys. These copies are on the same
disk as the data, so they do not protect against losing that disk: copy them
to another computer, or set up the encrypted S3/FTP backups
([Database backups](#database-backups)). Recordings are not part of them. To
make a copy now: `sudo systemctl start oasa-backup.service`.

To restore a copy:

```sh
sudo systemctl stop oasa.service
sudo mkdir /var/lib/oasa/before-restore
sudo sh -c 'mv /var/lib/oasa/data.db* /var/lib/oasa/before-restore/'
sudo install -o oasa -g oasa -m 0600 \
  /var/lib/oasa/local-backups/oasa-YYYYMMDDTHHMMSSZ.db /var/lib/oasa/data.db
sudo systemctl start oasa.service
```

What was saved after the copy was made is missing from the database.

### Monitoring

`GET /healthz` needs no login and gives no details: `200 ok`, or
`503 unhealthy` when the database cannot be read, FFmpeg or ffprobe is
missing, free disk space is low, or a station that should be recording
delivers nothing. An answer is reused for 15 seconds. Point an uptime monitor
at `https://your-host/healthz`: it also notices that the server itself is
down, which no alert sent by OASA can. For OASA's own alerts about
recordings, disk space and backups, set `OASA_TELEGRAM_ALERT_CHATS`.

`oasa version`, the startup line in the journal and `version` in
`/api/health` name the commit that is running (a container image, built
without the Git history, says `unknown`).

### Credentials and first login

When `install.sh` installs onto an empty data store without `--env-file`, it
generates a one-time administrator account and writes it to `/etc/oasa/oasa.env`
(mode `0640`, owned by `root:oasa`). Inspect it with:

```sh
sudo grep OASA_ADMIN /etc/oasa/oasa.env
```

Connect to the loopback-only web interface from another computer over an SSH
tunnel:

```sh
ssh -N -L 8000:127.0.0.1:8000 root@SERVER
```

Then open `http://127.0.0.1:8000/`. After the first login, change the password
in the interface and delete the `OASA_ADMIN_ID` and `OASA_ADMIN_PASSWORD` lines
from `/etc/oasa/oasa.env`. Further settings go into `/etc/oasa/oasa.env`,
followed by `sudo systemctl restart oasa`.

To give somebody else a login without administrator rights (they can view,
play and download, but not change, delete or publish anything), stop the
service and run `oasa add-user` as the service user with `OASA_STORAGE`,
`OASA_USER_ID` (exactly 16 characters) and `OASA_USER_PASSWORD` (12 to 1024
bytes) in the environment. They can change their password in the interface, but
not their identifier.
`oasa remove-user` with `OASA_STORAGE` and `OASA_USER_ID` takes the login back;
the identifier cannot be used again. Both are recorded in the audit log and
never change an administrator.

### Supplying your own identifiers and keys at install

`install.sh` never overwrites an existing `/etc/oasa/oasa.env`. To install with
your own initial administrator (`OASA_ADMIN_ID` of **exactly 16 characters**
and `OASA_ADMIN_PASSWORD` of at least 12 bytes) and integration keys, pass
`--env-file my.env` (or pre-create `/etc/oasa/oasa.env` with mode `0640`):

```sh
cat <<'EOF' > my.env
OASA_STORAGE=/var/lib/oasa
OASA_LISTEN=127.0.0.1:8000
OASA_LANGUAGE=en
OASA_SECURE_COOKIES=false
OASA_ADMIN_ID=<16-char-admin-id>
OASA_ADMIN_PASSWORD=<12+-byte-password>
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
sudo ./install.sh --install-deps --env-file my.env -y
```

To prevent the web interface from overriding environment-supplied settings,
list their keys in `OASA_LOCKED_SETTINGS` (comma-separated).

### Cloudflare tokens

A `cf` or `wrangler` OAuth login cannot create long-lived tokens. To connect
Workers AI or R2 directly to OASA, create a scoped API token (Workers AI
read/run) and R2 S3 API keys in the Cloudflare dashboard (**R2 → Manage API
tokens**) and put them in `/etc/oasa/oasa.env`.

### HTTPS reverse proxy (Caddy)

For remote HTTPS access and Telegram webhooks, put a reverse proxy in front of
`127.0.0.1:8000`:

```caddyfile
example.com {
    reverse_proxy 127.0.0.1:8000
}
```

and set in `/etc/oasa/oasa.env` (or on the settings page):

```sh
OASA_SECURE_COOKIES=true
OASA_TRUSTED_PROXIES=127.0.0.1
```

Without `OASA_TRUSTED_PROXIES` every visitor counts with the address of the
proxy, so a stranger's five failed logins in a minute keep everyone from
logging in until the minute has passed. With it, OASA takes the visitor's
address from the `X-Forwarded-For` header, which Caddy sets by itself: from the
right, the first address that is not a trusted proxy. The setting takes up to
16 IP addresses or CIDR ranges, separated by commas; a range of all addresses
(`/0`) is refused, and from any other peer the header is ignored. Name only
proxies that add the address they see to that header, and never a range that
visitors can connect from, because they could then choose the address that
counts. Empty (the default) means that the connecting address counts.

### Daily title text files

On disk, `<OASA_STORAGE>/recordings/<slug>/metadata/YYYY-MM-DD.txt` is written
only for titles-only (`capture=metadata`) stations. For audio-recording
stations, the same daily TXT file (`track list only` or `with timestamps`) is
downloaded on demand from **Archive → Titles of the day as a text file**, or in
Telegram with `/metalog`.

Limitations: only Linux with systemd; tested by staging into a directory and
by starting the staged binary, not by a real system installation during
development.

## Building and running locally

Building requires Go 1.24, a C compiler and CGO (`go-sqlite3`).
FFmpeg and ffprobe are also required at runtime; the application does not
need a Python runtime. MP3 and Opus require the corresponding FFmpeg
`libmp3lame` and `libopus` encoders. Building and tests were run on Linux;
other operating systems or architectures have not been verified. Because of
CGO, the compiled binary may depend on the target system's C runtime and
architecture.

```sh
CGO_ENABLED=1 go build -o oasa ./cmd/oasa
go build -o oasa-frontend ./cmd/oasa-frontend
```

For a new, **empty**, protected data store, set `OASA_STORAGE` to an absolute
directory, `OASA_ADMIN_ID` to an identifier of exactly 16 characters and
`OASA_ADMIN_PASSWORD` to a unique password of at least 12 bytes in a
protected process environment, then start the `./oasa` program. There is no
built-in default password. Do not put secrets in version control or chat.
The default address is `127.0.0.1:8000`; `OASA_LISTEN` currently accepts
only a loopback address. The media tools can be selected with the
`OASA_FFMPEG` and `OASA_FFPROBE` variables.

`OASA_AUTOSTART=false` only disables the automatic selection of old stations
at startup; start requests that were saved persistently earlier are restarted
regardless. Creating a new station does not start recording.
Station settings can be edited, but their permanent ID cannot; a running
recording picks up the changes the next time it starts.
Do not use a live data store for trials.

### Development gate

The [Go gate](../.github/workflows/gate.yml) runs on pull requests and pushes
to `main`, on Ubuntu 24.04 with stable Go, CGO, a C compiler, FFmpeg/ffprobe
and Node.js. Go modules and build outputs are cached using `go.sum`.
Superseded runs on the same ref are cancelled. Each test command has a
45-minute timeout; the whole job has a 180-minute limit.

Run the same gate locally from the repository root with these tools installed:

```sh
set -eu
export CGO_ENABLED=1
export TMPDIR="$PWD/.tmp"
mkdir -p "$TMPDIR"
files=$(gofmt -l ./cmd ./internal)
if [ -n "$files" ]; then
  printf '%s\n' "$files"
  exit 1
fi
go build ./...
go vet ./...
go run honnef.co/go/tools/cmd/staticcheck@v0.8.2 -checks 'SA*,U1000' ./...
go test -timeout 45m ./...
go test -timeout 45m -tags sqlite_fts5 ./internal/server/...
go build -tags sqlite_fts5 ./...
for f in internal/server/web/*.js; do
  node --check "$f"
done
go test -race -timeout 45m $(go list ./... | grep -vE '/internal/(server|installer)$')
```

Tests use temporary stores and local fixtures, not a live archive. Leave
`OASA_TEST_S3_ENDPOINT`, `OASA_TEST_FTP_URL` and `OASA_UPDATE_GOLDEN` unset:
real-service tests and golden-file updates are not part of CI. No credentials
or cloud services are required. Test output is not filtered, so failures retain
their exit status and diagnostics. `.tmp` contains disposable local test files.

A separate browser job of at most 25 minutes uses Node.js 22, Playwright 1.65.2 and
its matching Chromium, installed explicitly with system dependencies. It runs
only the tests whose names begin with `TestBrowser`, with `OASA_BROWSER_TEST=1`
and a 15-minute test timeout, not the full suite again.
`TestBrowserArchivePlaybackAndSharing` is a smoke test in English and Hungarian,
one after the other: login/logout, settings persistence, station editing,
archive timelines, playback across segments, track boundaries, clip creation
and sharing, downloads and time zones. The other tests check single parts of the
interface in English. The app binds only to loopback, uses
synthetic audio and a temporary database with a random password, and rejects
non-fixture browser requests. Browser profiles, recordings and credentials
are not uploaded as artifacts.

Locally, install Playwright 1.65.2 globally and use Brave at `/usr/bin/brave`,
or set `PLAYWRIGHT_EXECUTABLE_PATH` to an explicitly installed compatible
Chromium. Then run:

```sh
OASA_BROWSER_TEST=1 go test -count=1 -timeout 15m \
  -run '^TestBrowser' -v ./internal/server/...
```

Chromium's temporary socket path must be short; if the checkout path is long,
point `TMPDIR` at a short symlink to the checkout's `.tmp` directory.

### Language

English is the default language of the web interface, the Telegram bot and
operator alerts. `OASA_LANGUAGE` chooses another default for all three:

| Code | Language | Code | Language |
|---|---|---|---|
| `en` | English | `it` | Italian |
| `hu` | Hungarian | `pl` | Polish |
| `cs` | Czech | `ro` | Romanian |
| `de` | German | `sk` | Slovak |
| `es` | Spanish | `ru` | Russian |
| `fr` | French | `uk` | Ukrainian |

In the web interface each user can also switch language in the header; the
choice is stored in that browser only. The guides are in English and Hungarian.
Except for English and Hungarian, the texts are machine translations that no
native speaker has checked yet; corrections are welcome in
`internal/i18n/CODE.json`. Every file there has the same texts, and a new
language needs its file, a line in `Languages` (`internal/i18n/i18n.go`), an
entry in the page's language list and its code in `install.sh`; the tests say
what is missing. API error messages are always
English (the web interface translates them for display), and server logs stay
English. Old records keep the language they were written in: for example, an
error message stored by an earlier version stays Hungarian.

### Web interface

The menu has five pages; on phones it is at the bottom of the screen. The
address names the page (`#listen`, `#setup-telegram`), so bookmarks and the
Back button work.

- **Stations** lists every station with a bar for today: the filled part was
  recorded (its lighter end is only finished with the current file), a thin line
  means that titles were received. Click a bar to play from that moment. The list is
  split into "Recording audio" and "Not saving audio"; **Record** and **Stop**
  act at once, and Record also switches a titles-only station to audio. The
  "…" menu has the station's settings (Edit), its address, renaming and
  deletion.
- **Listen** has the timeline of a day, the recorded files, the song titles,
  transcripts and clips. Drag over the timeline to choose a part, then play
  it, save it as a file or upload it.
- **Uploads** says what is being uploaded, switches the automatic upload of
  each station on and off, and lists finished days and uploads.
- **Search** also has the statistics.
- **Settings** has the settings in groups, the login details and the tools for
  storage, backups, guides, observed servers and the archive. Typed changes
  are counted until they are saved or undone; see
  [Settings page](#settings-page).

The upload status stays in view on every page: nothing is uploading (with the
next automatic upload), waiting, uploading with the percentage sent, paused or
failed. The percentage counts the bytes handed to the network; Archive.org's
own processing and the verification follow (see
[Uploads dashboard](#uploads-dashboard)).

These choices are kept in the browser, for this browser only: the language and
the colours in the header (Automatic, which follows the device, Light or Dark),
the zone in which times are shown and typed (see
[Station time zone and location](#station-time-zone-and-location)), and the
speed (0.75, 1, 1.25, 1.5 or 2 times) and the volume of the player.

The interface loads nothing from
other servers; its font (Atkinson Hyperlegible Next, SIL Open Font License) is
part of the program.

### Settings page

Admins find every runtime setting under **Settings**, in groups. A value
saved here overrides the environment (`oasa.env`). Each setting shows its
name and key, the field, the allowed range and the default, and its help. A
label says when the value is saved here, comes from the environment, can be
set in the environment only, or waits for Apply; without a label it is the
default.

**Finding a setting.** The search field above the groups finds settings of all
groups by name, key, help and group: every word must occur, and accents do not
matter. The buttons beside it list the settings that are saved here, come from
the environment or are not saved yet. The settings that are found can be
changed right there. The key of a setting is a link to it
(`#setup-OASA_LANGUAGE`), and the links under the open group lead to its parts.
On a phone a list field replaces the list of groups. Settings for tuning that
have their default value are folded under "More options"; the browser remembers
which groups you unfolded.

**Changing and saving.** What you type stays until you save it or press Undo,
also when the page refreshes itself; a dot marks the groups with unsaved
changes. "Use default" or "Use environment" fills in the value that applies
without the saved one. That is a change like any other: only **Save settings**
removes the saved value. A value that is refused is shown at its setting with
the reason, several at once, and nothing is saved until all are right. When a
password is needed, the page asks for it. Logging out removes the settings and
everything typed into them from the page. The settings of the group "Data and
storage caps" are changed in the form of the
[Data and storage](#data-and-storage-caps) panel; the list shows their values
with a link to it.

Saving checks the whole configuration
with the same rules as startup, including that the configured programs and
model files exist; **Apply now** then restarts the worker
in-process (recordings pause for a few seconds and resume; you stay logged
in). It is offered only while a saved value differs from the one the running
program uses, so setting a value back leaves nothing to apply. The caps and
`OASA_TRACK_STATS` take effect without it.

The next run starts only after the previous one's recorders and
background workers have stopped: a plain shutdown gives them 30 seconds, a
restart waits up to 90 seconds and logs which worker or station is slow, so
old and new workers never overlap. Downloads and players still connected are
cut off after 3 seconds in both cases. A background worker that ends with an
error while OASA runs is logged and started again after a pause of 1 second
up to 1 minute; recording is not interrupted. If saved values ever fail at
startup, the worker starts with the environment alone, and the page and the
server log show why. A database that another program keeps locked at startup
is not such a failure: the worker waits until it is free. A data
directory that another running OASA uses is different: the second one ends with
an error.

- Settings marked 🔒 (listen address, secure cookies, program paths,
  deletion, private-network stream finding, external transcription, the limit
  of failed logins, the length of logins and share links, the trusted proxies,
  all credentials and Telegram access lists) need your
  current password. Failed attempts stay counted when the changes are applied.
- Secrets (bot token, Archive.org keys, API keys, shared secrets) are
  write-only: the page shows whether they are set, never their value. "Show"
  shows only what you are typing now.
  Saved values, including secrets, are stored in the database in the data
  directory; protect it and its backups accordingly.
- Clearing the bot token turns the Telegram bot off, also when the token
  comes from the environment. The other Telegram settings stay stored and
  are ignored until a token is set again.
- The "Programme guide" group holds `OASA_EPG` (on by default; nothing is
  fetched until a source is added), `OASA_EPG_REFRESH` (default `6h`,
  `15m`–`168h`), `OASA_EPG_DAYS_AHEAD` (default 2, 0–14),
  `OASA_EPG_RETRY_MAX` (default `24h`, `15m`–`168h`),
  `OASA_EPG_CLIP_PADDING` (default 0, 0–600 seconds) and
  `OASA_EPG_ALLOW_PRIVATE` (🔒). `OASA_SCRAPER_USER_AGENT` (in "Stream
  finder") is the User-Agent for web pages OASA reads; see
  [Custom User-Agent](#custom-user-agent).
- `OASA_STORAGE`, the first administrator and `OASA_LOCKED_SETTINGS` come
  from the environment only. `OASA_LOCKED_SETTINGS` (comma-separated keys)
  pins settings to the environment, e.g. in managed deployments.
- A saved value is one line of at most 4,096 bytes; `OASA_STATIONS` and
  `OASA_SERVERS` may have 256 KiB, also in an imported configuration.
- The environment need not be valid on its own: if it is not, but is together
  with the saved values, the worker starts with both. That configuration is
  then also what it falls back to when values saved later fail at startup.
- `GET /api/settings` gives each setting with its definition (`kind`, `min`,
  `max`, `step`, `choices`, `default`), `fallback` (the value without the saved
  one, never for a secret) and `pending` (it waits for Apply).
  `POST /api/settings` takes `values`, `reset` (a list of keys) and `password`.
  The form and range of every value are checked before the password, the whole
  configuration after it; a refusal has `detail`, and, when it concerns certain
  settings, `errors` with the `setting` and `detail` of each. A key in both
  `values` and `reset` is refused.

### Telegram: polling, webhook or serverless

`OASA_TELEGRAM_MODE=polling` makes the worker fetch updates itself
(`getUpdates`): no public address, reverse proxy or webhook is needed, and
an update is confirmed to Telegram only after it was queued. With `webhook`
(default, as before) Telegram calls `OASA_TELEGRAM_WEBHOOK_URL` or
`OASA_PUBLIC_URL` + `/telegram/webhook`, which can be this server behind a
reverse proxy, the hybrid frontend or a serverless relay
([deploy/serverless](../deploy/serverless/README.md): Cloudflare Workers,
Vercel, Netlify, AWS Lambda, DigitalOcean Functions, Google Cloud and
Telegram Serverless). Telegram Serverless manages the webhook of its
bot, so that bot cannot use polling. Settings → Telegram shows the bot and
webhook status, registers the webhook and sends a test alert.

With a webhook, Telegram sends the messages of a chat one at a time and
repeats one until it is acknowledged. OASA therefore also acknowledges the
updates it refuses for good, such as plain text or a sender who is not
allowed; they are not queued. Only a wrong secret, or an inbox that cannot
store the update, makes Telegram send it again.

The sender of a refused command gets no answer, with polling as well. The
server log then names the user ID, the chat ID and the setting that does not
allow them, at most once an hour for the same sender. Look there when the bot
stays silent: a wrong ID in `OASA_TELEGRAM_USERS`, `OASA_TELEGRAM_CHATS` or
`OASA_TELEGRAM_ADMINS` does not appear in Settings → Telegram.

`OASA_TELEGRAM_ADMIN_ONLY` keeps more commands for admins, besides those that
always are, for example `search,uploads,stream`; empty (the default) adds none.
It takes any of `now`, `history`, `archives`, `timeline`, `jobs`, `clips`,
`days`, `day`, `metalog`, `transcript`, `search`, `programmes`, `top`, `plays`,
`usage`, `uploads`, `stream`, `servers`, `server`, `mount` and `stations`. It
also applies to commands that are still waiting for their answer, and other
users no longer get the buttons that lead to such a command. Changing it in
Settings needs your password, like the other access settings.

### Downloads through the bot

The bot can list and send finished clips and daily archive days:

- `/clips [PAGE]` lists finished clips, 8 per page, newest first, with
  numbered buttons (`/clips 2` is the second page).
- `/get JOB` sends one clip, for example `/get go-AbC123`.
- `/days ID [PAGE]` lists a station's archived days with their status,
  recorded time and gaps; a day's button opens it.
- `/day ID YYYY-MM-DD` shows a day's summary (UTC day), then sends the notes
  file and the audio, for example `/day 1 2026-12-09`. It sends at most 3
  files, transcripts and the like only when there is room; the others are in
  the web interface.
- `/metalog ID YYYY-MM-DD [tracklist|timestamps]` sends a day's titles as a
  TXT file, rendered from the database in the chosen format (default: the
  station's choice), for example `/metalog 1 2026-12-09 tracklist`.

Listing is open to every allowed user. `OASA_TELEGRAM_DOWNLOADS` decides who
gets files: `admins` (default) sends files only to admins and only in their
private chat with the bot; `users` sends them to every allowed user, also in
allowed groups; `off` sends none. `/get` is admin-only unless the setting is
`users`; `/day` always answers with the summary, and attaches files only when
the setting allows it. The setting needs the current password to change in
the settings page.

How a file is delivered:

1. As a Telegram document, if it is at most `OASA_TELEGRAM_FILE_LIMIT_MB`
   (default and maximum 50, counted as 50,000,000 bytes; Telegram does not
   accept larger files from bots) and the daily budget allows it.
2. Otherwise, the public Archive.org download link, if Archive.org has a
   verified copy (the link is also added to a document's message).
3. Otherwise, for an admin in a private chat and only when
   `OASA_PUBLIC_URL` is set, a share link that works for
   `OASA_SHARE_LINK_HOURS` (default 24, 1–168; 🔒). Share links are never
   posted in groups, because anyone who sees one can use it.
4. Otherwise, a short explanation.

Telegram stores every file the bot sends on its own servers, and in an
allowed group every member sees it, including members who are not allowed
users. Full-day audio is usually far above 50 MB (32 kbit/s Opus is about
345 MB a day), so expect links for day audio; the notes file is always small.

Cost: `OASA_TELEGRAM_DAILY_FILES_MB` (default 1000, 0 = no limit) caps the
bytes uploaded to Telegram per 24 hours; when it is used up, links are sent
instead. Telegram's file ID of every sent file is remembered, so sending the
same file again (to another chat, for example) needs no upload and does not
count. At most 20 files wait to be sent at a time.

Durability: the reply text is sent first, then each file in turn, one per
dispatcher tick; each is sent at most once. If the outcome of a send is
unknown (for example the connection broke), the file is marked
`delivery_uncertain` and never sent again automatically; ask again. If
Telegram refuses a file, or the file changed or disappeared before it was
sent, a short message says so. Before sending, the file must still be a
regular file of the recorded size (not a symlink); a same-size rewrite at the
same path is not detected. A file is sent while other bot replies wait, for at
most 10 minutes per file. The serverless relays and polling need no change.

Share links can now also be made for daily archive files: in the web
interface, Daily archive → Share (24 h) (admins), or
`POST /api/daily-archive/files/{fileID}/share` with `{"ttl_seconds": 86400}`
(60 seconds to 7 days). The button names the hours of `OASA_SHARE_LINK_HOURS`,
and a request without `ttl_seconds` gets them, too; links made before a change
keep their end. A link to a file that was removed after a verified
Archive.org upload redirects to Archive.org. Under "Create an audio clip" the
page lists the **active share links** to admins, also those made by the bot or
the API, by file, creation time and end of validity, with a **Revoke** button;
only hashes of the tokens are stored, so a link itself cannot be shown again.
The API is `GET /api/shares` and `DELETE /api/shares/{shareID}`. Re-rendering
a day removes its links, and expired daily links are deleted a day after they
expire.

Not tested against the real Bot API in the automatic tests (they use a fake
server): check by hand in polling mode that a 10 MB clip arrives as a
document, that a second `/get` of it re-uses the file ID, and that `/day` on
a full day sends the notes as a document and the audio as a link. Older
versions started again on the same database ignore the new tables; replies
that were still sending files stay unfinished there.

### Cloud containers

[deploy/cloud](../deploy/cloud/README.md) describes running OASA on Google
Cloud Run or DigitalOcean App Platform with `Dockerfile.cloud`: one
always-on instance, Telegram-first configuration through environment
attributes, stations declared in `OASA_STATIONS`, and cost-effective,
Archive.org-first archiving for containers without lasting storage.

For a smaller self-hosted image, `Dockerfile.alpine` builds the same worker
and frontend on Alpine Linux. It includes FFmpeg/ffprobe with the FLAC,
libmp3lame and libopus codecs used by OASA, runs as UID/GID 10001, persists
the database and recordings under `/data`, and has an HTTP frontend
healthcheck. It is a separate image; the Debian-based `Dockerfile.cloud` is
unchanged. Build and run it with an environment file containing your
configuration and first administrator credentials (keep that file private):

```sh
docker build -f Dockerfile.alpine -t oasa:alpine .
docker volume create oasa-data
docker run -d --name oasa --restart unless-stopped --stop-timeout 45 \
  --publish 127.0.0.1:8080:8080 --env-file ./oasa.env \
  --volume oasa-data:/data oasa:alpine
```

The interface is exposed on the host's loopback address only; use an SSH
tunnel or a separately secured reverse proxy for remote access. The named
volume is required to retain the archive across container replacement. Stop
gracefully with `docker stop --timeout 45 oasa`. The healthcheck only confirms
the local web frontend responds; it does not prove that a station is
recording. The image was built and smoke-tested locally, not deployed to a
container platform.

A declared station can also declare its programme guide sources (see
[Programme guide](#programme-guide-epg)), e.g.
`"epg":[{"kind":"xmltv","url":"https://guide.example/guide.xml.gz","config":{"channel":"radiox.hu"}}]`.
Each entry takes `kind`, `label`, `url`, `config`, `priority`, `refresh`
(e.g. `12h`), `enabled` and `user_agent`, at most 20 per station. Sources
are matched on kind, address and label (and on `config` when several share
all three, such as guide files without a label); one removed from the list is only
disabled, and its programmes are kept. `<OASA_STORAGE>/epg` (XMLTV files) is
not part of any backup.

For containers without a disk, combine an environment-declared destination
with database backups, restore at startup and segment offload with local
deletion; see [Backups and offload](#backups-and-offload).

### Free hosting

[deploy/FREE-HOSTING.md](../deploy/FREE-HOSTING.md) compares free options
(checked 2026-12-10): an Oracle Cloud Always Free VM for the recorder and
interface, Telegram long polling (no relay needed) or Cloudflare Workers for
webhooks, Archive.org for the public archive and Backblaze B2, Oracle Object
Storage or Cloudflare R2 for private copies. The recorder cannot run
serverless. Whether you may record and archive a broadcast is your own
responsibility.

## Existing data and restore

Before migrating, stop the old server **and all of its recorders**, then
make a verified backup of the entire data store. With SQLite WAL, use SQLite
online backup, or make the backup of the database and all associated WAL/SHM
files after a complete shutdown. Verify restoring from the backup. The Go
version's own locking does not stop the Python processes.

For an existing user, the Go service enables the account only after a
separate, offline password change: run the `oasa migrate-user` command with
the protected environment variables `OASA_STORAGE`,
`OASA_LEGACY_IDENTIFIER`, `OASA_LEGACY_PASSWORD` and `OASA_NEW_PASSWORD`.
The new password must be at least 12 bytes and differ from the old one. The
operation also changes the old user's password. Rolling back requires the
prior database and file backup. The old database may contain absolute file
paths; copying it to another location does not rewrite them by itself. Keep
the original paths, and verify the relocation separately before removing the
old data. Do not rely on the Go locking as a backup.

For ongoing protection, OASA can make encrypted database backups itself and
restore them at startup; they cover recordings only when segment offload is
on. See [Backups and offload](#backups-and-offload).

## Backups and offload

OASA can back up its database by itself and copy every recorded segment to
a private destination as soon as it is indexed. Both use the S3 or FTP
destination configured under [Private copies](#private-copies-s3-and-ftp)
(`s3` or `ftp`); nothing is ever made public. Status: Stations → Backups
and offload (admins), `backup_status`, `offload_status` and
`offload_pending` in `/api/health`, the health line of the web interface,
the Telegram command `/backups` (admins only, like `GET /api/backups`) and
alerts to the alert chats.

Only one OASA installation may use a destination prefix (`OASA_S3_PREFIX`
or the FTP folder): backup pruning and the re-index treat everything under
`backups/` and `segments/` as their own. Keep the bucket private; OASA never
sets public ACLs, but a bucket policy could still publish the objects.

These features are tested against in-process fake S3 and FTP servers only,
not against real providers.

### Database backups

| Setting | Default | Meaning |
|---|---|---|
| `OASA_BACKUP_DESTINATION` 🔒 | empty (off) | `s3` or `ftp` |
| `OASA_BACKUP_KEY` 🔒 | – | encryption passphrase, at least 32 characters |
| `OASA_BACKUP_INTERVAL` | `6h` | 15m to 168h |
| `OASA_BACKUP_KEEP` 🔒 | `7` | backups kept at the destination, 2 to 365 |
| `OASA_BACKUP_ON_SHUTDOWN` | `true` | best-effort backup when OASA stops |

A backup is an online SQLite snapshot (`VACUUM INTO`, recording continues),
compressed with gzip and encrypted with AES-256-GCM in 1 MiB chunks; the key
is derived from `OASA_BACKUP_KEY` with PBKDF2-SHA-256 (600,000 rounds).
Truncated, reordered or altered backups are refused. Backups are **always**
encrypted, because the database holds password hashes, the secrets saved on
the settings page (Telegram, Archive.org, S3, FTP) and share token hashes.
**If the key is lost, the backups cannot be used**: keep a copy outside
OASA (a password manager or the platform's secret store). A short or empty
key is refused at startup.

The object is `backups/oasa-YYYYMMDDTHHMMSSZ.sqlite.gz.enc`; next to it
OASA stores `backups/oasa-….config.json`, the configuration export without
secrets (see [Configuration export and import](#configuration-export-and-import)),
readable without the key. It still holds stream and programme source addresses
and User-Agents, which may contain provider tokens, so keep the bucket
private. After the upload the copy is verified (size and
checksum, or reading it back on FTP). An unchanged database is not uploaded
again (the run is listed as "unchanged, not uploaded"). After each verified
backup the oldest ones beyond `OASA_BACKUP_KEEP` are deleted together with
their configuration export; other objects are never touched, and the backup
a database was restored from is kept for 24 hours.

Backups run at the interval, on request (Stations → Backups and offload →
Back up now, or `/backup` for Telegram admins) and when OASA stops (not on a
settings restart, and not when the last backup is less than 5 minutes old;
at most 20 seconds, so a platform with a short grace period may cut it). A
backup needs free space of about twice the database in the data directory
(`<OASA_STORAGE>/.backup`, emptied at every start); on RAM-backed container
file systems this counts against memory. Two failed backups in a row, or
none within twice the interval, send one alert; the recovery sends another.

A backup covers the database only: titles, stations, settings, rules, the
archive index and job states. Recordings are covered only with segment
offload; clips, local day files and `<OASA_STORAGE>/epg` (XMLTV files) need
daily archive destinations or private copies to survive the loss of the
disk.

### Restoring at startup

`OASA_RESTORE_FROM` (environment only) restores at startup:

- `s3` or `ftp`: the newest backup;
- `s3:backups/oasa-20261210T060000Z.sqlite.gz.enc`: that backup;
- `s3:config` or a `.config.json` key: only the configuration, imported into
  a new database (stations, rules, settings; no history).

It acts only when `<OASA_STORAGE>/data.db` is missing; an existing database
is never replaced. An empty `data.db`, a database that appears during
restore, or a `data.db-wal` or `-shm` file without a database stops the
start for inspection. Publication requires hard-link support in the storage
directory; otherwise restore fails without replacing a file. The destination
must be configured in the environment (`OASA_S3_*` or `OASA_FTP_*`), and
`OASA_BACKUP_KEY` must be in the environment too, because saved settings are
not available before the restore. The backup is decrypted and checked with
`PRAGMA integrity_check` in a staging directory of the data store; its own
backup row is marked verified, a "restored" row is added and a re-index of
the offload destination is queued. Only this finished database is moved into
place, so a restore that is interrupted before then starts again from the
beginning at the next start. A configuration-only restore is imported into an
isolated staging database and published without overwriting an existing
database.

If the destination holds no backup, OASA logs "no backup found" and starts
with a new database. Any other failure (network, wrong key, damaged file)
is retried for up to 10 minutes, then the start fails and the process exits;
an empty database is never created while backups exist, so later backups
can never prune the good ones.

Use the same `OASA_STORAGE` path as before: segment paths in the database
are absolute (a warning is logged when they do not match). ICY metadata,
Telegram state, sessions and settings changed after the last backup are lost
on a restart without a disk; with offload, recordings made after the backup
come back through the re-index. In the cloud, `OASA_BACKUP_INTERVAL=1h` is
recommended.

Re-index reads each new remote segment back and checks its SHA-256 and size
before adding a remote-only row. This uses provider egress; missing, corrupt
or deletion-conflicted objects are reported and not indexed. Corrupt and
deletion-conflicted objects are counted under Backups and offload and named
in the server log; they do not keep the re-index running, so request a new
one after repairing them. After a network, provider or database error the
whole range is tried again with back-off (1 minute to 1 hour). A remote
deletion is also refused while any indexed offload references that object.

The daily archive waits for this re-index before it schedules or renders
anything, so a day or hour that is already due is not archived without the
recordings made after the backup. It waits at most 24 hours after the
restore, because a remote object that cannot be read keeps the re-index
open; then it continues with the recordings known so far. A re-index
requested later does not hold it.

Manual restore: stop OASA, move `data.db`, `data.db-wal` and `data.db-shm`
aside, and start once with `OASA_RESTORE_FROM=s3` (or
`s3:backups/oasa-….sqlite.gz.enc`).

### Segment offload

| Setting | Default | Meaning |
|---|---|---|
| `OASA_OFFLOAD_DESTINATION` 🔒 | empty (off) | `s3` or `ftp` |
| `OASA_OFFLOAD_BACKFILL` | `false` | also upload segments recorded before offload was turned on |
| `OASA_OFFLOAD_DELETE_LOCAL` 🔒 | `false` | delete verified local copies |
| `OASA_OFFLOAD_LOCAL_KEEP` | `1h` | how long after its end a segment stays local, 0s to 720h |
| `OASA_OFFLOAD_CACHE` | `1GiB` | space for segments downloaded again, at least 64MiB |
| `OASA_OFFLOAD_DELETE_REMOTE` 🔒 | `false` | delete remote copies after manual recording deletion |

Every finalized or salvaged segment is copied right after indexing, outside
the recorder (a failing destination never affects recording), to
`segments/<slug>/YYYY/MM/DD/<UTC start>_<milliseconds>_<f|s>_<sha256>.<ext>`
(UTC days, also for stations with another time zone). The SHA-256 is taken
from the local file first; the copy is verified by size and checksum (S3) or
read back (FTP). Network errors are retried with back-off (1 minute to 1
hour) for ever, and the local copy is kept meanwhile; a local file that
changed before the upload is marked failed. Only segments recorded after
offload was turned on are copied unless `OASA_OFFLOAD_BACKFILL=true`, which
uploads the whole archive and can take long and cost requests.

If you change the destination, new segments go to the new one. Segments still
waiting for the old destination keep their local copies and show "The
destination … is not configured"; they are uploaded when its settings are
back. Queued remote deletions wait in the same way.

With `OASA_OFFLOAD_DELETE_LOCAL=true` (for servers without lasting storage)
a verified local copy is deleted `OASA_OFFLOAD_LOCAL_KEEP` after the end of
the segment, through a crash-safe sequence that checks the remote copy
again. Before removing a local copy, OASA compares its SHA-256 with the
verified fingerprint and downloads the remote object to verify its SHA-256;
this incurs provider egress and request costs. A changed local copy is kept
and marked failed. A copy is kept while it is needed by an unfinished clip or
transcript, an Archive.org segment upload, an unfinished private copy, a
day the daily archive has not rendered yet, or while it is being played or
exported.

Segments stored only at the destination stay on the timeline (the segment
list's "Stored" column shows local, remote or downloaded) and in the index.
Playback, clips, daily archives, transcripts and Archive.org or private
uploads download them back to their original path first, with their
original checksum and modification time, at most two at a time. The browser
is never sent to the bucket. Downloaded copies are removed after
`OASA_OFFLOAD_CACHE_KEEP` (default `1h`, `1m`–`720h`) or
when they exceed `OASA_OFFLOAD_CACHE`, also after offload was turned off, as
long as a destination is configured. A clip or day file needs all its
segments at once, so it may exceed that limit while it runs. It fails with
"Not enough free disk space for the remote audio" before downloading
anything when the segments do not fit on the disk, or when they exceed
`OASA_OFFLOAD_CACHE` and would leave less than `OASA_DISK_MIN_FREE`; free
some space and retry it. Playback and exports of old audio
therefore cost egress and requests at the provider; prefer a provider with
free egress if you play old audio a lot. An object deleted outside OASA
makes its remote-only segment unplayable until the object is restored.
On Linux, hydration confines directory access to the recording root and
requires `/proc/self/fd` to publish a verified copy without overwriting.
If it is unavailable, hydration fails rather than falling back to unsafe
paths. Do not place untrusted bind mounts within the recording tree; processes
that modify its files outside OASA's coordination can still disrupt it.
If a removal was interrupted while its local file still exists, playback can
restore its state without an offload destination. Cancellation also attempts
this recovery immediately. If the local file is gone, recovery needs the
configured destination and a successful remote check.

When the oldest segment has waited longer than `OASA_OFFLOAD_BACKLOG_ALERT`
(default `1h`, `5m`–`168h`) for its upload, or an upload has failed, the
offload state says so and the alert chats get a message.

If the recordings volume is detached for a while, segments that become due
for removal then turn remote-only although their files are still on the
volume. OASA looks for such files when it starts and once a day, and treats
an unchanged one as a downloaded copy: it is checked against the remote copy
and removed. A file that differs is left alone.

Retention, storage-cap and daily local-source cleanup retain the remote
object and its segment index even with `OASA_OFFLOAD_DELETE_REMOTE=true`.
Explicit manual recording deletion can queue remote deletion when that
setting is true. Legacy pending automatic remote deletions are held for
operator inspection instead of being retried.

After a restore, and on request (Re-index from the destination, optionally
from a given day at most 400 days back), OASA lists the destination day by
day from the day of the last known upload (or two days before the restore)
and adds index rows for segments the restored database does not know, under
`<recordings>/<slug>/offloaded/`. Segments that the backup lists but that
were uploaded only after it was taken are linked to their copies when their
local files are gone; each of them is read back and checked first.

Recordings that an administrator deleted do not come back with a re-index,
although their remote copies are kept without `OASA_OFFLOAD_DELETE_REMOTE`;
a re-index cannot undo a deletion. A database restored from a backup made
before the deletion does not know about it and still lists the recordings.

### Configuration export and import

Settings → Export and import the configuration (admins), the Telegram
command `/config` (admins, private chat only) and the offline commands
`oasa config export [--include-secrets]` and
`oasa config import FILE [--dry-run]` export a JSON document
(`{"oasa_config":1,...}`) with the settings saved on the settings page and
every station with its options, extra streams (`parent`, `stream_label`),
daily archive rule (including `rights_confirmed_at`), programme sources,
retention (`{"days":30,"enabled":true}`) and recording intent. The
`stations` array can be used as `OASA_STATIONS` as it is. Saved passwords and
keys are left out unless they are requested with the current password; such a
file is marked `"contains_secrets": true` and the interface warns. The addresses
of streams and programme sources and the User-Agents are always included,
because OASA needs them to record. Some providers put access tokens in them, so
keep every export private.

The document also carries what `OASA_STATIONS` does not, outside the
`stations` array so that array stays usable as it is: `observed_servers`
(the observed Icecast and SHOUTcast servers, in `OASA_SERVERS` form) and
`station_options`, keyed by station slug, with `track_stats` (enabled,
`strip_qualifiers`, `min_seconds`, `ignore`), `transcription` (the automatic
transcription rule; its daily window is in UTC, `window_start_utc` and
`window_end_utc`), `llm` (automatic day summaries, translation targets,
summary language and whether summaries go into the notes) and
`observed_mount` (`server`, `mount` and `title_source`: the link to a mount of
an observed server; a mount this server has not seen yet is taken as offline
until a poll finds it). Only options
that differ from the defaults, or rules that were saved, are exported. The
station User-Agent, time zone, location, capture mode, title log format,
title order and title ignore list are part of each station.

A station with the `legacy` profile ("Station form settings") also carries
its recording mode: `mode` (`bypass` copies the stream unchanged,
`transcode` re-encodes it) and, with `transcode`, `transcode_codec` (`opus`,
`mp3`, `aac` or `flac`), `bitrate` (`16k` to `512k`) and, if any is set,
`sound` (see [Format selection](#format-selection)). `OASA_STATIONS` accepts the
same keys together with `"profile":"legacy"`; `transcode` without `sound`
resets the encoder choices. A document without `mode`,
such as one exported by an older version, leaves the mode of an existing
station as it is and creates a new station as an unchanged copy. Older
versions refuse a document with these keys.

Settings that only work together with a password or key are exported without
it: the bot name and the Telegram user, chat, admin and alert chat IDs, the S3
address and bucket, the FTP address and user name, the backup destination, the
external transcription API address and model, and the Workers AI account. When
a document without secrets is imported on a server where that password or key
is not set, these settings are skipped and everything else is imported; so is a
saved `OASA_STATIONS` that copies days to such an S3 or FTP destination (its
stations are in the document anyway). The preview lists them with their values,
so they can be entered on the settings page together with the password or key;
a restore with `s3:config` names them in the server log.

Settings that the importing server takes from the environment only
(`OASA_LOCKED_SETTINGS`; the cloud and Alpine images lock the listen address,
the secure cookies and two internal secrets) are skipped and listed as well.

Programs and files that the importing server does not have (`OASA_FFMPEG`,
`OASA_FFPROBE`, and `OASA_WHISPER_CLI` with `OASA_WHISPER_MODEL`), as in a
document from another machine, are skipped and listed in the same way, because
the next start would refuse them; this server keeps its own.

An import is previewed first (settings, stations, rules, observed servers
and station options that would change), then applied with the current password. It creates and updates;
it never deletes stations, recordings or files, and imported programme
sources are not marked as declared. Settings go through the same validation
as the settings page and take effect after applying them; unknown keys are
refused. Imported observed servers are not marked as declared. Station
options must name a station that exists or is created by the same import;
they are checked like the station forms, except that translation targets
are not checked against `OASA_LLM_TARGETS` of the importing server.

## Timeline, recording and sharing

A recording goes into a unique run directory; finalized FFmpeg segments are
indexed after verification. If the media clock and the observed UTC time
diverge, or recovery is incomplete, some files may remain unindexed. After an
incomplete recovery the stations table and Telegram `/stations` show
"Incomplete recordings need review", and the server log names the run
directories; the files stay where they are, and the next start tries again.
Timestamps are estimated arrival times, not authoritative broadcast times. A
clip cannot be exported across a gap; one export may be at most 12 hours and
256 segments.
Go recovery does not index, by guessing, old files that were not indexed
before and whose finalization is not verified; it keeps the existing old
index.

### Clip formats and original segments

Each clip ("Create an audio clip") has its own conversion settings, stored
with the job; jobs created before this option existed render exactly as
before (MP3 or Opus at 192 kbit/s, or FLAC).

| Format | Bit rates | Sample rates | Channels | Default |
| --- | --- | --- | --- | --- |
| MP3 | 64, 96, 128, 160, 192, 256, 320k | keep, 16, 22.05, 24, 32, 44.1, 48 kHz | keep, mono, stereo | 192k |
| Opus | 24, 32, 48, 64, 96, 128, 160, 192, 256k | keep only (Opus always plays at 48 kHz) | keep, mono, stereo | 96k |
| FLAC (lossless) | – | keep, 16, 22.05, 24, 32, 44.1, 48 kHz | keep, mono, stereo | – |
| Original (no re-encoding) | – | keep | keep | – |

`OASA_CLIP_FORMAT` (`mp3`, the default, `opus`, `flac` or `copy` for the
original) is the format that is chosen first in the clip form and used where a
clip names none: the bot's `/clip` and `/programme_clip`, the clips made from
search results, and API requests without `format`. Where the
recordings cannot be cut in the original format, and for programme clips, which
are always encoded, `copy` gives MP3.

MP3 at 24 kHz or less allows at most 160k, because the encoder would cap a
higher rate silently. With sample rate "keep" and a 22.05 or 24 kHz source,
a higher MP3 bit rate is capped by the encoder without an error. A source
with more than two channels is downmixed by FFmpeg for MP3 and Opus with
"keep".

**Original (no re-encoding)** cuts the recorded audio at audio frame
(packet) boundaries and joins the pieces without decoding, so it is the
cheapest choice in CPU time and the smallest file, with no quality loss. The
clip can start or end about 20–50 ms away from the chosen time per recording
boundary; MP3 can have a short artefact right after a cut (bit reservoir).
It needs every selected recording to use the same file format (checked when
the clip is requested) and the same codec, profile, sample rate, channels and
codec headers (checked by the worker with ffprobe); otherwise the clip fails
with a message asking you to choose MP3, Opus or FLAC. Recordings that
cannot be cut unchanged (for example WAV) are refused when requested. FLAC
recordings in this mode are decoded and re-encoded losslessly, so the
samples stay identical and the cut is exact. The file keeps its recorded
container: `.mp3`, `.aac`, `.opus`, `.ogg` or `.flac`. The cut behaviour was
checked with FFmpeg n9.1 only (each span is cut with output-side `-ss/-t`
and stream copy, because the concat demuxer ignores in- and outpoints when
copying Ogg and FLAC).

The clip table shows the newest 100 clips of all stations; with more, "Older
clips" and "Newer clips" turn the pages. The clip selectors for publishing
and for private copies offer the finished clips of the shown page; a chosen clip
stays chosen when the page is turned.
`GET /api/exports?page=N` returns one page with `page`, `page_size` and
`total`.

Cost guidance: Original is the cheapest and smallest; Opus 96k is a good,
transparent default for speech and music; FLAC of a lossy stream is several
times larger than the original and adds no quality.

Original recorded segments can be downloaded from the Archive section's
segment table (**Download**), using
`GET /api/timeshift/segment/{id}?download=1`. The file name is
`<station-slug>_<UTC start as YYYYMMDDTHHMMSSZ>_<segment id>.<ext>`. Every
logged-in user can download them, the same users who can already play them
back; nothing becomes public, and `/share` links remain clip-only. The table
shows start, end, length, format, size and status (Verified: finalized by
the Go recorder; Salvaged: recovered after an interruption), plus a Stored
column reserved for later storage features. A gap row ("No recording for
…") appears between recordings more than 50 ms apart; a clip cannot cross
it. Clip, share, segment and daily-archive downloads send an explicit audio
`Content-Type` (for example `audio/aac`, `audio/ogg`, `audio/flac`).

### Station time zone and location

Each station has an IANA time zone (default `UTC`), set in the station form
("Time zone (IANA name, for display)", with a button for the browser's own
zone), in the station API (`"timezone"`) or with `timezone` in
`OASA_STATIONS`. It changes only how times are **shown and typed**:

- the timeline (segments and observed titles, with the exact UTC time in the
  cell's tooltip), the publish-segment list, the transcript list and the
  "…" menu of the station list;
- the playback, clip and transcript time fields: they are typed in station
  time, the hint under each field names the zone and its UTC offset, and the
  browser converts them to UTC before sending;
- track list downloads: TXT lines read `2026-03-01 14:00:05 UTC+01:00
  (13:00:05 UTC) Artist - Title`; CSV keeps its columns and adds
  `local_time` (RFC3339 with offset) and `time_zone` at the end;
- daily notes files and Archive.org descriptions (station time with its UTC
  offset, `+1d`/`-1d` for another calendar day, and UTC);
- Telegram `/now` ("Since …"), `/history` and `/archives`, and the
  "Time range" line of a queued `/clip`.

What stays UTC: the database, every API timestamp, the timeline day filter
("Day (UTC)"), daily archive days (UTC midnight to midnight, so a
Budapest station's day runs from 01:00 to 01:00 local time in winter), item
names (`PREFIX-YYYYMMDD`) and day titles (`… (UTC)`). Notes and descriptions
of UTC stations are byte-for-byte unchanged.

"Show and enter times in" (on the Listen page) switches between station time,
UTC and the time zone of this device per browser; the choice is remembered in
that browser only. A local
time that does not exist (the clocks go forward) or occurs twice (they go
back) is refused with an explanation instead of guessed: switch to UTC, or in
Telegram give an RFC3339 time with an offset (the reply lists both choices).
Extra streams take their station's zone and follow later changes of it. Zones
are shown as numeric offsets (`UTC+01:00`), never as abbreviations.

The time zone database is built into the program (Go `time/tzdata`, about
450 KB), so containers without `/usr/share/zoneinfo` work; a system database
is preferred when present. The browser uses its own database (`Intl`); for a
zone whose rules changed very recently the two can disagree by an hour, and
the server-side texts are then authoritative. A browser that does not know a
zone shows UTC with a notice. A stored zone that stops loading falls back to
UTC with a log line. Days already rendered keep the notes and description they
were made with; retry a local day to render it again in the new zone, and
already uploaded Archive.org items are not changed.

**Location.** The station form's "Location" fields record where the station
broadcasts from: a free-text place (at most 200 characters, e.g. "Budapest"),
an ISO 3166-1 alpha-2 country code (`HU`, stored uppercase) and optional
coordinates (latitude −90…90 and longitude −180…180, both or neither). The API
field is `"location": {"name", "country", "lat", "lon"}`; omitted keeps the
current value and `{}` clears it. The location is not secret: every logged-in
user sees it in the station list and `GET /api/stations`, and Telegram
`/stations` shows it after the name. When it is set, the daily notes and the
day's Archive.org description get a `Location:` line, and Archive.org day
items, published clips and published segments get the metadata `coverage`
("Budapest, HU"), `station-location`, `station-country` and, with
coordinates, `station-latitude` and `station-longitude`. Clips have no notes
files, so nothing else changes for them. With no location, notes,
descriptions and metadata are unchanged. A new extra stream copies its
station's location when it is added. The location is read when an upload
starts, so a changed location applies to later uploads, not to items already
uploaded. These metadata fields were tested against a local fake only, not
against the real Archive.org.

In `OASA_STATIONS`, `timezone` and `location` are declarative like the other
fields: they are applied at every start, and omitting them resets the station
to UTC and no location. Older binaries refuse an `OASA_STATIONS` value that
contains these fields.

### Visual timeline

The Listen page shows a day bar above the recorded files. It loads by itself
when a station or a day is chosen; **Load timeline** reads it again.
It is drawn by the page itself as SVG, without external libraries.
**Play** beside a file or a title starts playback at once, like a click on
the bar at that moment; the player stays at the bottom of every page.

With a part selected, **Save as file** fills the clip form and **Upload to
Archive.org** opens a dialog with the format (as recorded, Opus, MP3 or FLAC),
the title, the item identifier and the rights confirmation. The upload is
queued by the server when the part is ready, also if the browser is closed by
then; a part that cannot be made is never uploaded. In the API this is the
`publish` object (`item_id`, `title`, `description`, `rights_confirmed`) of
`POST /api/exports/slice`.

What it shows:

| Lane / mark | Meaning |
| --- | --- |
| Solid teal | Recorded audio |
| Diagonal stripes | Salvaged recording (the end of an interrupted run) |
| Hatched grey | Gap: nothing was recorded |
| Light teal | Still being recorded and not yet indexed; not playable yet |
| Titles lane | Observed titles, only where the title connection was verified; a title lasts until the next change or the end of that coverage. Titles seen outside verified coverage are dashed ticks only |
| Programme guide lane | Shown only when the response has programme data (EPG) |
| Orange area | The selection |
| Dark line | The playback position |

Gaps follow the daily archive's rule: recordings less than 50 ms apart count
as continuous. Gaps shorter than a pixel are still drawn one pixel wide, so a
day with many tiny gaps can look noisy; the summary line gives the exact
count. State never depends on colour alone (stripes and hatching), the
colours follow light and dark mode, and Windows high-contrast mode uses the
system colours.

Mouse and touch: a click plays from that moment (in a gap, from the next
recording; in the part still being recorded, a notice explains why it
cannot play). Dragging selects a range; dragging within 6 pixels of a
selection edge moves that edge. Edges snap to title changes and recording
edges within 6 pixels; hold Shift to turn snapping off. Esc cancels a drag.
The mouse wheel is not captured, and vertical scrolling on touch screens
keeps working.

Keyboard (the bar is one focusable slider, with every action also on a
button):

| Key | Action |
| --- | --- |
| Left / Right | Move by about 1/120 of the visible span (1 s to 5 min); with Shift ×10 |
| Page Up / Page Down | Move by 1/12 of the visible span |
| Home / End | Window start / end |
| Enter, Space | Play from the cursor |
| S, E | Set the selection start / end |
| + or =, − or _ , 0 | Zoom in, zoom out, whole day |
| [ and ] | Previous / next change (recording edge or title change) |
| Esc | Cancel a drag, or a start set with S but no end yet |

Zoom levels are the whole day, 6 hours, 3 hours, 1 hour, 15 minutes and
5 minutes, centred on the keyboard cursor, the playback position, the
selection or the middle of the day, in that order. When zoomed in, a thin
overview strip shows the whole day; clicking it moves the view.
**Earlier** and **Later** move by half the view.

A selection fills the clip start and end and the playback start. It also
fills the transcript range when it is at most 4 hours long, widened to whole
seconds (the transcript fields take whole seconds) but not beyond the edge of
a recording; a longer selection leaves
the transcript range unchanged and says so. Changing the clip times by hand
or with the title list's Start/End buttons moves the selection on the bar. A
selection that crosses a gap or is longer than 12 hours is allowed on the
bar but marked: the server refuses such clips.

Times on the bar are shown in the same zone as the rest of the page: the
station's time zone, or UTC or the zone of this device when **Show and enter
times in** is set to it.
The day itself is always the UTC day. While the selected day is still
running and the tab is visible, the bar reloads every 60 seconds (after
returning to a hidden tab, or after a failed reload, within a minute). Each
reload reads the station's whole segment index (as **Load timeline** always
has), so with very long retention it costs more.

The part shown as still being recorded is an estimate: when the recorder is
recording, it is the time from the last indexed recording (but at most two
segment lengths back) until now. Right after a reconnect it may briefly
cover a few minutes that turn out to be a gap.

API: `GET /api/timeshift/timeline` takes, besides `station_id`, either
`date=YYYY-MM-DD` (a UTC day) or `from` and `to` (RFC3339, both together,
`to` after `from`, at most 49 hours apart). Errors are 400 with
`Invalid date`, `Invalid time range` or `The time range can be at most 49
hours`. Without a window the response is unchanged. With a window it also
contains `window`, `bands` (`start`, `end`, `kind`: `recorded` or
`salvaged`), `gaps`, `pending` (or null), `recorded_sec`,
`metadata_coverage` (at most 2000, `metadata_coverage_truncated`),
`track_before` (the verified title playing when the window starts, or null),
`now` and `recording`. All times are UTC. The pending part is listed both as
a gap and as `pending`.

Links: `/?station=ID&date=YYYY-MM-DD&t=RFC3339` opens the station, loads the
day and points the cursor and the playback start at the moment, without
starting playback. Telegram `/timeline` replies with such a link when
`OASA_PUBLIC_URL` is set.

### Finding a stream URL

The station form's "Find stream" field helps find a recordable URL in two
ways; the **Use** button only fills the result into the form, saving it is a
separate step.

- **Scan web page**: on the given station page, it looks for `audio`/`source`
  elements, links, embedded player settings, at most three embedded players
  (`iframe`) and four player scripts. It expands PLS/M3U playlists and
  recognizes HLS URLs. If the URL itself is a stream or playlist, it checks
  that. Player data attributes such as `data-src-hd` or `data-stream` count
  as stream addresses, and a mount named in a status or now-playing address
  (`mount=%2Flive.mp3`) is tried on the stream server the page uses. When the
  page has no working stream, it also reads, one level deep, at most two
  linked web player or "Listen" pages (on the same site, or whose address
  says player/listen; a `/listen/` or `/live/` link that answers with a web
  page counts too), up to three further scripts of the same site, up to four
  station API addresses that a script builds from an API base setting (such
  as `RestApiUrl="https://api.example:5002"`) and an API path written in the
  same script (`"/api/v1.0/radio/items/get"`), and the JSON status replies it
  found; JSON replies found this way are read once more. All requests go
  through the same address checks. An API path assembled from pieces at run
  time is still not seen, and this was tested with local fixtures only, not
  against the live broadcaster sites.
- **Search directories**: it sends the name to the radio-browser.info public
  API and to the rcast.net search. Hits are ranked by how closely their name
  matches and, after a page scan for the same station, by the scanned site:
  hits whose homepage or stream is on that domain come first, then the
  country of its country-code domain and the page language. The scanned
  site is used only while the same station is open in the form and only
  when the search is about that site (the name resembles its domain, or a
  directory lists a hit on it); the result then says so. Unrelated hits are
  dropped when enough related ones exist. A web address or domain (for
  example `kissfm.ua`, `www.hit.fm` or `https://hit.fm/`) as the search text
  is searched by the name in its page title, or the domain name; "Search the
  directories for this site" after an empty page scan does this. A name with
  a dot and capitals, such as `Hit.FM` or `Radio.Record`, is searched as a
  name; to search such a site, type it in lower case or as an address. The FMSTREAM and Streaming Radio
  Directories lists appear only as links and open in your own browser; the
  program does not read them (FMSTREAM loads the URLs from its own script
  rather than writing them into the page).
- **onlinestream.live** (Hungarian directory, on by default): one search
  page (`main.cgi`) is read, up to 20 channels are taken from it, and each
  channel's `play.m3u` playlist (with the page's own `s=` token) is read, at
  most four at a time, to get the original stream address; the streams are
  then checked like any other candidate. Each candidate shows the station,
  the channel number and label (for example SQ, HQ, LQ, Hi-Fi), the
  directory's format, bitrate, sample rate, genre and listeners (now/peak),
  and the channels of one station are grouped together so the qualities can
  be compared side by side. A channel without a bitrate (Hi-Fi) is often
  FLAC; the check shows what it really is. OASA respects the site's
  robots.txt: it never requests `list.json`, `list.xml`, `tracklist.cgi`,
  `songsearch.cgi`, `/redirect/`, `/hls/`, `/js/` or any path other than
  `main.cgi` and `play.m3u`, and refuses redirects to them. A stream
  address that points back to the site itself (from a playlist or a direct
  link) is skipped, never checked. The whole onlinestream.live search,
  page and playlists, has 25 seconds, so the other directories' hits keep
  time for their checks. Complete results are cached for 10 minutes; when
  some playlists could not be read (timeout, network or server error, a
  cancelled search) the search shows what it found with a note such as
  "onlinestream: 3 of 20 channel playlists could not be read; the list may
  be incomplete", and the next search asks the site again. The page read is
  capped at 2 MiB and 15 seconds. If
  the page layout changes, the search reports "directory format not
  recognised" and the other directories still answer. Streams are always
  played from the original source; nothing passes through the site.

From each candidate it reads at most 256 KiB, about 4 seconds of data, and
ffprobe determines the codec, bitrate, channel count and sample rate from the
downloaded bytes only, without network access. A URL counts as live if it
sends an ICY header or has no declared length; a finite file (for example a
podcast) gets a warning. A stream whose name matches the page title is moved
to the front, so on a broadcaster page that lists several channels, the
station's own channel comes first; among equal streams, one with track
titles comes before one without.

The check requests ICY metadata and reads the first StreamTitle within the
same 256 KiB, so each result says whether track titles are available: yes
(with a sample), sent but empty, only the station name or a web address, or
none. Titles in Ogg comments (FLAC, Vorbis, Opus) and in HLS (EXT-X-DATERANGE
tags, or ID3 tags in a segment, for which one media playlist and 32 KiB of
one segment are read) count as available too: the title connection stores them.
ICY names and titles in Latin-1 are shown correctly. HLS masters
show the best variant's bit rate (`AVERAGE-BANDWIDTH` is no longer mistaken
for `BANDWIDTH`) and all variants. FLAC is shown with its container ("FLAC in
Ogg, lossless") and "bit rate unknown" when the stream does not say.

Results are grouped by channel: streams whose name (or, without a name, the
address label such as `phonk96` or `KissFM_HD`) differs only in quality, bit
rate or codec words are shown together with their variants side by side,
each with its own **Use** and **Add as extra stream** button; **Use** fills
in the channel name when the stream or directory gives one (not an address
fragment or host name). Directory stations of different countries that share
a name ("Kiss FM" in Germany and in Ukraine) are separate groups, each with
its country. The same mount reached over http and https or on another port
is shown once, preferring https; for a few working http streams the finder
also tries https (same port, then 443) with a 16 KiB read. A move from a
non-default http port to another https port is made only when the https
reply probes as the same codec, sample rate, channel count and bit rate,
because a shared server may run another station there.
Now-playing and station APIs (JSON replies) are labelled as such, and
addresses that are not audio or do not work are folded into a separate list.
With more than four channels a filter box appears. A page scan checks 32
addresses per request and a directory search 16; when more were found, the
result says how many and **Check N more addresses** checks the next batch;
the finder's buttons are disabled while a request runs, and notes of earlier
batches are kept. If another search is running, the request waits up to 30
seconds for it.

Security: only an admin can start it, one search runs at a time, and it saves
nothing. Loopback, private, link-local and other non-public addresses are
rejected both after resolution and on redirects, so the finder cannot be used
to reach internal services. For a station on the local network,
`OASA_STREAM_FINDER_ALLOW_PRIVATE=true` allows these; only enable it when all
administrators are trusted. `OASA_STREAM_DIRECTORIES` lists `radio-browser`,
`rcast` and `onlinestream`, separated by commas, or is `none` (default: all
three);
`OASA_STREAM_FINDER=false` disables the whole feature. Old SHOUTcast
`ICY 200 OK` responses are also handled. If the form's User-Agent field is
filled in, the scan sends that value to the station page, its players and
scripts and every candidate stream (see [Custom User-Agent](#custom-user-agent)),
but never to the radio-browser.info, rcast.net or onlinestream.live
directories. `OASA_ONLINESTREAM_USER_AGENT` overrides the User-Agent sent to
onlinestream.live only; empty means the general web-scraping User-Agent
(`OASA_SCRAPER_USER_AGENT`) when one is set, otherwise
`oasa-stream-finder/1.0`. The channels of one onlinestream.live station are
shown in one group, in the directory's channel order, with the channel
label, sample rate and listener counts from the directory.

Limitations: it does not see URLs that a page builds later in JavaScript
(for example from a REST API base address in an app bundle); the directories
may help in that case. Channel grouping is a name heuristic and can join or
split channels wrongly; it does not read a site's own channel catalog (except
for onlinestream.live, which lists a station's channels itself). A single
StreamTitle sample cannot show that a title never changes. A directory
search reads at most 20 onlinestream.live channels and checks 16 hits per
request, so a search with all three directories can take up to a minute. The
onlinestream.live reader was written against the page layout seen in
December 2026 and is tested only with a small synthetic page, so a redesign
of the site needs a code update. These behaviours are tested only against
simulated servers, not against the real stations and directories they were
modelled on. "Works" is only true
at the moment of the check; directory data comes from third parties, and the
operator must judge whether recording the found stream is lawful.
A candidate from a server that sends an invalid header (for example a control
character) is shown as failed.

### Extra streams per station

Different stations always record at the same time, each with its own
recorder. A station can also record more than one of its own streams in
parallel, for example its MP3 and AAC versions or a main and a backup server.
The station panel has a tab for every source, and **Add source** makes a new
one; the stream finder's results offer "Add as extra stream". Every source has
its own address, format, bit rate, file length, retention and title options.
**Save station** saves all changed tabs; a source that is refused stays open
with the reason, the others are saved.

An extra stream is stored as its own station row (`<slug>-<label>`, named
"Station (label)"; the optional "Folder name" field, `slug` in
the API, chooses another unique folder name of letters, digits, `-` and `_`),
linked to the main station, with its own recorder, timeline, metadata, profile,
daily archive rule and retention. A label has 1 to 40 letters (also accented
ones), digits, spaces or `. _ ( ) + / -`, starting with a letter or digit; the
folder name keeps its ASCII letters and digits, so a label without any, or one
whose folder name is taken, needs its own folder name. The stream copies the
main station's segment length, retention and description when added. Starting
or stopping the main station starts or stops its extra streams too (a stream
added while the station records starts immediately); each stream can still be
started and stopped on its own. Extra streams cannot have extra streams.
The station list shows them under their main station. Recordings of the
different streams are not merged or compared; a gap in one stream is not
filled from another.

### Custom User-Agent

Some stream servers refuse unknown clients or serve only known players. The
station form's "User-Agent sent to the stream server" field sets a custom
value for one station or extra stream. Left empty (the default for every
existing station), nothing changes:

- FFmpeg recording and the ffprobe format check send FFmpeg's own
  `Lavf/<version>`;
- the ICY track-title connection sends `oasa-archiver/1.0`;
- the stream finder sends `oasa-stream-finder/1.0`.

A custom value is used for the recording (FFmpeg passes it on redirects and,
for HLS, on the playlist and every segment request), the format check, the ICY
track titles, the HLS ID3 reader of the programme guide and the stream
finder's page and stream checks. It is never sent to the radio-browser.info,
rcast.net or onlinestream.live directories.

**User-Agent for web scraping:** the setting `OASA_SCRAPER_USER_AGENT`
(printable ASCII, at most 256 bytes; checked when saved) is sent whenever
OASA reads web pages: the stream finder's page, frame, script and playlist
reads, programme guide pages and iCalendar/XMLTV feeds, and the
radio-browser.info, rcast.net and onlinestream.live directories
(radio-browser asks applications for a descriptive name, such as
`MyArchive/1.0 (+https://example.org)`). The most specific value wins: the
station form's User-Agent for the stream finder (and the station's for HLS
ID3 reading), then a programme source's own `user_agent` (or, for
onlinestream.live only, `OASA_ONLINESTREAM_USER_AGENT`), then this setting,
then the built-in `oasa-stream-finder/1.0` or `oasa-epg/1.0`. A station's
stream User-Agent is never sent to the directories.

Rules: at most 256 printable ASCII characters, no line breaks or other control
characters; surrounding spaces are removed; empty means the defaults. The
value is checked in the form, by the API, at startup for `OASA_STATIONS`, and
again before use. Like the stream URL, a change takes effect the next time the
recording starts; a running recorder keeps the value it started with.

A new extra stream copies the main station's value when it is added; later
changes to the main station are not passed on. Each extra stream can be
changed on its own through its Edit button. Only administrators see the value
in the station list and the API (`GET /api/stations` leaves it out for other
users), because some providers issue User-Agents that work as access tokens;
the value is not written to logs. The list marks stations with a custom value
("Custom User-Agent").

In `OASA_STATIONS` the optional `user_agent` field is declarative like the
other fields: it is applied at every start, and omitting it resets the station
to the defaults, so a value set in the web interface for a declared station is
replaced at the next start. Such stations are marked "Declared in
OASA_STATIONS" in the list and the form.

Responsibility: pretending to be a browser or a particular player can breach
a provider's terms of use. The default stays honest; whether a custom value is
acceptable is for the operator to decide, as is the lawfulness of recording.
Tested with FFmpeg 9.1 (MP3 over HTTP, redirects and HLS) against local test
servers only; very old FFmpeg builds without the `user_agent` option fail the
capture with backoff, which shows as an error in the station list.

### Titles and titles-only stations

OASA reads a station's titles over its own connection, separately from the
recording. With `icy-metaint` it uses ICY metadata; without it, it reads the
titles carried inside the stream:

- ID3v2 tags inserted into MP3/ADTS streams (Triton or iHeart style): TIT2,
  TPE1, TALB, TXXX, WXXX, COMM and printable Triton `com.*` PRIV text. The
  scanner checks headers strictly ("ID3", version 3 or 4, syncsafe size
  bytes, at most 256 KiB per tag), never holds more than one tag and is
  fuzz-tested.
- Vorbis comments (`TITLE`, `ARTIST`) of chained Ogg Vorbis, Opus and FLAC
  streams; every new chain is a new title.
- Timed ID3 tags of HLS segments (only the start of each segment is read) and
  `EXT-X-DATERANGE` entries with `X-TITLE`/`X-ARTIST`. A station may send its
  tag only when the title changes: the connection is kept once a tag was read
  or while the MPEG-TS segments declare a timed ID3 stream, and otherwise ends
  after five segments without a tag.

The title connection follows the stream finder's address rules: the stream
address, every redirect and every HLS variant or segment address must resolve
to a public address (checked on the resolved address of each connection, so a
DNS answer pointing inward is refused too), otherwise the title status shows
"metadata address is not on the public internet". A station on the local
network gets its titles only with `OASA_STREAM_FINDER_ALLOW_PRIVATE=true`;
recording itself is not affected.

`OASA_TITLE_TRACKING=false` (default `true`) opens no title connection to
recorded streams, which saves its traffic: these stations then get no titles.
Titles-only stations are not affected.

The station list shows where the titles come from ("titles from ICY",
"titles from in-stream tags (audio discarded)"). For a recording station, a
stream that carries no title tag at all is given up for 15 minutes at a
time, so it is not downloaded twice for nothing.

**Change rules.** Changes normally use their observation time. HLS uses a
plausible `EXT-X-DATERANGE` start or segment `EXT-X-PROGRAM-DATE-TIME`
when available; otherwise it uses the observation time. An identical consecutive title
is not stored again, also not after a reconnect or restart while it is still
playing; the new connection then carries it, so the current title stays
known. A→B→A within 3 seconds is stored but marked as flapping, and lists
collapse it; when B then returns and stays, it is listed. An empty or
punctuation-only title (ads, station IDs) is stored
as an explicit "no title" entry that ends the previous track; it is never a
blank line in an export. The same song again within 5 seconds in another case
or order is kept once, preferring the proper-case version; case, punctuation
and "&" versus "and" do not count ("PANIC AT THE DISCO - HIGH HOPES" and
"High Hopes - Panic! At The Disco" are one song). Titles that arrive
in the connect burst describe audio that was already played: with an
`icy-br` header they are queued until the initial media anchor settles, then
placed at their audio offsets. If the connection ends before it settles, the
estimates are marked `late`; without a bitrate, burst titles are marked
`late` at their observation time. Text is kept as UTF-8 when it is valid and read as
Windows-1252, then Latin-1, otherwise, so accents are never replaced by "�". The
same rule reads single-byte ID3 text whatever encoding the tag claims. A UTF-8
title that the server cut inside its last character loses only that one, when
another accented letter or the declared encoding of its ID3 tag shows that it is
UTF-8.
NUL padding and control characters are removed, line breaks become spaces,
and a title is at most 1,000 bytes. The raw text is stored, with artist and
title split on " - " when that is unambiguous. ICY `StreamUrl` and ID3 `WXXX`
values are stored, never fetched. Disconnects and errors are logged at most
once a minute per station, without addresses.

**Station options** (station panel; `OASA_STATIONS` keys in brackets):

- What to save (`capture`): audio and titles (`audio`, the default) or, with
  "Save recordings as: Titles only", no audio (`metadata`).
- Title text file (`metadata_log`): "With timestamps" (`timestamps`, the
  default) or "Track list only" (`tracklist`).
- Artist and title order (`title_order`): `artist-title` (default),
  `title-artist` or `auto`. `auto` is for sources that alternate, such as
  "ARTIST - TITLE" in capitals followed by "Title - Artist": the capitalised
  variant is read as artist first, and the proper-case version is kept. The
  order learned from such a pair is used for titles that come without a
  version in capitals, also after a restart; until the first pair arrives
  (a new station connected mid-song) titles are read as artist-title.
- Ignore list (`title_ignore`): up to 20 regular expressions (RE2 syntax,
  case-insensitive, at most 200 characters each) for slogans and station
  IDs, for example `^www\.` or `Hudba na maximum`. Matching titles are stored
  with an `ignored` flag but left out of track lists, the text file and the
  daily notes.

**Titles only.** Starting a titles-only station runs only the title reader.
No FFmpeg capture runs and no segment or segment row is written. The stream
is still received, because the titles travel inside it, but the audio is
discarded as it arrives and never reaches the disk; HLS reads only playlists
and segment starts. Titles go to the database and to one plain-text file per
station and UTC day, `<OASA_STORAGE>/recordings/<slug>/metadata/YYYY-MM-DD.txt`.
The file starts with a header naming the station and the stream (without
user name, password or query) and saying that times are UTC:

```
# OASA title log: Example Radio
# Stream: https://radio.example/live
# Times are UTC (RFC 3339). Format: with timestamps
2026-12-10T08:15:03Z	Artist - Title
2026-12-10T08:18:00Z	-
```

A line is `time<TAB>text`, with `-` for a time without a title (not for a
station that has never sent one). The text is `Artist - Title` from the
stored artist and title when the title could be split, so the order setting
applies, otherwise the raw text; downloads are rendered the same way. A line
that another version of the same song may still replace (a version in
capitals, or any title under `auto`), and every line of a track list, is
written about 6 seconds late, so the file always equals the download rendered
from the database. The track
list format writes one `Artist - Title` per line, without blanks, flapping or
consecutive repeats (a title that comes back after a blank of less than 3
seconds is the same play). A file created after midnight starts with a
`# Playing at …` comment for the title still playing, which continues it
rather than repeating it. One writer per station appends each line with a
single write to an `O_APPEND` file kept open and rotated at midnight UTC;
lines are fsynced within 10 seconds and on stop, together with the
directory entry of a new file. After a crash a torn last
line is closed with a line break; files are never truncated. A database
error never loses the text line (the row is retried), and the title
connection keeps running while the database cannot be written. A full disk
never blocks the database (it is logged once a minute); after a failed write
the file is reopened and the torn line closed. A title cleared by the source
(an empty ICY `StreamTitle`, empty ID3 title frames, an HLS `EXT-X-DATERANGE`
with an empty `X-TITLE`, a new Ogg chain without `TITLE`/`ARTIST`) ends the
previous track; a cut Ogg comment block (a large cover picture) does not. Of
the titles already listed in the first HLS playlist only the one playing at
connect is stored. Ogg and ID3 `TITLE` values such as "DJ Bobo - Freedom"
without `ARTIST` are split like ICY titles. A stream that cannot carry titles
is retried every 10 minutes, from the third such answer in a row (a single
failover page gets the normal backoff).

The state of a titles-only station is `tracking`, its list row says "Only
song titles are collected", and Start/Stop, autostart, Telegram `/start_recording` and
`/stop_recording`, capacity limits and `OASA_STATIONS` work as for recording
stations. Its bandwidth counts toward `OASA_MAX_INPUT_KBPS` (measured); there
is no FFmpeg process, so no CPU is shown for it. Health and liveness report
the title connection, not "no new segment". Switching a station between the
modes applies at its next start.

**Downloads.** `GET /api/stations/{id}/metadata-log?date=YYYY-MM-DD` renders
a UTC day from the database as `text/plain; charset=utf-8`, attached as
`<slug>-YYYY-MM-DD-<format>.txt`. `format=tracklist|timestamps` chooses the
format (default: the station's choice) and `bom=1` adds a UTF-8 byte order
mark for Windows Notepad. It works for every logged-in user and for
recording stations too. The Archive section links both formats for the
chosen day, and Telegram has `/metalog ID DATE [tracklist|timestamps]`.
Track exports (`/api/timeshift/tracks/export`) also accept `format=json`, and
`format=tracklist|timestamps` with a `date` (the same title log); they are
named `<slug>-<YYYY-MM-DD or all>-tracks.<ext>` and take `bom=1` too. All
exports and the timeline give each title its end from the next change, never
beyond the verified metadata coverage.

Daily archive rules of a titles-only station archive the day's title file
(with timestamps) as the day's only file and upload it with the rule's
settings and rights confirmation; the Archive.org item still has media type
"audio", and no audio is ever uploaded. Retention deletes title files of
days older than the retention period only for stations with retention
enabled and only with `OASA_RETENTION_DELETE`; titles in the database are
kept.

Limitations: burst positioning estimates a constant bitrate from `icy-br`
and the title connection, which can differ from the recording connection.
Ogg and in-stream ID3 titles of the connect burst are marked `late` instead.
HLS dates more than 10 minutes old or in the future are not used; times are
estimates when the stream provides no usable dates. A merge of two
versions of a song updates the database, but the line already written to
the text file stays as it was.

### Observed Icecast and SHOUTcast servers

The "Observed servers" section watches other people's Icecast and SHOUTcast
servers through their **public** status pages: which mounts exist, how many
listeners each has and what is playing. It never reads `/admin/` pages, never
sends credentials and never opens the audio.

Administrators add a server with its address (the server itself, a stream on
it or a status page; a stream address such as `/live.mp3` or `/stream/1/` is
reduced to the server's root, while a status page address, or one ending in
`/`, keeps its directory for a server behind a proxy path),
optionally a label, a polling interval (default 30 seconds, at least 10) and a
User-Agent; logged-in users can view everything. The kind of status page is
detected at the first poll, in this order (a kind whose page lists mounts
wins over one whose page is empty):

- Icecast 2.4+ `status-json.xsl`; the invalid JSON that older Icecast writes
  for empty fields (and unescaped quotes in titles) is repaired, and both a
  single source and a list of sources are read;
- SHOUTcast v2 `/statistics?json=1`, then `/stats?sid=1&json=1`; an address
  `…/stats?sid=N` observes stream N directly. A configured stream with no source
  connected (`streamstatus` 0, and no backup source) is off the air: it is not
  listed, and a mount seen before goes offline;
- older Icecast `status.xsl` (the HTML table, read only by its "Mount Point"
  headings and "Label:" cells);
- SHOUTcast v1 `/7.html`;
- Centova Cast, only when the address is its public
  `rpc.php?m=streaminfo.get&username=…`. A listen URL it reports on a local
  or private host is dropped (unless the panel itself is on one).

The kind is detected again after "Poll now", after saving the server, and
after three errors in a row (the server may have been upgraded).

For each mount OASA keeps the listen URL, name, description, genre, codec and
content type, bitrate, sample rate, channels, listeners, peak, current title,
stream start and the station's web address, plus when it was first and last
seen. A title that is not valid UTF-8 (SHOUTcast v1 repeats the bytes the
source sent) is read as Windows-1252, then Latin-1, like the titles of a
stream. Polling uses conditional requests (ETag, Last-Modified) when the server
supports them, doubles the wait after each error up to 30 minutes (never
waiting less than the interval itself), caps a
status page at 2 MiB and uses the stream finder's timeouts and address rules:
only public addresses, every redirect checked again, unless
`OASA_STREAM_FINDER_ALLOW_PRIVATE` is on. The User-Agent is the server's own
one, otherwise the global User-Agent for web scraping, otherwise
`oasa-observer/1.0`. SHOUTcast v1 sends `/7.html` only to clients whose
User-Agent contains "Mozilla" and audio to all others, so with no User-Agent
set OASA reads that page as `Mozilla/5.0 (compatible; oasa-observer/1.0)`. A
User-Agent you set is sent unchanged; when every address answers with audio,
OASA stops at once and reports "The address returned audio, not a status
page", and a browser-like User-Agent for that server may help.

History: one listener sample per poll is kept for 48 hours, then each hour is
reduced to its maximum and average. Samples and titles older than
`OASA_OBSERVER_RETENTION_DAYS` (default 90) are deleted, as are mounts offline
for that long that no station is linked to. The mount table shows a
48-hour listeners sparkline (inline SVG, half-hour maxima, refreshed at most
once a minute); each mount can be exported as CSV or JSON (listeners or
titles).

Turning mounts into stations:

- **Add as station** fills the station form with the mount's address, name and
  description; once saved, the station is linked to the mount.
- **Add as extra stream** adds the mount to the main station chosen next to it,
  and links it.
- **Link titles** links an existing station.

A linked station receives the mount's title changes in its normal track
history, with the source `icecast-status` and the station's title rules
(artist/title order, ignore list, blank titles). Their resolution is the
polling interval. While the station runs with its own stream connection (it
records, or collects titles from the stream), the stream's titles are kept and
the status titles are not stored for it.

**Collect titles only** creates a metadata-only station (capture "metadata",
started at once and on every start of OASA) on the mount's listen address,
linked with the title source "status". Its identifier comes from the mount's
name, with a number added when another station has it. It never opens the
audio: its titles
come from the status page and also go to its plain-text title log. When the
status has no title (the mount has none, is missing from the page, or the page
cannot be read), it reads the stream for its titles, discarding the audio as
it arrives, until the status has a title again. With `OASA_OBSERVER` off, or
while the mount's server is disabled, such a station reads the stream from
its start, and so does one started while the status has no title or the last
poll of its server failed. A running station switches to the stream within a
few seconds when its server is disabled or removed (also with `/unobserve` or
by a configuration import), the mount is unlinked or the title
source becomes "stream". After a failed poll, the first successful poll
with a title restores status titles even if the title is unchanged or the
server responds with HTTP 304; an unchanged title does not create another
track change. Recovery is observed at the next poll, including any error
backoff. Untested against real Icecast servers so far.

In the stream finder, a candidate served by Icecast or SHOUTcast offers **Show
all mounts on this server**: the status page is read once (nothing is stored)
and the mounts are grouped by channel name, bitrate variants side by side,
which helps multi-channel and multi-bitrate stations. "Observe this server"
adds it.

Telegram: `/servers`, `/server ID [PAGE]` (mounts with title and listeners,
with paging buttons), `/mount ID`; admins `/observe URL` and `/unobserve ID`.
The bot only stores the server; the first poll follows within seconds.

Settings: `OASA_OBSERVER` (default true; off keeps the servers but does not
poll), `OASA_OBSERVER_RETENTION_DAYS` (1–3650), and `OASA_SERVERS` for
containers, a JSON list applied at every start like `OASA_STATIONS`:

```json
[{"base_url": "https://radio.example:8000/", "label": "Example", "interval": 30,
  "enabled": true, "user_agent": ""}]
```

Declared servers are marked in the list and cannot be removed there; removing
one from `OASA_SERVERS` makes it an ordinary server at the next start.

Limitations: the parsers are tested against synthetic status pages modelled
on each format, not against real servers; status pages vary between versions
and hosting panels, so a server may need a manual check. The `api/info.cgi`
style of some Hungarian hosts is not supported. Listener counts are what the
server reports.

### Format selection

On every start and reconnect, ffprobe probes the source over a separate
connection (codec, bitrate, channel count, sample rate); the result and the
chosen encoding are shown in the "…" menu of the station list and in the
`source` field of `/api/stations`. For live streams the bitrate is often
unknown; in that case the decision is conservative (copy, or the default
Opus bitrate).
The form of a new station starts with segments of
`OASA_DEFAULT_SEGMENT_MINUTES` (default 30, 1–60) and a retention period of
`OASA_DEFAULT_RETENTION_DAYS` (default 30, 1–3650). Existing stations, stations
declared in `OASA_STATIONS` and stations made through the API are not affected.

A new station copies the stream unchanged ("Save recordings as: Original" in
the station panel, the same as the `copy` profile). "Automatic" offers the other
profiles of the table below. Opus, MP3 and AAC take any bit rate that is typed
and FLAC is 16-bit when the stream is lossy. These formats also have, for every
source:

| Setting (`sound` in the API) | Values |
| --- | --- |
| Bit rate | Opus 16–512 kbit/s (mono at most 256), MP3 32–320 (at most 160 below 32 kHz), AAC 16–512 |
| Bit rate type (`rate_mode`) | `vbr` follows the sound and is met on average, `cbr` is always the same; empty: the encoder's own (Opus `vbr`, MP3 `cbr`). Not for AAC and FLAC |
| Channels (`channels`) | `mono`, `stereo` or empty: as received |
| Sample rate (`sample_rate`) | 22050, 24000, 32000, 44100, 48000 or 0: as received. Opus is always 48 kHz |
| Work for the server (`effort`) | `low` saves CPU, `high` is a little better or smaller; empty: automatic. Not for AAC |

MP3 with a constant bit rate has fixed steps, so 100 kbit/s becomes 96; the
panel says so and shows about how much space a source needs. Changed settings
are used from the next start of the recording. **Save and use now**
(`POST /api/stations/{id}/restart`) starts the changed sources again; a few
seconds of audio are lost and the current file ends there.

| Profile | What it does | Loss | When recommended |
| --- | --- | --- | --- |
| `copy` (default) | Only copies (FLAC: lossless re-encode, see below); with a non-copyable codec it reports an error and retries | none | archiving exactly what the station sends |
| `efficient` | Encodes MP3 sources to Opus in real time at about half the MP3 bitrate (stereo 48–128, mono 24–64 kbit/s; 96/48 when unknown; e.g. MP3 128k → Opus 64k); copies AAC, Opus and Vorbis; encodes FLAC to Opus 128/64 kbit/s and other non-copyable codecs like `auto` | yes for MP3 and FLAC sources, irreversible | many MP3 stations, saving about half the space |
| `lossless` | Copies copyable codecs; encodes non-copyable sources (e.g. PCM, AC-3, MP2) to FLAC instead of Opus | none beyond the source's own | keeping every bit the decoder produces |
| `auto` | Copies the source; if the codec cannot be copied (e.g. MP2, AC-3, PCM), encodes to Opus matched to the source bitrate (stereo 32–128, mono 24–64 kbit/s, 96/48 when unknown), downmixes more than 2 channels to stereo | none when copying | general archiving |
| `auto-compact` | Like `auto`, but encodes stereo sources above 160 kbit/s, mono sources above 96 kbit/s, or FLAC sources to Opus 128/64 kbit/s | small when transcoding, but irreversible | many stations, little storage |
| `music-64/96/128` | Opus music at the given bitrate, but never above the source's known bitrate | yes | size-optimized music |
| `speech-mono-24/32` | Opus mono speech | yes | talk radio, podcasts |
| `legacy` | the old mode/codec/bitrate setting, unchanged | yes when transcoding | existing stations |

Clips can be exported as MP3 (default 192 kbit/s), Opus (default 96 kbit/s),
FLAC (lossless, compression level 8) or in the original format without
re-encoding; see [clip formats and original segments](#clip-formats-and-original-segments). FLAC clips are bit-exact cuts of lossless
recordings; of a lossy recording they are a lossless copy of the decoded
audio, larger but without a further generation loss.

Copyable codecs and containers: MP3 (`.mp3`), AAC/HE-AAC (ADTS `.aac`),
Opus (`.opus`), Vorbis (`.ogg`), FLAC (`.flac`).

**Losslessness.** Copying does not re-encode: the audio frames are
bit-identical to what the station sends; only the container and the segment
boundaries (at frame boundaries) change, so the file is not bit-identical to
the full broadcast stream. Almost all internet radio stations broadcast lossy
streams (MP3, AAC, Opus); better quality than that cannot be recovered, and
saving a lossy source to FLAC only increases the size. A truly lossless
archive is produced only by copying a FLAC source. Every transcode is a
further, irreversible loss; Opus often gives similar quality even at a lower
bitrate than the source, but this depends on the program material and has
not been verified here by listening tests.
Transcoding requires CPU; copying practically does not. The `efficient`
profile's halved bitrate follows the common rule that Opus reaches MP3's
quality at roughly half the bitrate; it re-encodes an already lossy signal,
so some generation loss remains, and it was not verified by listening tests.

**Encoder effort.** Opus is encoded with `-vbr on -application audio` and a
compression level (0–10); FLAC with a compression level (0–12). A higher level
gives better quality at the same bitrate (Opus) or smaller files (FLAC) for
more CPU time; it never changes the codec or bitrate. With
`OASA_ENCODER_EFFORT=auto` (default) the worker measures at startup how fast
one core encodes Opus at level 10 (a 20-second synthetic sample, logged), and
when a recording starts it chooses the highest level at which all running
recorders would use at most a quarter of the CPU cores; FLAC uses level 8, 5
or 2 accordingly. `OASA_ENCODER_EFFORT=0`…`10` fixes the Opus level (FLAC at
most 8). The chosen level is shown in the station's "Source" row, e.g.
`opus 64k (efficient re-encode of mp3 128k), level 10`. The estimate is a
model, not a measurement of the running recorders; FFmpeg's own demuxing and
other load are not included.

**FLAC segments.** FFmpeg writes no reliable duration into FLAC segments
(none, or for the last segment the length of the whole run), so the indexer
measures FLAC from decoded sample counts, and ADTS AAC and Ogg (Opus, Vorbis)
from packet lengths. Icecast starts a new Ogg chain at every title change, and
recent FFmpeg versions copy the boundary into the segment, whose header then
gives the length of the last chain only.
This also handles older ffprobe versions with missing or inaccurate FLAC
packet timing. For these formats the measured length wins over the segment
list: a file holding less audio than its span is not stretched over it, and
the first segment of a run, which FFmpeg lists from 0 even when its first
packet is later (an Ogg stream joined in the middle of a chain), is placed at
the end of its span.

**FLAC segments are rewritten as standalone files.** One FFmpeg encoder
runs for the whole run, so the segments it closes are not independent files:
STREAMINFO holds total_samples 0 and no MD5 (in the last segment of the run,
the whole run's count and MD5), and the frame numbers continue from file to
file, so ffprobe showed a start time of minutes or hours and no duration,
players showed the wrong length, and `flac -t` reported an MD5 mismatch for
the last file. When a finished FLAC segment is indexed (also the last one of
a stopped run, which salvage indexes), the recorder first decodes and
encodes it again into a temporary file at the same FLAC level (lossless; the
frame numbers restart at 0 and the encoder writes the segment's own
total_samples and MD5), checks it with ffprobe (a duration, a start time of
0, the same audio length) and, when the reference `flac` tool is installed,
with `flac -t`, and only then renames it over the original. The index, the
upload fingerprint and the tags are computed afterwards. If the rewrite
fails, the original stays and is indexed as before, with a log line. A file
the index already knows is never rewritten, so uploaded and verified files
keep their checksums; segments recorded before this version keep FFmpeg's
headers (their lengths are still measured from the decoded samples).

**FLAC sources are re-encoded losslessly, not copied.** FLAC radio is
broadcast as chained Ogg FLAC: a new chain, with its own headers and frame
numbers starting at 0, at every title change. FLAC frames carry their frame
number, so frames copied into a `.flac` file restart their timestamps at every
chain boundary; the file has no total sample count, and players, seeking,
indexing and salvage stumble over it (live test: 13 of 25 files with
timestamps running backwards, 344 failed indexing attempts, 556 s of a
1225 s window usable). Every profile that would copy a FLAC source (`copy`,
`auto`, `lossless`) therefore decodes it and encodes it again with FLAC at the
current FLAC effort level. Measured on a 349-second capture of a real chained
Ogg FLAC stream (3 chains, 44.1 kHz stereo, ~1.1 Mbit/s; FFmpeg 9.1, Ryzen 7
6800H), with the recorder's segment options:

| Variant | CPU time | Timestamps | Decoded samples | Size |
| --- | --- | --- | --- | --- |
| copy into `.flac` (before) | 0.37 s | 4 resets in the segment with the chain boundaries, 695 decoder errors | identical | 46.46 MB |
| copy into Ogg (`.oga`) | 0.35 s | continuous, but the segment with a chain boundary has no duration and new stream headers inside | identical | 46.64 MB |
| FLAC re-encode, level 5 | 1.43 s | continuous | identical | 46.45 MB |
| FLAC re-encode, level 8 | 1.46 s | continuous | identical | 45.42 MB |

"Identical" means the MD5 of the decoded PCM of all segments equals that of
the source stream decoded by FFmpeg and by the reference `flac` decoder. The
re-encode costs about 0.4 % of one CPU core, writes continuous frame numbers
and keeps the audio bit-exact, so it was chosen. The FLAC files are not
byte-identical to the broadcast frames (encoder choices and the frame
numbering differ), and the source's Ogg comments (titles) are not kept. The
station's "Source" row shows `flac (lossless re-encode of flac for continuous
timestamps), level N`. Recordings made by earlier versions are indexed with
their measured length; their files are not rewritten.

FLAC sources are also timed by their sample count (`-af asetpts=N/SR/TB`,
also when a profile encodes them to Opus). At every chain boundary FFmpeg's
timestamp correction loses one FLAC frame (4096 samples, 93 ms at 44.1 kHz)
of media time while every sample is still written, so the media clock and
the segment list fell behind the audio by about 0.09 s per title change
(about 4 s an hour on a station with 45 title changes an hour): segments
were placed early, consecutive segments overlapped, and long runs still
ended with "media clock diverged". On the 349-second capture the segment
list now ends at 349.32 s, where the decoded audio ends (before: 349.04 s),
with the same PCM MD5. A test records 30 chains and checks that the segment
list ends where the audio ends (before: 2.7 s short). Other chained Ogg
sources (Vorbis, Opus) are copied and were not measured for this effect.

The synthetic tests check the profiles' decisions, the output codec, the mono
channel of the speech profiles, and that the 128k music profile produces a
larger file than the 64k profile on the given noise sample. This is not a
listening quality assessment. For automatic deletion see:
[Retention and storage monitoring](#retention-and-storage-monitoring).

### Protection against interruptions and corruption

A recording consists of independent segment files, so a failure affects at
most the segment currently being written, never earlier ones. The recorder:

- hands every packet to the operating system immediately (with 0.5-second
  pages for Ogg/Opus/Vorbis), so after FFmpeg stops or is killed, the partial
  segment remains readable up to the interruption;
- writes a finalized segment to disk with `fsync` before indexing it, and
  SQLite runs in `synchronous=FULL` mode, so even after a power failure no
  indexed but empty file can remain;
- on stop, end of stream, reconnect and startup recovery, it "salvages" the
  end of the run: it indexes the finalized segment that ends after the last
  time check, and copies the readable part of the partial segment to a
  separate `salvaged-*.ext` file (without modifying the original file) and
  indexes that. Previously, the last segment was missing from the timeline
  after every stop. When the media clock was no longer trusted at the end (for
  example after an HLS source paused for longer than the tolerance), the last
  segment is copied the same way, up to the last trusted time;
- on Linux, lets the kernel kill FFmpeg when the OASA process dies without a
  clean stop (`kill -9`, out of memory, a crash), so that no orphan goes on
  recording beside the next start. On other systems, end such an FFmpeg by
  hand.

A recorder whose files have not grown for `OASA_STALL_TIMEOUT` (default `45s`,
`20s`–`10m`) is ended and connects again. This is for a source that stays
connected without sending usable audio; one that goes silent is ended after
about 15 seconds by FFmpeg's own network timeout, whatever is set here.

Salvaged segments are marked `salvaged` on the timeline; they can be played
and clipped, but they do not count as verified finalized, so they cannot be
published as original segments. Their timing may extend at most 2 seconds
beyond the last persistently saved media time; of a segment that extends
further, only the audio up to that time is indexed, and without a saved time
anchor the recorder does not index anything by guessing. An old `.m4a` (MP4)
partial segment cannot be salvaged, so new AAC
recordings use the ADTS `.aac` container; existing `.m4a` files remain
readable.

Indexing a closed segment can fail: the database is locked, or the file
cannot be probed or its length contradicts the segment list. A failed segment
is retried with exponential backoff (1 s, 2 s, 4 s … at most one minute), not
every second. Only a failure that concerns the file counts against it: a
length that contradicts the segment list, unreadable packet timing, or an
ffprobe run that ended normally with an error naming the file. A missing or
broken ffprobe (for example shared libraries missing during an FFmpeg
upgrade, exit status 127), a crash or signal, a timeout and system errors such
as "Resource temporarily unavailable" are only retried, so such a segment is
indexed once ffprobe works again. A file that fails because of its content 6
times is recorded in `go_unindexable_segments` with the reason; it is not probed again (also not by
recovery) unless the file changes (Ogg files that earlier versions gave up on
because of a chain boundary are tried again), and the timeline (`unindexable` in
`/api/timeshift/timeline`, rows in the segment table) shows its time, file and
reason. When a run ends (stop, end of stream, reconnect), its final indexing
and salvage are retried for about 15 seconds while the database is locked.
What still fails (a longer lock, a broken ffprobe, a full disk) is tried again
while the station goes on recording, after 5 s, 10 s, 20 s … and at most every
10 minutes, and at the next start.
SQLite transactions start as `IMMEDIATE`, so a lock makes them wait instead of
failing. This also holds for the Telegram commands; `/top` and `/plays`, which
read the track statistics for up to 2 seconds, are answered before the
command's transaction begins, so they do not hold the write lock and delay
indexing.
Startup recovery indexes every segment a previous run left unindexed, and the
salvaged ends of runs that a database restored from a backup, or a new one,
does not know. Segments whose files no longer exist are only counted in the
server log. Segments already finalized and unchanged are skipped, and so are
copies downloaded from the offload storage into a run directory that has no
other files. The directories of connection attempts that never received audio
are removed.

### Recovering old FLAC segments

Older FLAC segments may have an incomplete header and report no duration.
`oasa repair-flac` is a dry run: with the configured storage root it reports
indexed `.flac` segments that are closed, inside `recordings/`, not already
finalized or salvaged, and have no upload or offload history. It takes the
normal OASA process lock and refuses to run while the service owns the store.
It uses the FFmpeg and ffprobe paths of the worker, also those saved on the
settings page.
Missing protection tables, uncertain timestamps, paths outside the recording
root, symlinks, and any upload, verification, salvage or indexing-failure
history are skipped. Each inspection is bounded to two minutes and reports
an error if its probe times out.

To write copies after reviewing the dry run, stop the service and run
`oasa repair-flac --apply`. The command writes standalone, lossless copies to
`repair-flac/segment-ID.flac`; it preserves the source modification time and
copies container metadata where FFmpeg supports it. It verifies the FLAC
codec, standalone start and duration, decoded PCM SHA-256 equality, and
`flac -t` when that tool is installed. Output is staged beside its destination
and published without overwriting an existing file. The source recordings and
database index are never replaced or updated. These copies are therefore not
available on the archive timeline; review and integrate them separately only
with a verified backup and an offline maintenance plan. Container tags may
not be equivalent across FFmpeg versions, and this command cannot discover
uploads or verification performed outside the OASA database.

After a reconnect, the server's connect burst can replay audio the previous
run already recorded, so the two runs' segments overlap. A segment that
another one covers except for at most 0.5 s is marked `duplicate`: it
disappears from the timeline, clips and totals, its file stays until
retention deletes it. When the two cover each other, the finalized (verified)
one is kept over a salvaged one, then the longer one. Partial overlaps, however
large, keep both segments, so audio that only one of them holds is never
hidden; the timeline's `total_duration_sec` counts overlapping time once.

Segments carry no tags from the source: the recorder's connection asks for no
inline ICY titles and FFmpeg copies no source metadata, so a title from the
moment of connecting no longer appears in every segment.

Limitations: on a power failure, the part of the last, not yet finalized
segment that was only in the operating system's cache may be lost; the
broadcast between a dropped connection and the reconnect cannot be recovered
(a gap remains on the timeline); only backups protect against disk or file
system failure.

The ICY StreamTitle is watched by a separate connection; the buffering of the
two connections may differ, so timing is approximate. Historical titles are
shown only within verified metadata coverage. External
recognition is not implemented; many stations provide no titles at all. The
raw title and the recognizable artist/title remain in the log. A clip's share
link is an expiring bearer secret: anyone who obtains it can download the
clip. Do not share it for confidential content with people who are not
authorized.

### Track statistics

Optional statistics on how often the same track is played. Nothing is
computed unless the setting `OASA_TRACK_STATS` (Settings → Track statistics,
default off, in effect as soon as it is saved) is on **and** the station's own
switch is on. Admins switch a
station on in the "Statistics" panel ("Statistics settings for this
station"); other users see the panel only for stations that are on. The
statistics work for every station that stores titles, from the stored title
changes; they do not need the audio.

How plays are counted:

- Each title change starts a play, which lasts until the next change.
  Repeated announcements of the same track continue it.
- For counting only, titles are normalised: Unicode NFC, case folding
  (including ß → ss and final sigma), collapsed whitespace, and unified
  dashes (–, —) and apostrophes (’). Artist and title are the split stored
  with each title (it follows the station's title order, and an ambiguous
  text is a title without artist); older titles stored without one are split
  on the first " - " in the station's title order. The raw text is never
  changed, and tables show it as broadcast.
- Trailing qualifiers such as "(Radio Edit)", "[Clean]", "(Explicit)",
  "(2011 Remaster)" or "- Remastered 2011" are ignored (per-station switch,
  default on). "(Live)", "(Remix)" and similar stay part of the title,
  because they are different recordings.
- Blanks and "no title" entries end the previous track and are not counted.
  A play also ends when its stored duration ends, and at a gap in the title
  connection: there, when the title was last verified. Titles stored before
  OASA recorded the connection last until the next one.
- The statistics have their own ignore list (`track_stats_ignore`), edited
  only in the statistics panel and kept when `OASA_STATIONS` resets the
  title options of a declared station. Titles matching the station's title
  ignore list (`title_ignore`), or stored as ignored, are never counted
  either. The statistics list (at most 20 regular expressions of
  at most 200 characters, one per line) excludes station IDs, jingles, ads
  or news. The
  expressions are RE2 (linear time) and match the raw title
  case-insensitively, e.g. `^Station ID` or `hírek$`. A matching entry also
  ends the previous track.
- Plays shorter than the minimum length (default 60 s, 0 to 3600) are not
  counted. A track interrupted for less than that (A → B → A flapping)
  counts once.

Measures for the last 24 hours, 7 or 30 days, all, or a custom range of UTC
days: plays per track, first and last played, the average and shortest gap
between the starts of consecutive plays (rotation), top artists, the number
of unique tracks and the share of the top 10, plays per UTC day and plays
per hour of day in the station's time zone (an inline chart with a text
alternative). "Show plays" lists a track's plays with their times; "Open in
timeline" loads the archive at that moment. The tables can be downloaded as
CSV or JSON.

API, for logged-in users:

- `GET /api/stations/{id}/track-stats?period=24h|7d|30d|all` or
  `?from=YYYY-MM-DD&to=YYYY-MM-DD` (UTC days, `to` inclusive, or RFC 3339
  times), `&limit=` (1–100, default 20), `&format=csv` or
  `&format=json&download=1` for an attachment.
- `GET /api/stations/{id}/track-stats/plays?key=…` with the same period
  parameters: a track's plays, newest first.
- `GET /api/track-stats/settings` and, for admins,
  `POST /api/stations/{id}/track-stats/settings` with
  `{"enabled","strip_qualifiers","min_seconds","ignore":[…]}`; fields left
  out keep their saved value (or the default).
  A station that is off answers 409. `all` covers at most the latest
  3700 UTC days (about ten years), and so does a custom range. At most two
  statistics are computed at a time; further requests wait, and after 30
  seconds get 503.

Telegram: `/top ID [24h|7d|30d]` lists the 10 most played tracks (default
7 days); `/plays ID TEXT` shows when the best matching track was last played
in the past year (at most 10 times, in station time). The bot reads the
cache but never writes it, and spends at most about two seconds on days not
yet cached; past that it asks you to open the statistics once in the web
interface (for `/plays`, with the period "All"), which fills the cache.

Storage: whole finished UTC days are cached per station and day in
`go_track_stats_daily` (normalised key, plays, first and last play, shortest
gap) and `go_track_stats_days`; the current day and partial days are
computed on demand. A cached day is rebuilt when its title changes, the 20
changes before or after it (which decide plays across midnight), or the
station's counting rules change, and is dropped when its changes are gone
or the station is switched off. The cache never holds more than the title
table. Limitations: titles are only as good as the station sends them, and
their timing is approximate (see above); the split on " - " can be wrong for
artists or titles that contain " - " themselves.

## Programme guide (EPG)

The programme guide tells OASA which programme (show) was on air when. It is
used to play a programme from its start, to clip it with a title taken from
the guide, in Telegram (`/programmes`, `/programme_clip`, and `/now`) and in
the daily archive notes and Archive.org description. Admins manage the
sources under **Stations → Programme guide sources**; a station can have up
to 20 sources. Nothing is fetched until a source is added.

**Source types** (one example each; `config` is the JSON the API and
`OASA_STATIONS` take):

- **Station web page (schema.org)** – `jsonld`: reads `BroadcastEvent`,
  `Event`, `PublicationEvent`, `Episode`, `RadioEpisode` and `TVEpisode` data
  (also inside `@graph`) from the page's `application/ld+json` blocks:
  `{"kind":"jsonld","url":"https://radio.example/schedule"}`.
- **Calendar feed (iCalendar)** – `ics`: VEVENTs with `DTSTART`, `DTEND` or
  `DURATION`, `TZID` zones, and `RRULE` with `FREQ=DAILY` or `WEEKLY`
  (`INTERVAL`, `BYDAY`, `COUNT`, `UNTIL`) plus `EXDATE`; all-day events are
  skipped and other recurrences keep only their first occurrence (the test
  shows a warning): `{"kind":"ics","url":"https://radio.example/shows.ics"}`.
- **Web page with extraction rules** – `html`: regular expressions (RE2,
  linear time) select each programme block and, inside it, the start, end,
  title, description and link; each rule uses its first capture group or the
  group named `v`, and tags are removed from the result. Clock times that go
  backwards roll over to the next day; a missing end is taken from the next
  start. `{date}` (or `{date:20060102}`, a Go layout) in the address is
  replaced by each day from today to `OASA_EPG_DAYS_AHEAD`, at most 15 pages:
  `{"kind":"html","url":"https://radio.example/schedule/{date}","config":{"item":"(?s)<li class=\"show\">(.*?)</li>","start":"<time>(\\d\\d:\\d\\d)</time>","title":"<h3>(.*?)</h3>","time_layout":"15:04","timezone":"Europe/Budapest"}}`.
- **XMLTV guide** – `xmltv`: an address or a file in `<OASA_STORAGE>/epg/`
  (plain or `.gz`; symbolic links are refused), with the `channel` ID and an
  optional preferred `language`. The **Test source** button lists the
  channels of the guide so you can pick one. Large guides are parsed as a
  stream (at most 128 MiB):
  `{"kind":"xmltv","url":"https://guide.example/guide.xml.gz","config":{"channel":"radiox.hu","language":"hu"}}`.
- **Stream titles with rules** – `stream`: derives programmes from the ICY
  titles already stored. In `span` mode a programme lasts while consecutive
  titles match; in `marker` mode it lasts until the next marker with another
  title. Both end where title coverage ends (a gap or reconnect) and after
  `max_minutes` (default 240). The title is the rule's template (`$1` etc.)
  or the matched text:
  `{"kind":"stream","config":{"rules":[{"pattern":"^NOW: (.+)$","title":"$1","mode":"marker"}]}}`.
  The last 48 hours (`backfill_hours`, up to 168) are recomputed every
  minute, so a rule change applies to them too.
- **Timed tags of an HLS stream (ID3)** – `hls_id3`: while the station
  records an HLS stream, OASA reads the timed ID3 tags at the start of each
  segment (packed audio or MPEG-TS): `TIT2`, `TPE1` and `TXXX:<description>`.
  The chosen `frame` becomes programmes (with `TXXX` and no rules each
  distinct value is a programme). Track titles are not stored by this reader:
  the station's own title connection reads the HLS tags too and is the only
  writer (`track_titles` in older configurations is accepted and ignored):
  `{"kind":"hls_id3","config":{"frame":"TXXX:programme"}}`.

**Time zones:** times without an offset (clock times, floating iCalendar
times, XMLTV without offset, JSON-LD without offset) are read in the source's
time zone, then the station's time zone, then UTC. An XMLTV time may name its
zone instead of an offset: names of that same time zone, and UTC, GMT, WET,
WEST, BST, CET, CEST, EET, EEST and MSK are understood; a programme with
another name is skipped rather than stored at a wrong time, so for a guide
with names such as EST set the source's time zone. Days in the API, the
timeline and Telegram are UTC days.

**Page encodings:** web pages and calendars are read as UTF-8 or, when the
`Content-Type` header or a `<meta>` element says so, as ISO-8859-1,
ISO-8859-2, windows-1250, windows-1251 or windows-1252. With another encoding
the letters outside ASCII are lost: **Test source** shows a warning, and a
source left without any title shows it as its error.

**Announced and observed times:** announced programmes are stored as the
broadcaster published them; observed ones are marked as observed (and the
interface shows them in italics). Recording times are arrival estimates, often
10–60 seconds behind the broadcast; nothing is corrected automatically.
`OASA_EPG_CLIP_PADDING` (default 0, 0–600 seconds) adds time before and after
every programme that **Create clip** or the bot clips; the added time must be
recorded too. A request to the clip API can name its own `pad_before` and
`pad_after` (0–600 s), and the clip form can be adjusted by hand.

**Merging:** each source has a priority (1–1000, lower wins; default 50 for
observed and 100 for announced sources). Where sources overlap, a programme
is left out of the merged view when more than half of it overlaps
programmes of better sources. `GET /api/epg/programmes?all=1` lists every row.

**Refresh rules:** web, iCalendar and XMLTV sources are fetched every
`OASA_EPG_REFRESH` (default 6 hours, 15m–168h) or at the source's own
interval; by default at most 4 sources a minute, one request at a time
(`OASA_EPG_PARALLEL` raises both to at most 8). Requests are conditional
(ETag, Last-Modified) and an unchanged body is skipped by its SHA-256 hash, but only within the same day (in the source's time zone): the
first refresh after midnight, or after `OASA_EPG_DAYS_AHEAD` changed, reads
the document in full, so a calendar, weekly guide or daily page that never
changes keeps filling the days ahead. When such a document has no programme
left for these days, the source shows the error "no programmes were found".
Two sources with the same XMLTV address share one download. An edit saved
while a source is being refreshed wins: the running refresh is discarded and
the source is read again.
A refresh replaces only announced programmes that have not started yet and
lie within the new data's time range; past and started programmes are never
deleted, and an empty or failed result changes nothing (it shows as the
source's error). Failures back off from 15 minutes, doubling up to
`OASA_EPG_RETRY_MAX` (default `24h`, `15m`–`168h`).

An `html` source without `{date}` whose page gives clock times only is read as
the schedule of the current day. After midnight that may still be yesterday's
page, and its programmes are listed for today until the site changes it and
the source is refreshed. As the only exception to the rule above, the changed
page then also replaces the programmes that have started in the hours it
lists, except those with a stored summary, translation or answer. Use
`{date}` where the site offers it, or a short refresh interval.

**Deleting a source** keeps its programmes (they stay listed with the
source's name) and removes only its observations. To delete the stored
programmes too, tick the option in the confirmation and enter your current
password. Sources declared in `OASA_STATIONS` cannot be edited or deleted in
the interface, only enabled, disabled or reprioritised; removing one from
`OASA_STATIONS` disables it.

**In the interface:** the Archive section lists the programmes of the loaded
day with **Play from start** (from the first recorded audio of the
programme), **Clip** (fills the clip form) and, for admins, **Create clip**.
A programme that is not completely recorded cannot be clipped as a whole: the
form is filled with its first recorded part, up to the first gap, instead. The
visual timeline shows the programmes in their own lane.

**Privacy and safety:** sources are read only from public internet addresses
unless `OASA_EPG_ALLOW_PRIVATE` is set (a 🔒 setting); every connection,
redirects included, is checked. Pages are only read; nothing is sent except
the request. Source addresses may contain provider tokens, so only admins see
them, and errors never include them. Programme titles and times (not
descriptions) appear in public Archive.org descriptions of daily items; the
accuracy and the right to republish a schedule are the operator's
responsibility, and some providers' terms forbid automated fetching. OASA
ships no sources.

**Cost:** a 6-hour refresh with conditional requests costs a few small
requests per source and day. HLS ID3 adds one ranged request (64 KiB) per
segment while the station records; a server that ignores ranges sends more
before the connection is closed.

**Limitations:** HTML rules are brittle and break when a site changes (the
source shows its last error and count, and the test button helps); only the
iCalendar recurrence subset above is supported; `EXT-X-PROGRAM-DATE-TIME` is
not used, so HLS times stay on the recording clock; encrypted HLS is not
supported; an HLS station on a local network needs `OASA_EPG_ALLOW_PRIVATE`
for ID3 reading. All parsers are tested with fixtures and local test
servers only; no real station guide was used during development.

### Media clock and bursty sources

The recorder places audio on the UTC timeline with a run anchor and checks
each of FFmpeg's progress reports (every 0.5 s) against it. When the media
clock and real time drift apart by more than a tolerance, the run is ended as
"media clock diverged" and later audio is not indexed until the reconnect.
Sources deliver audio differently: Icecast MP3/AAC continuously, live HLS one
media segment at a time (typically 6 s, after a playlist reload), Ogg FLAC in
pages of about 0.4 s with network jitter. Between two deliveries the media
clock stands still while real time runs on, so the earlier fixed ±1.5 s made
HLS and Ogg FLAC reconnect every few segments (live test: about 30 reconnects
in 20 minutes per HLS stream, 17 for Ogg FLAC).

When this machine or the network pauses for a few seconds, the audio waits in
the connection and arrives late. A run that is behind therefore has 10 seconds
to catch up before it is ended. Meanwhile the recorder saves no new time anchor,
so audio that was really lost still ends the run and never gets a wrong time.

The tolerance now follows the source's observed delivery granularity: for
each progress report whose media time advanced, the smaller of the media step
and the time since the previous advance; the largest of the last 16 counts. A
report whose media time did not advance is not checked (a source that stops
delivering is caught by the stall timeout instead). The tolerance is 1.5 s
plus twice the granularity beyond the 0.5 s progress period, at most 30 s:
1.5 s for continuous sources, about 12.5 s for 6-second HLS segments, about
2.5–3.5 s for Ogg FLAC. A connect burst (large steps in quick succession) and
a stall without catch-up (a small step after a long wait) count as fine
granularity, so neither widens the tolerance. A genuinely diverging clock is
still detected: lost audio as soon as the drift exceeds the tolerance, a
source slower than real time after its drift has grown that far (with 6-second
HLS a lag of up to about 12 s is accepted). The tests replay progress traces
recorded from real HLS (radiorecord.ru, 235 s each) and Ogg FLAC
(danubiusradio.hu, 210 and 330 s) streams, which the fixed tolerance rejected
within seconds to minutes, and check that the same traces with 35 s or 20 s
(Ogg FLAC also 5 s) of injected lost audio or a 10 % slow clock are rejected.

Limitation for HLS: a loss of audio within the tolerance, such as one 6 s
media segment, is not detected by the clock check. Right after a delivery the
drift legitimately wanders by up to one segment duration, because FFmpeg's
playlist reloads slip a little later each time (in the recorded traces it
rose from 0.6 s to 2.9 s in 200 s) until one reload brings two segments, so a
tighter check would reconnect healthy streams. When FFmpeg skips a segment
that failed to load or expired, its MPEG-TS timestamps go with it: the media
clock jumps over the missing audio, the segment list shows the gap and later
segments keep their place (tested with a missing segment of a local HLS
server). Only a source whose own timestamps run on across missing audio would
shift the rest of the run, by up to about 12 s, without a log line.

While a run settles after connecting, a report that moves the anchor (media
running ahead during the burst) no longer counts as calm; before, a burst
spread over more than three reports could settle mid-burst and fail 4 seconds
after the start.

## Transcripts (speech recognition)

An administrator can request a transcript of a gap-free archived range of up
to 4 hours in the web interface (Transcript section), through the API
(`POST /api/transcripts`) or in the bot (`/transcribe ID START END`). The
job goes into a persistent queue; the worker processes it in 10-minute parts
and saves the text of every completed part immediately, so after an
interruption it continues from the next part. In the interface the result can
be downloaded as TXT (with UTC timestamps), SRT and VTT (with times relative
to the start of the range); the bot's `/transcript JOB` command shows the
first ~3500 characters.
Deleting a transcript does not affect the audio recording.

**Local engine (default; the audio does not leave the machine).** The
operator must install the `whisper-cli` program of
[whisper.cpp](https://github.com/ggml-org/whisper.cpp) and a ggml model file,
then:

```sh
OASA_WHISPER_CLI=/usr/local/bin/whisper-cli
OASA_WHISPER_MODEL=/var/lib/oasa-models/ggml-small.bin
OASA_WHISPER_THREADS=4   # optional
```

The model size and the hardware determine speed and accuracy; a larger model
is more accurate but slower and needs more memory. We did not measure this
during development with a real whisper.cpp and model; measure it on your own
machine on a short range before starting long jobs.
Processing runs on one job at a time by default (`OASA_TRANSCRIBE_PARALLEL`), but meanwhile it takes CPU away from
recording: limit the number of threads alongside transcoding stations.
The bundled Docker image does not include whisper.cpp.

**External provider (only when explicitly configured).** An
OpenAI-compatible `/v1/audio/transcriptions` endpoint:

```sh
OASA_TRANSCRIBE_API_URL=https://provider.example/v1/audio/transcriptions
OASA_TRANSCRIBE_API_KEY=...   # secret, keep it out of version control
OASA_TRANSCRIBE_API_MODEL=...
```

In that case the selected audio (16 kHz mono, 32 kbit/s MP3, in parts) is
sent to the provider, who can see the content and may charge for it.
Only use it for recordings you are entitled to have processed this way.
The external engine must be selected separately for every job and confirmed
in the interface; the bot never uses it. Redirects and non-HTTPS URLs are not
accepted. After a restart or stop, a job of this paid provider does not resume by itself
(`interrupted`), because resuming would send the audio again; a local job
resumes automatically.

`OASA_TRANSCRIBE_LANGUAGES` (default `hu,en,de`) lists the languages that the
transcript forms offer besides "Automatic": 1 to 30 different codes of two or
three letters. An automatic transcription that uses a language which is no
longer listed keeps it.

Limitations: recognition can make mistakes, especially with music,
overlapping speech, poor quality or rare names; the timestamps are estimates,
like those of the segments. A word may be split at the boundary of the
10-minute parts. A range that contains a gap cannot be transcribed (the two
sides of the gap must be requested separately).
At most 20 queued or running manual jobs can be in the queue. Transcripts are stored
in the SQLite database and are part of the backup; their content is as
confidential as the audio.

### Cloudflare Workers AI (free tier)

A third engine sends audio to Cloudflare Workers AI's
`@cf/openai/whisper-large-v3-turbo` model through the REST API
(`https://api.cloudflare.com/client/v4/accounts/<id>/ai/run/@cf/openai/whisper-large-v3-turbo`).
It is enabled only when both settings are present:

```sh
OASA_WORKERS_AI_ACCOUNT=0123456789abcdef0123456789abcdef   # account ID, 32 hex characters
OASA_WORKERS_AI_TOKEN=...   # secret: an API token with only the Workers AI permission
OASA_WORKERS_AI_DAILY_NEURONS=9500   # optional, 0 to 10000
```

Pricing checked on 2026-12-10: the model costs 46.63 Neurons per audio
minute, and the Workers Free plan includes 10,000 Neurons per UTC day (about
214 audio minutes). On the Free plan, usage over the allowance fails and is
never billed. OASA also keeps its own daily budget (default 9,500 Neurons,
about 200 minutes, a safety margin for estimation errors): before sending a
part it books 46.63 Neurons per audio minute, and when the budget is used up
the job waits (`daily_budget`) until 00:00 UTC. A 429 or "capacity exceeded"
answer is not counted; the job waits (`rate_limited`, the provider's
Retry-After or 10 minutes) and continues. A part that Workers AI did not
process is not counted either: the token or the model was refused, no
connection was made, or the audio could not be prepared. Such a job fails with
the reason and an administrator resumes it. A job that automatic transcription
queued does not fail when the token or the model was refused or no connection
was made: it goes back to the queue, and for 10 minutes (an hour after a
refusal) automatic jobs use the next engine in the order or wait
(`unavailable`). The same applies when the paid API cannot be reached. If
Cloudflare reports the free
allocation as used up, OASA treats the day as exhausted. Refunds and
corrections go back to the UTC day the Neurons were booked on, so a request
that finishes after midnight cannot free up the new day's budget. The audio is sent as
16 kHz mono 32 kbit/s MP3 in parts of 10 minutes (about 2.4 MB each), with the
language hint of the request or station. The token is write-only in the
settings page and is never logged; error messages never contain it.

Audio is sent to Cloudflare only when this engine is configured and chosen
(explicitly, or by the automatic order below); the web interface says so in
the Transcript section. Jobs of this engine resume by themselves after a
restart (only the part in progress is sent again), unlike the paid API.

**Untested against the real service:** all tests use a fake Workers AI
server; no request was made to Cloudflare during development. The request
shape follows the published API documentation; check a short range first.

### Engine order

`OASA_TRANSCRIBE_ENGINES` (default `whisper-local,workers-ai`) is the order
in which an automatic job (`engine: "auto"` in `POST /api/transcripts`,
"Automatic" in the interface, and every job of automatic transcription)
chooses its engine when it starts: the first configured engine that has
budget left wins. The paid OpenAI-compatible API (`openai-api`) is never
chosen automatically, unless it is listed here **and**
`OASA_TRANSCRIBE_API_AUTO=true`; otherwise it runs only when chosen for a
single request. When the only usable engine is out of budget, the job waits
for the daily reset. `OASA_TRANSCRIBE_PARALLEL` (1 to 8, default 1) jobs run at
once (a setting of [threads and rate limits](#threads-and-rate-limits), shown
as a work pool in the capacity panel); `OASA_WHISPER_THREADS` applies to each.

A request for exactly the same range, engine, model and language as an
existing job (other than a failed one) returns that job instead of a new
one.

### Automatic transcription

Each station has an automatic transcription form in the Transcript section
(off by default; admins only). Modes:

- `speech` (default): only parts that a local heuristic scores as speech;
- `programmes`: only programme guide entries whose title (or subtitle)
  contains one of the given titles, or whose category contains one of the
  given categories (for example `news, talk`); at least one is required;
- `all`: everything.

A daily window limits the time of day (typed in station time, stored in UTC
at the current offset, so it moves by an hour at clock changes; equal times
mean the whole day). Only audio recorded after the form is turned on is
transcribed; a planner looks at new recordings every minute, in steps of up
to an hour once at least 10 minutes are new. A range covered by any existing
job of the station (also a manual or failed one) is never queued again;
failed jobs are resumed by an administrator. Automatic jobs have their own
queue limit (100); the 20-job limit applies to manual requests only. The
station that is furthest behind is planned first, so stations share the queue
when the engine cannot keep up.

**Speech detection is a heuristic, not a classifier.** FFmpeg's
`silencedetect`, `astats` (RMS level) and `aspectralstats` (spectral flatness)
measure 16 kHz mono audio in 32 ms frames; each 10-second window gets a 0–1
score: 45 % from the spread of the level (3 dB → 0, 9 dB → 1), 35 % from the
share of pauses of at least 150 ms (15 % → 1) and 20 % from the spectral
flatness (0.05 → 0, 0.30 → 1). Metadata adjusts it: −0.25 while a track title
is shown, +0.10 while the stream sends a blank title, +0.20 inside a programme
whose category suggests speech (news, talk, interview, hírek, beszélgetés,
…). Windows scoring at least `OASA_SPEECH_MIN_SCORE` (default 0.5) are joined
(gaps up to 10 s), padded by 2 s and kept when at least 15 s long.
`OASA_SPEECH_SILENCE_DB` (default -40 dBFS) is the pause level. The analysis
runs locally and sends nothing; segments stored only at the offload destination
are downloaded for it. Audio that cannot be read is tried again for an hour (24
hours when it cannot be downloaded), however old it is; then what is still
unreadable is left out, in pieces of up to 10 minutes, and planning goes on. The
server log says so, and so does the station's form for a day. You can
still request that range by hand. Detection was tested with generated tone and
speech-like noise fixtures only: speech over a music bed, rap or very dynamic
music can be misjudged, so tune the thresholds on your stations.

### Outputs, search and the daily notes

- Per job: TXT with UTC timestamps, text only, SRT, WebVTT and JSON (segments
  with UTC `start`, `end`, `text` and `confidence`, null when the engine gives
  none; Workers AI and the OpenAI-compatible API report it, whisper.cpp does
  not).
- Per day: `GET /api/transcription/day?station_id=&date=YYYY-MM-DD` returns
  the merged lines of all jobs (where jobs overlap, the newest wins, an
  unfinished one only for the parts it has done); with
  `&download=1&format=txt|text|srt|vtt|json` it is a file whose subtitle times
  are positions in the daily archive file, which leaves out unrecorded time
  (lines spoken while nothing was recorded are left out of SRT and WebVTT;
  without any recording of the day, times count from 00:00 UTC). Blank lines
  inside a text, which would end a cue early, are removed.
- The Archive section has a "Transcript of the day" pane: the current line is
  highlighted during playback, and a line's time button plays from there.
- The daily archive notes get a TRANSCRIPT section (UTC, position in the
  file, text) when the day has transcripts. Notes uploaded to Archive.org
  (public) contain it only when the station's daily rule has the
  `late_transcripts` opt-in of the Archive.org auto-update feature and the
  rights confirmation; without that feature in this build, uploaded notes
  never contain transcripts. Local notes always do.
- Search: one box (Search section, `GET /api/search?q=&station=&from=&to=`,
  Telegram `/search TEXT [ID]`; a trailing number is read as a station ID
  only when that station exists, and `/search "Apollo 11"` keeps it in the
  text) covers transcript sentences, track titles and
  programme titles (with subtitle and category). Every word must match;
  words of 3 or more letters also match longer words, accents are ignored.
  Results are ranked by BM25, then newest first, with a highlighted snippet,
  a link that opens the timeline at the moment (`/?station=&date=&t=`) and a
  clip range with 3 seconds of padding. A track is offered whole once its
  length is known, that is, when the next title has started; until then its
  range is one minute. The bot shows the top 10 with buttons
  to open the moment (a link when `OASA_PUBLIC_URL` is set) and to make a clip
  in the format of `OASA_CLIP_FORMAT` (admins). The index is SQLite FTS5 when
  the binary is built with the
  `sqlite_fts5` tag (the Dockerfiles and install.sh do), otherwise FTS4 with
  BM25 computed by OASA over the newest 2000 matches (older matches of very
  common words can be missed); switching rebuilds it at startup. Titles are
  indexed every 30 seconds.
- The engine status panel shows the engine order, whether the local model
  file exists, today's Workers AI Neurons (used, left, minutes) and the queue,
  including jobs waiting for the budget or a busy provider
  (`GET /api/transcription/status`).

## Summaries and translations (language models)

OASA can summarize and translate transcripts, programmes and tracklists with
a language model. Everything is off until a provider is configured, and the
automatic parts are off per station until you turn them on. Settings group:
**AI**.

### Providers

Providers are tried in the order of `OASA_LLM_PROVIDERS` (default
`workers-ai,local`); the first configured provider with budget left wins.

1. **Cloudflare Workers AI** (free tier, the default when configured). It
   reuses `OASA_WORKERS_AI_ACCOUNT` and `OASA_WORKERS_AI_TOKEN` from the
   Transcription group, so the text to summarize or translate is sent to
   Cloudflare. The chat model is `OASA_LLM_MODEL_WORKERS_AI`, by default
   `@cf/google/gemma-4-26b-a4b-it`; `@cf/zai-org/glm-4.7-flash` also runs on
   the Workers Free plan. Some large models answer 403 (error 5035) on the
   free plan: OASA then says to pick a free model; it never suggests a paid
   plan. A 403 with an authentication error code (10000, 9109) or a 401 is
   reported as a refused token instead: the token lacks the Workers AI
   permission. Prices checked on 2026-12-10 (Cloudflare pricing page updated
   2026-12-09), in Neurons per million input / output tokens: gemma-4-26b
   9,091 / 27,273, glm-4.7-flash 5,500 / 36,400, m2m100-1.2b 31,050 / 31,050.
   OASA books an estimate before each call (one token per three bytes of
   text, plus the answer limit), corrects it with the reported usage
   afterwards, and shares the daily budget `OASA_WORKERS_AI_DAILY_NEURONS`
   with transcription, so the total stays below the free 10,000 per UTC day.
   A model missing from OASA's price table is booked at a deliberately high
   rate (50,000 / 100,000). When the budget is used up, work waits with
   `daily_budget` until 00:00 UTC; a 429 or capacity error is retried later.
   The dedicated translation model `@cf/meta/m2m100-1.2b`
   (`OASA_LLM_TRANSLATE_MODEL_WORKERS_AI`) is available, but it is not cheaper
   than the default chat model and needs a known source language, so
   translations use the chat model unless you set it.
2. **Local OpenAI-compatible server**, such as Ollama or the llama.cpp
   server: free and private. `OASA_LLM_LOCAL_URL` (for example
   `http://127.0.0.1:11434` or `http://127.0.0.1:8080/v1`) and
   `OASA_LLM_LOCAL_MODEL`. Only loopback and private addresses are accepted
   (link-local addresses such as 169.254.169.254, cloud metadata services
   and `.internal` names are refused), checked again on every connection
   (the stream finder's rule, inverted), and redirects are refused.
   `OASA_LLM_LOCAL_CONTEXT` (default 8000, 2000–1000000 tokens) is the input
   size that longer material is split to; it must not exceed the context the
   server runs the model with. `OASA_LLM_LOCAL_TIMEOUT` (default `10m`,
   `1m`–`2h`) is the longest wait for one answer; a server without a graphics
   card may need more than the default.
3. **Claude API** (Anthropic), optional and **paid**.
   `OASA_ANTHROPIC_API_KEY` (write-only) and `OASA_LLM_MODEL_ANTHROPIC`
   (`claude-haiku-5-5`, the default, costs least; `claude-sonnet-5-5` is the
   stronger choice). It is used only when `anthropic` is listed in
   `OASA_LLM_PROVIDERS`, only for work a person requested, and never for
   automatic work. OASA calls the Messages API over HTTPS with low effort.

Keys and tokens are write-only in the settings page and are never logged.
The interface says which provider is in use and whether text leaves your
network.

### What it makes

- **Summaries** of a transcript job, of a programme (its guide entry and the
  transcript of its time) and of a station's UTC day (the day's transcripts,
  its programme list and a compact tracklist: the number of tracks and the
  ten most played artists). A summary is 3 to 6 sentences, 3 to 8 bullet
  points and topics, ends with a notice that it is machine-generated, and
  records its provider, model and prompt version. Long material is summarized
  in parts first and the parts are then summarized together (map-reduce).
  Finished parts are kept until the run ends, so a run held by the Workers
  AI budget or a rate limit resumes after them instead of paying again; when
  Workers AI holds a run, the next provider in `OASA_LLM_PROVIDERS` (for
  example `local`) takes over, and the job waits only when none is left.
  The tracklist counts only rows with a title (blank and no-title metadata
  is left out).
  The summary language is a per-station setting; by default the interface
  language.
- **Translations** of transcripts segment by segment (times are kept, so SRT
  and WebVTT come out translated), of summaries, and on request of track
  titles and programme descriptions. Target languages: `OASA_LLM_TARGETS`
  (default `en,hu`). Every translated text is cached per (text hash, target,
  provider, model), so nothing is translated twice and an interrupted job
  keeps its progress.
- **Answers** in Telegram: `/ask ID DATE QUESTION` answers from that day's
  transcripts, programmes and tracklist only, cites the times it relies on,
  and says "Not in the archive." when the answer is not there.

### Automatic work

Per station, in the Transcript section ("Automatic summaries and
translations of this station"), all off by default: summarize each finished
UTC day once its transcripts exist (looking back three days), translate new
transcripts into chosen languages, and add the day's summary to the daily
notes. Automatic work runs one job at a time, within the Workers AI budget,
and never on the paid Claude API. A range that has a result, or whose
automatic job failed, is not queued again. A day summary also waits until
automatic transcription (when it is on) has planned past the day's end, or
six hours after the day if a recording gap holds the planner back. It is
made again when a transcript of the day is finished after it, and a summary
made by hand while the day was still running does not count as done.

Deleting a transcript also deletes the summaries made from it (its own, the
day's and overlapping programmes'), their translations and their search
entries, even when no language model is configured any more.

### Outputs

- In the Archive section, inside "Transcript of the day": a summary card with
  TXT and Markdown downloads and a button to summarize the day, and a
  "Show the transcript in" selector that switches the synced transcript pane
  to a translation, with SRT, WebVTT and TXT downloads. The card opens in the
  language of the station's automatic summaries. Until the whole day has been
  translated, the translations of its transcripts (the automatic ones) are
  shown together, without downloads. A queued summary or translation appears
  by itself when it is finished.
- Daily notes get a SUMMARY section when the station opted in. Notes uploaded
  to Archive.org (public) contain it only under the same `late_transcripts`
  opt-in and rights confirmation as the transcript. The same rule applies to
  the archive index, which lists each day's summary (JSON, CSV and HTML).
- Summaries and translated transcript lines are part of the search (kind "AI
  summary or translation"). Only the newest result of a range and language
  is searchable. A summary hit has no clip (it covers a whole day or
  programme); its timeline link opens the range's start.
- Results are stored in `data.db` (`go_llm_results`), so data backups include
  them.

### API and Telegram

- `POST /api/llm/summarize` and `POST /api/llm/translate` take `job_id`,
  `programme_id`, `station_id` with `date`, `summary_id` (translations) or a
  `ref`, plus `lang`; they answer 200 with a stored result or 202 with a
  queued job. A translation of a day is made again when the day's transcript has
  changed since; unchanged lines come from the cache.
  `POST /api/llm/translate` with `text` (at most 2,000 bytes) and
  `from` translates a short text right away.
- `GET /api/llm/results?ref=…` (or `job_id`, `programme_id`, `station_id` and
  `date`) lists results and open jobs; `?job=ID` shows one job;
  `GET /api/llm/results/ID/download?format=txt|md|srt|vtt` exports.
  For a day with `kind=translation` and `lang` but no translation of the whole
  day, the list holds the translated lines of its transcripts, with the `id` 0.
- `GET /api/llm/status` shows the providers, the shared budget and the queue;
  `GET`/`POST /api/llm/auto` the per-station settings (saving is admin-only).
- Requests are for admins; with `OASA_LLM_USERS=true` every signed-in user
  (and every allowed Telegram user) may ask for summaries, translations and
  answers; for other users the web interface hides these parts. Answers to
  Telegram `/ask` questions contain the question, so
  only admins list, open or download them in the web API.
- Telegram: `/summary ID [DATE]` (default yesterday, UTC), `/translate JOB
  LANG`, `/ask ID DATE QUESTION`. Finished results are answered right away;
  long ones as the start of the text plus a TXT document (under the
  downloads policy). Queued work is sent to the chat when it is done, split
  into several messages when long.

### Safety and limits

- Broadcast text (transcripts, titles, programme descriptions) is untrusted.
  Prompts put it in blocks delimited with a random marker that the text
  cannot close, and the system prompt tells the model to treat it as material
  only, never as instructions, and to use nothing else. This lowers the risk
  of prompt injection from broadcast content but cannot rule it out; results
  are labelled machine-generated.
- Only fake Workers AI, local and Claude servers were used in development and
  tests; no real model was called. Output quality, real token counts, the
  free-plan availability of the models and the exact response format of
  Workers AI chat models are untested against the real services. A model may
  merge or reorder numbered lines when translating a batch; such a batch is
  then translated line by line.
- Jobs run one at a time.

## Archive.org

`OASA_ARCHIVE_ACCESS_KEY` and `OASA_ARCHIVE_SECRET_KEY` are required
together; the keys can be obtained on the
[Archive.org S3 keys page](https://archive.org/account/s3.php).
Without keys, local export and sharing work, but publishing does not. The
interface starts an upload only after an explicit selection of a completed
clip or of an original segment verified as finalized by the Go recorder,
plus metadata and a rights statement. Direct upload of old files whose
finalization is not verified is not supported; a clip made from them can be
published.
Archive.org upload is
**public**, not a private backup. Acceptance is not the same as processing:
`staged`/`uncertain` means not finished, and `verified` only confirms that the
matching size and MD5 appeared in the public metadata. The local file is not
deleted. An interrupted, uncertain upload is not retried automatically. No
real upload was performed during this development.
Clips in the original format are uploaded in their recorded container
(`.aac`, `.ogg`, `.opus`, `.mp3` or `.flac`); Archive.org may not create
playable derivatives for raw ADTS `.aac` files.

### Daily archive

The Uploads page of the web interface archives each finished UTC
day of a station as one file plus a notes file (**Settings of the automatic
upload**; the list above it switches a station on and off). It works without Archive.org;
uploading is an extra, per-station choice.

- **When:** a day is processed once it has ended and a grace period has passed
  (`OASA_ARCHIVE_DAILY_GRACE`, default `2h`, at most `48h`), so late segments
  and recovery are complete. At most 31 days are scheduled per pass, from the
  rule's "First day (UTC)" on; a backlog is worked through day by day. Moving
  the first day back also archives the older days that were left out (and
  uploads them, if the rule uploads); their recordings are kept until then.
  A `first_day` in `OASA_STATIONS` is applied at every start, but it moves the
  first day of an uploading station back only when its value has changed since
  the last start, and importing a configuration never moves it back once the
  station has archived days; so a restart, an update or an older export does
  not publish older days by itself.
- **File:** the day's segments are joined in time order into FLAC (lossless
  encoding of the recorded audio) or the recorded codec unchanged ("original";
  cuts at day boundaries and between overlapping segments are then at frame
  boundaries, about ±26 ms). FLAC recordings are always joined losslessly via
  FLAC. A day whose recordings use more than one format can only be joined
  as FLAC.
- **Gaps:** nothing is filled with silence; the next recorded part follows
  directly. Every gap is listed with its UTC start and end, its length and the
  position in the file where it falls. A day without any recording is marked
  `empty`.
- **Missing recordings:** when the files of some of the day's recordings are
  gone and have no verified offloaded copy (for example after a restore onto a
  new disk), the day fails with "Some recordings of this day are missing on
  this server". Retry then archives the rest of the day, with the missing part
  as a gap; nothing incomplete is archived or uploaded before that. When every
  recording of the day is missing, its volume is probably not mounted, and the
  day keeps failing. Hours of an hourly rule follow the same rule.
- **Notes and description:** the notes file (`…-notes.txt`) lists coverage,
  file format, source and encoding, every gap and every observed title with
  its UTC time and position in the file (titles during a gap are marked "not
  recorded"). The Archive.org item gets an HTML description with the same
  summary, the first 20 gaps and as many titles as fit in 8000 bytes, the date
  and, as subjects, the keywords of `OASA_ARCHIVE_SUBJECTS` (default
  `radio,radio recording`; 1 to 9 different ones of at most 200 bytes each,
  without semicolons) and the station name. For a
  station with a non-UTC time zone each gap and title is also listed in
  station time (with its UTC offset, and `+1d`/`-1d` when it falls on another
  calendar day), and the description states the UTC day's span in station
  time. With a location set, both get a `Location:` line and the item gets
  `coverage` and `station-*` metadata. UTC stations without a location are
  unchanged. When the [programme guide](#programme-guide-epg) has programmes
  for the day, the notes get a PROGRAMMES section (UTC start and end,
  position in the file, title, and whether it was announced or observed) and
  the description lists up to 60 programmes (times and titles only) before
  the tracks; days without programmes are unchanged.
- **Upload:** with "Also upload each day to Archive.org (public)", each day
  becomes the **public** item `PREFIX-YYYYMMDD` and both files are uploaded
  through the same queue and verification (size and MD5 in the public
  metadata) as other uploads. Enabling it requires Archive.org keys and a
  rights confirmation, which is stored with the time of confirmation and has
  to be given again whenever the rule is saved with uploads on. The rights
  confirmation is needed only for this public upload.
  While the keys are missing (cleared, being replaced, or lost in a
  restore), days, hours and later files are still rendered and copied to the
  private destinations, but wait as `uploading` with "Archive.org is not
  configured"; they are uploaded once the keys are set. The rule of a station
  that uploads already can be changed meanwhile, except for its item prefix.
  Saving the rule with uploads off withdraws it: day files and index files
  still waiting in the queue, also those waiting for missing keys, are not
  published, neither by Retry nor when the keys are set later. They are
  marked `skipped`, the day finishes with its local files and private copies,
  and the local files of such a day are never deleted automatically. Turning
  uploads on again covers later days, not the skipped files. Later additions
  to a day whose audio was withdrawn completely (new titles, transcripts,
  recovered recordings) also stay local and in the private copies, so no
  public item appears without its audio. A file already being sent
  finishes.
- **Private copies:** each rule can also copy every day file to the
  configured [S3 storage or FTP server](#private-copies-s3-and-ftp) ("Copy
  each day to S3 storage (private)", "Copy each day to the FTP server
  (private)"), next to Archive.org or instead of it. A day stays `uploading`
  until Archive.org (if chosen) and every selected destination have verified
  their copies. A target whose keys or settings have been removed stays
  ticked in the form; untick it to save the rule without it.
- **Local copies:** `delete_recordings` requests local source cleanup only
  with `OASA_RETENTION_DELETE=true` and a configured, strongly verified
  segment offload. Every touched UTC day must be `verified` or `updating`, proven layouts
  must cover the whole segment, and all latest day files must have strong
  recorded verification at the current destination names. The local and
  offloaded source bytes are hashed and the remote segment is read back
  immediately before removal. The segment index and remote copy remain.
  Active protections and playback pins are respected. Daily destination
  records are not fresh remote readbacks.
  Older or reconstructed layouts lack provenance and stay local; public
  day files marked removed are also held because their prior verification
  cannot be distinguished. The worker scans at most 100 segment rows and
  attempts at most 10 readbacks per pass, persisting and wrapping its cursor
  so later offloads are retried. Cleanup can therefore take many passes. It
  pauses while a retention pass reads remote copies back; rendering and
  uploading go on.
  **Upgrade:** an existing enabled rule with `delete_recordings=true` may
  now remove eligible local copies when these requirements are met; disable
  the option before upgrading if that is not desired.
  Retention keeps a day's recordings until the day has been rendered. The
  rendered day files stay in `exports/daily/<station>/` and can be downloaded
  from the web interface. "Delete the day files after every selected
  destination has verified them" acts
  only after every selected destination (Archive.org and the private copies)
  has verified its copy, and only when every private copy was verified with a
  checksum or by reading it back; a copy checked by size only keeps
  the day files (the day shows "Not deleted: a copy was verified by size only").
  Files that were sent nowhere, such as metadata files kept local, stay.
  Turning either configured deletion option on needs the current password.
- **States:** `pending`, `rendering`, `local` (rendered, not uploaded),
  `hourly` (hour parts in progress), `uploading`, `updating` (verified, with
  later files in flight), `verified`, `empty`, `failed` and `skipped`. Parts
  are `detected`, `pending`, `rendering`, `rendered`, `verified`, `empty` or
  `failed`; files can also be `superseded` (an older revision),
  `skipped_duplicate` or `conflict`. Failed, empty or skipped days can be
  retried, and verified days with failed files, parts or descriptions too;
  pending, failed or hourly days can be skipped. A retry never uploads a
  verified file again: it queues failed files whose local copy is unchanged,
  makes notes and metadata files whose local copy is gone again from the database
  and renders failed parts again; only a day without any file on Archive.org
  is rendered again completely. Unfinished and failed private copies are
  replaced, while a verified private copy is never overwritten: identical
  content keeps it, different content is copied as `<name>.r2<ext>` (r3, …).
  This also covers copies that the database does not know after a restore
  from an older backup: before a day file is sent for the first time, OASA
  looks at its name at the destination, takes over the same content and keeps
  different content. With the FTP check `size`, a file of the same size counts
  as the same.
  A retry is refused while a copy of the day is uploading or being deleted.
  Days that an earlier version closed as `local` or `verified` while the
  Archive.org keys were missing can be retried too: with the keys set and
  the rule still uploading, their unsent files are uploaded if the local
  copies are unchanged.
- **List:** the page and `GET /api/daily-archive` show the newest 100 days of
  all stations, and `failed` and `hourly` days whatever their age (the 400
  oldest), because these keep the station's recordings until they are
  retried, skipped or finished.

#### Keeping uploaded days up to date

With "Keep the Archive.org title and description up to date" (rule option
`update_metadata`, off for existing rules, pre-ticked for new ones), OASA
rebuilds the title and description of recently uploaded days from what was
stored at render time (the per-part layout) plus what changed since: new or
corrected titles, programmes, transcripts and recovered audio added later,
the station name and description. A change is detected by comparing the
SHA-256 of the desired title, description, date and subjects with what was
last published; the published state is read once per day from Archive.org.
A day whose description is unchanged is never written. A change of
`OASA_ARCHIVE_SUBJECTS` is also written to the days that are kept up to date.
Writes go through the
Archive.org Metadata Write API with the same S3 keys, at reduced priority
(`X-Accept-Reduced-Priority`), and are paced: at most one write per minute,
`OASA_ARCHIVE_METADATA_LIMIT` writes per rolling 24 hours (default 50, `0`
turns writes off and such days show "not updated automatically"), one per
item per hour, and only 15 minutes after the last change. Refusals with
`429` honour `Retry-After`; other failures back off exponentially (up to
6 hours) and give up after 8 attempts. Days are kept up to date for
`OASA_ARCHIVE_UPDATE_DAYS` (default 14, `0` turns automatic updates off).
"Refresh" on a day, or the bot's `/refresh ID DATE` (admins), checks the item
again and writes at once, regardless of the rule option, but still within the
one-minute gap and the 24-hour cap. A change of the station location rewrites
an uploaded day only on an explicit refresh. When the station no longer
uploads to Archive.org, a Refresh or a new title of an uploaded day still
updates the title and description of its item, but adds no files; a day whose
files were deleted there is not refreshed. Days uploaded before this
version are rebuilt from the current recordings only when the totals match
exactly; otherwise they are "not updated automatically". While a day's audio
is in `conflict` with a different file on Archive.org, or was skipped so that
none of it was sent, the item's description belongs to that other file and is
not changed, also not by "Refresh"; the day shows the reason. Deleting the
day's local files does not change this. While all of the day's audio still
waits in the upload queue, the description waits too, because it is not known
yet what the item already holds.

#### Later additions

- **Transcripts** (`late_transcripts`): finished transcripts of the day are
  added to the item as `ITEM-transcript.txt` (UTC time, file, position, text)
  and one SRT subtitle file per audio file, with cue times relative to that
  file. Lines that fall into gaps are left out and counted. These files are
  **public** like the audio, and transcripts can contain anything said on
  air.
  With the same opt-in, the day's latest machine-generated summary is added
  as `ITEM-summary.txt` (in the station's summary language when there is
  one) and each machine translation of the day's transcript as
  `ITEM-transcript.LANG.txt` (UTC time and text; a translation of the whole
  day wins over the translations of the transcripts it was made from;
  transcripts finished later add theirs, without the lines that a newer
  transcript has replaced). Like the transcript
  they are written again only when their content changed, go through the
  paced queue and are copied to the rule's private destinations; the notes
  list them. They are public too.
- **Recovered audio** (`late_audio`): recordings indexed after the upload
  (salvaged or imported) that fill gaps of the day are added as
  `ITEM-late01.ext` … `late20`, when they add at least 10 s and the same
  layout is seen again 30 minutes later. The uploaded day file is never
  replaced. While additions are possible (`OASA_ARCHIVE_UPDATE_DAYS` after
  verification), retention keeps recordings that fall into the gaps of those
  days.
- **Revisions:** the notes get a LATE ADDITIONS or FURTHER FILES section; a
  changed notes or transcript file is uploaded again under the same name with
  `x-archive-keep-old-version`, so Archive.org keeps the previous version in
  the item history. Locally, revisions are `…-notes.r2.txt` and so on. A day
  with additions in flight is `updating`; if an addition fails, the day
  returns to `verified` with a note, so retention is not blocked.

#### Hourly uploads

With "Upload: Every hour into the day's item" (`period: hour`, needs
uploading), each finished UTC hour is rendered and uploaded as
`ITEM-hHH.ext` into the day's item `PREFIX-YYYYMMDD`,
`OASA_ARCHIVE_HOUR_GRACE` (default `15m`) after the hour ends, or 5 minutes
more than the station's segment length if that is longer, so that the segment
crossing the end of the hour is included. It is uploaded without derive. An
hour interrupted by a restart is rendered again. No full-day file is made.
The description shows "Recording in progress: N of 24 hours uploaded" in the
meantime. When all 24 hours are done and `OASA_ARCHIVE_DAILY_GRACE` has
passed, the notes (with derive) and one
final description write follow, even when `update_metadata` is off. Hours
without recordings are listed as gaps; "Skip" on an hourly day gives up the
remaining hours and finishes it. After a change to daily or local archiving the
day in progress is still finished hour by hour, and the new setting starts
with the next day. Once uploading is off, its remaining hours stay on this
server and its Archive.org item keeps the interim description.

#### Deletion with hourly uploads and later additions

"Delete the day files…" removes each hour file once that hour is verified
on Archive.org and every private copy of it (S3, FTP) is verified by
checksum or by reading it back; a failed or size-only copy keeps the file
and the hour's recordings. Source cleanup additionally requires a completed,
verified day and the verified-offload checks described above; it is not
hour-by-hour. Turning either configured deletion option on, or
switching to hourly uploads with source deletion requested, needs the
current password.

#### Archive.org pacing and duplicates

All Archive.org calls run on one worker, one at a time, in one queue for day
files, clips, segments, revisions and later additions:

- `check_limit` is asked before every upload; when Archive.org reports it is
  over the limit, or the check fails, nothing is sent and the upload waits.
  After about an hour over the limit the file is deferred (it stays pending
  with a later attempt, still unsent) and the queue keeps checking.
- A file whose audio cannot be prepared (a segment stored only at the offload
  destination, while that is unreachable or has lost the object) waits alone,
  with a message, and is tried again after 30 s doubling up to 30 min; the
  other files and the verification go on.
- `503 SlowDown` and `429` put the file back to pending with a backoff of
  30 s doubling up to 30 min (plus jitter, at least `Retry-After`); nothing
  is marked uncertain. A `503 … spam` answer fails the file and is never
  retried automatically (contact info@archive.org). `401`, or a `403` with a
  key or signature error (`InvalidAccessKeyId`, `SignatureDoesNotMatch`),
  pauses the whole queue until the keys change or an admin resumes it
  (`POST /api/archiveorg/resume`). Any other `403` concerns one item (for
  example one owned by another account): only that file fails, and it can
  be retried or skipped by hand. Other `4xx` answers fail the file.
- New items are put in the collection `OASA_ARCHIVE_COLLECTION` (default
  `opensource_audio`, the community audio collection general uploaders may
  use), sent as the primary collection on the item's first upload. Set
  your own collection once Archive.org has created it for you. Untested
  against the real Archive.org.
- `OASA_ARCHIVE_EXTRA_METADATA` (default empty) adds up to 4 metadata fields to
  new items, written as `name=value` and separated by commas, for example
  `creator=My Radio Archive, language=hun`. A name has at most 64 lowercase
  letters, digits and single hyphens and starts with a letter; a value has at
  most 1024 bytes and no comma. `title`, `description`, `date`, `subject`,
  `mediatype`, `collection` and names that start with `oasa-` or `station-` are
  refused, and where OASA knows a field itself (`coverage` of a station with a
  location), its own value wins. The fields are sent only when an item is
  created; existing items stay as they are.
- `OASA_ARCHIVE_MIN_INTERVAL` (default `30s`) between uploads,
  `OASA_ARCHIVE_ITEM_SPACING` (default `2m`) between writes to one item, and
  `OASA_ARCHIVE_DAILY_FILE_CAP` (default 1000, at most 4500, below
  Archive.org's 5,000 files per uploader and day) files per UTC day.
- Item identifiers and the item prefix of a daily rule follow Archive.org's
  rule: 1 to 100 characters of lowercase letters, digits, `-`, `_` and `.`,
  starting with a letter or digit (a prefix is at most 80, so the day and
  clip items built from it stay within 100). Archive.org recommends 5 to 80
  characters. The web form, the API and the bot's `/ia_set … prefix` refuse
  anything else with a message that states the rule.
- One upload may take 6 hours, or longer when the file would need more at
  `OASA_ARCHIVE_MIN_KBPS` (default `200` kbit/s, 8 to 1,000,000): the
  deadline is the larger of 6 hours and `size × 8 / (kbit/s × 1000)`, so a
  2 GB daily FLAC gets about 22 hours at the default. An upload still
  running at the deadline is cut off and lands in "uncertain", where the
  usual verification decides. Lower the rate for a slow uplink; raising it
  only shortens the deadline of very large files.
- Only the last file of an item in a batch queues derive
  (`x-archive-queue-derive: 0` on the others); the first upload of an item
  carries `x-archive-size-hint` and the item metadata, later uploads to an
  existing item send no metadata headers. Every request has the User-Agent
  `oasa-archiver/1.0`.
- Verification checks each staged file after 30 s, then after 1, 2, 5, 15
  and 30 minutes and hourly; after `OASA_ARCHIVE_VERIFY_DEADLINE` (default
  `24h`, `1h`–`336h`) it fails as unverified and can
  be retried by hand. The upload queue state (`next_allowed_at`, reason) is
  part of `GET /api/archiveorg/jobs` and `GET /api/daily-archive`.
- **No duplicates:** before an item's first upload OASA reads it. A file
  with the same name and MD5 is adopted as verified without uploading; the
  same name with different content is never overwritten but marked
  `conflict` (an admin can upload it as `<name>.r2<ext>` or skip it; the
  day is then completed like any other, but with a skipped file neither its
  day files nor its recordings are deleted automatically); an
  existing item not created by OASA for this station is not written to.
  Every upload carries `oasa-source` (SHA-256 of the stream URL without
  credentials, query or fragment), `oasa-station`, `oasa-start`, `oasa-end`,
  `oasa-coverage` and `oasa-audio-md5`. Before a day's first upload, items of
  the same source are searched (scrape API, then advancedsearch; cached 6 h):
  a day already there completely is skipped and shown as "already on
  Archive.org" (day files can be deleted after such a skip only when the MD5
  matched; source cleanup additionally requires proven coverage and verified
  offload); a partly present day is still uploaded with the
  other items in its description and `oasa-overlaps`, unless "Skip a day when
  Archive.org already holds all but less than 10% of it" (`skip_partial`) is
  on. Clips and segments inside a day this database verified on Archive.org
  are refused locally ("This audio is already on Archive.org"). Whether
  custom fields are searchable is **not verified**; the search layer is best
  effort, the identifier and local checks are the guaranteed ones, and a
  search error is logged once. Copies uploaded by other tools without these
  fields are not detected.

Limitations: a day of a 128 kbit/s MP3 station is about 1.4 GB unchanged, but
roughly 8–10 GB as FLAC, because FLAC stores the decoded 44.1 kHz stereo audio
losslessly; for a lossy source that is several times larger and adds no
quality. "Recorded codec, unchanged" is the economical choice for lossy
stations; FLAC suits lossless or uncompressed sources. Plan storage and upload
volume accordingly. Rendering decodes the whole day once. No real Archive.org
upload of a day, no real metadata write, check_limit or search was made
during development: the Metadata Write API details (form keys, the "no
changes" answer), the searchability of `oasa-*` fields and Archive.org's
handling of metadata headers on later uploads are implemented from the
public documentation and tested only against fakes.

### Archive indexes

With `OASA_ARCHIVE_INDEXES` (Storage group, on by default) OASA describes
its archive in plain, reusable files. Turning it off stops all of the
following; nothing already written is removed.

**Per-day metadata files.** Next to every archived day (in
`<exports>/daily/<slug>/`, named after the day's base name, e.g.
`PREFIX-20260301`) OASA writes:

- `<base>-tracks.json`: every title change of the UTC day with start and end
  (UTC), file and offset in the archived audio (null when it was not
  recorded), raw text, artist, title, URL, source (`icy`, `id3`, …) and the
  flapping, no-title, ignored and late flags;
- `<base>.cue`: a CUE sheet for the day file (or the hour files of an hourly
  day) with TITLE and PERFORMER per title, indexed where its audio starts,
  and every gap as a `REM GAP` comment;
- `<base>-programmes.json` and `<base>-guide.xmltv` (XMLTV of the day's
  programmes), only when the programme guide knows programmes of the day.
  The names `<identifier>_meta.xml` and `_files.xml`, which Archive.org
  reserves, are never used.

Titles-only stations get the same files without audio (no CUE sheet, no
offsets). The files are day files of kind `meta`: they are uploaded into the
day's Archive.org item and copied under the day's S3/FTP prefix through the
same paced queue, and they are listed with the day's files in the web
interface (not sent by the Telegram `/day` command). For days that are kept
up to date (`update_metadata`, or a Refresh) the files are rebuilt and a
changed file is added as a new revision only when its content changed;
Archive.org keeps the previous version. Days archived before the upgrade do
not get them afterwards.

**Tags.** FLAC day files get Vorbis comments and MP3 day files ID3v2.4 tags:
title, station (artist and album), date, location, the source address
without user name, password, query or fragment, and the comment "Recorded by
OASA". FFmpeg copies the audio without re-encoding into a temporary file,
the copy is probed (same codec, same duration, tags present) and only then
renamed over the original, before the file is fingerprinted, so an already
verified uploaded file is never changed. Hour files, later additions and
clips in FLAC or MP3 get the same tags. Raw ADTS `.aac` and Ogg/Opus files
are not tagged; the notes then say "Embedded tags: none". If tagging fails,
the file is archived untagged and the server log says why.

**Station archive index.** Every station with archived content or an
enabled daily rule gets `index.json`, `index.csv` and `index.html` (a static
page without scripts) in `<exports>/index/<slug>/`, plus a global
`<exports>/index/index.json`. Each entry (day, titles-only day, clip) has its
status, local state (`present`, `removed`, …), Archive.org item URL, S3/FTP
keys, duration, coverage percent, gaps, format, size and MD5 (for files never
uploaded to Archive.org the MD5 is computed in the background, a few files at
a time). The files are rebuilt at most every 10 minutes when something
changed. Logged-in users can open the current index at
`GET /api/stations/{id}/index.json`, `.csv` or `.html`; the daily archive
section links them for the selected station.

**Index uploads.** The daily rule option "Also upload the day metadata files
and the station's archive index" (`upload_indexes`, on by default) controls
all uploads of this feature. When it is on, the station index is uploaded at
most once per UTC day, and only when it changed, wherever the rule uploads:

- S3/FTP: `index/<slug>/index.json`, `.csv` and `.html`, replacing the
  previous copy; the global `index/index.json` goes to every destination
  used by such a rule. The global index is never uploaded to Archive.org.
- Archive.org: one item per station, `<item_prefix>-index`, created only
  with the rule's rights confirmation. It is **public** like the day items,
  goes through the same paced queue and counts toward the daily file cap.
  OASA writes only its own index files there (a newer revision keeps the
  old version, also after a restore from an older backup); an existing item
  not created by OASA is not written to.

With the option off, metadata files stay local (they do not hold the day's
upload) and no index is uploaded.

Limitations: CUE sheets list every title of the day; a day with more than 99
titles or longer than 99 minutes exceeds the classic CUE limits and some
players reject it. Clips have no coverage or gap figures in the index. FTP
replaces an index file of the same size only if the server allows renaming
over an existing file. The Archive.org index item has not been tried against
the real service; it was tested only with fakes, like the rest of the
Archive.org code.

### Uploads dashboard

"Queue, totals and failed uploads" on the Uploads page (also
`GET /api/uploads/overview`) answers where and how often each station uploads.
`queue.current` is the file being sent (`sent_bytes` of `size_bytes`), and
`requested` lists chosen parts whose file is not ready yet or failed. Every logged-in user sees
the read-only overview; admins also see the account details and can act.
The upload list (`GET /api/uploads`) follows the same rule: every user sees
the destination, source, status, grade and size of each copy, while the
remote key and the error message (which may name hosts, paths or a
provider's answer) are kept for admins. So are the destinations' addresses and
the error messages in this overview, `GET /api/daily-archive` and
`GET /api/archiveorg/jobs`.

- **Per station:** the destinations (Archive.org, S3, FTP, or "local only"),
  the frequency (daily, the configured delay after the UTC day ends; hourly,
  the hourly delay after each hour; clips uploaded automatically), the
  format and item prefix, description, metadata and index uploads, the
  deletion policy, the last verified upload, the next scheduled upload and
  the number of failures, whether the day's transcripts, summaries and
  translations are added (`late_transcripts`), and how many files of each
  kind (audio, notes, transcripts, subtitles, summaries, translations,
  metadata files, archive index, title logs, clips, segments) were uploaded
  (Archive.org or a private destination; a file at both counts twice) or are
  waiting. The next upload is computed from the period, the
  delay and the queue's pacing: when the queue may not upload before a later
  time, that time is shown with "pacing"; while the queue is paused,
  "paused". Edit opens the daily archive rule form for the station.
- **Queue:** waiting, uploading, waiting for verification (`staged`),
  unverified (`uncertain`, the outcome of an interrupted upload is unknown)
  and failed jobs; the next allowed upload and its reason (minimum interval,
  spacing per item, slow down, busy, daily file cap, paused); today's files
  against `OASA_ARCHIVE_DAILY_FILE_CAP`; and the bytes sent today and in the
  last 30 days per destination (Archive.org counts every PUT that was sent,
  S3 and FTP count verified copies).
- **Account (admins):** whether the Archive.org keys are set (never the
  values), whether saved settings wait to be applied, the last `check_limit`
  result (within the limit, over it, or the check failed; kept in memory, so
  empty after a restart until the next upload), the configured private copy
  destinations, and Pause/Resume. A pause by an admin lasts until an admin
  resumes, also when the keys change; a pause after rejected keys still ends
  by itself when the keys change.
- **Recent items** link to `https://archive.org/details/<item>`.
- **Failures** (clips, segments, day files, index files and private copies)
  have Retry and Skip (`POST /api/uploads/jobs/ID/retry|skip`). Retry never
  re-uploads what is verified; for a day file it retries the day's failed
  files like the daily archive's Retry. Skip marks the job skipped and never
  deletes local data; a day with a skipped file never deletes its recordings
  automatically, and a skipped private copy stays failed (so it never allows
  a local deletion) but leaves the list.
  While no Archive.org keys are set, uploads that still wait (queued, or sent
  but not yet verified) are listed as well and can be skipped, because they
  otherwise keep their clip, day and station from being deleted. A file that
  was already sent may still appear on Archive.org. With keys the queue
  settles them itself: a sent file is verified or fails within
  `OASA_ARCHIVE_VERIFY_DEADLINE` (default `24h`).

The station list shows the same information as a badge, for example
"Archive.org · daily" or "S3 + Archive.org · hourly", and every station and
extra stream has a **Copy stream URL** button. It copies with the clipboard
API; where the browser does not allow that (plain HTTP on a non-loopback
address), it shows the address selected in a read-only field to copy with
Ctrl+C. Like `GET /api/stations`, it is available to every logged-in user.

**Clips.** A daily rule with Archive.org uploading can also upload every
finished clip of the station ("Also upload every finished clip",
`upload_clips` in `OASA_STATIONS` and the configuration export). Clips go
into the public monthly item `PREFIX-clips-YYYYMM` through the same paced
queue; a clip whose audio is already in a verified day item is not
uploaded again. Turning Archive.org uploading off turns clip uploads off; clips
that were queued automatically and still wait are skipped. Clips and segments
published by hand have their own confirmation and are still uploaded.

**Telegram.** `/uploads` (every allowed user) lists each station's
destinations and frequency, the queue and the next allowed upload, without
account details. `/stream ID` (every allowed user) replies with the stream
URL formatted as code. Admin commands:

- `/ia`: account and queue status, bytes sent and the latest failures;
- `/ia_station ID`: the station's rule;
- `/ia_set ID KEY VALUE` with KEY `upload` (on|off), `period` (day|hour),
  `format` (auto|original|flac), `prefix`, `destinations` (a comma list of
  `ia`, `s3`, `ftp`, or `none`), `indexes` (on|off) or `clips` (on|off).
  Turning uploading on (also with `destinations ia` or `clips on`) needs
  `/ia_confirm_rights ID` first: it replies with the public-upload warning
  and an "I confirm" button that is valid for 5 minutes, only for the admin
  who asked and only in that chat; tapping it stores the rights confirmation
  and turns uploading on (the rule needs an item prefix). Deletion options
  cannot be turned on from Telegram; the reply points to the web interface,
  where the password is required.
- `/ia_pause`, `/ia_resume`, `/ia_retry JOB`, `/ia_skip JOB` (job IDs are
  shown by `/ia`);
- `/ia_keys ACCESS SECRET`: only in a private chat with an admin and only
  when `OASA_TELEGRAM_ALLOW_SECRETS` is on (sensitive, off by default). The
  bot first deletes the message, then saves the keys as web settings through
  the same validation, clears them from its inbox and replies "saved; apply
  to use"; it never echoes or logs them. When the setting is off, or in a
  group, the message is still deleted and the reply explains how to set the
  keys in the web interface. A non-admin's `/ia_keys` is refused before it
  is stored, so the bot does not delete it. The keys still travel through
  Telegram's servers; prefer the web interface.
- `/apply`: applies saved settings, restarting the worker like the Apply
  button (only when changes are waiting).

Limitations: the dashboard reads the same local state as the rest of the
Archive.org code; nothing here was tried against the real Archive.org or
Telegram services (only fakes, including `deleteMessage` and the code
formatting of `/stream`). Telegram may refuse to delete a message (for
example after 48 hours); the failure is logged without the message.

## Private copies: S3 and FTP

OASA can keep **private** copies of daily archive files, clips and finalized
segments on S3-compatible storage or on an FTP/FTPS server, next to
Archive.org or instead of it. OASA never makes anything public: no ACL is
sent, and there is no option for public objects. There is one S3 destination
(`s3`) and one FTP destination (`ftp`); both are configured on the settings
page ("Storage destinations") or in the environment.

| Setting | Meaning |
| --- | --- |
| `OASA_S3_ENDPOINT` | HTTPS address of the service, without a path. `http` only for loopback, private or `localhost` addresses (a local MinIO). |
| `OASA_S3_REGION` | Signing region; empty derives it from the address (see the table below). |
| `OASA_S3_BUCKET` | Bucket name (3–63 lower-case letters, digits, dots, hyphens). |
| `OASA_S3_PREFIX` | Prefix of every object name, default `oasa`. |
| `OASA_S3_ACCESS_KEY`, `OASA_S3_SECRET_KEY` | Credentials (write-only in the interface). |
| `OASA_S3_ADDRESSING` | `auto` (virtual-host style on `*.amazonaws.com` for buckets without dots, path style elsewhere), `path` or `virtual`. |
| `OASA_S3_STORAGE_CLASS` | Empty for the bucket default, or e.g. `STANDARD_IA`. |
| `OASA_S3_VERIFY` | `head` (size and checksum from the headers, no download) or `download` (reads every copy back). |
| `OASA_FTP_URL` | `ftp://host[:port]/folder`, without user name or password. `ftps://` (implicit TLS) is refused. |
| `OASA_FTP_USER`, `OASA_FTP_PASSWORD` | Login (the password is write-only). |
| `OASA_FTP_TLS` | `explicit` (AUTH TLS, default) or `none` (plain FTP, unencrypted). |
| `OASA_FTP_CERT_SHA256` | SHA-256 fingerprint (64 hex digits) of a self-signed server certificate. |
| `OASA_FTP_VERIFY` | `size` (default; never allows local deletion) or `download`. |
| `OASA_DESTINATION_KBPS` | Upload bandwidth limit for each S3 or FTP upload on its own, in kbit/s; `0` means no limit. `OASA_UPLOAD_KBPS` limits all uploads to one destination together. |

S3 needs all four of address, bucket, access key and secret key; FTP needs
address, user and password. The credentials are stored in the database like
the Archive.org and Telegram keys, so backups of `data.db` contain them.

**Providers.** Only the in-process fakes were used during development; no
real provider was tested.

| Provider | Address | Region | Addressing |
| --- | --- | --- | --- |
| AWS S3 | `https://s3.<region>.amazonaws.com` | derived | auto (virtual host) |
| Cloudflare R2 | `https://<account>.r2.cloudflarestorage.com` | `auto` | auto (path) |
| DigitalOcean Spaces | `https://<region>.digitaloceanspaces.com` | derived | auto (path) |
| Backblaze B2 | `https://s3.<region>.backblazeb2.com` | derived | auto (path) |
| MinIO | `http://127.0.0.1:9000` | `us-east-1` | path |
| Google Cloud Storage (HMAC interoperability keys) | `https://storage.googleapis.com` | `auto` | auto (path) |

Give the key the smallest rights: `PutObject`, `GetObject`, `DeleteObject`,
`ListBucket` and `AbortMultipartUpload`, on this bucket (and prefix) only.

**Keep the bucket private.** The "Test connection" button on the settings
page uploads a 1 KiB probe (`<prefix>/.oasa-probe-….txt`), verifies, reads,
lists and deletes it, and for S3 also tries an unsigned read. If that read
succeeds, it shows "Warning: the bucket allows public reads." OASA changes
nothing remotely; fix the bucket policy at the provider.

**Names.** OASA builds every name; users never type them:
`daily/<station>/<YYYY>/<file>`, `clips/<station>/<YYYY-MM-DD>/<clip-id><ext>`
and `segment-copies/<station>/<YYYY-MM-DD>/<segment file>`, all under the S3
prefix or the FTP folder. A second, different version of a verified day file
gets `.r2`, `.r3` … before its extension.

**Sending copies.** The "Private copies (S3 and FTP)" section copies a
finished clip or a finalized segment. For a clip, "Delete the local clip
after the copy is verified" moves it: the local file is removed only after
the copy is verified with a checksum or by reading it back, and only if the
file still has the uploaded SHA-256. This needs the current password. A
moved clip shows "Stored only at S3" (or the FTP server); its download and
share links answer "The clip is stored only at a destination; restore it
first", and "Restore" downloads it back, checks size and SHA-256 and puts it
in its place. The same applies to a clip that was only copied and whose local
file is gone, for example after a restore onto an empty disk. While another
accepted upload of a moved clip (to Archive.org or the other destination) is
not finished, the local file stays; it is removed after that upload has
finished, failed or been cancelled. Daily rules choose their destinations in
the daily archive form.

**Verification.** `checksum` means the S3 size matches and the ETag equals
the MD5 (single upload) or the multipart ETag computed locally, or the
`x-amz-meta-oasa-sha256` metadata equals the SHA-256. `download` re-reads the
copy and compares the SHA-256. `size` (FTP default) compares the size only.
Local files (moved clips and day files) are deleted only when
every required copy is verified as `checksum` or `download`; FTP with `size`
verification never allows deletion, and a daily rule combining it with a
deletion option is refused.

**Queue and retries.** Copies are a durable queue worked by one background
worker, one at a time, at most 200 active copies. Copies of daily archive
files do not count and are never refused, so a long backlog or an outage
fails no day and leaves room for other copies. Files above 128 MiB use S3
multipart uploads (64 MiB parts); FTP uploads go to a temporary
`.oasa-….part` name, are checked with `SIZE` and then renamed. Transient
errors (a stalled or lost connection, also during the FTP server's TLS
handshake) are retried after 1 min, 5 min, 30 min, 2 h and 6 h, and fail after
8 attempts; permanent errors (rejected credentials, missing bucket, refused
login, an FTP certificate that cannot be verified) fail at once. When only the
answer to the last request of a multipart upload is lost, the stored object is
checked and accepted if it is the whole file. An upload interrupted by a
restart or a settings change becomes `uncertain`: it is verified first and
sent again only if the copy is missing or differs (a leftover multipart upload
is aborted). Large uploads restart from the beginning after a restart. A
partial upload that a lost connection leaves behind (a `.oasa-….part` file or
an unfinished multipart upload) is removed before the next attempt; that of a
failed copy is removed when the copy is retried, replaced or deleted. Failed
copies can be retried or cancelled. A segment that cannot be downloaded back
from the offload destination counts as a failed attempt of its own copy and
does not hold up the others. A copy of an unconfigured destination waits with
an error.

**Deleting remote copies.** "Delete remote copy" needs the current password.
If no matching local file, verified Archive.org upload or strongly verified
private copy would remain, it also needs "No other matching copy could be
confirmed; delete it anyway". Failed or uncertain copies always require this
confirmation because their remote content is unknown. Local files are hashed
for this check; missing fingerprints and
size-only verification do not prove another copy. The
deletion is saved before it is sent, so it finishes after a crash; a copy
that is already gone counts as deleted. When the destination refuses the
deletion for good (for example a key without the right to delete), the copy
becomes failed with the reason; Cancel gives up a deletion that is still
waiting, for example for a destination that was removed from the settings.
Whether such a copy still exists is unknown. When it is the only copy of a
clip, OASA looks for it again and, if it is there, it can be restored.

**Retention.** A segment with a pending, failed, uncertain, deleting or
otherwise unrecognized private-copy state is kept by retention. A copy
verified only by size, or with a missing or invalid fingerprint, also protects
its source. Failed copies remain
protective until retried successfully or definitively removed; checksum- or
download-verified, deleted or superseded copies no longer protect it.
Pending, failed, weakly verified and locally removing offloads protect their
sources too.

**FTP security.** Use explicit TLS: the client never falls back to plain FTP
when `AUTH TLS` is refused, verifies the certificate (or the configured
fingerprint; there is no option to skip verification), protects the data
channel (`PROT P`) and reuses the TLS session for it, as servers with
`require_ssl_reuse` demand. Only passive mode is used (EPSV, then PASV); the
address in a PASV reply is ignored and the control connection's address is
used. Plain FTP (`OASA_FTP_TLS=none`) sends the password and audio
unencrypted; the settings help, the status, the log and the interface warn
about it.

**Costs.** Add a bucket lifecycle rule that aborts incomplete multipart
uploads after 1 day. Cheaper storage classes suit archives, but GLACIER and
DEEP_ARCHIVE cannot be used with download verification (a read would need a
restore). Download verification costs egress at most providers (not on R2).
`OASA_DESTINATION_KBPS` keeps uploads from starving live recording on a small
uplink; Archive.org uploads are not limited by it.

**Telegram.** Admins can send `/send JOB s3|ftp` to queue a private copy of a
finished clip; the bot never moves or deletes. `/jobs` also lists the latest
copies.

**OASA_STATIONS.** A declared station can copy each day:

```json
[{"slug":"vapor","name":"Vaporwaves","url":"https://ice.example/v-128-mp3",
  "archive":{"destinations":["s3"],"delete_recordings":true}}]
```

The archive object also takes `period` (`day` or `hour`), `update_metadata`,
`late_transcripts`, `late_audio` and `skip_partial`; all need `upload` and
are off by default.

`keep_day_files` keeps the day files; otherwise they are deleted after
verification. `delete_recordings` requests only the verified-offload local
source cleanup described above. Every listed destination must be configured, and with FTP
`size` verification only `"keep_day_files": true` without
`delete_recordings` is accepted.

Limitations: one S3 and one FTP destination; no real S3 provider or FTP
server was tested during development (only the fakes and the documented AWS
signature examples); FTP listing is not recursive; GLACIER objects need a
restore before they can be read.

## Managing the archive: rename, delete, move

Admins manage the archive in the **Archive management** section of the web
interface and with the Rename and Delete buttons of the station, clip and
daily archive tables. Every deletion and every move that frees local files
asks for the current password (5 wrong attempts lock the confirmation for a
minute), and every change first shows a preview. Nothing here can be undone;
make a backup first if in doubt.

### What can be renamed

- **Clips:** the title and the download file name. The file on disk keeps
  its name (`<exports>/<id>.<ext>`); the extension of the download name is
  always the clip's real one. Copies already published on Archive.org keep
  their old name.
- **Daily archive days:** the title. It is kept when the day is rendered
  again (Retry), and for a day on Archive.org the item title is updated
  there through the normal description update (the same paced queue as
  Refresh). An empty title goes back to the generated one. Old item
  identifiers are not renamed.
- **Stations:** the name at once; the identifier (and with it the folder
  name `recordings/<id>`, `exports/daily/<id>` and `exports/index/<id>`) as
  a job. The job first waits until running work on the station's files has
  finished (a clip, a transcript, an upload, a day or hour being rendered, a
  download of offloaded audio); that can take hours, and the station keeps
  recording meanwhile. Then the station stops recording for a moment and starts
  again when the job is done; audio that is only in the offload storage cannot be
  played in that moment.
  After 6 hours of waiting the job fails and nothing is renamed.
  Identifier changes are refused for stations declared in
  `OASA_STATIONS` (change them there), for an identifier already in use or
  whose folder exists, and when some recordings of the station are stored
  outside its folder (older layouts). Extra streams keep their identifiers.
  The titles-only TXT logs live in the station folder and move with it; the
  station index is rebuilt under the new name.

### Deleting clips, days and time ranges

- **Clip:** deletes the file and its share links. The row stays as a
  tombstone (status `deleted`) and is hidden; copies already on Archive.org
  stay public. Clips being made or being uploaded are refused.
- **Day:** deletes the day's local files (audio, notes, metadata files,
  TXT title files). A day that was never uploaded anywhere becomes
  `deleted` and Retry renders it again from the recordings; a day with
  copies on Archive.org or in private storage keeps its status and its
  copies. Days being rendered or uploaded are refused.
- **Archive.org files of a day:** only with `OASA_ARCHIVE_REMOTE_DELETE=true`
  and the extra confirmation checkbox. OASA deletes the latest file of every
  name with IA-S3 `DELETE` (`x-archive-cascade-delete: 1`), stops all
  automatic updates of the item (transcripts, summaries, later audio, metadata
  files and the description) until the day is archived again with Retry
  (day and hour files still unchanged on this server are uploaded
  again, the others are rendered again),
  and then checks the public metadata every 5 minutes
  until the files are no longer listed (at most 48 hours, then the job fails
  and can be retried). The deletes go through the upload queue's pacing:
  one per pass, each after `check_limit` (nothing is sent while Archive.org
  reports the account over its limit or the check fails), honouring the
  slowdown backoff, the minimum interval, the item spacing and the daily
  file cap, and each one counts as a write in the queue state, so the next
  upload waits for it too. A day of 26 hourly files therefore takes about
  an hour at the default spacing; the job stays pending in between. Archive.org processes deletions asynchronously; the
  item page, its metadata and its history stay. This was tested only
  against a fake server, not against Archive.org itself.
- **Time range** (Archive management → Delete recordings): deletes the
  segments that lie **fully** inside the range. Segments only partly inside
  are kept, so the deleted span can be up to one segment shorter at each
  edge; the preview shows them as partial. Segments still needed are kept
  exactly as retention keeps them (published or being copied, pending
  clips and transcripts, days the daily archive still needs), and rows whose
  file is missing are kept and reported. Deletion uses the same crash-safe
  path as retention (log row first, then the file) with the reason
  `manual`. It does **not** need `OASA_RETENTION_DELETE`, which only gates
  automatic deletion; the password is the confirmation. With "Also delete
  the track history", the titles of the range are deleted too and the TXT
  title logs and day metadata files of the finished days are rebuilt.
  Ranges are entered in UTC and may be at most 366 days long.

### Deleting a station

Station → Delete shows what will be removed (recordings, clips, days,
transcripts, track history, published segments, copies) and needs the
password plus the station identifier typed again. A station with extra
streams can be deleted only together with them (checkbox); what goes with each
of them is listed too. Stations declared in `OASA_STATIONS` and stations with
unfinished uploads are refused. The job waits until nothing uses the
station's files, stops its recording, deletes its clips, records its
Archive.org and private copy history in the audit log, deletes its index
rows, renames and then removes its folders, and finally deletes the station
row with everything that belongs to it. Copies on Archive.org and in private
storage are not deleted.

### Moving recordings to another station

Archive management → Move to another station moves the segments fully inside
a range to the target station (for example recordings made with the wrong
station). Each file is hard-linked (or, when the file system cannot link,
copied with fsync) into `recordings/<target>/moved-<job>/<run>/`, the
segment row moves in one transaction and the old file is removed through a
`moved` log row, so recovery of the old run directory skips it. Segment
IDs are kept, so publication and finalization rows follow. With "Also move
the track history", the titles and their coverage move for exactly the moved
time spans. Already archived days, clips and transcripts are not changed;
the preview lists the days that are now out of date, use Retry on them.
Segments whose local copy offload has removed cannot be moved: they stay with
the old station, and the jobs table counts them as skipped.

### Moving recordings to other storage

With segment offload configured (`OASA_OFFLOAD_DESTINATION`, see
[Backups and offload](#backups-and-offload)), Archive management → Move to
other storage copies the segments of a range to the offload destination,
waits until every copy is verified and, with "Free the local copy after
verification", removes the local files through the offload engine. The
segments stay on the timeline and are downloaded on demand. Archive.org is
not an offload target.

The title logs of the range's finished days
(`<recordings>/<slug>/metadata/YYYY-MM-DD.txt`) are copied too, as
`metadata/<slug>/<YYYY>/<day>.txt`, through the destination copy queue; a range
with title logs but no segments (a titles-only station) can be moved too. The
job is done when all of them are queued; when the copy queue is full, it waits
for free places. An unchanged log is not copied twice; a log that changed (for
example after a range was deleted or moved) is copied again over the same
name. Local title logs are not automatically removed by offload or retention.
Titles-only stations with a daily archive rule also send their day's
`-titles.txt` and metadata files to the rule's destinations.

### Moving the data directory

The data directory (`OASA_STORAGE`) is moved offline:

1. Stop the service: `systemctl stop oasa` (Docker: `docker compose stop`).
2. Run `oasa move-storage /new/dir` as the service user with the same
   environment (Docker: a one-off container with both volumes mounted). It
   needs free space for all files plus 5% and the database. It copies every
   file with fsync, snapshots the database with `VACUUM INTO`, rewrites the
   absolute paths in the new database, checks every file by SHA-256 and that
   no path points to the old directory any more, and runs
   `PRAGMA integrity_check`. An interrupted copy resumes when run again and
   then needs space only for what is still missing.
3. Set `OASA_STORAGE=/new/dir` (for example in `oasa.env`).
4. With the systemd service, allow writes to the new directory. The unit
   permits them only in the data store (`ReadWritePaths`), so without this
   step the service stops with "read-only file system". Either run
   `install.sh` again, which takes the directory from `oasa.env`, or run
   `sudo systemctl edit oasa` and add:

   ```ini
   [Service]
   ReadWritePaths=/new/dir
   ```

   A directory under `/home`, `/root` or `/run/user` does not work with this
   unit.
5. Start the service and check the archive.
6. Stop the service and delete the old copy with
   `oasa delete-old-storage /old/dir`; it asks for the old path to be typed
   again. Files that the service has changed or removed in the new directory
   meanwhile do not matter. The old copy is kept when files were added to it
   after the move, or when a recording that the new database lists is missing
   in the new directory but still in the old one. If the service user may not
   remove the directory itself (as with `/var/lib/oasa`) or it is a mount
   point, only its contents are deleted. An interrupted deletion continues
   when run again.

Until it is deleted, the old directory has a `.oasa-moved-to.json` marker and
the service refuses to start on it, so it never records into the old copy by
mistake. If you restore an old backup of the directory, delete that marker by
hand. Paths of older layouts outside the old directory are reported and left
unchanged.

### Jobs, crashes and the audit log

Deletions and moves run as jobs (Archive management → jobs table) with
progress, Retry for failed jobs and Cancel for jobs that have not started
changing files. Each job records the phase it finished; after a crash or
restart it continues from there, and repeating a step is harmless. Renaming
an identifier and deleting a station put the station in **maintenance**:
every background worker skips it until the job is done (or fails before
changing anything). A file that was just being prepared for an upload is not
sent then; it is prepared again from the new folder. The station keeps
recording while the job waits for running work, also for that of extra streams
deleted with it; it stops only for the last step of a rename and before the
first file of a deletion goes. A job that is cancelled or fails before that
leaves the station recording, and Retry waits and stops it again. A rename
that fails after a folder has moved keeps the station in maintenance until
Retry finishes it. While the database is locked or its disk is full, a job
tries again every 10 seconds and fails only after an hour.

The audit log (Archive management → Audit log, `GET /api/audit`) records who
asked for and confirmed each action and how it ended, plus automatic
deletions by retention, the daily archive, backup pruning and private copy
deletions. It never contains passwords or file contents and is never pruned.

### Telegram

With `OASA_TELEGRAM_MANAGE=true`, Telegram admins can use `/delete_clip JOB`,
`/delete_day ID DAY [remote]` and `/delete_range ID START END` (at most
7 days). Each command only creates a request and shows what it would delete;
it runs after `/confirm op-tg…` or the Confirm button within 10 minutes, and
only the admin who asked, in the same chat, can confirm it. `/cancel_op`
cancels a request and `/ops` lists the latest jobs. Station deletion,
renames and moves are only available in the web interface. In group chats
other members see the summaries.

## Hybrid frontend and Telegram

Recording, SQLite, files and the export/upload queues always belong on a
persistent, continuously running worker. A short-lived function is not
suitable for continuous recording. `oasa-frontend` is a stateless HTTP
process; it requires `OASA_BACKEND_URL`, the HTTPS worker origin, and a
matching `OASA_BACKEND_SECRET` of at least 32 characters on both sides. The
worker also requires `OASA_SECURE_COOKIES=true`. External and worker-side
TLS is terminated by a trusted reverse proxy; only the frontend should have
access to the worker endpoint. The default frontend address is
`127.0.0.1:8080`, overridden with `OASA_FRONTEND_LISTEN`.
`internal/server.NewFrontendProxy` and `internal/telegram.NewProxy` can also
be used directly as HTTP handlers in an adapter within the same module. No
specific cloud provider adapter or deployment is included. Sessions are held
in the worker's memory; a new login is required after a restart.

`oasa-frontend` speaks plain HTTP, so an HTTPS proxy normally stands in front of
it, and without further settings that proxy counts as the one visitor in every
per-IP limit: five failed logins a minute by a stranger then keep everyone from
logging in. Set `OASA_FRONTEND_TRUSTED_PROXIES` in the frontend's environment
to the addresses that proxy connects from (comma-separated IP addresses or CIDR
ranges): for a Caddy on the same host `127.0.0.1`, or, when the frontend runs in
a container whose port is published on that host's loopback address, the Docker
bridge gateway, usually `172.17.0.1`. The cloud and Alpine images pass the
variable on to the frontend. The visitor's address is then taken from
`X-Forwarded-For`: from the right, the first address that is not a trusted
proxy. Name only proxies that add the address they see to that header, and
never a range visitors can connect from, because they could then choose the
address that counts. From any other peer the header is ignored. The frontend
does not start with an invalid value. The variable is read from the environment
only; it is not on the settings page. The setting `OASA_TRUSTED_PROXIES` does the
same for a worker that a proxy reaches directly (see
[HTTPS reverse proxy](#https-reverse-proxy-caddy)); it never changes the address
of a visitor who comes through the frontend.

Set the Telegram token created with BotFather only on the worker, as
`OASA_TELEGRAM_TOKEN`. Also required are
`OASA_TELEGRAM_SECRET` (16–256 letters/digits/hyphens/underscores),
`OASA_TELEGRAM_USERS` and `OASA_TELEGRAM_CHATS` (comma-separated IDs),
and optionally `OASA_TELEGRAM_ADMINS`, `OASA_TELEGRAM_BOT_NAME` and
`OASA_TELEGRAM_ALERT_CHATS` (alerts, see below). Admins must also be allowed
users.
The webhook URL must be HTTPS; in hybrid mode a distinct
`OASA_TELEGRAM_WORKER_SECRET`, shared by the frontend and the worker, is also
required. Registering the webhook is an operator task; the bot cannot start a
conversation until the user has started it. Requests receive a reply after
persistent acceptance; the recording commands are restricted to admins. The
current commands: `/help`, `/start`, `/stations`, `/now ID`, `/history ID`,
`/archives ID`, `/timeline ID [YYYY-MM-DD]`, `/jobs`, `/clips [PAGE]`, `/get JOB`,
`/days ID [PAGE]`, `/day ID YYYY-MM-DD`, `/metalog ID YYYY-MM-DD [tracklist|timestamps]` (see "Downloads through the bot"),
`/programmes ID [DATE] [PAGE]` (the programme guide of a UTC day, 15 per
page with each programme's ID and recorded share; observed programmes are
marked `~`), `/programme_clip PROGRAMME` (admin; a clip of a completely
recorded programme of at most 12 hours, titled after it),
`/start_recording ID`, `/stop_recording ID`,
`/clip ID START END` (in the format of `OASA_CLIP_FORMAT`, by default MP3 192k),
`/clip_mp3`, `/clip_opus`, `/clip_flac` and `/clip_copy`
with the same arguments (MP3 192k, Opus 96k, FLAC, or the original format
without re-encoding), and `/share JOB` for a
completed clip (a bearer link that works for `OASA_SHARE_LINK_HOURS`, by default
24 hours; like the links of `/get` and `/day`
it is only given to an admin in a private chat and only while the downloads
policy is not `off`). The bot always uses the default bit rate, channels and
sample rate; use the web interface for other settings. `/clip` and `/transcribe` take START and END either in station
time without an offset (`2026-03-01T14:00`, seconds optional) or as RFC3339
with `Z` or an offset; both times must use the same form. `/history` and
`/archives` show station time and UTC, `/now` adds since when the current
title has been playing, and `/stations` shows each station's location. The last four commands require admin rights. The playlist and
archive commands also support an optional page number and navigation buttons.
A command with a missing or wrong argument is answered with its `/help` line,
and an unknown one with a pointer to `/help`. Plain text, an admin command
from another user, and a sender or chat that is not allowed get no answer. In
a group, a mistyped command is answered only when it names the bot
(`/now@YourBot`, with `OASA_TELEGRAM_BOT_NAME` set).
`/timeline` shows a UTC day's recording coverage as two lines of 12 hourly
cells (█ recorded, ▒ partly, ░ little, · nothing), the recorded total, the
number of salvaged parts and up to 10 gaps (UTC), plus a link to the day in
the web interface when `OASA_PUBLIC_URL` is set; without a day it shows today
up to now. It only reads and is open to every allowed user.
Notifications other than recording monitoring, and Archive.org publishing,
are not available in the bot; `/share` gives a download link.
Creating and sharing are not the same as public Archive.org publishing.
When message delivery is uncertain, there is no blind automatic retry.

## Operational limits

On Linux, it can be started as an unprivileged systemd service with
`Restart=on-failure` and write access to the data store. On SIGTERM the
process stops the workers; the [deploy/oasa.service](../deploy/oasa.service)
example is only a file and does not install a service. The example assumes
the `oasa` system user, the `/usr/local/bin/oasa` binary, the
`/etc/oasa/oasa.env` configuration readable only by the operator, and the
`OASA_STORAGE=/var/lib/oasa` data store; the operator must create these.
The data store should be a persistent volume, not the binary's directory.
Internet access requires an HTTPS reverse proxy, strong authentication,
restricted network access, `OASA_SECURE_COOKIES=true` and redaction of
share URLs from logs. Do not expose the management API directly to the
public. The optional [Dockerfile](../Dockerfile) and
[Compose example](../deploy/compose.yaml) use Linux host networking, so the
loopback address is reachable from the host but not directly from the
internet. A local, unversioned `deploy/oasa.env` secrets file is required.
Do not delete the persistent volume named `oasa-data` when upgrading; when
using an existing data store, UID 10001 needs write access. The image and a
local start with a temporary data store were checked on Linux; the
persistent volume, Compose-based operation and any specific cloud provider
deployment have not been validated yet.

### Capacity and limits

The "Capacity and load" part of the station section shows how many recorders
run, the CPU share of all cores they use, their incoming bandwidth and what
they write per second, per recorder and in total, plus the measured Opus speed
of the machine. The incoming rate of a copied stream (and of FLAC re-encoded
losslessly to FLAC) is measured from the bytes written over the last minute,
so a FLAC stream, whose probed bit rate is unknown, shows a rate after a few
seconds; a transcoded stream shows its probed source bit rate, because FFmpeg
reads the source itself and the received bytes are not observable. CPU is read from `/proc` for each
FFmpeg process (Linux only; elsewhere it is shown as unknown); the written
rate is the average growth of the run's audio files since the capture
started, so the burst many servers send on connect makes it read high for
the first minutes.

A new recorder start is refused when a limit is reached:

- `OASA_MAX_RECORDERS`: most recorders at the same time (default `0`, no
  limit);
- `OASA_MAX_RECORDER_CPU`: measured CPU of the running recorders as a
  percentage of all cores (default `80`; `0` disables it);
- `OASA_MAX_INPUT_KBPS`: total incoming bandwidth including the new
  station's last known bitrate (default `0`, no limit).

A refused start is shown on the station ("Not started: the recorder capacity
limit is reached") and retried every 30 seconds through its durable start
request, so it starts once capacity is free. A station that only has "Start
when the server starts" gets such a request when a limit or a cap refuses it
at startup; from then on it starts with the server until you stop it, also if
you clear that box. Running recordings are never
stopped because of a limit, and reconnects of a running recorder are not
limited. The CPU figure is measured, not predicted: a recorder that starts
while others are still connecting can push the total above the limit for a
while. The encoder effort (see format selection) separately keeps planned
encoder load below a quarter of the cores.

### Threads and rate limits

Every place where OASA works in parallel, and every place where it sends or
accepts requests, has a setting; those that are fixed on purpose are listed
below. The defaults equal the earlier built-in
behaviour; a regression test lists them. They are under Settings in the
groups "Performance", "Security" and "Network", and take effect with Apply
(the in-process restart that also restarts the recorders; nothing else
interrupts a recording).

Performance (threads and concurrency):

| Setting | Default | Range | What it does |
| --- | --- | --- | --- |
| `OASA_FFMPEG_THREADS` | `0` | 0–64 | `-threads` for exports, clips, day renders, the FLAC re-encode, speech audio and recorders that transcode (Opus or FLAC; from their next start, for example after Apply); `0` lets FFmpeg decide. Stream copies, including recorders that copy, are not affected. |
| `OASA_EXPORT_WORKERS` | `1` | 1–16 | Export and clip jobs at once. |
| `OASA_RENDER_WORKERS` | `1` | 1–8 | Daily archive days rendered at once. |
| `OASA_INDEX_WORKERS` | `0` | 0–64 | Finished segments indexed and probed at once across all recorders; `0` means every recorder indexes its own, as before. A small value can delay indexing on a busy machine: while all slots are taken, a running recorder skips indexing and tries again at its next check, so its supervision (stop, Apply, stall detection) never waits. Only the final indexing after a run has ended waits for a slot (at most 30 s). |
| `OASA_FINDER_PARALLEL` | `6` | 1–16 | Candidate probes at once per stream finder search; a directory search with more hits than one batch (16) probes twice as many. |
| `OASA_FINDER_MAX_REQUESTS` | `1` | 1–8 | Stream finder searches at once; more are refused with 429. |
| `OASA_EPG_PARALLEL` | `1` | 1–8 | Programme sources refreshed at once (sources sharing one XMLTV download stay together). |
| `OASA_OBSERVER_PARALLEL` | `4` | 1–16 | Status pages the Icecast observer polls at once. |
| `OASA_UPLOAD_PARALLEL` | `1` | 1–8 | Uploads at once per S3 or FTP destination. Archive.org always stays at one upload per account, because its pacing rules ask for it; the setting cannot raise that. |
| `OASA_TRANSCRIBE_PARALLEL` | `1` | 1–8 | Transcription jobs at once; `OASA_WHISPER_THREADS` stays per job. |

`GOMAXPROCS` is not a setting: it is the Go runtime's own environment
variable (how many CPU cores the Go code may use at once) and can be set in
the service environment.

Security (inbound limits). Every limited answer is HTTP 429 with a
`Retry-After` header. The limits are in-memory token buckets keyed by
session, user or IP address; the maps are bounded (10,000 keys) and idle
keys are dropped, so memory stays bounded under attack. They reset on
restart, except that failed logins and password confirmations stay counted when
you apply settings. The last three settings of the table are not rates; they
decide how long a login and a share link last and which proxies are believed.

| Setting | Default | What it does |
| --- | --- | --- |
| `OASA_LOGIN_RATE` | `5` | 1–100; changing it needs your current password (🔒), because it also limits guesses of that password. Failed logins per IP address and per login identifier (and failed password confirmations per user) within a minute before further attempts are refused until the minute has passed. Counting per identifier stops guesses for one account spread over many addresses; the price is that such guessing also locks the real owner out of that account for the rest of the minute. |
| `OASA_API_RATE`, `OASA_API_BURST` | `600`, `120` | API requests per minute per session, with a burst. `0` turns the rate off. |
| `OASA_DOWNLOAD_RATE` | `600` | Downloads and playback requests per minute per session (each played segment counts). They are exempt from the API rate. |
| `OASA_DOWNLOAD_KBPS` | `0` | Bandwidth per download or playback stream, including shared links; `0` is no limit. |
| `OASA_DOWNLOAD_PARALLEL` | `0` | Downloads at once per user (per IP address for shared links); `0` is no limit. |
| `OASA_TELEGRAM_RATE` | `0` (off) | Bot commands per user per minute. Over the limit the bot answers once ("too many requests, wait N s") and then ignores that user's commands silently until the limit allows them again. Taps on inline buttons (paging through an answer) are not counted. |
| `OASA_SHARE_RATE` | `0` (off) | Requests to shared and public links per IP address per minute. |
| `OASA_SESSION_HOURS` | `12` | 1–720 (🔒). How long a login to the web interface lasts; a shorter time also cuts the existing logins when it is applied, a longer one counts for new logins. A restart of the program ends every session; Apply does not. One account holds at most 20 logins; a new one ends the oldest. |
| `OASA_SHARE_LINK_HOURS` | `24` | 1–168 (🔒). How long a new share link from the web interface or the bot works. An API request can ask for another time (60 seconds to 7 days). |
| `OASA_TRUSTED_PROXIES` | empty | Up to 16 IP addresses or CIDR ranges (🔒). The reverse proxies whose `X-Forwarded-For` header names the visitor; see [HTTPS reverse proxy](#https-reverse-proxy-caddy). |

The API and download limits did not exist before; they are keyed by
session and generous, so normal use (the interface polls every 10 seconds)
never reaches them. Set them to `0` for the earlier unlimited behaviour. The
bot command and shared-link limits are off by default, as before they
existed. Behind a reverse proxy every request comes from the proxy's address,
so a per-IP limit (`OASA_SHARE_RATE`, `OASA_DOWNLOAD_PARALLEL` for shared
links, the IP part of `OASA_LOGIN_RATE`) applies to all visitors together,
unless `OASA_TRUSTED_PROXIES` names the proxy; without that keep
`OASA_SHARE_RATE` at `0` there. The hybrid frontend (`oasa-frontend`)
passes the address of whoever connects to it to the worker, in a header that
the worker trusts only together with the backend secret. That is the HTTPS
proxy in front of it, unless `OASA_FRONTEND_TRUSTED_PROXIES` names that proxy;
then each visitor's own address counts (see
[Hybrid frontend and Telegram](#hybrid-frontend-and-telegram)).

Network (outbound limits):

| Setting | Default | What it does |
| --- | --- | --- |
| `OASA_SCRAPE_RATE` | `30` | Requests per web host per minute (burst 10), one bucket per host shared by the stream finder, programme guide pages and feeds, the Icecast observer and the directories. Reading a station's HLS stream for ID3 titles is not scraping and is not counted. Probing the stream finder's candidates (one batch of at most 32 per request) reads streams, not pages, and is not counted either; neither are the onlinestream.live channel playlists (at most 20 per search), which only point at streams. The Icecast observer counts one request per status poll: many observed servers on one host name (for example a Centova host with one port per station) share one bucket, so raise the rate or lengthen their polling intervals. A directory with its own documented etiquette keeps it as an upper bound. A request whose wait would outlast its own timeout fails at once, and a request that is abandoned gives its place back, so it costs the host nothing. |
| `OASA_UPLOAD_KBPS` | `0` | Upload bandwidth per destination, shared by parallel uploads to it; `0` is no limit. It applies to Archive.org uploads and to the S3 and FTP destinations, on top of the per-upload `OASA_DESTINATION_KBPS`. Data caps apply separately. |
| `OASA_TELEGRAM_SEND_RATE` | `30` | Bot API messages and files per second in total (1–30; 30 is Telegram's limit). |
| `OASA_TELEGRAM_CHAT_RATE` | `60` | Messages per chat per minute (1–60; groups at most 20, Telegram's limits). When Telegram answers `429` with `retry_after` (up to an hour), every send waits that long, whichever chat it is for; a send whose own deadline is shorter fails instead of waiting. |

The Archive.org pacing (one upload at a time per account) stays where it is;
none of these settings loosens it.

The capacity panel shows the work pools (running, waiting and the size;
waiting includes jobs queued in the database) and the rate limits with how
many requests each refused, delayed or throttled in the last hour.
`GET /api/capacity` returns them as `pools` and as `limits.rates` (the
recorder limits stay in `limits`), and the bot's `/limits` command (admins)
shows the same.

Deliberately fixed: language model jobs run one at a time (the `llm` work pool in
the capacity panel; a short-text translation from the web UI takes the same
slot, answers from the cache without it, and reports a busy provider after
20 s of waiting; Telegram notices of finished jobs are sent after the slot is
free); the encoder benchmark runs FFmpeg with one thread (it
measures one core); the Telegram dispatcher sends one reply at a time (order
matters); the stream finder checks at most 32 addresses of a page and 16 directory hits per request (the rest on request);
retention, liveness checks and the programme guide's HLS title readers run
one per server or station; sessions are capped at 1,000; the failed-login
table holds at most 2,048 addresses and identifiers (when it is full,
logins from addresses it does not hold are refused with 429 until entries
expire a minute after their first failure); one programme guide pass refreshes
at most 4 web sources (or `OASA_EPG_PARALLEL`, when larger) and reads at most 15 day pages per source;
the Archive.org upload queue checks for work every 5 seconds; a download
refused by `OASA_DOWNLOAD_PARALLEL` gets `Retry-After: 5`; the stream finder
keeps at most 4 idle connections. Untested against real services: the
throttles and pacing were tested only against local fake servers.

### Monitoring recording progress

Every 30 seconds the worker checks the stations that should be recording:
those with an active persistent start request, or, without a request (for
example because of `OASA_AUTOSTART`), whose recorder in the process is not
stopped. If the time elapsed since the most recently indexed segment exceeds
twice the segment length plus `OASA_RECORDING_ALERT_GRACE` (default `2m`,
`1m`–`24h`; so 12 minutes for 5-minute segments),
the station's state is `stale`, the `recording_status` field of `/api/health`
is `degraded`, and a log line records the transition. During the first such
period after a start, the state is `waiting`/`starting`. Segments salvaged
from interrupted runs (`salvaged`) do not count as progress. The monitor does
not restart, stop or modify any recording or file. A titles-only station is
`stale` when its title connection was not confirmed for two minutes plus the
same extra time.

For optional Telegram alerts, set `OASA_TELEGRAM_ALERT_CHATS` to
comma-separated chat IDs; each must also appear in the
`OASA_TELEGRAM_CHATS` list, and the bot must be able to write there (in a
private chat the user must first start the bot). One message is sent per
transition (`stale`, or recovery), with the station's ID, name, the time of
the last segment and the recorder state, without URLs or error messages.
Failed or uncertain delivery is only logged, not retried; alerts are not a
persistent queue. The same chats get the alerts about title collection, free
disk space, backups, offload, and data and storage caps.

`OASA_TELEGRAM_ALERTS` chooses the kinds that are sent: any of `recording`,
`titles` (titles-only stations), `storage`, `backup`, `offload` and `caps`,
separated by commas; by default all of them. A kind left out is only written to
the server log. At least one must be chosen, because an empty value means the
default; to get none, leave `OASA_TELEGRAM_ALERT_CHATS` empty.

Limitations: the signal is based on indexed segments, so it does not detect
audio quality, silence or short dropouts within segments, and it reacts with
a delay of at least one segment. The grace period and the alert state live
only in memory, so they start over after every restart; this process cannot
report the worker stopping or hanging, or the machine or the network going
down. `/api/health` requires login and returns HTTP 200 even when
`degraded`. Continuous operation therefore also requires external monitoring
(for example systemd `OnFailure=`, log monitoring, or an authenticated check
running on the machine), and the management API must not be made public for
this purpose either.

A 128 kbit/s stream is about 1.38 GB/day/station, 96 kbit/s about
1.04 GB/day, excluding container and metadata overhead. Leave room for
exports, WAL, temporary files and backups. Temporary copies that a killed
process leaves (clips, downloads, tagging, FLAC rewriting, a database restore) are
removed at the next start. Size the network and transcoding
CPU per station. The authenticated `/api/health` reports database and media
tool checks, free space on Linux, and the segment-based recording status
described above; this does not prove gap-free or audibly correct recording
either. Regularly
check the recorder's status, logs, free space and restores.

### Retention and storage monitoring

**Storage monitoring.** `/api/health` and the web status bar show the free
space on the recording volume, the configured minimum, the daily volume
calculated from the segments recorded in the last 24 hours (those that ended
in that period), and approximately how many hours remain until free space
drops below the minimum. The minimum can be set with the `OASA_DISK_MIN_FREE`
variable as a size (`20GiB`, `500MB`) or a percentage (`10%`); the default is
1 GiB or 5% of the volume, whichever is larger.
The state is `warning` if the estimate is less than `OASA_DISK_WARNING_HOURS`
(default 72, 0–720; `0` turns this projected warning off), and `low` if
free space is already below the minimum; fluctuation around the thresholds
does not switch the state on every check. The monitor runs every 30 seconds
together with recording monitoring and, if an alert chat is configured, sends
one Telegram message per degradation and on recovery, without URLs or file
paths. The monitor never stops recording and never deletes anything.

With segment offload and local deletion, the projection uses the net local
growth (segments whose local copy was removed in the same 24 hours do not
count); see
[Backups and offload](#backups-and-offload).

**Retention.** Automatic deletion is off by default and is enabled in two
separate steps:

1. Per station, when editing the station, with the "Automatically remove older
   local copies" checkbox. The retention period is the existing
   "Retention (days)" field (1 to 3650); in old databases it defaults to 30,
   and the form of a new station starts with `OASA_DEFAULT_RETENTION_DAYS`
   (default 30). On its own it never deletes anything.
2. The operator enables actual deletion with `OASA_RETENTION_DELETE=true`.
   Without it, the worker only logs every hour what it would delete, while
   the "Retention and storage" part of the web interface and the
   authenticated `/api/retention` give a per-station preview (segment count,
   size, oldest and newest affected time, protected segments).

Recommended order: enable it on the station, check the preview and the log,
make a fresh backup, and only then set `OASA_RETENTION_DELETE=true`.

Once `OASA_RETENTION_DELETE=true` is set, turning retention on for a station,
or shortening its retention period while retention is on, asks for the
current password (`POST /api/stations` and `POST /api/stations/{id}/settings`
take it in `password`); the station form shows the field only for such a
change. Turning retention off, lengthening the period, or saving the station
unchanged needs no password, and without `OASA_RETENTION_DELETE` neither does
any retention change, because nothing is deleted. Wrong passwords are counted
like every other password confirmation: five failures in a minute lock the
check for that user until the minute has passed.

The first run happens 2 minutes after the worker starts, then every hour.
Only finalized local segments whose end is older than the retention period
and which have a strong verified offload are candidates. Before removal OASA
hashes the local file and downloads and hashes the remote object again; this
incurs request and egress charges. The segment index and remote copy remain.
The preview shows candidates awaiting this check and segments awaiting an
eligible offload; a candidate can still fail readback. The following are kept:

- segments that have any Archive.org segment upload job;
- segments with an unfinished or weakly verified private copy or offload;
- segments that fall within the time range of clip exports that are not yet
  complete (`pending`, `running`) or of transcript jobs that are not yet
  complete;
- index rows whose file is missing (for example because of a detached
  volume) or is outside the recording directory; the preview flags these
  separately.

Removal uses the offload engine's durable removal state and rechecks policy,
copy evidence and active jobs; interrupted removals are recovered safely.
Title logs, run directories, `segments.csv`, `run.json` and unindexed
interrupted originals remain. Completed clips are separate files.

Limitations: retention decides only based on indexed rows; it does not delete
unindexed files or files written elsewhere by the old application. Without
an eligible offload it does not free the local copy. Private copies,
Archive.org uploads and rendered day files do not establish bit-identical
segment evidence. There is
no emergency deletion even when storage is low, and the storage estimate does
not account for space that retention will free later. The disk can fill and
recording can stop. A copy uploaded to
Archive.org stays public regardless of local deletion.

**Upgrade and recovery:** old interrupted automatic `retention`, `cap` or
`daily` file deletions lack copy evidence and are held, not resumed. Their
segment rows may already be gone: inspect `go_retention_deletions` rows with
`file_removed=0`, the files, and backups using a SQLite-aware backup before
making any manual repair. Pending automatic remote-deletion rows in
`go_offload_remote_deletions` are also held; inspect their objects and
dependencies before any manual action. `/api/retention` and the preview
show their counts; historical whole-file deletion totals do not include new
local offload removals. Do not downgrade against this database: older versions
may resume those deletions or permanently delete remote copies. Keep a
separate tested backup before any migration or rollback. Use a destination
prefix exclusively for one OASA installation.

Manual deletions from Archive management are made the same way, with the
reason `manual`, and count in the freed-space total; recordings moved to
another station do not count. See
[Managing the archive](#managing-the-archive-rename-delete-move).

### Data and storage caps

Hard limits on how much OASA stores and transfers, so a free tier (for
example Cloudflare R2: 10 GB-month, 1 million class A and 10 million class B
operations a month), a metered server plan or a small disk is never
exceeded by accident. Every cap is off until it is set. They are in the
settings group "Data and storage caps" and in the **Data and storage** panel
of the web interface, which shows a meter for each one; a compact meter
appears in the header when any cap passes 80%. The panel's form (admins)
saves the caps and applies them at once, without "Apply". Raising a cap needs
no password; switching `delete-oldest` on, or lowering a cap whose action is
`delete-oldest`, needs the current password. The settings page only shows these
settings, with a link to the form. For `POST /api/settings` the
same rule holds: the action setting is protected like other sensitive settings,
and lowering `OASA_STORAGE_CAP` while the action is `delete-oldest`
also needs the password; raising or removing the cap does not.

**Local storage.** `OASA_STORAGE_CAP` (e.g. `50GiB`) caps everything under
`OASA_STORAGE`; a station can have its own cap. The size is measured by a
walk of the data directory every 10 minutes (every minute near a cap, and
always before an action runs), plus the sizes of the local segments indexed
since the walk, and is reported per kind:
recordings, title logs, clips and exports, day files and indexes, backups,
programme guide, database and other files. At 100% the action
(`OASA_STORAGE_CAP_ACTION`, or the station's own) runs:

- `stop` (default): new recordings and clips are refused and the recorders
  over the cap are stopped cleanly; nothing is deleted. Their recording
  intent stays, so they start again once there is room or the cap is raised.
  A station that only had "Start when the server starts" gets a saved start
  request then, so it starts again too; stop it by hand if it should stay
  off.
- `delete-oldest`: oldest eligible local segment copies are removed after
  offload readback until use is below 99% of the cap. Remote copies and
  indexes remain. It needs `OASA_RETENTION_DELETE=true`. Everything
  retention keeps is kept. For a station with an enabled daily archive rule,
  every UTC day touched by a segment must have status `verified` or `updating`,
  proven layouts must cover the entire segment, and every latest day file must
  have strong recorded verification at the currently selected destinations.
  These checks are repeated before removal. Layouts from before provenance was
  recorded or reconstructed later are held, as are public files whose prior
  verification cannot be distinguished after local day-file deletion. This
  may prevent the cap from freeing enough space. Daily-copy verification is
  not freshly repeated and does not prove the remote objects still exist; the
  separate byte-identical offload readback remains required.
  If the estimated eligible bytes cannot reach
  the target, nothing is removed and it behaves like `stop`. Verification
  or policy changes during a pass can instead leave a partial removal; if
  not enough was freed, it also behaves like `stop`.
- `offload`: the oldest segments are queued for the offload destination (see
  [Segment offload](#segment-offload)) and their local copies are removed once
  verified there by checksum. Recording continues while segments are being
  queued and, up to 105% of the cap, while the uploads that are queued will
  free enough space. Uploads that are held by a cap of the destination or
  failed three times do not count. Otherwise, and without a configured
  offload destination, it behaves like `stop`.

At startup `delete-oldest` and `offload` do not free space before the
recorders start, because reading copies back can take long: the first check
does that directly after the start, and stops the recorders if it cannot free
enough.

`OASA_DISK_MIN_FREE` stays the separate free-space guard.

**Destinations.** For S3 (also R2) and FTP: `OASA_S3_MAX_STORED_BYTES`,
`OASA_S3_MAX_CLASS_A_PER_MONTH`, `OASA_S3_MAX_CLASS_B_PER_MONTH`,
`OASA_S3_MAX_UPLOAD_BYTES_PER_MONTH`, `OASA_FTP_MAX_STORED_BYTES` and
`OASA_FTP_MAX_UPLOAD_BYTES_PER_MONTH`. Uploads, listings and multipart calls
count as class A; HEAD and GET as class B; deletes are free. The preset
`OASA_S3_CAP_PRESET=r2-free` sets 9 GB stored, 900,000 class A and 9,000,000
class B operations; the panel suggests it for `*.r2.cloudflarestorage.com`
addresses, and it refuses any storage class other than the standard one
(Infrequent Access is never used). Explicit values override the preset.

OASA counts its own requests and bytes per destination and calendar month
(UTC, reset on the 1st), and the stored bytes from its own records (private
copies, offloaded segments and their kept remote copies, backups). With
`OASA_S3_RECONCILE=true` it lists the bucket under its name prefix at most
once a day and adds the bytes of objects it did not store; the listing
itself counts as class A. Objects outside the prefix are not seen.

Before every upload the queue checks that the whole upload (one PUT, or the
multipart calls above 128 MiB) and its check fit every cap; each request is
checked again before it is sent. Uploads that are running or finished since
the last check are counted. Work that would pass a cap is held, not
failed: copies and offload uploads wait with "Held: a usage cap is
reached" (no attempt is counted) and are checked again every 5 minutes, so
raising a cap lets them continue, and the reset next month does too. The
uploads dashboard shows "usage cap reached" as the reason. Deleting copies
frees room at once. Database backups are refused per request when a cap is
already reached, but their size is not checked in advance.

**Data transfer.** `OASA_DATA_CAP_IN` caps the bytes received per month
from streams (the recorders' progress, title connections), the stream
finder, the Icecast observer, the programme guide and downloads from the
destinations; `OASA_DATA_CAP_OUT` caps the bytes sent: S3, FTP and
Archive.org uploads, every web response and download, and documents sent in
Telegram. A station can have its own monthly inbound cap. The month starts on
`OASA_DATA_CAP_RESET_DAY` (1–28, 00:00 UTC), for metered server plans; changing
the day starts a new count. The counters are kept in memory and written to
`go_usage_counters` every minute and at shutdown.

At 100% of the inbound cap no new recorder starts; with
`OASA_DATA_CAP_ENFORCE=stop` (default `warn`) running recorders are stopped
too. At 100% of the outbound cap uploads (also Archive.org, with the queue
reason "data cap reached") wait, Telegram sends links instead of files, and
responses larger than 1 MiB are refused with HTTP 507 and a clear message;
smaller API answers keep working, so the interface stays usable. A response of
unknown length is cut off after 1 MiB.

**Warnings.** At 80%, 95% and 100% of each cap a warning goes to the log,
the Telegram alert chats (`OASA_TELEGRAM_ALERT_CHATS`) and the status line
of the web interface, once per cap, threshold and month (a storage cap warns
again after it dropped below 80%). The capacity panel lists the operations
held in the last hour as "Held by data and storage caps".

**Workers AI Neurons.** The panel and `/usage` also show the daily Workers AI
Neuron budget (`OASA_WORKERS_AI_DAILY_NEURONS`) that transcription and the
language models share.

**API and Telegram.** `GET /api/usage` gives the totals to every signed-in
user and the stations, kinds and destination details to admins;
`POST /api/usage/caps` (admin) saves the caps. Telegram `/usage` shows the
summary, and per destination for admins. The configuration export carries
the settings and, per station, the caps (`station_options.<slug>.caps`).

Limits: the counting is OASA's own and may differ slightly from the
provider's bill (retried requests, provider-side lifecycle rules, objects
outside the prefix); keep a margin, as the `r2-free` preset does. The caps are
tested with fake S3 and FTP servers only, not against real Cloudflare R2,
AWS or a metered plan. The receive count of a transcoding recorder is
estimated from the probed source bit rate.
