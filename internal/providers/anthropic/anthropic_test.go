package anthropic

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
	var got request
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/messages" {
			t.Errorf("path = %s", r.URL.Path)
		}
		if r.Header.Get("x-api-key") != "test-key" || r.Header.Get("anthropic-version") != apiVersion {
			t.Errorf("headers = %v", r.Header)
		}
		_ = json.NewDecoder(r.Body).Decode(&got)
		_, _ = w.Write([]byte(`{"model":"claude-x","content":[{"type":"text","text":"Hello "},{"type":"text","text":"there"}],
			"stop_reason":"max_tokens","usage":{"input_tokens":12,"output_tokens":4}}`))
	}))
	defer srv.Close()

	temp := 1.5
	resp, err := New(srv.URL, "test-key", 1024, srv.Client()).Complete(context.Background(), llm.Request{
		Model: "claude-x",
		Messages: []llm.Message{
			{Role: "system", Content: "Be brief."},
			{Role: "system", Content: "Use English."},
			{Role: "user", Content: "first"},
			{Role: "user", Content: "second"},
			{Role: "assistant", Content: "ok"},
			{Role: "user", Content: "third"},
		},
		Temperature: &temp,
	})
	if err != nil {
		t.Fatal(err)
	}

	if got.System != "Be brief.\n\nUse English." {
		t.Errorf("system = %q", got.System)
	}
	wantMsgs := []llm.Message{{Role: "user", Content: "first\n\nsecond"}, {Role: "assistant", Content: "ok"}, {Role: "user", Content: "third"}}
	if len(got.Messages) != len(wantMsgs) {
		t.Fatalf("messages = %+v", got.Messages)
	}
	for i := range wantMsgs {
		if got.Messages[i] != wantMsgs[i] {
			t.Errorf("messages[%d] = %+v, want %+v", i, got.Messages[i], wantMsgs[i])
		}
	}
	if got.MaxTokens != 1024 {
		t.Errorf("max_tokens = %d, want default 1024", got.MaxTokens)
	}
	if got.Temperature == nil || *got.Temperature != 1 {
		t.Errorf("temperature = %v, want clamped to 1", got.Temperature)
	}

	want := llm.Response{Model: "claude-x", Content: "Hello there", FinishReason: "length", Usage: llm.Usage{PromptTokens: 12, CompletionTokens: 4}}
	if resp != want {
		t.Errorf("resp = %+v, want %+v", resp, want)
	}
}

func TestCompleteError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(529)
		_, _ = w.Write([]byte(`{"type":"error","error":{"type":"overloaded_error","message":"Overloaded"}}`))
	}))
	defer srv.Close()

	_, err := New(srv.URL, "k", 1024, srv.Client()).Complete(context.Background(), llm.Request{Model: "m"})
	var pe *llm.ProviderError
	if !errors.As(err, &pe) || pe.StatusCode != 529 || pe.Message != "Overloaded" {
		t.Fatalf("err = %#v", err)
	}
}

func TestFinishReason(t *testing.T) {
	for in, want := range map[string]string{"end_turn": "stop", "stop_sequence": "stop", "max_tokens": "length", "tool_use": "tool_calls", "refusal": "content_filter"} {
		if got := finishReason(in); got != want {
			t.Errorf("finishReason(%q) = %q, want %q", in, got, want)
		}
	}
}
