package health

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func ok(context.Context) error   { return nil }
func fail(context.Context) error { return errors.New("connection refused") }

func serve(t *testing.T, checks map[string]CheckFunc, timeout time.Duration) (int, response) {
	t.Helper()
	h := NewHandler(checks, timeout, slog.New(slog.NewTextHandler(io.Discard, nil)))
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/health", nil))

	var body response
	if err := json.NewDecoder(rec.Body).Decode(&body); err != nil {
		t.Fatalf("decode body: %v", err)
	}
	return rec.Code, body
}

func TestAllHealthy(t *testing.T) {
	code, body := serve(t, map[string]CheckFunc{"postgres": ok, "redis": ok}, time.Second)

	if code != http.StatusOK || body.Status != "ok" {
		t.Fatalf("got %d %q, want 200 ok", code, body.Status)
	}
	if body.Checks["postgres"] != "ok" || body.Checks["redis"] != "ok" {
		t.Errorf("checks = %v", body.Checks)
	}
}

func TestOneDependencyDown(t *testing.T) {
	code, body := serve(t, map[string]CheckFunc{"postgres": ok, "redis": fail}, time.Second)

	if code != http.StatusServiceUnavailable || body.Status != "unhealthy" {
		t.Fatalf("got %d %q, want 503 unhealthy", code, body.Status)
	}
	if body.Checks["redis"] != "down" || body.Checks["postgres"] != "ok" {
		t.Errorf("checks = %v", body.Checks)
	}
}

func TestErrorDetailsNotExposed(t *testing.T) {
	_, body := serve(t, map[string]CheckFunc{"redis": fail}, time.Second)

	if body.Checks["redis"] != "down" {
		t.Errorf("redis = %q, want plain \"down\" without error text", body.Checks["redis"])
	}
}

func TestSlowCheckTimesOut(t *testing.T) {
	slow := func(ctx context.Context) error {
		<-ctx.Done()
		return ctx.Err()
	}
	start := time.Now()
	code, body := serve(t, map[string]CheckFunc{"postgres": slow, "redis": ok}, 50*time.Millisecond)

	if time.Since(start) > time.Second {
		t.Fatal("handler did not respect timeout")
	}
	if code != http.StatusServiceUnavailable || body.Checks["postgres"] != "down" {
		t.Errorf("got %d %v, want 503 with postgres down", code, body.Checks)
	}
}
