package settings

// The icecast-observer settings are appended here, in their own file, so the
// registry in settings.go stays as it is.
func init() {
	Definitions = append(Definitions,
		Definition{Key: "OASA_OBSERVER", Group: "Observed servers", Label: "Observe Icecast and SHOUTcast servers", Kind: Bool, Default: "true",
			Help: "Polls the public status pages of the observed servers. Off: the servers are kept but not polled."},
		Definition{Key: "OASA_OBSERVER_RETENTION_DAYS", Group: "Observed servers", Label: "Keep listener and title history (days)", Kind: Number, Default: "90",
			Help: "1 to 3650. One sample per poll is kept for 48 hours, then hourly maximum and average."},
		Definition{Key: "OASA_SERVERS", Group: "Cloud", Label: "Observed servers declared in the environment", Kind: Text, Sensitive: true,
			Help: "JSON list of observed Icecast/SHOUTcast servers created or updated at every start. See the operator guide."},
	)
}
