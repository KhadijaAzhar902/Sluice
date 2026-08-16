# Benchmarks

These numbers come from one laptop, so read them as a floor, not a ceiling. Everything ran on one
machine: the load generator, the gateway, the mock upstream, Redis, Postgres and the control plane. They
all competed for the same four cores. The method is written down so the runs can be repeated on real
hardware.

## Setup

| | |
|---|---|
| CPU | Intel Core i5-8250U (4 cores, 8 threads, 1.6 GHz base): a laptop part |
| Memory | 16 GB host; Docker Desktop VM limited to 8 GB |
| Runtime | Docker Desktop on WSL2 (Linux 6.18), all services from `docker-compose.yml` |
| Gateway | one replica, default config (`deploy/config/sluice.yaml`) |
| Upstream | `mockllm`, the bundled mock provider (Anthropic Messages API, 60-word answers) |
| Client | `loadgen` running in a container on the same Compose network |

Each request goes through the full production path:

- authentication (cached key lookup)
- the Redis rate-limit and budget check (one Lua script)
- routing and the circuit breaker
- the upstream call
- token and spend accounting (one Redis transaction)
- a batched usage event to the Redis stream

The response cache is off because every prompt is unique (`-unique`, the default). PII redaction is off.

The benchmark tenant's limits are set far above the offered load, so no request is throttled.

## Results

### Non-streaming, zero-latency upstream

This run measures the gateway's own overhead: the mock answers immediately (`MOCK_TTFT=0ms`).

| Clients | Throughput | p50 | p95 | p99 | Errors |
|---:|---:|---:|---:|---:|---:|
| 50 | 744 req/s | 61 ms | 129 ms | 171 ms | 0 |
| 200 | 748–1,038 req/s | 183–250 ms | 327–424 ms | 409–587 ms | 0 |

Three 200-client runs gave 748, 924 and 1,038 req/s. On a laptop the spread comes mostly from whatever
else is using the CPU at that moment, such as the control plane ingesting usage. Quote the range, not
the best run.

For comparison, the same load generator sending requests that the mock rejects with a 404 reached about
4,300 req/s at 50 clients. That is roughly the cost of an HTTP round trip on this VM, without the
gateway, the second hop or Redis.

### Streaming, realistic upstream

The mock waits 150 ms before the first token and then streams 50 tokens/s (`MOCK_TTFT=150ms
MOCK_TOKEN_RATE=50`). An idle stream takes about 1.35 s.

| Concurrent streams | Throughput | TTFT p50 | TTFT p95 | Latency p50 | Errors |
|---:|---:|---:|---:|---:|---:|
| 1 | — | 154 ms | 181 ms | 170 ms¹ | 0 |
| 100 | 53 req/s | 198 ms | 1,267 ms | 1,722 ms | 0 |
| 500 | 97 req/s | 1,299 ms | 3,454 ms | 4,653 ms | 0 |
| 2,000 | 71 req/s | 9,229 ms | 25,506 ms | 20,589 ms | 248² |

¹ This single-stream run had no token pacing. It shows the TTFT the gateway adds on top of the mock's
150 ms.
² 119 were 503s, returned when the circuit breaker opened after upstream timeouts; 129 connections failed.
At that point the laptop was out of CPU: the load generator alone was opening 2,000 streams.

## Where the time goes

The CPU profiles were taken through `SLUICE_DEBUG_LISTEN` (see [operations](operations.md)).

- **Non-streaming:** 41% of gateway CPU is in kernel syscalls, mostly socket writes. Redis client writes
  account for 40% of that, writing responses for 25% and upstream requests for 35%. JSON handling,
  routing and the limiter together take less than 10%.
- **Streaming:** 57% of gateway CPU is in syscalls. About 40% goes to flushing each token to the client,
  which server-sent events require, and 17% to reading the upstream stream. The gateway's own work per
  chunk barely shows up.
- **Redis round trips:** each request makes two: one `EVALSHA` to admit it and one `MULTI/EXEC` to
  charge it. The usage event is sent in batches. Redis itself was at 21% of command time under the
  heaviest non-streaming run.
- **CPU next to the mock:** during the 100-stream run the gateway used about 1.9 cores. The mock, which
  only writes words with a sleep between them, used 1.2 cores; `loadgen` used 0.9. The control plane and
  Postgres took about two more cores ingesting usage events. On this VM every write is expensive, and the
  gateway costs about 1.5× a proxy with no logic at all.

So the limit here is the machine: four mobile cores shared by six busy processes behind a virtualised
network. It is not the gateway's design. Expect much higher numbers when the gateway runs on its own
Linux host and the load generator runs elsewhere.

## A bug the benchmark found

The first runs used a tenant limit of 100,000,000 requests per minute and returned thousands of 429s.
The response header showed `X-RateLimit-Remaining-Requests: -9223372036854775808`.

The cause was in the GCRA limiter. The emission interval is one minute divided by the rate, computed in
whole microseconds, so above 60 million requests per minute it rounded down to zero. With a zero interval
the limiter has no tolerance at all. Concurrent requests read the clock before their script runs, so
Redis can see their timestamps slightly out of order, and each one rejected the next.

The interval now has a floor of 1 µs (1 ns in the in-process limiter), and `Remaining` is never negative.
`TestVeryHighRateToleratesOutOfOrderTimestamps` covers the case for both limiters.

## Usage ingestion

The gateway writes a usage event for every request, and the control plane stores them in Postgres. In
the first runs the consumer ingested only **50 events/s**. At 1,000 req/s that put it about 88,000 events
behind within minutes. Nothing was lost (the events wait in the Redis stream), but the dashboards
fell far behind.

The cause was two SQL statements per event, run one after another, each compiled from scratch.
Ingestion now uses two statements per batch: an insert of every new event, then an upsert of the hourly
rollups they touch, summed in Python first. Each is a fixed statement sent with all its rows at once, so
SQLAlchemy compiles it a single time.

| Version | Events/s (500-event batches) |
|---|---:|
| one statement per event | ~50 (measured on Postgres) |
| multi-row `VALUES` per batch | 275 on Postgres, 368 on SQLite |
| fixed statement, all rows sent together (current) | ~1,800 on SQLite |

During a 30-second run at about 750 req/s, the consumer's lag peaked at 8,700 events. It was back to
zero while the load was still running. After all the runs, including restarts in the middle of a batch,
`request_log` held 228,143 rows and the hourly rollups summed to exactly 228,143 requests.

## Reproducing

```sh
docker compose up -d --build

# create a tenant with high limits and a key (see docs/operations.md), then:
export KEY=sk-sluice-...

# non-streaming, gateway overhead
MOCK_TTFT=0ms docker compose up -d mock
make bench KEY=$KEY C=200 D=30s

# streaming
MOCK_TTFT=150ms MOCK_TOKEN_RATE=50 docker compose up -d mock gateway
docker compose run --rm --entrypoint /usr/local/bin/loadgen mock \
  -url http://gateway:8080 -key $KEY -model mock -stream -c 500 -d 30s
```

Set the mock's variables in the same command that recreates it: running `docker compose up` again
without them puts the defaults back.

`loadgen` drops requests that are still in flight when the run ends, so they are not counted as errors.
