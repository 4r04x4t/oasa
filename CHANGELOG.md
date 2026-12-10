# Changelog

The format is based on [Keep a Changelog](https://keepachangelog.com/en/1.1.0/).

## Unreleased

### Added

- Uploads and Archive.org dashboard (`GET /api/uploads/overview`): per
  station where (Archive.org, S3, FTP or local only) and how often (daily
  after the grace delay, hourly, clips) it uploads, with format, item
  prefix, metadata and index uploads, deletion policy, last and next upload
  and failures, and an Edit button for the daily rule; the Archive.org
  queue (waiting, uploading, waiting for verification, unverified, failed),
  the next allowed upload and why, today's files against the cap, bytes
  sent today and in 30 days per destination, recent items with links, and
  failures with Retry and Skip (`POST /api/uploads/jobs/ID/retry|skip`;
  skipping never deletes local data). Admins also see whether the keys are
  set, the last `check_limit` result and the destinations, and can pause and
  resume Archive.org uploads (`POST /api/archiveorg/pause`).
- Station list: a badge such as "S3 + Archive.org · hourly" and a "Copy
  stream URL" button on every station and extra stream (falls back to a
  selected read-only field without the clipboard API).
- Daily rules can upload every finished clip of the station to the monthly
  public item `PREFIX-clips-YYYYMM` (`upload_clips`, also in
  `OASA_STATIONS` and the configuration export).
- Telegram: `/uploads` and `/stream ID` for allowed users; `/ia`,
  `/ia_station ID`, `/ia_set ID KEY VALUE` (upload, period, format, prefix,
  destinations, indexes, clips; deletion options only in the web
  interface), `/ia_confirm_rights ID` with an "I confirm" button valid for
  5 minutes for the same admin, `/ia_pause`, `/ia_resume`, `/ia_retry JOB`,
  `/ia_skip JOB`, `/apply` and, with the new sensitive setting
  `OASA_TELEGRAM_ALLOW_SECRETS` (off by default), `/ia_keys ACCESS SECRET`
  in a private chat: the bot deletes the message first and never repeats
  the keys.
- Archive management: rename clips (title, download name), daily archive
  titles (also on Archive.org) and stations (name, identifier and folder);
  delete clips, days (optionally their Archive.org files,
  `OASA_ARCHIVE_REMOTE_DELETE`), time ranges and whole stations with the
  current password, crash-safe and respecting retention protections; move a
  time range to another station or to the offload storage; preview before
  every change; resumable jobs with Retry/Cancel. Moves, renames and
  deletions also cover the titles-only TXT logs, the per-day metadata files
  and the station index, which are rebuilt afterwards.
- `oasa move-storage NEWDIR` and `oasa delete-old-storage OLDDIR`: offline,
  verified move of the data directory; the old copy is kept, and refuses to
  start, until deleted explicitly.
- Audit log of management actions and automatic deletions (web, Telegram,
  CLI, system), shown to admins (`GET /api/audit`, Archive management →
  Audit log).
- Telegram (admins, `OASA_TELEGRAM_MANAGE`): `/delete_clip`, `/delete_day`,
  `/delete_range` with `/confirm` or the Confirm button, `/cancel_op`,
  `/ops`.
- Database backups: scheduled, on request (web, Telegram `/backup`) and at
  shutdown; an online SQLite snapshot (`VACUUM INTO`), compressed and
  encrypted (`OASA_BACKUP_KEY`), uploaded to an S3 or FTP destination; the
  newest `OASA_BACKUP_KEEP` copies are kept, unchanged databases are not
  uploaded again.
- Automatic restore at startup: with `OASA_RESTORE_FROM`, a worker without a
  database restores the newest backup before starting; an existing database
  is never replaced, and a failed restore stops the start instead of
  creating an empty database. `OASA_RESTORE_FROM=s3:config` imports only the
  configuration stored next to each backup.
- Segment offload (`OASA_OFFLOAD_DESTINATION`): every finalized segment is
  copied to the destination right after indexing and verified; local copies
  can be deleted after `OASA_OFFLOAD_LOCAL_KEEP` (`OASA_OFFLOAD_DELETE_LOCAL`,
  protected). Remote-only segments stay on the timeline and are downloaded on
  demand for playback, clips, daily archives, transcripts and Archive.org
  uploads; after a restore, later segments are re-indexed from the
  destination.
- Status in Stations → Backups and offload, `/api/health`, Telegram
  `/backups` and alerts.
- Configuration export and import: `GET /api/config/export` (with secrets
  only on request and with the current password), `POST /api/config/import`
  with a dry-run preview, Settings → Export and import the configuration,
  the Telegram command `/config` (admins, private chat) and the offline
  commands `oasa config export [--include-secrets]` and
  `oasa config import FILE [--dry-run]`. Imports create and update stations,
  rules and settings and never delete anything.

- Archive indexes (`OASA_ARCHIVE_INDEXES`, on by default): next to every
  archived day, and for titles-only days, OASA writes `<base>-tracks.json`
  (every title change with UTC start and end, position in the day file, raw
  text, artist, title, URL, source and the flapping flag), a CUE sheet
  `<base>.cue` (TITLE and PERFORMER per title, gaps as comments), and, when
  the programme guide knows programmes of the day, `<base>-programmes.json`
  and the XMLTV file `<base>-guide.xmltv`. They go into the day's item or
  destination prefix through the same paced queue; for days kept up to date
  a changed file is added as a revision only when its content changed.
- FLAC day files get Vorbis comments and MP3 day files ID3v2.4 tags
  (station, date, location, source address without credentials, "Recorded
  by OASA"), written with FFmpeg stream copy into a temporary file, checked
  and renamed before the file is fingerprinted; clips in FLAC or MP3 get the
  same tags. ADTS AAC and Ogg files are not tagged, and the notes say so.
- A station archive index (`index.json`, `index.csv` and a static
  `index.html` without scripts) lists every day, clip and titles-only day
  with its local status, Archive.org item, S3/FTP keys, duration, coverage,
  gaps, format, size and MD5. It is rebuilt at most every 10 minutes into
  `<exports>/index/<slug>/`, served to logged-in users at
  `/api/stations/{id}/index.{json,csv,html}` (linked under the daily archive
  form), and uploaded at most once per UTC day when it changed: to
  `index/<slug>/` on S3/FTP and into the public Archive.org item
  `<item_prefix>-index`. A global `index/index.json` of all stations goes to
  S3/FTP only. The daily rule option `upload_indexes` (on by default) turns
  the uploads of metadata files and indexes off.

- Daily archive: uploaded days can keep their Archive.org title and
  description up to date (new titles, transcripts, station name), detected
  by hash and rate limited (`OASA_ARCHIVE_METADATA_LIMIT`,
  `OASA_ARCHIVE_UPDATE_DAYS`), with a Refresh action and the `/refresh` bot
  command.
- Daily archive: later additions to the day item: transcripts finished later
  (text and subtitles) and audio recovered after the upload as extra files,
  through the same upload verification.
- Daily archive: optional hourly uploads (`period: hour`,
  `OASA_ARCHIVE_HOUR_GRACE`); each finished hour goes into the day item, notes
  and the final description at day end; per-part delete-after-verify.
- Archive.org pacing: one queue for every upload with `check_limit` before
  each PUT, backoff on 503 SlowDown and 429, a pause on rejected keys, a
  minimum interval, spacing per item and a daily file cap
  (`OASA_ARCHIVE_MIN_INTERVAL`, `OASA_ARCHIVE_ITEM_SPACING`,
  `OASA_ARCHIVE_DAILY_FILE_CAP`), one derive per item, a size hint and a
  User-Agent; the queue state shows the next allowed time and the reason.
- Archive.org duplicates: files already on Archive.org with the same MD5 are
  adopted without uploading, a different file under the same name is never
  overwritten (conflict, upload as revision or skip), foreign items are not
  written to, days already uploaded elsewhere from the same stream are
  skipped (`oasa-*` metadata and a best-effort search; `skip_partial`), and
  clips inside a verified day are refused locally.
- Telegram: `/day ID DATE` also shows hourly progress, files by their latest
  revision and the Archive.org description state.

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
- Private copies to S3-compatible storage (AWS S3, Cloudflare R2,
  DigitalOcean Spaces, Backblaze B2, MinIO, Google Cloud Storage
  interoperability) and FTP/FTPS servers, next to or instead of Archive.org:
  per daily archive rule, for clips (copy or move) and for finalized
  segments. Standard-library SigV4 signing with multipart uploads for large
  days, explicit TLS for FTP (plain FTP with a warning), verification by
  checksum, size or download, a durable retrying queue, connection tests that
  warn about public buckets, and Telegram `/send JOB s3|ftp`. New settings
  `OASA_S3_*`, `OASA_FTP_*` and `OASA_DESTINATION_KBPS` in the "Storage
  destinations" group; `OASA_STATIONS` archive rules accept `destinations`.
- Remote copies can be restored or deleted from the web interface; deleting
  needs the current password and an extra confirmation for the last copy.

### Changed

- The retention freed-space total no longer counts files moved to another
  station. Retention, the daily archive's recording deletion, private-copy
  remote deletions, programme source deletions and backup pruning are now
  written to the audit log.
- The station identifier can only be changed with Rename (it was already
  read-only in the station form).
- Retention and the daily archive's recording deletion keep the offloaded
  copies unless `OASA_OFFLOAD_DELETE_REMOTE` is enabled; every deletion is
  logged with its reason (`retention` or `daily`).
- `OASA_STATIONS` accepts `retention` (`{"days":30,"enabled":true}`),
  `parent` and `stream_label` (extra streams), the profile `legacy`, and in
  `archive` the fields `disabled`, `upload_indexes` and
  `rights_confirmed_at`, so a configuration export can be pasted as it is.
- Turning on deletion options of a daily archive rule, or switching it to
  hourly uploads while recordings are deleted, needs the current password.
- Retrying a day no longer uploads already verified files again.
- Archive.org: a 503 or 429 answer no longer makes an upload "uncertain"; it
  waits and is tried again with a growing interval. Verification of staged
  files backs off from 1 minute to hourly and gives up after 24 hours.
  Uploads to an existing item no longer resend the item metadata headers.

- Daily archive deletion options (day files, recordings) also work with
  private destinations and wait until every selected destination has
  verified its copy; turning a deletion option on now needs the current
  password. A copy verified by size only never allows deletion.
- Retention keeps segments whose copy to a destination is not yet verified.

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
  Private copies add the table `go_destination_uploads` (created at startup)
  and the column `go_daily_archive_rules.destinations` (added at startup;
  existing rules keep working with no destinations). An older binary ignores
  both: it neither uploads nor deletes copies, and a day waiting for a copy
  is not finished there; the newer version continues the queue.
  Archive.org updates add the tables `go_daily_archive_parts`,
  `go_daily_archive_metadata`, `go_archive_metadata_writes`,
  `go_archive_puts` and `go_archive_queue_state`, the rule columns `period`,
  `update_metadata`, `late_transcripts`, `late_audio` and `skip_partial`,
  the day columns `late_until`, `update_error` and `overlaps`, the daily
  file columns `part`, `revision`, `metadata_sha256`, `duplicate_of`,
  `duplicate_md5`, `derive`, `attempts`, `next_attempt_at`, `next_check_at`
  and `staged_at`, and `attempts`, `next_attempt_at`, `next_check_at`,
  `staged_at` and `duplicate_of` on `go_archive_jobs` and
  `go_archive_segment_jobs` (all added at startup with defaults that keep
  existing rules publishing nothing new). Daily file rows that share a name
  are numbered as revisions 1, 2, … once, and a unique index on
  (station, day, filename, revision) is created; no row is deleted. An older
  binary ignores the new tables and columns, but it re-uploads every
  revision row it finds pending, sees hourly and updating days as unknown
  states, and may delete recordings of a verified day with its older rule.
  Archive indexes add the tables `go_archive_indexes` and
  `go_archive_index_files` (created at startup) and the rule column
  `go_daily_archive_rules.upload_indexes` (added at startup, default on).
  Day file rows of the new kind `meta` hold the per-day metadata files, and
  the MD5 of day files that were never uploaded to Archive.org is filled in
  the background. An older binary ignores the new tables and column and
  does not upload index files; it lists `meta` rows as unknown day files
  and uploads pending ones with the day. Days archived before the upgrade
  get no metadata files afterwards.
  New and existing databases also get the tables `go_backups`,
  `go_segment_offloads`, `go_offload_remote_deletions` and
  `go_offload_meta`, and `go_retention_deletions` gains the columns `reason`
  and `op_id`; no existing row changes. An older binary ignores them: it
  neither backs up nor offloads, and it cannot play, export or archive
  segments whose local copy offload removed (they stay listed but their
  files are missing), so turn `OASA_OFFLOAD_DELETE_LOCAL` off and download
  them back before a downgrade.
  Archive management adds the tables `go_manage_ops` (jobs),
  `go_station_maintenance` and `go_audit_log` (created at startup) and the
  column `go_daily_archive_days.title_override` (added at startup, empty);
  clips, days and daily files gain the statuses `deleting`, `deleted`,
  `removing`, `remote_deleting` and `remote_deleted`, and
  `go_retention_deletions.reason` the values `manual` and `moved`. No
  existing row is changed. An older binary ignores the tables: it lists
  deleted clips again (their files are gone), shows the new statuses as
  unknown, ignores title overrides, does not run unfinished jobs, and
  starts stations left in maintenance; finish or cancel running jobs before a
  downgrade.
  The uploads dashboard adds the table `go_telegram_rights_requests`
  (created at startup) and the columns `go_archive_puts.size_bytes` and
  `go_daily_archive_rules.upload_clips` (added at startup, 0); the Telegram
  inbox gains `go_telegram_inbox.delete_message_id`. No existing row is
  changed. An older binary ignores them: it does not upload clips
  automatically, and it treats a manual Archive.org pause like a pause after
  rejected keys, which ends when the keys change.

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

### Fixed

- A track export (`/api/timeshift/tracks/export`) without a `date` returns
  every title again instead of an empty list. The open end of the range (year
  9999) overflowed when converted to a timestamp and matched nothing.
- Deleting a day's recordings after verification no longer deletes
  recordings recovered after the day was rendered, which were not part of
  the upload.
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
