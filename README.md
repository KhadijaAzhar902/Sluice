# Sluice

A self-hosted gateway for LLM APIs, built for high traffic: one OpenAI-compatible
endpoint in front of Anthropic and other providers, with failover, rate limits, budgets,
response caching, PII masking and usage analytics per tenant.

- `gateway/`: the Go data plane, the only thing on the request path.
- `control/`: the Python control plane: tenants, keys, usage, dashboard, evaluations.

## Quick start

```bash
cp .env.example .env              # optional: set ANTHROPIC_API_KEY for real models
docker compose up -d --build
```

Create a tenant and a key, then call the gateway (the `mock` route needs no provider key):

```bash
TENANT=$(curl -s -X POST localhost:8000/api/tenants -H "Authorization: Bearer change-me" \
  -H 'Content-Type: application/json' -d '{"name":"demo"}' | jq -r .id)
KEY=$(curl -s -X POST localhost:8000/api/tenants/$TENANT/keys -H "Authorization: Bearer change-me" \
  -H 'Content-Type: application/json' -d '{"name":"laptop"}' | jq -r .key)

curl localhost:8080/v1/chat/completions -H "Authorization: Bearer $KEY" \
  -H 'Content-Type: application/json' \
  -d '{"model":"mock","messages":[{"role":"user","content":"Hello"}]}'
```

Dashboard: http://localhost:8000 (token `change-me`).
