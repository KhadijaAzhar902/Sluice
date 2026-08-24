# Operations

## Run locally with Docker Compose

```bash
cp .env.example .env          # set ANTHROPIC_API_KEY to use real models
docker compose up -d --build
python scripts/e2e.py         # end-to-end check against the running stack
```

| Service | URL |
|---|---|
| Gateway | http://localhost:8080 |
| Control plane (dashboard, `/docs`) | http://localhost:8000 (token from `SLUICE_ADMIN_TOKEN`) |
| Grafana | http://localhost:3000 |
| Prometheus | http://localhost:9091 |

The `mock` and `mock-cached` routes use the bundled fake upstream, so the whole stack
works without an API key.

Create a tenant and key:

```bash
cd control && uv venv && uv pip install -e .
export SLUICE_ADMIN_TOKEN=change-me
.venv/bin/sluice tenants create demo
.venv/bin/sluice keys create demo laptop
```

## Run the gateway on its own

Without the control plane, keys come from a file and limits are kept in memory:

```yaml
# sluice.yaml
listen: ":8080"
keys_file: keys.yaml
providers:
  anthropic: {type: anthropic, base_url: https://api.anthropic.com, api_key_env: ANTHROPIC_API_KEY}
routes:
  - alias: smart
    targets: [{provider: anthropic, model: claude-opus-5-5}, {provider: anthropic, model: claude-sonnet-5-5}]
```

```yaml
# keys.yaml
keys:
  - key: sk-sluice-choose-a-long-random-value
    tenant: me
    rpm: 60
```

```bash
cd gateway && go run ./cmd/gateway -config sluice.yaml
```

## Kubernetes

`deploy/k8s` has a kustomize base and a production overlay: gateway Deployment
(3–30 replicas with an HPA on CPU, a PodDisruptionBudget, readiness on `/readyz`,
read-only root filesystem, non-root), control plane Deployment, a migration Job and an
Ingress with response buffering off for streams.

```bash
kubectl create namespace sluice
kubectl -n sluice apply -f my-secret.yaml       # from deploy/k8s/base/secret.example.yaml
kubectl apply -k deploy/k8s/overlays/production
```

Replace `ghcr.io/OWNER/...` with your image registry. PostgreSQL and Redis are expected
as managed services or your own operators; point the secret at them. The `preStop`
sleep hook needs Kubernetes 1.30 or newer.

## Configuration reference

Gateway (YAML, environment overrides in brackets):

| Key | Default | |
|---|---|---|
| `listen` [`SLUICE_LISTEN`] | `:8080` | Listen address (not hot-reloaded). |
| `redis_url` [`SLUICE_REDIS_URL`] | none | Shared limits, cache, usage, key invalidation. Without it: in-memory limits only. |
| `database_url` [`SLUICE_DATABASE_URL`] | none | Control plane database for keys. |
| `keys_file` [`SLUICE_KEYS_FILE`] | none | Static keys when there is no database. |
| `providers.<name>` | | `type` (`anthropic` or `openai`), `base_url`, `api_key` or `api_key_env`, `timeout` (120s), `max_idle_conns` (256). |
| `routes[]` | | `alias`, `targets[]` (`provider`, `model`), `cache_ttl` (0 = no caching). |
| `prices.<model>` | | `input`, `output` in USD per million tokens. |
| `limits` | | `default_rpm` 600, `default_tpm` 1,000,000, `redis_fail_open` false, `max_body_bytes` 4 MiB, `max_output_tokens` 16,000. |
| `breaker` | | `failure_threshold` 5, `cooldown` 30s. |
| `redaction` | | `enabled`, `kinds` (email, card, ssn, phone, ipv4; empty = all). Applies to tenants with `redact_pii`. |

Other gateway environment variables: `SLUICE_CONFIG` (config path), `SLUICE_LOG_LEVEL`
(`debug`, `info`, `warn`, `error`), `SLUICE_LOG_FORMAT` (`json` or `text`),
`SLUICE_DEBUG_LISTEN` (address for pprof; keep it private).

Control plane (environment, prefix `SLUICE_`): `DATABASE_URL`, `REDIS_URL`,
`ADMIN_TOKEN`, `ENV` (`production` turns off automatic table creation and sets secure
cookies), `USAGE_RETENTION_DAYS` (30), `CONSUMER_NAME`, `RUN_CONSUMER` (true).

## Monitoring

Grafana loads the "Sluice gateway" dashboard automatically. Useful alerts:

| Alert | Expression |
|---|---|
| Error rate | `sum(rate(sluice_requests_total{status=~"5.."}[5m])) / sum(rate(sluice_requests_total[5m])) > 0.02` |
| Upstream down | `max(sluice_breaker_state) == 2` for 5m |
| Latency | `histogram_quantile(0.95, sum by (le) (rate(sluice_request_duration_seconds_bucket[5m]))) > 30` |
| Usage lost | `rate(sluice_usage_events_dropped_total[5m]) > 0` |

## Backups

The control plane database holds tenants, key hashes and usage. Back it up like any
PostgreSQL database (`pg_dump`, or your provider's snapshots). Redis holds only limits,
the cache, live spend counters and the usage stream in transit. If it loses its data,
the current minute's limits reset, and within five minutes the control plane restores
each tenant's spend counter from the usage recorded in PostgreSQL (counters are only
ever raised), so budgets keep holding. Usage still in the stream at that moment is lost.
