package api

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"time"

	"github.com/stackquack/llm-gateway/internal/llm"
)

const maxRequestBytes = 4 << 20

// Resolver picks the provider for a client-supplied model name and returns the model name to send it.
type Resolver interface {
	Resolve(model string) (llm.Provider, string, error)
}

type ChatHandler struct {
	resolver Resolver
	timeout  time.Duration
	logger   *slog.Logger
}

func NewChatHandler(resolver Resolver, timeout time.Duration, logger *slog.Logger) *ChatHandler {
	return &ChatHandler{resolver: resolver, timeout: timeout, logger: logger}
}

func (h *ChatHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	start := time.Now()
	id := newID()

	var in chatRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxRequestBytes)).Decode(&in); err != nil {
		var tooBig *http.MaxBytesError
		if errors.As(err, &tooBig) {
			writeError(w, http.StatusRequestEntityTooLarge, "invalid_request", "request body is too large")
			return
		}
		writeError(w, http.StatusBadRequest, "invalid_request", "invalid request body: "+err.Error())
		return
	}

	req, err := in.validate()
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request", err.Error())
		return
	}

	provider, model, err := h.resolver.Resolve(req.Model)
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request", err.Error())
		return
	}
	req.Model = model

	ctx, cancel := context.WithTimeout(r.Context(), h.timeout)
	defer cancel()
	resp, err := provider.Complete(ctx, req)
	latency := time.Since(start)

	if err != nil {
		code, errType, msg := providerFailure(provider.Name(), err)
		h.logger.Warn("chat completion failed",
			"request_id", id, "provider", provider.Name(), "model", model,
			"status", code, "latency_ms", latency.Milliseconds(), "error", err)
		writeError(w, code, errType, msg)
		return
	}

	h.logger.Info("chat completion",
		"request_id", id, "provider", provider.Name(), "model", resp.Model,
		"status", http.StatusOK, "latency_ms", latency.Milliseconds(),
		"prompt_tokens", resp.Usage.PromptTokens, "completion_tokens", resp.Usage.CompletionTokens)

	w.Header().Set("X-Gateway-Model-Used", resp.Model)
	writeJSON(w, http.StatusOK, chatResponse{
		ID:      id,
		Object:  "chat.completion",
		Created: time.Now().Unix(),
		Model:   resp.Model,
		Choices: []chatChoice{{
			Message:      llm.Message{Role: "assistant", Content: resp.Content},
			FinishReason: resp.FinishReason,
		}},
		Usage: chatUsage{
			PromptTokens:     resp.Usage.PromptTokens,
			CompletionTokens: resp.Usage.CompletionTokens,
			TotalTokens:      resp.Usage.PromptTokens + resp.Usage.CompletionTokens,
		},
	})
}

// providerFailure decides what the client sees when a provider call fails.
// Problems with the request itself are the client's to fix (400); everything else is a 502.
// Upstream 401/403 means the gateway's own key is wrong, so it is a 502, and the provider's
// message is not passed through.
func providerFailure(name string, err error) (int, string, string) {
	if errors.Is(err, context.DeadlineExceeded) {
		return http.StatusBadGateway, "provider_error", fmt.Sprintf("provider %s timed out", name)
	}
	var pe *llm.ProviderError
	if errors.As(err, &pe) {
		switch pe.StatusCode {
		case http.StatusBadRequest, http.StatusNotFound, http.StatusRequestEntityTooLarge, http.StatusUnprocessableEntity:
			return http.StatusBadRequest, "invalid_request", fmt.Sprintf("provider %s rejected the request: %s", name, pe.Message)
		case 0:
			return http.StatusBadGateway, "provider_error", fmt.Sprintf("provider %s is unreachable", name)
		default:
			return http.StatusBadGateway, "provider_error", fmt.Sprintf("provider %s returned HTTP %d", name, pe.StatusCode)
		}
	}
	return http.StatusBadGateway, "provider_error", fmt.Sprintf("provider %s failed", name)
}

func writeError(w http.ResponseWriter, code int, errType, msg string) {
	writeJSON(w, code, errorBody{Error: errorDetail{Type: errType, Message: msg}})
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

func newID() string {
	b := make([]byte, 12)
	_, _ = rand.Read(b)
	return "gw-" + hex.EncodeToString(b)
}
