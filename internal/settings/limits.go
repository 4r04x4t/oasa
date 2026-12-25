package settings

// limitDefinitions are the thread, concurrency and rate settings
// (threads-and-rate-limits). They are appended to Definitions so the
// interface shows them as the last groups, "Performance", "Security" and
// "Network". internal/limits validates the ranges named in the help, except
// those of the logins, share links and proxies, which cmd/oasa reads.
var limitDefinitions = []Definition{
	{Key: "OASA_FFMPEG_THREADS", Group: "Performance", Label: "FFmpeg threads for encoding", Kind: Number, Min: "0", Max: "64", Advanced: true, Default: "0",
		Help: "0 to 64; the -threads value for exports, clips, daily archive renders, FLAC re-encoding, speech audio and recorders that transcode (Opus or FLAC). 0 lets FFmpeg decide. Recorders that copy the stream are not affected."},
	{Key: "OASA_EXPORT_WORKERS", Group: "Performance", Label: "Parallel exports and clips", Kind: Number, Min: "1", Max: "16", Advanced: true, Default: "1",
		Help: "1 to 16 export and clip jobs at once. Each one runs its own FFmpeg."},
	{Key: "OASA_RENDER_WORKERS", Group: "Performance", Label: "Parallel daily archive renders", Kind: Number, Min: "1", Max: "8", Advanced: true, Default: "1",
		Help: "1 to 8 days rendered at once."},
	{Key: "OASA_INDEX_WORKERS", Group: "Performance", Label: "Parallel indexing of finished segments", Kind: Number, Min: "0", Max: "64", Advanced: true, Default: "0",
		Help: "0 to 64 segments indexed and probed at once across all recorders; 0 lets every recorder index its own segments without a shared limit. When every slot is busy, a running recorder skips indexing and tries again at its next check, so recording never waits for it."},
	{Key: "OASA_FINDER_PARALLEL", Group: "Performance", Label: "Parallel stream finder probes", Kind: Number, Min: "1", Max: "16", Advanced: true, Default: "6",
		Help: "1 to 16 candidate addresses probed at once per search (twice as many for a long directory result list)."},
	{Key: "OASA_FINDER_MAX_REQUESTS", Group: "Performance", Label: "Stream finder searches at once", Kind: Number, Min: "1", Max: "8", Advanced: true, Default: "1",
		Help: "1 to 8 searches running at the same time; further searches are refused until one finishes."},
	{Key: "OASA_EPG_PARALLEL", Group: "Performance", Label: "Parallel programme guide fetches", Kind: Number, Min: "1", Max: "8", Advanced: true, Default: "1",
		Help: "1 to 8 programme sources refreshed at once. The per-host request limit still applies."},
	{Key: "OASA_OBSERVER_PARALLEL", Group: "Performance", Label: "Parallel Icecast observer fetches", Kind: Number, Min: "1", Max: "16", Advanced: true, Default: "4",
		Help: "1 to 16 status pages fetched at once by the Icecast observer. The per-host request limit still applies."},
	{Key: "OASA_UPLOAD_PARALLEL", Group: "Performance", Label: "Parallel uploads per destination", Kind: Number, Min: "1", Max: "8", Advanced: true, Default: "1",
		Help: "1 to 8 uploads at once to each S3 or FTP destination. Archive.org always uploads one file at a time per account, because its pacing rules ask for it; this setting cannot raise that."},
	{Key: "OASA_TRANSCRIBE_PARALLEL", Group: "Performance", Label: "Parallel transcription jobs", Kind: Number, Min: "1", Max: "8", Advanced: true, Default: "1",
		Help: "1 to 8 transcription jobs at once. whisper.cpp threads apply to each job."},
	{Key: "OASA_SESSION_HOURS", Group: "Security", Label: "Login session length (hours)", Kind: Number, Min: "1", Max: "720", Default: "12", Sensitive: true,
		Help: "1 to 720. How long a login to the web interface lasts; a restart of the program ends every session."},
	{Key: "OASA_SHARE_LINK_HOURS", Group: "Security", Label: "Share link validity (hours)", Kind: Number, Min: "1", Max: "168", Default: "24", Sensitive: true,
		Help: "1 to 168. How long a new share link from the web interface or the bot works; anyone who has the link can download the file until then."},
	{Key: "OASA_TRUSTED_PROXIES", Group: "Security", Label: "Trusted reverse proxies", Kind: List, Example: "127.0.0.1", Sensitive: true,
		Help: "Up to 16 IP addresses or CIDR ranges of the reverse proxy in front of OASA, e.g. 127.0.0.1. Only from them X-Forwarded-For is believed, so login and share limits count each visitor. Empty: the connecting address counts."},
	{Key: "OASA_LOGIN_RATE", Group: "Security", Label: "Failed logins per minute", Kind: Number, Min: "1", Max: "100", Advanced: true, Default: "5", Sensitive: true,
		Help: "1 to 100 failed logins per IP address and per login identifier (and failed password confirmations per user) within a minute before further attempts are refused until the minute has passed."},
	{Key: "OASA_API_RATE", Group: "Security", Label: "API requests per minute per session", Kind: Number, Min: "0", Max: "100000", Advanced: true, Default: "600",
		Help: "0 to 100000; 0 turns the limit off. Downloads and playback count toward the download limit instead. Over the limit the answer is HTTP 429 with Retry-After."},
	{Key: "OASA_API_BURST", Group: "Security", Label: "API request burst", Kind: Number, Min: "1", Max: "10000", Advanced: true, Default: "120",
		Help: "1 to 10000 requests a session may send at once before the per-minute rate applies."},
	{Key: "OASA_DOWNLOAD_RATE", Group: "Security", Label: "Downloads per minute per session", Kind: Number, Min: "0", Max: "100000", Advanced: true, Default: "600",
		Help: "0 to 100000 download and playback requests per minute (each played segment counts); 0 turns the limit off."},
	{Key: "OASA_DOWNLOAD_KBPS", Group: "Security", Label: "Bandwidth per download (kbit/s)", Kind: Number, Min: "0", Max: "10000000", Advanced: true, Default: "0",
		Help: "0 to 10000000; limits each download and playback stream, including shared links. 0 means no limit."},
	{Key: "OASA_DOWNLOAD_PARALLEL", Group: "Security", Label: "Downloads at once per user", Kind: Number, Min: "0", Max: "64", Advanced: true, Default: "0",
		Help: "0 to 64 simultaneous downloads per user (per IP address for shared links); 0 means no limit."},
	{Key: "OASA_TELEGRAM_RATE", Group: "Security", Label: "Telegram commands per user per minute", Kind: Number, Min: "0", Max: "600", Advanced: true, Default: "0",
		Help: "0 to 600; 0 (the default) turns the limit off. Over the limit the bot answers once with the waiting time and then ignores the user's commands until the limit allows them again. Taps on inline buttons are not counted."},
	{Key: "OASA_SHARE_RATE", Group: "Security", Label: "Shared link requests per minute per IP address", Kind: Number, Min: "0", Max: "100000", Advanced: true, Default: "0",
		Help: "0 to 100000 requests to shared and public links per IP address; 0 (the default) turns the limit off. Behind a reverse proxy every visitor shares the proxy's address, so keep it at 0 there unless OASA_TRUSTED_PROXIES names the proxy; the hybrid frontend counts each visitor's own address when OASA_FRONTEND_TRUSTED_PROXIES names the HTTPS proxy in front of it."},
	{Key: "OASA_SCRAPE_RATE", Group: "Network", Label: "Requests per host per minute", Kind: Number, Min: "1", Max: "600", Advanced: true, Default: "30",
		Help: "1 to 600 requests per minute to one web host, shared by the stream finder, programme guide pages and feeds, the Icecast observer and the directories. Directories with their own documented limits never get more than those."},
	{Key: "OASA_UPLOAD_KBPS", Group: "Network", Label: "Upload bandwidth per destination (kbit/s)", Kind: Number, Min: "0", Max: "10000000", Advanced: true, Default: "0",
		Help: "0 to 10000000; parallel uploads to one destination share it. 0 means no limit. Useful on metered or shared links; data caps apply separately."},
	{Key: "OASA_TELEGRAM_SEND_RATE", Group: "Network", Label: "Telegram messages per second", Kind: Number, Min: "1", Max: "30", Advanced: true, Default: "30",
		Help: "1 to 30 messages and files per second in total; 30 is Telegram's limit for bots."},
	{Key: "OASA_TELEGRAM_CHAT_RATE", Group: "Network", Label: "Telegram messages per chat per minute", Kind: Number, Min: "1", Max: "60", Advanced: true, Default: "60",
		Help: "1 to 60 messages per minute in one chat (groups at most 20), Telegram's limits for bots. When Telegram answers 429 with retry_after, every send waits that long (at most an hour)."},
}

func init() {
	Definitions = append(Definitions, limitDefinitions...)
}
