import json
from datetime import UTC, datetime, timedelta

from sluice_control import consumer, db, usage
from sluice_control.redis_client import USAGE_STREAM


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


async def test_consumer_reads_stream_and_acks(redis):
    await consumer.ensure_group(redis)
    for i in range(3):
        await redis.xadd(USAGE_STREAM, {"e": json.dumps(event(i))})
    await redis.xadd(USAGE_STREAM, {"e": "not json"})
    assert await consumer.process_once(redis, "c1", block_ms=10) == 3
    pending = await redis.xpending(USAGE_STREAM, consumer.GROUP)
    assert pending["pending"] == 0, "every message, even a malformed one, is acknowledged"
    assert await consumer.process_once(redis, "c1", block_ms=10) == 0
