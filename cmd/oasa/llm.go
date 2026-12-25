package main

import (
	"errors"
	"log"
	"strings"

	"onlineaudiostreamarchiver/internal/llm"
	"onlineaudiostreamarchiver/internal/server"
)

// llmSettings are the language model settings (settings group "AI").
type llmSettings struct {
	order                        []string
	workersModel, translateModel string
	localURL, localModel         string
	anthropicKey, anthropicModel string
	targets                      []string
	users                        bool
}

func parseLLMSettings(get func(string) string) (llmSettings, error) {
	var l llmSettings
	var err error
	if l.order, err = llm.ParseOrder(get("OASA_LLM_PROVIDERS")); err != nil {
		return l, errors.New("OASA_LLM_PROVIDERS must list workers-ai, local or anthropic, separated by commas")
	}
	l.workersModel = strings.TrimSpace(get("OASA_LLM_MODEL_WORKERS_AI"))
	l.translateModel = strings.TrimSpace(get("OASA_LLM_TRANSLATE_MODEL_WORKERS_AI"))
	if l.workersModel != "" && !llm.ValidModel(l.workersModel) || l.translateModel != "" && !llm.ValidModel(l.translateModel) {
		return l, errors.New("invalid Workers AI model name")
	}
	l.localURL = strings.TrimSpace(get("OASA_LLM_LOCAL_URL"))
	l.localModel = strings.TrimSpace(get("OASA_LLM_LOCAL_MODEL"))
	if l.localURL != "" {
		if _, err := llm.NewLocal(l.localURL, l.localModel); err != nil {
			return l, err
		}
	}
	l.anthropicKey = strings.TrimSpace(get("OASA_ANTHROPIC_API_KEY"))
	l.anthropicModel = strings.TrimSpace(get("OASA_LLM_MODEL_ANTHROPIC"))
	if l.anthropicKey != "" {
		if _, err := llm.NewAnthropic(l.anthropicKey, l.anthropicModel); err != nil {
			return l, err
		}
	} else if !llm.ValidAnthropicModel(l.anthropicModel) {
		return l, errors.New("OASA_LLM_MODEL_ANTHROPIC must be claude-haiku-5-5 or claude-sonnet-5-5")
	}
	targets := get("OASA_LLM_TARGETS")
	if strings.TrimSpace(targets) == "" {
		targets = "en,hu"
	}
	if l.targets, err = llm.ParseLanguages(targets); err != nil || len(l.targets) == 0 || len(l.targets) > 10 {
		return l, errors.New("OASA_LLM_TARGETS must list 1 to 10 language codes such as en,hu")
	}
	if l.users, err = envBool(get, "OASA_LLM_USERS", false); err != nil {
		return l, err
	}
	return l, nil
}

// setupLLM adds the configured language model providers to app. It runs
// after setupTranscription, whose Workers AI budget it shares.
func setupLLM(app *server.Server, cfg config) error {
	l := cfg.llm
	conf := &server.LLMConfig{Providers: map[string]llm.Provider{}, Order: l.order, Targets: l.targets, Users: l.users}
	t := cfg.transcription
	if t.workersAccount != "" {
		if app.Transcription != nil {
			conf.Budget = app.Transcription.Budget
		}
		provider, err := llm.NewWorkersAI(t.workersAccount, t.workersToken, l.workersModel, l.translateModel, conf.Budget)
		if err != nil {
			return err
		}
		conf.Providers[llm.WorkersAI] = provider
		log.Printf("Workers AI language model %s is configured: text to summarize or translate is sent to Cloudflare (shared daily Neuron budget)", provider.Model())
	}
	if l.localURL != "" {
		provider, err := llm.NewLocal(l.localURL, l.localModel)
		if err != nil {
			return err
		}
		provider.Context = cfg.llmContext
		provider.SetTimeout(cfg.llmTimeout)
		conf.Providers[llm.Local] = provider
		log.Printf("local language model %s is configured", provider.Model())
	}
	if l.anthropicKey != "" {
		listed := false
		for _, key := range l.order {
			listed = listed || key == llm.Anthropic
		}
		if listed {
			provider, err := llm.NewAnthropic(l.anthropicKey, l.anthropicModel)
			if err != nil {
				return err
			}
			conf.Providers[llm.Anthropic] = provider
			log.Printf("the paid Claude API (%s) may be used for requested summaries and translations; never for automatic ones", provider.Model())
		} else {
			log.Printf("an Anthropic API key is set but anthropic is not listed in OASA_LLM_PROVIDERS, so the Claude API is not used")
		}
	}
	app.LLM = conf
	return nil
}
