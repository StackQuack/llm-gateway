# Requirements: LLM Gateway

## Positioning

LLM gateways are a crowded space. LiteLLM in particular already ships most gateway features: an OpenAI-compatible proxy, provider translation, per-team keys and budgets, per-run (session) budgets, fallbacks, task-aware auto-routing, prompt-cache-aware routing, and a published routing benchmark. This project does not claim any of those features as new.

It focuses on two things existing gateways don't guarantee, and one result nobody publishes:

1. **Budgets that cannot be overspent**, even when parallel agents in one run spend at the same time. Existing tools check the budget before a call and add the cost after it, so concurrent calls can all pass the check and overshoot together.
2. **Routing that prices in the provider's prompt cache.** Repeated context is cheap on a model that has it cached and expensive on one that doesn't, so the "cheapest" model per request can raise the bill for a multi-step agent run. The gateway compares the *effective* cost of each candidate, cache state included, and logs why it chose.
3. **Cost per successful task**, measured end to end on multi-step agent workloads, comparing gateway policies (always the top model, cheapest per request, cache-aware, with run budgets) with cache reads and writes accounted for correctly.

**How to describe it in one breath:** "LiteLLM has these features. I focused on two things it doesn't guarantee: budgets that can't be overspent by parallel agents, and routing that accounts for prompt-cache economics. Then I measured cost per successful task across gateway policies."

## Prior Art

Checked 2026-11-14, mostly from vendor docs. Re-verify before publishing results.

| Capability | Where it already exists | Gap this project targets |
|------------|------------------------|--------------------------|
| OpenAI-compatible proxy, provider translation, keys, team budgets, fallbacks | LiteLLM, Portkey, Kong AI Gateway, Cloudflare AI Gateway | None; built here to learn the internals |
| Task-aware routing (heuristic, classifier, complexity scoring), context-window escalation | LiteLLM Auto Router ([docs](https://docs.litellm.ai/docs/proxy/auto_routing)); hosted routers (OpenRouter auto, Not Diamond, Martian); RouteLLM | None; this project keeps routing simple on purpose |
| Routing benchmark vs fixed-model baselines | LiteLLM ([benchmark](https://docs.litellm.ai/docs/proxy/auto_routing_benchmark)); LLMRouterBench reports many routers don't beat the best single model ([paper](https://arxiv.org/html/2601.07206)) | Per-request benchmarks; nobody compares gateway *policies* on cost per successful multi-step task |
| Per-run (session) budgets | LiteLLM `max_budget_per_session` ([docs](https://docs.litellm.ai/docs/a2a_iteration_budgets)); Claude Agent SDK `max_budget_usd` (soft, between turns) | All documented approaches check first and add cost afterwards. LiteLLM's own example ends at $5.0032 on a $5.00 cap; concurrent overruns are reported ([#34732](https://github.com/BerriAI/litellm/issues/34732)); Cloudflare calls its spend limits "best-effort" ([docs](https://developers.cloudflare.com/ai-gateway/features/spend-limits)) |
| Prompt-cache-aware routing | LiteLLM deployment/session affinity ([docs](https://docs.litellm.ai/docs/auto_router/prompt_caching)); llm-d and SGLang prefix-cache routing for self-hosted models | Affinity is a stickiness heuristic; this project makes the decision with an explicit cost comparison and logs it |
| Semantic response cache | LiteLLM, Portkey, Kong | No tool documents how to validate the similarity threshold; LiteLLM's docs note that raising it doesn't fix agent turns ([docs](https://docs.litellm.ai/docs/proxy/caching_semantic)) |
| Agent cost-vs-success evaluation | HAL leaderboard ([site](https://hal.cs.princeton.edu/)) compares models and agent frameworks | Doesn't compare gateway policies; notes its own cache cost accounting is incomplete |

**Claims to avoid:** "first workflow-aware gateway", "nobody does cache-aware routing", "LiteLLM has no session budgets or routing benchmark", "a shared context store is novel". All are false.

---

## Functional Requirements

| ID | Requirement |
|----|------------|
| FR-1 | **Unified API**: an OpenAI-compatible `POST /v1/chat/completions` endpoint, so existing clients only change the base URL. *(Done, Milestone 1.)* |
| FR-2 | **Provider adapters**: OpenAI, Anthropic, Ollama (local), and a mock provider that can be made slow, flaky, or fully down. *(Done, Milestone 1; runtime control of the mock comes with failover.)* |
| FR-3 | **Runs**: clients may tag requests with `X-Gateway-Run-ID` (and an optional `X-Gateway-Agent` label). Requests in one run share a run budget, share prompt-cache state for routing, and are reported together. |
| FR-4 | **Hard budgets**: run, team (daily and monthly) and global dollar caps. Each call reserves its worst-case cost atomically before it is sent and settles the actual cost afterwards. Recorded spend must never exceed a cap, including under concurrent requests. Soft warning at 80%. |
| FR-5 | **Cache-accurate cost accounting**: price uncached input, cache-read input, cache-write input and output tokens separately per model; record cost per request, run, team and globally. |
| FR-6 | **Prompt-cache support**: for providers that need explicit cache markers (Anthropic), mark the stable prefix of requests that belong to a run; record cache read and write tokens for every provider. |
| FR-7 | **Routing**: classify the task with simple keyword rules; the team's policy gives the allowed model tiers; drop candidates whose context window is too small; choose the candidate with the lowest *effective* cost given this run's prompt-cache state. Log the chosen model, the alternatives' estimated costs, and the reason. Clients can opt out with `X-Gateway-No-Route`. |
| FR-8 | **Rate limiting**: per-team and per-user token buckets on requests and tokens per minute. |
| FR-9 | **Failover**: retries with exponential backoff and jitter, a circuit breaker per provider, and fallback to an equivalent model on another provider. |
| FR-10 | **Response caching**: an exact-match cache scoped to the team, and a semantic cache for **single-turn** requests only, with a similarity threshold validated by the benchmark. |
| FR-11 | **Observability**: Prometheus metrics, structured JSON logs, Grafana dashboards (cost per run/team/model, prompt-cache read share, routing decisions, budget rejections, error and failover rates, latency percentiles). |
| FR-12 | **Benchmarks**: (a) budget correctness under concurrency, compared with check-then-add; (b) cost per successful task on multi-step agent workflows across four gateway policies; (c) semantic-cache threshold validation. |

---

## Non-Functional Requirements

| ID | Requirement | Notes |
|----|------------|-------|
| NFR-1 | **Gateway overhead** under 50 ms p50 and 100 ms p95, excluding the provider's time. | The semantic-cache embedding call is the largest local cost; it only runs for single-turn requests. |
| NFR-2 | **No overspend**: for every budget scope, settled spend ≤ cap, under any number of concurrent requests. | Holds as long as each reservation is a true upper bound (see design §6) and provider usage matches billing. Verified by the concurrency benchmark. |
| NFR-3 | **Graceful degradation**: Redis down → rate limits fail open and response caches are skipped; budgets are unaffected (they live in Postgres). Postgres down → reject requests (no auth or budget source). | Design §6 and ADR-002 explain the split. |
| NFR-4 | **Rate-limit accuracy** can be approximate (±5%). | Rate limits protect fairness, not money. |
| NFR-5 | **Exact cost accounting**: computed from the provider's reported token counts and the price table; integer micro-dollars, no floats. | Provider invoices remain the source of truth for reconciliation. |
| NFR-6 | **Secret safety**: provider keys only in environment variables; never in code, git, logs or error responses. | |
| NFR-7 | **Single-command deploy**: `make up` starts the gateway, Postgres, Redis, Ollama, Prometheus and Grafana. | |

---

## Scale Estimates

**Scenario**: a small company, 50 engineers, 5 apps, some of which run multi-step agents.

### Requests and tokens

| Metric | Math | Value |
|--------|------|-------|
| Single requests / day | 50 engineers × 20 | 1,000 |
| Agent runs / day | 5 apps × 60 runs | 300 |
| Agent calls / day | 300 runs × 6 calls | 1,800 |
| Total calls / day | 1,000 + 1,800 | 2,800 |
| Peak calls / s | 60% of traffic in 4 hours, 5× burst: 2,800 × 0.6 ÷ 14,400 × 5 | **~0.6** |
| Parallel calls inside one run | subagents fanning out | up to ~10 at once |
| Input tokens / day | 1,000 × 500 + 1,800 × 8,000 (agent calls re-send a large shared context) | ~15 M |
| Output tokens / day | 1,000 × 500 + 1,800 × 500 | ~1.4 M |

The load is tiny for one Go process. What matters is the **shape**: most input tokens are repeated context, and calls inside a run happen in parallel. With an assumed $3 per million input tokens, 14.4 M repeated context tokens a day cost about $43/day uncached, but about $4/day when read from a provider cache at 0.1× the price. That gap is why routing must account for cache state, and the parallel calls are why budgets must be atomic.

### Storage

| Component | Math | Monthly |
|-----------|------|---------|
| Request log (Postgres) | 2,800 rows/day × ~1 KB × 30 | ~85 MB |
| Run records (Postgres) | 300 runs/day × ~0.5 KB × 30 | ~5 MB |
| Semantic cache (pgvector, 768-dim) | ~300 single-turn entries/day × ~4 KB × 30 | ~36 MB |
| Redis (rate limits, exact cache) | rolling, TTL-evicted | a few MB |

### Benchmark spend (planning assumptions)

The real-API budget for the whole project is **$25**. All development, load tests, failover drills and the budget-concurrency benchmark use the mock provider and Ollama, so they cost nothing.

Assumed prices for planning (replace with current prices when the model registry is seeded): large model $3/M input and $15/M output, small model $1/M and $5/M, cache reads at 0.1× and cache writes at 1.25× the input price.

| Item | Math | Cost |
|------|------|------|
| One task, top model, 5 steps, 6 K shared context | step 1: 6 K cache write + 800 new input + 300 output ≈ $0.029; steps 2–5: 6 K cache read + 800 + 300 ≈ $0.009 each | ~$0.064 |
| One policy, 20 tasks | 20 × $0.064 (cheaper policies cost less) | ≤ $1.30 |
| One full run, 4 policies | ≤ 4 × $1.30 | ≤ $5.20 |
| 2 repeats | | ≤ $10.40 |
| Semantic-cache validation (small model only) | ~40 pairs + re-checks | < $0.50 |
| Headroom for checking adapters against real APIs | | ~$14 |
| **Total** | | **≤ $25** |

The gateway's global budget cap is set to $23, leaving room for one in-flight reservation and rounding.

---

## Non-Goals

- **Task decomposition**: splitting prompts into sub-steps belongs in agent frameworks, and it compounds errors across steps. Dropped (design ADR-007).
- **Embedding-based task classifier**: classification is the most crowded part of this space and isn't where this project differs. Keyword rules plus team policy only; an embedding classifier is an optional later addition.
- **Shared context store / agent memory**: frameworks and memory layers (mem0, Letta, Zep) already do this. The gateway works with provider prompt caches instead.
- **Escalating when a later step fails** (cascades): needs a failure signal from the client; out of scope.
- **Streaming**: a later milestone; it complicates caching and cost accounting.
- **Tool calls, images**: rejected with a clear 400 for now.
- **Multi-region deployment, polished UI, auth beyond per-team API keys, fine-tuning.**
- **More than two hosted providers**: OpenAI and Anthropic; a third is one more adapter.
