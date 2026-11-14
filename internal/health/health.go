package health

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"sync"
	"time"
)

// CheckFunc reports whether one dependency is reachable.
type CheckFunc func(ctx context.Context) error

type Handler struct {
	checks  map[string]CheckFunc
	timeout time.Duration
	logger  *slog.Logger
}

func NewHandler(checks map[string]CheckFunc, timeout time.Duration, logger *slog.Logger) *Handler {
	return &Handler{checks: checks, timeout: timeout, logger: logger}
}

type response struct {
	Status string            `json:"status"`
	Checks map[string]string `json:"checks"`
}

func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), h.timeout)
	defer cancel()

	resp := response{Status: "ok", Checks: make(map[string]string, len(h.checks))}
	var mu sync.Mutex
	var wg sync.WaitGroup
	// Run checks in parallel so one slow dependency can't use up the whole timeout for the others.
	for name, check := range h.checks {
		wg.Go(func() {
			result := "ok"
			if err := check(ctx); err != nil {
				// Error details can include hostnames or usernames, so they go to logs, not the response.
				h.logger.Warn("health check failed", "check", name, "error", err)
				result = "down"
			}
			mu.Lock()
			resp.Checks[name] = result
			if result != "ok" {
				resp.Status = "unhealthy"
			}
			mu.Unlock()
		})
	}
	wg.Wait()

	code := http.StatusOK
	if resp.Status != "ok" {
		code = http.StatusServiceUnavailable
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(resp)
}
