# LLM Gateway

A self-hosted, OpenAI-compatible gateway that sits between applications and LLM providers. It routes each request to the cheapest model likely to handle it, caches responses (exact and semantic), enforces per-team rate limits and budgets, and fails over between providers.

The goal is a measured answer to one question: **how much does smart routing and caching save compared with sending everything to a top-tier model, and what does it cost in quality?**

**Status**: Milestone 0 (walking skeleton). See the [milestone plan](docs/design.md#15-milestone-plan).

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

| Service | URL |
|---------|-----|
| Gateway | http://localhost:8080 |
| Prometheus | http://localhost:9090 |
| Grafana | http://localhost:3000 |
