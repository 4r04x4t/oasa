package main

import (
	"database/sql"
	"errors"
	"log"
	"strings"

	"onlineaudiostreamarchiver/internal/aibudget"
	"onlineaudiostreamarchiver/internal/server"
	oasasettings "onlineaudiostreamarchiver/internal/settings"
	"onlineaudiostreamarchiver/internal/transcribe"
)

// transcriptionSettings are the transcription-plus settings.
type transcriptionSettings struct {
	order                           []string
	paidAuto                        bool
	workersAccount, workersToken    string
	dailyNeurons                    float64
	speechMinScore, speechSilenceDB float64
}

func parseTranscriptionSettings(get func(string) string) (transcriptionSettings, error) {
	var t transcriptionSettings
	var err error
	if t.order, err = transcribe.ParseEngineOrder(get("OASA_TRANSCRIBE_ENGINES")); err != nil {
		return t, errors.New("OASA_TRANSCRIBE_ENGINES must list whisper-local, workers-ai or openai-api, separated by commas")
	}
	if t.paidAuto, err = envBool(get, "OASA_TRANSCRIBE_API_AUTO", false); err != nil {
		return t, err
	}
	t.workersAccount = strings.TrimSpace(get("OASA_WORKERS_AI_ACCOUNT"))
	t.workersToken = get("OASA_WORKERS_AI_TOKEN")
	if (t.workersAccount == "") != (t.workersToken == "") {
		log.Printf("warning: OASA_WORKERS_AI_ACCOUNT and OASA_WORKERS_AI_TOKEN must be configured together; Workers AI is turned off")
		t.workersAccount, t.workersToken = "", ""
	}
	if t.workersAccount != "" {
		if _, err := transcribe.NewWorkersAI(t.workersAccount, t.workersToken); err != nil {
			return t, err
		}
	}
	t.dailyNeurons = aibudget.DefaultDaily
	if value := strings.TrimSpace(get("OASA_WORKERS_AI_DAILY_NEURONS")); value != "" {
		if t.dailyNeurons, err = oasasettings.ParseNumber(value, 0, 10000); err != nil {
			return t, errors.New("OASA_WORKERS_AI_DAILY_NEURONS must be a number from 0 to 10000 (the free daily allocation)")
		}
	}
	t.speechMinScore = 0.5
	if value := strings.TrimSpace(get("OASA_SPEECH_MIN_SCORE")); value != "" {
		if t.speechMinScore, err = oasasettings.ParseNumber(value, 0, 1); err != nil {
			return t, errors.New("OASA_SPEECH_MIN_SCORE must be a number from 0 to 1")
		}
	}
	t.speechSilenceDB = -40
	if value := strings.TrimSpace(get("OASA_SPEECH_SILENCE_DB")); value != "" {
		if t.speechSilenceDB, err = oasasettings.ParseNumber(value, -90, -10); err != nil {
			return t, errors.New("OASA_SPEECH_SILENCE_DB must be a number from -90 to -10")
		}
	}
	return t, nil
}

// setupTranscription adds the Workers AI engine and the transcription-plus
// configuration to app.
func setupTranscription(app *server.Server, db *sql.DB, cfg config) error {
	t := cfg.transcription
	conf := &server.TranscriptionConfig{Order: t.order, PaidAuto: t.paidAuto, MinScore: t.speechMinScore,
		Speech: transcribe.SpeechOptions{SilenceDB: t.speechSilenceDB}, LocalModel: cfg.whisperModel}
	if t.workersAccount != "" {
		engine, err := transcribe.NewWorkersAI(t.workersAccount, t.workersToken)
		if err != nil {
			return err
		}
		app.Transcribers["workers-ai"] = engine
		conf.Budget = &aibudget.Budget{DB: db, Daily: t.dailyNeurons}
		log.Printf("Workers AI transcription is configured: audio of transcribed ranges is sent to Cloudflare (daily budget %.0f Neurons)", t.dailyNeurons)
	}
	if t.paidAuto && app.Transcribers[transcribe.PaidEngine] != nil {
		listed := false
		for _, key := range t.order {
			listed = listed || key == transcribe.PaidEngine
		}
		if listed {
			log.Printf("the paid transcription API may be chosen automatically (OASA_TRANSCRIBE_API_AUTO)")
		}
	}
	app.Transcription = conf
	return nil
}
