# API

## Gateway

The gateway speaks the OpenAI chat completions format, so existing SDKs work by
changing the base URL and key:

```python
from openai import OpenAI

client = OpenAI(base_url="http://localhost:8080/v1", api_key="sk-sluice-...")
reply = client.chat.completions.create(model="smart", messages=[{"role": "user", "content": "Hello"}])
```

```bash
curl http://localhost:8080/v1/chat/completions \
  -H "Authorization: Bearer $SLUICE_API_KEY" \
  -H "Content-Type: application/json" \
  -d '{"model": "smart", "messages": [{"role": "user", "content": "Hello"}], "stream": true}'
```

`model` is a route alias from the gateway config (`GET /v1/models` lists the ones your
key may use), not an upstream model id.

### `POST /v1/chat/completions`

| Field | Notes |
|---|---|
| `model` | Route alias. Required. |
| `messages` | `system`/`developer`, `user` and `assistant` messages. Content is a string or an array of `text` parts. |
| `max_tokens` / `max_completion_tokens` | Default 4096, capped by `limits.max_output_tokens`. |
| `temperature` | 0–2. Sent to OpenAI-compatible upstreams; the Anthropic Messages API version the gateway uses does not accept sampling parameters, so it is not forwarded there. |
| `stream`, `stream_options.include_usage` | Server-sent events in OpenAI chunk format, ending with `data: [DONE]`. |
| `user` | Passed to the upstream as an end-user id. |

`finish_reason` is `stop`, `length`, or `content_filter` when the model declined.

### Response headers

| Header | Meaning |
|---|---|
| `X-Request-Id` | Request id (yours if you sent one), also in logs and usage. |
| `X-Sluice-Provider`, `X-Sluice-Model` | Which upstream answered. |
| `X-Sluice-Failovers` | Targets skipped because of technical failures. |
| `X-Sluice-Cache` | `hit`, `miss`, or `bypass` (route without caching). Send `X-Sluice-Cache: off` to skip the cache. |
| `X-Sluice-Cost-Micros` | Estimated upstream cost in millionths of a dollar (non-streamed responses). |
| `X-RateLimit-Limit-Requests`, `X-RateLimit-Remaining-Requests` | Request-rate budget. |
| `Retry-After` | On 429, 402 and 503. |

### Errors

Errors use the OpenAI shape: `{"error": {"message", "type", "code"}}`.

| Status | `code` | When |
|---|---|---|
| 400 | `invalid_request`, `invalid_json`, `upstream_rejected` | Bad request, or the upstream rejected it as invalid. |
| 401 | `missing_api_key`, `invalid_api_key` | No key, unknown, revoked, or tenant disabled. |
| 402 | `budget_exceeded` | The tenant's monthly budget is spent. |
| 403 | `model_not_allowed` | The key may not use this alias. |
| 404 | `model_not_found` | Unknown alias. |
| 413 | `request_too_large` | Body over `limits.max_body_bytes`. |
| 429 | `rate_limit_exceeded` | Requests or tokens per minute. |
| 502 | `upstream_error` | The upstream failed in a way that failover could not fix. |
| 503 | `no_healthy_upstream`, `limiter_unavailable`, `auth_unavailable` | Every target is failing, or a dependency is down. |

If a stream fails after tokens were sent, the gateway sends
`data: {"error": {"code": "stream_interrupted", ...}}` and `data: [DONE]`.

### Operations endpoints

| Endpoint | |
|---|---|
| `GET /healthz` | Liveness: the process is up. |
| `GET /readyz` | Readiness: Redis and the database reachable; includes circuit breaker states. |
| `GET /metrics` | Prometheus metrics (`sluice_*`). |

## Control plane

Interactive documentation at `http://localhost:8000/docs`. All `/api` routes need
`Authorization: Bearer $SLUICE_ADMIN_TOKEN`.

| Method and path | |
|---|---|
| `GET/POST /api/tenants` | List or create tenants (name, rpm, tpm, monthly_budget_usd, redact_pii). |
| `GET/PATCH/DELETE /api/tenants/{id}` | Read, change (limits, budget, PII policy, disabled) or delete. Changes reach gateways at once. |
| `GET/POST /api/tenants/{id}/keys` | List keys or create one (name, rpm, tpm, allowed_models). The full key is returned only by the create call. |
| `POST /api/keys/{id}/revoke` | Revoke; gateways reject the key immediately. |
| `GET /api/usage/summary?hours=&group_by=` | Requests, errors, cache hits, failovers, tokens, spend, average latency by tenant, key, route or model. |
| `GET /api/usage/timeseries?hours=` | Hourly requests, errors and spend. |
| `GET /api/usage/latency?hours=` | p50/p95/p99 latency and p95 time to first token. |
| `GET /health` | Database and Redis status. |

### CLI

```bash
export SLUICE_CONTROL_URL=http://localhost:8000 SLUICE_ADMIN_TOKEN=change-me
sluice tenants create acme --budget 200 --redact-pii
sluice keys create acme backend-prod --model smart --model fast
sluice usage --hours 24 --by model
sluice eval prompts.jsonl --model smart --model fast --judge smart --key $SLUICE_API_KEY
```
