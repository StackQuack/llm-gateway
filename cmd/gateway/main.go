package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/prometheus/client_golang/prometheus/promhttp"
	"github.com/redis/go-redis/v9"

	"github.com/stackquack/llm-gateway/internal/api"
	"github.com/stackquack/llm-gateway/internal/config"
	"github.com/stackquack/llm-gateway/internal/health"
	"github.com/stackquack/llm-gateway/internal/llm"
	"github.com/stackquack/llm-gateway/internal/providers"
	"github.com/stackquack/llm-gateway/internal/providers/anthropic"
	"github.com/stackquack/llm-gateway/internal/providers/mock"
	"github.com/stackquack/llm-gateway/internal/providers/ollama"
	"github.com/stackquack/llm-gateway/internal/providers/openai"
)

func main() {
	logger := slog.New(slog.NewJSONHandler(os.Stdout, nil))
	slog.SetDefault(logger)

	if err := run(logger); err != nil {
		logger.Error("gateway stopped", "error", err)
		os.Exit(1)
	}
}

func run(logger *slog.Logger) error {
	cfg, err := config.Load()
	if err != nil {
		return err
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	// Both clients connect lazily, so the gateway starts even if a dependency is down; /health reports it.
	pg, err := pgxpool.New(ctx, cfg.DatabaseURL)
	if err != nil {
		return err
	}
	defer pg.Close()

	redis.SetLogger(redisLogger{logger})
	rdb := redis.NewClient(&redis.Options{Addr: cfg.RedisAddr})
	defer rdb.Close()

	registry := newRegistry(cfg)
	logger.Info("providers configured", "providers", registry.Names(), "default", cfg.DefaultProvider)

	mux := http.NewServeMux()
	mux.Handle("GET /health", health.NewHandler(map[string]health.CheckFunc{
		"postgres": pg.Ping,
		"redis":    func(ctx context.Context) error { return rdb.Ping(ctx).Err() },
	}, 2*time.Second, logger))
	mux.Handle("GET /metrics", promhttp.Handler())
	mux.Handle("POST /v1/chat/completions", api.NewChatHandler(registry, cfg.ProviderTimeout, logger))

	srv := &http.Server{
		Addr:              cfg.Addr,
		Handler:           mux,
		ReadHeaderTimeout: 5 * time.Second,
	}

	errCh := make(chan error, 1)
	go func() {
		logger.Info("gateway listening", "addr", cfg.Addr)
		errCh <- srv.ListenAndServe()
	}()

	select {
	case err := <-errCh:
		if errors.Is(err, http.ErrServerClosed) {
			return nil
		}
		return err
	case <-ctx.Done():
	}

	logger.Info("shutting down")
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	return srv.Shutdown(shutdownCtx)
}

// newRegistry registers the mock and Ollama always, and hosted providers only when their API key is set.
func newRegistry(cfg config.Config) *providers.Registry {
	// No client-level timeout: the chat handler puts a deadline on each request's context.
	client := &http.Client{}
	ps := []llm.Provider{
		mock.New(cfg.MockLatency, cfg.MockErrorRate),
		ollama.New(cfg.OllamaURL, client),
	}
	if cfg.OpenAIAPIKey != "" {
		ps = append(ps, openai.New(cfg.OpenAIBaseURL, cfg.OpenAIAPIKey, client))
	}
	if cfg.AnthropicAPIKey != "" {
		ps = append(ps, anthropic.New(cfg.AnthropicBaseURL, cfg.AnthropicAPIKey, cfg.DefaultMaxTokens, client))
	}
	return providers.NewRegistry(cfg.DefaultProvider, ps...)
}

// redisLogger sends go-redis's internal messages through slog so all gateway logs stay JSON.
type redisLogger struct{ logger *slog.Logger }

func (l redisLogger) Printf(ctx context.Context, format string, v ...any) {
	l.logger.WarnContext(ctx, fmt.Sprintf(format, v...), "component", "redis")
}
