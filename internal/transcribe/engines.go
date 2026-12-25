package transcribe

import (
	"errors"
	"fmt"
	"strings"
)

// DefaultEngineOrder is the default OASA_TRANSCRIBE_ENGINES: local
// whisper.cpp first, then the free Cloudflare Workers AI tier.
const DefaultEngineOrder = "whisper-local,workers-ai"

// engineKeys maps the names used in OASA_TRANSCRIBE_ENGINES to the keys of
// the configured engine map. "openai-api" is the paid OpenAI-compatible
// API ("cloud").
var engineKeys = map[string]string{"whisper-local": "local", "workers-ai": "workers-ai", "openai-api": "cloud"}

// PaidEngine is the key of the paid external API. It is never chosen
// automatically unless it is listed and explicitly enabled.
const PaidEngine = "cloud"

// ParseEngineOrder parses a comma-separated engine order into engine map
// keys. Empty means DefaultEngineOrder.
func ParseEngineOrder(value string) ([]string, error) {
	if strings.TrimSpace(value) == "" {
		value = DefaultEngineOrder
	}
	var order []string
	seen := map[string]bool{}
	for _, name := range strings.Split(value, ",") {
		name = strings.ToLower(strings.TrimSpace(name))
		key, ok := engineKeys[name]
		if !ok {
			return nil, fmt.Errorf("unknown transcription engine %q: use whisper-local, workers-ai or openai-api", name)
		}
		if seen[key] {
			return nil, errors.New("a transcription engine is listed twice")
		}
		seen[key] = true
		order = append(order, key)
	}
	return order, nil
}

// EngineName is the OASA_TRANSCRIBE_ENGINES name of an engine key.
func EngineName(key string) string {
	for name, k := range engineKeys {
		if k == key {
			return name
		}
	}
	return key
}

// Selection is the outcome of choosing an engine automatically.
type Selection struct {
	// Engine is the chosen engine key, or "" when none can run now.
	Engine string
	// WaitBudget is true when no engine can run now but a listed engine
	// will have budget again after the daily reset (or budgetLeft left it out
	// for another reason).
	WaitBudget bool
}

// Select returns the first engine in order that is configured and, when it
// has a budget, has enough budget left. The paid API is skipped unless
// paidAllowed (listed and explicitly enabled by the administrator).
func Select(order []string, engines map[string]Engine, paidAllowed bool, budgetLeft func(key string) bool) Selection {
	var result Selection
	for _, key := range order {
		if engines[key] == nil || (key == PaidEngine && !paidAllowed) {
			continue
		}
		if budgetLeft != nil && !budgetLeft(key) {
			result.WaitBudget = true
			continue
		}
		return Selection{Engine: key}
	}
	return result
}
