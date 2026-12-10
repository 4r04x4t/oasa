# Changelog

The format is based on [Keep a Changelog](https://keepachangelog.com/en/1.1.0/).

## Unreleased

### Added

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

- The timeline API (`GET /api/timeshift/timeline`) lists recorded files the
  recorder gave up indexing (`unindexable`: time, file, reason, attempts), and
  the segment table shows them, so audio that exists on disk but cannot be
  played is not silently missing.
- An extra stream's folder name (slug) can be chosen when it is added
  (`slug` in `POST /api/stations/{id}/streams`, "Extra stream folder name" in
  the station form); it must be unique and use letters, digits, `-` and `_`.
  Without one it is derived as before (`<station>-<label>`).

### Changed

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
  New and existing databases also get the `go_unindexable_segments` table
  (recorded files that failed to index, with the reason and the attempt
  count), and `segments.status` may be `duplicate` for a segment wholly
  covered by a better one. An older binary ignores the table and treats
  duplicates as not completed: it hides them as this version does, but its
  retention does not delete their files.

- Database changes in this release: new databases and existing ones (on
  their next start) get the `go_station_options` table (per-station options,
  for now the custom User-Agent). No existing records are changed; a station
  without a row keeps the defaults. An older binary ignores the table, so a
  downgrade keeps working but records with the default User-Agents again.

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

- The media-clock check adapts to how the source delivers audio. Instead of a
  fixed ±1.5 s, the tolerance is 1.5 s plus twice the source's observed
  delivery granularity beyond the 0.5 s progress period (at most 30 s), and a
  report whose media time has not advanced (the source is between two
  deliveries) is not checked. Continuous Icecast MP3/AAC keeps 1.5 s; live
  HLS with 6 s segments gets about 12.5 s, Ogg FLAC about 2.5–3.5 s. Lost
  audio without catch-up beyond the tolerance and sources slower than real
  time are still detected (tested on recorded progress traces of real HLS and
  Ogg FLAC streams with 35 s, 20 s and, for Ogg FLAC, 5 s of lost audio). For
  HLS, a loss within the tolerance (one 6 s segment) is not detected by this
  check; a segment FFmpeg skips leaves a gap in the timestamps, not a shift
  (see the operator guide).
- FLAC sources are no longer copied frame by frame but decoded and encoded
  again with FLAC by every profile that would copy them (`copy`, `auto`,
  `lossless`): lossless (the decoded samples are bit-identical to the
  source's), with continuous timestamps, for well under 1 % of one CPU core.
  The station's "Source" row shows `flac (lossless re-encode of flac for
  continuous timestamps), level N`. See the operator guide for the
  measurements.
- For FLAC and ADTS AAC segments, whose length is measured from their packets,
  the measured length now takes precedence over the segment manifest: a file
  holding less audio than its manifest span is no longer stretched over it,
  and the first segment of a run is aligned to the end of its span (the
  manifest starts it at 0 even when the first packet is later). Packet
  lengths are summed instead of taking the span of packet timestamps.
- Recorded segments carry no tags from the source any more: the recorder's
  connection asks for no inline ICY titles (`-icy 0`) and source metadata is
  not copied (`-map_metadata -1`), so a title from connect time no longer
  appears in every segment's tags.
- Startup recovery indexes only what is missing (segments a run left
  unindexed); segments already finalized and unchanged are not probed again
  at every start.
- SQLite transactions start as `IMMEDIATE` (`_txlock=immediate`), so a
  transaction that reads and then writes waits for the busy timeout instead of
  failing with "database is locked".

### Fixed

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
- Live HLS and Ogg FLAC sources no longer reconnect every few segments with
  "media clock diverged" (live test: about 30 reconnects in 20 minutes per
  HLS stream, 17 for Ogg FLAC, less than half of the time indexed).
- A connect burst spread over more than three progress reports no longer
  settles mid-burst and fails 4 s after the start (Danubius MP3: a 25 s burst
  over about 4 s).
- Recordings of chained Ogg FLAC streams (a new chain at every title change)
  had timestamps that jumped backwards at every chain boundary and no total
  sample count, so most segments failed to index or salvage ("manifest
  duration differs from probe"). Already recorded files of this kind are now
  indexed with their measured length.
- The final indexing of a stopped or ended run retries for about 15 s while
  the database is locked; before, one "database is locked" error left the
  last segment out of the timeline until the next start.
- A segment that cannot be indexed is retried with exponential backoff (1 s
  up to 1 minute) instead of every second, which starved the recorder's
  progress handling, and after 6 attempts recorded as unindexable. Only
  failures that concern the file count: a missing or broken ffprobe (for
  example during an FFmpeg library upgrade), a crash, a timeout or a system
  error such as "Resource temporarily unavailable" is only retried, so a good
  segment is indexed once ffprobe works again instead of being given up.
- When a reconnect's connect burst replays audio the previous run recorded, a
  segment that another covers except for at most 0.5 s is marked as a
  duplicate (when both cover each other, the finalized, then the longer one is
  kept), and the timeline's `total_duration_sec` counts overlapping time once.
  A partial overlap, however large, keeps both segments, so audio that only
  one of them holds is not hidden.
- The first segment of a copied Ogg FLAC run no longer claims more audio than
  it holds (it was placed up to 6 s too early).
- Ogg FLAC recordings are timed by their sample count. At every chain
  boundary (title change) FFmpeg lost 93 ms of media time while still writing
  every sample, so the media clock fell behind the audio by about 4 s an hour:
  segments were placed early and overlapped, and long runs still ended with
  "media clock diverged". The segment list of a 349 s real capture now ends
  where its audio ends (349.32 s instead of 349.04 s), with identical samples.
- A stopped station no longer shows its last capture error as
  `recorder_error`.
