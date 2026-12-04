package ollama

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
		if r.URL.Path != "/api/chat" {
			t.Errorf("path = %s", r.URL.Path)
		}
		_ = json.NewDecoder(r.Body).Decode(&got)
		_, _ = w.Write([]byte(`{"model":"llama3.2:1b","message":{"role":"assistant","content":"hi"},
			"done_reason":"length","prompt_eval_count":9,"eval_count":3}`))
	}))
	defer srv.Close()

	maxTokens := 3
	resp, err := New(srv.URL, srv.Client()).Complete(context.Background(), llm.Request{
		Model:     "llama3.2:1b",
		Messages:  []llm.Message{{Role: "user", Content: "hello"}},
		MaxTokens: &maxTokens,
	})
	if err != nil {
		t.Fatal(err)
	}

	if got.Stream {
		t.Error("stream must be false: the gateway expects one JSON response")
	}
	if got.Options == nil || got.Options.NumPredict == nil || *got.Options.NumPredict != 3 {
		t.Errorf("options = %+v, want num_predict 3", got.Options)
	}
	want := llm.Response{Model: "llama3.2:1b", Content: "hi", FinishReason: "length", Usage: llm.Usage{PromptTokens: 9, CompletionTokens: 3}}
	if resp != want {
		t.Errorf("resp = %+v, want %+v", resp, want)
	}
}

func TestCompleteModelNotFound(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte(`{"error":"model \"nope\" not found, try pulling it first"}`))
	}))
	defer srv.Close()

	_, err := New(srv.URL, srv.Client()).Complete(context.Background(), llm.Request{Model: "nope"})
	var pe *llm.ProviderError
	if !errors.As(err, &pe) || pe.StatusCode != 404 || pe.Message != `model "nope" not found, try pulling it first` {
		t.Fatalf("err = %#v", err)
	}
}
