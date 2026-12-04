# ADR-010: Provider-neutral internal request type

- **Status**: Accepted
- **Date**: 2026-11-14
- **Milestone**: 1

## Context

Clients talk to the gateway in OpenAI's chat completions format. Upstream, OpenAI, Anthropic and Ollama each use a different format: Anthropic puts the system prompt in its own field, requires `max_tokens`, and caps temperature at 1; Ollama nests generation settings under `options` and reports token counts under different names. Later milestones (routing, caching, budgets, cost accounting) all need to read requests and responses.

## Options considered

| Option | Pros | Cons |
|--------|------|------|
| A. Use OpenAI's format internally; translate only for non-OpenAI providers | Least code; the OpenAI adapter is a pass-through | Every later feature depends on OpenAI's wire details (e.g. `max_tokens` vs `max_completion_tokens`, content parts); an OpenAI API change ripples through the whole gateway |
| B. Small provider-neutral type (`llm.Request` / `llm.Response`); translate at both edges | Routing, caching and accounting see one simple shape; each wire format lives in exactly one package; adding a provider is one new adapter | Some duplicated struct definitions; every new parameter has to be added in three places (API, internal type, adapters) |
| C. Pass raw JSON through and patch fields per provider | Supports every parameter for free | No single place to validate; hard to cache or account for consistently; unsupported features fail in confusing ways |

## Decision

Option B. `internal/llm` defines the internal types; `internal/api` translates from OpenAI's format and validates; each package under `internal/providers/` translates to its provider's format. Parameters the internal type doesn't carry are rejected with a 400 at the API edge instead of being silently dropped.

## Consequences

- Cost records (Milestone 2), budget reservations (Milestone 3), routing estimates (Milestone 4) and cache keys (Milestone 6) are computed from one type, independent of provider. Usage will grow from two token counts to four (uncached input, cache read, cache write, output) in Milestone 2.
- Supporting a new parameter is a deliberate change across three layers, which keeps the supported surface small and explicit.
- Streaming and tool calls will need the internal type to grow (a stream of deltas, tool-call messages); that is the point to revisit this decision.
