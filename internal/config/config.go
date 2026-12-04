package config

import (
	"errors"
	"fmt"
	"os"
	"strconv"
	"time"
)

type Config struct {
	Addr        string
	DatabaseURL string
	RedisAddr   string

	ProviderTimeout  time.Duration
	DefaultProvider  string // gets bare model names that match no prefix rule
	DefaultMaxTokens int    // used when a provider requires max_tokens and the client didn't send one

	OpenAIAPIKey     string
	OpenAIBaseURL    string
	AnthropicAPIKey  string
	AnthropicBaseURL string
	OllamaURL        string

	MockLatency   time.Duration
	MockErrorRate float64
}

func Load() (Config, error) {
	cfg := Config{
		Addr:        getenv("GATEWAY_ADDR", ":8080"),
		DatabaseURL: os.Getenv("DATABASE_URL"),
		RedisAddr:   getenv("REDIS_ADDR", "localhost:6379"),

		DefaultProvider: getenv("DEFAULT_PROVIDER", "ollama"),

		OpenAIAPIKey:     os.Getenv("OPENAI_API_KEY"),
		OpenAIBaseURL:    getenv("OPENAI_BASE_URL", "https://api.openai.com/v1"),
		AnthropicAPIKey:  os.Getenv("ANTHROPIC_API_KEY"),
		AnthropicBaseURL: getenv("ANTHROPIC_BASE_URL", "https://api.anthropic.com"),
		OllamaURL:        getenv("OLLAMA_URL", "http://localhost:11434"),
	}
	// No default: a connection string carries a password, so it must come from the environment.
	if cfg.DatabaseURL == "" {
		return Config{}, errors.New("DATABASE_URL is required")
	}

	var err error
	if cfg.ProviderTimeout, err = duration("PROVIDER_TIMEOUT", 30*time.Second); err != nil {
		return Config{}, err
	}
	if cfg.MockLatency, err = duration("MOCK_LATENCY", 0); err != nil {
		return Config{}, err
	}
	if cfg.DefaultMaxTokens, err = integer("DEFAULT_MAX_TOKENS", 1024); err != nil {
		return Config{}, err
	}
	if cfg.MockErrorRate, err = float("MOCK_ERROR_RATE", 0); err != nil {
		return Config{}, err
	}
	if cfg.MockErrorRate < 0 || cfg.MockErrorRate > 1 {
		return Config{}, errors.New("MOCK_ERROR_RATE must be between 0 and 1")
	}
	return cfg, nil
}

func getenv(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}

func duration(key string, fallback time.Duration) (time.Duration, error) {
	v := os.Getenv(key)
	if v == "" {
		return fallback, nil
	}
	d, err := time.ParseDuration(v)
	if err != nil {
		return 0, fmt.Errorf("%s: %w", key, err)
	}
	return d, nil
}

func integer(key string, fallback int) (int, error) {
	v := os.Getenv(key)
	if v == "" {
		return fallback, nil
	}
	n, err := strconv.Atoi(v)
	if err != nil {
		return 0, fmt.Errorf("%s: %w", key, err)
	}
	return n, nil
}

func float(key string, fallback float64) (float64, error) {
	v := os.Getenv(key)
	if v == "" {
		return fallback, nil
	}
	f, err := strconv.ParseFloat(v, 64)
	if err != nil {
		return 0, fmt.Errorf("%s: %w", key, err)
	}
	return f, nil
}
