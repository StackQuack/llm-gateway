# Requirements: LLM Gateway

## Prior Art

Open-source LLM proxies already exist. Knowing what they do tells us where to focus.

| Tool | What it does | Where we differ |
|------|-------------|-----------------|
| **LiteLLM** | Unified API for 100+ providers, load balancing, basic caching, spend tracking. The de facto open-source proxy. | We add task-aware routing (cheapest adequate model per request, not just round-robin) and a benchmark that measures cost savings vs. quality loss. |
| **Portkey** | AI gateway with caching, rate limiting, observability, semantic cache. | Commercial SaaS. Our semantic cache + routing combination is self-hosted and measurable. |
| **OpenRouter** | Multi-provider routing API with pricing data. | Routes by user preference, not by automated task classification. |

**Our angle**: none of these ship a reproducible benchmark that answers "how much did smart routing save, and did quality suffer?" That measured comparison, plus the task classification and decomposition design, is what makes this project worth building and discussing in interviews.

---

## Functional Requirements

| ID | Requirement |
|----|------------|
| FR-1 | **Unified API** — Expose an OpenAI-compatible `POST /v1/chat/completions` endpoint so existing clients can point at the gateway with only a base-URL change. |
| FR-2 | **Provider adapters** — Support OpenAI, Anthropic, Ollama (local), and a mock provider that can simulate latency, errors, and outages on command. |
| FR-3 | **Task classification** — Classify each incoming request into one of four task types: classification, extraction, summarization, or complex reasoning. |
| FR-4 | **Model routing** — Route each request to the cheapest model likely to handle it, based on task type and the team's routing policy. |
| FR-5 | **Routing policies** — Allow per-team configurable rules mapping task types to model tiers (small / medium / large). |
| FR-6 | **Task decomposition (simple)** — Detect multi-step prompts using pattern-matching rules and split them into sequenced sub-tasks, each routed independently. Store rules in a data structure that can grow to support dynamic decomposition later. |
| FR-7 | **Exact-match cache** — Cache identical requests in Redis with a configurable TTL per team. |
| FR-8 | **Semantic cache** — Cache semantically similar requests using a local embedding model (Ollama) and pgvector, with a tunable similarity threshold. |
| FR-9 | **Rate limiting** — Per-team token-bucket limits on requests/minute and tokens/minute. |
| FR-10 | **Budget caps** — Per-team daily and monthly spending limits with soft warnings at 80% and hard stops at 100%. |
| FR-11 | **Global spend cap** — The gateway enforces a total real-API spend ceiling ($25 default) to protect the developer's wallet. |
| FR-12 | **Failover** — Retries with exponential backoff and jitter, circuit breakers per provider, and automatic fallback to an equivalent model on another provider. |
| FR-13 | **Cost accounting** — Record tokens, cost (USD), latency, model used, cache hit/miss, and team for every request. |
| FR-14 | **Dashboard** — Grafana dashboards showing cost by team/model, cache hit rate, routing distribution, error rates, and p50/p95/p99 latency. |
| FR-15 | **Benchmark harness** — A Python script that replays a fixed 200-request workload in two modes (baseline vs. gateway) and reports cost, latency, and quality side by side. |

---

## Non-Functional Requirements

| ID | Requirement | Notes |
|----|------------|-------|
| NFR-1 | **Latency overhead** < 50 ms p50, < 100 ms p95 (gateway processing only, excluding provider round-trip). | Measured via Prometheus histogram. |
| NFR-2 | **Graceful degradation** — If Redis is down, the gateway skips caching and rate limiting but stays up. If Postgres is down, the gateway rejects requests (no auth source). | See §6 in design doc for the fail-open/fail-closed split. |
| NFR-3 | **Rate-limit accuracy** — Approximate (±5%) is acceptable. Token buckets in Redis are not perfectly synchronized under concurrent writes, and that's fine. | Trade-off: simplicity over precision. |
| NFR-4 | **Cost accuracy** — Exact per request. Costs are computed from the provider's reported token counts and our price table. No rounding or estimation. | The provider's billing dashboard is the ultimate source of truth for reconciliation. |
| NFR-5 | **Secret safety** — Provider API keys are never stored in code, committed to git, or written to logs. They live in environment variables or Docker secrets. | Enforced by code review and CI lint. |
| NFR-6 | **Observability** — Every request is logged (structured JSON). Key metrics are exported to Prometheus. | Never log full prompts or API keys. |
| NFR-7 | **Single-command deploy** — `docker compose up` starts everything: gateway, Postgres, Redis, Ollama, Prometheus, Grafana. | No external dependencies beyond Docker. |

---

## Scale Estimates

**Scenario**: a small company with 50 engineers and 5 apps (teams).

### Requests

| Metric | Math | Value |
|--------|------|-------|
| Requests / day | 50 engineers × 20 requests / day | 1,000 |
| Peak-hour requests | 60% of daily traffic in a 4-hour window | 150 / hour |
| Peak req/s | 150 / 3600, with 5× burst | **~0.2 req/s** |
| Tokens / request (avg) | 500 input + 500 output | 1,000 |
| Tokens / day | 1,000 requests × 1,000 tokens | 1 M |
| Tokens / month | 1 M × 30 | 30 M |

Even at 100× this scenario, peak load is ~20 req/s — easily handled by a single Go process.

### Storage

| Component | Math | Monthly |
|-----------|------|---------|
| Request logs (Postgres) | 1,000 rows/day × ~1 KB/row × 30 | **30 MB** |
| Semantic cache embeddings (pgvector) | ~300 unique queries/day × 1.5 KB × 30 | **14 MB** |
| Exact cache (Redis) | ~500 entries × 2 KB (rolling, TTL-evicted) | **~1 MB peak** |
| Rate-limit keys (Redis) | ~100 keys × 100 bytes | **~10 KB** |

Total infra footprint: under 50 MB/month. A single $5/month machine is more than enough.

### Benchmark Cost Budget

| Item | Math | Cost |
|------|------|------|
| Baseline run (200 req → GPT-4o) | 100 K input × $2.50/1 M + 100 K output × $10/1 M | $1.25 |
| Gateway run (120 → mini, 80 → GPT-4o) | Mini: ~$0.05 + GPT-4o: ~$0.50 | $0.55 |
| One benchmark pair | | $1.80 |
| 5 runs for confidence intervals | $1.80 × 5 | $9.00 |
| Dev/testing headroom | | ~$16 |
| **Total** | | **~$25** |

All development, load tests, and failover tests use the mock provider and Ollama — zero real-API cost.

---

## Non-Goals (Explicit)

- **Streaming responses** — deferred to a later milestone. Complicates caching and cost accounting.
- **Multi-region deployment** — single machine with Docker Compose.
- **Polished UI** — Grafana dashboards only; no custom frontend.
- **User auth beyond API keys** — no OAuth, SSO, or login pages.
- **Fine-tuning or model training** — the gateway routes to existing models.
- **Dynamic AI-powered task decomposition** — v1 uses pattern-matching templates only. The data model supports dynamic decomposition as a v2 upgrade.
- **More than 4 task types** — classification, extraction, summarization, reasoning. Extensible by config, but we design and benchmark for these four.
- **More than 2 hosted providers** — OpenAI + Anthropic. Adding a third provider is a one-adapter change.
- **Streaming** — deferred milestone; noted as later work.
