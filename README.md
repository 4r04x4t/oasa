# OASA – Online Audio Stream Archiver

Magyarul: [README.hu.md](README.hu.md)

Experimental Go application for recording internet audio streams, playing
them back and sharing selected clips. Continuity, timestamps and access must
be handled with care: local tests do not prove 24/7 operation or exact
agreement with broadcast time.

The application records with FFmpeg and ffprobe on an always-on Linux VPS or
computer. The web interface and the optional Telegram webhook can also run on
a separate, stateless frontend; recording, SQLite, files and background jobs
still stay on the persistent worker. Short-lived serverless functions do not
provide continuous recording on their own. Operation on other operating
systems or architectures has not been verified.

## Main features

- Interface, bot and alerts in 12 languages: English (the default), Hungarian,
  Czech, French, German, Italian, Polish, Romanian, Russian, Slovak, Spanish and
  Ukrainian, with `OASA_LANGUAGE` or per browser from the header. Details:
  [language](docs/experimental-go.md#language).
- Authenticated station management, start/stop; automatic format selection
  based on source probing (unchanged copy when possible), a space-saving mode,
  an `efficient` profile (MP3 to Opus at about half the bitrate), a `lossless`
  profile (copy, or FLAC), Opus profiles with machine-adapted encoder effort,
  and MP3/AAC/Opus transcoding. Details and losslessness:
  [format selection](docs/experimental-go.md#format-selection).
- Several streams per station recorded in parallel (e.g. MP3 and AAC, or a
  backup server), each as its own track; a capacity overview (CPU, bandwidth
  per recorder) and limits that refuse new recorders when reached. Details:
  [extra streams](docs/experimental-go.md#extra-streams-per-station),
  [capacity](docs/experimental-go.md#capacity-and-limits).
- Bursty sources (live HLS, Ogg FLAC) record without constant reconnects: the
  media-clock tolerance follows how the source delivers audio; FLAC sources
  are re-encoded losslessly with continuous timestamps. Details:
  [media clock and bursty sources](docs/experimental-go.md#media-clock-and-bursty-sources).
- Settings for every thread pool and rate limit: parallel exports, renders,
  indexing, finder probes, programme guide fetches, uploads and
  transcriptions; FFmpeg threads; login, API, download, share and bot
  command limits (HTTP 429 with Retry-After); a shared per-host request rate
  for scraping, upload bandwidth and Telegram send pacing. Details:
  [threads and rate limits](docs/experimental-go.md#threads-and-rate-limits).
- Data and storage caps for free tiers and metered plans: a local storage
  cap (per station too) that stops, deletes the oldest verified recordings or
  offloads them; per-destination caps for stored bytes, S3 class A and B
  operations and uploads (an `r2-free` preset); monthly inbound and outbound
  data caps with a configurable reset day. Work over a cap is held, never
  lost; meters in the web interface and Telegram `/usage`. Details:
  [data and storage caps](docs/experimental-go.md#data-and-storage-caps).
- An optional custom User-Agent per station or extra stream, for servers that
  refuse unknown clients; empty keeps the defaults. Details:
  [custom User-Agent](docs/experimental-go.md#custom-user-agent).
- A time zone and location per station: the timeline, track lists, input
  fields, daily notes, Archive.org descriptions and Telegram replies show
  station time with its UTC offset, while daily archive days stay UTC; the
  location goes into notes and Archive.org metadata. Details:
  [station time zone and location](docs/experimental-go.md#station-time-zone-and-location).
- Optional track play statistics per station (off by default): top tracks and
  artists, rotation gaps, plays by hour, CSV/JSON export and Telegram
  `/top` and `/plays`. Details:
  [track statistics](docs/experimental-go.md#track-statistics).
- Interruption-resistant recording: independent segments, immediate writes,
  `fsync`, and salvaging the end of a stopped or interrupted recording without
  modifying the original.
- A timeline built from finalized segments, range requests, gap-aware
  playback and MP3/Opus/FLAC clips of up to 12 hours; a visual day bar with
  zoom, gaps, salvaged parts, titles and the playback position; click to
  play, drag to select a clip or transcript range (keyboard accessible).
  Details: [visual timeline](docs/experimental-go.md#visual-timeline).
- Clips in MP3, Opus, FLAC or the original codec, with bit rate, channels
  and sample rate per clip; original segments downloadable from the
  timeline. Details:
  [clip formats and original segments](docs/experimental-go.md#clip-formats-and-original-segments).
- Programme guide (EPG) from station web pages (schema.org data or simple
  extraction rules), iCalendar feeds, XMLTV guides and observed stream titles
  or HLS ID3 tags: see the day's programmes, play one from its start or clip
  it titled after the programme, and list them in Telegram with
  `/programmes`. Details: [programme guide](docs/experimental-go.md#programme-guide-epg).
- Title changes and a historical playlist from ICY metadata, ID3 tags inside
  MP3/ADTS streams, Ogg Vorbis/Opus/FLAC comments and HLS ID3 or
  `EXT-X-DATERANGE` titles, with start and end, per-station artist/title order
  and an ignore list for slogans. Title timing is approximate (an observation
  time). Many stations provide no titles.
- Titles-only stations: save the changing titles to a daily TXT file (track
  list only, or with timestamps) without saving the audio; every day's titles
  can also be downloaded as TXT in either format, in the web interface and
  with Telegram `/metalog`. Details:
  [titles](docs/experimental-go.md#titles-and-titles-only-stations).
- Experimental, on-demand transcripts (ranges of up to 4 hours) with local
  whisper.cpp, the free tier of Cloudflare Workers AI (with a daily Neuron
  budget) or, when explicitly configured, an external OpenAI-compatible
  provider; opt-in automatic transcription per station (speech, chosen
  programmes or everything); TXT/SRT/VTT/JSON download per job and per day,
  a transcript pane synced to playback, and one search over transcripts,
  track titles and programme titles (also Telegram `/search`). Details:
  [transcripts](docs/experimental-go.md#transcripts-speech-recognition).
- Summaries and translations (experimental): machine-generated summaries of
  transcripts, programmes and whole days, translations of transcripts (with
  translated SRT/VTT), summaries and programme texts, and Telegram `/summary`,
  `/translate` and `/ask`; through the free tier of Cloudflare Workers AI
  (sharing the transcription Neuron budget), a local OpenAI-compatible server
  such as Ollama, or, only when listed, the paid Claude API. Details:
  [summaries and translations](docs/experimental-go.md#summaries-and-translations-language-models).
- Daily archive: each finished UTC day of a station as one FLAC (or
  unchanged) file plus a notes file with every gap and title, kept locally and
  optionally uploaded to a public Archive.org item per day with a rich
  description; optionally hourly uploads, later additions (transcripts,
  recovered audio) and automatic description updates of uploaded days, paced
  for Archive.org and without uploading what is already there. Each day
  also gets a JSON track list, a CUE sheet, programme files (JSON, XMLTV),
  tags in FLAC/MP3 files, and each station an archive index (JSON, CSV,
  HTML). Details: [daily archive](docs/experimental-go.md#daily-archive) and
  [archive indexes](docs/experimental-go.md#archive-indexes).
- Uploads dashboard: where (Archive.org, S3, FTP or local only) and how
  often each station uploads, the Archive.org queue and pacing, bytes sent,
  recent items and failures with Retry and Skip, clip auto-upload, a "Copy
  stream URL" button, and Telegram `/uploads`, `/stream` and `/ia…`
  commands. Details:
  [uploads dashboard](docs/experimental-go.md#uploads-dashboard).
- Private copies to S3-compatible storage (AWS S3, Cloudflare R2,
  DigitalOcean Spaces, Backblaze B2, MinIO, Google Cloud Storage) or
  FTP/FTPS, verified before any local deletion. Details:
  [private copies](docs/experimental-go.md#private-copies-s3-and-ftp).
- Encrypted, scheduled database backups to S3 or FTP with automatic restore
  at startup, live segment offload with optional local deletion, and a
  configuration export and import (including observed servers and the
  per-station statistics, transcription and summary rules). Details:
  [backups and offload](docs/experimental-go.md#backups-and-offload).
- Archive management: rename, delete (password-confirmed, crash-safe) and
  move clips, daily archives, time ranges and stations; offline
  data-directory move; audit log. Details:
  [managing the archive](docs/experimental-go.md#managing-the-archive-rename-delete-move).
- Expiring, revocable local shares and separately approved, **public**
  Archive.org upload, with processing status tracked separately from
  acceptance.
- Optional bot restricted to specific Telegram users and chats, with a
  persistent webhook queue; the bot does not currently support every web
  action.
- Telegram bot: list and download finished clips and daily archive days
  (files up to 50 MB in the chat, larger ones as an Archive.org or 24-hour
  link).
- Stream URL finder on the station form: searches the station's web page or,
  by name, the radio-browser.info, rcast.net and onlinestream.live
  directories, and checks the candidates with a short read (codec, bitrate,
  whether it is live, whether track titles are sent); results are grouped by
  channel with bit rate variants and a station's directory channels side by
  side. It does
  not reach private networks and saves nothing; details:
  [finding a stream URL](docs/experimental-go.md#finding-a-stream-url).
- Observed Icecast and SHOUTcast servers: their mounts, listeners and current
  titles from public status pages, with history, exports, linking of mounts
  to stations and title-only stations that never open the audio; details:
  [observed servers](docs/experimental-go.md#observed-icecast-and-shoutcast-servers).
- Experimental recording monitoring: the authenticated status indicator and
  an optional Telegram alert signal when a station that should be recording
  is not producing new finalized segments. It cannot report an outage of the
  worker itself.
- Experimental storage monitoring with an estimated time until full and
  alerts, plus retention deletion that is off by default, must be enabled
  separately both per station and at the operator level, and has a preview:
  [retention and storage](docs/experimental-go.md#retention-and-storage-monitoring).

Free hosting options (checked 2026-12-10): [deploy/FREE-HOSTING.md](deploy/FREE-HOSTING.md).

## Installing (Linux with systemd)

```sh
./install.sh --dry-run    # show every step without changing anything
sudo ./install.sh         # build, install and start the service
```

The installer checks FFmpeg (with the Opus and MP3 encoders), Go and a C
compiler (`--install-deps` installs missing packages with apt, dnf or
pacman), builds `oasa`, creates the `oasa` system user, `/var/lib/oasa` and
`/etc/oasa/oasa.env`, installs a hardened systemd service listening on
`127.0.0.1:8000`, starts it and shows a generated first administrator once.
Running it again upgrades the program and keeps the data and configuration;
`sudo ./install.sh --uninstall` removes the service and program but never the
recordings, database or configuration. Details:
[installation](docs/experimental-go.md#installation).

## Building

Go 1.24, a C compiler and CGO are required, and FFmpeg and ffprobe at
runtime. The FFmpeg `libopus` and `libmp3lame` encoders are required for the
corresponding formats. Python is not a runtime dependency.

```sh
CGO_ENABLED=1 go build -o oasa ./cmd/oasa
go build -o oasa-frontend ./cmd/oasa-frontend
```

For a new installation, set a separate, persistent, protected `OASA_STORAGE`
directory, a 16-character `OASA_ADMIN_ID` identifier and a unique
`OASA_ADMIN_PASSWORD` of at least 12 bytes. There is no default password.
By default the server listens only on `127.0.0.1:8000`.

Detailed settings, Telegram, Archive.org, TLS, backups, migrating an old
database, and limitations: [operations guide](docs/experimental-go.md).
Examples: [systemd](deploy/oasa.service), [Docker](Dockerfile) and
[Compose](deploy/compose.yaml). Public access requires a suitable HTTPS
reverse proxy and access restriction.

Among the ideas of the predecessor projects, radio recording and format
selection were also redesigned based on
[radioarchiver](https://github.com/4r04x4t/radioarchiver); the implementation
is independent Go code.
The web interface also follows the accessibility, form and media-control
guidance of [Modern Web Guidance](https://github.com/GoogleChrome/modern-web-guidance).
