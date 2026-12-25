package settings

// The icecast-observer settings are added here, in their own file, so the
// registry in settings.go stays as it is. They go before the threads and
// rate limits (limits.go), which stay the last groups of the interface.
func init() {
	observer := []Definition{
		{Key: "OASA_OBSERVER", Group: "Observed servers", Label: "Observe Icecast and SHOUTcast servers", Kind: Bool, Default: "true",
			Help: "Polls the public status pages of the observed servers. Off: the servers are kept but not polled."},
		{Key: "OASA_OBSERVER_RETENTION_DAYS", Group: "Observed servers", Label: "Keep listener and title history (days)", Kind: Number, Min: "1", Max: "3650", Advanced: true, Default: "90",
			Help: "1 to 3650. One sample per poll is kept for 48 hours, then hourly maximum and average."},
		{Key: "OASA_SERVERS", Group: "Observed servers", Label: "Observed servers declared in the environment", Kind: Text, Multiline: true, Advanced: true, Example: `[{"base_url":"https://radio.example.org:8000","label":"My Radio"}]`, Sensitive: true,
			Help: "JSON list of observed Icecast/SHOUTcast servers created or updated at every start. See the operator guide."},
	}
	at := len(Definitions)
	for i, d := range Definitions {
		if d.Key == limitDefinitions[0].Key {
			at = i
			break
		}
	}
	Definitions = append(Definitions[:at:at], append(observer, Definitions[at:]...)...)
}
