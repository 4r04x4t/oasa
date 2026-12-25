package server

import "runtime/debug"

// Version is the commit that this program was built from, with "+changes"
// when the source had uncommitted changes. It is "unknown" for a build
// without a Git checkout.
func Version() string {
	info, ok := debug.ReadBuildInfo()
	if !ok {
		return "unknown"
	}
	revision, modified := "", ""
	for _, setting := range info.Settings {
		switch setting.Key {
		case "vcs.revision":
			revision = setting.Value
		case "vcs.modified":
			if setting.Value == "true" {
				modified = "+changes"
			}
		}
	}
	if len(revision) < 7 {
		return "unknown"
	}
	return revision[:7] + modified
}
