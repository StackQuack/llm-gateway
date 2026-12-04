# LLM Gateway

A self-hosted, OpenAI-compatible gateway that sits between applications and LLM providers. It routes each request to the cheapest model likely to handle it, caches responses (exact and semantic), enforces per-team rate limits and budgets, and fails over between providers.

The goal is a measured answer to one question: **how much does smart routing and caching save compared with sending everything to a top-tier model, and what does it cost in quality?**

**Status**: Milestone 1 done: OpenAI-compatible endpoint with OpenAI, Anthropic, Ollama and mock adapters. See the [milestone plan](docs/design.md#15-milestone-plan).

## Docs

- [Requirements](docs/requirements.md)
- [Design](docs/design.md)
- [Architecture decision records](docs/adr/)

## Quick start

Requires Go and Docker.

```bash
make up       # start gateway, Postgres, Redis, Ollama, Prometheus, Grafana
make health   # {"status":"ok","checks":{"postgres":"ok","redis":"ok"}}
make test
make down
```

Send a request to the mock provider (no API key or spend needed):

```bash
curl -s localhost:8080/v1/chat/completions -H "Content-Type: application/json" \
  -d '{"model":"mock","messages":[{"role":"user","content":"Hello"}]}'
```

Any OpenAI client works by pointing its base URL at `http://localhost:8080/v1`. To use hosted providers, set `OPENAI_API_KEY` / `ANTHROPIC_API_KEY` in `.env` and use `gpt-…`, `claude-…`, or `provider/model` names.

| Service | URL |
|---------|-----|
| Gateway | http://localhost:8080 |
| Prometheus | http://localhost:9090 |
| Grafana | http://localhost:3000 |
