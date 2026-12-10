package main

import (
	"testing"

	"onlineaudiostreamarchiver/internal/aibudget"
	"onlineaudiostreamarchiver/internal/llm"
	"onlineaudiostreamarchiver/internal/server"
)

func TestLLMSettings(t *testing.T) {
	get := func(values map[string]string) func(string) string {
		return func(key string) string { return values[key] }
	}
	l, err := parseLLMSettings(get(nil))
	if err != nil || len(l.order) != 2 || l.order[0] != llm.WorkersAI || l.order[1] != llm.Local || len(l.targets) != 2 || l.users {
		t.Fatalf("defaults: %+v %v", l, err)
	}
	for _, bad := range []map[string]string{
		{"OASA_LLM_PROVIDERS": "openai"},
		{"OASA_LLM_LOCAL_URL": "http://8.8.8.8:11434", "OASA_LLM_LOCAL_MODEL": "m"},
		{"OASA_LLM_LOCAL_URL": "http://127.0.0.1:11434"},
		{"OASA_ANTHROPIC_API_KEY": "short"},
		{"OASA_LLM_MODEL_ANTHROPIC": "claude-unknown"},
		{"OASA_LLM_TARGETS": "en,xx"},
		{"OASA_LLM_USERS": "maybe"},
	} {
		if _, err := parseLLMSettings(get(bad)); err == nil {
			t.Errorf("accepted %v", bad)
		}
	}
	l, err = parseLLMSettings(get(map[string]string{"OASA_LLM_PROVIDERS": "local,anthropic", "OASA_LLM_LOCAL_URL": "http://127.0.0.1:11434",
		"OASA_LLM_LOCAL_MODEL": "llama3.2", "OASA_ANTHROPIC_API_KEY": "sk-ant-test-0123456789abcdef", "OASA_LLM_TARGETS": "de", "OASA_LLM_USERS": "true"}))
	if err != nil || len(l.order) != 2 || l.targets[0] != "de" || !l.users {
		t.Fatalf("custom: %+v %v", l, err)
	}
}

func TestSetupLLMNeverAddsUnlistedPaidProvider(t *testing.T) {
	cfg := config{}
	var err error
	if cfg.llm, err = parseLLMSettings(func(key string) string {
		return map[string]string{"OASA_ANTHROPIC_API_KEY": "sk-ant-test-0123456789abcdef"}[key]
	}); err != nil {
		t.Fatal(err)
	}
	cfg.transcription = transcriptionSettings{workersAccount: "0123456789abcdef0123456789abcdef", workersToken: "test-token-0123456789abcdef"}
	app := &server.Server{Transcription: &server.TranscriptionConfig{Budget: &aibudget.Budget{Daily: 9500}}}
	if err := setupLLM(app, cfg); err != nil {
		t.Fatal(err)
	}
	if app.LLM.Providers[llm.Anthropic] != nil || app.LLM.Providers[llm.WorkersAI] == nil || app.LLM.Budget != app.Transcription.Budget {
		t.Fatalf("providers %v", app.LLM.Providers)
	}
	cfg.llm.order = []string{llm.Anthropic}
	if err := setupLLM(app, cfg); err != nil || app.LLM.Providers[llm.Anthropic] == nil {
		t.Fatalf("listed: %v %v", app.LLM.Providers, err)
	}
}
