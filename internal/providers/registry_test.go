package providers

import (
	"context"
	"testing"

	"github.com/stackquack/llm-gateway/internal/llm"
)

type named string

func (n named) Name() string { return string(n) }
func (n named) Complete(context.Context, llm.Request) (llm.Response, error) {
	return llm.Response{}, nil
}

func TestResolve(t *testing.T) {
	r := NewRegistry("ollama", named("mock"), named("ollama"), named("openai"))

	cases := []struct{ model, wantProvider, wantModel string }{
		{"mock", "mock", "mock"},
		{"mock-large", "mock", "mock-large"},
		{"gpt-4o-mini", "openai", "gpt-4o-mini"},
		{"openai/o3-mini", "openai", "o3-mini"},
		{"ollama/llama3.2:1b", "ollama", "llama3.2:1b"},
		{"llama3.2:1b", "ollama", "llama3.2:1b"},
		{"hf.co/org/model", "ollama", "hf.co/org/model"}, // "/" but not a provider prefix
	}
	for _, tc := range cases {
		p, model, err := r.Resolve(tc.model)
		if err != nil {
			t.Errorf("Resolve(%q): %v", tc.model, err)
			continue
		}
		if p.Name() != tc.wantProvider || model != tc.wantModel {
			t.Errorf("Resolve(%q) = %s, %q; want %s, %q", tc.model, p.Name(), model, tc.wantProvider, tc.wantModel)
		}
	}
}

func TestResolveUnconfigured(t *testing.T) {
	r := NewRegistry("ollama", named("mock"), named("ollama"))

	for _, model := range []string{"claude-sonnet-x", "anthropic/claude-sonnet-x"} {
		if _, _, err := r.Resolve(model); err == nil {
			t.Errorf("Resolve(%q) should fail when anthropic has no API key", model)
		}
	}
}

func TestNamesSorted(t *testing.T) {
	r := NewRegistry("ollama", named("ollama"), named("mock"))
	if got := r.Names(); len(got) != 2 || got[0] != "mock" || got[1] != "ollama" {
		t.Errorf("Names = %v", got)
	}
}
