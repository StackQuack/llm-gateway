package openai

import (
	"context"
	"net/http"

	"github.com/stackquack/llm-gateway/internal/llm"
	"github.com/stackquack/llm-gateway/internal/providers/httpjson"
)

type Provider struct {
	baseURL string
	apiKey  string
	client  *http.Client
}

func New(baseURL, apiKey string, client *http.Client) *Provider {
	return &Provider{baseURL: baseURL, apiKey: apiKey, client: client}
}

func (p *Provider) Name() string { return "openai" }

type request struct {
	Model       string        `json:"model"`
	Messages    []llm.Message `json:"messages"`
	Temperature *float64      `json:"temperature,omitempty"`
	TopP        *float64      `json:"top_p,omitempty"`
	// OpenAI's reasoning models reject the older max_tokens field; every current chat model accepts this one.
	MaxCompletionTokens *int `json:"max_completion_tokens,omitempty"`
}

type response struct {
	Model   string `json:"model"`
	Choices []struct {
		Message      llm.Message `json:"message"`
		FinishReason string      `json:"finish_reason"`
	} `json:"choices"`
	Usage struct {
		PromptTokens     int `json:"prompt_tokens"`
		CompletionTokens int `json:"completion_tokens"`
	} `json:"usage"`
}

func (p *Provider) Complete(ctx context.Context, req llm.Request) (llm.Response, error) {
	body := request{
		Model:               req.Model,
		Messages:            req.Messages,
		Temperature:         req.Temperature,
		TopP:                req.TopP,
		MaxCompletionTokens: req.MaxTokens,
	}
	var out response
	headers := map[string]string{"Authorization": "Bearer " + p.apiKey}
	if err := httpjson.Post(ctx, p.client, p.baseURL+"/chat/completions", headers, body, &out); err != nil {
		return llm.Response{}, httpjson.WrapError(p.Name(), err)
	}
	if len(out.Choices) == 0 {
		return llm.Response{}, &llm.ProviderError{Provider: p.Name(), StatusCode: http.StatusOK, Message: "response had no choices"}
	}
	return llm.Response{
		Model:        out.Model,
		Content:      out.Choices[0].Message.Content,
		FinishReason: out.Choices[0].FinishReason,
		Usage:        llm.Usage{PromptTokens: out.Usage.PromptTokens, CompletionTokens: out.Usage.CompletionTokens},
	}, nil
}
