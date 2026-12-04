package providers

import (
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/stackquack/llm-gateway/internal/llm"
)

// Registry maps a client-supplied model name to a provider.
// This is the Milestone 1 stand-in; Milestone 2 replaces it with the model_registry table.
type Registry struct {
	providers map[string]llm.Provider
	fallback  string
}

var knownProviders = map[string]bool{"mock": true, "openai": true, "anthropic": true, "ollama": true}

var prefixRules = []struct{ prefix, provider string }{
	{"mock", "mock"},
	{"gpt-", "openai"},
	{"claude-", "anthropic"},
}

// NewRegistry registers the configured providers. Bare model names that match no prefix rule go to fallback.
func NewRegistry(fallback string, ps ...llm.Provider) *Registry {
	r := &Registry{providers: make(map[string]llm.Provider, len(ps)), fallback: fallback}
	for _, p := range ps {
		r.providers[p.Name()] = p
	}
	return r
}

// Resolve accepts "provider/model" (e.g. "openai/o3-mini") or a bare model name matched by prefix.
// It returns the provider and the model name to send to it.
func (r *Registry) Resolve(model string) (llm.Provider, string, error) {
	// Ollama model names can contain "/" too (e.g. "hf.co/org/model"), so only a known provider name counts as a prefix.
	if name, rest, ok := strings.Cut(model, "/"); ok && knownProviders[name] {
		p, ok := r.providers[name]
		if !ok {
			return nil, "", fmt.Errorf("provider %q is not configured", name)
		}
		return p, rest, nil
	}

	name := r.fallback
	for _, rule := range prefixRules {
		if strings.HasPrefix(model, rule.prefix) {
			name = rule.provider
			break
		}
	}
	p, ok := r.providers[name]
	if !ok {
		return nil, "", fmt.Errorf("model %q needs provider %q, which is not configured", model, name)
	}
	return p, model, nil
}

// Names lists the configured providers.
func (r *Registry) Names() []string {
	return slices.Sorted(maps.Keys(r.providers))
}
