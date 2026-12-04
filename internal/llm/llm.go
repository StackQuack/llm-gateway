// Package llm defines the provider-neutral request and response types the gateway works with.
// The HTTP API translates the OpenAI wire format into these, and each provider adapter
// translates them into its own wire format.
package llm

import (
	"context"
	"fmt"
)

type Message struct {
	Role    string `json:"role"` // system | user | assistant
	Content string `json:"content"`
}

type Request struct {
	Model       string
	Messages    []Message
	Temperature *float64 // nil means "provider default"
	TopP        *float64
	MaxTokens   *int
}

type Usage struct {
	PromptTokens     int
	CompletionTokens int
}

type Response struct {
	Model        string // the model that actually served the request, as the provider reports it
	Content      string
	FinishReason string // OpenAI vocabulary: stop | length | content_filter | tool_calls
	Usage        Usage
}

type Provider interface {
	Name() string
	Complete(ctx context.Context, req Request) (Response, error)
}

// ProviderError is returned by adapters when the provider call fails.
type ProviderError struct {
	Provider   string
	StatusCode int // upstream HTTP status; 0 when no response was received (network error, timeout)
	Message    string
	Err        error
}

func (e *ProviderError) Error() string {
	if e.StatusCode == 0 {
		return fmt.Sprintf("%s: %s", e.Provider, e.Message)
	}
	return fmt.Sprintf("%s: HTTP %d: %s", e.Provider, e.StatusCode, e.Message)
}

func (e *ProviderError) Unwrap() error { return e.Err }
