# LLM Gateway

Self-hosted, OpenAI-compatible LLM gateway for multi-step agent workloads. Its distinguishing parts are budgets that can't be overspent by parallel agents (reserve-then-settle in Postgres), routing that prices in provider prompt caches, and a cost-per-successful-task benchmark. Portfolio project: every design choice should be simple enough to explain in an interview.

LiteLLM and others already ship most gateway features. Never describe a feature as new or unique without checking the Prior Art table in `docs/requirements.md`.

## Source of truth

- `docs/requirements.md` and `docs/design.md` define what to build. Read the relevant section before changing behavior; if the code needs to differ from the design, update the design in the same change.
- Work one milestone at a time (design.md §15). Don't build ahead of the current milestone.
- Each milestone that implements a trade-off gets its ADR in `docs/adr/` (copy `0000-template.md`).

## Stack

Go (standard `net/http` ServeMux, `log/slog`), Postgres 16 + pgvector via `pgx`, migrations with `goose`, Redis via `go-redis`, Prometheus + Grafana, Ollama for local models and embeddings. Python only for the benchmark harness.

## Layout

- `cmd/gateway/` — main: config, wiring, HTTP server, graceful shutdown
- `internal/<package>/` — one package per concern (config, health, …), with tests next to the code
- `deploy/` — Prometheus and Grafana config mounted by Docker Compose
- `docs/` — requirements, design, ADRs

## Commands

- `make test` — unit tests (race detector on)
- `make lint` — gofmt check + go vet (CI runs both)
- `make up` / `make down` — full stack in Docker; `make health` checks it
- `make run` — gateway on the host against Dockerized Postgres/Redis

## Rules

- Never put provider API keys in code, tests, logs, or commits. Keys come from `.env` (gitignored).
- Tests never call real provider APIs. Use the mock provider; real APIs are for final benchmark runs only (total budget $25).
- Don't log full prompts, responses, or credentials. Log request metadata only.
- Money is integer micro-dollars (1 USD = 1,000,000), never floats. Budget counters live only in Postgres; a paid call is sent only after its worst-case cost is reserved (design §6).
- Prefer the standard library; add a dependency only when it clearly earns its place.
