package ollama

import (
	"context"
	"net/http"

	"github.com/stackquack/llm-gateway/internal/llm"
	"github.com/stackquack/llm-gateway/internal/providers/httpjson"
)

// Provider talks to Ollama's native /api/chat endpoint.
type Provider struct {
	baseURL string
	client  *http.Client
}

func New(baseURL string, client *http.Client) *Provider {
	return &Provider{baseURL: baseURL, client: client}
}

func (p *Provider) Name() string { return "ollama" }

type request struct {
	Model    string        `json:"model"`
	Messages []llm.Message `json:"messages"`
	Stream   bool          `json:"stream"`
	Options  *options      `json:"options,omitempty"`
}

type options struct {
	Temperature *float64 `json:"temperature,omitempty"`
	TopP        *float64 `json:"top_p,omitempty"`
	NumPredict  *int     `json:"num_predict,omitempty"` // Ollama's name for max output tokens
}

type response struct {
	Model           string      `json:"model"`
	Message         llm.Message `json:"message"`
	DoneReason      string      `json:"done_reason"`
	PromptEvalCount int         `json:"prompt_eval_count"`
	EvalCount       int         `json:"eval_count"`
}

func (p *Provider) Complete(ctx context.Context, req llm.Request) (llm.Response, error) {
	body := request{Model: req.Model, Messages: req.Messages}
	if req.Temperature != nil || req.TopP != nil || req.MaxTokens != nil {
		body.Options = &options{Temperature: req.Temperature, TopP: req.TopP, NumPredict: req.MaxTokens}
	}

	var out response
	if err := httpjson.Post(ctx, p.client, p.baseURL+"/api/chat", nil, body, &out); err != nil {
		return llm.Response{}, httpjson.WrapError(p.Name(), err)
	}

	finish := out.DoneReason
	if finish != "length" {
		finish = "stop"
	}
	return llm.Response{
		Model:        out.Model,
		Content:      out.Message.Content,
		FinishReason: finish,
		Usage:        llm.Usage{PromptTokens: out.PromptEvalCount, CompletionTokens: out.EvalCount},
	}, nil
}
