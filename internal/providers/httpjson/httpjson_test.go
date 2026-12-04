package httpjson

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/stackquack/llm-gateway/internal/llm"
)

func TestErrorMessage(t *testing.T) {
	cases := map[string]string{
		`{"error":{"message":"bad key","type":"auth"}}`:     "bad key",
		`{"type":"error","error":{"message":"Overloaded"}}`: "Overloaded",
		`{"error":"model not found"}`:                       "model not found",
		`upstream connect error`:                            "upstream connect error",
	}
	for body, want := range cases {
		if got := ErrorMessage([]byte(body)); got != want {
			t.Errorf("ErrorMessage(%s) = %q, want %q", body, got, want)
		}
	}
	if got := ErrorMessage([]byte(strings.Repeat("x", 500))); len(got) > 210 {
		t.Errorf("long body not truncated: %d chars", len(got))
	}
}

func TestWrapErrorKeepsNetworkCause(t *testing.T) {
	err := WrapError("openai", context.DeadlineExceeded)
	var pe *llm.ProviderError
	if !errors.As(err, &pe) || pe.StatusCode != 0 {
		t.Fatalf("err = %#v", err)
	}
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Error("wrapped error should still match context.DeadlineExceeded")
	}
}
