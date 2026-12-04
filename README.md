# LLM Gateway

A self-hosted, OpenAI-compatible LLM gateway in Go, built for multi-step agent workloads.

Gateways like LiteLLM already provide provider translation, team budgets, routing and fallbacks; this project rebuilds that core to understand it, and focuses on two things they don't guarantee:

- **Budgets that can't be overspent.** Every call reserves its worst-case cost atomically before it's sent, so parallel agents in one run can't collectively blow through a cap.
- **Routing that prices in provider prompt caches.** Re-reading shared context is cheap on a model that has it cached and expensive on one that doesn't, so the gateway compares the *effective* cost of each candidate model and logs why it chose.

It then measures **cost per successful task** on multi-step agent workflows across gateway policies. Positioning and prior art: [docs/requirements.md](docs/requirements.md#positioning).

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
