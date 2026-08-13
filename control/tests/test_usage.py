import json
from datetime import UTC, datetime, timedelta

from sluice_control import consumer, db, usage
from sluice_control.redis_client import USAGE_STREAM
from tests.conftest import ADMIN


def event(i: int, **kw) -> dict:
    base = {
        "request_id": f"r{i}",
        "ts": datetime.now(UTC).isoformat().replace("+00:00", "Z"),
        "tenant_id": "t1",
        "key_id": "k1",
        "route": "smart",
        "provider": "anthropic",
        "model": "claude-opus-5-5",
        "status": 200,
        "stream": False,
        "cache_hit": False,
        "input_tokens": 100,
        "output_tokens": 50,
        "cost_micros": 1400,
        "latency_ms": 100 + i,
        "failovers": 0,
    }
    base.update(kw)
    return base


async def test_ingest_is_idempotent_and_rolls_up():
    events = [usage.Event.parse(json.dumps(event(i))) for i in range(10)]
    events.append(
        usage.Event.parse(json.dumps(event(10, status=502, model="claude-sonnet-5-5", cost_micros=0)))
    )
    async with db.sessions()() as s:
        assert await usage.ingest(s, events) == 11
        assert await usage.ingest(s, events[:5]) == 0, "redelivered events must not be counted twice"
        rows = await usage.summary(s, datetime.now(UTC) - timedelta(hours=1), "model")
    opus = next(r for r in rows if r["group"] == "claude-opus-5-5")
    assert opus["requests"] == 10 and opus["input_tokens"] == 1000 and opus["cost_usd"] == 0.014
    sonnet = next(r for r in rows if r["group"] == "claude-sonnet-5-5")
    assert sonnet["errors"] == 1


async def test_ingest_large_mixed_batch():
    # More events than one insert chunk, a duplicate inside the batch, some already
    # stored, and several rollup rows: every event must be counted exactly once.
    evs = [event(i, key_id=f"k{i % 3}") for i in range(2500)]
    evs.append(event(7, key_id="k1"))
    parsed = [usage.Event.parse(json.dumps(e)) for e in evs]
    async with db.sessions()() as s:
        assert await usage.ingest(s, parsed[:100]) == 100
        assert await usage.ingest(s, parsed) == 2400
        rows = await usage.summary(s, datetime.now(UTC) - timedelta(hours=1), "key")
    assert sorted(r["requests"] for r in rows) == [833, 833, 834]
    assert sum(r["input_tokens"] for r in rows) == 250_000


async def test_latency_percentiles_ignore_errors_and_cache_hits():
    evs = [event(i, latency_ms=(i + 1) * 10) for i in range(100)]
    evs.append(event(200, latency_ms=99999, status=500))
    evs.append(event(201, latency_ms=99999, cache_hit=True))
    async with db.sessions()() as s:
        await usage.ingest(s, [usage.Event.parse(json.dumps(e)) for e in evs])
        lat = await usage.latency(s, datetime.now(UTC) - timedelta(hours=1))
    assert lat["requests"] == 100
    assert 490 <= lat["p50_ms"] <= 510 and 940 <= lat["p95_ms"] <= 960 and lat["p99_ms"] <= 1000


async def test_purge_keeps_rollups():
    old = event(1, ts=(datetime.now(UTC) - timedelta(days=40)).isoformat())
    async with db.sessions()() as s:
        await usage.ingest(s, [usage.Event.parse(json.dumps(old)), usage.Event.parse(json.dumps(event(2)))])
        assert await usage.purge(s, 30) == 1
        rows = await usage.summary(s, datetime.now(UTC) - timedelta(days=60), "tenant")
    assert rows[0]["requests"] == 2


async def test_consumer_reads_stream_and_acks(redis):
    await consumer.ensure_group(redis)
    for i in range(3):
        await redis.xadd(USAGE_STREAM, {"e": json.dumps(event(i))})
    await redis.xadd(USAGE_STREAM, {"e": "not json"})
    assert await consumer.process_once(redis, "c1", block_ms=10) == 3
    pending = await redis.xpending(USAGE_STREAM, consumer.GROUP)
    assert pending["pending"] == 0, "every message, even a malformed one, is acknowledged"
    assert await consumer.process_once(redis, "c1", block_ms=10) == 0


async def test_usage_api(client):
    async with db.sessions()() as s:
        await usage.ingest(
            s, [usage.Event.parse(json.dumps(event(i, stream=True, ttft_ms=50))) for i in range(5)]
        )
    r = await client.get("/api/usage/summary?hours=24&group_by=route", headers=ADMIN)
    assert r.status_code == 200 and r.json()[0]["group"] == "smart" and r.json()[0]["requests"] == 5
    ts = (await client.get("/api/usage/timeseries", headers=ADMIN)).json()
    assert sum(p["requests"] for p in ts) == 5
    lat = (await client.get("/api/usage/latency", headers=ADMIN)).json()
    assert lat["p95_ttft_ms"] == 50
    assert (await client.get("/api/usage/summary?group_by=nope", headers=ADMIN)).status_code == 422


async def test_reconcile_restores_lost_spend_counters(redis):
    async with db.sessions()() as s:
        await usage.ingest(
            s, [usage.Event.parse(json.dumps(event(i, tenant_id="t9", cost_micros=500))) for i in range(4)]
        )
        # Redis lost its data: the counter is gone.
        assert await usage.reconcile_spend(s, redis) == 1
        assert int(await redis.get(usage.spend_key("t9"))) == 2000
        # A higher live value (charges not yet ingested) is never lowered.
        await redis.set(usage.spend_key("t9"), 9000)
        assert await usage.reconcile_spend(s, redis) == 0
        assert int(await redis.get(usage.spend_key("t9"))) == 9000
