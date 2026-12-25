package main

import (
	"strings"
	"testing"

	settingdefs "onlineaudiostreamarchiver/internal/settings"
)

// strconv.ParseFloat reads "NaN", which is neither below a minimum nor above
// a maximum. As the Workers AI budget it switched the daily limit off. Port 0
// is another port at every start, which nobody can find.
func TestStartupRefusesNaNAndPortZero(t *testing.T) {
	get := func(key, value string) func(string) string {
		lookup := settingdefs.Lookup(map[string]string{key: value}, func(string) string { return "" })
		return func(k string) string {
			if k == "OASA_STORAGE" {
				return "/data"
			}
			return lookup(k)
		}
	}
	for key, values := range map[string][]string{
		"OASA_WORKERS_AI_DAILY_NEURONS": {"NaN", "nan", "Inf"}, "OASA_SPEECH_MIN_SCORE": {"NaN", "+Inf"},
		"OASA_SPEECH_SILENCE_DB": {"NaN", "-Inf"}, "OASA_MAX_RECORDER_CPU": {"NaN", "Infinity"}, "OASA_DISK_MIN_FREE": {"NaN%", "NaNGiB"},
		"OASA_LISTEN": {"127.0.0.1:0", "localhost:0", "127.0.0.1:65536", "0.0.0.0:8000", "127.0.0.1"},
	} {
		for _, value := range values {
			if _, err := settingsFrom(get(key, value)); err == nil || !strings.HasPrefix(err.Error(), key+" ") {
				t.Errorf("%s=%s: %v", key, value, err)
			}
		}
	}
	for _, value := range []string{"127.0.0.1:1", "[::1]:65535", "localhost:8000"} {
		if _, err := settingsFrom(get("OASA_LISTEN", value)); err != nil {
			t.Errorf("OASA_LISTEN=%s: %v", value, err)
		}
	}
}
