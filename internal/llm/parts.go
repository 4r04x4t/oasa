package llm

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
)

// PartCache keeps the map step's results of a long summary or question
// (partial summaries, extracted passages), so a run that is held partway,
// for example by the daily Workers AI budget or a rate limit, resumes after
// the chunks it already finished instead of paying for them again.
type PartCache interface {
	GetPart(ctx context.Context, key string) (string, bool)
	PutPart(ctx context.Context, key, text string)
}

// partKey identifies one map call: the provider and model, the prompt
// version, the answer language, the question (for Ask) and the chunk.
func partKey(p Provider, prompt, language, question, label, context, text string) string {
	h := sha256.New()
	for _, field := range []string{p.Name(), p.Model(), prompt, language, question, label, context, text} {
		h.Write([]byte(field))
		h.Write([]byte{0})
	}
	return hex.EncodeToString(h.Sum(nil))
}

func getPart(ctx context.Context, cache PartCache, key string) (string, bool) {
	if cache == nil {
		return "", false
	}
	return cache.GetPart(ctx, key)
}

func putPart(ctx context.Context, cache PartCache, key, text string) {
	if cache != nil {
		cache.PutPart(ctx, key, text)
	}
}
