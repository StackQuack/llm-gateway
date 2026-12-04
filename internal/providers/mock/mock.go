// Package mock is a fake provider for development and tests: it never calls a real API,
// and it can be made slow (Latency) or unreliable (ErrorRate; 1.0 simulates an outage).
package mock

import (
	"context"
	"math/rand/v2"
	"net/http"
	"time"

	"github.com/stackquack/llm-gateway/internal/llm"
)

type Provider struct {
	latency   time.Duration
	errorRate float64
	random    func() float64
}

func New(latency time.Duration, errorRate float64) *Provider {
	return &Provider{latency: latency, errorRate: errorRate, random: rand.Float64}
}

func (p *Provider) Name() string { return "mock" }

func (p *Provider) Complete(ctx context.Context, req llm.Request) (llm.Response, error) {
	if p.latency > 0 {
		timer := time.NewTimer(p.latency)
		defer timer.Stop()
		select {
		case <-timer.C:
		case <-ctx.Done():
			return llm.Response{}, &llm.ProviderError{Provider: p.Name(), Message: ctx.Err().Error(), Err: ctx.Err()}
		}
	}

	if p.errorRate > 0 && p.random() < p.errorRate {
		return llm.Response{}, &llm.ProviderError{
			Provider:   p.Name(),
			StatusCode: http.StatusServiceUnavailable,
			Message:    "simulated failure",
		}
	}

	var prompt, lastUser string
	for _, m := range req.Messages {
		prompt += m.Content
		if m.Role == "user" {
			lastUser = m.Content
		}
	}
	content := "Mock response to: " + truncate(lastUser, 200)

	completion := estimateTokens(content)
	finish := "stop"
	if req.MaxTokens != nil && completion > *req.MaxTokens {
		completion = *req.MaxTokens
		finish = "length"
	}

	return llm.Response{
		Model:        req.Model,
		Content:      content,
		FinishReason: finish,
		Usage:        llm.Usage{PromptTokens: estimateTokens(prompt), CompletionTokens: completion},
	}, nil
}

// estimateTokens uses the common rule of thumb of about 4 characters per token.
func estimateTokens(s string) int {
	return (len(s) + 3) / 4
}

func truncate(s string, maxRunes int) string {
	r := []rune(s)
	if len(r) <= maxRunes {
		return s
	}
	return string(r[:maxRunes]) + "..."
}
