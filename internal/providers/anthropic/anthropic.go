package anthropic

import (
	"context"
	"net/http"
	"strings"

	"github.com/stackquack/llm-gateway/internal/llm"
	"github.com/stackquack/llm-gateway/internal/providers/httpjson"
)

const apiVersion = "2023-06-01"

type Provider struct {
	baseURL          string
	apiKey           string
	defaultMaxTokens int
	client           *http.Client
}

// defaultMaxTokens is used when the client doesn't set one, because Anthropic requires max_tokens.
func New(baseURL, apiKey string, defaultMaxTokens int, client *http.Client) *Provider {
	return &Provider{baseURL: baseURL, apiKey: apiKey, defaultMaxTokens: defaultMaxTokens, client: client}
}

func (p *Provider) Name() string { return "anthropic" }

type request struct {
	Model       string        `json:"model"`
	System      string        `json:"system,omitempty"`
	Messages    []llm.Message `json:"messages"`
	MaxTokens   int           `json:"max_tokens"`
	Temperature *float64      `json:"temperature,omitempty"`
	TopP        *float64      `json:"top_p,omitempty"`
}

type response struct {
	Model   string `json:"model"`
	Content []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	} `json:"content"`
	StopReason string `json:"stop_reason"`
	Usage      struct {
		InputTokens  int `json:"input_tokens"`
		OutputTokens int `json:"output_tokens"`
	} `json:"usage"`
}

func (p *Provider) Complete(ctx context.Context, req llm.Request) (llm.Response, error) {
	var out response
	headers := map[string]string{"x-api-key": p.apiKey, "anthropic-version": apiVersion}
	if err := httpjson.Post(ctx, p.client, p.baseURL+"/v1/messages", headers, p.translate(req), &out); err != nil {
		return llm.Response{}, httpjson.WrapError(p.Name(), err)
	}

	var text strings.Builder
	for _, block := range out.Content {
		if block.Type == "text" {
			text.WriteString(block.Text)
		}
	}
	return llm.Response{
		Model:        out.Model,
		Content:      text.String(),
		FinishReason: finishReason(out.StopReason),
		Usage:        llm.Usage{PromptTokens: out.Usage.InputTokens, CompletionTokens: out.Usage.OutputTokens},
	}, nil
}

// translate converts an OpenAI-style conversation into Anthropic's Messages API shape.
func (p *Provider) translate(req llm.Request) request {
	var system []string
	var msgs []llm.Message
	for _, m := range req.Messages {
		// Anthropic takes the system prompt as a separate field, not as a message.
		if m.Role == "system" {
			system = append(system, m.Content)
			continue
		}
		// Anthropic expects user and assistant turns to alternate, so consecutive same-role messages are merged.
		if n := len(msgs); n > 0 && msgs[n-1].Role == m.Role {
			msgs[n-1].Content += "\n\n" + m.Content
			continue
		}
		msgs = append(msgs, m)
	}

	maxTokens := p.defaultMaxTokens
	if req.MaxTokens != nil {
		maxTokens = *req.MaxTokens
	}

	// OpenAI's temperature range is 0–2; Anthropic's is 0–1.
	temperature := req.Temperature
	if temperature != nil && *temperature > 1 {
		one := 1.0
		temperature = &one
	}

	return request{
		Model:       req.Model,
		System:      strings.Join(system, "\n\n"),
		Messages:    msgs,
		MaxTokens:   maxTokens,
		Temperature: temperature,
		TopP:        req.TopP,
	}
}

func finishReason(stopReason string) string {
	switch stopReason {
	case "max_tokens":
		return "length"
	case "tool_use":
		return "tool_calls"
	case "refusal":
		return "content_filter"
	default: // end_turn, stop_sequence
		return "stop"
	}
}
