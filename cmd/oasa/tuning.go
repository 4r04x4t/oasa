package main

import (
	"net/netip"
	"strconv"
	"strings"
	"time"

	"onlineaudiostreamarchiver/internal/recorder"
	"onlineaudiostreamarchiver/internal/server"
	oasasettings "onlineaudiostreamarchiver/internal/settings"
)

// tuning holds settings whose range and default are only in their definition.
type tuning struct {
	sessionLength, shareLinkLength   time.Duration
	trustedProxies                   []netip.Prefix
	titlesOff                        bool
	stallTimeout, alertGrace         time.Duration
	storageWarningHours              int
	offloadCacheKeep, offloadBacklog time.Duration
	telegramAlerts                   []string
	telegramAdminOnly                map[string]bool
}

// definedValue returns the value of key, or its default when it is empty; a
// value outside the definition is refused.
func definedValue(get func(string) string, key string) (string, error) {
	d, _ := oasasettings.Find(key)
	value := strings.TrimSpace(get(key))
	if value == "" {
		value = d.Default
	}
	return value, oasasettings.Check(d, value)
}

func parseTuning(get func(string) string) (tuning, error) {
	var t tuning
	var sessionHours, shareHours int
	for _, n := range []struct {
		key    string
		target *int
	}{{"OASA_SESSION_HOURS", &sessionHours}, {"OASA_SHARE_LINK_HOURS", &shareHours}, {"OASA_DISK_WARNING_HOURS", &t.storageWarningHours}} {
		value, err := definedValue(get, n.key)
		if err == nil {
			*n.target, err = strconv.Atoi(value)
		}
		if err != nil {
			return t, err
		}
	}
	t.sessionLength, t.shareLinkLength = time.Duration(sessionHours)*time.Hour, time.Duration(shareHours)*time.Hour
	for _, d := range []struct {
		key    string
		target *time.Duration
	}{{"OASA_STALL_TIMEOUT", &t.stallTimeout}, {"OASA_RECORDING_ALERT_GRACE", &t.alertGrace},
		{"OASA_OFFLOAD_CACHE_KEEP", &t.offloadCacheKeep}, {"OASA_OFFLOAD_BACKLOG_ALERT", &t.offloadBacklog}} {
		value, err := definedValue(get, d.key)
		if err == nil {
			*d.target, err = time.ParseDuration(value)
		}
		if err != nil {
			return t, err
		}
	}
	titles, err := envBool(get, "OASA_TITLE_TRACKING", true)
	if err != nil {
		return t, err
	}
	t.titlesOff = !titles
	if t.trustedProxies, err = oasasettings.ParseTrustedProxies(get("OASA_TRUSTED_PROXIES")); err != nil {
		return t, err
	}
	alerts, _ := oasasettings.Find("OASA_TELEGRAM_ALERTS")
	if t.telegramAlerts, err = oasasettings.Selected(alerts, get(alerts.Key)); err != nil {
		return t, err
	}
	commands, _ := oasasettings.Find("OASA_TELEGRAM_ADMIN_ONLY")
	chosen, err := oasasettings.Selected(commands, get(commands.Key))
	t.telegramAdminOnly = make(map[string]bool, len(chosen))
	for _, command := range chosen {
		t.telegramAdminOnly[command] = true
	}
	return t, err
}

// apply hands the settings to the server and the recorders; run gives the bot
// its own.
func (t tuning) apply(app *server.Server, manager *recorder.Manager) {
	app.SessionLength, app.ShareLinkLength, app.TrustedProxies = t.sessionLength, t.shareLinkLength, t.trustedProxies
	app.AlertGrace, app.StorageWarningHours, app.TelegramAlerts = t.alertGrace, t.storageWarningHours, t.telegramAlerts
	app.OffloadCacheKeep, app.OffloadBacklog = t.offloadCacheKeep, t.offloadBacklog
	manager.TitlesOff, manager.StallAfter = t.titlesOff, t.stallTimeout
}
