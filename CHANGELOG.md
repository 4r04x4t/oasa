# Changelog

The format is based on [Keep a Changelog](https://keepachangelog.com/en/1.1.0/).

## Unreleased

### Added

- `oasa backup DIR`, a daily database backup timer, and the previous program
  kept at upgrades for going back.
- `/healthz` for an outside monitor, `oasa version`, and the running commit in
  `/api/health` and the journal.
- Container images build with a supported Go release (1.27), and CI checks for
  known vulnerabilities and shell-script mistakes.
- The service runs with a much tighter systemd sandbox.
- Ten more languages for the web interface, the Telegram bot and the alerts:
  Czech, French, German, Italian, Polish, Romanian, Russian, Slovak, Spanish and
  Ukrainian (`OASA_LANGUAGE`, `install.sh --language`, or the list on the page).
- Own sound settings for every source of a station: besides the format and a
  typed bit rate, the bit rate type, mono or stereo, the sample rate and the
  encoder's effort, for Opus, MP3, AAC and FLAC. The panel says how much space
  they need. "Save and use now" starts the recording again with them, also with
  `POST /api/stations/{id}/restart`.
- 22 more settings for values that were fixed in the program; the defaults keep
  the earlier behaviour (ranges and details in the operator guide):
  - logins and access: `OASA_SESSION_HOURS`, `OASA_SHARE_LINK_HOURS`,
    `OASA_TRUSTED_PROXIES`;
  - recording and clips: `OASA_DEFAULT_SEGMENT_MINUTES`,
    `OASA_DEFAULT_RETENTION_DAYS`, `OASA_CLIP_FORMAT`, `OASA_TITLE_TRACKING`,
    `OASA_STALL_TIMEOUT`;
  - alerts and Telegram: `OASA_TELEGRAM_ALERTS`, `OASA_TELEGRAM_ADMIN_ONLY`,
    `OASA_RECORDING_ALERT_GRACE`, `OASA_DISK_WARNING_HOURS`,
    `OASA_OFFLOAD_BACKLOG_ALERT`;
  - storage and Archive.org: `OASA_OFFLOAD_CACHE_KEEP`,
    `OASA_ARCHIVE_SUBJECTS`, `OASA_ARCHIVE_EXTRA_METADATA`,
    `OASA_ARCHIVE_VERIFY_DEADLINE`;
  - programme guide, transcripts and local language models:
    `OASA_EPG_CLIP_PADDING`, `OASA_EPG_RETRY_MAX`, `OASA_TRANSCRIBE_LANGUAGES`,
    `OASA_LLM_LOCAL_CONTEXT`, `OASA_LLM_LOCAL_TIMEOUT`.
- A search on the settings page over all groups, with buttons for what is saved
  here, comes from the environment or is not saved yet, and an address for every
  setting (`#setup-OASA_KEY`).
- The browser remembers the colours (automatic, light or dark), the player's
  speed and its volume, and times can also be shown and typed in the time zone
  of this device.
- `GET /api/settings` says for each setting its range, its value without the
  saved one (`fallback`) and whether it waits for Apply (`pending`). A refused
  `POST /api/settings` lists every refused value in `errors`.
- The upload status is in view on every page, with the percentage of the file
  that is being sent to Archive.org.
- A part chosen on the timeline, or a recorded file, can be uploaded to
  Archive.org in one step and in a chosen format.
- Bars that show what every station recorded today (`GET /api/coverage`).
- FLAC (lossless) as a recording format of the station settings, 16-bit when the
  stream is lossy.
- `install.sh --env-file FILE` option to supply a pre-written `oasa.env`
  configuration (validated for loopback `OASA_LISTEN`) instead of generating a
  random administrator, plus a reverse-proxy hint on completion.
- Operator documentation in `docs/experimental-go.md` and
  `docs/experimental-go.hu.md` covering credential inspection, `--env-file`,
  Cloudflare dashboard API/R2 tokens, a Caddy HTTPS snippet, and daily TXT
  tracklist locations, plus `docs/vps-verification-2026-12-16.md`.

### Changed

- The web interface has pages (Stations, Listen, Uploads, Search, Settings)
  instead of one long page, short station rows with **Record** and **Stop**, one
  panel with a tab for every source of a station, settings in groups with a
  count of unsaved changes, and a layout for phones. The recording profiles are
  under "Save recordings as: Automatic".
- The settings page shows the allowed range and the default at every setting,
  has fields that fit the value (switches, lists of choices, larger fields for
  JSON), and folds settings for tuning that nobody changed under "More options".
  A refused value is shown at its setting with the reason. On a phone the groups
  are in a list field. The data and storage caps are edited only in the form of
  the Data and storage panel.
- "Use default" and "Use environment" on the settings page only fill in the
  value; like every other change it takes effect after **Save settings**.
  Before, they removed the saved value at once and also saved every other typed
  change.
- Changing `OASA_LOGIN_RATE` needs the current password, because it also limits
  guesses of that password.
- One account holds at most 20 logins to the web interface at a time; a new one
  ends the oldest. Before, one account could fill all 1000 places and lock out
  everyone else.
- An imported configuration skips and lists settings that the server locks to
  its environment instead of being refused as a whole.
- `OASA_LISTEN` refuses port 0, which chose an unknown port at every start.
- `POST /api/exports/slice` may leave out `format`, and a share request may leave
  out `ttl_seconds`; both then use the settings. The help of the bot no longer
  promises MP3 for `/clip`; `/clip_mp3` always makes MP3.
- A profile can be changed while the station records; like the other recording
  settings it is used from the next start.
- The gate also runs staticcheck (bug and unused-code checks) and tests every
  package except `internal/server` and the installer for data races, not only
  the recorder, metadata and Telegram packages.

### Fixed

- A backup that was already stored and verified is no longer recorded as failed
  when the program stops while old backups are being removed.
- Titles read while the database takes no writes are kept and stored later,
  also when the recording's connection ends meanwhile.
- A recovery of older recordings that fails is retried while the station runs,
  and a new recording no longer waits for it.
- A busy database no longer marks a clip, a day file, a transcript or a
  language-model job as failed for good; OASA waits longer for the database.
- A crash in background work (a title reader, a recorder, a job, the stream
  finder) is logged and no longer ends every recording.
- An S3 transfer that stands still ends instead of blocking for ever.
- The progress of a running recording is written about once a second, not twice.
- A recording no longer ends with "media clock diverged" when the machine or
  the network pauses for a few seconds and the audio arrives late: it now has 10
  seconds to catch up. Audio that was really lost still ends the run and never
  gets a wrong time.
- Typed settings, ticked "clear" boxes and error messages no longer get lost
  when the settings page refreshes itself or another setting is saved, and a
  click right after typing a wrong value is no longer lost.
- Logging out removes the settings, typed secrets and passwords from the page,
  so the next user of the tab cannot see them.
- The save bar of the settings page shows one state at a time, on every group,
  and rows are no longer wider than the window at some sizes. Another group
  starts at its first line, and the keyboard focus stays in place after saving.
- "Apply" is offered only while a saved value differs from the one in use, so
  setting a value back no longer asks for a restart.
- Behind a reverse proxy, a stranger's failed logins no longer keep everyone from
  logging in when `OASA_TRUSTED_PROXIES` names the proxy.
- Restarting with Apply no longer forgets failed password attempts, which
  allowed more guesses than `OASA_LOGIN_RATE`.
- `NaN` is refused as the value of a number setting. As the Workers AI budget it
  switched the daily limit off.
- A request that both sets and resets the same setting is refused; before, it
  stored an empty value without a check or the password.
- Two saves of settings at the same time can no longer combine into a
  configuration that startup refuses.
- A second or newer OASA started on a data directory in use no longer changes
  the database of the running one before it ends, and a data directory that was
  moved away no longer gets a new, empty database from reading the settings.
- `oasa repair-flac` uses the FFmpeg and ffprobe saved on the settings page.
- An on/off setting saved as empty is shown with the value the program uses, and
  choices typed in capitals are shown as chosen.
- When a programme cannot be clipped because part of it was not recorded, the
  part that is offered lies within the programme, not in the time added around it.
- A page in a hidden tab no longer keeps asking the server; it refreshes when it
  is shown again.
- Deleting a station reports the real database error (for example a full disk)
  when its clips cannot be removed, instead of "The clip is not marked for
  deletion".
- The station form has one "Save recordings as" choice. Before, a chosen
  transcode format was ignored unless "Recording" was switched to "Transcode"
  as well.
- **Play** beside a segment or a title starts playback. It only filled in the
  playback start before, and **Play back** had to be pressed as well.
- Playing or clipping from the very start of a recording no longer answers "No
  audio at this time": the page asked for up to a millisecond before the audio.
- Station creation and updates in `bypass` mode now fill default legacy
  `transcode_codec` (`mp3`) and `bitrate` (`192k`) values when omitted, and
  station creation defaults omitted `retention_days` to `30`, returning
  field-specific validation errors instead of a generic message.
- `POST /api/telegram/test` now logs the underlying Telegram rejection
  description and suggests sending `/start` to the bot when Telegram rejects the
  message because the chat has not initiated contact or blocked the bot.
- Providing only one of `OASA_WORKERS_AI_ACCOUNT` or `OASA_WORKERS_AI_TOKEN`
  at startup logs a warning and disables Workers AI instead of exiting in a
  restart loop, while `/api/settings` validation still rejects incomplete pairs.
- Summary bullet points no longer lose a year, time or count at their start.
- Asking again for a day's translation after more of the day was transcribed now
  makes a new one, and the published translation file includes transcripts
  finished later.
- The published translation of a day no longer contains lines from a transcript
  that a newer transcript has replaced.
- With a language model configured, users who are not administrators see the
  daily archive and uploads sections again instead of a permanent
  "Administrator rights required" notice.
- With continuous transcription, new transcripts are translated right away
  instead of about a day and a half late.
- Telegram's limits are counted in characters, not bytes, so answers with
  Cyrillic or accented letters are no longer shortened or refused too early.
- The Hungarian question before a day is deleted from Telegram names the station
  and the day again instead of showing `%!d(string=…)`.
- Automatic transcription in speech mode no longer stops for good at a damaged
  or missing recording, and it downloads recordings that exist only at the
  offload destination.
- Speech detection for automatic transcription tries unreadable audio for an
  hour (a day when it cannot be downloaded) even when the audio is already old,
  and the station's form then says for a day which audio was left out.
- When transcription cannot keep up, all stations with automatic transcription
  share the queue instead of only the first one being served.
- Transcript parts that Workers AI never processed (refused token, no
  connection, unreadable audio) no longer use up the daily Neuron budget.
- Automatic transcripts no longer fail when Workers AI or the paid
  transcription API cannot be reached, or when Workers AI refuses the token or
  model: they use the next engine in the order, or wait with the reason and try
  again later.
- When Cloudflare reports the free daily allocation as used up, OASA waits until
  00:00 UTC or uses the next engine instead of sending the audio again every 10
  minutes.
- A transcript that is still running, waiting or failed no longer hides the
  finished older transcript of the time it has not reached.
- A binary built without FTS5 now works on a database from the Docker image or
  `install.sh`: search falls back to FTS4 and backups succeed.
- Programme guide sources whose document never changes (a recurring calendar, a
  weekly XMLTV file, an undated schedule page) no longer run out of programmes
  after one to three days.
- When a station's undated "today" schedule page is updated only some hours
  after midnight, the new page now replaces the previous day's programmes that
  were listed for today instead of being hidden by them.
- Editing a programme guide source while it is being refreshed no longer loses
  the edit; the running refresh is discarded and the source is read again with
  the new settings.
- On the day the clocks go forward, a show listed in the skipped hour no longer
  hides the rest of a web page schedule or moves it to the next day, and no
  longer takes the place of the programme that follows it.
- XMLTV times with a zone name such as CET, CEST or BST are read correctly
  whatever the server's own time zone is, and offsets after times without
  seconds are accepted.
- Programme pages in ISO-8859-1, ISO-8859-2, windows-1250, windows-1251 or
  windows-1252 keep their accented and Cyrillic letters.
- The stream finder reads M3U playlists whose addresses contain a query such as
  `?sid=1` or `?token=...`.
- The page scan finds stream addresses written with `\u002F`, `\u0026`, `\u003A`
  or `\u003D` escapes in a page's inline JSON.
- Pasting the direct address of a stream sent as `application/ogg` or
  `application/octet-stream` into Scan web page checks the stream instead of
  reporting that none was found.
- M3U playlists served as `audio/mpegurl` are expanded and the streams in them
  are checked.
- Titles of an HLS station keep arriving after its encoder restarts and numbers
  its segments from the beginning again.
- HLS stations that send a title tag only when the title changes no longer lose
  most of their titles.
- Titles from ID3 tags keep their accents and apostrophes when the tag names the
  wrong text encoding, and a title the server cut in the middle of a letter is
  no longer garbled.
- After a jingle or blank of a second or two, the title text file names the
  right title at midnight, and a track list file no longer lists the jingle.
- A song that starts while the previous title comes back for a moment (A, B, A,
  B within seconds) is no longer missing from track lists, downloads and the
  track list file.
- Titles carried inside an MP3 or AAC stream are no longer stored seconds to a
  minute too early when the server also announces its bit rate.
- Titles read from the status page of an observed SHOUTcast or Icecast server
  keep their accented letters when the server does not send UTF-8.
- A SHOUTcast v2 stream that no source is connected to is no longer shown as an
  online mount, and one whose source leaves is marked offline.
- Playing a recording from a very large archive no longer keeps the processor
  busy, and the title and programme shown during playback keep up.
- During playback the title no longer turns to unknown when one recorded segment
  ends and the next begins.
- Behind `oasa-frontend`, slow stream searches, server discovery, destination
  tests and programme source tests no longer fail with error 502 after 30
  seconds.
- With the new `OASA_FRONTEND_TRUSTED_PROXIES` variable, `oasa-frontend` counts
  each visitor's own address behind an HTTPS proxy, so a stranger's failed
  logins no longer lock everyone out.
- "Create clip" on a partly recorded programme, and dragging over the timeline,
  now always fill in the clip's start and end, and the form holds exactly the
  first recorded part up to the first gap.
- Administrators now see all active share links in the web interface, including
  those made by the Telegram bot, and can revoke each one.
- Changing the login details now confirms success and returns to the login page,
  and a mistyped current password no longer throws you out of the session.
- A daily archive rule can be changed or switched off again after its
  Archive.org keys or its S3/FTP destination were removed: the ticked target can
  now be unticked.
- Lists in the web interface now show the result of a button right away, and
  unsaved input in the daily archive, cap, transcription and summary forms is no
  longer wiped by the automatic refresh.
- Choosing another station in the Archive section now clears the previous
  station's transcript, downloads and summary, and summaries or translations can
  no longer be requested for the wrong station.
- The "Archived days" table shows a completely recorded day as 24:00:00 and
  names summary and translation files instead of calling them all "Notes".
- The station form accepts retention periods up to 3650 days and every ignore
  pattern the server accepts, so stations declared with such values can be
  edited again.
- After "Apply now" the page waits for the restarted worker, so it no longer
  keeps asking to apply changes that are already in effect.
- "The original language" always shows the original transcript again, and a
  language without a translation no longer keeps showing the previous one.
- The stream finder now says that track titles in Ogg comments, HLS playlists
  and HLS ID3 tags are available, instead of claiming that OASA records ICY
  titles only.
- The timeline of the running day goes on reloading every 60 seconds after the
  tab was in the background or after a reload failed.
- The settings page shows a setting as on when the environment enables it with
  `1`, `t`, `TRUE` or `True`, so an enabled deletion or private-network access
  is no longer shown as off.
- The caps form in Data and storage shows "S3: count other objects daily" as on
  when the environment enables it as `yes`, `1` or `TRUE`.
- Confirmations and error messages stay visible at the top of the window
  wherever you are on the page, and the same message is shown again when an
  action is repeated.
- The day's transcript pane shows the automatic translations of its transcripts,
  and the summary card opens in the language the station's summaries are written
  in.
- A queued summary or translation of a day appears by itself when it is
  finished, and a failed translation is reported in the pane.
- The summary and translation controls of a day work even when the language
  model status arrives after the day was loaded.
- "Collect titles only" works for every mount, also for several with non-Latin
  or identical names; a taken identifier gets a number and the page shows the
  identifier used.
- Playing, clipping or transcribing from the very start of a recording works in
  the web interface; it is no longer refused as a time without audio.
- The Cloudflare Workers relay forwards Telegram updates again; it answered
  503 to every update. Rebuild and redeploy a relay that is already deployed.
- Telegram `/start_recording` and `/stop_recording` on a main station now
  also start and stop its extra streams, like the web interface.
- Telegram `/day` sends the notes and the audio first, names every file
  correctly, and no longer reports files beyond the third as not available on
  this server.
- A running "Collect titles only" station reads its stream again when its
  observed server is removed with `/unobserve`, disabled by an import, or its
  title source is changed to the stream.
- A search hit of 12 hours or more no longer stops the Telegram bot from
  answering, and its Clip button works in the bot and in the web interface.
- The search and Telegram `/search` find programmes of the programme guide
  again; programmes already stored are indexed at the first start after the
  update.
- Deleting a station with many transcripts and the hourly search index
  cleanup no longer block other database writes for many seconds.
- Building the search index for an existing archive leaves room for other
  database writes, so a start no longer falls back to the environment settings
  because of it.
- The Telegram Serverless relay template uses the `tgcloud/` project layout
  that the current `tgcloud` CLI requires.
- The Telegram Serverless relay tries an update again for about an hour when
  the OASA worker is unreachable, instead of losing it.
- The free hosting guide says that a bot on Telegram Serverless cannot use
  polling mode as well.
- The Telegram Serverless relay no longer fails with "URL is not defined",
  and its guide says the worker must answer on the standard HTTPS port.
- In webhook mode, plain text, a typo or a message from someone who is not
  allowed no longer stops the Telegram bot in that chat for up to 24 hours.
- The serverless Telegram relays and the hybrid frontend acknowledge messages
  that OASA refuses, so Telegram no longer holds back the next commands of that
  chat.
- The bot now also deletes an admin's `/ia_keys` message when the Archive.org
  keys were pasted with labels or other extra words.
- The Telegram bot answers a mistyped command with its usage and an unknown
  command with a pointer to `/help`, instead of staying silent.
- A file requested with a button in the Telegram bot now arrives even when
  the tap had to wait behind a long upload.
- In polling mode the Telegram bot keeps receiving commands after you change
  the bot token or after Telegram restarts its update numbering.
- Search results for tracks now show and clip the whole track instead of only
  its first minute.
- When the Telegram bot refuses a command, the server log now names the user
  ID, the chat ID and the setting to check, at most once an hour per sender, so
  a wrong ID in the allowed users, chats or admins can be found.
- The Telegram Serverless relay template tries an update again for about an
  hour when the worker answers 400 or 403, so commands sent while a secret is
  being changed are not lost; copy the new template and deploy it again to get
  this.
- Playback no longer stops, and clips and transcripts are no longer refused, at
  the segment boundaries of an uninterrupted recording.
- Daily archives and Original clips of AAC stations no longer fail because the
  length of the finished file was only estimated.
- After a restore, Retry archives a day whose recordings are partly lost, with
  the missing part as a gap, and makes lost notes and metadata files again.
- An Original clip that starts just before a segment boundary, as the segment
  table's Start button produces, no longer fails.
- Ogg Opus and Vorbis stations no longer lose the segments that contain a title
  change with recent FFmpeg versions, and recovery adds most of the segments
  missed earlier.
- Recording starts much sooner after a restart, Apply or Start on stations with
  a large archive.
- The incoming data usage is no longer counted many times over when local copies
  are removed while a station records.
- A station that keeps one connection for more than 30 days is now indexed all
  the way; before, everything recorded after day 30 stayed off the timeline.
- Recordings that could not be indexed when a connection ended (a long database
  lock, a broken ffprobe, a full disk) are now tried again while the station
  keeps recording, not only at its next start.
- On Linux, FFmpeg recorders now end when the OASA process is killed or crashes,
  instead of recording on beside the next start.
- The stations table and the Telegram `/stations` command now show when
  recordings could not be fully recovered, and connection attempts that never
  received audio no longer count as such or leave directories behind.
- When an HLS source pauses and the recorder has to reconnect, the audio
  recorded before the pause now stays on the timeline; before, the whole
  segment, up to an hour, was missing.
- After a database restore, or with a new database, the last segment of every
  recording run made since the backup returns to the timeline.
- Changing a station's identifier no longer stops recording while OASA waits
  for running work such as a transcript or an upload; the recorder now stops
  only for the moment the folders are renamed.
- A queued deletion of an S3 or FTP copy no longer blocks a station identifier
  change for 6 hours.
- Changing a station's identifier while an hourly upload is being prepared now
  waits for that hour instead of leaving it failed.
- Changing a station's identifier while its recordings are being offloaded no
  longer marks the rest of the batch as failed; those segments are uploaded
  from the new folder.
- A management job, private copy or Archive.org upload whose last status could
  not be saved, for example because the database was locked or the disk was
  full, now recovers by itself instead of staying stuck until OASA is
  restarted.
- "Move to other storage" now copies every title log of the range, including
  for titles-only stations, instead of refusing the range or stopping after 50
  days.
- "Move to another station" no longer stops early when a range starts with
  many recordings that exist only in offload storage, and the jobs table now
  shows how many were skipped.
- Open pages and the recording check use far less CPU on large archives; the
  first start after the update builds a database index once.
- In the Hungarian interface, errors about values typed in All settings are
  now shown in Hungarian, and the button that starts a deletion or move says
  "Művelet indítása".
- Titles moved to another station are now found under that station in the
  search, also those moved earlier, and titles of a deleted station or range
  no longer show up.
- `oasa move-storage` now rewrites every stored path when the old directory
  has accented characters in its path or is set through a symbolic link, and
  it fails instead of reporting success if a path still points to the old
  directory.
- Retrying a failed identifier change or station deletion now stops the
  recorder first, so the station no longer silently stops recording afterwards.
- A station whose deletion is cancelled or fails before anything was deleted
  keeps recording, and it also records while the deletion waits for running
  work.
- Uploads that still wait for Archive.org after its keys were removed can be
  skipped, and refused or waiting deletions of private copies can be given up,
  so they no longer block deleting the clip, day or station.
- The confirmation for deleting a station now lists the recordings, clips,
  days and titles of each extra stream that is deleted with it.
- The new commands `oasa add-user` and `oasa remove-user` give somebody else a
  login without administrator rights and take it back.
- "Add as extra stream" works for HE-AAC streams, extra stream labels may have
  accents, parentheses, + and /, and a refused label is explained.
- A title keeps its real end in exports, the timeline and the title log when a
  short reconnect in between saw no title.
- Track statistics end a play at a gap in the title connection instead of
  counting it until the next title; the statistics are computed again once
  after the update, and past counts can drop slightly.
- Searching within one station is fast again in builds without FTS5, and also
  with FTS5 when an end date is given; it could take half a minute with 20,000
  titles.
- A rename, move or deletion that meets a locked database or a full disk tries
  again by itself for about an hour instead of failing, and an identifier
  change that fails after its folder has moved no longer lets the station
  record under the old identifier; Retry finishes it.
- Deleting a station together with its extra streams keeps the main station
  recording while the job waits for running work of an extra stream.
- Telegram `/ia` offers only Skip for uploads that wait for a missing
  Archive.org account and counts them separately from the failures.
- Adding an extra stream whose label gives an already used folder name now
  says so and points to the folder name field, instead of claiming that the
  label exists.
- Verified local copies are now removed from the disk even when more than 1000
  older copies are protected, for example by another station's failed archive
  day.
- After a restore into an empty data directory, segments that were uploaded but
  still stored locally at the time of the backup can be played, clipped and
  transcribed again.
- Offloaded recordings can be downloaded and played again when `OASA_STORAGE`
  is reached through a symbolic link.
- After you change the offload destination, new segments are uploaded to the
  new one even if many segments still wait for the old one, and the interface
  says why those wait.
- After a restore, the re-index also recovers segments that were uploaded only
  after the backup was made, instead of leaving them failed and unplayable.
- A re-index from the offload destination now finishes when it meets a damaged
  object or one waiting for deletion, shows how many it skipped, and retries
  after network errors with back-off instead of every 30 seconds.
- A re-index from the offload destination no longer brings back recordings that
  an administrator deleted while their remote copies were kept.
- A re-index requested while another one is running is no longer dropped; it
  runs as soon as the first one has ended, also when that one fails and waits
  for its next attempt.
- Re-indexing from the offload destination no longer slows down with the number
  of recordings that were deleted in the past.
- Segments downloaded for playback, clips or daily files are now also removed
  after an hour, or when they exceed `OASA_OFFLOAD_CACHE`, while segment
  offload is off.
- Clips and daily files of offloaded audio now fail with "Not enough free disk
  space for the remote audio" before downloading anything, instead of filling
  the disk that recording needs.
- Playing offloaded audio while its station is renamed or deleted no longer
  brings the old station folder back or leaves stray audio files on the disk.
- When the recordings volume was detached for a while, local copies that became
  due for removal in that time are removed after it returns instead of using
  the disk for good.
- The retention preview and the hourly retention pass are much faster on large
  archives, because recording folders are no longer resolved again for every
  file.
- The stored-bytes cap of a destination now counts uploads that finished since
  the last check, so the uploads of one minute together can no longer pass it.
- A large S3 copy that fits the stored-bytes cap is no longer stopped partway
  and restarted every 5 minutes.
- The Telegram command `/usage` no longer holds up all database writes for up
  to 5 seconds when several writers are waiting.
- A station that only had "Start when the server starts" records again after a
  storage or incoming data cap stopped it and there is room again.
- A station that a cap or recorder limit refuses at startup is now tried again
  until there is room, and an alert is sent if it does not record.
- With a full storage cap and the `delete-oldest` or `offload` action,
  recorders and the web interface start at once; space is freed right after the
  start.
- With the `offload` storage-cap action, recording continues up to 105% of the
  cap while the queued uploads will free enough space.
- Segments that a re-index adds, which exist only at the destination, no longer
  count as local storage and no longer stop the recorders.
- A storage cap no longer stops a recorder or removes recordings because the
  segment being recorded was counted twice.
- A background queue that fails, for example because the database is locked
  or the disk is full, is now logged and started again after 1 second to 1
  minute instead of ending OASA and stopping every recording.
- Background queues now wait for a locked database when OASA starts instead
  of giving up after 5 seconds.
- A database that is locked while OASA starts no longer makes it ignore the
  settings saved in the web interface; OASA waits for the lock, and the reason
  for any fallback to the environment settings is also in the server log.
- A paused player or slow download no longer stops all recording for 30
  seconds after Apply or prevents the backup at shutdown: connections still
  open are closed after 3 seconds.
- The settings page now refuses values that would fail at the next start,
  such as a missing FFmpeg or whisper.cpp path or an `http://` transcription
  address, and shows the reason when saved settings fail at startup.
- The settings page refuses a Workers AI model name without the leading `@`,
  which used to be saved and then made the next start ignore every saved
  setting.
- OASA now starts when the environment is valid only together with the
  settings saved in the web interface.
- Clearing the bot token on the settings page now turns the Telegram bot
  off; the other Telegram settings stay stored for when a token is set again.
- `OASA_STATIONS` and `OASA_SERVERS` can be up to 256 KiB long on the
  settings page and in an imported configuration, and a value that is too long
  or has line breaks is refused with the name of the setting.
- A transcript or Archive.org upload interrupted by a crash no longer blocks
  deleting it, or renaming and deleting its station, after the transcription
  engines or Archive.org keys were removed.
- A database restore that is interrupted at startup starts again at the next
  start, instead of leaving a database for which recordings made after the
  backup were never re-indexed.
- Upgrading with `install.sh` keeps the installed paths, service user, data
  store and address without repeating the options of the first run, so an
  installation made with `--data-dir`, `--user` or `--config-dir` no longer
  stops recording after an upgrade.
- `install.sh` refuses a data directory or prefix under `/home`, `/root` or
  `/run/user`, which the hardened service cannot reach, instead of installing
  a service that never starts.
- `oasa delete-old-storage` works after the service has run on the new
  directory, and also when the service user cannot rename or remove the old
  directory itself.
- The next steps of `oasa move-storage` and the guides explain how to let
  the systemd service write to the new data directory, without which it could
  not start after the move.
- Resuming an interrupted `oasa move-storage` needs free space only for the
  files that are not copied yet.
- In the cloud and Alpine containers, a Telegram webhook that was set up on
  the Settings page now works instead of always being answered with 502.
- The Cloud Run example shows build commands that work
  (`docker build -f Dockerfile.cloud` and `docker push`).
- A station declared with `"record": false` in `OASA_STATIONS` is no longer
  started and recorded at startup.
- The configuration export and import keep a station's recording mode,
  transcode format and bit rate, so a transcoding station no longer comes back
  as an unmodified stream copy.
- The configuration export now carries the links between stations and
  observed mounts, so an imported "Collect titles only" station takes its
  titles from the status page again instead of keeping an audio connection
  open.
- A configuration export without secrets can be imported again, and restored
  with `OASA_RESTORE_FROM=s3:config`, when a bot, S3, FTP, backups or a
  transcription service was set up: settings whose password or key is missing
  on the server are skipped and listed instead of refusing the whole file.
- Importing a configuration from another machine leaves out and lists
  FFmpeg, ffprobe and whisper.cpp paths that do not exist on this server, and
  imports everything else.
- OASA imports its own configuration export again when a station has more
  than 10 programme sources or a long name in a non-Latin script;
  `OASA_STATIONS` now takes up to 20 programme sources per station.
- Several guide files without a label on one station no longer overwrite
  each other when a configuration is imported or declared in `OASA_STATIONS`.
- Renaming a station accepts names of up to 200 characters in any script, so
  a station with a long non-Latin name can get a new folder name.
- The export form, the bot's `/config` answer and the guide now say that an
  export without passwords and keys still contains stream addresses, programme
  source addresses and User-Agents, which may hold access tokens, so the file
  and the backup bucket must be kept private.
- A private copy is tried again after a stalled S3 upload or a connection
  lost during the FTP server's TLS handshake, instead of failing at once.
- A large S3 upload whose last answer is lost is recognised as complete
  instead of being reported as failed.
- Deleting a station no longer gets stuck when one of its segments is
  published meanwhile; Retry also finishes deletions that are already stuck.
- Turning Archive.org uploading off now also stops day files, index files
  and automatic clips that are still waiting in the queue, also those that
  wait for missing Archive.org keys, and neither Retry nor setting the keys
  later publishes them; their local files are kept.
- Turning Archive.org uploading off and on again no longer creates public
  items with only notes, transcripts or metadata for days whose audio was
  withdrawn; such additions stay local and in the private copies.
- One segment that cannot be downloaded back from the offload destination no
  longer stops the Archive.org queue or the private copies; it waits alone
  and shows the reason.
- After a restore the public archive index on Archive.org is updated again,
  and an index item that OASA did not create is never written to, also on
  later days.
- Changing a station's identifier while one of its files was being prepared
  for Archive.org, S3 or FTP no longer marks that file and its day as failed;
  the file is uploaded from the new folder.
- After a restore from an older backup, OASA no longer overwrites the more
  complete day files on S3 or FTP, and no longer replaces the Archive.org
  description of a day whose audio there is a different version.
- After restoring an older backup, the description of a day on Archive.org
  is no longer replaced while the day's audio still waits in the upload queue.
- Deleting the local files of a day that conflicts with Archive.org no longer
  lets OASA overwrite the public description, or count the other files there
  as its own.
- Retrying a day that conflicts with Archive.org after a restore no longer
  stores the same file again on S3 or FTP under a new `.rN` name each time.
- Partial uploads that a lost connection leaves on the FTP server
  (`.oasa-….part` files) or in the S3 bucket are now removed before the
  next attempt instead of staying there for good.
- One private copy, move or clip deletion that keeps failing no longer stops
  the other S3 and FTP copies, moves and restores.
- A clip whose local file was lost, for example with the disk, can be brought
  back with Restore from its verified S3 or FTP copy, even if it was never
  moved there.
- Moving a clip to S3 or FTP keeps the local file until the clip's other
  accepted uploads, such as one to Archive.org, have finished, failed or
  been cancelled.
- Restoring a clip that has copies on both S3 and FTP makes it available
  for download and sharing again, whichever copy it came from, instead of
  leaving it listed as stored only at the other destination.
- After a restore, the daily archive waits up to 24 hours for the recordings
  made after the backup to be found at the offload destination, so days and
  hours are no longer published without them or marked empty.
- Settling an Archive.org name conflict with "Upload as revision" or "Skip"
  now completes the day or hour instead of leaving it failed and blocking
  retention.
- A long backlog or an outage of S3 or FTP no longer makes daily archive days
  fail with "The upload queue is full", and waiting day files no longer block
  manual copies.
- Days archived while the Archive.org keys are missing now wait and are
  uploaded once the keys are set, instead of being closed as finished and
  losing their day files; Retry also uploads days that an earlier version
  closed this way.
- The list of archived days now always shows failed and unfinished days,
  however old they are, so they can be retried or skipped.
- "Delete the day files after every selected destination has verified them"
  no longer deletes metadata files that were never uploaded or copied.
- Moving a daily archive rule's "First day (UTC)" back now archives the older
  days too; an earlier date that had no effect until now is reset once for
  rules that upload to Archive.org, so the update does not publish old days by
  itself.
- A `first_day` in `OASA_STATIONS` moves the first day of an uploading
  station back only when its value was changed, so a restart or an update does
  not publish older days by itself.
- The daily archive list, the Archive.org job list and the uploads overview no
  longer show bucket names, remote keys, host names and upload error messages to
  users who are not admins.
- Temporary copies left by a killed process or a power failure (segment
  downloads, FLAC rewriting, day file tagging, partial clips, database restore)
  are removed at the next start instead of filling the disk.
- An hour of an hourly upload whose rendering was interrupted by a restart is
  rendered again, so the day can finish and retention is no longer blocked.
- Hourly uploads of stations with long segments now wait for the segment that
  crosses the end of the hour, so audio is no longer missing from the uploaded
  hour.
- Changing a rule from hourly uploads to daily or local archiving no longer
  leaves the day in progress unfinished: its remaining hours are archived and
  retention continues.
- Hourly uploads of all stations continue even when many older days wait for
  an administrator because of a failed hour.
- Retry finishes an hourly day that failed only while its notes were being
  written, for example because the disk was full.
- The daily archive keeps rendering and uploading days and hours while
  retention reads offloaded copies back, and storage caps and range deletions
  no longer wait until the whole retention pass has ended.
- The transcript published with an archived day no longer loses lines once
  the station has more than 200 newer transcripts.
- A day whose files were deleted on Archive.org is no longer published there
  again by automatic updates, a Refresh or a changed track history; only
  archiving the day again with Retry does that.
- Retry archives a day again after its files were deleted on Archive.org,
  also when the day had later revisions, removed day files or hourly uploads.
  A day file that is still unchanged on this server is uploaded again instead
  of being replaced by a new, possibly incomplete rendering.
- A Refresh or a new title for a day of a station that no longer uploads now
  updates its Archive.org title and description, and no longer stops the
  automatic updates of all stations.
- The clip table now has pages, so clips older than the newest 100 can be
  downloaded, shared, restored and deleted in the web interface.
- Clips, archive days and hours, transcripts, language model jobs and private
  copies that end while the database is locked for long are completed
  afterwards, instead of staying in progress until a restart and blocking
  renaming or deleting their station.
- A day that is rendered again replaces its earlier files only when the new
  ones are complete; a failed rendering no longer removes them.
- Retry of a failed upload from the uploads list or from Telegram no longer
  blocks all database writes while it makes a lost notes or metadata file again
  or reads a large day file.
- A day or hour is no longer archived, and the re-index after a restore no
  longer started, while a recorder still adds recordings that a crash, a power
  failure or a restored backup left out of the timeline. The day could be
  published without them, or recordings be listed twice.
- Importing a configuration no longer moves the first archive day of an
  uploading station back when the station has archived days. An export of an
  earlier version could publish older days this way.
- Playing offloaded audio while an identifier change is under way no longer
  brings the old station folder back, which made the change fail for good and
  let the station record under the old identifier, and it no longer keeps the
  station from recording during the download.
- Cancelling an archive management job that has already begun to delete
  something is refused in every case; a half-deleted station could be left
  behind.
- A backup that ends while the database is locked for long stores its result
  afterwards instead of staying "running", which refused "Back up now" until a
  restart.
- A file promised in a Telegram reply is also sent when the database was locked
  right after the reply.
- Turning a page of the clip table, or making a new clip, no longer changes the
  clip chosen for publishing or for a private copy.
- `oasa remove-user` also works after the user changed the login details: users
  without administrator rights can change their password, but no longer their
  identifier. A change of login details is recorded in the audit log.
- While the Archive.org keys are missing, the daily archive rule of a station
  that uploads can be changed without turning the upload off, and the form asks
  before turning it off gives up the days that still wait for their upload.
- A private copy that is given up no longer says that it is tried again.
- The Hungarian bot shows the message about a refused Workers AI token in
  Hungarian.

### Known limitations

- Daily destination checks use recorded verification, not fresh remote
  readbacks; old or reconstructed layouts lack coverage evidence.

### Development continuation

- Coverage milestone: `internal/server/dailycoverage.go`,
  `internal/server/dailycoverage_test.go`, `internal/server/offload.go`,
  `internal/server/offload_test.go`, `internal/server/usage_local.go`,
  `internal/server/usage_test.go`, `docs/experimental-go.md`,
  `docs/experimental-go.hu.md`, `docs/LLM-CONTINUATION.md` and this file.
  Daily cleanup milestone: `internal/server/dailysources.go`,
  `internal/server/dailysources_test.go`, `internal/server/daily.go`,
  `internal/server/dailyhours.go`, `internal/server/dailyparts.go`,
  `internal/server/database.go`, `internal/server/offload.go`,
  `internal/server/offload_test.go`, `internal/server/cloud_test.go`,
  `internal/server/web/index.html`, `internal/server/web/app.js`,
  `internal/server/testdata/ui.js`, `internal/settings/settings.go`,
  `internal/i18n/hungarian.go`, `docs/experimental-go.md`,
  `docs/experimental-go.hu.md`, `docs/LLM-CONTINUATION.md` and this file.
  Recovery milestone: `internal/server/offload.go`,
  `internal/server/offload_test.go`, `internal/server/dailysources_test.go`,
  `docs/experimental-go.md`, `docs/experimental-go.hu.md`,
  `docs/LLM-CONTINUATION.md` and this file.
  Recovery serialization milestone: `internal/server/offload.go`,
  `internal/server/offload_test.go` and this file.
  Next: identify the next independently verifiable safety or reliability gap.

### Added

- Freshly rendered daily-part layouts record a digest tied to the audio-file
  row for coverage checks. Existing and reconstructed layouts have no such
  evidence.

### Fixed

- Startup removal recovery now snapshots pending removal metadata under the
  removal lock, preventing it from acting on a stale operation.
- Playback recovers an interrupted local removal when the source still exists,
  even with offload disabled; cancellation also restores the local state when
  possible. Missing files still require verified remote recovery.
- With an enabled daily rule, storage-cap removal requires proven layout
  coverage and strong recorded verification for all latest day files at the
  currently selected destinations, rechecked after offload readback. Older
  unproven layouts remain local, potentially blocking the cap.
- Storage-cap removal rechecks the current daily rule and all touched UTC day
  statuses after offload readback, retaining local files if they changed.
- Offload hydration confines directory access to the recording root and
  refuses a parent directory swapped during download; Linux `/proc/self/fd`
  is required for safe, no-overwrite publication.
- Hydration refuses a different or symlinked destination instead of treating
  it as the downloaded segment; an identical interrupted copy is accepted.
- Concurrent offload hydration rechecks the segment after claiming its
  single-flight slot, avoiding redundant downloads from a stale state read.
- Age retention and `delete-oldest` now remove only local segment copies
  after fresh verified offload readback, retaining remote objects and indexes;
  legacy automatic deletions without copy evidence are held for inspection.
- Opted-in daily source cleanup removes only fully covered local copies with
  fresh byte-identical offload readback; it retains remote objects and indexes.
  A persisted bounded cursor retries later offloads and interrupted removals
  recover conservatively. Day-file deletion remains separate.
- Retention and storage-cap UI and English/Hungarian guides explain the
  verified-copy requirement, held legacy deletions and disk-full risk.
- Offload re-index verifies object bytes and avoids objects with conflicting
  deletions; remote deletion also refuses objects still indexed by OASA.
- Offload local removal checks for pending or concurrent deletion of the
  same remote object before and after readback, retaining the local copy
  when the remote evidence is unsafe.
- Segment deletion skips stale candidates whose time range, size, status or
  salvage state changed after planning.
- Stale retention and station-deletion candidates no longer schedule remote
  offload copies for deletion after their segment path or station changes.
- Offload local removal rechecks its copy state, active jobs and playback pins
  under a database transaction before unlinking; protected hydrated copies
  retain their cache state and do not prevent eviction of other copies.
- Deleting a failed or uncertain remote copy now always requires explicit
  confirmation because its contents cannot be established.
- Retention protects unfinished or weakly verified offloads and private
  copies, including missing fingerprints and local offload removal.
- Deleting a salvaged segment preserves its unverified interrupted original
  and records it to prevent recovery from indexing it again.
- Retention tombstone cleanup serializes its index check with removal and
  refuses parent symlinks that lead outside the recordings directory.
- Remote-copy last-copy checks now compare content fingerprints, reject
  size-only verification as proof, and recheck local-file evidence before
  scheduling deletion.
- Concurrent requests to delete private remote copies now check for another
  copy and schedule deletion in the same transaction, preventing each request
  from counting the other as the last remaining copy.
- Offload local removal checks the local fingerprint and reads back the
  remote object before deleting, including after interrupted removals. Changed
  local audio is kept and reported; this verification incurs remote egress.
- Database restore publishes its validated copy without overwriting a
  database created after the last existence check, including concurrent
  restore attempts. It refuses an existing empty database file instead of
  replacing it or starting with an empty database, and refuses dangling or
  uninspectable SQLite sidecars.
- Configuration-only restore imports into an isolated SQLite staging
  database and publishes a validated snapshot without replacing an existing
  database.
- FLAC repair dry-run probing now has a timeout and reports cancellation or
  deadline errors instead of waiting indefinitely for an unresponsive probe.
- Retention protects segment sources with failed, deleting or unknown private
  copy states as well as pending and uncertain copies. A failed copy remains
  protective until it is retried successfully or definitively removed.
- Status-sourced stations return from stream fallback on the first successful
  status poll after a failure, including unchanged titles and HTTP 304, without
  recording a duplicate track change. Recovery is limited by the polling
  interval and error backoff; validation uses synthetic servers.
- In-flight status polls no longer store results after their observed server
  has been disabled.

### Added

- A continuation prompt in `docs/LLM-CONTINUATION.md` captures the local
  reconciliation, safety boundaries, validation gate and remaining product
  acceptance work for a future programming agent.
- A separate Alpine-based `Dockerfile.alpine` image that runs the worker and
  frontend as UID/GID 10001, uses a persistent `/data` volume, publishes the
  frontend through an HTTP healthcheck, and includes the required FFmpeg
  codecs. Its locally built image was 177 MB versus 576 MB for the existing
  Debian cloud image; that cloud image is unchanged. Documented a loopback-only
  host-port example in English and Hungarian; no platform deployment was made.
- `oasa repair-flac [--apply]` safely prepares standalone copies of eligible
  legacy FLAC segments. It defaults to a dry run, acquires the normal storage
  lock, reads the index read-only, skips missing protection state and all
  upload/offload/finalization evidence, and never replaces an indexed source
  or changes the timeline. Applied copies are staged and atomically published
  without overwrite after codec, duration, decoded-PCM hash and optional
  `flac -t` checks. The copy-only behavior is documented in English and
  Hungarian; these outputs are not automatically indexed.
- GitHub Actions Go gate for pull requests and pushes to `main`, with
  stable Go, FFmpeg, CGO and Node.js, a `go.sum`-keyed cache, formatting,
  build/vet, full tests, FTS5 tests/build, JavaScript syntax checks and
  targeted race tests. Test commands have a 45-minute timeout; superseded
  runs are cancelled. The English and Hungarian operations guides document
  the same local gate.
- A dedicated, bounded browser CI smoke job reuses the synthetic-fixture
  harness in English and Hungarian, including settings persistence,
  authentication, archive playback, track boundaries and clip interactions.
  Playwright and its matching Chromium are installed explicitly; temporary
  credentials and recordings are never uploaded.
- `OASA_ARCHIVE_MIN_KBPS` (default 200 kbit/s, 8 to 1,000,000; Settings →
  Archive.org): the slowest upload speed the Archive.org upload deadline
  assumes. One upload may take 6 hours, or longer when the file would need
  more at that speed (`size × 8 / (kbit/s × 1000)`), so a large daily file
  is no longer cut off at moderate speeds; before, every upload had a fixed
  6-hour deadline.
- Data and storage caps (usage-caps), so a free tier or a metered plan is
  never exceeded by accident: a local storage cap (`OASA_STORAGE_CAP`, and
  per station) measured by a periodic walk of the data directory, per kind,
  with the action `stop` (refuse new recordings and clips, stop the
  recorders over the cap), `delete-oldest` (through retention, with
  tombstones; needs `OASA_RETENTION_DELETE=true` and never deletes days a
  daily archive rule has not verified) or `offload`; per-destination caps for
  stored bytes, S3 class A and B operations and uploaded bytes per calendar
  month, with the `r2-free` preset (9 GB, 900,000 A, 9,000,000 B; suggested
  for R2 addresses; Infrequent Access refused) and an optional daily bucket
  listing; monthly inbound and outbound data caps (`OASA_DATA_CAP_IN`,
  `OASA_DATA_CAP_OUT`, per station inbound) with a reset day and
  `OASA_DATA_CAP_ENFORCE`. OASA counts recorder progress, title connections,
  the web fetchers, every S3/FTP request, Archive.org uploads, web responses
  and Telegram documents. Work over a cap is held with the reason
  `cap_reached` (no attempt counted) and continues next month or after the
  cap is raised; responses over 1 MiB are refused at the outbound cap while
  small API answers keep working. Warnings at 80%, 95% and 100% go to the
  log, the alert chats and the status line once per threshold and month. A
  "Data and storage" panel with meters, the Workers AI Neuron budget and an
  edit form that applies at once (the password is needed only to switch
  `delete-oldest` on or lower a deleting cap), a header meter above 80%,
  `GET /api/usage`, `POST /api/usage/caps`, Telegram `/usage`, the
  `usage_caps` line of the capacity limits, and the station caps in the
  configuration export. Tested with fake S3 and FTP servers only.

- Integration of the side features: the configuration export and import
  now carry the observed Icecast and SHOUTcast servers (`observed_servers`,
  in `OASA_SERVERS` form, imported as not declared) and, per station slug
  (`station_options`), the track statistics options, the automatic
  transcription rule (window in UTC) and the automatic summary and
  translation rule; the preview lists them. With the `late_transcripts`
  opt-in (and, for Archive.org, the stored rights confirmation) the day's
  latest summary (`ITEM-summary.txt`) and its translated transcripts
  (`ITEM-transcript.LANG.txt`) are added beside the day file through the
  paced queue, only when their content changed, and copied to the rule's
  private destinations. The archive index lists each day's summary when the
  station puts summaries in its notes and the same opt-in allows it. Moving a
  range to other storage also copies the title logs of its finished days
  (`metadata/<slug>/<YYYY>/<day>.txt`). The uploads overview shows per
  station whether transcripts, summaries and translations are added, and
  how many files of each kind were uploaded or are waiting; Telegram
  `/uploads` adds "transcripts".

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
- Stream finder: each candidate says whether track titles are available
  (ICY StreamTitle sampled during the check: present, empty, only the station
  name or address, or none; titles in Ogg comments and in HLS DATERANGE or ID3
  tags are noted as not recorded by OASA), and streams with titles rank
  higher. Results are grouped by channel with bit rate variants side by side,
  each with its own Use and Add as extra stream buttons; a filter box appears
  for many channels. HLS candidates list their variants and get a name from
  the playlist or the address. A scan now also finds player data attributes
  (`data-src-hd`, `data-stream`), mounts named in status URLs
  (`mount=%2Flive.mp3`) and stream settings in JSON, and when a page has no
  working stream it follows one level of linked player or "Listen" pages,
  further same-site scripts and JSON status replies (bounded, same address
  checks). Directory hits are ranked by name similarity and by the scanned
  site's domain, country and language; a domain such as `kissfm.ua` can be
  searched; unrelated hits are dropped when enough related ones exist.

- onlinestream.live as a stream finder directory beside radio-browser and
  rcast: one search page is read, up to 20 channels are resolved through
  their `play.m3u` playlists (at most four at a time) and probed like other
  candidates. Candidates show the channel label (SQ, HQ, LQ, Hi-Fi), format,
  bitrate, sample rate and listeners, grouped by station. Only `main.cgi`
  and `play.m3u` are ever requested (robots.txt is respected, also on
  redirects), and stream addresses pointing back to the site are skipped.
  The directory search has its own 25-second budget so the other
  directories' hits keep time for their checks. Complete results are cached
  for 10 minutes; when some playlists cannot be read the hits are shown
  with a note and not cached. A changed page layout fails soft with
  "directory format not recognised". New setting
  `OASA_ONLINESTREAM_USER_AGENT` overrides the User-Agent sent to it; empty
  uses `OASA_SCRAPER_USER_AGENT` when set. Its channels join the grouped
  results as one group per station, in channel order.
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

- Observed Icecast and SHOUTcast servers: admins add other people's servers
  (web interface, Telegram `/observe URL`, or `OASA_SERVERS` in the
  environment); OASA detects the public status page (Icecast 2.4+
  `status-json.xsl`, including the invalid JSON of older versions, older
  Icecast `status.xsl`, SHOUTcast v2 `/statistics` and `/stats?sid=N`,
  SHOUTcast v1 `/7.html`, Centova Cast `rpc.php` stream info) and polls it
  every 30 s by default (at least 10 s), with conditional requests, backoff up
  to 30 minutes (never shorter than the interval), a 2 MiB cap and the stream
  finder's private-address rules; a stream address is reduced to the server's
  root, and the kind is detected again after errors or a manual poll. Never
  `/admin/` pages, credentials or audio. The "Observed servers" section lists
  servers and mounts with a listeners sparkline, title, codec and bitrate,
  and CSV/JSON exports of listeners and titles; "Add as station", "Add as
  extra stream" and "Link titles" link a station to a mount, whose title
  changes are then added to the station's track history. The stream finder
  offers "Show all mounts on this server", grouped by channel. Telegram:
  `/servers`, `/server ID [PAGE]`, `/mount ID`, `/unobserve ID`. Settings:
  `OASA_OBSERVER`, `OASA_OBSERVER_RETENTION_DAYS` (default 90; one sample per
  poll for 48 hours, then hourly maximum and average). "Collect titles only"
  creates a metadata-only station linked with the title source "status": it
  opens no audio connection, takes its titles (and its text log) from the
  status page, and reads the stream with the audio discarded only while the
  status has no title. Status titles are stored with the source
  `icecast-status` and the station's title rules.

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
- Optional track play statistics (`OASA_TRACK_STATS`, off by default, plus a
  per-station switch): how often each track is played, computed from the
  stored title changes of audio and metadata-only stations. Titles are
  unified for counting only (Unicode NFC, case folding, whitespace, dashes
  and apostrophes, and, per station, trailing qualifiers such as
  "(Radio Edit)" or "- Remastered 2011"); the stored text is unchanged.
  Per-station ignore list (up to 20 regular expressions) and minimum play
  length (default 60 s, which also filters flapping). Measures for 24 hours,
  7 or 30 days, all, or a UTC range: plays, first and last played, average
  and shortest gap per track, top artists, unique tracks, top-10 share,
  plays per UTC day and per hour in the station's time zone. A "Statistics"
  panel (top tracks with their plays and a link to the timeline, top
  artists, an hour-of-day chart, CSV/JSON export), the API
  `GET /api/stations/{id}/track-stats` and Telegram `/top ID [24h|7d|30d]`
  and `/plays ID TEXT` (the past year). Finished UTC days are cached in
  `go_track_stats_daily` and rebuilt when late changes arrive in the day or
  among the 20 changes around it, or the rules change. Telegram reads the
  cache without writing it (no write lock inside the dispatcher) and answers
  instead of failing when a period would take too long; `all` covers at most
  the latest 3700 days; at most two web computations run at a time; NFC
  covers every Unicode plane.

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
- Threads and rate limits: every parallel worker and every request limit is
  a setting (groups "Performance", "Security" and "Network"), with defaults
  equal to the earlier behaviour: `OASA_FFMPEG_THREADS`,
  `OASA_EXPORT_WORKERS`, `OASA_RENDER_WORKERS`, `OASA_INDEX_WORKERS`,
  `OASA_FINDER_PARALLEL`, `OASA_FINDER_MAX_REQUESTS`, `OASA_EPG_PARALLEL`,
  `OASA_OBSERVER_PARALLEL`, `OASA_UPLOAD_PARALLEL` (S3 and FTP only;
  Archive.org stays at one upload per account) and
  `OASA_TRANSCRIBE_PARALLEL`; inbound `OASA_LOGIN_RATE`, `OASA_API_RATE`
  with `OASA_API_BURST`, `OASA_DOWNLOAD_RATE`, `OASA_DOWNLOAD_KBPS`,
  `OASA_DOWNLOAD_PARALLEL`, `OASA_TELEGRAM_RATE` and `OASA_SHARE_RATE`
  (HTTP 429 with `Retry-After`; in-memory token buckets with bounded maps);
  outbound `OASA_SCRAPE_RATE` (one per-host bucket shared by the stream
  finder, the programme guide and the directories), `OASA_UPLOAD_KBPS`,
  `OASA_TELEGRAM_SEND_RATE` and `OASA_TELEGRAM_CHAT_RATE` (never above
  Telegram's limits; `retry_after` is still honoured). The capacity panel
  shows the work pools and the limits with their counts in the last hour;
  `GET /api/capacity` gains `pools` and `limits.rates`, and the bot gains
  `/limits` (admins).

- The timeline API (`GET /api/timeshift/timeline`) lists recorded files the
  recorder gave up indexing (`unindexable`: time, file, reason, attempts), and
  the segment table shows them, so audio that exists on disk but cannot be
  played is not silently missing.
- An extra stream's folder name (slug) can be chosen when it is added
  (`slug` in `POST /api/stations/{id}/streams`, "Extra stream folder name" in
  the station form); it must be unique and use letters, digits, `-` and `_`.
  Without one it is derived as before (`<station>-<label>`).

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

- Documented limitation: on Icecast servers that send a long connect burst,
  ICY titles can lead the recorded audio by about the burst's length (about
  26 s observed on Danubius), because the title connection reads the live
  edge while the recorder's connection is still behind by its burst. Only
  titles replayed in the burst itself are back-dated; the steady lead is not
  corrected yet. See the title section of the operator guide.
- Track statistics use the title rules of metadata-dynamics: the stored
  artist/title split (rows without one follow the station's title order),
  the "no title" and ignored markers and the stored durations; besides
  their own ignore list (`track_stats_ignore`), titles matching the
  station's title ignore list are not counted either. Cached days are
  rebuilt once. Metadata-only stations are counted like any other.
- New request limits with generous defaults: 600 API requests per minute
  per session (burst 120), 600 downloads and playback requests per minute
  per session and 30 requests per minute to one web host for scraping
  (burst 10); Telegram sends are paced at Telegram's own limits. Set a rate
  to `0` (where allowed) for the earlier unlimited behaviour. The shared-link
  limit (`OASA_SHARE_RATE`) and the bot command limit (`OASA_TELEGRAM_RATE`)
  are off by default; behind the hybrid frontend, per-IP limits now count
  each visitor's own address, which the frontend passes to the worker.
- `OASA_LOGIN_RATE` counts failed logins per login identifier as well as
  per IP address, so guesses for one account from many addresses are
  limited too; the account's owner is then also refused for the rest of
  that minute. A refused password confirmation now answers 429 with
  `Retry-After`.
- `OASA_FFMPEG_THREADS` also applies to recorders that transcode (Opus or
  FLAC), from their next start.
- Telegram: a `429` with `retry_after` (now up to an hour; longer values
  are still refused) holds every send, from any chat, for that long, instead
  of delaying only the refused message; a send whose own deadline is shorter
  fails at once. Taps on inline buttons do not count toward
  `OASA_TELEGRAM_RATE`.
- Outbound per-host limit: a request that is abandoned, or whose wait would
  outlast its own timeout, gives its place back and fails at once instead of
  leaving a debt for later requests to that host; the stream finder's
  candidate probes (at most 32 per request) are not counted. A running
  recorder never waits for an `OASA_INDEX_WORKERS` slot (it indexes at its
  next check). The keyed limiters evict the least recently used key in
  constant time when their map is full.
  Refused logins and stream finder searches now also send `Retry-After`.
- The Icecast observer's status polls take slots of `OASA_OBSERVER_PARALLEL`
  (default 4, as before) and count toward `OASA_SCRAPE_RATE`; the
  onlinestream.live search page counts too, its channel playlists do not.
  `OASA_FINDER_PARALLEL` defaults to 6, the finder's current probe count; a
  long directory result list gets twice as many probes at once; a second search
  waits up to 30 s for a free `OASA_FINDER_MAX_REQUESTS` slot. A Telegram
  command over `OASA_TELEGRAM_RATE` is refused before it is prepared.
- Transcription jobs run on the `OASA_TRANSCRIBE_PARALLEL` work pool of the
  threads and rate limits (one setting, in the Performance group), and
  language model jobs on a fixed `llm` pool of one; both show their busy and
  queued jobs in the capacity panel and `/limits`. Transcription and the
  language models book one shared Workers AI Neuron budget. Telegram
  `/search` is answered before the bot's write transaction, so a slow
  full-text search holds no database lock.
- The transcript queue limit of 20 jobs now counts manual requests only
  (automatic jobs have their own limit of 100). A request for the same range,
  engine, model and language as an existing, not failed job returns that
  job. Transcript downloads also offer `text` (no timestamps) and `json`.
  The Docker images and install.sh build with the `sqlite_fts5` tag.
- S3 and FTP copies are uploaded up to `OASA_UPLOAD_PARALLEL` at a time per
  destination, and `OASA_UPLOAD_KBPS` limits all uploads to a destination
  together, on top of the per-upload `OASA_DESTINATION_KBPS`; Archive.org
  still sends one file at a time. Uploads show in the capacity panel's
  upload pools. Transcripts added to a published day afterwards
  (`late_transcripts`) need the stored rights confirmation, like the
  transcript in the day's notes, which now gives positions in hour files
  too and stays in notes rebuilt by description updates. Deleting or
  moving a time range also covers segments marked `duplicate`, and pending
  transcripts of a station under maintenance wait.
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
- Stream finder: a page scan checks 32 addresses per request (was 12) and a
  directory search 16; addresses beyond that are no longer dropped silently:
  the result reports how many were not checked, and "Check N more addresses"
  checks the next batch (`offset` in `POST /api/stream-finder`; `hint_url`
  passes the scanned page to a directory search). The same mount reached over
  http and https or on another port is shown once, preferring a working https
  address. Now-playing and station APIs are labelled as such instead of as
  failed audio, and addresses that are not audio are folded into a separate
  list. FLAC is shown with its container and "bit rate unknown". A second
  search waits up to 30 seconds for a running one before answering 429 (now
  with `Retry-After`).

- `OASA_STREAM_DIRECTORIES` accepts `onlinestream`, and its default is now
  `radio-browser,rcast,onlinestream`, so a directory search also sends the
  searched name to onlinestream.live; set the old value to opt out. The
  station form notice and the setting help name the services.
- Track list TXT downloads and Telegram `/history` and `/archives` show
  readable station-time and UTC stamps instead of raw RFC3339; the track list
  CSV gains `local_time` and `time_zone` columns at the end. Labels in the web
  interface no longer say "(UTC)" for time fields; a note and a hint under
  each field name the zone instead. The Telegram `/help` text is now built
  from one translated line per command.
- Database changes in this release: new databases and existing ones (on
  their next start) get the `go_station_options` table (per-station options,
  for now the custom User-Agent). No existing records are changed; a station
  without a row keeps the defaults. An older binary ignores the table, so a
  downgrade keeps working but records with the default User-Agents again.
  The new tables `go_observed_servers`, `go_observed_mounts`,
  `go_observed_samples`, `go_observed_titles` and `go_observed_links` are
  created at startup too. No existing records are changed. An older binary
  ignores them, so a downgrade keeps working without the observed servers;
  titles already added to stations' track histories stay there.
  `go_station_options` also gains the columns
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
  Track statistics add the columns `track_stats`, `track_stats_strip`,
  `track_stats_min_seconds` and `track_stats_ignore` to `go_station_options`
  and the cache tables `go_track_stats_daily` and `go_track_stats_days`.
  Older binaries ignore them; the cache holds only aggregates of the stored
  title changes and can be deleted at any time.
  New and existing databases also get the `go_unindexable_segments` table
  (recorded files that failed to index, with the reason and the attempt
  count), and `segments.status` may be `duplicate` for a segment wholly
  covered by a better one. An older binary ignores the table and treats
  duplicates as not completed: it hides them as this version does, but its
  retention does not delete their files.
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
  The integration of the side features adds no table or column. Copies of
  title logs to the offload destination are rows of `go_destination_uploads`
  with the new source kind `titlelog`, and the day files gain the kinds
  `summary` and `translation`. An older binary cannot copy pending `titlelog`
  rows (it reports "unknown upload source" and retries them) and lists the
  new day files without a label; nothing is lost, and the newer binary
  resumes them.
  Data and storage caps add the tables `go_usage_counters` (monthly counters
  per scope), `go_usage_alerts` (the last warning per cap), `go_usage_blocks`
  (storage caps that refuse new clips) and `go_usage_reconcile` (the daily
  bucket listing), created at startup, and the columns
  `go_station_options.storage_cap_bytes`, `storage_cap_action` and
  `data_cap_in_bytes` (added at startup; 0 and '' mean no cap). Retention
  tombstones of a storage cap have the reason `cap`. No existing row is
  changed. An older binary ignores the tables and columns, so after a
  downgrade nothing is capped or counted any more; copies a cap held stay
  pending with the "Held" message and are uploaded by the older binary.
  A database restore (`OASA_RESTORE_FROM`) now cancels the management jobs
  of the restored snapshot that were still awaiting confirmation, pending or
  running, with the error "Cancelled by a database restore"; no schema
  changes. An older binary leaves them as they are and runs them again.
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
- For FLAC and ADTS AAC segments, whose length is measured from decoded samples
  and packets respectively, the measured length now takes precedence over the
  segment manifest: a file holding less audio than its manifest span is no
  longer stretched over it, and the first segment is aligned to the end of
  its span (the
  manifest starts it at 0 even when the first packet is later). Timing does
  not rely on the span of packet timestamps.
- Recorded segments carry no tags from the source any more: the recorder's
  connection asks for no inline ICY titles (`-icy 0`) and source metadata is
  not copied (`-map_metadata -1`), so a title from connect time no longer
  appears in every segment's tags.
- Startup recovery indexes only what is missing (segments a run left
  unindexed); segments already finalized and unchanged are not probed again
  at every start.
- SQLite transactions start as `IMMEDIATE` (`_txlock=immediate`), so a
  transaction that reads and then writes waits for the busy timeout instead of
  failing with "database is locked". This includes the Telegram commands. The
  read-only `/top` and `/plays` commands, which read the track statistics for
  up to 2 seconds, are answered before the dispatcher's transaction begins, so
  they hold no write lock and do not delay indexing.

### Fixed

- FLAC segment durations are measured from decoded sample counts, including
  chained recordings and ffprobe versions with missing or inaccurate packet
  timings. Decode errors leave the original file untouched.
- ICY title connections now settle a media-time anchor during the initial
  burst and place queued titles at their audio offsets. Once the stream is
  paced, titles use their observation time instead of remaining a burst
  length too early. If the connection ends before the anchor settles, those
  estimates are marked late. HLS title ranges use plausible start dates even
  in the first playlist; segment ID3 titles use programme date/time when
  present, including across timezone changes. Ogg FLAC title-only comments
  have an additional end-to-end parsing regression test.
- FLAC segments are rewritten as standalone files when they are indexed.
  FFmpeg's segment muxer shares one encoder over the run, so every segment
  but the last had STREAMINFO total_samples 0 and no MD5, the last one had
  the whole run's count and MD5 (`flac -t` reported an MD5 mismatch), and
  the frame numbers continued across the files (ffprobe showed a start time
  of minutes or hours and no duration; players showed the wrong length). A
  finished segment is now decoded and encoded again losslessly at the same
  FLAC level into a temporary file, verified with ffprobe (duration, start
  time 0, same audio length) and, when installed, `flac -t`, and then renamed
  over the original before the index, the upload fingerprint and the tags are
  computed; the original stays when the rewrite fails. Files the index
  already knows (uploaded, verified) are never rewritten.
- Deleting a day's files on Archive.org sent the IA-S3 `DELETE`s back to
  back, with no `check_limit` and none of the upload pacing. They now go
  through the upload queue's gate: one per pass, each after `check_limit`
  (nothing is sent while the account is over its limit or the check fails),
  within the slowdown backoff, the minimum interval, the item spacing and
  the daily file cap, and each counted as a write, so the next upload waits
  for it too; a 503/429 answer backs off like an upload and rejected keys
  pause the queue. The job stays pending between the files.
- Archive.org item identifiers are checked against Archive.org's own rule
  (1 to 100 lowercase letters, digits, `-`, `_` and `.`, starting with a
  letter or digit; a daily rule's prefix at most 80) instead of accepting
  uppercase and up to 200 characters, which Archive.org would have refused
  at upload time. The publish form, the daily rule form, the API and the
  bot's `/ia_set … prefix` state the rule in their error message.
- Telegram bot review fixes:
  - Formatted replies (the code-styled last line of `/stream` and similar
    answers) go through the same send pacer as plain replies
    (`OASA_TELEGRAM_SEND_RATE`, `OASA_TELEGRAM_CHAT_RATE`); before, they
    were sent without per-chat or global spacing.
  - `/timeline ID DAY` with a malformed day answers "Invalid date; use
    YYYY-MM-DD." instead of "Invalid station ID.".
  - `/help` lists `/confirm` and `/cancel_op`, which the management flow
    already accepted.
  - `/share JOB` follows the rule of `/get` and `/day`: the 24-hour bearer
    link is only posted for an admin in a private chat with the bot and never
    while the downloads policy is `off`. Before, it was posted into any
    allowed group and ignored the policy.
  - `/backups` is admin-only, like `GET /api/backups`: the last backup time
    and size and the last failure text were shown to every allowed Telegram
    user.
- The capacity panel measures the incoming rate of a copied stream (and of
  FLAC re-encoded losslessly) from the bytes written over the last minute, so
  a FLAC recorder, whose probed bit rate is unknown, no longer shows "–" as
  incoming; the measured rate also counts toward `OASA_MAX_INPUT_KBPS`. A
  transcoded stream keeps its probed source bit rate.
- The Search section lists the stations as soon as they are loaded. Before,
  for up to ten seconds after a page load (for example after switching the
  language, which reloads the page) the station list showed "All stations"
  alone, because the search section filled it before the stations arrived.
- The web interface has a favicon (`/favicon.ico` and `/assets/favicon.svg`,
  public like the page). Before, the browser's request for it before login
  answered 401 and left an error in the console.
- The Workers AI chat provider reports a 403 that carries an authentication
  error code (10000, 10001, 9109) as a refused token ("check that it has the
  Workers AI permission"), with the Neuron reservation refunded. Before, every
  403 was reported as a model that is not free.
- The validation errors of the "Data and storage caps" form (for example
  "OASA_STORAGE_CAP must be at least 1MiB") are translated in the Hungarian
  interface. Before, they reached the page in English.
- The Hungarian interface and documentation say "átirat" for a transcript
  everywhere; a few texts (the Archive.org settings, the transcript heading)
  still said "leirat".
- Authorization fixes from a review of who may do what:
  - Non-admin users can log out and change their own password again. The
    admin-only rule for every non-GET request also caught
    `POST /api/auth/logout` and `POST /api/auth/credentials`.
  - Every password check before a protected change now uses the same rule:
    five wrong passwords in a minute lock the check for that user, and a
    confirmation never updates the last login time. Before, the protected
    settings, the storage caps form and the credential change had no lockout.
  - `GET /api/uploads` keeps the remote keys and error messages of uploads for
    admins, as `/api/destinations` and `/api/uploads/overview` already did;
    other users still see destination, source, status, grade and size.
  - With `OASA_RETENTION_DELETE=true`, turning retention on for a station or
    shortening its retention period (`POST /api/stations`,
    `POST /api/stations/{id}/settings`) needs the current password, like the
    other deletion options; the station form shows the password field only
    for such a change. Without `OASA_RETENTION_DELETE` nothing changes.
  - Lowering `OASA_STORAGE_CAP` on the settings page while the action is
    `delete-oldest` needs the current password, as it already did through
    the caps form.
- An in-process settings restart (Apply) waits for the previous run's
  recorders and background workers before the next run starts: up to 90
  seconds instead of returning after the 30-second shutdown wait, logging
  which worker or station is slow. Before, a slow worker could still run
  alongside its replacement after a restart. A plain shutdown still gives
  up after 30 seconds.
- The programme guide's `hls_id3` reader no longer stores track titles; the
  station's own title connection, which also reads HLS tags, is the single
  writer. Before, the decision depended on the title connection's state at
  the moment the reader started, so a station could get two title writers
  (duplicate titles and coverage) or none. The "Also store the stream's
  artist and title" option of the source form is gone; `track_titles` in
  stored configurations is accepted and ignored.
- Title connections (ICY, in-stream tags and HLS) follow the stream finder's
  address rules: the stream address, redirects and HLS variant or segment
  addresses must resolve to public addresses unless
  `OASA_STREAM_FINDER_ALLOW_PRIVATE` is set, checked at dial time and on
  redirects. Before, an HLS playlist or a redirect could point the title
  reader at loopback, private or link-local addresses. A station on the local
  network now needs the setting for its titles; recording is unaffected.
- The recorder's encoding decision in the station list ("Source") and the
  capacity panel is translated in Hungarian. Before, every decision other
  than an unchanged copy stayed in English, for example "flac (lossless
  re-encode of flac for continuous timestamps), level 8" for a FLAC stream.
- Review fixes for data safety and Archive.org limits:
  - Storage cap `delete-oldest` deletes nothing when deleting every
    deletable recording could not bring the usage under the cap (the space
    is used by exports, day files, the database or protected recordings);
    new recordings are refused instead. Before, every check deleted another
    batch of the oldest recordings while the cap stayed exceeded.
  - Hourly daily archives keep the local hour file and its recordings until
    every private copy (S3, FTP) of the hour is verified by checksum or by
    reading it back; a failed or size-only copy never allows deleting them.
  - An offload removal interrupted by a crash checks the remote copy again
    at startup before it deletes the local file; when the object is gone,
    the local copy stays and is uploaded again.
  - Playback, clips and exports waiting for an offload removal in progress
    give up when their request ends, instead of waiting for the removal's
    remote check.
  - The daily render hashes the day's audio before it opens its database
    transaction, so other writers do not wait on the write lock during it.
  - Archive.org: a `403` for one item (for example an item owned by another
    account) fails only that file; only `401` or a key or signature error
    pauses the queue. While `check_limit` stays over the limit nothing is
    sent: after an hour the file is deferred (pending, tried again later)
    instead of being sent anyway.
  - Archive.org: new items are put in a collection,
    `OASA_ARCHIVE_COLLECTION` (default `opensource_audio`, the community
    audio collection general uploaders may use), sent as the primary
    collection on the first upload of an item.
  - Day-file revisions are serialised, so two workers revising the same
    file cannot leave a row whose SHA-256 does not match its file.
  - The usage counters are saved once more at shutdown, after HTTP
    responses are drained and the recorders stopped, so the last incoming
    and outgoing bytes are counted.
  - `TestProcessSample` measures from a baseline, so `go test -race` of the
    recorder package no longer fails on busy machines.
- Language model and Telegram review: a language model job cut short by a
  shutdown or a settings restart goes back to the queue instead of being
  marked failed (with a failure notice in Telegram). The Telegram notice of a
  finished job is sent after the job frees the `llm` pool slot, bounded to
  2 minutes and ended by a shutdown, so the bot's pacing or a `retry_after`
  hold no longer keeps the only language model worker busy. A short-text
  translation from the web UI now takes the `llm` pool slot too (a cached one
  does not), so the provider never answers two requests at once; after 20 s
  of waiting it answers that the provider is busy. With
  `OASA_LLM_USERS=true`, answers to Telegram `/ask` questions are no longer
  listed or downloadable for users who are not admins. A Telegram command
  whose dispatch fails and is retried no longer spends its
  `OASA_TELEGRAM_RATE` token again, so it is no longer answered "Too many
  requests".
- Integration review: a status-sourced title-only station now reads the
  stream at once when its server is disabled or removed, its mount is
  unlinked or its title source becomes "stream", and when it starts while
  the status has no title or the last poll of its server failed (before, it
  could wait with no titles while still extending its title coverage).
  Status titles, fallback switches and the station's stop are serialised, so
  no title is written after the title log is closed. The track statistics
  keep their own ignore list again instead of sharing the title ignore list,
  which `OASA_STATIONS` resets for declared stations and which the station
  form and the statistics settings overwrote in turn; titles matching the
  title ignore list are still not counted. The stream finder keeps the
  onlinestream.live channel details and the server type when it folds two
  addresses of the same mount.
- Stream finder: HLS master playlists with `AVERAGE-BANDWIDTH` showed a
  corrupted bit rate (65945 and 64190 read as 6594564190 bit/s) and could pick
  the wrong best variant; attributes are now parsed whole. Latin-1 ICY names
  are no longer shown with missing letters, and a background `<video>` file
  is no longer offered as a candidate.
- Stream finder review fixes: Ogg title detection read the wrong bytes after
  any non-ASCII byte (as in every real Ogg page) and could crash the whole
  program on a chained Ogg stream; it now searches the original bytes and
  checks bounds first. A scanned page is used to rank directory hits only for
  the same station and only when the search is about that site, and the
  result says so. An https address on another port replaces a working http
  stream only when it probes as the same format. The finder's buttons are
  disabled while a request runs, and a later batch no longer replaces the
  notes of earlier ones or claims that the page has no stream. Directory
  stations of different countries that share a name are no longer merged
  into one group; a group set by a directory survives http/https folding.
  `/listen/`, `/live/`, `/stream/` and `/radio/` links are followed as player
  pages. A station API whose base address and path appear separately in a
  script (`RestApiUrl` plus `"/api/..."`) is read, and JSON replies found
  while following links are read for streams too (tested with local
  fixtures only). **Use** no longer fills an address fragment or host name
  as the station name. Names such as `Hit.FM` or `Radio.Record` are searched
  as names, not as domains.

- Title logging (tracks):
  - An ICY title ending in a backslash (`StreamTitle='C:\';StreamUrl='';`)
    keeps its backslash; the quote before the next key always closes the
    value. A NUL inside an ICY block no longer cuts the title there: only the
    trailing padding is cut, and NULs and control characters inside are
    removed. The block still ends at the first NUL after a closed value, so
    stale text a server leaves in a reused buffer never reaches the title.
  - A database that cannot be written no longer ends the title connection:
    titles keep going to the text file and the retry queue, the coverage row
    is created at a later checkpoint, and a failed link, address or merge
    update is logged (once a minute) instead of dropping the connection.
    A coverage row created late still gets the carried title and the
    back-dated start of burst titles.
  - A cleared title ends the previous track in every source, not only ICY:
    empty ID3 title frames (in-band and in HLS segments), an HLS
    `EXT-X-DATERANGE` with an empty `X-TITLE` or `X-ARTIST`, and a new Ogg
    chain without `TITLE`/`ARTIST`. A cut or partial Ogg comment block (a
    large cover picture, a lost page) is not read as a cleared title. A
    station that has never sent a title gets no lone `-` entry.
  - A stream that cannot carry titles is retried every 10 minutes instead
    of being re-opened every 30 seconds; a single such answer (a failover
    or maintenance page) only gets the normal backoff, and the 10 minutes
    apply from the third in a row.
  - Every line of the title text file is fsynced within 10 seconds even when
    nothing follows it; after a failed write (a full disk) the file is
    reopened and the torn line closed. The directory entry of a new day file
    (and a new `metadata` directory) is fsynced too. Metadata log lines never
    show URL credentials, also when a password holds an unencoded `@`.
  - `title_order=auto` (Europa 2): the two versions of a song are merged
    also when they differ in punctuation or `&` versus "and" ("PANIC AT THE
    DISCO - HIGH HOPES" and "High Hopes - Panic! At The Disco"), so a song
    is no longer logged twice with artist and title swapped. The order
    learned from such a pair is used for titles that come without a version
    in capitals, and is read back from the database after a restart; the very
    first title of a new station (connected mid-song) can still be split in
    the default artist-title order.
  - The text file, the title log downloads and the TXT track export write
    `Artist - Title` from the stored artist and title when the text was
    split, so the order setting applies to them (before, the raw text was
    written, e.g. "Perfect Man - Teddy Swims"). A line that another version
    of the same song may still replace (a version in capitals, or any title
    under `auto`) is written about 6 seconds late, so the file and the
    downloads rendered from the database stay equal.
  - Ogg and ID3 `TITLE` values such as "DJ Bobo - Freedom" without an
    `ARTIST` are split into artist and title like ICY titles.
  - HLS: of the titles already listed in the first playlist only the one
    playing at connect is stored; titles that had ended are no longer
    stamped at the connect time as 1 ms tracks.
  - Track exports are named `<slug>-<YYYY-MM-DD or all>-tracks.<ext>`
    instead of `tracks.<ext>`, accept `format=tracklist|timestamps` (with a
    `date`, the day's title log) and `bom=1`, and the TXT export cleans
    control characters and tabs of older rows.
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
