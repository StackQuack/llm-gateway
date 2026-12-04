package mock

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/stackquack/llm-gateway/internal/llm"
)

var req = llm.Request{Model: "mock", Messages: []llm.Message{
	{Role: "system", Content: "be nice"},
	{Role: "user", Content: "What is 2+2?"},
}}

func TestEchoesLastUserMessage(t *testing.T) {
	resp, err := New(0, 0).Complete(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	if resp.Content != "Mock response to: What is 2+2?" || resp.Model != "mock" || resp.FinishReason != "stop" {
		t.Errorf("resp = %+v", resp)
	}
	if resp.Usage.PromptTokens == 0 || resp.Usage.CompletionTokens == 0 {
		t.Errorf("usage = %+v, want non-zero estimates", resp.Usage)
	}
}

func TestMaxTokensTruncates(t *testing.T) {
	limited := req
	one := 1
	limited.MaxTokens = &one
	resp, _ := New(0, 0).Complete(context.Background(), limited)
	if resp.FinishReason != "length" || resp.Usage.CompletionTokens != 1 {
		t.Errorf("resp = %+v, want length/1", resp)
	}
}

func TestErrorRate(t *testing.T) {
	_, err := New(0, 1).Complete(context.Background(), req)
	var pe *llm.ProviderError
	if !errors.As(err, &pe) || pe.StatusCode != 503 {
		t.Fatalf("err = %v, want 503 ProviderError", err)
	}

	p := New(0, 0.5)
	p.random = func() float64 { return 0.9 }
	if _, err := p.Complete(context.Background(), req); err != nil {
		t.Errorf("roll above error rate should succeed, got %v", err)
	}
}

func TestLatencyRespectsCancellation(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()

	start := time.Now()
	_, err := New(time.Minute, 0).Complete(ctx, req)
	if time.Since(start) > time.Second {
		t.Fatal("mock ignored context cancellation")
	}
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("err = %v, want DeadlineExceeded", err)
	}
}

func TestTruncateIsRuneSafe(t *testing.T) {
	got := truncate(strings.Repeat("é", 5), 3)
	if got != "ééé..." {
		t.Errorf("truncate = %q", got)
	}
}
