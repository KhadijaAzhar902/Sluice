# Architecture

Sluice has two parts with different jobs, written in the language that suits each.

- **Gateway (Go)**: the data plane. Every model request passes through it, so it is
  built for throughput and predictable latency: no per-request database queries, one
  Redis round trip for all limits, streaming end to end, and nothing on the hot path
  that can block on a slow dependency.
- **Control plane (Python)**: tenants, API keys, budgets, analytics, the dashboard and
  model evaluations. Nothing here is on the request path; if it is down, the gateway
  keeps serving.

```mermaid
flowchart LR
    App["Your apps<br/>(any OpenAI SDK)"] -->|"POST /v1/chat/completions"| GW
    subgraph GW["Gateway (Go), N replicas"]
        direction TB
        A[Auth: key hash → cached key] --> L[Limits: one Lua call<br/>RPM · TPM · budget]
        L --> P[PII masking]
        P --> C{Cache?}
        C -->|miss| R[Router: targets in order,<br/>circuit breakers]
    end
    R -->|Messages API| Anth[Anthropic]
    R -->|chat completions| Local[OpenAI-compatible<br/>vLLM · Ollama · …]
    GW <-->|limits, cache, usage events,<br/>key invalidation| Redis[(Redis)]
    GW -.->|key lookups, cached 60 s| PG[(PostgreSQL)]
    Redis -->|"stream sluice:usage<br/>(consumer group)"| CP
    subgraph CP["Control plane (Python)"]
        API[Admin API + dashboard] --- Cons[Usage consumer] --- Ev[Evaluations]
    end
    CP --> PG
    Prom[Prometheus] -->|/metrics| GW
    Graf[Grafana] --> Prom
```

## A request, step by step

```mermaid
sequenceDiagram
    participant C as Client
    participant G as Gateway
    participant R as Redis
    participant U as Upstream
    C->>G: POST /v1/chat/completions (Bearer sk-sluice-…)
    G->>G: SHA-256(key) → in-memory key cache (DB on miss, shared by concurrent misses)
    G->>R: EVALSHA admit (budget, tokens/min, GCRA requests/min)
    R-->>G: allowed / retry after
    G->>G: mask PII ([EMAIL_1] …) if the tenant asks for it
    G->>R: GET cache key (routes with cache_ttl)
    G->>U: first healthy target
    U-->>G: 529 overloaded
    G->>U: next target (technical failure only)
    U-->>G: SSE tokens
    G-->>C: OpenAI-style chunks, placeholders restored
    G->>R: charge tokens + cost (MULTI)
    G-)R: XADD sluice:usage (batched, never blocks)
```

## Design decisions

**One Redis round trip for limits.** Budget, tokens per minute and the GCRA request
rate are checked by one Lua script, atomically. GCRA stores a single timestamp per key
and gives exact rates with bursts, without the edge effects of fixed windows. Token
and cost limits can only be charged after the answer, so they are checked against what
was already used: one request can overshoot them, the request rate is exact.

**Failover on technical failures only.** Network errors, timeouts, 429, 5xx and 529
move the request to the next target. A refusal is a normal answer
(`finish_reason: "content_filter"`) and is never retried on another model, and client
errors (400, 404) are passed back instead of being retried somewhere that would reject
them too. Per-target circuit breakers stop sending traffic to a failing upstream and
probe it again after a cooldown, one request at a time.

**Streaming failover before the first byte.** The router reads the first chunk of a
stream before committing to a target, so a target that fails to start can still be
replaced. Once tokens have reached the client, an error is reported in the stream
instead: retrying elsewhere would produce a different answer spliced onto the first.

**Keys never stored, and revocation is immediate.** Only SHA-256 hashes of keys are
stored. The gateway caches lookups (60 s positive, 10 s negative, so a flood of wrong
keys cannot reach the database) and drops entries the moment the control plane
publishes on `sluice:keys:invalidate`.

**Usage events never slow a request.** Events go into a bounded in-process buffer and
are written to a Redis stream in batches. When the buffer is full they are dropped and
counted (`sluice_usage_events_dropped_total`) rather than adding latency. The control
plane reads the stream with a consumer group; unacknowledged events are reclaimed
after a minute, and ingestion is idempotent per request id, so a crash loses nothing
and counts nothing twice.

**Reversible PII masking.** For tenants that ask for it, emails, card numbers (Luhn
checked), SSNs, phone numbers and IPv4 addresses are replaced with placeholders before
the prompt leaves the gateway. The same value gets the same placeholder within a
request, so the model can still refer to it, and the placeholders are swapped back in
the answer, including when a placeholder is split across stream chunks.

**Hot reload.** The config file is polled; a valid new version swaps routes, providers,
prices and limits atomically. An invalid one is logged and ignored. Circuit breaker
state restarts with each reload.

## Failure modes

| Dependency down | Effect |
|---|---|
| One upstream | Requests fail over to the next target; its breaker opens after 5 failures. |
| All targets of a route | 503 `no_healthy_upstream` with `Retry-After`. |
| Redis | With `redis_fail_open: true` requests are served without shared limits, cache or usage events (logged and counted); otherwise 503. |
| PostgreSQL | Cached keys keep working; new keys fail with 503 until it is back. |
| Control plane | No effect on traffic. Usage waits in the Redis stream and is ingested later. |

## Limits of the current design

- Redis Cluster is not supported: one request's limit keys live in different slots. A
  single primary (with replicas or Sentinel) handles hundreds of thousands of limit
  checks per second.
- Text chat only: no images, tools or embeddings in the public API.
- Exact-match caching only. A semantic cache would need an embedding model on the hot
  path; see the roadmap in the README.
