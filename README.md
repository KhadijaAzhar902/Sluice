# Sluice

A self-hosted gateway for LLM APIs, built for high traffic. Put it between your
applications and model providers to get one OpenAI-compatible endpoint with
per-tenant API keys, rate limits and budgets, automatic failover, response caching,
reversible PII masking, usage analytics and model evaluations.

- **Gateway in Go**: the hot path. No per-request database queries, one Redis round
  trip for every limit, end-to-end streaming, failover and circuit breakers.
- **Control plane in Python**: tenants, keys, budgets, usage analytics, a dashboard,
  a CLI and an evaluation harness. It is never on the request path.

```mermaid
flowchart LR
    Apps["Apps (any OpenAI SDK)"] --> GW["Gateway (Go) × N"]
    GW --> Anthropic
    GW --> Local["OpenAI-compatible servers"]
    GW <--> Redis[(Redis)]
    GW -.-> PG[(PostgreSQL)]
    Redis -->|usage stream| CP["Control plane (Python)"]
    CP --> PG
```

## Features

| | |
|---|---|
| **One API** | OpenAI chat completions in, Anthropic Messages API or any OpenAI-compatible server out, with streaming translated chunk by chunk. |
| **Routes and failover** | A model alias maps to ordered targets. Network errors, timeouts, 429, 5xx and overloads move to the next target; per-target circuit breakers stop hammering a failing upstream. Refusals are final and never retried on another model. |
| **Limits and budgets** | Requests/minute (GCRA), tokens/minute and monthly spend caps per tenant, enforced across all replicas with a single atomic Redis call. |
| **Keys** | Hashed at rest, cached in memory, revoked instantly through Redis pub/sub. Per-key model allow-lists. |
| **Caching** | Exact-match response cache per tenant and route, also for streaming requests. Cache hits cost nothing. |
| **PII masking** | Emails, card numbers, SSNs, phone numbers and IPs are replaced with placeholders before the prompt leaves, and restored in the answer, even across stream chunks. |
| **Usage and cost** | Every request becomes an event on a Redis stream; the control plane rolls them up per hour, tenant, key, route and model. Spend counters are reconciled from PostgreSQL so budgets survive Redis data loss. |
| **Evaluations** | `sluice eval` runs a prompt set through two routes and has a judge model compare the answers pairwise (order shuffled to cancel position bias): win rate, latency, refusals and cost side by side. |
| **Operations** | Prometheus metrics and a Grafana dashboard, `/healthz` and `/readyz`, JSON logs with request ids, config hot reload, graceful shutdown that drains streams, opt-in pprof. |
| **Deployment** | Docker Compose for local use; Kubernetes manifests with autoscaling, disruption budgets, a migration job and hardened pods. |

## Quick start

```bash
cp .env.example .env              # optional: set ANTHROPIC_API_KEY for real models
docker compose up -d --build
python scripts/e2e.py             # checks the whole stack end to end
```

Create a key and make a request (the `mock` route uses the bundled fake upstream, so
no provider key is needed):

```bash
TENANT=$(curl -s -X POST localhost:8000/api/tenants -H "Authorization: Bearer change-me" \
  -H 'Content-Type: application/json' -d '{"name":"demo"}' | jq -r .id)
KEY=$(curl -s -X POST localhost:8000/api/tenants/$TENANT/keys -H "Authorization: Bearer change-me" \
  -H 'Content-Type: application/json' -d '{"name":"laptop"}' | jq -r .key)

curl localhost:8080/v1/chat/completions -H "Authorization: Bearer $KEY" \
  -H 'Content-Type: application/json' \
  -d '{"model":"mock","messages":[{"role":"user","content":"Hello"}]}'
```

Any OpenAI SDK works:

```python
from openai import OpenAI

client = OpenAI(base_url="http://localhost:8080/v1", api_key=KEY)
for chunk in client.chat.completions.create(model="smart", messages=[{"role": "user", "content": "Hi"}], stream=True):
    print(chunk.choices[0].delta.content or "", end="")
```

Dashboard: http://localhost:8000 (token `change-me`). Grafana: http://localhost:3000.

## Repository layout

```
gateway/            Go data plane
  cmd/gateway       the gateway
  cmd/mockllm       fake Anthropic-compatible upstream for tests and load tests
  cmd/loadgen       load generator (throughput, latency and time-to-first-token percentiles)
  internal/         config, provider, router, auth, ratelimit, cache, redact, usage, server, metrics
control/            Python control plane (FastAPI, SQLAlchemy, Alembic, Typer)
deploy/             gateway config, Prometheus, Grafana, Kubernetes (kustomize)
docs/               architecture, API, operations, benchmarks
scripts/e2e.py      end-to-end check of a running stack
```

## Development

```bash
make test           # go vet + go test; ruff + mypy --strict + pytest
make up && make e2e # full stack in Docker and the end-to-end check
```

CI runs the Go tests with the race detector, the Python checks, the Alembic migrations
up and down on PostgreSQL followed by the gateway's key lookup against that schema (the
contract between the two halves), and the full stack end to end with a load test.

## Documentation

- [Architecture](docs/architecture.md): request flow, design decisions, failure modes
- [API](docs/api.md): gateway endpoints, headers and errors; admin API; CLI
- [Operations](docs/operations.md): running, configuration, Kubernetes, monitoring
- [Benchmarks](docs/benchmarks.md): method and results

## Roadmap

- Semantic caching with a local embedding model, off the hot path by default
- Tool use and images in the public API
- Redis Cluster support (hash-tagged limit keys per tenant)
- Weighted and latency-aware routing between equivalent targets

## License

MIT
