package openai

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stackquack/llm-gateway/internal/llm"
)

func TestComplete(t *testing.T) {
	var gotBody map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/chat/completions" {
			t.Errorf("path = %s", r.URL.Path)
		}
		if got := r.Header.Get("Authorization"); got != "Bearer test-key" {
			t.Errorf("Authorization = %q", got)
		}
		_ = json.NewDecoder(r.Body).Decode(&gotBody)
		_, _ = w.Write([]byte(`{"model":"gpt-x-2026","choices":[{"message":{"role":"assistant","content":"hi"},"finish_reason":"stop"}],
			"usage":{"prompt_tokens":5,"completion_tokens":1}}`))
	}))
	defer srv.Close()

	maxTokens := 50
	resp, err := New(srv.URL+"/v1", "test-key", srv.Client()).Complete(context.Background(), llm.Request{
		Model:     "gpt-x",
		Messages:  []llm.Message{{Role: "user", Content: "hello"}},
		MaxTokens: &maxTokens,
	})
	if err != nil {
		t.Fatal(err)
	}

	if gotBody["max_completion_tokens"] != float64(50) {
		t.Errorf("max_completion_tokens = %v", gotBody["max_completion_tokens"])
	}
	if _, sent := gotBody["temperature"]; sent {
		t.Error("unset temperature should be omitted so the provider default applies")
	}
	want := llm.Response{Model: "gpt-x-2026", Content: "hi", FinishReason: "stop", Usage: llm.Usage{PromptTokens: 5, CompletionTokens: 1}}
	if resp != want {
		t.Errorf("resp = %+v, want %+v", resp, want)
	}
}

func TestCompleteError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = w.Write([]byte(`{"error":{"message":"Rate limit reached","type":"requests"}}`))
	}))
	defer srv.Close()

	_, err := New(srv.URL, "k", srv.Client()).Complete(context.Background(), llm.Request{Model: "m"})
	var pe *llm.ProviderError
	if !errors.As(err, &pe) || pe.StatusCode != 429 || pe.Message != "Rate limit reached" || pe.Provider != "openai" {
		t.Fatalf("err = %#v", err)
	}
}
