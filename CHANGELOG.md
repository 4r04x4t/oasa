# Changelog

The format is based on [Keep a Changelog](https://keepachangelog.com/en/1.1.0/).

## Unreleased

### Added

- Summaries and translations with language models (experimental): a small
  `internal/llm` package with three providers tried in the order of
  `OASA_LLM_PROVIDERS` (default `workers-ai,local`): Cloudflare Workers AI on
  the free tier (reusing the Workers AI account and token; chat model
  `OASA_LLM_MODEL_WORKERS_AI`, default `@cf/google/gemma-4-26b-a4b-it`;
  optional `@cf/meta/m2m100-1.2b` translation model; Neurons estimated from
  the published token prices, booked before sending in the daily budget
  shared with transcription, and held with `daily_budget` until 00:00 UTC; a
  403/5035 answer asks for a free model), a local OpenAI-compatible server
  (`OASA_LLM_LOCAL_URL`, loopback or private addresses only, and
  `OASA_LLM_LOCAL_MODEL`), and the paid Claude API (`OASA_ANTHROPIC_API_KEY`,
  `OASA_LLM_MODEL_ANTHROPIC`, default `claude-haiku-5-5`), used only when
  listed and never for automatic work. Summaries of transcript jobs,
  programmes and station days (transcripts, programme list and a compact
  tracklist), map-reduce for long material, with provider, model and prompt
  version stored; translations of transcripts segment by segment (translated
  SRT and WebVTT), of summaries and of short texts, cached per text hash,
  target, provider and model (`OASA_LLM_TARGETS`, default `en,hu`); opt-in
  automatic day summaries, transcript translations and the summary in the
  daily notes per station; a summary card and a translated-transcript toggle
  in the Archive section; summaries and translations in the search; the API
  `POST /api/llm/summarize`, `POST /api/llm/translate`, `GET /api/llm/results`
  (with TXT, MD, SRT and VTT downloads), `GET /api/llm/status` and
  `GET`/`POST /api/llm/auto`, for admins or, with `OASA_LLM_USERS=true`, all
  users; Telegram `/summary ID [DATE]`, `/translate JOB LANG` and
  `/ask ID DATE QUESTION` (answers from that day only, with times, or "Not in
  the archive."). Broadcast text is placed in delimited blocks and never
  treated as instructions. Only fake providers were used in development and
  tests.
- Transcription, extended (experimental): a free-tier Cloudflare Workers AI
  engine (`@cf/openai/whisper-large-v3-turbo`, `OASA_WORKERS_AI_ACCOUNT` and
  the write-only `OASA_WORKERS_AI_TOKEN`) with OASA's own daily Neuron budget
  (`OASA_WORKERS_AI_DAILY_NEURONS`, default 9,500 of the free 10,000; 46.63
  Neurons per audio minute booked before sending, jobs wait until 00:00 UTC
  when it is used up, 429 and capacity errors are retried later); an
  automatic engine order (`OASA_TRANSCRIBE_ENGINES`, default
  `whisper-local,workers-ai`) in which the paid API is never chosen unless
  listed and allowed with `OASA_TRANSCRIBE_API_AUTO`; parallel jobs
  (`OASA_TRANSCRIBE_PARALLEL`); opt-in automatic transcription per station
  (`speech` with a documented local FFmpeg heuristic and the thresholds
  `OASA_SPEECH_MIN_SCORE` and `OASA_SPEECH_SILENCE_DB`, `programmes` by title
  or category, or `all`, inside a daily window), never transcribing a range
  twice; text-only and JSON (with confidence) downloads per job and TXT, SRT,
  WebVTT and JSON per day (`GET /api/transcription/day`); a transcript pane in
  the Archive section synced to playback; the day's transcript in the daily
  archive notes (in uploaded notes only with the `late_transcripts` opt-in
  and the rights confirmation); one search over transcript sentences, track
  titles and programme titles with SQLite full-text search
  (`GET /api/search`, a Search section, Telegram `/search TEXT [ID]` with
  open and clip buttons); an engine status panel with the Neuron meter and
  the queue (`GET /api/transcription/status`); per-station settings at
  `GET`/`POST /api/transcription/auto`. Only fake Workers AI servers were
  used in development and tests.
- Programme guide (EPG): per-station sources from station web pages
  (schema.org JSON-LD, simple regular-expression extraction rules with a
  `{date}` address template), iCalendar feeds (with DAILY/WEEKLY recurrence
  and EXDATE), XMLTV files and URLs with channel mapping (also `.gz`), stream
  titles (ICY title rules in span or marker mode) and HLS timed ID3 tags
  (only the start of each segment is downloaded, while the station records).
  Web sources are fetched every 6 hours by default without reaching private
  networks, with conditional requests, a content hash skip, shared XMLTV
  downloads and failure backoff. A refresh only replaces announced
  programmes that have not started; an empty result changes nothing. New
  settings `OASA_EPG`, `OASA_EPG_REFRESH`, `OASA_EPG_DAYS_AHEAD` and
  `OASA_EPG_ALLOW_PRIVATE`; sources are managed under Stations → Programme
  guide sources (admins), with a test button that lists XMLTV channels.
- Timeshift shows the day's programmes (merged by source priority) in a
  table and in the visual timeline's programme lane, with how much of each is
  recorded. A programme can be played from its start or turned into a clip
  titled after it (`POST /api/epg/programmes/{id}/clip`, optional padding).
  `GET /api/epg/programmes` lists programmes for every logged-in user; the
  timeline gains `programmes` and the playback lookup the current
  `programme`. The daily archive notes and the Archive.org description list
  the day's programmes (titles and times only) when there are any. Telegram
  gets `/programmes ID [DATE] [PAGE]` and `/programme_clip PROGRAMME`
  (admin), and `/now` shows the current programme.
- `OASA_STATIONS` can declare programme sources (`epg`); a source removed
  from the list is disabled, never deleted.
- `OASA_SCRAPER_USER_AGENT`: one User-Agent for every web page OASA reads
  (stream finder page scans, programme guide pages and feeds, and the
  radio-browser and rcast directory APIs). A station form's User-Agent and a
  programme source's own `user_agent` take precedence; empty keeps the
  built-in names.
- Deleting a programme source keeps its programmes unless the admin also
  confirms deleting them with the current password (a generic confirmation
  dialog; password checks are rate-limited and do not change the last
  login).

- Telegram downloads: `/clips`, `/get JOB`, `/days ID` and `/day ID DATE`
  list and fetch finished clips and daily archive days (notes and audio)
  with navigation buttons. Files up to 50 MB (`OASA_TELEGRAM_FILE_LIMIT_MB`)
  are sent as documents, durably and at most once; larger ones as the
  verified Archive.org link or, for admins in a private chat, a 24-hour link
  (needs `OASA_PUBLIC_URL`). `OASA_TELEGRAM_DOWNLOADS` (off/admins/users,
  default admins) controls who may get files; under `admins` files go only
  to an admin's private chat. `/day` shows the day's summary to every
  allowed user. `OASA_TELEGRAM_DAILY_FILES_MB` caps uploads per 24 hours,
  and files sent before are re-sent without uploading.
- Share links for daily archive files (Daily archive → Share (24 hours);
  `POST /api/daily-archive/files/{id}/share`); a link to a file removed
  after a verified upload redirects to Archive.org.
- Visual timeline in the Archive section: a day bar with zoom down to 5
  minutes showing recorded parts, gaps, salvaged parts, the part still being
  recorded, observed titles and the playback position. Click to play from a
  moment; drag (or press S and E) to select a range that fills the clip and
  transcript times. Keyboard accessible, follows light and dark mode and the
  station time zone, translated, no external libraries. Links accept
  `date=YYYY-MM-DD` and `t=RFC3339` next to `station=ID`.
- `GET /api/timeshift/timeline` accepts `from`/`to` and, with a window,
  returns the window, recorded bands, gaps, the part still being recorded,
  metadata coverage and the title playing at the window start (existing
  fields are unchanged).
- Telegram: `/timeline ID [YYYY-MM-DD]` shows a UTC day's recording coverage
  and gaps as text.
- Clip options: each clip chooses MP3, Opus, FLAC or the original codec
  without re-encoding (cut at frame boundaries; only for ranges recorded in
  one format and with the same audio settings), plus bit rate, channels and
  sample rate. Settings are kept per job; existing jobs are unchanged.
  `GET /api/exports/options` describes the choices.
- Original recorded segments can be downloaded from the timeline
  (`/api/timeshift/segment/{id}?download=1`); the segment table shows
  length, format, size, status and gaps.
- Telegram: `/clip_opus`, `/clip_flac` and `/clip_copy` (and `/clip_mp3`,
  the same as `/clip`).
- Per-station time zone (IANA name, default UTC) for display: the timeline,
  track lists, input fields, transcript list, daily notes files, Archive.org
  descriptions and Telegram replies show station time with its UTC offset
  (and UTC where it matters); set in the station form, the station API or
  `timezone` in `OASA_STATIONS`. A per-browser switch shows and takes times in
  UTC instead. Daily archive days, the timeline day filter, item names and
  all stored and API times stay UTC. Local times that do not exist or occur
  twice because of a clock change are refused, never guessed. Telegram
  `/clip` and `/transcribe` accept station time without an offset. Extra
  streams follow their station's zone. The time zone database is embedded.
- Station location (place, ISO country code, optional coordinates) in the
  station form, the API and `location` in `OASA_STATIONS`; shown in the
  station list and Telegram `/stations`, written as a `Location:` line into
  daily notes and descriptions and as `coverage` and `station-*` metadata of
  Archive.org day items, clips and segments. Nothing changes for stations
  without a location.

- Custom User-Agent per station and extra stream (station form, API,
  `user_agent` in `OASA_STATIONS`): used by FFmpeg recording, the ffprobe
  source check, the ICY metadata tracker and the stream finder's page and
  stream checks (not the directory APIs). Empty keeps the defaults; at most
  256 printable ASCII characters; takes effect at the next recording start.
  A new extra stream copies its main station's value. Only admins see the
  value; the station list marks stations declared in `OASA_STATIONS`.

- Settings page: every runtime setting can be viewed and changed in the web
  interface (admins), grouped, with its source. Saved values override the
  environment; secrets are write-only; protected settings need the current
  password; saves are validated like startup; Apply restarts the worker
  in-process and keeps sessions; invalid saved values fall back to the
  environment. `OASA_LOCKED_SETTINGS` pins settings to the environment.
- Telegram long polling (`OASA_TELEGRAM_MODE=polling`): the bot works
  without any public address. Settings → Telegram shows the bot and webhook
  status, registers the webhook (`OASA_TELEGRAM_WEBHOOK_URL`) and sends a
  test alert.
- Serverless Telegram webhook relays in `deploy/serverless` for Cloudflare
  Workers, Vercel, Netlify, AWS Lambda, DigitalOcean Functions, Google Cloud
  and Telegram Serverless (the latter untested on Telegram's platform),
  built with `build.sh` and tested against the real worker endpoint.
- Cloud containers: `Dockerfile.cloud` runs worker and frontend in one
  container for Google Cloud Run and DigitalOcean App Platform
  (`deploy/cloud`), with Telegram-first configuration and stations declared
  in `OASA_STATIONS` (created or updated at every start, with daily
  Archive.org archiving) for containers without lasting storage.
- Daily archive format `auto` (default): the recorded codec unchanged when
  possible, otherwise FLAC; and an option to delete a day's recordings once
  its Archive.org upload is verified (needs `OASA_RETENTION_DELETE`).
- HE-AAC and HE-AACv2 sources: the probed AAC profile is stored and shown
  (e.g. "AAC (HE-AAC)") in the station view and the stream finder. With the
  `copy` profile such streams are recorded unchanged; ADTS segment lengths
  are measured from packets, since header estimates are unreliable with SBR.
- `install.sh` installs OASA on Linux as a hardened systemd service: it
  checks FFmpeg, Go and a C compiler (optionally installing them with
  `--install-deps`), builds the binary, creates the `oasa` user, data and
  configuration directories, writes the configuration only if it does not
  exist (with a generated first administrator for a new data store, shown
  once), and starts the service on a loopback address. Running it again
  upgrades; `--uninstall` never deletes recordings, the database or the
  configuration. `--dry-run` previews and `--root` stages into a directory.
- Extra streams per station: a station can record several of its streams in
  parallel (e.g. MP3 and AAC, or a backup server), each stored as a linked
  station with its own recorder, timeline, profile and daily archive.
  Starting or stopping the main station also starts or stops its streams.
  The station form and the stream finder can add them.
- Capacity overview and limits: per recorder and in total, the measured CPU
  of the FFmpeg processes (Linux), incoming bandwidth and written rate. New
  recorder starts are refused at `OASA_MAX_RECORDERS`, `OASA_MAX_RECORDER_CPU`
  (default 80% of all cores) or `OASA_MAX_INPUT_KBPS`; the station shows why
  and retries every 30 seconds. Running recordings are never stopped by a
  limit.
- Experimental daily archive. Each finished UTC day of a station (after a
  grace period, `OASA_ARCHIVE_DAILY_GRACE`, default 2 hours) is joined into
  one FLAC or unchanged file plus a notes file that lists coverage, every gap
  with its position in the file, and every observed title. Gaps are listed,
  never filled. Days are kept locally and downloadable; per station they can
  also be uploaded to a public Archive.org item per day (`PREFIX-YYYYMMDD`)
  with an HTML description, date and subjects, through the existing upload
  queue and verification. Uploading requires Archive.org keys and a stored
  rights confirmation. Recordings are never changed by it; retention keeps a
  day's recordings until the day is rendered, and rendered files can be
  removed automatically after a verified upload. No real day upload was
  performed during development.
- Recording profiles `efficient` and `lossless`. `efficient` encodes MP3
  streams to Opus in real time at about half the MP3 bit rate (stereo 48–128,
  mono 24–64 kbit/s), copies AAC, Opus and Vorbis, and encodes FLAC to Opus.
  `lossless` copies copyable codecs and encodes other sources (e.g. PCM,
  AC-3) to FLAC instead of Opus.
- Machine-adapted encoder effort: Opus and FLAC compression levels are chosen
  from a startup benchmark and the number of running recorders, so that
  encoders plan to use at most a quarter of the CPU cores
  (`OASA_ENCODER_EFFORT=auto`, default), or fixed with `OASA_ENCODER_EFFORT=0`
  to `10`. The chosen level is shown with the station's encoding decision.
- Clips can be exported as FLAC (lossless) besides MP3 and Opus, and FLAC
  clips can be published to Archive.org.
- Experimental Go archive components can resolve indexed intervals, probe and
  index finalized segments, and export contiguous clips as MP3 or Opus.
- Experimental Go recorder and recording-profile definitions cover source copy
  and Opus music and mono speech presets. They are connected to the
  experimental Go application but are not ready for production recording.
- Experimental Go ICY tracking uses a separate connection during recording,
  persists observed track changes, and reports connection failures without
  stopping capture. Historical lookups conservatively require verified
  metadata coverage; legacy entries remain in the history. Timestamps are
  observations, not authoritative broadcast times. The experimental UI shows
  live status separately from the historical title at the playback position.
- Experimental Archive.org publishing requires an administrator's rights
  confirmation and queues completed clips or Go-attested finalized original
  segments durably. Uploads use bounded
  retries and restricted redirects; accepted uploads stay staged until the
  public metadata lists matching size and MD5. Interrupted or ambiguous
  uploads are not blindly repeated. The experimental server and interface
  expose clip publishing when configured. No live upload has been performed.
- An experimental Go HTTP API supports legacy-compatible login, private
  segment range requests, timeline lookup and queued clip export. It is
  exposed by an experimental, loopback-only Go executable.
- An embedded Hungarian interface provides station controls, UTC archive
  browsing, cross-segment playback, clip selection, downloads, expiring shares,
  metadata TXT/CSV export, disk status and explicit Archive.org publication.
  It is experimental and requires JavaScript.
- Experimental clip jobs record a checksum before atomic publication so a
  matching completed output can be recovered after interruption without
  overwriting an unrelated existing file.
- The experimental API can create validated stations for administrators; it
  does not start recording as a side effect of station creation. Administrators
  can edit settings without changing the station's archive identity; changes
  apply at the next recording start.
- Authenticated administrators can rotate credentials; changing them revokes
  their existing sessions.
- Legacy accounts require an explicit offline password rotation before they
  can authenticate to the Go service; the legacy user rows are retained.
- An experimental Telegram webhook inbox validates sender, chat, commands and
  webhook secret, and durably deduplicates accepted updates. A stateless
  HTTPS forwarding handler waits for worker acceptance, and the isolated bot
  client handles rate limits. The worker dispatches basic station, track,
  paginated archive and track queries with inline navigation, job queries and
  durable admin recording, clip and share commands.
- An experimental stateless web/API proxy authenticates separately to a TLS
  worker while user sessions and media remain on the worker. A standalone
  frontend process exposes this boundary; no provider-specific adapter is
  included.
- Experimental recording liveness: a background check compares, for every
  station that is meant to record, the time the newest segment was indexed
  against twice the segment length plus two minutes. The authenticated
  `/api/health` response and the web status line report `recording_status`
  (`idle`, `starting`, `ok`, `degraded` or `unknown`) and per-station states
  (`idle`, `waiting`, `ok`, `stale`) without stream URLs or error details.
  Transitions are logged. When `OASA_TELEGRAM_ALERT_CHATS` lists chats that
  are also in `OASA_TELEGRAM_CHATS`, one Telegram message is sent per stale
  or recovered transition; delivery failures are logged and not repeated.
  The check never starts, stops or changes recorders or recordings, and it
  cannot report downtime of the worker process itself.
- Recording profiles `auto` and `auto-compact`. Each capture attempt probes
  the source codec, bit rate, channels and sample rate. `auto` stores an
  unchanged copy when the codec can be copied (MP3, AAC, Opus, Vorbis, FLAC)
  and otherwise re-encodes to Opus at a bit rate matched to the source;
  `auto-compact` additionally re-encodes FLAC and high-rate sources to Opus
  128 kbit/s (stereo) or 64 kbit/s (mono). The probed source and the chosen
  encoding are stored and shown in the station list and `/api/stations`.
- The end of an interrupted, stopped or ended run is salvaged: a segment that
  closed after the last media checkpoint is indexed, and the readable part of a
  segment that was still being written is copied to a separate
  `salvaged-*.ext` file and indexed, without modifying the original. Salvaged
  segments are marked in the timeline, stay within 2 seconds of the last
  durable media checkpoint and are not offered as attested original segments.
- A format and interruption guide in the operator notes.
- Experimental on-request transcription of archived ranges of up to 4 hours.
  Jobs are queued durably and processed in 10-minute chunks whose text is
  committed as each chunk completes, so interrupted jobs resume after the last
  completed chunk. Transcripts are stored in SQLite and can be viewed,
  downloaded as TXT (UTC), SRT or VTT, resumed and deleted from the web UI and
  API; the bot can queue (`/transcribe`, admin) and show (`/transcript`)
  them. A local whisper.cpp executable (`OASA_WHISPER_CLI`,
  `OASA_WHISPER_MODEL`) is the default engine and keeps audio on the machine.
  An OpenAI-compatible HTTPS API (`OASA_TRANSCRIBE_API_URL`, `_KEY`,
  `_MODEL`) can be configured explicitly; it must be chosen per job, is never
  used by the bot, refuses redirects, and is not resumed automatically after
  a restart because resuming sends the audio again. No real engine or
  provider was exercised during development.
- Experimental storage guard: `/api/health` and the web status line report
  the free space, the effective minimum (`OASA_DISK_MIN_FREE`, e.g. `20GiB` or
  `10%`; default 1 GiB or 5 %, whichever is larger), the recording rate of the
  last 24 hours and the projected hours until free space reaches the minimum.
  The state is `warning` below 72 projected hours and `low` below the minimum,
  with hysteresis. One Telegram alert is sent per worsening or recovery when
  alert chats are configured. The guard never stops recording or deletes
  anything.
- Experimental per-station retention, off by default. A station opts in
  explicitly in the station form; the existing `retention_days` value alone
  never deletes anything. Deletion additionally requires
  `OASA_RETENTION_DELETE=true`; without it an hourly pass only logs, and
  `/api/retention` and the web interface preview, what would be deleted.
  Segments with an Archive.org segment job and time ranges of unfinished
  clip or transcript jobs are kept, as are index rows whose files are missing
  or outside the recordings directory. Every deletion is recorded before the
  file is removed, so an interrupted deletion is completed by the next pass.
- A stream address finder in the station form. It scans a station web page
  (audio and source tags, links, inline player settings, up to three embedded
  players and four player scripts), expands PLS/M3U playlists, recognizes HLS,
  and reads a few seconds of each candidate to report codec, bit rate,
  channels, sample rate and whether it is a live stream; streams named like
  the page title rank first. A name search queries radio-browser.info (public
  API) and rcast.net, and offers FMSTREAM and the Streaming Radio Directories
  list as links that open in the operator's own browser. The finder is
  admin-only, runs one search at a time, refuses loopback, private and other
  non-public addresses (also after redirects and DNS resolution), probes
  downloaded bytes with network access disabled in ffprobe, and stores
  nothing; a chosen address is only copied into the form. Configuration:
  `OASA_STREAM_FINDER`, `OASA_STREAM_DIRECTORIES`,
  `OASA_STREAM_FINDER_ALLOW_PRIVATE`.
- A project-local skill describes safe Go/audio development and validation.
- Experimental systemd and container examples and Hungarian operator notes
  describe migration, backup, access boundaries and current limitations.

- Titles only, without audio: a station's capture can be set to
  "metadata" (station form "Titles only, no audio", `OASA_STATIONS`
  `"capture": "metadata"`). Starting it runs only the title reader: no FFmpeg
  capture runs and no segment is written. The stream is still received,
  because titles travel inside it, but the audio is discarded as it arrives
  (Go `io.Discard` semantics, nothing reaches the disk). Titles are stored in
  the database as usual and appended to a plain-text file per station and
  UTC day, `<OASA_STORAGE>/recordings/<slug>/metadata/YYYY-MM-DD.txt`, with a
  header naming the station and the stream (without credentials or query)
  and "times are UTC". The file is written append-only by one writer per
  station, one write per line, fsynced within 10 seconds and on stop; a torn
  last line after a crash is closed before appending and files are never
  truncated. The station list shows a "Titles only" badge and where the
  titles come from; the state is `tracking`. Capacity limits count these
  stations with their measured bandwidth (there is no FFmpeg process to
  measure CPU for). Health and liveness report the title connection instead
  of "no new segment". Switching a station between modes applies at its next
  start.
- The title file format is per station: "With timestamps"
  (`2026-12-10T08:15:03Z<TAB>Artist - Title`, `-` for a time without a title)
  or "Track list only" (one `Artist - Title` per line, no blanks, no
  consecutive repeats). `GET /api/stations/{id}/metadata-log?date=YYYY-MM-DD`
  (`&format=tracklist|timestamps`, default the station's choice, `&bom=1` for
  Windows Notepad) renders a day from the database for every logged-in user,
  for audio stations too, as `<slug>-YYYY-MM-DD-<format>.txt`; Telegram gets
  `/metalog ID DATE [tracklist|timestamps]` under the downloads policy. Both
  are linked in the Archive section.
- More title sources: when the server sends no `icy-metaint`, the title
  reader reads ID3v2 tags inside MP3/ADTS streams (Triton/iHeart style; strict
  header checks, at most 256 KiB per tag, fuzz-tested), Vorbis comments of
  chained Ogg Vorbis, Opus and FLAC streams (such as Danubius Hi-Fi), and the
  timed ID3 tags and `EXT-X-DATERANGE` titles of HLS playlists. ICY
  `StreamUrl` and ID3 `WXXX` values are stored (never fetched). For an audio
  station, a stream without any title tag is given up for 15 minutes at a
  time, so it is not read twice for nothing.
- Per-station title options: artist/title order (`artist-title`,
  `title-artist` or `auto`, which reads the capitalised variant of a song sent
  in both orders) and an ignore list of up to 20 regular expressions for
  slogans and station IDs; ignored titles are stored with a flag and left out
  of track lists, the text file and the daily notes.
- Track exports accept `format=json`; every export and the timeline give
  each title its end (`end_time`, `duration_sec`) from the next change, but
  not beyond the verified metadata coverage. The windowed timeline lists the
  titles heard in each segment (`segments[].titles`, with `continued` for a
  title carried over from before the segment). Telegram `/history` shows how
  long each title played.
- Daily archive rules of a titles-only station archive the day's title file
  (with timestamps) as the day's only file, and upload it under the rule's
  settings; such an upload never includes audio.
- Retention applies to the title files of stations with retention enabled,
  and deletes them only with `OASA_RETENTION_DELETE`.

### Changed

- The transcript queue limit of 20 jobs now counts manual requests only
  (automatic jobs have their own limit of 100). A request for the same range,
  engine, model and language as an existing, not failed job returns that
  job. Transcript downloads also offer `text` (no timestamps) and `json`.
  The Docker images and install.sh build with the `sqlite_fts5` tag.
- Title change handling: every change is stored with its observation time;
  an identical consecutive title is not stored again, also not after a
  reconnect while it is still playing (the new connection carries it, so the
  current title stays known); A→B→A within 3 seconds is stored but marked as
  flapping; an empty or punctuation-only title is stored as an explicit "no
  title" entry that ends the previous track (exports print `-` or leave it
  out, never a blank line); the same song again within 5 seconds in another
  case or order is kept once, preferring the proper-case version. Titles of
  the connect burst are back-dated by the burst length when `icy-br` is
  known, and otherwise marked `late`. Text is kept as UTF-8 when valid and
  read as Windows-1252/Latin-1 otherwise, control characters (NUL padding
  included) are removed, line breaks become spaces, and titles are capped at
  1,000 bytes. ICY parsing keeps apostrophes and semicolons in titles and
  never stores the raw metadata block. Metadata disconnects and errors are
  logged at most once a minute per station, without addresses.
- `current_track` is `null` whenever the title is unknown, in every endpoint.
- The track CSV export gains the columns `end_time`, `duration_sec` and
  `flags`; the TXT export prints `-` for a time without a title and leaves
  ignored titles out.
- The programme guide's HLS reader stores titles only while the station's
  own title reader is neither connected nor connecting, so one station never
  has two title writers.

- The observed-tracks table column "Programme" is now called "Title"; in the
  programme guide an item is a programme ("adás" in Hungarian).
- The second Telegram navigation row of `/now`, `/history` and `/archives`
  also has a Programmes button.
- The worker's background error channel is sized from the list of workers,
  so adding a worker can no longer block shutdown.
- The Telegram navigation row of `/now`, `/history` and `/archives` gains a
  second row with a Daily archive button; inline keyboards may have up to 10
  rows. Daily archive downloads send `Cache-Control: private, no-store`.

- The Archive segment table is collapsed under "Segment list"; the visual
  timeline replaces it for navigation.
- Opus clips default to 96 kbit/s (MP3 stays 192 kbit/s) when no bit rate
  is given; the API no longer accepts a bit rate for FLAC clips. Downloads
  send explicit audio content types; clips in the original format can be
  published to Archive.org with their own file extension. A failed clip
  shows a specific reason when the recordings cannot be kept unchanged.
- Track list TXT downloads and Telegram `/history` and `/archives` show
  readable station-time and UTC stamps instead of raw RFC3339; the track list
  CSV gains `local_time` and `time_zone` columns at the end. Labels in the web
  interface no longer say "(UTC)" for time fields; a note and a hint under
  each field name the zone instead. The Telegram `/help` text is now built
  from one translated line per command.
- Database changes in this release: `go_station_options` gains the columns
  `timezone`, `location`, `country`, `latitude` and `longitude`, added at
  startup to existing databases (no data is changed). Older binaries ignore
  them, so a downgrade keeps working but loses the zones and locations, and
  older binaries refuse an `OASA_STATIONS` value with `timezone` or
  `location`.
  New and existing databases also get the `go_export_options` table (per-clip
  channels, sample rate and source extension; a clip without a row keeps
  the old behaviour), and new clips may store `format` `copy` and an empty
  `bitrate` in `export_jobs`. An older binary ignores the table and renders
  pending MP3/Opus/FLAC clips with its defaults, but fails pending `copy`
  clips ("invalid stored export destination"); no data is lost.
  The Telegram inbox gains the column `go_telegram_inbox.buttons` (added at
  startup) and the tables `go_telegram_documents` (queued files) and
  `go_telegram_files` (a cache of Telegram file IDs); the server schema gains
  `go_daily_share_tokens` (share links of daily files). Existing rows are not
  changed. An older binary ignores them; replies it finds still sending files
  (status `attaching`) stay unfinished, and daily share links stop working
  there until the newer version runs again.
  The programme guide adds the tables `go_epg_sources`, `go_epg_programmes`
  and `go_epg_observations` (created at startup; no existing table or row is
  changed) and the folder `<OASA_STORAGE>/epg` for XMLTV files. An older
  binary ignores them, so a downgrade keeps working without the guide; the
  stored programmes come back with the newer version. Deleting a station
  deletes its sources, programmes and observations too.
  Titles-only stations and the title change rules add the columns
  `go_station_options.capture`, `metadata_log`, `title_order` and
  `title_ignore`, `metadata_logs.no_title`, `flap`, `late`, `ignored`,
  `stream_url` and `source`, and `go_metadata_coverage.carried_id`, added at
  startup to existing databases with defaults that keep old rows as they
  were (`metadata.At` and the history return the same text for them). An
  older binary ignores the columns: it records audio for a titles-only
  station again, shows "no title" entries as empty titles and no longer
  knows a title that a reconnect carried over; nothing is lost.

- Database changes in this release: new databases and existing ones (on
  their next start) get the `go_station_options` table (per-station options,
  for now the custom User-Agent). No existing records are changed; a station
  without a row keeps the defaults. An older binary ignores the table, so a
  downgrade keeps working but records with the default User-Agents again.
  Transcription-plus adds the columns `origin`, `model`, `hold_until` and
  `hold_reason` to `go_transcript_jobs`, and the tables
  `go_transcript_line_confidence`, `go_transcribe_auto`, `go_ai_neuron_usage`,
  `go_search_docs`, `go_search_state` and a full-text table (`go_search_fts5`
  or `go_search_fts4`), all created at startup. An older binary ignores them:
  automatic jobs waiting with engine `auto` then fail with "The engine is not
  configured", and held jobs run without waiting for their hold; transcripts
  are kept.
  Summaries and translations add the tables `go_llm_results`,
  `go_llm_translation_cache`, `go_llm_jobs` and `go_llm_auto`, and allow the
  kind `llm` in the search index; an index created before this is dropped and
  rebuilt from its sources at the next start. An older binary ignores the new
  tables (results stay in `data.db`); its search may still list the
  summaries and translations indexed before the downgrade, without a label.

- The frontend and its Telegram relay accept plain HTTP to the worker only
  on a loopback address (same host or container); otherwise HTTPS as before.
- Telegram bot ID lists and secrets are validated with the other settings,
  so a bad combination is refused when saved instead of at startup.
- Copying the stream unchanged is presented as the default: it is the first
  profile in the web interface, labelled bit-identical, and the station form's
  "Copy original" mode says so. New stations already copied by default.
- Opus encodes use `-application audio` and an explicit compression level
  (10 unless the encoder effort lowers it).
- English is now the default language of the web interface, API messages,
  Telegram bot and operator alerts. Hungarian remains available:
  `OASA_LANGUAGE=hu` makes it the default, and the web interface has a
  per-browser language switch. The README and operator guide are in English,
  with the Hungarian versions kept as `README.hu.md` and
  `docs/experimental-go.hu.md`. API error messages are always English; stored
  messages written by earlier versions keep their original language.
- Recovery skips run-manifest entries whose files retention deleted instead
  of reporting them as missing.
- Fixed Opus profiles no longer exceed a known source bit rate.
- FFmpeg hands every packet to the operating system immediately, and Ogg pages
  close every 0.5 seconds, so a killed recorder leaves a readable partial
  segment. Closed segments are synced to disk before they are indexed, and
  SQLite runs with `synchronous=FULL`.
- New legacy AAC transcoding segments use ADTS (`.aac`) instead of MP4
  (`.m4a`), whose partially written files cannot be read. Existing `.m4a`
  segments remain readable.

### Fixed

- Workers AI Neuron budget: refunds and corrections of a reservation now go
  to the UTC day it was booked on. A transcription chunk or language model
  call reserved before 00:00 UTC and refunded or settled after it used to
  credit the new day, which let that day's use exceed the daily budget.
- Deleting a transcript now also deletes the summaries made from it (its
  own, the day's and overlapping programmes'), the translations of those
  summaries, and their search entries, at once and even when no language
  model is configured any more. Translations of removed summaries are also
  cleaned up by the always-running search index worker.
- `OASA_LLM_LOCAL_URL` no longer accepts link-local addresses
  (169.254.0.0/16, fe80::/10, e.g. the cloud metadata service), the AWS
  IPv6 metadata address or `.internal` names.
- The automatic day summary waits until automatic transcription has planned
  past the day's end (at most six hours after the day), is made again when a
  transcript of the day is finished after it, and no longer treats a summary
  made by hand during the day as done.
- Day SRT and WebVTT downloads (transcripts and translations) use positions
  in the daily archive file, which leaves out unrecorded time; cue times
  used to count wall-clock time from 00:00 UTC and drifted by every gap.
- SRT and WebVTT cues no longer contain blank lines (a translation could
  contain one), which ended the cue early.
- A long (map-reduce) summary or question held by the Workers AI budget or
  a rate limit keeps its finished parts and resumes after them, and a run
  held by Workers AI falls back to the next provider in
  `OASA_LLM_PROVIDERS` (for example `local`) before the job is held.
- The FTS4 search fallback ranks the newest 2000 matches instead of the
  oldest documents.
- Search hits of day and programme summaries no longer offer a 12-hour
  clip, and a redone summary no longer shows up twice.
- The day material sent to the language model no longer counts blank and
  no-title metadata rows as played tracks.
- Telegram `/search TEXT ID`: a trailing number is read as a station ID only
  when that station exists; `/search "Apollo 11"` keeps the number in the
  text, and an empty station result says how.

- Recording no longer fails on servers that send a burst of buffered audio
  when a listener connects (most Icecast servers, e.g. SomaFM). The first
  progress reports arrived mid-burst, so the media clock ran ahead of the
  anchor and every capture attempt was rejected as diverged. Each run now
  settles first: while the media runs ahead, the anchor moves to the live
  edge, and segments are indexed only once progress is stable (three calm
  reports or 30 seconds). Media falling behind real time is still rejected.
- The ICY title connection sends its own User-Agent; some servers (e.g.
  SomaFM) close connections that identify as Go's default HTTP client, so no
  titles were recorded from them.
- FLAC segments are indexed with their measured duration. FFmpeg's segment
  muxer writes no duration into FLAC segments, or the whole run's length into
  the last one, so recordings of FLAC streams were rejected by the indexer or
  would have been indexed with a wrong length.
- The last segment of every stopped or ended recording run was not indexed
  because it closed after the last media checkpoint.

- Startup validates optional integrations before starting any recorder, and
  `/start` opens bot help rather than triggering a recording.
- Clip output is probed for codec and duration before it is fingerprinted and
  published.
- Telegram checks current authorization again before delivering a queued reply.
- A historical title can continue across adjacent recorded segments without
  crossing a gap or an unverified metadata interval.
- Recovery does not guess whether an unindexed legacy recording is finalized
  or infer its timeline from a filename.
