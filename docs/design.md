# Design: LLM Gateway

## 1. Architecture Overview

### Components

| Component | Tech | Role |
|-----------|------|------|
| **Gateway Service** | Go | HTTP server, middleware pipeline, business logic |
| **Postgres** | PostgreSQL 16 + pgvector | Teams, API keys, policies, request logs, cost records, semantic cache embeddings |
| **Redis** | Redis 7 | Exact response cache, rate-limit counters, budget counters |
| **Ollama** | Ollama | Local LLM (dev/testing) + local embedding model (semantic cache) |
| **Prometheus** | Prometheus | Metrics scraping and storage |
| **Grafana** | Grafana | Dashboards and alerts |
| **Mock Provider** | Built into Go service | Simulates latency, errors, outages for testing |

### Go Stack Choices

| Concern | Choice | Why |
|---------|--------|-----|
| HTTP routing | Standard library `net/http` (`ServeMux`) | Since Go 1.22 it matches methods and path parameters (`POST /admin/teams/{slug}/keys`), so a framework adds a dependency without adding much. |
| Logging | Standard library `log/slog` | Structured JSON logging built into Go; one fewer dependency to explain. |
| Postgres driver | `pgx` | The most widely used native Go Postgres driver; supports connection pooling (`pgxpool`) and pgvector types. |
| Migrations | `goose` | Plain SQL migration files, numbered in order; easy to read and review. |
| Redis client | `go-redis` | Standard choice; supports Lua scripts (needed for the token bucket). |

### Request Flow

```mermaid
flowchart TD
    Client["Client (any OpenAI-compatible tool)"]

    subgraph gw ["Gateway Service (Go)"]
        A[Authenticate API Key]
        B[Check Rate Limit]
        C[Check Budget]
        D[Exact Cache Lookup]
        E[Compute Embedding]
        F[Classify Task Type]
        G[Apply Routing Policy]
        H[Semantic Cache Lookup]
        I[Check Decomposition Rules]
        J[Call Provider Adapter]
        K[Compute Cost & Log]
        L[Write to Cache]
    end

    subgraph providers ["LLM Providers"]
        OpenAI[OpenAI API]
        Anthropic[Anthropic API]
        Ollama_P[Ollama Local]
        Mock[Mock Provider]
    end

    Redis[(Redis)]
    Postgres[(Postgres + pgvector)]
    Ollama_E[Ollama Embeddings]

    Client -->|"POST /v1/chat/completions"| A
    A -->|team_id| B
    B -->|allowed| C
    C -->|within budget| D
    D -->|miss| E
    E -->|embedding| F
    F -->|task_type| G
    G -->|model_tier| H
    H -->|miss| I
    I --> J
    J --> OpenAI & Anthropic & Ollama_P & Mock
    J -->|response| K
    K --> L
    L -->|response| Client

    D -->|"hit → return cached"| Client
    H -->|"hit → return cached"| Client
    B -->|"rejected → 429"| Client
    C -->|"exceeded → 429"| Client

    A -.-> Postgres
    B -.-> Redis
    C -.-> Redis
    D -.-> Redis
    E -.-> Ollama_E
    F -.->|"fallback: keyword rules"| F
    H -.-> Postgres
    K -.-> Postgres
    L -.-> Redis
```

**Walk-through of a cache-miss request:**

1. Client sends `POST /v1/chat/completions` with an API key in the `Authorization` header.
2. **Authenticate**: hash the key, look up `api_keys` in Postgres (cached in memory after first lookup). Resolve to a `team_id`.
3. **Rate limit**: check the team's token bucket in Redis (Lua script). If exhausted → 429 with `Retry-After`.
4. **Budget**: check the team's running daily/monthly spend in Redis. If over hard cap → 429 with `X-Budget-Exceeded`.
5. **Exact cache**: compute a SHA-256 hash of the canonicalized request (messages + model + params). Check Redis. Hit → return immediately.
6. **Compute embedding**: embed the last user message via Ollama (local, ~10-50 ms). This embedding is computed once and reused for both task classification (step 7) and semantic cache lookup (step 9). If Ollama is down, skip to keyword-based classification fallback.
7. **Classify**: compare the embedding against pre-computed task-type centroid vectors (one per type: classification, extraction, summarization, reasoning). Pick the type with highest cosine similarity. If Ollama was down, fall back to keyword pattern matching. Default to "reasoning" if confidence is low.
8. **Route**: look up the team's routing policy for this task type → get a model tier → select the cheapest enabled model in that tier from the model registry.
9. **Semantic cache**: query pgvector for the nearest neighbor using the embedding from step 6, filtered by model tier (from step 8) and system-prompt hash. If cosine similarity ≥ threshold → return cached response.
10. **Decompose** (optional): check decomposition rules. If a pattern matches, split into sub-steps and execute sequentially, routing each step independently.
11. **Call provider**: send the request through the provider adapter. If it fails → retry with backoff → if circuit open → try fallback model on another provider.
12. **Log & cost**: insert/update a row in `request_log` with tokens, computed cost, latency, cache status. Increment budget counters in Redis.
13. **Cache write**: store the response in Redis (exact cache) and, if eligible, store the embedding + response in pgvector (semantic cache). The embedding from step 6 is reused here — no recomputation.
14. Return the response to the client with gateway headers (`X-Gateway-Model-Used`, `X-Gateway-Cache-Hit`, etc.).

**Note on the reordering vs. original design**: semantic cache moved *after* classification and routing (step 9 instead of before step 7). This is necessary because the semantic cache filters by `model_tier`, which isn't known until routing completes. The embedding is still computed once (step 6) and shared across classification, semantic cache lookup, and cache write — no duplicate work.

---

## 2. API Design

### Primary Endpoint

```
POST /v1/chat/completions
```

This is the only endpoint applications interact with. It accepts and returns the OpenAI ChatCompletion format so any client library, LangChain chain, or CLI tool works by changing the base URL.

**Request** (OpenAI-compatible):

```json
{
  "model": "gpt-4o",
  "messages": [
    {"role": "system", "content": "You are a helpful assistant."},
    {"role": "user", "content": "Classify this review as positive or negative: ..."}
  ],
  "temperature": 0,
  "max_tokens": 50
}
```

The `model` field is a *hint*. The gateway may route to a different model based on policy. The actual model used is returned in the response and in the `X-Gateway-Model-Used` header.

**Response** (OpenAI-compatible):

```json
{
  "id": "gw-abc123",
  "object": "chat.completion",
  "created": 1700000000,
  "model": "gpt-4o-mini",
  "choices": [
    {
      "index": 0,
      "message": {"role": "assistant", "content": "Positive"},
      "finish_reason": "stop"
    }
  ],
  "usage": {
    "prompt_tokens": 45,
    "completion_tokens": 1,
    "total_tokens": 46
  }
}
```

**Gateway-Specific Response Headers:**

| Header | Value | Purpose |
|--------|-------|---------|
| `X-Gateway-Model-Used` | `gpt-4o-mini` | Actual model (may differ from requested) |
| `X-Gateway-Task-Type` | `classification` | How the gateway classified this request |
| `X-Gateway-Cache-Hit` | `none` / `exact` / `semantic` | Cache status |
| `X-Gateway-Cost-USD` | `0.000015` | Computed cost for this request |
| `X-Gateway-Request-ID` | `gw-abc123` | For tracing and debugging |
| `X-Budget-Warning` | `80% of daily limit used` | Only when threshold crossed |

**Gateway-Specific Request Headers (optional):**

| Header | Effect |
|--------|--------|
| `X-Gateway-No-Cache` | Skip cache lookup and don't cache the response |
| `X-Gateway-No-Route` | Don't override the requested model; use it as-is |
| `X-Gateway-User-ID` | User identifier for per-user rate limiting |

### Error Responses

```json
{
  "error": {
    "type": "rate_limit_exceeded",
    "message": "Team 'analytics' exceeded 60 requests/minute limit",
    "retry_after_seconds": 12
  }
}
```

| HTTP Status | `error.type` | When |
|-------------|-------------|------|
| 400 | `invalid_request` | Malformed JSON, missing `messages` |
| 400 | `context_length_exceeded` | Prompt + `max_tokens` doesn't fit any allowed model's context window |
| 401 | `authentication_failed` | Invalid or revoked API key |
| 429 | `rate_limit_exceeded` | Token bucket exhausted (includes `Retry-After` header) |
| 429 | `budget_exceeded` | Daily or monthly spend cap hit |
| 502 | `provider_error` | All providers (including fallbacks) failed |
| 503 | `service_unavailable` | Gateway dependency down (Postgres) |

### Admin Endpoints

These are for configuration and not exposed to application clients.

```
GET    /admin/teams                  — List all teams
POST   /admin/teams                  — Create a team
GET    /admin/teams/:slug            — Get team details + usage summary
PUT    /admin/teams/:slug/policy     — Update routing policy
GET    /admin/teams/:slug/policy     — Get current routing policy
POST   /admin/teams/:slug/keys       — Generate a new API key (returns it once)
DELETE /admin/teams/:slug/keys/:prefix — Revoke an API key
GET    /admin/models                 — List model registry
PUT    /admin/models/:id             — Update model config (prices, enabled)
POST   /admin/cache/flush            — Flush all caches (or per-team with ?team=slug)
GET    /health                       — Health check (checks Postgres + Redis)
GET    /metrics                      — Prometheus metrics endpoint
```

---

## 3. Data Model

### Postgres Tables

```sql
-- Teams that consume the gateway
CREATE TABLE teams (
    id            UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    name          TEXT NOT NULL UNIQUE,
    slug          TEXT NOT NULL UNIQUE,
    daily_budget_usd   DECIMAL(10,4) NOT NULL DEFAULT 10.00,
    monthly_budget_usd DECIMAL(10,4) NOT NULL DEFAULT 200.00,
    max_requests_per_min INT NOT NULL DEFAULT 60,
    max_tokens_per_min   INT NOT NULL DEFAULT 100000,
    created_at    TIMESTAMPTZ NOT NULL DEFAULT now()
);

-- API keys (one team can have many keys)
-- We store only the hash; the plaintext is shown once on creation.
CREATE TABLE api_keys (
    id          UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    team_id     UUID NOT NULL REFERENCES teams(id),
    key_hash    TEXT NOT NULL UNIQUE,     -- SHA-256 of the full key
    key_prefix  TEXT NOT NULL,            -- first 8 chars, for display ("sk-ab12...")
    created_at  TIMESTAMPTZ NOT NULL DEFAULT now(),
    revoked_at  TIMESTAMPTZ              -- NULL = active
);
CREATE INDEX idx_api_keys_hash ON api_keys(key_hash) WHERE revoked_at IS NULL;

-- Per-team routing rules: which model tier handles which task type
CREATE TABLE routing_policies (
    id          UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    team_id     UUID NOT NULL REFERENCES teams(id),
    task_type   TEXT NOT NULL,            -- classification | extraction | summarization | reasoning
    model_tier  TEXT NOT NULL DEFAULT 'small', -- small | medium | large
    max_model   TEXT,                     -- hard ceiling model name (NULL = no ceiling)
    enabled     BOOLEAN NOT NULL DEFAULT true,
    created_at  TIMESTAMPTZ NOT NULL DEFAULT now(),
    UNIQUE(team_id, task_type)
);

-- Available models and their pricing
CREATE TABLE model_registry (
    id              UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    provider        TEXT NOT NULL,        -- openai | anthropic | ollama | mock
    model_name      TEXT NOT NULL,        -- gpt-4o-mini, claude-sonnet-4, etc.
    display_name    TEXT NOT NULL,        -- human-friendly name
    tier            TEXT NOT NULL,        -- small | medium | large
    input_price_per_1m  DECIMAL(10,6) NOT NULL, -- USD per 1M input tokens
    output_price_per_1m DECIMAL(10,6) NOT NULL, -- USD per 1M output tokens
    context_window  INT NOT NULL,
    fallback_model_id UUID REFERENCES model_registry(id),
    enabled         BOOLEAN NOT NULL DEFAULT true,
    UNIQUE(provider, model_name)
);

-- Every request the gateway processes
CREATE TABLE request_log (
    id              UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    parent_request_id UUID,               -- set on decomposition sub-steps; points at the client-facing request
    team_id         UUID NOT NULL REFERENCES teams(id),
    api_key_id      UUID NOT NULL REFERENCES api_keys(id),
    task_type       TEXT,
    requested_model TEXT,                 -- what the client asked for
    routed_model    TEXT,                 -- what the gateway actually used
    routing_reason  TEXT,                 -- policy | context_overflow | fallback | no_route_header
    provider        TEXT,
    input_tokens    INT,
    output_tokens   INT,
    cost_usd        DECIMAL(10,6),
    latency_ms      INT,                  -- total round-trip including provider
    gateway_latency_ms INT,               -- gateway overhead only
    cache_hit       TEXT NOT NULL DEFAULT 'none', -- none | exact | semantic
    status          TEXT NOT NULL DEFAULT 'pending', -- pending | success | error | rate_limited | budget_exceeded
    error_message   TEXT,
    created_at      TIMESTAMPTZ NOT NULL DEFAULT now()
) PARTITION BY RANGE (created_at);

-- Create monthly partitions (run via migration or cron)
-- CREATE TABLE request_log_2024_01 PARTITION OF request_log
--     FOR VALUES FROM ('2024-01-01') TO ('2024-02-01');

CREATE INDEX idx_request_log_team_time ON request_log(team_id, created_at);
CREATE INDEX idx_request_log_time ON request_log(created_at);
CREATE INDEX idx_request_log_parent ON request_log(parent_request_id) WHERE parent_request_id IS NOT NULL;

-- Template-based decomposition rules
CREATE TABLE decomposition_rules (
    id        UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    name      TEXT NOT NULL UNIQUE,
    pattern   TEXT NOT NULL,              -- regex matched against the last user message
    steps     JSONB NOT NULL,             -- ordered array of step definitions (see §4)
    enabled   BOOLEAN NOT NULL DEFAULT true,
    priority  INT NOT NULL DEFAULT 0      -- higher = matched first
);

-- Semantic cache: embeddings stored via pgvector
CREATE EXTENSION IF NOT EXISTS vector;

CREATE TABLE semantic_cache (
    id            UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    embedding     vector(384),            -- nomic-embed-text output dimension
    model_tier    TEXT NOT NULL,           -- must match for a hit
    system_hash   TEXT NOT NULL,           -- SHA-256 of the system prompt (or '' if none)
    prompt_text   TEXT NOT NULL,           -- the user message, for debugging
    response      TEXT NOT NULL,           -- the cached completion
    input_tokens  INT,
    output_tokens INT,
    created_at    TIMESTAMPTZ NOT NULL DEFAULT now(),
    expires_at    TIMESTAMPTZ NOT NULL,
    hit_count     INT NOT NULL DEFAULT 0
);

-- IVFFlat index for approximate nearest-neighbor search.
-- With <1000 entries, a flat scan is fine; switch to HNSW at ~100K entries.
CREATE INDEX idx_semantic_cache_embedding
    ON semantic_cache USING ivfflat (embedding vector_cosine_ops)
    WITH (lists = 10);
```

### Redis Keys

```
exact_cache:{sha256_hash}          → JSON string (cached response)     TTL: 1h (configurable)
ratelimit:{team_id}:requests       → token bucket state                TTL: none (managed by Lua)
ratelimit:{team_id}:tokens         → token bucket state                TTL: none (managed by Lua)
budget:{team_id}:daily:{YYYY-MM-DD} → hash {spent, reserved} in micro-dollars   TTL: 48h
budget:{team_id}:monthly:{YYYY-MM} → hash {spent, reserved} in micro-dollars    TTL: 35d
budget:global:{YYYY-MM}           → hash {spent, reserved} in micro-dollars     TTL: 35d
budget_hold:{request_id}          → reserved estimate, for crash cleanup        TTL: 10m
```

Budget counters use integer micro-dollars (1 USD = 1,000,000), not floats (drift) or cents (rounds small requests to zero). See §6 for the reserve-then-settle flow.

### Retention

- `request_log`: drop partitions older than 90 days. Aggregated stats live in Prometheus long-term.
- `semantic_cache`: entries expire via `expires_at` (default 24h). A nightly job deletes expired rows.
- Redis exact cache: TTL-managed, no manual cleanup.

---

## 4. Routing Design

### Task Classifier (Hybrid: Embedding Primary, Keyword Fallback)

The classifier uses a **two-tier hybrid** approach:

1. **Primary — embedding classifier**: compare the prompt's embedding against reference centroid vectors for each task type. Picks the type with highest cosine similarity.
2. **Fallback — keyword rules**: if Ollama is down (no embedding available) or if the primary classifier's confidence is low (top similarity < threshold), fall back to keyword pattern matching.

This reuses the same embedding computed for semantic cache — no extra cost or latency.

#### Primary: Embedding Classifier

**Setup (one-time, stored in Postgres):**

For each task type, we curate 15-20 **reference prompts** — real examples of that type. We embed each one using the same Ollama model (nomic-embed-text) and compute the **centroid** (element-wise average of all embeddings for that type). This produces 4 centroid vectors, one per task type.

```
task_type_centroids table:
  classification → vector(384)  — avg of 20 classification example embeddings
  extraction     → vector(384)  — avg of 20 extraction example embeddings
  summarization  → vector(384)  — avg of 20 summarization example embeddings
  reasoning      → vector(384)  — avg of 20 reasoning example embeddings
```

**At request time:**

```
Input: "Break down the tradeoffs between monoliths and microservices"
→ Embedding: [0.12, -0.34, 0.56, ...]
→ Cosine similarity vs centroids:
    classification: 0.61
    extraction:     0.58
    summarization:  0.72
    reasoning:      0.89  ← highest
→ Task type: reasoning
```

The embedding is already computed in step 6 of the request flow (shared with semantic cache), so classification is just 4 dot products — sub-millisecond.

**Confidence threshold**: if the highest cosine similarity is below **0.65**, the prompt doesn't clearly fit any type. In that case, fall back to keyword rules. If keywords also don't match, default to "reasoning" (the safe expensive option).

**Why 0.65?** This is calibrated during setup: run the benchmark workload through the classifier and find the threshold where ≥95% of correctly-classified prompts score above it. Adjust based on empirical results.

#### Fallback: Keyword Rules

When Ollama is down or embedding confidence is low, the keyword classifier takes over:

| Priority | Task Type | Signal Keywords / Patterns | Notes |
|----------|-----------|---------------------------|-------|
| 1 | Classification | `classify`, `categorize`, `label`, `which category`, `sentiment`, `positive or negative` | Expected output is short (a label) |
| 2 | Extraction | `extract`, `find all`, `parse`, `list the`, `pull out`, presence of JSON schema in prompt | Expected output is structured |
| 3 | Summarization | `summarize`, `summary`, `TLDR`, `TL;DR`, `brief`, `key points`, `overview` | Input is long, output is shorter |
| 4 | Reasoning (default) | Everything else; also: `explain`, `analyze`, `compare`, `why`, `what if`, `reason` | Safe default: won't hurt quality |

#### Why Default to Reasoning?

Sending a complex request to a small model produces a bad answer. Sending a simple request to a large model wastes money but produces a correct answer. In cost-vs-quality, quality failures are worse than cost overruns, so we default to the safe option.

#### Why Hybrid Instead of Embedding-Only?

| Concern | How the hybrid handles it |
|---------|--------------------------|
| **Ollama is down** | Keyword fallback keeps classification working (degraded but functional) |
| **Short/ambiguous prompts** | Embeddings can be noisy for very short prompts; keywords catch obvious signals like "classify" or "summarize" |
| **Debuggability** | Keyword matches are transparent; we log which tier classified and the similarity scores for the embedding tier |
| **Cold start** | On first boot before centroids are computed, keywords work immediately |

#### Curating Reference Prompts

The quality of the embedding classifier depends on good reference examples. Guidelines:

- **15-20 examples per type** — enough for a stable centroid, not so many that outliers dominate
- **Diverse phrasing** — include formal, casual, short, and long variants
- **No overlap** — don't include prompts that could belong to multiple types (those edge cases are what the "reasoning" default handles)
- **Stored in a seed file** (`migrations/seed/classifier_examples.json`) — version controlled, reproducible
- **Re-embed when the Ollama model changes** — centroids are model-specific

Example reference prompts per type:

| Type | Example Prompts |
|------|----------------|
| Classification | "Is this email spam or not?", "Rate the sentiment: ...", "Which department handles this ticket?" |
| Extraction | "Pull all dates from this contract", "List every person mentioned", "Extract the JSON fields from..." |
| Summarization | "Give me a 2-sentence summary", "What are the key takeaways?", "TLDR this meeting transcript" |
| Reasoning | "Why does X cause Y?", "Compare approach A vs B", "What would happen if we changed the timeout?" |

#### Data Model Addition

```sql
-- Reference examples for the embedding classifier
CREATE TABLE classifier_examples (
    id          UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    task_type   TEXT NOT NULL,
    prompt_text TEXT NOT NULL,
    embedding   vector(384),    -- computed on insert via Ollama
    created_at  TIMESTAMPTZ NOT NULL DEFAULT now()
);

-- Pre-computed centroids (updated when examples change)
CREATE TABLE classifier_centroids (
    task_type   TEXT PRIMARY KEY,
    centroid    vector(384) NOT NULL,
    num_examples INT NOT NULL,
    updated_at  TIMESTAMPTZ NOT NULL DEFAULT now()
);
```

Centroids are recomputed whenever examples are added/removed (an admin API call or migration step).

#### Measuring Classifier Accuracy

The benchmark workload includes ground-truth task-type labels. We measure:

- **Embedding classifier accuracy**: what % of requests did the embedding classifier assign to the correct type?
- **Fallback rate**: what % of requests fell through to keyword rules (low embedding confidence)?
- **Keyword classifier accuracy**: of those fallback cases, what % did keywords get right?

This goes in the benchmark results table as a new row: `Classifier accuracy | — | ZZ% | —`.

### Policy Engine

Once we have a `task_type`, the policy engine picks a model:

```
1. Look up routing_policies WHERE team_id = ? AND task_type = ?
2. Get the configured model_tier (e.g., "small")
3. Query model_registry WHERE tier = ? AND enabled = true ORDER BY input_price_per_1m ASC
4. Pick the cheapest enabled model in that tier
5. If the team's policy has a max_model set, verify the chosen model doesn't exceed it
6. Context-window check: estimate prompt tokens + max_tokens; if that exceeds the
   chosen model's context_window, move up one tier and repeat from step 3
```

### Context-Window Check

The cheapest model in a tier may not fit a long prompt (e.g., a long document sent for summarization). Without a check, the provider rejects the request or truncates the input.

- **Estimate**: count prompt tokens with a fast approximation (characters ÷ 4). It's cheap and errs slightly high, which is the safe direction. An exact tokenizer per provider is a later upgrade.
- **Required space**: `estimated_prompt_tokens + max_tokens` (or a default of 1,024 output tokens if the client didn't set `max_tokens`).
- **If it doesn't fit**: try the next-cheapest model in the same tier, then the next tier up. If nothing fits, return `400 context_length_exceeded` without calling a provider.
- **Record it**: log `routing_reason = 'context_overflow'` and count it in `gateway_context_overflow_reroutes_total`, so the benchmark can show how often long prompts defeat cheap routing.

### Default Routing Policy

Every team starts with this policy (overridable via admin API):

| Task Type | Default Tier | Example Model |
|-----------|-------------|---------------|
| Classification | small | gpt-4o-mini |
| Extraction | small | gpt-4o-mini |
| Summarization | small | gpt-4o-mini |
| Reasoning | large | gpt-4o |

### Model Tier Mapping (Initial)

| Tier | OpenAI | Anthropic | Ollama |
|------|--------|-----------|--------|
| small | gpt-4o-mini ($0.15 / $0.60) | claude-haiku-3.5 ($0.25 / $1.25) | llama3.2:3b (free) |
| medium | gpt-4o ($2.50 / $10.00) | claude-sonnet-4 ($3.00 / $15.00) | llama3.1:8b (free) |
| large | gpt-4o ($2.50 / $10.00) | claude-sonnet-4 ($3.00 / $15.00) | — |

Prices are per 1M tokens (input / output). These live in `model_registry` and are updated via the admin API.

### How to Evaluate Whether Routing Hurt Quality

This is answered by the benchmark (§10), but the method is:

1. Run every benchmark request through the **top-tier model** (baseline).
2. Run the same requests through the **gateway** (with routing).
3. Compare outputs per task type using the scoring method (exact match, F1, ROUGE-L, rubric).
4. If quality drops **> 10%** on any task type, the routing is too aggressive — raise that task type's tier.

This gives a concrete number for interviews: "routing saved X% cost with Y% quality delta."

### Task Decomposition

**Data model** (the `steps` JSONB column in `decomposition_rules`):

```json
{
  "name": "summarize_then_analyze",
  "pattern": "(summarize|overview).*(then|and then|after that).*(analyze|explain|reason)",
  "steps": [
    {
      "step_name": "summarize",
      "task_type": "summarization",
      "prompt_template": "Summarize the following:\n\n{{original_input}}"
    },
    {
      "step_name": "analyze",
      "task_type": "reasoning",
      "prompt_template": "Given this summary:\n\n{{step.summarize.output}}\n\nNow analyze: {{original_question}}"
    }
  ]
}
```

**Template variables:**
- `{{original_input}}` — the full user message
- `{{original_question}}` — the last sentence/question from the user message
- `{{step.<name>.output}}` — output of a previous step (enables chaining)

**Execution:**
1. Check each rule's `pattern` against the last user message (ordered by `priority`).
2. If a rule matches, execute its steps sequentially.
3. Each step is an independent gateway request — it goes through classification, routing, caching.
4. The final step's output is returned to the client.
5. Cost is the sum of all steps. The client-facing request gets one `request_log` row; each sub-step gets its own row with `parent_request_id` pointing at it. The parent row stores the summed cost and total latency, so dashboards count one request per client call. To trace a slow decomposed request: `SELECT * FROM request_log WHERE id = $1 OR parent_request_id = $1 ORDER BY created_at`.
6. The response's `X-Gateway-Request-ID` header is the parent ID, so a client can hand it to whoever is debugging.

**Extensibility path (v2):** Replace the regex `pattern` with an LLM classifier. Replace static `steps` with dynamically generated plans. The `decomposition_rules` table and step execution engine stay the same — only the rule-matching layer changes.

---

## 5. Caching Design

### Exact Cache

**What it is**: if we've seen this exact request before, return the same response instantly.

**Key**: SHA-256 hash of the canonical JSON of:
- `messages` (the full conversation)
- `routed_model` (the model the gateway selected, not what the client requested)
- `temperature`
- `max_tokens`
- `top_p`

Canonical JSON means: sorted keys, no extra whitespace, strings normalized. This ensures the same logical request always produces the same hash.

**Storage**: Redis, with a configurable TTL (default 1 hour).

**When NOT to exact-cache:**
- `temperature > 0.5` — the user wants varied responses
- Client sends `X-Gateway-No-Cache` header

### Semantic Cache

**What it is**: if someone asked a *similar enough* question before, return the previous response instead of calling the provider again.

**How it works:**
1. Extract the last user message from the request.
2. Compute an embedding using the local Ollama model (`nomic-embed-text`, 384 dimensions).
3. Query pgvector: `SELECT * FROM semantic_cache WHERE model_tier = $1 AND system_hash = $2 ORDER BY embedding <=> $3 LIMIT 1`
4. If the top result's cosine similarity ≥ threshold (default 0.95) → cache hit.

**Why 0.95 is a good starting threshold**: at 0.95 cosine similarity, only near-paraphrases match ("What's the capital of France?" matches "What is France's capital city?"). It won't match "What's the capital of Germany?". Lower thresholds (0.90) risk returning wrong answers.

**How to stop the semantic cache from returning wrong answers:**

| Protection | How it works |
|-----------|--------------|
| High similarity threshold (≥ 0.95) | Only near-identical questions match |
| Model tier filtering | A response from a small model won't serve a request routed to large |
| System prompt hash | Different system prompts = different semantic contexts; must match |
| Temperature gate | Don't semantic-cache requests with temperature > 0.5 |
| TTL expiry | Entries expire (default 24h), preventing stale answers |
| Hit-count monitoring | Track semantic cache quality by sampling; if accuracy drops, raise threshold |
| Opt-out | Teams can disable semantic cache or set their own threshold |
| Manual flush | Admin API can clear the cache per team |

**When NOT to semantic-cache:**
- `temperature > 0.5`
- System prompt contains user-specific context (heuristic: detect patterns like `user_id`, `Your name is`, personal pronouns addressing a specific person)
- Client sends `X-Gateway-No-Cache` header
- Decomposed sub-steps that depend on `{{step.*.output}}` (their context is unique)

### Cache Invalidation

- **Exact cache**: TTL-based only (Redis handles expiry). Manual flush via admin API.
- **Semantic cache**: TTL-based (`expires_at` column). Nightly cleanup job deletes expired rows. Manual flush via admin API.
- **On model change**: if the model registry is updated (e.g., model disabled or prices changed), exact cache entries for affected models are flushed. Semantic cache entries are left (they're tier-based, not model-specific).

---

## 6. Rate Limiting and Budgets

### Algorithm: Token Bucket

**Token bucket** is a rate-limiting algorithm. Imagine a bucket that holds tokens (not LLM tokens — rate-limit tokens). The bucket refills at a constant rate. Each request removes a token. If the bucket is empty, the request is rejected.

**Why token bucket over sliding window:**
- **Allows bursts**: an engineer can send 5 quick requests, then slow down. A sliding window would reject the 2nd-per-second request even if the minute average is fine.
- **Simple to implement**: one Redis key per bucket, one Lua script for atomic check-and-decrement.
- **Low memory**: O(1) per bucket. Sliding window stores a timestamp per request: O(n).
- **Trade-off**: slightly less accurate. An engineer could theoretically use 2× the rate in a brief window by timing requests at the bucket refill boundary. This is acceptable per NFR-3 (±5%).

### Implementation

Two buckets per team:
1. **Requests/minute** — e.g., 60 requests/min → bucket capacity 60, refill rate 1/sec
2. **Tokens/minute** — e.g., 100K tokens/min → bucket capacity 100K, refill rate 1667/sec

Redis Lua script (atomic, runs in ~0.1ms):

```lua
-- KEYS[1] = bucket key
-- ARGV[1] = capacity, ARGV[2] = refill_rate, ARGV[3] = now_ms, ARGV[4] = cost
local key = KEYS[1]
local capacity = tonumber(ARGV[1])
local refill_rate = tonumber(ARGV[2])
local now = tonumber(ARGV[3])
local cost = tonumber(ARGV[4])

local data = redis.call('HMGET', key, 'tokens', 'last_refill')
local tokens = tonumber(data[1]) or capacity
local last_refill = tonumber(data[2]) or now

-- Refill tokens based on elapsed time
local elapsed = (now - last_refill) / 1000
local refill = math.floor(elapsed * refill_rate)
tokens = math.min(capacity, tokens + refill)

if tokens >= cost then
    tokens = tokens - cost
    redis.call('HMSET', key, 'tokens', tokens, 'last_refill', now)
    return {1, tokens}  -- allowed, remaining
else
    local wait_ms = math.ceil((cost - tokens) / refill_rate * 1000)
    return {0, wait_ms}  -- rejected, retry_after_ms
end
```

### Budget Enforcement

Budget counters are separate from rate limits. They track **cumulative spend**, not rate.

All amounts are stored as integer **micro-dollars** (1 USD = 1,000,000). Whole cents would round a typical small-model request (~$0.00002) down to zero, and floats drift.

#### The race we have to prevent

A naive design checks the budget before the request and adds the cost after. If 10 requests arrive together while the team has $0.01 left, all 10 pass the check (the counter hasn't moved yet) and the team overspends. The same race applies to the $25 global cap.

#### Fix: reserve first, settle after

This is the same pattern a card terminal uses: place a hold for the most it could cost, then charge the real amount.

**Before calling the provider (reserve):**
1. Estimate the worst-case cost: `estimated_prompt_tokens × input_price + max_tokens × output_price` (using the default output size if `max_tokens` isn't set).
2. In one Redis Lua script (atomic, so concurrent requests can't interleave), for each of team-daily, team-monthly and global:
   - if `spent + reserved + estimate > limit` → reject the whole request with 429 + `X-Budget-Exceeded: <period>`
   - otherwise add `estimate` to that counter's `reserved` field
3. If any counter crossed 80% → allow, but add the `X-Budget-Warning` header.

**After the provider responds (settle):**
1. Compute the actual cost from the provider's reported tokens.
2. In one Lua script: `reserved -= estimate`, `spent += actual`.
3. If the provider call failed, release the reservation (`reserved -= estimate`) and add nothing.

**Crash safety**: each reservation is also stored as `budget_hold:{request_id}` with a 10-minute TTL. A cleanup job releases holds whose request never settled, so a crash can't lock budget forever. The pending `request_log` row (§8) is the matching durable record.

**Trade-off**: reserving the worst case means a team near its limit can be refused a request that would actually have fit. For a hard money cap, refusing slightly early is the right failure; overspending is not.

### If Redis Is Down

This is a key design decision — see ADR-002.

| Component | Behavior | Rationale |
|-----------|----------|-----------|
| Rate limiting | **Fail open** (allow requests, log warning) | Rate limits protect quality-of-service, which is a soft concern. A brief Redis outage shouldn't block all LLM usage. |
| Budget caps | **Fail closed** (fall back to Postgres query) | Budgets protect money. A Postgres query is slower (~5ms vs ~0.5ms) but still accurate. |
| If Postgres is also down | Reject all requests with 503 | With no auth source and no budget enforcement, it's unsafe to forward requests to paid APIs. |

**Why this split makes sense**: rate limits are about fairness and preventing abuse — slightly exceeding them briefly is annoying but not costly. Budget limits are about money — exceeding them costs real dollars. The two concerns deserve different failure modes.

---

## 7. Failover

### Retry Policy

**Retries** are automatic re-attempts when a request fails due to a transient error (the provider was briefly overloaded or timed out).

| Setting | Value | Why |
|---------|-------|-----|
| Max attempts | 3 (1 initial + 2 retries) | More retries add latency; 3 is enough for transient errors |
| Backoff | Exponential: 1s, 2s, 4s | Gives the provider time to recover |
| Jitter | ±50% (random) | Prevents thundering herd: if 100 requests fail at once, they don't all retry at the same instant |
| Actual delays | 0.5–1.5s, 1–3s, 2–6s | |
| Timeout per attempt | 30s | Providers can be slow on large completions |

**Retry only on:**
- HTTP 5xx (server error)
- HTTP 429 (rate limited — respect `Retry-After` header if present)
- Connection timeout or reset
- DNS resolution failure

**Never retry on:**
- HTTP 4xx (except 429) — client error, retrying won't help
- Successful response with a refusal — the model said no, it'll say no again

### Circuit Breaker

A **circuit breaker** stops sending requests to a provider that keeps failing, so we don't waste time and tokens on a dead endpoint.

**Three states:**

```
    ┌──────────┐   5 failures in 60s   ┌──────────┐
    │  CLOSED  │ ────────────────────→  │   OPEN   │
    │ (normal) │                        │ (reject) │
    └──────────┘                        └────┬─────┘
         ↑                                   │ 30s elapsed
         │ probe succeeds                    ↓
    ┌────┴──────┐                      ┌───────────┐
    │           │ ←─────────────────── │ HALF-OPEN │
    │  CLOSED   │    probe fails →     │  (probe)  │
    │           │    back to OPEN      └───────────┘
    └───────────┘
```

| Parameter | Value | Why |
|-----------|-------|-----|
| Failure threshold | 5 failures in 60s | Enough to distinguish a real outage from a transient blip |
| Open duration | 30s | Long enough for most provider incidents to either resolve or be confirmed |
| Half-open probe | 1 request | If it succeeds, the provider is back; if it fails, wait another 30s |

**State stored in memory (not Redis).** On gateway restart, all circuits reset to Closed. This is safe: if the provider is still down, the circuit will re-open within seconds (5 failures). Storing state in Redis would add complexity and a Redis dependency for something that self-heals.

### Fallback Mapping

When a provider's circuit is open, the gateway routes to an equivalent model on another provider:

| Primary Model | Fallback Model | Notes |
|--------------|----------------|-------|
| gpt-4o | claude-sonnet-4 | Same tier (medium/large), similar capability |
| gpt-4o-mini | claude-haiku-3.5 | Same tier (small) |
| claude-sonnet-4 | gpt-4o | |
| claude-haiku-3.5 | gpt-4o-mini | |

Stored in `model_registry.fallback_model_id`. The gateway tries: primary → retry → fallback → retry fallback → 502.

Each request gets a **total attempt budget of 4**: primary × 2 attempts + fallback × 2 attempts. This caps the maximum latency at ~4 × 30s = 2 minutes for a completely degraded request (in practice much less because circuit breakers short-circuit).

### Avoiding Retry Storms

A **retry storm** is when many clients retry at the same time, overwhelming a recovering provider.

| Protection | How |
|-----------|-----|
| Circuit breaker | Stops all requests to a dead provider, preventing retries entirely |
| Jitter | Spreads retries randomly across time |
| Per-request attempt budget | Max 4 total calls per client request |
| Backoff | Exponential delays reduce retry rate over time |

---

## 8. Cost Accounting

### Per-Request Cost Computation

```
cost_usd = (input_tokens × input_price_per_1m / 1,000,000)
         + (output_tokens × output_price_per_1m / 1,000,000)
```

`input_tokens` and `output_tokens` come from the provider's response `usage` field. Prices come from `model_registry`.

For cache hits: cost is $0 (no provider call made).

For decomposed requests: total cost = sum of all sub-step costs.

### Crash Safety (Write-Ahead Pattern)

**Problem**: if the gateway crashes after sending a request to the provider but before logging the cost, we lose the record and our budget counters drift.

**Solution**: write-ahead logging.

1. **Before** sending to the provider: `INSERT INTO request_log (..., status = 'pending', cost_usd = 0)`.
2. **After** receiving the response: `UPDATE request_log SET status = 'success', input_tokens = ?, output_tokens = ?, cost_usd = ?`.
3. **On gateway startup**: scan for `status = 'pending'` rows older than 5 minutes. Mark them as `status = 'unknown'`.

For `unknown` records: the provider's billing dashboard is the source of truth. A reconciliation script (run manually, monthly) can compare `request_log` totals against provider invoices and flag discrepancies.

**Trade-off**: the pre-insert adds one Postgres write per request (~2ms). At our scale (0.2 req/s peak), this is negligible. At 100×, batch the inserts (see §12).

### Price Table Updates

Model prices change occasionally (providers announce price cuts). Update process:

1. Admin runs `PUT /admin/models/:id` with new prices.
2. New prices apply to requests from that moment forward.
3. Historical costs in `request_log` are immutable — they reflect the price at the time.
4. A `price_history` table could track changes for audit, but it's not needed at this scale.

---

## 9. Observability

### Prometheus Metrics

```
# Counters
gateway_requests_total{team, model, task_type, cache_hit, status}
gateway_tokens_total{team, model, direction}         # direction: input | output
gateway_cost_usd_total{team, model}
gateway_cache_hits_total{cache_type}                  # exact | semantic
gateway_provider_errors_total{provider, error_type}
gateway_rate_limit_rejections_total{team}
gateway_failovers_total{from_provider, to_provider}

# Histograms
gateway_request_duration_seconds{team, model, task_type}
gateway_gateway_overhead_seconds{team}                # gateway processing time only

# Gauges
gateway_circuit_breaker_state{provider}               # 0=closed, 1=open, 0.5=half-open
gateway_budget_usage_ratio{team, period}              # 0.0 to 1.0+
```

### Structured Logging

JSON logs via the standard library's `log/slog` (`slog.NewJSONHandler`). Every request produces one log line:

```json
{
  "level": "info",
  "ts": "2024-01-15T10:30:00Z",
  "request_id": "gw-abc123",
  "team": "analytics",
  "task_type": "classification",
  "requested_model": "gpt-4o",
  "routed_model": "gpt-4o-mini",
  "provider": "openai",
  "cache_hit": "none",
  "input_tokens": 45,
  "output_tokens": 1,
  "cost_usd": 0.000015,
  "latency_ms": 230,
  "gateway_latency_ms": 12,
  "status": "success"
}
```

**Never logged**: API keys, provider credentials, full prompt text, full response text.

**Log levels:**
- INFO: every request
- WARN: rate limit hit, budget warning (80%), cache errors
- ERROR: provider failures, circuit breaker state changes, Postgres/Redis errors

### Grafana Dashboard Panels

| # | Panel | Type | Purpose |
|---|-------|------|---------|
| 1 | Cost by team over time | Stacked area chart | Which teams are spending the most? |
| 2 | Cost by model over time | Stacked bar chart | Are we routing effectively to cheaper models? |
| 3 | Cache hit rate | Line chart (exact vs semantic) | Is caching saving money? |
| 4 | Routing distribution | Pie + stacked bar | What % of requests go to each task type and tier? |
| 5 | Error rate by provider | Line chart | Is a provider degrading? |
| 6 | Circuit breaker timeline | State timeline | When were providers down? |
| 7 | Latency percentiles | Heatmap | p50/p95/p99 over time |
| 8 | Rate limit rejections | Bar chart by team | Which teams are hitting limits? |
| 9 | Budget utilization | Gauge per team | How close to budget caps? |
| 10 | Requests per minute | Line chart | Traffic pattern overview |

### Alerts

| Alert | Condition | Severity |
|-------|-----------|----------|
| Provider error spike | Error rate > 10% for 5 min | Warning |
| Circuit breaker open | Any provider open > 2 min | Warning |
| Budget near limit | Team budget > 90% | Info |
| Global budget near limit | Global budget > 80% | Critical |
| High gateway latency | p95 overhead > 200ms for 5 min | Warning |
| Postgres connection errors | Any in 1 min | Critical |

---

## 10. Benchmark Methodology

### Workload Design

200 requests split evenly across 4 task types:

| Task Type | Count | Example Prompt | Expected Output Type |
|-----------|-------|----------------|---------------------|
| Classification | 50 | "Classify this review as positive, negative, or neutral: ..." | Single label |
| Extraction | 50 | "Extract all person names and dates from this text: ..." | Structured list |
| Summarization | 50 | "Summarize this paragraph in 2 sentences: ..." | Short text |
| Reasoning | 50 | "Explain why X happens when Y changes. Consider A and B." | Multi-paragraph |

Each request includes:
- A prompt (input)
- An expected answer or scoring rubric
- The task type label (ground truth for classifier evaluation)

The workload is stored in a JSON file (`benchmark/workload.json`) and replayed identically in both runs.

### Two Configurations

| | Baseline | Gateway |
|---|---------|---------|
| Routing | All requests → GPT-4o | Task-based routing (small/large) |
| Caching | Disabled | Exact + semantic enabled |
| Rate limiting | None | Active (but set high enough not to trigger) |
| Cost accounting | Tracked externally | Tracked by gateway |

### Quality Scoring (Simple, No LLM-as-Judge)

| Task Type | Scoring Method | Metric |
|-----------|---------------|--------|
| Classification | Exact string match against expected label | Accuracy (%) |
| Extraction | Set comparison: expected items vs. extracted items | F1 score |
| Summarization | ROUGE-L: longest common subsequence against reference summary | ROUGE-L (0–1) |
| Reasoning | Key-concept presence: does the response contain expected key phrases? | Concept recall (%) |

**Why no LLM-as-judge (for now)**: it costs tokens, which contradicts our goal of minimizing cost. The simple metrics above are automatable, free, and reproducible. If the simple metrics show the gateway maintains quality, that's the story. If they don't, we can add LLM-as-judge for the ambiguous cases as a v2 upgrade.

### Validating the Semantic Cache

The 0.95 threshold is a starting guess, not a proven value. The benchmark checks it directly:

1. The workload includes **paraphrase pairs** (~20): the same question asked two ways, plus **near-miss pairs** (~20): similar wording but a different answer ("capital of France" vs. "capital of Germany").
2. For every semantic cache hit during the gateway run, the harness also sends the request to the provider with caching off (`X-Gateway-No-Cache`) and scores the cached answer against the fresh one using that task type's scorer.
3. **Semantic cache accuracy** = % of hits where the cached answer scores as well as the fresh answer.
4. **Threshold sweep**: replay the stored hit/miss candidates at thresholds 0.90, 0.92, 0.95 and 0.97 (offline, no extra API calls) and report hit rate vs. accuracy at each. Choose the lowest threshold that keeps accuracy ≥ 98%.

Cost: one extra provider call per cache hit, on small models only. That's a few cents per run, and it turns "0.95 sounds safe" into a measured result.

### Statistical Rigor

- Run each configuration **3 times**.
- Use `temperature=0` for classification and extraction (deterministic).
- Use `temperature=0.3` for summarization and reasoning (some variation, but low).
- Report **mean ± standard deviation** for all metrics.
- Also measure: classifier accuracy (did the gateway correctly identify the task type?).

### Results Table (Template)

| Metric | Baseline (mean ± std) | Gateway (mean ± std) | Delta |
|--------|-----------------------|----------------------|-------|
| Total cost | $X.XX ± $0.XX | $Y.YY ± $0.YY | −ZZ% |
| Latency p50 | X ms | Y ms | +Z ms |
| Latency p95 | X ms | Y ms | +Z ms |
| Classification accuracy | X% | Y% | −Z pp |
| Extraction F1 | 0.XX | 0.YY | −0.ZZ |
| Summarization ROUGE-L | 0.XX | 0.YY | −0.ZZ |
| Reasoning concept recall | X% | Y% | −Z pp |
| Cache hit rate | 0% | ZZ% | — |
| Classifier accuracy | — | ZZ% | — |
| Semantic cache accuracy | — | ZZ% | — |

**The interview story**: "Smart routing reduced cost by X% with only Y% quality degradation. Caching added another Z% savings. Here's the data."

---

## 11. Failure Modes

| # | What Fails | Impact | Mitigation | Recovery |
|---|-----------|--------|------------|----------|
| 1 | Redis down | No exact cache, no real-time rate limiting | Fail open for rate limits; skip exact cache; semantic cache (pgvector) still works; budget checks fall back to Postgres | Auto-recovers when Redis returns |
| 2 | Postgres down | No auth, no logging, no budget enforcement | Return 503 for all requests — no auth means no requests | Auto-recovers when Postgres returns; pending logs are marked unknown |
| 3 | OpenAI API down | Requests to OpenAI models fail | Circuit breaker opens → fallback to Anthropic equivalents | Half-open probe after 30s; auto-recovery |
| 4 | Anthropic API down | Requests to Anthropic models fail | Circuit breaker opens → fallback to OpenAI equivalents | Same as above |
| 5 | Both providers down | No hosted model available | Fallback to Ollama if local model exists; otherwise 503 | Circuits probe every 30s |
| 6 | Ollama down | No local model, no embeddings, no embedding classifier | Classifier falls back to keyword rules; skip semantic cache; route to hosted providers only | Auto-recovers; semantic cache and embedding classifier resume automatically |
| 7 | Gateway crash mid-request | Client gets timeout; request logged as pending | Write-ahead pattern: pending record exists in Postgres | On restart: pending records > 5 min old marked as unknown |
| 8 | Gateway OOM | All in-flight requests lost | Docker `restart: unless-stopped` brings it back; pending records cleaned on startup | Automatic restart |
| 9 | Disk full (Postgres) | Inserts fail → logging and auth fail → 503 | Alert at 80% disk; partition retention drops old data | Free disk or add storage |
| 10 | Semantic cache returns wrong answer | Client gets incorrect response | High threshold (0.95), model tier + system prompt filtering, TTL expiry, monitoring | Raise threshold or disable; manual flush |
| 11 | Provider rate limits us | 429 from provider | Respect Retry-After; retry with backoff; ultimately circuit-break and failover | Wait for provider rate limit window to reset |
| 12 | Clock skew on budget reset | Daily budget counter doesn't reset at midnight | Use UTC consistently; budget keys include date string, not relative time | Self-corrects next period |

---

## 12. Scaling

### Current Scale (1×)

1,000 requests/day, 0.2 req/s peak. Everything runs on one machine. No bottlenecks anywhere.

### At 10× (10,000 requests/day, ~2 req/s peak)

Still fits comfortably on one machine. Changes:

| Component | Status | Action Needed |
|-----------|--------|---------------|
| Go gateway | Fine (can handle thousands of req/s) | None |
| Postgres writes | ~10K inserts/day, fine | Enable monthly partitioning on `request_log` |
| Redis | ~10K ops/day, trivial | None |
| pgvector | ~3K cached embeddings/month | None (IVFFlat handles this) |
| Ollama embeddings | ~7K embedding calls/day | Monitor latency; batch if needed |

### At 100× (100,000 requests/day, ~20 req/s peak)

Single machine still works for compute, but storage and write patterns need attention:

| Component | What Breaks | Fix |
|-----------|------------|-----|
| **Postgres writes** | 100K inserts/day into `request_log` can slow under load | Batch inserts: buffer in memory, flush every 500ms or 100 rows. Or write to a Redis Stream first, consume into Postgres async. |
| **Semantic cache search** | ~100K cached entries, pgvector IVFFlat scan slows | Switch to HNSW index; increase `lists` parameter; or add a pre-filter on `model_tier` + `system_hash` before vector search. |
| **Ollama embeddings** | ~70K embedding calls/day on CPU | Run Ollama on GPU, or switch to a lightweight model (all-MiniLM-L6-v2). Or batch embedding calls. |
| Rate limiting / budget | Redis handles this easily | None |
| Gateway goroutines | Go handles 20 req/s trivially | None |

### At 1000× (1M requests/day, ~200 req/s peak)

Single machine is no longer enough. Architectural changes:

| Change | Why | How |
|--------|-----|-----|
| **Multiple gateway instances** | One process can't handle 200 req/s with provider latency tying up goroutines | Run 3-5 instances behind nginx or HAProxy |
| **Circuit breaker → Redis** | In-memory state not shared across instances | Move circuit state to Redis; use Lua script for atomic state transitions |
| **Async logging** | Synchronous Postgres inserts add latency | Write logs to Redis Streams or Kafka; consumer writes to Postgres in batches |
| **Read replicas** | Dashboard queries compete with write load | Postgres primary for writes, replica for Grafana/admin queries |
| **Dedicated vector DB** | pgvector at 1M+ entries needs tuning | Migrate semantic cache to Qdrant or Weaviate (still self-hosted) |
| **Connection pooling** | Multiple gateway instances × Postgres connections | PgBouncer in front of Postgres |

---

## 13. Testing Strategy

### Unit Tests (Go)

| What | Tests |
|------|-------|
| Embedding classifier | Correct task type for clear-cut prompts; reasoning default for ambiguous prompts; confidence threshold triggers keyword fallback |
| Keyword classifier (fallback) | Each keyword pattern matches the correct type; overlapping patterns resolve to highest-priority; unknown input defaults to reasoning |
| Hybrid orchestration | Embedding classifier used when Ollama up; keyword fallback when Ollama down; low-confidence embedding triggers keyword fallback |
| Cost calculator | Known token counts × known prices = expected cost; zero tokens = zero cost |
| Cache key generator | Same input = same hash; different temperature = different hash; message order matters |
| Token bucket (mocked Redis) | Allow when tokens available; reject when empty; refill over time |
| Circuit breaker | Starts closed; opens after 5 failures; transitions to half-open after timeout; closes on success; re-opens on probe failure |
| Decomposition rule matcher | Pattern matches expected prompts; template variables resolve correctly; step chaining works |

### Integration Tests (with Mock Provider)

| Scenario | What it verifies |
|----------|-----------------|
| Happy path | Request → classify → route → mock provider → response → log → cache → return |
| Exact cache hit | Send identical request twice; second returns cached response in < 5ms |
| Semantic cache hit | Send paraphrased request; verify semantic match and cached response |
| Rate limit exceeded | Send requests over limit; verify 429 response with Retry-After |
| Budget exceeded | Set low budget; send requests until 429 with X-Budget-Exceeded |
| Failover | Configure mock-OpenAI to fail; verify mock-Anthropic fallback is called |
| Circuit breaker trip | Fail mock provider 5 times; verify circuit opens; verify no further calls |
| Circuit breaker recovery | After open → half-open, succeed → verify closed |
| Decomposition | Send multi-step prompt matching a rule; verify two provider calls, correct chaining |
| Cost accounting | Verify request_log row matches expected tokens and cost |

### Failover Drills

Docker Compose profiles for chaos testing:

```yaml
# docker compose --profile chaos-openai up
# Starts mock-openai with 100% error rate
```

| Drill | Steps | Expected |
|-------|-------|----------|
| Provider outage | Kill mock-OpenAI container | Circuit opens within 60s; all traffic falls to Anthropic; errors logged |
| Redis outage | Stop Redis | Rate limits bypassed (logged); exact cache skipped; gateway stays up |
| Postgres outage | Stop Postgres | All requests return 503; gateway logs errors |
| Slow provider | Mock returns 200 after 10s delay | Requests succeed but slowly; latency alerts fire |
| Recovery | Restart killed container | Circuit enters half-open; probes succeed; traffic resumes; logged |

### Load Tests

Python script using `asyncio` + `aiohttp`:
- 50 concurrent virtual users
- 60-second run
- Measures: throughput (req/s), latency (p50/p95/p99), error rate
- Run with caching on vs. off to quantify cache benefit under load

---

## 14. Decision Records

These are the key design decisions worth writing up as Architecture Decision Records (ADRs). Each is a trade-off with alternatives; the reasoning is what interviewers ask about.

| ADR | Decision | One-Line Summary |
|-----|----------|-----------------|
| ADR-001 | Token bucket for rate limiting | Simpler than sliding window, allows bursts, approximate accuracy is acceptable for our scale. |
| ADR-002 | Fail open for rate limits, fail closed for budgets | Rate limits protect QoS (soft); budgets protect money (hard). Different failure modes for different stakes. |
| ADR-003 | In-memory circuit breakers | Simpler than distributed state in Redis; self-heals on restart; acceptable for single-node. Document multi-node migration path. |
| ADR-004 | pgvector for semantic cache | Reuses existing Postgres; no extra component in Docker Compose; sufficient for our scale. Dedicated vector DB is the documented upgrade. |
| ADR-005 | Local embedding model (Ollama) | Zero marginal cost; acceptable latency for our throughput; keeps all spend on completions, not embeddings. |
| ADR-006 | Hybrid embedding + keyword classifier | Embedding classifier captures semantic intent (not just keywords); reuses the embedding already computed for semantic cache, so marginal cost is zero. Keyword rules serve as fallback when Ollama is down or confidence is low. LLM-based classifier remains a documented v2 upgrade for edge cases. |
| ADR-007 | Template-based task decomposition | Predictable, testable, explainable. Dynamic decomposition is complex and hard to evaluate. Data model supports upgrade to dynamic. |
| ADR-008 | Write-ahead pattern for cost accounting | Insert pending row before provider call, update after. Trades one extra Postgres write for crash-safe cost records. |
| ADR-009 | Reserve-then-settle budgets | Hold the worst-case cost atomically before the provider call, settle the real cost after. Prevents concurrent requests from overspending a hard cap, at the price of occasionally refusing a request that would have fit. |

---

## 15. Milestone Plan

### Milestone 0: Walking Skeleton (1–2 evenings)

**Goal**: repo boots, services start, health endpoint responds.

- Initialize Go module, project layout (`cmd/gateway/`, `internal/`)
- `net/http` ServeMux routing and `log/slog` JSON logging from day one
- `docs/adr/` with a short ADR template (each ADR is written in the milestone where its trade-off is implemented)
- Docker Compose: Go app, Postgres (+ pgvector), Redis, Ollama, Prometheus, Grafana
- Makefile: `make build`, `make up`, `make down`, `make test`, `make lint`
- Health endpoint: `GET /health` returns 200 + component status
- CLAUDE.md with project conventions
- CI: GitHub Actions runs `make lint` and `make test`

**Done when**: `docker compose up` starts everything; `curl localhost:8080/health` returns 200.

### Milestone 1: Provider Adapters + Proxy (2–3 evenings)

**Goal**: requests pass through the gateway to a real (or mock) provider and back.

- Define the `Provider` interface: `Complete(ctx, request) → response, error`
- Implement: OpenAI adapter, Anthropic adapter, Ollama adapter, Mock adapter
- Mock adapter: configurable latency, error rate, response content via env vars or config
- `POST /v1/chat/completions` proxies to the configured default provider
- Request/response translation between OpenAI format and each provider's native format
- Anthropic uses a different request format (Messages API) — the adapter handles translation

**Done when**: `curl -X POST localhost:8080/v1/chat/completions -d '{"model":"mock","messages":[...]}' ` returns a mock response.

### Milestone 2: Auth + Request Logging + Cost Accounting (2–3 evenings)

**Goal**: every request is authenticated, logged, and costed.

- Postgres migrations for `teams`, `api_keys`, `model_registry`, `request_log`
- Seed data: 2–3 test teams, API keys, model pricing
- Auth middleware: extract `Authorization: Bearer sk-...` → hash → lookup team
- Request logging: write-ahead insert (pending), update after response
- Cost computation from `model_registry` prices
- Admin endpoints: `POST /admin/teams`, `POST /admin/teams/:slug/keys`
- Gateway response headers: `X-Gateway-Request-ID`, `X-Gateway-Cost-USD`

**Done when**: requests are rejected without a valid API key; every request appears in `request_log` with correct cost.

### Milestone 3: Exact Cache + Rate Limiting + Budgets (2–3 evenings)

**Goal**: duplicate requests are cached; abusive usage is throttled; spending is capped.

- Exact cache: SHA-256 key, Redis GET/SET with TTL
- Cache-hit response headers and logging
- Token bucket rate limiter: Lua script in Redis
- Budget enforcement: reserve-then-settle Lua scripts on micro-dollar counters, hold cleanup job, Postgres fallback
- Concurrency test: fire 50 parallel requests at a nearly-exhausted budget and assert total spend never exceeds the cap
- 429 responses with `Retry-After` and `X-Budget-Exceeded`
- Soft warning headers at 80%
- Global spend cap
- Skip cache/rate-limit when Redis is down (fail-open)

**Done when**: second identical request returns from cache in < 5ms; requests over rate limit get 429; requests over budget get 429.

### Milestone 4: Task Routing + Policies (3–4 evenings)

**Goal**: the gateway routes requests to the cheapest adequate model using the hybrid classifier.

- Embedding classifier: curate 15-20 reference prompts per task type, compute centroids, store in Postgres
- Keyword fallback classifier: pattern matching as degraded-mode fallback
- Hybrid classifier orchestration: embedding primary → keyword fallback → "reasoning" default
- Routing policy engine: (team, task_type) → model tier → cheapest model
- Postgres tables: `routing_policies`, `classifier_examples`, `classifier_centroids`
- Admin API: `PUT /admin/teams/:slug/policy`, centroid recompute endpoint
- Decomposition rules table and executor (simple template-based)
- Response headers: `X-Gateway-Task-Type`, `X-Gateway-Model-Used`
- Shared embedding: refactor embedding computation so the same vector feeds both classification and semantic cache (milestone 6)

**Done when**: "Classify this review as positive or negative" routes to gpt-4o-mini via embedding match; "Break down the tradeoffs between X and Y" routes to gpt-4o; keyword fallback works when Ollama is stopped.

### Milestone 5: Failover + Circuit Breakers (2–3 evenings)

**Goal**: provider failures are handled automatically; the gateway stays up.

- Retry logic: exponential backoff with jitter
- Circuit breaker: per-provider, in-memory state machine
- Fallback mapping: `model_registry.fallback_model_id`
- Total attempt budget per request (4 attempts)
- Prometheus metrics: failover counts, circuit breaker state
- Failover drill: Docker Compose chaos profiles

**Done when**: killing the mock-OpenAI container causes traffic to reroute to mock-Anthropic within 60 seconds; circuit breaker is visible in metrics.

### Milestone 6: Semantic Caching (2–3 evenings)

**Goal**: semantically similar questions return cached responses, reusing the embedding already computed by the classifier.

- pgvector extension, `semantic_cache` table, IVFFlat index
- Similarity search with threshold (0.95 default), filtered by model tier and system prompt hash
- Shared embedding pipeline: the embedding from the classifier step is passed through to the semantic cache lookup and cache write — no recomputation
- Safety filters: temperature gate, system prompt hash, model tier match
- Admin API: cache flush, threshold config per team
- Monitoring: semantic cache hit rate metric

**Note**: Ollama embedding integration was set up in milestone 4 (for the classifier). This milestone adds the semantic cache storage and retrieval layer on top of the existing embedding infrastructure.

**Done when**: "What is the capital of France?" and "What's France's capital?" return the same cached response; "What is the capital of Germany?" does not match.

### Milestone 7: Observability + Dashboard (2–3 evenings)

**Goal**: Prometheus scrapes metrics; Grafana shows the 10 dashboard panels.

- Prometheus metrics registration in Go (counters, histograms, gauges)
- Prometheus config: scrape gateway `/metrics` endpoint
- Grafana provisioning: datasource (Prometheus) + dashboard JSON
- All 10 panels from §9
- Alert rules for the 6 alert conditions

**Done when**: Grafana dashboard shows live data as requests flow through the gateway.

### Milestone 8: Benchmark Harness (3–4 evenings)

**Goal**: run the benchmark, produce the results table, write the story.

- Python benchmark script: load workload, run baseline, run gateway, collect metrics
- Workload JSON: 200 requests across 4 task types with expected outputs
- Quality scorers: exact match, F1, ROUGE-L, concept recall
- Results aggregation: mean ± std over 3 runs
- Results table output (Markdown or CSV)
- README with benchmark methodology and results

**Done when**: `python benchmark/run.py` produces a results table showing cost savings and quality deltas.

---

## Summary: Component → Technology Map

```
┌─────────────────────────────────────────────────────┐
│                  Docker Compose                      │
│                                                     │
│  ┌──────────┐  ┌──────────┐  ┌──────────────────┐  │
│  │ Gateway   │  │  Redis   │  │  Postgres        │  │
│  │ (Go)      │  │          │  │  + pgvector      │  │
│  │ :8080     │  │  :6379   │  │  :5432           │  │
│  └──────────┘  └──────────┘  └──────────────────┘  │
│                                                     │
│  ┌──────────┐  ┌──────────┐  ┌──────────────────┐  │
│  │ Ollama    │  │Prometheus│  │  Grafana         │  │
│  │ (LLM +   │  │          │  │                  │  │
│  │ Embeddings│  │  :9090   │  │  :3000           │  │
│  │ :11434)   │  └──────────┘  └──────────────────┘  │
│  └──────────┘                                       │
└─────────────────────────────────────────────────────┘
```
