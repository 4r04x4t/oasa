package main

import (
	"strings"
	"testing"

	"onlineaudiostreamarchiver/internal/server"
	"onlineaudiostreamarchiver/internal/transcribe"
)

func TestTranscriptionSettings(t *testing.T) {
	get := func(values map[string]string) func(string) string {
		return func(key string) string { return values[key] }
	}
	defaults, err := parseTranscriptionSettings(get(nil))
	if err != nil || strings.Join(defaults.order, ",") != "local,workers-ai" || defaults.paidAuto || defaults.parallel != 1 ||
		defaults.dailyNeurons != 9500 || defaults.speechMinScore != 0.5 || defaults.speechSilenceDB != -40 {
		t.Fatalf("defaults=%+v err=%v", defaults, err)
	}
	for name, values := range map[string]map[string]string{
		"engine":          {"OASA_TRANSCRIBE_ENGINES": "whisper,workers-ai"},
		"parallel":        {"OASA_TRANSCRIBE_PARALLEL": "9"},
		"account alone":   {"OASA_WORKERS_AI_ACCOUNT": "0123456789abcdef0123456789abcdef"},
		"token alone":     {"OASA_WORKERS_AI_TOKEN": "test-token-0123456789abcdef"},
		"bad account":     {"OASA_WORKERS_AI_ACCOUNT": "not-an-account", "OASA_WORKERS_AI_TOKEN": "test-token-0123456789abcdef"},
		"over free":       {"OASA_WORKERS_AI_DAILY_NEURONS": "10001"},
		"score":           {"OASA_SPEECH_MIN_SCORE": "1.5"},
		"silence":         {"OASA_SPEECH_SILENCE_DB": "-5"},
		"paid auto value": {"OASA_TRANSCRIBE_API_AUTO": "maybe"},
	} {
		if _, err := parseTranscriptionSettings(get(values)); err == nil {
			t.Errorf("%s accepted", name)
		}
	}
	cfg := config{whisperModel: "/models/ggml.bin"}
	cfg.transcription, err = parseTranscriptionSettings(get(map[string]string{"OASA_WORKERS_AI_ACCOUNT": "0123456789ABCDEF0123456789ABCDEF",
		"OASA_WORKERS_AI_TOKEN": "test-token-0123456789abcdef", "OASA_WORKERS_AI_DAILY_NEURONS": "5000", "OASA_TRANSCRIBE_PARALLEL": "2"}))
	if err != nil {
		t.Fatal(err)
	}
	app := server.New(nil, "", "", false)
	app.Transcribers = map[string]transcribe.Engine{}
	if err := setupTranscription(app, nil, cfg); err != nil {
		t.Fatal(err)
	}
	if app.Transcribers["workers-ai"] == nil || app.Transcription.Budget == nil || app.Transcription.Budget.Daily != 5000 ||
		app.Transcription.Parallel != 2 || app.Transcription.LocalModel != "/models/ggml.bin" {
		t.Fatalf("setup=%+v", app.Transcription)
	}
}
