package api

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/stackquack/llm-gateway/internal/llm"
)

type fakeProvider struct {
	resp  llm.Response
	err   error
	block bool
	got   llm.Request
}

func (f *fakeProvider) Name() string { return "fake" }

func (f *fakeProvider) Complete(ctx context.Context, req llm.Request) (llm.Response, error) {
	f.got = req
	if f.block {
		<-ctx.Done()
		return llm.Response{}, &llm.ProviderError{Provider: "fake", Message: ctx.Err().Error(), Err: ctx.Err()}
	}
	return f.resp, f.err
}

type fakeResolver struct {
	p   llm.Provider
	err error
}

func (r fakeResolver) Resolve(model string) (llm.Provider, string, error) {
	return r.p, "resolved-" + model, r.err
}

func do(t *testing.T, h http.Handler, body string) *httptest.ResponseRecorder {
	t.Helper()
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(body)))
	return rec
}

func newHandler(p llm.Provider, timeout time.Duration) *ChatHandler {
	return NewChatHandler(fakeResolver{p: p}, timeout, slog.New(slog.NewTextHandler(io.Discard, nil)))
}

func decodeError(t *testing.T, rec *httptest.ResponseRecorder) errorDetail {
	t.Helper()
	var body errorBody
	if err := json.NewDecoder(rec.Body).Decode(&body); err != nil {
		t.Fatalf("decode error body: %v", err)
	}
	return body.Error
}

const validBody = `{"model":"m","messages":[{"role":"user","content":"hi"}]}`

func TestChatSuccess(t *testing.T) {
	p := &fakeProvider{resp: llm.Response{
		Model: "m-2026", Content: "hello", FinishReason: "stop",
		Usage: llm.Usage{PromptTokens: 3, CompletionTokens: 2},
	}}
	rec := do(t, newHandler(p, time.Second), validBody)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body)
	}
	if got := rec.Header().Get("X-Gateway-Model-Used"); got != "m-2026" {
		t.Errorf("X-Gateway-Model-Used = %q", got)
	}
	var resp chatResponse
	if err := json.NewDecoder(rec.Body).Decode(&resp); err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(resp.ID, "gw-") || resp.Object != "chat.completion" {
		t.Errorf("id/object = %q/%q", resp.ID, resp.Object)
	}
	if len(resp.Choices) != 1 || resp.Choices[0].Message.Content != "hello" || resp.Choices[0].Message.Role != "assistant" {
		t.Errorf("choices = %+v", resp.Choices)
	}
	if resp.Usage.TotalTokens != 5 {
		t.Errorf("total_tokens = %d, want 5", resp.Usage.TotalTokens)
	}
	if p.got.Model != "resolved-m" {
		t.Errorf("provider got model %q, want the resolved name", p.got.Model)
	}
}

func TestChatRejectsBadRequests(t *testing.T) {
	cases := map[string]string{
		"not json":        `{`,
		"no model":        `{"messages":[{"role":"user","content":"hi"}]}`,
		"no messages":     `{"model":"m","messages":[]}`,
		"stream":          `{"model":"m","stream":true,"messages":[{"role":"user","content":"hi"}]}`,
		"n > 1":           `{"model":"m","n":2,"messages":[{"role":"user","content":"hi"}]}`,
		"tools":           `{"model":"m","tools":[{"type":"function"}],"messages":[{"role":"user","content":"hi"}]}`,
		"tool role":       `{"model":"m","messages":[{"role":"tool","content":"hi"}]}`,
		"temperature 3":   `{"model":"m","temperature":3,"messages":[{"role":"user","content":"hi"}]}`,
		"zero max_tokens": `{"model":"m","max_tokens":0,"messages":[{"role":"user","content":"hi"}]}`,
		"image content":   `{"model":"m","messages":[{"role":"user","content":[{"type":"image_url"}]}]}`,
		"numeric content": `{"model":"m","messages":[{"role":"user","content":42}]}`,
	}
	for name, body := range cases {
		t.Run(name, func(t *testing.T) {
			p := &fakeProvider{}
			rec := do(t, newHandler(p, time.Second), body)
			if rec.Code != http.StatusBadRequest {
				t.Fatalf("status = %d, want 400 (body %s)", rec.Code, rec.Body)
			}
			if e := decodeError(t, rec); e.Type != "invalid_request" {
				t.Errorf("error type = %q", e.Type)
			}
			if p.got.Model != "" {
				t.Error("provider should not be called for an invalid request")
			}
		})
	}
}

func TestChatNormalizesRequest(t *testing.T) {
	p := &fakeProvider{resp: llm.Response{Model: "m"}}
	body := `{"model":"m","max_tokens":10,"max_completion_tokens":20,"messages":[
		{"role":"developer","content":"be brief"},
		{"role":"user","content":[{"type":"text","text":"part one"},{"type":"text","text":"part two"}]}]}`
	if rec := do(t, newHandler(p, time.Second), body); rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body)
	}

	if p.got.MaxTokens == nil || *p.got.MaxTokens != 20 {
		t.Errorf("MaxTokens = %v, want 20 from max_completion_tokens", p.got.MaxTokens)
	}
	if p.got.Messages[0].Role != "system" {
		t.Errorf("developer role became %q, want system", p.got.Messages[0].Role)
	}
	if p.got.Messages[1].Content != "part one\npart two" {
		t.Errorf("content parts joined to %q", p.got.Messages[1].Content)
	}
}

func TestChatResolveError(t *testing.T) {
	h := NewChatHandler(fakeResolver{err: errors.New("provider \"openai\" is not configured")}, time.Second,
		slog.New(slog.NewTextHandler(io.Discard, nil)))
	rec := do(t, h, validBody)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400", rec.Code)
	}
}

func TestChatProviderErrors(t *testing.T) {
	cases := []struct {
		name     string
		err      error
		wantCode int
		wantType string
		wantMsg  string
	}{
		{"upstream 400 is the client's problem", &llm.ProviderError{Provider: "fake", StatusCode: 400, Message: "max_tokens too large"},
			http.StatusBadRequest, "invalid_request", "max_tokens too large"},
		{"upstream 404 (unknown model)", &llm.ProviderError{Provider: "fake", StatusCode: 404, Message: "model not found"},
			http.StatusBadRequest, "invalid_request", "model not found"},
		{"upstream 503", &llm.ProviderError{Provider: "fake", StatusCode: 503, Message: "overloaded"},
			http.StatusBadGateway, "provider_error", "returned HTTP 503"},
		{"bad gateway key does not leak provider message", &llm.ProviderError{Provider: "fake", StatusCode: 401, Message: "Incorrect API key sk-abc"},
			http.StatusBadGateway, "provider_error", "returned HTTP 401"},
		{"network error", &llm.ProviderError{Provider: "fake", Message: "connection refused"},
			http.StatusBadGateway, "provider_error", "unreachable"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rec := do(t, newHandler(&fakeProvider{err: tc.err}, time.Second), validBody)
			if rec.Code != tc.wantCode {
				t.Fatalf("status = %d, want %d", rec.Code, tc.wantCode)
			}
			e := decodeError(t, rec)
			if e.Type != tc.wantType || !strings.Contains(e.Message, tc.wantMsg) {
				t.Errorf("error = %+v, want type %q containing %q", e, tc.wantType, tc.wantMsg)
			}
			if strings.Contains(e.Message, "sk-abc") {
				t.Error("provider auth message leaked to client")
			}
		})
	}
}

func TestChatTimeout(t *testing.T) {
	rec := do(t, newHandler(&fakeProvider{block: true}, 20*time.Millisecond), validBody)
	if rec.Code != http.StatusBadGateway {
		t.Fatalf("status = %d, want 502", rec.Code)
	}
	if e := decodeError(t, rec); !strings.Contains(e.Message, "timed out") {
		t.Errorf("message = %q, want timeout", e.Message)
	}
}
