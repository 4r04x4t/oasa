// Package settings lists every runtime setting of the worker, with its type,
// default and how carefully it must be handled. The effective value of a
// setting is, in order: the value saved in the web interface, the process
// environment, the default. OASA_STORAGE and the first-administrator
// variables are bootstrap values and only come from the environment.
package settings

import (
	"strings"

	"onlineaudiostreamarchiver/internal/i18n"
)

// Kind is how a value is edited and validated in the interface.
type Kind string

const (
	Text     Kind = "text"
	Bool     Kind = "bool"
	Number   Kind = "number"
	Choice   Kind = "choice"
	Duration Kind = "duration"
	List     Kind = "list"
	Secret   Kind = "secret"
	// Size is an amount of bytes such as 512MiB or 9GB.
	Size Kind = "size"
	// Order is a selection from Choices whose order matters, each at most
	// once, separated by commas. A List with Choices is one without order.
	Order Kind = "order"
)

// Definition describes one setting.
type Definition struct {
	Key     string   `json:"key"`
	Group   string   `json:"group"`
	Label   string   `json:"label"`
	Help    string   `json:"help"`
	Kind    Kind     `json:"kind"`
	Default string   `json:"default"`
	Choices []string `json:"choices,omitempty"`
	// Min and Max are the smallest and largest value that startup accepts,
	// written like the value itself ("0", "15m", "64MiB"); empty: no limit.
	Min string `json:"min,omitempty"`
	Max string `json:"max,omitempty"`
	// Step of a Number: empty for whole numbers, "any" for decimals.
	Step string `json:"step,omitempty"`
	// Example is a sample value in no particular language.
	Example string `json:"example,omitempty"`
	// Advanced settings are for tuning; the interface folds them away while
	// they have their default. Bootstrap settings are never advanced.
	Advanced bool `json:"advanced,omitempty"`
	// Multiline values are JSON; they are saved as one line.
	Multiline bool `json:"multiline,omitempty"`
	// Live settings take effect when they are saved, without a restart.
	Live bool `json:"live,omitempty"`
	// Sensitive settings weaken protection, run programs, expose data or
	// hold credentials; changing them requires the current password.
	Sensitive bool `json:"sensitive"`
	// Bootstrap settings are read from the environment only.
	Bootstrap bool `json:"bootstrap"`
}

// Definitions in the order the interface shows them.
var Definitions = []Definition{
	{Key: "OASA_STORAGE", Group: "General", Label: "Data directory", Kind: Text, Bootstrap: true,
		Help: "Recordings, exports and the database (which also stores these settings). Set only in the environment."},
	{Key: "OASA_LOCKED_SETTINGS", Group: "General", Label: "Settings locked to the environment", Kind: Text, Bootstrap: true,
		Help: "Comma-separated settings that always come from the environment and cannot be changed here (the cloud image locks its own wiring)."},
	{Key: "OASA_LISTEN", Group: "General", Label: "Listen address", Kind: Text, Default: "127.0.0.1:8000", Sensitive: true,
		Help: "Loopback address and port of the web interface. After applying, the interface moves to the new address."},
	{Key: "OASA_LANGUAGE", Group: "General", Label: "Default language", Kind: Choice, Default: i18n.English, Choices: i18n.Codes(),
		Help: "Language of the bot, alerts and the default of the web interface."},
	{Key: "OASA_AUTOSTART", Group: "General", Label: "Start old stations at startup", Kind: Bool, Default: "true",
		Help: "Starts stations marked for automatic start that have no saved start or stop request."},
	{Key: "OASA_PUBLIC_URL", Group: "General", Label: "Public HTTPS address", Kind: Text, Example: "https://radio.example.org", Sensitive: true,
		Help: "HTTPS origin under which the interface is reachable through a reverse proxy; used in bot links and for the Telegram webhook."},
	{Key: "OASA_SECURE_COOKIES", Group: "General", Label: "Secure cookies (HTTPS only)", Kind: Bool, Default: "false", Sensitive: true,
		Help: "Required behind an HTTPS reverse proxy and for the hybrid frontend."},
	{Key: "OASA_FFMPEG", Group: "Recording", Label: "FFmpeg program", Kind: Text, Advanced: true, Default: "ffmpeg", Sensitive: true,
		Help: "Name or path of the FFmpeg executable."},
	{Key: "OASA_FFPROBE", Group: "Recording", Label: "ffprobe program", Kind: Text, Advanced: true, Default: "ffprobe", Sensitive: true,
		Help: "Name or path of the ffprobe executable."},
	{Key: "OASA_ENCODER_EFFORT", Group: "Recording", Label: "Encoder effort", Kind: Choice, Choices: []string{"auto", "0", "1", "2", "3", "4", "5", "6", "7", "8", "9", "10"}, Default: "auto",
		Help: "auto (measured at startup) or a fixed Opus compression level from 0 to 10."},
	{Key: "OASA_MAX_RECORDERS", Group: "Recording", Label: "Most recorders at once", Kind: Number, Min: "0", Max: "1000000", Default: "0",
		Help: "0 to 1000000; 0 means no limit. Running recordings are never stopped by a limit."},
	{Key: "OASA_MAX_RECORDER_CPU", Group: "Recording", Label: "Recorder CPU limit (% of all cores)", Kind: Number, Min: "0", Max: "100", Step: "any", Default: "80",
		Help: "0 to 100. No new recorder starts while the running ones use more; 0 disables the limit."},
	{Key: "OASA_MAX_INPUT_KBPS", Group: "Recording", Label: "Incoming bandwidth limit (kbit/s)", Kind: Number, Min: "0", Max: "1000000", Default: "0",
		Help: "0 to 1000000. Total probed source bit rate; 0 means no limit."},
	{Key: "OASA_DEFAULT_SEGMENT_MINUTES", Group: "Recording", Label: "Segment length of a new station (minutes)", Kind: Number, Min: "1", Max: "60", Default: "30",
		Help: "1 to 60. The value the station form starts with; existing stations keep theirs."},
	{Key: "OASA_CLIP_FORMAT", Group: "Recording", Label: "Default clip format", Kind: Choice, Choices: []string{"mp3", "opus", "flac", "copy"}, Default: "mp3",
		Help: "mp3, opus, flac or copy (the original, not re-encoded). Chosen first in the clip form and used by bot and search clips that name no format; where the original cannot be used, they are MP3."},
	{Key: "OASA_TITLE_TRACKING", Group: "Recording", Label: "Collect song titles while recording", Kind: Bool, Default: "true",
		Help: "On or off. Off opens no second connection to recorded streams, which saves that traffic; titles-only stations are not affected."},
	{Key: "OASA_STALL_TIMEOUT", Group: "Recording", Label: "Restart a recording that stopped growing after", Kind: Duration, Min: "20s", Max: "10m", Advanced: true, Default: "45s",
		Help: "20s to 10m. A recorder whose files do not grow for this long is ended and connects again. This is for a source that stays connected without sending usable audio; one that goes silent is noticed after about 15 seconds whatever is set here."},
	{Key: "OASA_RECORDING_ALERT_GRACE", Group: "Recording", Label: "Extra wait before a recording alert", Kind: Duration, Min: "1m", Max: "24h", Advanced: true, Default: "2m",
		Help: "1m to 24h. A station is reported after two segment lengths plus this time without a new finished file."},
	{Key: "OASA_DISK_MIN_FREE", Group: "Storage", Label: "Minimum free space", Kind: Text, Example: "20GiB",
		Help: "For example 20GiB or 10%; a size is at least 1MiB. Empty: 1 GiB or 5%, whichever is larger."},
	{Key: "OASA_DISK_WARNING_HOURS", Group: "Storage", Label: "Warn when the disk fills within (hours)", Kind: Number, Min: "0", Max: "720", Advanced: true, Default: "72",
		Help: "0 to 720. 0 turns this projected warning off; the minimum free space still warns."},
	{Key: "OASA_DEFAULT_RETENTION_DAYS", Group: "Storage", Label: "Retention of a new station (days)", Kind: Number, Min: "1", Max: "3650", Default: "30",
		Help: "1 to 3650. The value the station form starts with; existing stations keep theirs."},
	{Key: "OASA_RETENTION_DELETE", Group: "Storage", Label: "Allow retention to delete recordings", Kind: Bool, Default: "false", Sensitive: true,
		Help: "Without it, retention only previews. When enabled, retention removes local segments only after verifying an offloaded copy; the remote copy and index remain."},
	{Key: "OASA_ARCHIVE_INDEXES", Group: "Storage", Label: "Archive indexes, metadata files and tags", Kind: Bool, Default: "true",
		Help: "Writes an archive index per station (JSON, CSV, HTML), track, programme and CUE files next to each archived day, and tags into FLAC and MP3 day files and clips. They are uploaded only where a daily archive rule allows it."},
	{Key: "OASA_STREAM_FINDER", Group: "Stream finder", Label: "Stream finder", Kind: Bool, Default: "true",
		Help: "Scan web pages and directories for stream addresses in the station form."},
	{Key: "OASA_STREAM_DIRECTORIES", Group: "Stream finder", Label: "Directories to search", Kind: Order, Choices: []string{"radio-browser", "rcast", "onlinestream"}, Default: "radio-browser,rcast,onlinestream",
		Help: "radio-browser, rcast, onlinestream (comma-separated) or none. The searched name is sent to these services."},
	{Key: "OASA_STREAM_FINDER_ALLOW_PRIVATE", Group: "Stream finder", Label: "Allow local and private network addresses", Kind: Bool, Advanced: true, Default: "false", Sensitive: true,
		Help: "Lets admins probe addresses inside your network, and lets the title connections and the server observer reach local stations; enable only with trusted administrators."},
	{Key: "OASA_SCRAPER_USER_AGENT", Group: "Stream finder", Label: "User-Agent for web scraping", Kind: Text, Advanced: true, Example: "my-radio-archive/1.0",
		Help: "Sent when OASA reads web pages: station page scans, programme guide pages and feeds, and the radio-browser, rcast and onlinestream.live directories (radio-browser asks for a descriptive application name). Empty uses the built-in names; a station's or programme source's own User-Agent takes precedence."},
	{Key: "OASA_ONLINESTREAM_USER_AGENT", Group: "Stream finder", Label: "User-Agent for onlinestream.live", Kind: Text, Advanced: true, Example: "my-radio-archive/1.0",
		Help: "Sent only to the onlinestream.live directory. Empty: the general web-scraping User-Agent if set, otherwise oasa-stream-finder/1.0."},
	{Key: "OASA_EPG", Group: "Programme guide", Label: "Programme guide", Kind: Bool, Default: "true",
		Help: "Refreshes the programme sources set for stations. Nothing is fetched until a source is added."},
	{Key: "OASA_EPG_REFRESH", Group: "Programme guide", Label: "Default refresh interval", Kind: Duration, Min: "15m", Max: "168h", Default: "6h",
		Help: "How often web page, iCalendar and XMLTV sources are fetched, from 15m to 168h; a source can set its own."},
	{Key: "OASA_EPG_DAYS_AHEAD", Group: "Programme guide", Label: "Days ahead", Kind: Number, Min: "0", Max: "14", Advanced: true, Default: "2",
		Help: "Future days kept from each fetch, 0 to 14. Addresses with {date} are fetched once per day."},
	{Key: "OASA_EPG_RETRY_MAX", Group: "Programme guide", Label: "Longest wait after failed fetches", Kind: Duration, Min: "15m", Max: "168h", Advanced: true, Default: "24h",
		Help: "15m to 168h. A failing guide source is tried again after 15 minutes, doubling per failure up to this wait."},
	{Key: "OASA_EPG_CLIP_PADDING", Group: "Programme guide", Label: "Extra seconds around programme clips", Kind: Number, Min: "0", Max: "600", Default: "0",
		Help: "0 to 600 seconds added before and after a programme that is clipped from the guide or the bot. The added time must be recorded too."},
	{Key: "OASA_EPG_ALLOW_PRIVATE", Group: "Programme guide", Label: "Allow local and private network addresses", Kind: Bool, Advanced: true, Default: "false", Sensitive: true,
		Help: "Lets programme sources and HLS ID3 reading reach addresses inside your network; enable only with trusted administrators."},
	{Key: "OASA_ARCHIVE_ACCESS_KEY", Group: "Archive.org", Label: "Archive.org access key", Kind: Secret, Sensitive: true,
		Help: "S3-style key from archive.org/account/s3.php. Uploads to Archive.org are public."},
	{Key: "OASA_ARCHIVE_SECRET_KEY", Group: "Archive.org", Label: "Archive.org secret key", Kind: Secret, Sensitive: true},
	{Key: "OASA_ARCHIVE_DAILY_GRACE", Group: "Archive.org", Label: "Daily archive delay after the day ends", Kind: Duration, Min: "0s", Max: "48h", Advanced: true, Default: "2h",
		Help: "A duration from 0s to 48h, e.g. 2h."},
	{Key: "OASA_ARCHIVE_UPDATE_DAYS", Group: "Archive.org", Label: "Keep uploaded days up to date for (days)", Kind: Number, Min: "0", Max: "365", Default: "14",
		Help: "Uploaded days this recent get description updates and later files when their rule allows it; 0 to 365, 0 turns this off."},
	{Key: "OASA_ARCHIVE_METADATA_LIMIT", Group: "Archive.org", Label: "Archive.org description updates per 24 hours", Kind: Number, Min: "0", Max: "1000", Advanced: true, Default: "50",
		Help: "0 to 1000. Across all items, at most one per minute and one per item per hour; 0 turns description updates off (hourly days then keep their interim description)."},
	{Key: "OASA_ARCHIVE_HOUR_GRACE", Group: "Archive.org", Label: "Hourly upload delay after the hour ends", Kind: Duration, Min: "0s", Max: "6h", Advanced: true, Default: "15m",
		Help: "A duration from 0s to 6h, e.g. 15m. Stations with longer segments wait until the segment crossing the end of the hour is finished."},
	{Key: "OASA_ARCHIVE_MIN_INTERVAL", Group: "Archive.org", Label: "Minimum time between Archive.org uploads", Kind: Duration, Min: "0s", Max: "1h", Advanced: true, Default: "30s",
		Help: "A duration from 0s to 1h, e.g. 30s. Uploads always run one at a time."},
	{Key: "OASA_ARCHIVE_ITEM_SPACING", Group: "Archive.org", Label: "Minimum time between writes to the same Archive.org item", Kind: Duration, Min: "0s", Max: "6h", Advanced: true, Default: "2m",
		Help: "A duration from 0s to 6h, e.g. 2m. Archive.org processes the tasks of one item one after another."},
	{Key: "OASA_ARCHIVE_VERIFY_DEADLINE", Group: "Archive.org", Label: "Give up verifying an upload after", Kind: Duration, Min: "1h", Max: "336h", Advanced: true, Default: "24h",
		Help: "1h to 336h. An upload that Archive.org still does not list by then is marked failed."},
	{Key: "OASA_ARCHIVE_DAILY_FILE_CAP", Group: "Archive.org", Label: "Archive.org uploads per UTC day", Kind: Number, Min: "1", Max: "4500", Advanced: true, Default: "1000",
		Help: "Files per UTC day, 1 to 4500; Archive.org allows at most 5,000 per uploader and day. Further files wait for the next day."},
	{Key: "OASA_ARCHIVE_MIN_KBPS", Group: "Archive.org", Label: "Slowest Archive.org upload speed assumed (kbit/s)", Kind: Number, Min: "8", Max: "1000000", Advanced: true, Default: "200",
		Help: "8 to 1000000. An upload may take 6 hours, or longer when the file would need more at this speed; lower it for a slow uplink."},
	{Key: "OASA_ARCHIVE_COLLECTION", Group: "Archive.org", Label: "Archive.org collection for new items", Kind: Text, Default: "opensource_audio",
		Help: "The collection new items are put in. General uploaders may only use community collections such as opensource_audio; use your own once Archive.org has created it for you."},
	{Key: "OASA_ARCHIVE_SUBJECTS", Group: "Archive.org", Label: "Archive.org subjects (keywords) of day items", Kind: List, Default: "radio,radio recording",
		Help: "1 to 9 keywords of at most 200 bytes each, separated by commas; the station name is always added. A change is also written to uploaded days that are kept up to date."},
	{Key: "OASA_ARCHIVE_EXTRA_METADATA", Group: "Archive.org", Label: "Extra metadata fields for new Archive.org items", Kind: List, Example: "creator=My Radio Archive, language=hun",
		Help: "Up to 4 entries of the form name=value, e.g. creator=My Radio Archive, language=hun. They are set when an item is created."},
	{Key: "OASA_ARCHIVE_REMOTE_DELETE", Group: "Archive.org", Label: "Allow deleting files on Archive.org", Kind: Bool, Default: "false", Sensitive: true,
		Help: "Lets admins delete a day's uploaded files from Archive.org with their password. The item page and metadata remain. Cannot be undone."},
	{Key: "OASA_S3_ENDPOINT", Group: "Storage destinations", Label: "S3 address", Kind: Text, Example: "https://s3.eu-central-1.amazonaws.com", Sensitive: true,
		Help: "HTTPS address of the S3-compatible service, e.g. https://s3.eu-central-1.amazonaws.com or https://ACCOUNT.r2.cloudflarestorage.com. Plain http only for local addresses (MinIO)."},
	{Key: "OASA_S3_REGION", Group: "Storage destinations", Label: "S3 region", Kind: Text, Example: "eu-central-1",
		Help: "Empty: taken from the address (auto for R2 and Google, us-east-1 otherwise)."},
	{Key: "OASA_S3_BUCKET", Group: "Storage destinations", Label: "S3 bucket", Kind: Text, Example: "my-radio-archive", Sensitive: true,
		Help: "Keep the bucket private; OASA never makes objects public."},
	{Key: "OASA_S3_PREFIX", Group: "Storage destinations", Label: "S3 name prefix", Kind: Text, Default: "oasa",
		Help: "Folder-like prefix of every object name, e.g. oasa."},
	{Key: "OASA_S3_ACCESS_KEY", Group: "Storage destinations", Label: "S3 access key", Kind: Secret, Sensitive: true,
		Help: "Key with read, write, list and delete rights on this bucket only."},
	{Key: "OASA_S3_SECRET_KEY", Group: "Storage destinations", Label: "S3 secret key", Kind: Secret, Sensitive: true},
	{Key: "OASA_S3_ADDRESSING", Group: "Storage destinations", Label: "S3 addressing", Kind: Choice, Advanced: true, Default: "auto", Choices: []string{"auto", "path", "virtual"},
		Help: "auto: virtual-host style on AWS, path style elsewhere (MinIO needs path style)."},
	{Key: "OASA_S3_STORAGE_CLASS", Group: "Storage destinations", Label: "S3 storage class", Kind: Text, Advanced: true, Example: "STANDARD_IA",
		Help: "Empty: the bucket default. E.g. STANDARD_IA on AWS for cheaper long-term storage. The r2-free cap preset needs the standard class."},
	{Key: "OASA_S3_VERIFY", Group: "Storage destinations", Label: "S3 verification", Kind: Choice, Advanced: true, Default: "head", Choices: []string{"head", "download"},
		Help: "head: size and checksum from the object's headers (no download). download: reads every copy back, which may cost egress."},
	{Key: "OASA_FTP_URL", Group: "Storage destinations", Label: "FTP server address", Kind: Text, Example: "ftp://ftp.example.org/oasa", Sensitive: true,
		Help: "ftp://host[:port]/folder, without the user name and password."},
	{Key: "OASA_FTP_USER", Group: "Storage destinations", Label: "FTP user name", Kind: Text, Sensitive: true},
	{Key: "OASA_FTP_PASSWORD", Group: "Storage destinations", Label: "FTP password", Kind: Secret, Sensitive: true},
	{Key: "OASA_FTP_TLS", Group: "Storage destinations", Label: "FTP encryption", Kind: Choice, Advanced: true, Default: "explicit", Choices: []string{"explicit", "none"}, Sensitive: true,
		Help: "explicit: AUTH TLS, required for the login and every transfer. none: plain FTP, which sends the password and the audio unencrypted."},
	{Key: "OASA_FTP_CERT_SHA256", Group: "Storage destinations", Label: "FTP certificate fingerprint (SHA-256)", Kind: Text, Advanced: true, Sensitive: true,
		Help: "Only for servers with a self-signed certificate: 64 hexadecimal digits of the certificate's SHA-256."},
	{Key: "OASA_FTP_VERIFY", Group: "Storage destinations", Label: "FTP verification", Kind: Choice, Advanced: true, Default: "size", Choices: []string{"size", "download"},
		Help: "size: compares the file size only and never allows deleting local files. download: reads every copy back and compares the checksum."},
	{Key: "OASA_DESTINATION_KBPS", Group: "Storage destinations", Label: "Upload bandwidth limit for S3 and FTP (kbit/s)", Kind: Number, Min: "0", Max: "10000000", Advanced: true, Default: "0",
		Help: "0 to 10000000; 0 means no limit. Applies to each upload on its own and keeps uploads from slowing down live recording; OASA_UPLOAD_KBPS limits all uploads to one destination together."},
	{Key: "OASA_BACKUP_DESTINATION", Group: "Backups and offload", Label: "Backup destination", Kind: Choice, Choices: []string{"", "s3", "ftp"}, Sensitive: true,
		Help: "Storage destination (s3 or ftp) for database backups; empty turns backups off. The backup contains password hashes and saved credentials, so it is always encrypted."},
	{Key: "OASA_BACKUP_KEY", Group: "Backups and offload", Label: "Backup encryption key", Kind: Secret, Sensitive: true,
		Help: "At least 32 characters. Without this key the backups cannot be restored; keep a copy outside OASA. For automatic restore it must also be set in the environment."},
	{Key: "OASA_BACKUP_INTERVAL", Group: "Backups and offload", Label: "Backup interval", Kind: Duration, Min: "15m", Max: "168h", Default: "6h",
		Help: "From 15m to 168h. An unchanged database is not uploaded again."},
	{Key: "OASA_BACKUP_KEEP", Group: "Backups and offload", Label: "Backups to keep", Kind: Number, Min: "2", Max: "365", Default: "7", Sensitive: true,
		Help: "From 2 to 365; older backups at the destination are deleted."},
	{Key: "OASA_BACKUP_ON_SHUTDOWN", Group: "Backups and offload", Label: "Back up when stopping", Kind: Bool, Advanced: true, Default: "true",
		Help: "Best effort, within the shutdown time limit."},
	{Key: "OASA_RESTORE_FROM", Group: "Backups and offload", Label: "Restore from at startup", Kind: Text, Bootstrap: true,
		Help: "s3 or ftp, or s3:backups/… for a given backup, or s3:config to import only the configuration. Used only when the data directory has no database; the destination must be configured in the environment."},
	{Key: "OASA_OFFLOAD_DESTINATION", Group: "Backups and offload", Label: "Offload destination", Kind: Choice, Choices: []string{"", "s3", "ftp"}, Sensitive: true,
		Help: "Storage destination (s3 or ftp); each finalized segment is copied there right after indexing. Use a private bucket or server."},
	{Key: "OASA_OFFLOAD_BACKFILL", Group: "Backups and offload", Label: "Also offload older recordings", Kind: Bool, Advanced: true, Default: "false",
		Help: "Uploads every existing segment too; this can take long and cost storage and requests."},
	{Key: "OASA_OFFLOAD_DELETE_LOCAL", Group: "Backups and offload", Label: "Delete local copies after offload", Kind: Bool, Default: "false", Sensitive: true,
		Help: "For servers without lasting storage. Copies needed by unfinished clips, transcripts, uploads or daily archives are kept. Remote-only audio is downloaded again when played or exported."},
	{Key: "OASA_OFFLOAD_LOCAL_KEEP", Group: "Backups and offload", Label: "Keep local copies for", Kind: Duration, Min: "0s", Max: "720h", Advanced: true, Default: "1h",
		Help: "From 0s to 720h after the end of the segment; recent audio plays without downloads."},
	{Key: "OASA_OFFLOAD_CACHE", Group: "Backups and offload", Label: "Space for downloaded segments", Kind: Size, Min: "64MiB", Max: maxSize, Advanced: true, Default: "1GiB",
		Help: "At least 64MiB, for example 512MiB; downloaded copies are removed when they are older than OASA_OFFLOAD_CACHE_KEEP, or earlier when this is exceeded."},
	{Key: "OASA_OFFLOAD_CACHE_KEEP", Group: "Backups and offload", Label: "Keep downloaded segments for", Kind: Duration, Min: "1m", Max: "720h", Advanced: true, Default: "1h",
		Help: "1m to 720h. Older downloaded copies are removed, or earlier when the space for them is used up."},
	{Key: "OASA_OFFLOAD_BACKLOG_ALERT", Group: "Backups and offload", Label: "Report offload as behind after", Kind: Duration, Min: "5m", Max: "168h", Advanced: true, Default: "1h",
		Help: "5m to 168h. How long the oldest segment may wait for upload before the state and the alert say that offload is behind."},
	{Key: "OASA_OFFLOAD_DELETE_REMOTE", Group: "Backups and offload", Label: "Delete offloaded copies with the recordings", Kind: Bool, Advanced: true, Default: "false", Sensitive: true,
		Help: "When manual deletion removes recordings, also delete their offloaded copies. Retention, storage-cap and daily cleanup keep remote copies and indexes. Remote deletion cannot be undone."},
	{Key: "OASA_WHISPER_CLI", Group: "Transcription", Label: "whisper.cpp program", Kind: Text, Example: "/usr/local/bin/whisper-cli", Sensitive: true,
		Help: "Path of whisper-cli for local transcription; together with the model."},
	{Key: "OASA_WHISPER_MODEL", Group: "Transcription", Label: "whisper.cpp model file", Kind: Text, Example: "/var/lib/whisper/ggml-large-v3-turbo.bin"},
	{Key: "OASA_WHISPER_THREADS", Group: "Transcription", Label: "whisper.cpp threads", Kind: Number, Min: "1", Max: "256", Advanced: true, Example: "4",
		Help: "1 to 256; empty lets whisper.cpp decide."},
	{Key: "OASA_TRANSCRIBE_API_URL", Group: "Transcription", Label: "External transcription API (HTTPS)", Kind: Text, Example: "https://api.openai.com/v1/audio/transcriptions", Sensitive: true,
		Help: "OpenAI-compatible /v1/audio/transcriptions endpoint. The selected audio is sent to this provider."},
	{Key: "OASA_TRANSCRIBE_API_KEY", Group: "Transcription", Label: "External transcription API key", Kind: Secret, Sensitive: true},
	{Key: "OASA_TRANSCRIBE_API_MODEL", Group: "Transcription", Label: "External transcription model", Kind: Text, Example: "whisper-1"},
	{Key: "OASA_TRANSCRIBE_ENGINES", Group: "Transcription", Label: "Automatic engine order", Kind: Order, Choices: []string{"whisper-local", "workers-ai", "openai-api"}, Default: "whisper-local,workers-ai",
		Help: "Engines tried in order for automatic transcripts: whisper-local, workers-ai, openai-api. The first configured engine with budget left wins. The paid openai-api is used only when listed here and allowed below."},
	{Key: "OASA_TRANSCRIBE_API_AUTO", Group: "Transcription", Label: "Allow the paid API in automatic selection", Kind: Bool, Advanced: true, Default: "false", Sensitive: true,
		Help: "Off: the external transcription API is used only when chosen for a single request. On: it may also be chosen automatically when listed in the engine order. It costs money."},
	{Key: "OASA_TRANSCRIBE_LANGUAGES", Group: "Transcription", Label: "Transcription languages", Kind: List, Default: "hu,en,de",
		Help: "1 to 30 language codes of two or three letters offered in the transcript forms besides Automatic, e.g. hu,en,de."},
	{Key: "OASA_WORKERS_AI_ACCOUNT", Group: "Transcription", Label: "Cloudflare account ID (Workers AI)", Kind: Text, Example: "0123456789abcdef0123456789abcdef", Sensitive: true,
		Help: "32 hexadecimal characters; with the token it enables the Workers AI engine (Whisper large v3 turbo). The audio to transcribe is sent to Cloudflare."},
	{Key: "OASA_WORKERS_AI_TOKEN", Group: "Transcription", Label: "Workers AI API token", Kind: Secret, Sensitive: true,
		Help: "A Cloudflare API token with only the Workers AI permission."},
	{Key: "OASA_WORKERS_AI_DAILY_NEURONS", Group: "Transcription", Label: "Daily Workers AI budget (Neurons)", Kind: Number, Min: "0", Max: "10000", Step: "any", Advanced: true, Default: "9500",
		Help: "0 to 10000. The Workers Free plan includes 10,000 Neurons per UTC day; transcription uses about 46.63 per audio minute (about 200 minutes with the default). When used up, jobs wait until 00:00 UTC."},
	{Key: "OASA_SPEECH_MIN_SCORE", Group: "Transcription", Label: "Speech detection threshold", Kind: Number, Min: "0", Max: "1", Step: "any", Advanced: true, Default: "0.5",
		Help: "0 to 1. In the speech mode of automatic transcription, only parts scoring at least this are transcribed. The score is a simple local heuristic (pauses, level changes and spectral flatness), not a classifier."},
	{Key: "OASA_SPEECH_SILENCE_DB", Group: "Transcription", Label: "Silence level for speech detection (dBFS)", Kind: Number, Min: "-90", Max: "-10", Step: "any", Advanced: true, Default: "-40",
		Help: "-90 to -10; quieter audio counts as a pause."},
	{Key: "OASA_LLM_PROVIDERS", Group: "AI", Label: "Language model order", Kind: Order, Choices: []string{"workers-ai", "local", "anthropic"}, Default: "workers-ai,local",
		Help: "Providers tried in order for summaries and translations: workers-ai (free tier, uses the Cloudflare account and token of the Transcription group), local, anthropic. The paid anthropic is used only when listed here, only for requests made by a person, never automatically."},
	{Key: "OASA_LLM_MODEL_WORKERS_AI", Group: "AI", Label: "Workers AI chat model", Kind: Text, Default: "@cf/google/gemma-4-26b-a4b-it",
		Help: "A model available on the Workers Free plan, e.g. @cf/google/gemma-4-26b-a4b-it or @cf/zai-org/glm-4.7-flash. Its Neurons count against the daily budget shared with transcription."},
	{Key: "OASA_LLM_TRANSLATE_MODEL_WORKERS_AI", Group: "AI", Label: "Workers AI translation model", Kind: Text, Example: "@cf/meta/m2m100-1.2b",
		Help: "Empty: translate with the chat model. @cf/meta/m2m100-1.2b is a dedicated translation model; it is not cheaper (31,050 Neurons per million tokens) and needs a known source language."},
	{Key: "OASA_LLM_LOCAL_URL", Group: "AI", Label: "Local OpenAI-compatible server", Kind: Text, Example: "http://127.0.0.1:11434", Sensitive: true,
		Help: "For example http://127.0.0.1:11434 (Ollama) or http://127.0.0.1:8080/v1 (llama.cpp server). Only loopback or private addresses are accepted; the text stays on your network."},
	{Key: "OASA_LLM_LOCAL_MODEL", Group: "AI", Label: "Local model name", Kind: Text, Example: "llama3.2",
		Help: "The model name the local server expects, e.g. llama3.2."},
	{Key: "OASA_LLM_LOCAL_CONTEXT", Group: "AI", Label: "Local model input size (tokens)", Kind: Number, Min: "2000", Max: "1000000", Advanced: true, Default: "8000",
		Help: "2000 to 1000000. Longer material is split into parts of this size; it must not exceed the context the local server runs the model with."},
	{Key: "OASA_LLM_LOCAL_TIMEOUT", Group: "AI", Label: "Time limit for one local model answer", Kind: Duration, Min: "1m", Max: "2h", Advanced: true, Default: "10m",
		Help: "1m to 2h. Slow servers without a graphics card need more than the default."},
	{Key: "OASA_ANTHROPIC_API_KEY", Group: "AI", Label: "Claude API key (paid)", Kind: Secret, Sensitive: true,
		Help: "Optional. The Claude API costs money; it is used only when anthropic is listed in the language model order, and the text is sent to Anthropic."},
	{Key: "OASA_LLM_MODEL_ANTHROPIC", Group: "AI", Label: "Claude model", Kind: Choice, Default: "claude-haiku-5-5", Choices: []string{"claude-haiku-5-5", "claude-sonnet-5-5"},
		Help: "claude-haiku-5-5 costs least; claude-sonnet-5-5 is stronger and costs more."},
	{Key: "OASA_LLM_TARGETS", Group: "AI", Label: "Translation languages", Kind: Text, Advanced: true, Default: "en,hu",
		Help: "1 to 10 language codes offered for translations, separated by commas, e.g. en,hu,de."},
	{Key: "OASA_LLM_USERS", Group: "AI", Label: "Allow users to request summaries and translations", Kind: Bool, Advanced: true, Default: "false", Sensitive: true,
		Help: "Off: only admins. On: every signed-in user and every allowed Telegram user may request summaries, translations and answers, which may use the budget or a paid provider."},
	{Key: "OASA_TELEGRAM_TOKEN", Group: "Telegram", Label: "Bot token", Kind: Secret, Sensitive: true,
		Help: "From @BotFather. Without a token the bot is off."},
	{Key: "OASA_TELEGRAM_MODE", Group: "Telegram", Label: "How updates arrive", Kind: Choice, Default: "webhook", Choices: []string{"polling", "webhook"},
		Help: "polling: the worker fetches updates itself, no public address needed. webhook: Telegram calls a public HTTPS address (this server through a reverse proxy, the hybrid frontend or a serverless relay)."},
	{Key: "OASA_TELEGRAM_SECRET", Group: "Telegram", Label: "Webhook secret", Kind: Secret, Sensitive: true,
		Help: "16–256 letters, digits, - or _; Telegram sends it with every webhook call. Webhook mode only."},
	{Key: "OASA_TELEGRAM_WEBHOOK_URL", Group: "Telegram", Label: "Webhook address", Kind: Text, Advanced: true, Example: "https://relay.example.org/telegram/webhook", Sensitive: true,
		Help: "HTTPS address registered with Telegram, e.g. a serverless relay. Empty: the public address + /telegram/webhook."},
	{Key: "OASA_TELEGRAM_WORKER_SECRET", Group: "Telegram", Label: "Relay-to-worker secret", Kind: Secret, Advanced: true, Sensitive: true,
		Help: "32 to 256 characters without spaces, different from the webhook secret; shared with the hybrid frontend or a serverless relay."},
	{Key: "OASA_TELEGRAM_BOT_NAME", Group: "Telegram", Label: "Bot user name", Kind: Text, Advanced: true, Example: "my_radio_bot",
		Help: "Without @; accepts commands addressed as /command@name in groups."},
	{Key: "OASA_TELEGRAM_USERS", Group: "Telegram", Label: "Allowed user IDs", Kind: List, Example: "123456789, 987654321", Sensitive: true,
		Help: "Comma-separated numeric Telegram user IDs."},
	{Key: "OASA_TELEGRAM_CHATS", Group: "Telegram", Label: "Allowed chat IDs", Kind: List, Example: "123456789, -1001234567890", Sensitive: true,
		Help: "Comma-separated chat IDs (private chats have the user's ID; groups are negative)."},
	{Key: "OASA_TELEGRAM_ADMINS", Group: "Telegram", Label: "Admin user IDs", Kind: List, Example: "123456789", Sensitive: true,
		Help: "Users who may start and stop recording, make clips and share; must also be allowed users."},
	{Key: "OASA_TELEGRAM_DOWNLOADS", Group: "Telegram", Label: "Files sent by the bot", Kind: Choice, Default: "admins",
		Choices: []string{"off", "admins", "users"}, Sensitive: true,
		Help: "Who may get clip and daily archive files in Telegram: off, admins, or all allowed users. Telegram stores sent files on its servers; in groups every member sees them, so with admins files go only to an admin's private chat. Larger files are sent as an Archive.org link when verified; admins get a share link in a private chat (needs the public HTTPS address)."},
	{Key: "OASA_TELEGRAM_MANAGE", Group: "Telegram", Label: "Allow archive management from Telegram", Kind: Bool, Default: "false", Sensitive: true,
		Help: "Telegram admins can delete clips, days and time ranges after confirming with /confirm. Stations can only be deleted, renamed or moved in the web interface."},
	{Key: "OASA_TELEGRAM_ALLOW_SECRETS", Group: "Telegram", Label: "Allow saving Archive.org keys from Telegram", Kind: Bool, Advanced: true, Default: "false", Sensitive: true,
		Help: "Lets a Telegram admin send /ia_keys ACCESS SECRET in a private chat with the bot. The bot deletes the message first, saves the keys like this page does and never repeats them; /apply uses them. The keys still pass through Telegram's servers."},
	{Key: "OASA_TELEGRAM_FILE_LIMIT_MB", Group: "Telegram", Label: "Largest file sent in Telegram (MB)", Kind: Number, Min: "1", Max: "50", Advanced: true, Default: "50",
		Help: "1 to 50 (Telegram's limit for bots). Larger files are sent as links."},
	{Key: "OASA_TELEGRAM_DAILY_FILES_MB", Group: "Telegram", Label: "Telegram file uploads per 24 hours (MB)", Kind: Number, Min: "0", Max: "1000000", Advanced: true, Default: "1000",
		Help: "0 to 1000000; 0 means no limit. When used up, links are sent instead. Files sent before are re-sent without uploading and do not count."},
	{Key: "OASA_TELEGRAM_ALERT_CHATS", Group: "Telegram", Label: "Alert chat IDs", Kind: List, Example: "-1001234567890",
		Help: "Chats that receive the alerts about recording and title collection, free disk space, backups, offload, and data and storage caps; must also be allowed chats."},
	{Key: "OASA_TELEGRAM_ALERTS", Group: "Telegram", Label: "Alert kinds sent to the alert chats", Kind: List,
		Choices: []string{"recording", "titles", "storage", "backup", "offload", "caps"}, Default: "recording,titles,storage,backup,offload,caps",
		Help: "Any of recording, titles, storage, backup, offload, caps. A kind left out is only written to the server log."},
	{Key: "OASA_TELEGRAM_ADMIN_ONLY", Group: "Telegram", Label: "More commands for admins only", Kind: List, Advanced: true, Sensitive: true, Example: "search,uploads,stream",
		Choices: []string{"now", "history", "archives", "timeline", "jobs", "clips", "days", "day", "metalog", "transcript", "search", "programmes",
			"top", "plays", "usage", "uploads", "stream", "servers", "server", "mount", "stations"},
		Help: "Bot commands that only admins may use, besides the built-in ones, e.g. stream,search,uploads. Empty keeps the built-in rules."},
	{Key: "OASA_STATIONS", Group: "Cloud", Label: "Stations declared in the environment", Kind: Text, Multiline: true, Advanced: true, Example: `[{"slug":"my-radio","name":"My Radio","url":"https://radio.example.org/live.mp3"}]`, Sensitive: true,
		Help: "JSON list of stations created or updated at every start, with their daily Archive.org archiving; for containers without lasting storage. See the operator guide."},
	{Key: "OASA_BACKEND_SECRET", Group: "Hybrid frontend", Label: "Frontend-to-worker secret", Kind: Secret, Advanced: true, Sensitive: true,
		Help: "32 to 256 letters, digits, - or _; enables the stateless frontend (oasa-frontend, also as a serverless container) in front of this worker. Requires secure cookies."},
	{Key: "OASA_TRACK_STATS", Group: "Track statistics", Label: "Track play statistics", Kind: Bool, Live: true, Default: "false",
		Help: "Counts how often each track is played, from the stored titles, for the stations where it is also switched on. Off: nothing is computed."},
}

// Find returns the definition of key.
func Find(key string) (Definition, bool) {
	for _, d := range Definitions {
		if d.Key == key {
			return d, true
		}
	}
	return Definition{}, false
}

// Locked reports whether key is taken from the environment only: bootstrap
// settings, and those listed in OASA_LOCKED_SETTINGS (comma-separated), which
// lets a deployment pin settings it manages itself.
func Locked(env func(string) string, key string) bool {
	if d, ok := Find(key); ok && d.Bootstrap {
		return true
	}
	for _, locked := range strings.Split(env("OASA_LOCKED_SETTINGS"), ",") {
		if strings.TrimSpace(locked) == key {
			return true
		}
	}
	return false
}

// Lookup returns the effective value: saved > environment > default.
func Lookup(saved map[string]string, env func(string) string) func(string) string {
	return func(key string) string {
		if _, ok := Find(key); ok && !Locked(env, key) {
			if value, ok := saved[key]; ok {
				return value
			}
		}
		if value := env(key); value != "" {
			return value
		}
		if d, ok := Find(key); ok {
			return d.Default
		}
		return ""
	}
}

// botSettings are the settings that startup refuses without a bot token.
var botSettings = map[string]bool{"OASA_TELEGRAM_SECRET": true, "OASA_TELEGRAM_WORKER_SECRET": true, "OASA_TELEGRAM_BOT_NAME": true,
	"OASA_TELEGRAM_USERS": true, "OASA_TELEGRAM_CHATS": true, "OASA_TELEGRAM_ADMINS": true, "OASA_TELEGRAM_ALERT_CHATS": true}

// Effective is Lookup for checking and running a configuration. A bot token
// that was cleared on the settings page turns the bot off: its other
// settings, which stay saved or come from the environment, are ignored.
// Without a token anywhere they are still refused, as a forgotten token.
func Effective(saved map[string]string, env func(string) string) func(string) string {
	get := Lookup(saved, env)
	if token, ok := saved["OASA_TELEGRAM_TOKEN"]; !ok || token != "" || Locked(env, "OASA_TELEGRAM_TOKEN") {
		return get
	}
	return func(key string) string {
		if botSettings[key] {
			return ""
		}
		return get(key)
	}
}

// Source tells where the effective value of key comes from.
func Source(saved map[string]string, env func(string) string, key string) string {
	if _, ok := saved[key]; ok && !Locked(env, key) {
		return "web"
	}
	if env(key) != "" {
		return "environment"
	}
	return "default"
}

// Clean normalizes a submitted value: surrounding space is removed, and line
// breaks and more than 4096 bytes are refused by returning false.
func Clean(value string) (string, bool) { return clean(value, 4096) }

// CleanFor is Clean for the value of key. The JSON lists of stations and
// servers may have 256 KiB.
func CleanFor(key, value string) (string, bool) {
	if key == "OASA_STATIONS" || key == "OASA_SERVERS" {
		return clean(value, 256*1024)
	}
	return Clean(value)
}

func clean(value string, limit int) (string, bool) {
	if strings.ContainsAny(value, "\r\n\x00") || len(value) > limit {
		return "", false
	}
	return strings.TrimSpace(value), true
}

// BoolText is "true" or "false" for every spelling of a Bool setting that
// startup accepts (OASA_S3_RECONCILE also takes yes and no), so that the
// interface shows the same state. Other text is returned unchanged.
func BoolText(value string) string {
	switch strings.ToLower(strings.TrimSpace(value)) {
	case "1", "t", "true", "yes":
		return "true"
	case "0", "f", "false", "no":
		return "false"
	}
	return value
}
