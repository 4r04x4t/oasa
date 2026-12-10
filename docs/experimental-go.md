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

### Visual timeline

After **Load timeline** with a day selected, the Archive section shows a day
bar above the segment list (which is now collapsed under **Segment list**).
It is drawn by the page itself as SVG, without external libraries.

What it shows:

| Lane / mark | Meaning |
| --- | --- |
| Solid blue | Recorded audio |
| Diagonal stripes | Salvaged recording (the end of an interrupted run) |
| Hatched grey | Gap: nothing was recorded |
| Light blue | Still being recorded and not yet indexed; not playable yet |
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
seconds (the transcript fields take whole seconds); a longer selection leaves
the transcript range unchanged and says so. Changing the clip times by hand
or with the title list's Start/End buttons moves the selection on the bar. A
selection that crosses a gap or is longer than 12 hours is allowed on the
bar but marked: the server refuses such clips.

Times on the bar are shown in the same zone as the rest of the page: the
station's time zone, or UTC when **Show and enter times in** is set to UTC.
The day itself is always the UTC day. While the selected day is still
running and the tab is visible, the bar reloads every 60 seconds. Each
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
"Station (label)"; the optional "Extra stream folder name" field, `slug` in
the API, chooses another unique folder name of letters, digits, `-` and `_`),
linked to the main station, with its own recorder,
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
measures FLAC (and ADTS AAC) segments by adding up their audio packets'
lengths. For these formats the measured length wins over the segment list: a
file holding less audio than its span is not stretched over it, and the first
segment of a run, which FFmpeg lists from 0 even when its first packet is
later (an Ogg stream joined in the middle of a chain), is placed at the end
of its span.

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
  after every stop.

Salvaged segments are marked `salvaged` on the timeline; they can be played
and clipped, but they do not count as verified finalized, so they cannot be
published as original segments. Their timing may extend at most 2 seconds
beyond the last persistently saved media time; if it would extend further,
or there is no saved time anchor, the recorder does not index them by
guessing. An old `.m4a` (MP4) partial segment cannot be salvaged, so new AAC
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
recovery) unless the file changes, and the timeline (`unindexable` in
`/api/timeshift/timeline`, rows in the segment table) shows its time, file and
reason. When a run ends (stop, end of stream, reconnect), its final indexing
and salvage are retried for about 15 seconds while the database is locked, and
SQLite transactions start as `IMMEDIATE`, so a lock makes them wait instead of
failing. Startup recovery indexes every segment a previous run left unindexed;
segments already finalized and unchanged are skipped.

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
shown only within verified metadata coverage. HLS timed ID3 and external
recognition are not implemented; many stations provide no titles at all. The
raw title and the recognizable artist/title remain in the log. A clip's share
link is an expiring bearer secret: anyone who obtains it can download the
clip. Do not share it for confidential content with people who are not
authorized.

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
Clips in the original format are uploaded in their recorded container
(`.aac`, `.ogg`, `.opus`, `.mp3` or `.flac`); Archive.org may not create
playable derivatives for raw ADTS `.aac` files.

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
`/archives ID`, `/timeline ID [YYYY-MM-DD]`, `/jobs`, `/start_recording ID`, `/stop_recording ID`,
`/clip ID START END` (MP3 192k), `/clip_opus`, `/clip_flac` and `/clip_copy`
with the same arguments (Opus 96k, FLAC, or the original format without
re-encoding; `/clip_mp3` is the same as `/clip`), and `/share JOB` for a
completed clip. The bot always uses the default bit rate, channels and
sample rate; use the web interface for other settings. `/clip` and `/transcribe` take START and END either in station
time without an offset (`2026-03-01T14:00`, seconds optional) or as RFC3339
with `Z` or an offset; both times must use the same form. `/history` and
`/archives` show station time and UTC, `/now` adds since when the current
title has been playing, and `/stations` shows each station's location. The last four commands require admin rights. The playlist and
archive commands also support an optional page number and navigation buttons.
`/timeline` shows a UTC day's recording coverage as two lines of 12 hourly
cells (█ recorded, ▒ partly, ░ little, · nothing), the recorded total, the
number of salvaged parts and up to 10 gaps (UTC), plus a link to the day in
the web interface when `OASA_PUBLIC_URL` is set; without a day it shows today
up to now. It only reads and is open to every allowed user.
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
