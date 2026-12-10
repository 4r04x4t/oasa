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
   language (`--language en|hu`) and `OASA_SECURE_COOKIES=false`. For a new,
   empty data store it generates a 16-character administrator identifier and
   a 24-character password, writes them to the file and shows them once.
   With an existing database (for example a migrated one) no administrator
   is generated.
6. Writes `/etc/systemd/system/oasa.service` from
   [deploy/oasa.service](../deploy/oasa.service) with the chosen paths and
   user (hardened: `NoNewPrivileges`, `ProtectSystem=strict`, `ProtectHome`,
   write access only to the data store), enables and starts it (not with
   `--no-start`), and waits until it answers on the listen address.

Running it again upgrades: the binary and unit are replaced and the service
restarted; the data store and configuration are kept unchanged. Uninstalling
never deletes recordings, the database or the configuration; it prints their
paths. Options: `--prefix`, `--data-dir`, `--config-dir`, `--user`,
`--listen` (loopback only), `--language`, `--binary`, `--install-deps`,
`--no-start`, `--dry-run`, `--root DIR` (stage into a directory without user,
ownership or systemd changes, for packaging and tests) and `-y`.

After the first login, change the password in the interface and delete the
`OASA_ADMIN_ID` and `OASA_ADMIN_PASSWORD` lines from the configuration. The
interface is only reachable on the server itself; use an SSH tunnel
(`ssh -L 8000:127.0.0.1:8000 server`) or a HTTPS reverse proxy (and then
`OASA_SECURE_COOKIES=true`). Further settings go into `/etc/oasa/oasa.env`,
followed by `sudo systemctl restart oasa`.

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

### Language

English is the default language of the web interface, the Telegram bot and
operator alerts. `OASA_LANGUAGE=hu` makes Hungarian the default for all
three. In the web interface each user can also switch language in the header;
the choice is stored in that browser only. API error messages are always
English (the web interface translates them for display), and server logs stay
English. Old records keep the language they were written in: for example, an
error message stored by an earlier version stays Hungarian.

### Settings page

Admins find every runtime setting under **Settings → All settings**, grouped,
with its source: saved here, from the environment, or the default. A value
saved here overrides the environment (`oasa.env`); "Use default" or "Use
environment" removes the saved value. Saving checks the whole configuration
with the same rules as startup; **Apply** then restarts the worker
in-process (recordings pause for a few seconds and resume; you stay logged
in). If saved values ever fail at startup, the worker starts with the
environment alone and the page shows why.

- Settings marked 🔒 (listen address, secure cookies, program paths,
  deletion, private-network stream finding, external transcription, all
  credentials and Telegram access lists) need your current password.
- Secrets (bot token, Archive.org keys, API keys, shared secrets) are
  write-only: the page shows whether they are set, never their value.
  Saved values, including secrets, are stored in the database in the data
  directory; protect it and its backups accordingly.
- `OASA_STORAGE`, the first administrator and `OASA_LOCKED_SETTINGS` come
  from the environment only. `OASA_LOCKED_SETTINGS` (comma-separated keys)
  pins settings to the environment, e.g. in managed deployments.

### Telegram: polling, webhook or serverless

`OASA_TELEGRAM_MODE=polling` makes the worker fetch updates itself
(`getUpdates`): no public address, reverse proxy or webhook is needed, and
an update is confirmed to Telegram only after it was queued. With `webhook`
(default, as before) Telegram calls `OASA_TELEGRAM_WEBHOOK_URL` or
`OASA_PUBLIC_URL` + `/telegram/webhook`, which can be this server behind a
reverse proxy, the hybrid frontend or a serverless relay
([deploy/serverless](../deploy/serverless/README.md): Cloudflare Workers,
Vercel, Netlify, AWS Lambda, DigitalOcean Functions, Google Cloud and
Telegram Serverless). Settings → Telegram shows the bot and webhook status,
registers the webhook and sends a test alert.

### Cloud containers

[deploy/cloud](../deploy/cloud/README.md) describes running OASA on Google
Cloud Run or DigitalOcean App Platform with `Dockerfile.cloud`: one
always-on instance, Telegram-first configuration through environment
attributes, stations declared in `OASA_STATIONS`, and cost-effective,
Archive.org-first archiving for containers without lasting storage.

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

## Timeline, recording and sharing

A recording goes into a unique run directory; finalized FFmpeg segments are
indexed after verification. If the media clock and the observed UTC time
diverge, or recovery is incomplete, some files may remain unindexed; check
the server log and the interface status. Timestamps are estimated arrival
times, not authoritative broadcast times. A clip cannot be exported across a
gap; one export may be at most 12 hours and 256 segments.
Go recovery does not index, by guessing, old files that were not indexed
before and whose finalization is not verified; it keeps the existing old
index.

### Station time zone and location

Each station has an IANA time zone (default `UTC`), set in the station form
("Time zone (IANA name, for display)", with a button for the browser's own
zone), in the station API (`"timezone"`) or with `timezone` in
`OASA_STATIONS`. It changes only how times are **shown and typed**:

- the timeline (segments and observed titles, with the exact UTC time in the
  cell's tooltip), the publish-segment list, the transcript list and the
  station list (" · Europe/Budapest" after the name);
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

"Show and enter times in" (Archive section) switches between station time
and UTC per browser; the choice is remembered in that browser only. A local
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

### Finding a stream URL

The station form's "Find stream" field helps find a recordable URL in two
ways; the **Use** button only fills the result into the form, saving it is a
separate step.

- **Scan web page**: on the given station page, it looks for `audio`/`source`
  elements, links, embedded player settings, at most three embedded players
  (`iframe`) and four player scripts. It expands PLS/M3U playlists and
  recognizes HLS URLs. If the URL itself is a stream or playlist, it checks
  that.
- **Search directories**: it sends the name to the radio-browser.info public
  API and to the rcast.net search. The FMSTREAM and Streaming Radio
  Directories lists appear only as links and open in your own browser; the
  program does not read them (FMSTREAM loads the URLs from its own script
  rather than writing them into the page).

From each candidate it reads at most 256 KiB, about 4 seconds of data, and
ffprobe determines the codec, bitrate, channel count and sample rate from the
downloaded bytes only, without network access. A URL counts as live if it
sends an ICY header or has no declared length; a finite file (for example a
podcast) gets a warning. A stream whose name matches the page title is moved
to the front, so on a broadcaster page that lists several channels, the
station's own channel comes first.

Security: only an admin can start it, one search runs at a time, and it saves
nothing. Loopback, private, link-local and other non-public addresses are
rejected both after resolution and on redirects, so the finder cannot be used
to reach internal services. For a station on the local network,
`OASA_STREAM_FINDER_ALLOW_PRIVATE=true` allows these; only enable it when all
administrators are trusted. `OASA_STREAM_DIRECTORIES` is `radio-browser`,
`rcast`, both separated by a comma, or `none` (default: both);
`OASA_STREAM_FINDER=false` disables the whole feature. Old SHOUTcast
`ICY 200 OK` responses are also handled. If the form's User-Agent field is
filled in, the scan sends that value to the station page, its players and
scripts and every candidate stream (see [Custom User-Agent](#custom-user-agent)),
but never to the radio-browser.info or rcast.net APIs.

Limitations: it does not see URLs loaded later by JavaScript (the directories
may help in that case); it checks at most 12 candidates; "works" is only true
at the moment of the check; directory data comes from third parties, and the
operator must judge whether recording the found stream is lawful.
A candidate from a server that sends an invalid header (for example a control
character) is shown as failed.

### Extra streams per station

Different stations always record at the same time, each with its own
recorder. A station can also record more than one of its own streams in
parallel, for example its MP3 and AAC versions or a main and a backup server:
while editing a main station, the "Extra stream" fields (label, URL, profile)
add one, and the stream finder's results offer "Add as extra stream".

An extra stream is stored as its own station row (`<slug>-<label>`, named
"Station (label)"), linked to the main station, with its own recorder,
timeline, metadata, profile, daily archive rule and retention. It copies the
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
track titles and the stream finder's page and stream checks. It is never sent
to the radio-browser.info or rcast.net directory APIs, which always get the
finder's own descriptive name.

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
  `…/stats?sid=N` observes stream N directly;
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
seen. Polling uses conditional requests (ETag, Last-Modified) when the server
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
history. Their resolution is the polling interval, and for a station that also
records, they are added next to the titles read from the stream itself
(identical consecutive titles are stored once).

**Collect titles only** is meant to create a metadata-only station that never
opens the audio and takes its titles from the status page (title source
"status"), falling back to the stream when the status has no title: the
mount is missing from it, or the status page cannot be read at all. It needs
the metadata-only stations of a later release; until then the button is hidden
and the API answers 501.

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
chosen encoding are shown in the "Source" row of the station list and in the
`source` field of `/api/stations`. For live streams the bitrate is often
unknown; in that case the decision is conservative (copy, or the default
Opus bitrate). The profile can only be changed on a stopped station.
A new station copies the stream unchanged ("Copy original (bit-identical)" in
the station form, the same as the `copy` profile) until another profile is
chosen.

| Profile | What it does | Loss | When recommended |
| --- | --- | --- | --- |
| `copy` (default) | Only copies; with a non-copyable codec it reports an error and retries | none | archiving exactly what the station sends |
| `efficient` | Encodes MP3 sources to Opus in real time at about half the MP3 bitrate (stereo 48–128, mono 24–64 kbit/s; 96/48 when unknown; e.g. MP3 128k → Opus 64k); copies AAC, Opus and Vorbis; encodes FLAC to Opus 128/64 kbit/s and other non-copyable codecs like `auto` | yes for MP3 and FLAC sources, irreversible | many MP3 stations, saving about half the space |
| `lossless` | Copies copyable codecs; encodes non-copyable sources (e.g. PCM, AC-3, MP2) to FLAC instead of Opus | none beyond the source's own | keeping every bit the decoder produces |
| `auto` | Copies the source; if the codec cannot be copied (e.g. MP2, AC-3, PCM), encodes to Opus matched to the source bitrate (stereo 32–128, mono 24–64 kbit/s, 96/48 when unknown), downmixes more than 2 channels to stereo | none when copying | general archiving |
| `auto-compact` | Like `auto`, but encodes stereo sources above 160 kbit/s, mono sources above 96 kbit/s, or FLAC sources to Opus 128/64 kbit/s | small when transcoding, but irreversible | many stations, little storage |
| `music-64/96/128` | Opus music at the given bitrate, but never above the source's known bitrate | yes | size-optimized music |
| `speech-mono-24/32` | Opus mono speech | yes | talk radio, podcasts |
| `legacy` | the old mode/codec/bitrate setting, unchanged | yes when transcoding | existing stations |

Clips can be exported as MP3 (192 kbit/s), Opus (192 kbit/s) or FLAC
(lossless, compression level 8). FLAC clips are bit-exact cuts of lossless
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
measures FLAC segments from their audio packets.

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
  after every stop.

Salvaged segments are marked `salvaged` on the timeline; they can be played
and clipped, but they do not count as verified finalized, so they cannot be
published as original segments. Their timing may extend at most 2 seconds
beyond the last persistently saved media time; if it would extend further,
or there is no saved time anchor, the recorder does not index them by
guessing. An old `.m4a` (MP4) partial segment cannot be salvaged, so new AAC
recordings use the ADTS `.aac` container; existing `.m4a` files remain
readable.

Limitations: on a power failure, the part of the last, not yet finalized
segment that was only in the operating system's cache may be lost; the
broadcast between a dropped connection and the reconnect cannot be recovered
(a gap remains on the timeline); only backups protect against disk or file
system failure.

The ICY StreamTitle is watched by a separate connection; the buffering of the
two connections may differ, so timing is approximate. Historical titles are
shown only within verified metadata coverage. HLS timed ID3 and external
recognition are not implemented; many stations provide no titles at all. The
raw title and the recognizable artist/title remain in the log. A clip's share
link is an expiring bearer secret: anyone who obtains it can download the
clip. Do not share it for confidential content with people who are not
authorized.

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
Processing runs on one job at a time, but meanwhile it takes CPU away from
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
accepted. After a restart or stop, an external job does not resume by itself
(`interrupted`), because resuming would send the audio again; a local job
resumes automatically.

Limitations: recognition can make mistakes, especially with music,
overlapping speech, poor quality or rare names; the timestamps are estimates,
like those of the segments. A word may be split at the boundary of the
10-minute parts. A range that contains a gap cannot be transcribed (the two
sides of the gap must be requested separately).
At most 20 queued or running jobs can be in the queue. Transcripts are stored
in the SQLite database and are part of the backup; their content is as
confidential as the audio.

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

### Daily archive

The "Daily archive" section of the web interface archives each finished UTC
day of a station as one file plus a notes file. It works without Archive.org;
uploading is an extra, per-station choice.

- **When:** a day is processed once it has ended and a grace period has passed
  (`OASA_ARCHIVE_DAILY_GRACE`, default `2h`, at most `48h`), so late segments
  and recovery are complete. At most 31 days are scheduled per pass, from the
  rule's "First day (UTC)" on; a backlog is worked through day by day.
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
- **Notes and description:** the notes file (`…-notes.txt`) lists coverage,
  file format, source and encoding, every gap and every observed title with
  its UTC time and position in the file (titles during a gap are marked "not
  recorded"). The Archive.org item gets an HTML description with the same
  summary, the first 20 gaps and as many titles as fit in 8000 bytes, the date
  and the subjects "radio", "radio recording" and the station name. For a
  station with a non-UTC time zone each gap and title is also listed in
  station time (with its UTC offset, and `+1d`/`-1d` when it falls on another
  calendar day), and the description states the UTC day's span in station
  time. With a location set, both get a `Location:` line and the item gets
  `coverage` and `station-*` metadata. UTC stations without a location are
  unchanged.
- **Upload:** with "Also upload each day to Archive.org (public)", each day
  becomes the **public** item `PREFIX-YYYYMMDD` and both files are uploaded
  through the same queue and verification (size and MD5 in the public
  metadata) as other uploads. Enabling it requires Archive.org keys and a
  rights confirmation, which is stored with the time of confirmation and has
  to be given again whenever the rule is saved with uploads on.
- **Local copies:** recordings are never changed or deleted by the daily
  archive; normal retention still applies. Retention keeps a day's recordings
  until the day has been rendered. The rendered day files stay in
  `exports/daily/<station>/` and can be downloaded from the web interface;
  with "Delete the day files after Archive.org has verified them" they are
  removed once both are verified.
- **States:** `pending`, `rendering`, `local` (rendered, not uploaded),
  `uploading`, `verified`, `empty`, `failed` and `skipped`. Failed, empty or
  skipped days can be retried; pending or failed days can be skipped.

Limitations: a day of a 128 kbit/s MP3 station is about 1.4 GB unchanged, but
roughly 8–10 GB as FLAC, because FLAC stores the decoded 44.1 kHz stereo audio
losslessly; for a lossy source that is several times larger and adds no
quality. "Recorded codec, unchanged" is the economical choice for lossy
stations; FLAC suits lossless or uncompressed sources. Plan storage and upload
volume accordingly. Rendering decodes the whole day once. No real Archive.org
upload of a day was made during development.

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
`/archives ID`, `/jobs`, `/start_recording ID`, `/stop_recording ID`,
`/clip ID START END`, and `/share JOB` for a
completed clip. `/clip` and `/transcribe` take START and END either in station
time without an offset (`2026-03-01T14:00`, seconds optional) or as RFC3339
with `Z` or an offset; both times must use the same form. `/history` and
`/archives` show station time and UTC, `/now` adds since when the current
title has been playing, and `/stations` shows each station's location. The last four commands require admin rights. The playlist and
archive commands also support an optional page number and navigation buttons.
Direct audio sending, notifications other than recording monitoring, and
Archive.org publishing are not yet available in the bot; `/share` gives a
24-hour download link. Creating and sharing are not the same as public
Archive.org publishing.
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
run, the CPU share of all cores they use, their incoming bandwidth (the probed
source bitrates) and what they write per second, per recorder and in total,
plus the measured Opus speed of the machine. CPU is read from `/proc` for each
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
request, so it starts once capacity is free. Running recordings are never
stopped because of a limit, and reconnects of a running recorder are not
limited. The CPU figure is measured, not predicted: a recorder that starts
while others are still connecting can push the total above the limit for a
while. The encoder effort (see format selection) separately keeps planned
encoder load below a quarter of the cores.

### Monitoring recording progress

Every 30 seconds the worker checks the stations that should be recording:
those with an active persistent start request, or, without a request (for
example because of `OASA_AUTOSTART`), whose recorder in the process is not
stopped. If the time elapsed since the most recently indexed segment exceeds
twice the segment length plus two minutes (12 minutes for 5-minute segments),
the station's state is `stale`, the `recording_status` field of `/api/health`
is `degraded`, and a log line records the transition. During the first such
period after a start, the state is `waiting`/`starting`. Segments salvaged
from interrupted runs (`salvaged`) do not count as progress. The monitor does
not restart, stop or modify any recording or file.

For optional Telegram alerts, set `OASA_TELEGRAM_ALERT_CHATS` to
comma-separated chat IDs; each must also appear in the
`OASA_TELEGRAM_CHATS` list, and the bot must be able to write there (in a
private chat the user must first start the bot). One message is sent per
transition (`stale`, or recovery), with the station's ID, name, the time of
the last segment and the recorder state, without URLs or error messages.
Failed or uncertain delivery is only logged, not retried; alerts are not a
persistent queue.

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
exports, WAL, temporary files and backups; size the network and transcoding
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
The state is `warning` if the estimate is less than 72 hours, and `low` if
free space is already below the minimum; fluctuation around the thresholds
does not switch the state on every check. The monitor runs every 30 seconds
together with recording monitoring and, if an alert chat is configured, sends
one Telegram message per degradation and on recovery, without URLs or file
paths. The monitor never stops recording and never deletes anything.

**Retention.** Automatic deletion is off by default and is enabled in two
separate steps:

1. Per station, when editing the station, with the "Automatically delete
   recordings older than the retention period" checkbox. The retention period is the existing
   "Retention (days)" field; in old databases it defaults to 30, so on its
   own it never deletes anything.
2. The operator enables actual deletion with `OASA_RETENTION_DELETE=true`.
   Without it, the worker only logs every hour what it would delete, while
   the "Retention and storage" part of the web interface and the
   authenticated `/api/retention` give a per-station preview (segment count,
   size, oldest and newest affected time, protected segments).

Recommended order: enable it on the station, check the preview and the log,
make a fresh backup, and only then set `OASA_RETENTION_DELETE=true`.

The first run happens 2 minutes after the worker starts, then every hour.
Only finalized segments whose end is older than the retention period are
deleted. The following are kept:

- segments that have any Archive.org segment upload job;
- segments that fall within the time range of clip exports that are not yet
  complete (`pending`, `running`) or of transcript jobs that are not yet
  complete;
- index rows whose file is missing (for example because of a detached
  volume) or is outside the recording directory; the preview flags these
  separately.

Every deletion is first written to the `go_retention_deletions` log, in one
transaction together with the segment's index row, and only then is the file
deleted; if the process stops in between, the next run finishes it. Deleting
a salvaged (`salvaged-*`) segment also deletes the interrupted, unindexed
original. Run directories, the `segments.csv` and `run.json` files and the
playlist (`metadata_logs`) are kept; recovery on restart skips the deleted
files and does not report them as missing. Already completed clips are
separate files, so deleting the source segments does not affect them.

Limitations: retention decides only based on indexed rows; it does not delete
unindexed files or files written elsewhere by the old application. There is
no emergency deletion even when storage is low, and the storage estimate does
not account for space that retention will free later. Deletion cannot be
undone; restoring from backup is the only way back. A copy uploaded to
Archive.org stays public regardless of local deletion.
