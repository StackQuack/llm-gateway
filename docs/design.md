# Design: LLM Gateway

What this project is for, and how it differs from LiteLLM, is in [requirements.md](requirements.md#positioning). In short: an OpenAI-compatible gateway whose distinguishing parts are **budgets that can't be overspent by parallel agents**, **routing that prices in provider prompt caches**, and a **cost-per-successful-task benchmark** across gateway policies.

## 1. Architecture Overview

### Components

| Component | Tech | Role |
|-----------|------|------|
| **Gateway Service** | Go | HTTP API, routing, budgets, provider adapters |
| **Postgres** | PostgreSQL 16 + pgvector | Teams, keys, policies, model registry, runs, **budget counters (source of truth)**, request log, semantic cache |
| **Redis** | Redis 7 | Rate-limit buckets, exact response cache |
| **Ollama** | Ollama | Local LLM for development, embeddings for the semantic cache |
| **Prometheus / Grafana** | | Metrics and dashboards |
| **Mock Provider** | Built into the gateway | Configurable latency and failure rate; priced like real models so budget logic can be tested for free |

### Go Stack Choices

| Concern | Choice | Why |
|---------|--------|-----|
| HTTP routing | Standard library `net/http` (`ServeMux`) | Since Go 1.22 it matches methods and path parameters, so a framework adds a dependency without adding much. |
| Logging | Standard library `log/slog` | Structured JSON logging built into Go. |
| Postgres driver | `pgx` | Native driver with pooling (`pgxpool`) and pgvector support. |
| Migrations | `goose` | Plain SQL files, numbered in order. |
| Redis client | `go-redis` | Supports Lua scripts (needed for the token bucket). |

### Request Flow

```mermaid
flowchart TD
    Client["Client or agent (OpenAI-compatible)"]

    subgraph gw ["Gateway Service (Go)"]
        A[Authenticate API key]
        B[Rate limit]
        C[Exact cache lookup]
        D[Semantic cache lookup<br/>single-turn only]
        E[Route: classify, policy,<br/>context fit, effective cost]
        F[Reserve budget<br/>run + team + global]
        G[Call provider<br/>retries, circuit breaker, fallback]
        H[Settle actual cost,<br/>update run cache state]
        I[Write response caches]
    end

    Redis[(Redis)]
    Postgres[(Postgres + pgvector)]
    Ollama_E[Ollama embeddings]
    Providers[OpenAI / Anthropic / Ollama / Mock]

    Client -->|"POST /v1/chat/completions"| A
    A --> B --> C
    C -->|miss| D
    D -->|miss| E --> F --> G --> Providers
    G -->|response| H --> I -->|response| Client

    C -->|"hit"| Client
    D -->|"hit"| Client
    B -->|"429 rate limited"| Client
    F -->|"429 budget exceeded"| Client

    A -.-> Postgres
    B -.-> Redis
    C -.-> Redis
    D -.-> Ollama_E
    D -.-> Postgres
    F -.-> Postgres
    H -.-> Postgres
    I -.-> Redis
```

**Walk-through of a cache-miss request:**

1. The client sends `POST /v1/chat/completions` with its API key, optionally tagged with `X-Gateway-Run-ID` (and `X-Gateway-Agent`).
2. **Authenticate**: hash the key, look it up (in-memory cache over Postgres), resolve the team.
3. **Rate limit**: the team's and user's token buckets in Redis. Exhausted → 429 with `Retry-After`.
4. **Exact cache**: look up a key built from the team, the requested model, the team's policy version, the messages and the generation parameters (§5). This happens before routing, so the key can't depend on the routed model.
5. **Semantic cache**: only for single-turn requests (an optional system prompt plus one user message). Embed the user message with Ollama and look for a close match from the same team, requested model and system prompt.
6. **Route**: classify the task with keyword rules → the team's policy gives allowed tiers → drop models whose context window is too small or whose circuit is open → pick the lowest *effective* cost, counting what this run already has cached on each model (§4).
7. **Reserve budget**: one Postgres transaction reserves a worst-case cost against the run, team (daily and monthly) and global counters, and writes the pending `request_log` row. Any cap that can't fit the reservation → 429, nothing sent (§6). This step needs the chosen model's price, which is why it comes after routing; cache hits never reach it because they cost nothing.
8. **Call the provider**: the adapter translates the request, adds prompt-cache markers where the provider needs them (§5), and retries or falls back on failure (§7).
9. **Settle**: compute the actual cost from the provider's token counts (§8), release the reservation and record the actual spend in the same transaction; record which prefix is now warm on that model for this run.
10. **Write caches and respond** with gateway headers (`X-Gateway-Model-Used`, `X-Gateway-Cost-USD`, `X-Gateway-Routing-Reason`, …).

---

## 2. API Design

### Primary Endpoint

```
POST /v1/chat/completions
```

Accepts and returns the OpenAI chat completions format, so any OpenAI client works by changing the base URL.

**Request:**

```json
{
  "model": "auto",
  "messages": [
    {"role": "system", "content": "You are a code review agent."},
    {"role": "user", "content": "<shared context> … Which functions lack tests?"}
  ],
  "temperature": 0,
  "max_tokens": 400
}
```

`model` is a hint. `"auto"` (or any model name) lets the team's policy choose; with `X-Gateway-No-Route`, the gateway uses the requested model as long as the team's policy allows that tier. The model actually used is returned in `model` and in `X-Gateway-Model-Used`.

**Response** (OpenAI format, plus cached-token detail in the same place OpenAI reports it):

```json
{
  "id": "gw-29e5b3ae741c1b1995effbfa",
  "object": "chat.completion",
  "created": 1794689554,
  "model": "<model used>",
  "choices": [{"index": 0, "message": {"role": "assistant", "content": "…"}, "finish_reason": "stop"}],
  "usage": {
    "prompt_tokens": 6850,
    "completion_tokens": 212,
    "total_tokens": 7062,
    "prompt_tokens_details": {"cached_tokens": 6000}
  }
}
```

### Request Headers (optional)

| Header | Effect |
|--------|--------|
| `X-Gateway-Run-ID` | Groups requests into a run: shared run budget, shared prompt-cache state for routing, per-run reporting. Any client-chosen string up to 128 chars. |
| `X-Gateway-Agent` | Free-text label (e.g. `planner`, `reviewer`) recorded per request for reporting. |
| `X-Gateway-Run-Budget-USD` | Budget for this run, set on its first request. Capped at the team's `max_run_budget_usd`; defaults to the team's `default_run_budget_usd`. Ignored on later requests. |
| `X-Gateway-No-Route` | Use the requested model if the team policy allows its tier. |
| `X-Gateway-No-Cache` | Skip response-cache lookup and storage (provider prompt caching still applies). |
| `X-Gateway-User-ID` | User identifier for per-user rate limits. |

### Response Headers

| Header | Example | Purpose |
|--------|---------|---------|
| `X-Gateway-Request-ID` | `gw-29e5…` | Tracing |
| `X-Gateway-Model-Used` | model name | Actual model |
| `X-Gateway-Task-Type` | `extraction` | Classifier result |
| `X-Gateway-Routing-Reason` | `cheapest` / `cache_affinity` / `context_overflow` / `fallback` / `no_route` | Why this model |
| `X-Gateway-Cache-Hit` | `none` / `exact` / `semantic` | Response-cache status |
| `X-Gateway-Cost-USD` | `0.002310` | Actual cost of this request |
| `X-Gateway-Run-Spent-USD` | `0.041200` | Run total so far (when in a run) |
| `X-Budget-Warning` | `run:82%` | Only when a scope passes 80% |

### Error Responses

```json
{"error": {"type": "budget_exceeded", "message": "run budget $0.50 would be exceeded (spent $0.46, reserved $0.03, this request up to $0.04)", "scope": "run"}}
```

| HTTP | `error.type` | When |
|------|--------------|------|
| 400 | `invalid_request` | Malformed body, unsupported parameter, unknown or unconfigured model, provider rejected the request |
| 400 | `context_length_exceeded` | Prompt + `max_tokens` fits no allowed model |
| 401 | `authentication_failed` | Missing, invalid or revoked API key |
| 413 | `invalid_request` | Body over 4 MB |
| 429 | `rate_limit_exceeded` | Token bucket empty (`Retry-After` set) |
| 429 | `budget_exceeded` | A run, team or global cap can't fit this request's reservation (`scope` says which) |
| 502 | `provider_error` | Provider failed after retries and fallback, timed out, or rejected the gateway's credentials |
| 503 | `service_unavailable` | Postgres unavailable (no auth or budget source) |

### Model Names (before the registry)

Until the model registry lands (Milestone 2), the model name picks the provider directly: `provider/model` names the provider; `gpt-…` → OpenAI, `claude-…` → Anthropic, `mock…` → mock; anything else → `DEFAULT_PROVIDER` (Ollama). Hosted providers are registered only when their API key is set.

### Unsupported Parameters

Rejected with 400 rather than silently ignored, because ignoring them would hand the client a response shape it doesn't expect: `stream: true`, `tools` and tool-role messages, `n` other than 1, image content parts. Accepted with normalization: the `developer` role (treated as `system`), `max_completion_tokens` (takes precedence over `max_tokens`), text content parts (joined with newlines).

### Provider Translation Notes

| Concern | OpenAI | Anthropic | Ollama (native `/api/chat`) |
|---------|--------|-----------|-----------------------------|
| System prompt | `system` message | separate `system` field; multiple system messages joined | `system` message |
| Same-role consecutive messages | allowed | merged (Anthropic expects alternating turns) | allowed |
| Max output tokens | `max_completion_tokens` | `max_tokens`, required | `options.num_predict` |
| Temperature | 0–2 | 0–1 (clamped) | passed through |
| Finish reason | as returned | `max_tokens`→`length`, `tool_use`→`tool_calls`, `refusal`→`content_filter`, else `stop` | `length` or `stop` |
| Prompt caching | automatic for long prompts | explicit `cache_control` markers, added by the gateway (§5) | not billed |
| Usage → internal | `prompt_tokens` − `cached_tokens` = uncached input; `cached_tokens` = cache read | `input_tokens` = uncached input; `cache_read_input_tokens`; `cache_creation_input_tokens` = cache write | `prompt_eval_count`, `eval_count` |

From Milestone 3 on, the gateway **always sends an explicit output-token limit** (the client's, or `DEFAULT_MAX_TOKENS`, capped at the model's maximum). Without it the worst-case cost of a call is unbounded and the budget guarantee in §6 can't hold.

### Admin Endpoints

Protected by a separate admin key (Milestone 2).

```
POST   /admin/teams                       create a team
GET    /admin/teams/{slug}                team details and spend
PUT    /admin/teams/{slug}/policy         update routing policy (bumps policy_version)
POST   /admin/teams/{slug}/keys           create an API key (shown once)
DELETE /admin/teams/{slug}/keys/{prefix}  revoke a key
GET    /admin/runs/{run_id}               run budget, spend, requests, cache read share
GET    /admin/models                      model registry
PUT    /admin/models/{id}                 update prices or enable/disable
PUT    /admin/providers/mock              change mock latency / error rate at runtime (Milestone 5)
POST   /admin/cache/flush                 flush response caches (optionally ?team=slug)
GET    /health                            Postgres and Redis checks
GET    /metrics                           Prometheus
```

---

## 3. Data Model

### Postgres Tables

```sql
CREATE TABLE teams (
    id                     UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    slug                   TEXT NOT NULL UNIQUE,
    name                   TEXT NOT NULL,
    daily_budget_micros    BIGINT NOT NULL DEFAULT 10000000,    -- $10
    monthly_budget_micros  BIGINT NOT NULL DEFAULT 200000000,   -- $200
    default_run_budget_micros BIGINT NOT NULL DEFAULT 1000000,  -- $1
    max_run_budget_micros  BIGINT NOT NULL DEFAULT 5000000,     -- $5
    max_requests_per_min   INT NOT NULL DEFAULT 60,
    max_tokens_per_min     INT NOT NULL DEFAULT 200000,
    policy_version         INT NOT NULL DEFAULT 1,              -- part of the exact-cache key
    created_at             TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE TABLE api_keys (
    id          UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    team_id     UUID NOT NULL REFERENCES teams(id),
    key_hash    TEXT NOT NULL UNIQUE,      -- SHA-256; plaintext shown once
    key_prefix  TEXT NOT NULL,             -- for display
    created_at  TIMESTAMPTZ NOT NULL DEFAULT now(),
    revoked_at  TIMESTAMPTZ
);

-- Which tiers each task type may use, per team
CREATE TABLE routing_policies (
    team_id    UUID NOT NULL REFERENCES teams(id),
    task_type  TEXT NOT NULL,              -- classification | extraction | summarization | reasoning
    min_tier   TEXT NOT NULL,              -- quality floor: small | medium | large
    max_tier   TEXT NOT NULL,              -- cost ceiling
    PRIMARY KEY (team_id, task_type)
);

CREATE TABLE model_registry (
    id                        UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    provider                  TEXT NOT NULL,     -- openai | anthropic | ollama | mock
    model_name                TEXT NOT NULL,
    tier                      TEXT NOT NULL,     -- small | medium | large
    input_micros_per_1m       BIGINT NOT NULL,   -- uncached input
    cache_read_micros_per_1m  BIGINT NOT NULL,
    cache_write_micros_per_1m BIGINT NOT NULL,   -- 0 where the provider doesn't charge writes
    output_micros_per_1m      BIGINT NOT NULL,
    context_window            INT NOT NULL,
    max_output_tokens         INT NOT NULL,
    min_cacheable_tokens      INT NOT NULL DEFAULT 1024,
    cache_ttl_seconds         INT NOT NULL DEFAULT 300,
    fallback_model_id         UUID REFERENCES model_registry(id),
    enabled                   BOOLEAN NOT NULL DEFAULT true,
    UNIQUE (provider, model_name)
);

CREATE TABLE runs (
    id            TEXT PRIMARY KEY,          -- client-supplied X-Gateway-Run-ID, namespaced by team
    team_id       UUID NOT NULL REFERENCES teams(id),
    created_at    TIMESTAMPTZ NOT NULL DEFAULT now(),
    last_seen_at  TIMESTAMPTZ NOT NULL DEFAULT now()
);

-- The single source of truth for money. One row per scope and period.
-- scope_key examples: 'global:2026-11', 'team:<id>:month:2026-11', 'team:<id>:day:2026-11-14', 'run:<team>:<run_id>'
CREATE TABLE budget_counters (
    scope_key        TEXT PRIMARY KEY,
    limit_micros     BIGINT NOT NULL,
    spent_micros     BIGINT NOT NULL DEFAULT 0,
    reserved_micros  BIGINT NOT NULL DEFAULT 0,
    updated_at       TIMESTAMPTZ NOT NULL DEFAULT now()
);

-- One row per request; the pending row doubles as the budget hold (write-ahead)
CREATE TABLE request_log (
    id                  UUID PRIMARY KEY,
    team_id             UUID NOT NULL REFERENCES teams(id),
    api_key_id          UUID NOT NULL REFERENCES api_keys(id),
    run_id              TEXT,
    agent               TEXT,
    task_type           TEXT,
    requested_model     TEXT,
    routed_model        TEXT,
    provider            TEXT,
    routing_reason      TEXT,            -- cheapest | cache_affinity | context_overflow | fallback | no_route
    routing_alternatives JSONB,          -- {"model": estimated_micros, ...} at decision time
    budget_scopes       TEXT[],          -- scope_keys reserved against
    reserved_micros     BIGINT NOT NULL DEFAULT 0,
    input_tokens        INT,             -- uncached
    cache_read_tokens   INT,
    cache_write_tokens  INT,
    output_tokens       INT,
    cost_micros         BIGINT,
    latency_ms          INT,
    gateway_latency_ms  INT,
    cache_hit           TEXT NOT NULL DEFAULT 'none',   -- none | exact | semantic
    status              TEXT NOT NULL,   -- pending | success | error | unknown | rate_limited | budget_exceeded
    error_message       TEXT,
    created_at          TIMESTAMPTZ NOT NULL DEFAULT now()
);
CREATE INDEX ON request_log (team_id, created_at);
CREATE INDEX ON request_log (run_id) WHERE run_id IS NOT NULL;
CREATE INDEX ON request_log (created_at) WHERE status = 'pending';

CREATE EXTENSION IF NOT EXISTS vector;

-- Semantic response cache: single-turn requests only
CREATE TABLE semantic_cache (
    id               UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    team_id          UUID NOT NULL REFERENCES teams(id),
    requested_model  TEXT NOT NULL,
    system_hash      TEXT NOT NULL,         -- SHA-256 of the system prompt, '' if none
    embedding        vector(768) NOT NULL,  -- nomic-embed-text produces 768 dimensions
    prompt_text      TEXT NOT NULL,
    response         TEXT NOT NULL,
    served_by_model  TEXT NOT NULL,
    created_at       TIMESTAMPTZ NOT NULL DEFAULT now(),
    expires_at       TIMESTAMPTZ NOT NULL,
    hit_count        INT NOT NULL DEFAULT 0
);
CREATE INDEX ON semantic_cache USING hnsw (embedding vector_cosine_ops);
```

There is deliberately no `CHECK (spent + reserved <= limit)` constraint. Reservations are kept within the limit by the conditional update in §6. Settlement must always be able to record what was really spent, even in the case the guarantee is meant to rule out (a reservation that turned out too small), because that money is gone either way. A ledger that refuses to record the truth is worse than one that raises an alarm.

### Redis Keys

```
ratelimit:{team_id}:requests        token bucket state (Lua-managed)
ratelimit:{team_id}:tokens          token bucket state
ratelimit:user:{user_id}:requests   per-user bucket
exact_cache:{sha256}                cached response JSON          TTL 1h (configurable per team)
```

Run cache state (which prefix is warm on which model, §4) lives in gateway memory in v1; see §12 for multiple instances.

### Retention

- `request_log`: partition by month once it grows; keep 90 days.
- `budget_counters`: daily rows kept 90 days; run rows deleted 7 days after the run's last request.
- `semantic_cache`: expired rows removed nightly.

---

## 4. Routing Design

Routing is deliberately simple on the *classification* side (a crowded area where this project doesn't compete) and careful on the *cost* side (where it does).

### Model Tiers

| Tier | Role | Planning price band (input / output per 1M) |
|------|------|-----------------------------------------------|
| small | extraction, classification, short summaries | ~$0.1–1 / ~$0.5–5 |
| medium | most agent steps, longer summaries | ~$1–3 / ~$5–15 |
| large | hard reasoning, final synthesis | ~$3+ / ~$15+ |

Concrete models are chosen when the registry is seeded (Milestone 2) from each provider's **current** lineup and pricing page, one per tier per provider where available, with **three genuinely different models**. Prices go into `model_registry`, never into code. Mock models (`mock-small`, `mock-medium`, `mock-large`) get the same planning prices so the routing and budget logic can be exercised for free. Ollama models are free and used for development.

### Step 1: Classify (keyword rules)

| Task type | Signals in the last user message |
|-----------|----------------------------------|
| classification | classify, categorize, label, sentiment, "which category" |
| extraction | extract, find all, list the, parse, pull out, a JSON schema in the prompt |
| summarization | summarize, summary, TL;DR, key points |
| reasoning | everything else (the safe default: misrouting a hard task to a small model hurts quality more than the reverse hurts cost) |

Rules live in config; the chosen type and matched rule are logged. An embedding-based classifier is a possible later addition behind the same interface; it isn't where this project differs (requirements, Non-Goals).

### Step 2: Candidates

1. The team's `routing_policies` row for the task type gives `min_tier` (quality floor) and `max_tier` (cost ceiling).
2. Candidates = enabled models in those tiers whose provider circuit isn't open.
3. **Context fit**: drop candidates where `estimated_prompt_tokens + max_tokens > context_window` (estimate: characters ÷ 4). If none fit in range, try the next tier up and record `context_overflow`; if nothing fits, return `400 context_length_exceeded`.

### Step 3: Choose by effective cost

For each candidate model *m*, estimate this request's cost:

```
cost(m) = cache_read_price(m)  × W(m)                 -- prefix already cached on m for this run
        + write_or_input_price(m) × (N − W(m))         -- the rest of the prompt
        + output_price(m)      × O                     -- expected output tokens
```

- `N` = estimated prompt tokens; `O` = expected output (rolling average for the task type, initially `max_tokens / 2`).
- `W(m)` = tokens of this request's prefix that are warm on *m* for this run: the run's last request to *m* was within the model's cache TTL, and its prefix (all messages before the final user message) is a prefix of this request's. Otherwise 0.
- `write_or_input_price` is the cache-write price when the gateway will mark this prefix for caching (Anthropic), otherwise the input price.

Pick the cheapest. Ties go to the higher tier. Record `routing_reason`:
- `cache_affinity` when the chosen model is not the cheapest *uncached* option but wins because of `W`.
- `cheapest`, `context_overflow`, `fallback`, `no_route` otherwise.
- `routing_alternatives` stores every candidate's estimate, so each decision can be explained after the fact.

### Why cache state changes the answer

Worked example, using planning prices with cache reads at 0.1× input: a run has a 50K-token shared context warm on a $3/M model. The next step could go to a $1/M model.

| | Stay on $3/M (warm) | Switch to $1/M (cold) |
|--|--|--|
| Read 50K context | 50K × $0.30/M = **$0.015** | 50K × $1/M = **$0.050** |

Switching to the "cheaper" model costs over 3× more for the context. Ignoring output, switching only pays off when the new model's input price is below roughly a tenth of the warm model's. With larger outputs, the output-price difference can tip it back. The formula captures both, and the logged alternatives show which effect won.

**Limits, stated plainly:** warm state is inferred from the gateway's own records, not observed from the provider (a provider can evict early), and the formula ignores the quality difference between models; the tier floor in the policy is what protects quality. The benchmark measures whether this pays off in practice (§10).

### How to judge routing

End to end, not per request: the workflow benchmark compares success rate and cost per successful task across policies (§10). Per-request logs (`routing_reason`, `routing_alternatives`) explain individual decisions.

---

## 5. Caching Design

Two different things are both called "caching", so this doc keeps them apart:

- **Response cache** (the gateway's): returns a stored answer without calling a provider.
- **Prompt cache** (the provider's): the provider charges less for re-reading a prompt prefix it has seen recently. The gateway can't store it, only route to keep it warm and mark prefixes where the provider requires that.

### Exact response cache

- **Key**: SHA-256 over canonical JSON of `team_id`, `requested_model`, the team's `policy_version`, `messages`, `temperature`, `top_p` and `max_tokens`.
  - Built from the *requested* model because the lookup happens before routing.
  - `policy_version` changes whenever the team's policy changes, so old routed answers stop matching.
  - Scoped per team so one team never receives an answer cached for another.
- **Stored in** Redis with a TTL (default 1 hour).
- **Only cached when** `temperature` is explicitly set to 0.5 or lower and `X-Gateway-No-Cache` isn't set.

### Semantic response cache (single-turn only)

**Why single-turn only:** in a conversation, the last message alone doesn't determine the answer. "Yes, do that" means something different in every conversation, so matching on the last message would return wrong answers, and matching whole conversations by embedding is unreliable. A single-turn request carries its whole meaning in one message.

- **Eligible**: an optional system prompt plus exactly one user message; temperature set to 0.5 or lower; no `X-Gateway-No-Cache`.
- **Lookup**: embed the user message (Ollama `nomic-embed-text`, 768 dimensions); nearest neighbor among rows with the same `team_id`, `requested_model` and `system_hash`; hit if cosine similarity ≥ the team's threshold (default 0.95).
- **Threshold**: validated by the benchmark with paraphrase and near-miss pairs and a threshold sweep (§10); not trusted by default.
- **Expiry**: 24 hours; manual flush via the admin API.
- **If Ollama is down**: skip the semantic cache.

### Provider prompt caching

| Provider | How it's triggered | What the gateway does |
|----------|--------------------|------------------------|
| OpenAI | Automatic for long prompts | Nothing to mark; reads `cached_tokens` from usage |
| Anthropic | Explicit `cache_control` breakpoints; writes cost more than normal input, reads much less | Adds breakpoints, records read and write tokens |
| Ollama / mock | Not billed | Nothing |

**Anthropic markers:**
- **Where**: a breakpoint at the end of the system prompt and one on the last message before the newest user message, so the growing conversation prefix is reused by the next call.
- **When**: only on requests that belong to a run, and only when the prefix is estimated above the model's `min_cacheable_tokens`.
- **Why only runs**: a cache write costs more than plain input, so marking one-off requests would pay the premium for nothing.

Clients using the OpenAI format have no way to send Anthropic's markers themselves, so doing this in the gateway is what makes Anthropic's prompt caching usable through an OpenAI-compatible API. (LiteLLM can also inject cache markers; this isn't claimed as new.)

---

## 6. Rate Limiting and Budgets

### Rate limits: token bucket in Redis

**Token bucket**: a bucket refills at a fixed rate; each request takes from it; empty means reject. Chosen over a sliding window because it allows short bursts, needs O(1) state, and is one atomic Lua script. Rate limits protect fairness, so approximate accuracy is fine.

```lua
-- KEYS[1] bucket; ARGV: capacity, refill_per_sec, now_ms, cost
local cap, rate, now, cost = tonumber(ARGV[1]), tonumber(ARGV[2]), tonumber(ARGV[3]), tonumber(ARGV[4])
local b = redis.call('HMGET', KEYS[1], 'tokens', 'ts')
local tokens = tonumber(b[1]) or cap
local ts = tonumber(b[2]) or now
tokens = math.min(cap, tokens + (now - ts) / 1000 * rate)
if tokens < cost then
  return {0, math.ceil((cost - tokens) / rate * 1000)}   -- rejected, retry after ms
end
redis.call('HSET', KEYS[1], 'tokens', tokens - cost, 'ts', now)
redis.call('PEXPIRE', KEYS[1], math.ceil(cap / rate * 1000) * 2)
return {1, tokens - cost}
```

**If Redis is down: fail open.** Requests are allowed, a warning is logged, and a metric is incremented. A short Redis outage shouldn't stop all LLM traffic, and money is protected separately.

### Budgets: reserve, then settle, in Postgres

**The race this prevents.** Most gateways check the budget, call the provider, then add the cost. Ten parallel subagents in one run can all pass the check before any cost is added, and the run overspends together. That's the documented behavior of existing session budgets (requirements, Prior Art).

**The rule:** every call reserves an *upper bound* of its cost before it is sent, against every scope it belongs to, in one atomic step. Afterwards the reservation is swapped for the actual cost. A reservation is only granted if `spent + reserved + this reservation ≤ limit`, and the actual cost is never more than its reservation, so spend can't exceed the limit.

**Scopes for a request:**
- `global:<month>`
- `team:<id>:month:<month>`
- `team:<id>:day:<date>`
- `run:<team>:<run_id>`, if the request is in a run

Rows are created lazily with the configured limit (`INSERT … ON CONFLICT DO NOTHING`).

**Upper-bound estimate (must never be below the real cost):**

```
reserve = input_bound × max(input_price, cache_write_price) + max_tokens × output_price
input_bound = UTF-8 bytes of all message text + 8 tokens per message
```

- **Input**: a token always covers at least one byte of text, so bytes plus per-message overhead bound the prompt tokens from above.
- **Price**: the highest input price applies, because cached reads only make the real cost lower.
- **Output**: `max_tokens` is always sent to the provider (§2), so output can't exceed it.

**Reserve** (one transaction, `READ COMMITTED`):

```sql
-- Lock this request's counter rows in a fixed order (sorted scope_key) so concurrent requests can't deadlock.
SELECT 1 FROM budget_counters WHERE scope_key = ANY($scopes) ORDER BY scope_key FOR UPDATE;

UPDATE budget_counters
   SET reserved_micros = reserved_micros + $reserve, updated_at = now()
 WHERE scope_key = ANY($scopes)
   AND spent_micros + reserved_micros + $reserve <= limit_micros;
-- If fewer rows were updated than scopes: ROLLBACK and return 429 naming the scope that couldn't fit.

INSERT INTO request_log (id, ..., budget_scopes, reserved_micros, status)
VALUES ($id, ..., $scopes, $reserve, 'pending');
COMMIT;
```

**Settle** (one transaction): `reserved -= reserve, spent += actual` on the same rows, and update the `request_log` row with tokens, cost and status. Provider failure → `spent += 0` (release only). If `actual > reserve`, the bound was wrong: the real cost is still recorded (the money is spent either way), `gateway_reservation_underestimates_total` is incremented, and a critical alert fires.

**Why this is correct under concurrency:**
- Each conditional `UPDATE` re-checks its condition after it gets the row lock. Postgres re-evaluates the `WHERE` clause against the latest committed row, so two concurrent reservations can't both see the same headroom.
- Settlement only ever lowers or keeps the total (`actual ≤ reserve`), so it can't push a scope over its limit.
- The benchmark proves it empirically (§10).

**Crash safety:**
- The pending `request_log` row *is* the hold.
- A background job finds `pending` rows older than 10 minutes. The gateway may have crashed after the provider charged for the call, so the hold is **converted to spent** (`status = 'unknown'`) rather than released.
- That's conservative on purpose: a hard cap prefers counting money that might not have been spent over missing money that was.

**Trade-offs, stated plainly:**
- The byte-based bound over-reserves input by roughly 4× (bytes vs tokens). A run close to its cap can be refused a call that would have fit. For a hard money cap, refusing early is the right failure; overspending isn't.
- The global row is locked by every request. At this project's scale (well under 100 requests/s) a row lock held for a few milliseconds is fine. §12 covers what changes beyond that.
- There's a soft warning (`X-Budget-Warning`) when `spent + reserved` passes 80% of any scope.

**Comparison mode:** `BUDGET_MODE=check_then_add` switches to the common approach (check `spent < limit`, add the cost afterwards). It exists only so the benchmark can measure the difference on the same code path.

### Failure behavior

| Dependency down | Rate limits | Budgets | Result |
|-----------------|-------------|---------|--------|
| Redis | fail open | unaffected (Postgres) | requests continue |
| Postgres | — | unavailable | 503: no auth, no budget source, so no paid calls |

Money lives in exactly one store, so there is no fallback path that could reintroduce the race.

---

## 7. Failover

**Retries**:
- Up to 2 retries (3 attempts) on 5xx, 429 (honoring `Retry-After`), timeouts and connection errors; never on other 4xx.
- Backoff 1 s, 2 s, 4 s with ±50% jitter, so many failing clients don't retry in lockstep.

**Circuit breaker** (per provider, in memory):

```
CLOSED --5 failures in 60s--> OPEN --30s--> HALF-OPEN --probe ok--> CLOSED
                                               \--probe fails--> OPEN
```

While a provider's circuit is open, routing drops its models from the candidates (§4) instead of failing requests. State resets on restart, which is safe: a still-dead provider re-opens the circuit within seconds.

**Fallback**:
- `model_registry.fallback_model_id` maps each model to a same-tier model on the other provider.
- On fallback, the primary model's reservation is released and a new one is made for the fallback model's price. If that doesn't fit the budget, the request fails with 429 rather than overspending.
- Falling back loses the run's warm prompt cache on the primary model. That's expected and shows up as `routing_reason = fallback` with a cold cache.
- **Attempt budget**: at most 4 provider calls per client request (2 on the primary, 2 on the fallback).

**Avoiding retry storms**: open circuits stop calls to dead providers, jitter spreads retries out, and the per-request attempt cap bounds the total.

**Drills** use the mock provider's settings, not containers. In Milestone 5 the gateway runs two mock instances (`mock-a`, `mock-b`) mapped as each other's fallback, and `PUT /admin/providers/mock` changes latency and error rate while it runs.

---

## 8. Cost Accounting

### Normalized usage

Every adapter reports four token counts:
- **uncached input**
- **cache-read input**
- **cache-write input**
- **output**

The mapping per provider is in §2 (Translation Notes).

```
cost_micros = ( input_tokens       × input_micros_per_1m
              + cache_read_tokens  × cache_read_micros_per_1m
              + cache_write_tokens × cache_write_micros_per_1m
              + output_tokens      × output_micros_per_1m ) / 1,000,000     -- rounded up
```

Rounding up keeps recorded spend at or above the true cost.

### Write-ahead and crash safety

The reservation transaction inserts the `pending` request row before the provider call; settlement updates it. Pending rows older than 10 minutes are converted to `unknown` and counted at their reserved amount (§6).

### Prices

- Prices live in `model_registry` and are updated through the admin API from provider pricing pages.
- A request uses the prices that were current when it reserved, for both the reservation and the settlement, so a price change mid-request can't break the bound.
- Historical costs are never recomputed.
- A monthly reconciliation compares totals against provider invoices; the invoice wins.

---

## 9. Observability

### Metrics

```
gateway_requests_total{team, model, task_type, cache_hit, status}
gateway_request_duration_seconds{model}             histogram
gateway_overhead_seconds                            histogram (gateway time only)
gateway_tokens_total{model, kind}                   kind = input | cache_read | cache_write | output
gateway_cost_micros_total{team, model}
gateway_routing_decisions_total{reason}             cheapest | cache_affinity | context_overflow | fallback | no_route
gateway_budget_rejections_total{scope}              run | team_day | team_month | global
gateway_budget_reserved_micros{scope}               gauge
gateway_reservation_underestimates_total            must stay 0: actual cost exceeded the reservation
gateway_response_cache_hits_total{type}             exact | semantic
gateway_provider_errors_total{provider, kind}
gateway_circuit_state{provider}                     0 closed, 0.5 half-open, 1 open
gateway_failovers_total{from, to}
gateway_rate_limit_rejections_total{team}
```

### Logs

One JSON line per request (`log/slog`) with request ID, team, run, agent, task type, routed model, routing reason, the four token counts, cost, latency and status. Never logged: prompts, responses, API keys, provider error bodies from auth failures.

### Dashboard panels

1. Cost per run (distribution) and per team over time
2. Cost by model over time
3. Prompt-cache read share of input tokens, by model
4. Routing decisions by reason
5. Budget rejections by scope; reserved vs spent
6. Response-cache hit rate (exact, semantic)
7. Provider error rate and circuit state timeline
8. Latency p50/p95/p99 and gateway overhead
9. Requests per minute

### Alerts

| Alert | Condition | Severity |
|-------|-----------|----------|
| Reservation underestimate | `gateway_reservation_underestimates_total` > 0 | Critical (the budget guarantee's assumption broke) |
| Global budget near cap | global spend + reserved > 80% | Critical |
| Circuit open | any provider open > 2 min | Warning |
| Provider errors | error rate > 10% for 5 min | Warning |
| Gateway overhead | p95 > 100 ms for 5 min | Warning |
| Postgres errors | any in 1 min | Critical |

---

## 10. Benchmarks

Three benchmarks, each answering one question. A and C cost nothing; B is the only one that spends real money.

### A. Can parallel agents overspend a run budget?

- **Setup**: mock provider priced like `mock-large`, 300 ms latency; a run budget that fits about 10 calls' reservations.
- **Load**: fire 50 calls in parallel with the same run ID; repeat 100 times.
- **Compared**: `BUDGET_MODE=reserve` vs `BUDGET_MODE=check_then_add`. Optionally, LiteLLM's session budget pointed at the same mock, with LiteLLM's version and configuration pinned and reported. That comparison is only fair if both use the same prices, so its config sets custom per-token costs.
- **Report**: maximum and mean overspend, calls accepted, calls refused.
- **Expected**: zero overspend in reserve mode. Check-then-add is expected to overshoot by up to the number of in-flight calls times their cost, but that's the hypothesis being measured, not assumed.

| Mode | Max overspend | Mean overspend | Calls accepted (mean) |
|------|---------------|----------------|----------------------|
| reserve (this gateway) | | | |
| check_then_add (same code) | | | |
| LiteLLM session budget (optional) | | | |

### B. Cost per successful task across gateway policies

- **Workload**: 20 tasks, each a scripted 5-step workflow over a shared document of about 6K tokens. Examples: an incident report, a contract excerpt, a code module. Steps mix extraction, classification, summarization and reasoning; two steps run in parallel.
- **Scoring**: each task has a **programmatically checkable final answer** (an exact value, a set of items, a JSON field). Success is judged on the final answer only, so errors that compound across steps are caught.
- **Harness**: a Python script sends each step through the gateway with a run ID per task.

**Policies compared on the same tasks:**

| Policy | Description |
|--------|-------------|
| P1 Top model | everything to the large tier, no routing |
| P2 Cheapest per request | routing with the cache term turned off (`W = 0`) |
| P3 Cache-aware | full effective-cost routing (§4) |
| P4 Cache-aware + run budget | P3 with a run budget at 1.5× P3's median task cost |

**Metrics:**
- success rate
- mean $ per task and **$ per successful task**
- cache-read share of input tokens
- budget refusals
- p50/p95 task latency
- each policy's worst task

**Method:**
- Dry-run everything on the mock (exercises cost logic) and on Ollama (exercises the flow).
- Then 2 paid repeats at temperature 0.
- Compare policies **per task** (the same task under each policy) to reduce noise.
- With 20 tasks, success-rate differences under about 15 points are within noise; the write-up says so instead of over-claiming.

| Policy | Success rate | $ / task | $ / successful task | Cache-read share | Budget refusals |
|--------|--------------|----------|---------------------|------------------|-----------------|
| P1 | | | | | |
| P2 | | | | | |
| P3 | | | | | |
| P4 | | | | | |

### C. Is the semantic-cache threshold safe?

1. About 20 **paraphrase pairs** (same question, same answer) and 20 **near-miss pairs** (similar wording, different answer, e.g. "capital of France" vs "capital of Germany").
2. For every semantic hit, also call the provider with `X-Gateway-No-Cache` and score the cached answer against the fresh one.
3. **Semantic-cache accuracy** = share of hits whose cached answer is as good as the fresh one.
4. **Sweep**: replay the stored similarity scores at 0.90 / 0.92 / 0.95 / 0.97, offline, and report hit rate vs accuracy. Choose the lowest threshold with accuracy ≥ 98%.

Small model only; well under $1.

---

## 11. Failure Modes

| # | Failure | Impact | Mitigation |
|---|---------|--------|-----------|
| 1 | Redis down | No rate limiting, no exact cache | Rate limits fail open; budgets unaffected (Postgres) |
| 2 | Postgres down | No auth, no budgets | 503 for all requests; no paid calls without a budget source |
| 3 | A provider down | Its models fail | Circuit opens, routing drops its models, fallback to the other provider |
| 4 | Both hosted providers down | No hosted models | Ollama models if the policy allows; otherwise 502 |
| 5 | Ollama down | No semantic cache, no local models | Skip semantic cache; hosted providers unaffected |
| 6 | Gateway crash mid-request | Provider may have charged; client sees an error | Pending row is the hold; after 10 min it's counted as spent (`unknown`) |
| 7 | Reservation smaller than the real cost | Budget guarantee broken for that request | Byte-based upper bound, explicit `max_tokens`, round-up make it unlikely; if it happens, the real cost is still recorded and a critical alert fires |
| 8 | Provider evicts a prompt cache early | Cache-aware routing over-estimated savings | Actual cache-read tokens are recorded; the benchmark measures realized savings |
| 9 | Semantic cache returns a wrong answer | Incorrect response | Single-turn only, team/model/system-prompt scoping, validated threshold, TTL, flush |
| 10 | Run ID reused by mistake | Two tasks share one budget and cache state | Never an overspend: the later task is just refused earlier. Run IDs are namespaced per team; clients should use UUIDs. A run's budget never resets while its row exists (7 days after last use), so a client can't get a fresh budget by waiting. |
| 11 | Clock skew at day/month boundary | Request lands in the next period's row | Periods computed in UTC by the gateway, one clock |

---

## 12. Scaling

| Load | What changes |
|------|-------------|
| **1×** (~0.6 req/s peak) | Nothing; one gateway, one Postgres. |
| **10×** | Still one machine. Partition `request_log` by month. |
| **100×** (~60 req/s) | The **global budget row** is locked by every request. At a few milliseconds per lock that's still workable, but it's the first hot spot. Batch log writes; HNSW index already in place for the semantic cache. |
| **1000×** | **Budget leases**: each gateway instance takes a slice of the global and team budgets in advance (say $1 at a time) and reserves against its local slice, going back to Postgres only to renew. Overspend stays impossible (slices are reserved in Postgres) at the cost of some budget sitting unused in other instances' slices. **Several gateway instances** behind a load balancer: run cache state moves to Redis (or requests are routed to instances by run ID, so a run stays on one instance), and circuit breaker state moves to Redis. Read replicas for dashboards. |

---

## 13. Testing Strategy

### Unit tests

| Area | Tests |
|------|-------|
| Reservation bound | Bound ≥ actual for varied text (ASCII, CJK, emoji, code) against real tokenizer counts in fixtures |
| Effective-cost routing | Warm vs cold choice matches the formula; break-even cases; tier floor respected; ties go up; alternatives recorded |
| Context fit | Overflow moves up a tier; nothing fits → 400 |
| Keyword classifier | Each rule; default to reasoning |
| Exact-cache key | Same request → same key; team, policy version, model or params change the key |
| Semantic eligibility | Multi-turn and high temperature are never eligible |
| Usage normalization | OpenAI cached tokens, Anthropic read/write tokens → four counts |
| Token bucket, circuit breaker | State transitions |

### Integration tests (`make test-integration`, real Postgres and Redis from Compose)

| Scenario | Verifies |
|----------|----------|
| **50 parallel reservations against one run** | Settled spend ≤ cap, every time; check-then-add mode can overshoot |
| Crash simulation | Pending row older than 10 min becomes `unknown` and counts as spent |
| Fallback with budget | Re-reservation at the fallback price; 429 if it doesn't fit |
| End-to-end through the mock | Classify → route → reserve → call → settle → log |
| Exact and semantic cache hits | No reservation, cost 0, correct headers |
| Redis stopped | Requests continue; rate limits skipped |

### Drills and load

- Failover drills through the mock's runtime settings (§7).
- Load test: 50 concurrent clients for 60 s against the mock; report throughput, overhead percentiles, errors.

---

## 14. Decision Records

| ADR | Decision | One-line summary |
|-----|----------|------------------|
| ADR-001 | Token bucket for rate limiting | Allows bursts, O(1) state, one Lua script; approximate is fine for fairness. |
| ADR-002 | Fail open for rate limits, fail closed for budgets | Rate limits protect fairness; budgets protect money. Redis down → keep serving; Postgres down → stop paid calls. |
| ADR-003 | In-memory circuit breakers | Self-heal on restart; move to Redis only with multiple instances. |
| ADR-004 | pgvector for the semantic cache | Reuses Postgres; no extra service at this scale. |
| ADR-005 | Local embeddings via Ollama | No API spend for the semantic cache. |
| ADR-006 | Keyword task classification | Classification isn't where this project differs; keep it simple and explainable. An embedding classifier can come later. |
| ADR-007 | No task decomposition in the gateway | It compounds errors across steps and belongs in agent frameworks. Dropped after review. |
| ADR-008 | Write-ahead request rows as budget holds | The pending row is both the audit record and the hold; crashed holds count as spent. |
| ADR-009 | Reserve-then-settle budgets in Postgres as the single source of truth | An atomic conditional update grants a reservation only if it fits, and reservations are upper bounds, so spend can't exceed a cap. One store for money means no fallback path can reintroduce the race. Settlement always records the true cost. Replaces the earlier Redis-counter design. |
| ADR-010 | Provider-neutral internal request type | Written: `docs/adr/0010-provider-neutral-request-type.md`. |
| ADR-011 | Effective-cost routing with run cache state | Choose by estimated cost including warm prefix tokens; log alternatives. Explicit formula instead of a stickiness heuristic. |
| ADR-012 | Runs as the unit of budgeting and reporting | Agents spend per task, not per call; `X-Gateway-Run-ID` groups budgets, cache state and reporting. |

---

## 15. Milestone Plan

### Milestone 0: Walking skeleton (done)

Repo layout, Docker Compose (Postgres + pgvector, Redis, Ollama, Prometheus, Grafana), Makefile, CI, `/health` and `/metrics`.

### Milestone 1: Provider adapters + proxy (done)

`/v1/chat/completions` with OpenAI, Anthropic, Ollama and mock adapters behind a provider-neutral request type (ADR-010):
- The provider is chosen from the model name until the registry exists.
- The mock is configured by env (`MOCK_LATENCY`, `MOCK_ERROR_RATE`).
- Each request gets a deadline from `PROVIDER_TIMEOUT`.
- Unsupported parameters are rejected with 400.
- Adapters are tested against fake HTTP servers.

### Milestone 2: Teams, keys, runs, model registry, cache-accurate cost

- Goose migrations for `teams`, `api_keys`, `model_registry`, `runs`, `request_log`; admin key; admin endpoints for teams and keys.
- Seed `model_registry` from **current** provider pricing (three distinct tiers per provider; mock models priced like the tiers).
- Adapters report the four token counts (§8); the response includes `prompt_tokens_details.cached_tokens`.
- `X-Gateway-Run-ID` / `X-Gateway-Agent` recorded; cost per request, run and team; `X-Gateway-Cost-USD`.

**Done when**: requests need a valid key, and every request is logged with run ID, four token counts and correct cost.

### Milestone 3: Budgets that can't be overspent

- `budget_counters`; reserve and settle transactions; upper-bound estimate; explicit `max_tokens` always sent; underestimate metric and alert.
- Pending-hold cleanup job (converts stale holds to spent).
- Run budgets via `X-Gateway-Run-Budget-USD`; 429 with `scope`; 80% warning.
- `BUDGET_MODE=check_then_add` for comparison.
- Token-bucket rate limits in Redis (fail open).
- Integration test: 50 parallel calls against a nearly exhausted run budget.

**Done when**: the concurrency test shows zero overspend in reserve mode across 100 repetitions. Write ADR-008, ADR-009, ADR-012.

### Milestone 4: Routing with prompt-cache economics

- Keyword classifier, `routing_policies` (min/max tier), context-fit filter.
- Run cache state (warm prefix per model) and the effective-cost formula; `routing_reason` and `routing_alternatives` logged.
- Anthropic `cache_control` markers for requests in runs.
- Pull an Ollama model for local end-to-end runs.

**Done when**: unit tests show the break-even behavior from §4, and a scripted mock run shows `cache_affinity` decisions with alternatives logged. Write ADR-006, ADR-011.

### Milestone 5: Failover

- Retries with jitter, per-provider circuit breakers, fallback mapping with re-reservation.
- Two mock instances; runtime mock control (`PUT /admin/providers/mock`); drills.

**Done when**: setting `mock-a` to 100% errors moves traffic to `mock-b` within 60 seconds, with budgets still correct. Write ADR-003.

### Milestone 6: Response caching

- Exact cache with the fixed key (§5).
- Semantic cache for single-turn requests (768-dimension pgvector, HNSW).
- Threshold validation harness (benchmark C).

**Done when**: paraphrases hit, near-misses miss, multi-turn requests are never semantically cached. Write ADR-004, ADR-005.

### Milestone 7: Observability

Metrics from §9, Grafana dashboards, alert rules.

**Done when**: a mock workflow run is visible end to end on the dashboard.

### Milestone 8: Benchmarks and write-up

- Benchmark A (mock, free), benchmark C (small model).
- Benchmark B: dry runs on mock and Ollama, then 2 paid repeats within the $25 project budget.
- README results section, including what didn't work.

**Done when**: results tables are filled in and reproducible with one command each.

### Later (optional)

Streaming, embedding-based classifier, tool calls, a third hosted provider.
