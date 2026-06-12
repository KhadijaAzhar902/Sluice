import json
from datetime import UTC, datetime, timedelta

from sluice_control import db, usage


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
