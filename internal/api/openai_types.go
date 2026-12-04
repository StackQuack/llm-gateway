package api

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/stackquack/llm-gateway/internal/llm"
)

// chatRequest is the OpenAI chat completions request as clients send it.
// Fields the gateway can't honor yet are decoded only so validate can reject them.
type chatRequest struct {
	Model               string          `json:"model"`
	Messages            []chatMessage   `json:"messages"`
	Temperature         *float64        `json:"temperature"`
	TopP                *float64        `json:"top_p"`
	MaxTokens           *int            `json:"max_tokens"`
	MaxCompletionTokens *int            `json:"max_completion_tokens"`
	Stream              bool            `json:"stream"`
	N                   *int            `json:"n"`
	Tools               json.RawMessage `json:"tools"`
}

type chatMessage struct {
	Role    string
	Content string
}

// UnmarshalJSON accepts content as a plain string or as an array of typed parts, as OpenAI does.
func (m *chatMessage) UnmarshalJSON(data []byte) error {
	var raw struct {
		Role    string          `json:"role"`
		Content json.RawMessage `json:"content"`
	}
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	m.Role = raw.Role

	if len(raw.Content) == 0 || string(raw.Content) == "null" {
		return nil
	}
	if json.Unmarshal(raw.Content, &m.Content) == nil {
		return nil
	}
	var parts []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}
	if err := json.Unmarshal(raw.Content, &parts); err != nil {
		return errors.New("message content must be a string or an array of content parts")
	}
	texts := make([]string, 0, len(parts))
	for _, p := range parts {
		if p.Type != "text" {
			return fmt.Errorf("content part type %q is not supported", p.Type)
		}
		texts = append(texts, p.Text)
	}
	m.Content = strings.Join(texts, "\n")
	return nil
}

func (r chatRequest) validate() (llm.Request, error) {
	switch {
	case r.Model == "":
		return llm.Request{}, errors.New("model is required")
	case len(r.Messages) == 0:
		return llm.Request{}, errors.New("messages must not be empty")
	case r.Stream:
		return llm.Request{}, errors.New("streaming is not supported yet; set stream to false")
	case r.N != nil && *r.N != 1:
		return llm.Request{}, errors.New("n other than 1 is not supported")
	case len(r.Tools) > 0 && string(r.Tools) != "null":
		return llm.Request{}, errors.New("tools are not supported yet")
	case r.Temperature != nil && (*r.Temperature < 0 || *r.Temperature > 2):
		return llm.Request{}, errors.New("temperature must be between 0 and 2")
	case r.TopP != nil && (*r.TopP < 0 || *r.TopP > 1):
		return llm.Request{}, errors.New("top_p must be between 0 and 1")
	}

	// max_completion_tokens is OpenAI's newer name for max_tokens; prefer it when both are sent.
	maxTokens := r.MaxTokens
	if r.MaxCompletionTokens != nil {
		maxTokens = r.MaxCompletionTokens
	}
	if maxTokens != nil && *maxTokens <= 0 {
		return llm.Request{}, errors.New("max_tokens must be positive")
	}

	msgs := make([]llm.Message, len(r.Messages))
	for i, m := range r.Messages {
		role := m.Role
		if role == "developer" { // OpenAI's newer name for the system role
			role = "system"
		}
		if role != "system" && role != "user" && role != "assistant" {
			return llm.Request{}, fmt.Errorf("messages[%d]: role %q is not supported", i, m.Role)
		}
		msgs[i] = llm.Message{Role: role, Content: m.Content}
	}

	return llm.Request{
		Model:       r.Model,
		Messages:    msgs,
		Temperature: r.Temperature,
		TopP:        r.TopP,
		MaxTokens:   maxTokens,
	}, nil
}

type chatResponse struct {
	ID      string       `json:"id"`
	Object  string       `json:"object"`
	Created int64        `json:"created"`
	Model   string       `json:"model"`
	Choices []chatChoice `json:"choices"`
	Usage   chatUsage    `json:"usage"`
}

type chatChoice struct {
	Index        int         `json:"index"`
	Message      llm.Message `json:"message"`
	FinishReason string      `json:"finish_reason"`
}

type chatUsage struct {
	PromptTokens     int `json:"prompt_tokens"`
	CompletionTokens int `json:"completion_tokens"`
	TotalTokens      int `json:"total_tokens"`
}

type errorBody struct {
	Error errorDetail `json:"error"`
}

type errorDetail struct {
	Type    string `json:"type"`
	Message string `json:"message"`
}
