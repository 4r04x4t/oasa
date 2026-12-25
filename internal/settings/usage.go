package settings

// usageDefinitions are the data and storage caps (usage-caps), in their own
// group. They go before the threads and rate limits, which stay the last
// groups of the interface. internal/usage validates them.
var usageDefinitions = []Definition{
	{Key: "OASA_STORAGE_CAP", Group: "Data and storage caps", Label: "Local storage cap", Kind: Size, Min: "1MiB", Max: maxSize, Example: "50GiB",
		Help: "Total size of everything under the data directory, e.g. 50GiB and at least 1MiB; empty means no cap. Warnings at 80%, then at 95%; at the cap the action below runs. The minimum free space stays a separate guard."},
	{Key: "OASA_STORAGE_CAP_ACTION", Group: "Data and storage caps", Label: "At the storage cap", Kind: Choice, Default: "stop",
		Choices: []string{"stop", "delete-oldest", "offload"}, Sensitive: true,
		Help: "stop: refuse new recordings and clips and stop the recorders over the cap; nothing is deleted. delete-oldest: remove oldest local segments only after offload verification (needs retention deletion); remote copies and indexes remain. Without enough verified copies, new work is refused and storage may fill. offload: move the oldest segments to the offload destination, then remove them locally. A station can override it."},
	{Key: "OASA_DATA_CAP_IN", Group: "Data and storage caps", Label: "Monthly incoming data cap", Kind: Size, Min: "0", Max: maxSize, Example: "1TB",
		Help: "Bytes received from streams, the stream finder, the Icecast observer, the programme guide and storage destinations per month, e.g. 1TB; empty means no cap."},
	{Key: "OASA_DATA_CAP_OUT", Group: "Data and storage caps", Label: "Monthly outgoing data cap", Kind: Size, Min: "0", Max: maxSize, Example: "1TB",
		Help: "Bytes sent per month: uploads, downloads and pages served to users, and files sent in Telegram, e.g. 1TB; empty means no cap. At the cap uploads wait and downloads larger than 1 MiB are refused; small API answers keep working."},
	{Key: "OASA_DATA_CAP_RESET_DAY", Group: "Data and storage caps", Label: "Day of the month the data caps reset", Kind: Number, Min: "1", Max: "28", Advanced: true, Default: "1",
		Help: "1 to 28, at 00:00 UTC, to match a metered server plan."},
	{Key: "OASA_DATA_CAP_ENFORCE", Group: "Data and storage caps", Label: "At the incoming data cap", Kind: Choice, Advanced: true, Default: "warn",
		Choices: []string{"warn", "stop"},
		Help:    "warn: no new recorder starts, running ones continue. stop: running recorders are stopped too, until the cap resets or is raised."},
	{Key: "OASA_S3_CAP_PRESET", Group: "Data and storage caps", Label: "S3 cap preset", Kind: Choice, Advanced: true, Choices: []string{"", "r2-free"},
		Help: "r2-free: 9 GB stored, 900,000 class A and 9,000,000 class B operations per month, inside the Cloudflare R2 free tier; suggested for R2 addresses. It needs the standard storage class (Infrequent Access is never used). The fields below override it."},
	{Key: "OASA_S3_MAX_STORED_BYTES", Group: "Data and storage caps", Label: "S3: most bytes stored", Kind: Size, Min: "0", Max: maxSize, Advanced: true, Example: "9GB",
		Help: "Counted from OASA's own records of what it stored; e.g. 9GB. Empty: the preset or no cap. Deleting copies frees room."},
	{Key: "OASA_S3_MAX_CLASS_A_PER_MONTH", Group: "Data and storage caps", Label: "S3: class A operations per month", Kind: Text, Advanced: true, Example: "900000",
		Help: "Uploads, lists and multipart parts per calendar month (UTC). Empty: the preset or no cap. Work over the cap waits until the next month or a higher cap; deletes are free."},
	{Key: "OASA_S3_MAX_CLASS_B_PER_MONTH", Group: "Data and storage caps", Label: "S3: class B operations per month", Kind: Text, Advanced: true, Example: "9000000",
		Help: "HEAD and GET requests (checks, downloads) per calendar month (UTC). Empty: the preset or no cap."},
	{Key: "OASA_S3_MAX_UPLOAD_BYTES_PER_MONTH", Group: "Data and storage caps", Label: "S3: bytes uploaded per month", Kind: Size, Min: "0", Max: maxSize, Advanced: true, Example: "50GB",
		Help: "E.g. 50GB; empty means no cap."},
	{Key: "OASA_S3_RECONCILE", Group: "Data and storage caps", Label: "S3: count other objects daily", Kind: Bool, Advanced: true, Default: "false",
		Help: "Lists the bucket at most once a day, so objects OASA did not store count toward the stored bytes. The listing uses class A operations."},
	{Key: "OASA_FTP_MAX_STORED_BYTES", Group: "Data and storage caps", Label: "FTP: most bytes stored", Kind: Size, Min: "0", Max: maxSize, Advanced: true, Example: "20GB",
		Help: "Counted from OASA's own records; e.g. 20GB. Empty means no cap."},
	{Key: "OASA_FTP_MAX_UPLOAD_BYTES_PER_MONTH", Group: "Data and storage caps", Label: "FTP: bytes uploaded per month", Kind: Size, Min: "0", Max: maxSize, Advanced: true, Example: "50GB",
		Help: "E.g. 50GB; empty means no cap."},
}

func init() {
	at := len(Definitions)
	for i, d := range Definitions {
		if d.Key == limitDefinitions[0].Key {
			at = i
			break
		}
	}
	Definitions = append(Definitions[:at:at], append(usageDefinitions, Definitions[at:]...)...)
}
