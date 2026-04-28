# Sluice

A self-hosted gateway for LLM APIs, built for high traffic: one OpenAI-compatible
endpoint in front of Anthropic and other providers, with failover, rate limits, budgets
and usage tracking per tenant.

Work in progress.

## Try it

```bash
cd gateway
go run ./cmd/mockllm &                       # fake upstream on :9090, no API key needed
cat > keys.yaml <<'EOF'
keys:
  - key: sk-sluice-dev-local
    tenant: demo
EOF
SLUICE_KEYS_FILE=keys.yaml go run ./cmd/gateway -config ../deploy/config/sluice.yaml
```

```bash
curl localhost:8080/v1/chat/completions -H "Authorization: Bearer sk-sluice-dev-local" \
  -H 'Content-Type: application/json' \
  -d '{"model":"mock","messages":[{"role":"user","content":"Hello"}]}'
```

Set `ANTHROPIC_API_KEY` to use the `smart` and `fast` routes.
