# OASA on cloud container platforms

`Dockerfile.cloud` builds one image with the worker and `oasa-frontend`:

- the worker records and listens on `127.0.0.1:8000` inside the container;
- `oasa-frontend` serves the platform's public port (`$PORT`, default 8080),
  proxies the web interface to the worker and relays Telegram webhooks;
- the entrypoint generates the internal secrets, enables secure cookies (the
  platform terminates TLS) and locks this wiring
  (`OASA_LOCKED_SETTINGS`), so the settings page cannot break it.

Specs: [cloudrun.yaml](cloudrun.yaml) (Google Cloud Run) and
[do-app.yaml](do-app.yaml) (DigitalOcean App Platform).

For free hosting options (Oracle Always Free VM, Telegram long polling,
Cloudflare Workers, free storage) see [../FREE-HOSTING.md](../FREE-HOSTING.md).

## Priorities in the cloud

1. **Telegram bot first.** Configure everything as environment attributes in
   the platform console: `OASA_TELEGRAM_TOKEN` (as a secret),
   `OASA_TELEGRAM_USERS`, `OASA_TELEGRAM_CHATS` and `OASA_TELEGRAM_ADMINS` (the
   whitelist of numeric Telegram IDs), `OASA_TELEGRAM_ALERT_CHATS`.
   `OASA_TELEGRAM_MODE=polling` needs no webhook at all. The web interface
   also works (log in with `OASA_ADMIN_ID`/`OASA_ADMIN_PASSWORD`), but
   exchanging credentials is easier through the bot.
2. **Archive.org first.** Without lasting storage the database and recordings
   are lost on every restart or redeploy. Declare stations in `OASA_STATIONS`
   so they come back at each start, and archive every finished day to
   Archive.org:

   ```json
   [{"slug": "vaporwaves", "name": "Vaporwaves",
     "url": "https://ice2.somafm.com/vaporwaves-128-aac",
     "archive": {"upload": true, "item_prefix": "my-vaporwaves",
                 "rights_confirmed": true, "delete_recordings": true}}]
   ```

   Station fields: `slug`, `name`, `url`, optional `description`,
   `profile` (default `copy`; with `legacy` also `mode`, `transcode_codec`
   and `bitrate`), `segment_minutes` (default 5), `record`
   (default true; `false` does not start the station, but a start or stop
   requested in the interface counts), `user_agent` (optional custom
   User-Agent for the stream server, at most 256 printable ASCII
   characters; empty means the defaults;
   replaced at every start like the other fields), `timezone` (IANA name
   such as `Europe/Budapest`, default `UTC`; display only, daily archive days
   stay UTC; omitted resets it to UTC at every start), `location`
   (`{"name": "Budapest", "country": "HU", "lat": 47.5, "lon": 19.04}`, all
   parts optional, coordinates both or neither; omitted resets it to none).
   Archive fields: `format` (`auto` default, `original`,
   `flac`), `first_day` (default: the first start; for an uploading station an
   earlier day counts only when the value was changed), `upload`,
   `item_prefix` and `rights_confirmed: true` (uploads are **public**),
   `keep_day_files` (default false: day files are removed after Archive.org
   verified them), `delete_recordings` (deletes the day's recordings after a
   verified upload; also needs `OASA_RETENTION_DELETE=true`).
3. **Cost first.** The defaults avoid paid CPU and storage: recording copies
   the stream (no re-encoding), days are archived in the recorded codec
   (`auto`), day files and — if allowed — recordings are deleted once
   Archive.org has verified them. Archive.org storage is free.

## Without a disk: backups, restore and offload

To keep the database and every recording without a volume, declare a
private destination in the environment (`OASA_S3_ENDPOINT`,
`OASA_S3_BUCKET`, `OASA_S3_ACCESS_KEY`, `OASA_S3_SECRET_KEY`, or the
`OASA_FTP_*` settings) and set:

- `OASA_BACKUP_DESTINATION=s3` and `OASA_BACKUP_KEY` (at least 32
  characters, a platform secret; without it the backups cannot be used) and
  `OASA_BACKUP_INTERVAL=1h`;
- `OASA_RESTORE_FROM=s3`: a new container without a database restores the
  newest backup before it starts, and re-indexes the segments uploaded after
  it;
- `OASA_OFFLOAD_DESTINATION=s3`, `OASA_OFFLOAD_DELETE_LOCAL=true` and
  `OASA_OFFLOAD_LOCAL_KEEP=15m`: every segment is copied right after
  recording and removed locally 15 minutes later; playing or exporting old
  audio downloads it back.

The commented entries in `cloudrun.yaml` and `do-app.yaml` show this setup.
Costs: playback, clips, daily re-renders and the re-index download from the
bucket (egress and requests); a provider with free egress (Cloudflare R2)
suits heavy playback. Keep one OASA per bucket prefix and keep the bucket
private. Details:
[backups and offload](../../docs/experimental-go.md#backups-and-offload).

## Limits — read before deploying

- **One instance, always on.** Recording needs a single running instance
  with CPU allocated all the time (`minScale`/`maxScale` 1, no CPU
  throttling). Two instances would record twice into separate databases;
  scale-to-zero stops recording.
- **Unarchived audio is at risk.** Without offload, everything not yet
  verified on Archive.org (the current day plus the grace period) is lost
  when the container restarts without a volume. On Cloud Run the container
  file system lives in memory: size memory for one day of recordings plus the
  day file (about 1.4 GB per day for a 128 kbit/s station) or mount a volume.
  With segment offload (below), at most the segment being recorded plus the
  upload backlog is at risk, and ICY metadata since the last database backup
  is lost on a restart.
- **Settings saved in the web interface** are stored in the database and are
  lost with it unless database backups are on; use environment attributes for
  anything that must survive.
- **Per-IP limits count the platform's proxy** unless
  `OASA_FRONTEND_TRUSTED_PROXIES` names the addresses it connects from. Without
  it a stranger's failed logins can keep everyone from logging in for a minute
  at a time, and `OASA_SHARE_RATE` applies to all visitors together. The right
  ranges for Cloud Run and App Platform have not been checked, so none are
  preset; see
  [Hybrid frontend](../../docs/experimental-go.md#hybrid-frontend-and-telegram).
- Telegram webhooks through the frontend work for a bot configured in the
  environment or in Settings → Telegram, in `webhook` mode; register them in
  Settings → Telegram. A container that starts with `OASA_TELEGRAM_TOKEN`,
  `OASA_TELEGRAM_SECRET` and webhook mode in its environment keeps checking
  that secret: after changing the webhook secret in Settings, change the
  variable too, otherwise Telegram gets 403.
- Not tested on the real platforms during development: the image was built
  and run locally with Docker.
