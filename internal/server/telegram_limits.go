package server

import (
	"fmt"
	"strings"

	"onlineaudiostreamarchiver/internal/i18n"
	"onlineaudiostreamarchiver/internal/limits"
)

// poolLabels name the work pools in /limits.
var poolLabels = map[string]string{
	limits.PoolExports:    "Exports and clips",
	limits.PoolRenders:    "Daily archive renders",
	limits.PoolIndex:      "Segment indexing",
	limits.PoolFinder:     "Stream finder searches",
	limits.PoolEPG:        "Programme guide fetches",
	limits.PoolObserver:   "Icecast observer fetches",
	limits.PoolTranscribe: "Transcription jobs",
	limits.PoolLLM:        "Language model jobs",
}

// limitLabels name the rate limits in /limits.
var limitLabels = map[string]string{
	limits.LimitLogin:        "Failed logins per IP address",
	limits.LimitAPI:          "API requests per session",
	limits.LimitDownload:     "Downloads per session",
	limits.LimitDownloadPar:  "Downloads at once per user",
	limits.LimitDownloadKbps: "Bandwidth per download",
	limits.LimitShare:        "Shared links per IP address",
	limits.LimitTelegram:     "Telegram commands per user",
	limits.LimitScrape:       "Requests per web host",
	limits.LimitTelegramSend: "Telegram sends",
	limits.LimitUploadKbps:   "Upload bandwidth per destination",
	limits.LimitUsageCaps:    "Held by data and storage caps",
}

// limitUnits translate the units of LimitStats.
var limitUnits = map[string]string{
	"failures/min": "/min", "requests/min": "/min", "commands/min": "/min",
	"messages/s": "/s", "kbit/s": " kbit/s", "downloads": "",
}

func poolLabel(lang, name string) string {
	if label, ok := poolLabels[name]; ok {
		return i18n.T(lang, label)
	}
	if dest, ok := strings.CutPrefix(name, limits.PoolUploads+":"); ok {
		return i18n.Tf(lang, "Uploads to %s", dest)
	}
	return name
}

// limitsReport answers /limits: every pool's use and every limit with what
// it refused or delayed in the last hour.
func (h *TelegramCommands) limitsReport() string {
	snap := h.Limits.Snapshot()
	if h.Limits == nil {
		snap = limits.New(limits.Defaults()).Snapshot()
	}
	lang := h.Language
	lines := []string{i18n.T(lang, "Work pools (running/size, waiting):")}
	for _, p := range snap.Pools {
		size := fmt.Sprint(p.Size)
		if p.Size == 0 {
			size = i18n.T(lang, "no limit")
		}
		lines = append(lines, fmt.Sprintf("%s: %d/%s, %d", poolLabel(lang, p.Name), p.Busy, size, p.Queued))
	}
	lines = append(lines, "", i18n.T(lang, "Rate limits (limited in the last hour):"))
	for _, l := range snap.Limits {
		rate := i18n.T(lang, "off")
		if l.Rate > 0 {
			rate = fmt.Sprintf("%d%s", l.Rate, limitUnits[l.Unit])
		} else if l.Name == limits.LimitUsageCaps {
			rate = "/usage"
		}
		label := limitLabels[l.Name]
		if label == "" {
			label = l.Name
		}
		lines = append(lines, fmt.Sprintf("%s: %s, %d", i18n.T(lang, label), rate, l.LimitedLastHour))
	}
	return strings.Join(lines, "\n")
}
