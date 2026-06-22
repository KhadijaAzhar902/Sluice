"""Usage ingestion (from the gateway's Redis stream) and analytics queries."""

import json
from collections.abc import Sequence
from dataclasses import dataclass
from datetime import UTC, datetime, timedelta
from typing import Any

from sqlalchemy import delete, func, select
from sqlalchemy.dialects import postgresql, sqlite
from sqlalchemy.ext.asyncio import AsyncSession

from sluice_control.models import RequestLog, UsageHourly


@dataclass(frozen=True)
class Event:
    request_id: str
    ts: datetime
    tenant_id: str
    key_id: str
    route: str
    provider: str
    model: str
    status: int
    error: str
    stream: bool
    cache_hit: bool
    input_tokens: int
    output_tokens: int
    cost_micros: int
    latency_ms: int
    ttft_ms: int
    failovers: int
    stop_reason: str
    redactions: int

    @classmethod
    def parse(cls, raw: str | bytes) -> "Event":
        d: dict[str, Any] = json.loads(raw)
        ts = datetime.fromisoformat(d["ts"].replace("Z", "+00:00"))
        return cls(
            request_id=d["request_id"],
            ts=ts.astimezone(UTC),
            tenant_id=d.get("tenant_id", ""),
            key_id=d.get("key_id", ""),
            route=d.get("route", "")[:100],
            provider=d.get("provider", ""),
            model=d.get("model", ""),
            status=int(d.get("status", 0)),
            error=d.get("error", "")[:500],
            stream=bool(d.get("stream", False)),
            cache_hit=bool(d.get("cache_hit", False)),
            input_tokens=int(d.get("input_tokens", 0)),
            output_tokens=int(d.get("output_tokens", 0)),
            cost_micros=int(d.get("cost_micros", 0)),
            latency_ms=int(d.get("latency_ms", 0)),
            ttft_ms=int(d.get("ttft_ms", 0)),
            failovers=int(d.get("failovers", 0)),
            stop_reason=d.get("stop_reason", ""),
            redactions=int(d.get("redactions", 0)),
        )


def dialect(session: AsyncSession) -> str:
    return session.get_bind().dialect.name


def _insert(session: AsyncSession, table: Any) -> Any:
    return (postgresql if dialect(session) == "postgresql" else sqlite).insert(table)


async def ingest(session: AsyncSession, events: Sequence[Event]) -> int:
    """Store events and add them to the hourly rollups. Events already stored (a
    redelivery after a crash) are skipped, so ingestion is idempotent. Returns the
    number of new events."""
    if not events:
        return 0
    new = 0
    for ev in events:
        stmt = (
            _insert(session, RequestLog)
            .values(
                request_id=ev.request_id,
                ts=ev.ts,
                tenant_id=ev.tenant_id,
                key_id=ev.key_id,
                route=ev.route,
                provider=ev.provider,
                model=ev.model,
                status=ev.status,
                error=ev.error,
                stream=ev.stream,
                cache_hit=ev.cache_hit,
                input_tokens=ev.input_tokens,
                output_tokens=ev.output_tokens,
                cost_micros=ev.cost_micros,
                latency_ms=ev.latency_ms,
                ttft_ms=ev.ttft_ms,
                failovers=ev.failovers,
                stop_reason=ev.stop_reason,
                redactions=ev.redactions,
            )
            .on_conflict_do_nothing(index_elements=["request_id"])
            .returning(RequestLog.request_id)
        )
        if (await session.execute(stmt)).scalar_one_or_none() is None:
            continue
        new += 1
        hour = ev.ts.replace(minute=0, second=0, microsecond=0)
        values = {
            "requests": 1,
            "errors": int(ev.status >= 400),
            "cache_hits": int(ev.cache_hit),
            "failovers": ev.failovers,
            "input_tokens": ev.input_tokens,
            "output_tokens": ev.output_tokens,
            "cost_micros": ev.cost_micros,
            "latency_ms_sum": ev.latency_ms,
        }
        up = _insert(session, UsageHourly).values(
            hour=hour, tenant_id=ev.tenant_id, key_id=ev.key_id, route=ev.route, model=ev.model, **values
        )
        up = up.on_conflict_do_update(
            index_elements=["hour", "tenant_id", "key_id", "route", "model"],
            set_={k: getattr(UsageHourly, k) + getattr(up.excluded, k) for k in values},
        )
        await session.execute(up)
    await session.commit()
    return new


async def purge(session: AsyncSession, older_than_days: int) -> int:
    """Delete request rows past retention. Rollups are kept."""
    cutoff = datetime.now(UTC) - timedelta(days=older_than_days)
    result = await session.execute(delete(RequestLog).where(RequestLog.ts < cutoff))
    await session.commit()
    return int(result.rowcount or 0)  # type: ignore[attr-defined]


GROUPS = {
    "tenant": UsageHourly.tenant_id,
    "key": UsageHourly.key_id,
    "route": UsageHourly.route,
    "model": UsageHourly.model,
}


def _window(q: Any, since: datetime, tenant_id: str | None) -> Any:
    q = q.where(UsageHourly.hour >= since.replace(minute=0, second=0, microsecond=0))
    if tenant_id:
        q = q.where(UsageHourly.tenant_id == tenant_id)
    return q


async def summary(
    session: AsyncSession, since: datetime, group_by: str, tenant_id: str | None = None
) -> list[dict[str, Any]]:
    col = GROUPS[group_by]
    q = select(
        col.label("group"),
        func.sum(UsageHourly.requests),
        func.sum(UsageHourly.errors),
        func.sum(UsageHourly.cache_hits),
        func.sum(UsageHourly.failovers),
        func.sum(UsageHourly.input_tokens),
        func.sum(UsageHourly.output_tokens),
        func.sum(UsageHourly.cost_micros),
        func.sum(UsageHourly.latency_ms_sum),
    ).group_by(col)
    rows = (await session.execute(_window(q, since, tenant_id))).all()
    out = []
    for g, req, err, hits, fo, tin, tout, cost, lat in rows:
        req = int(req or 0)
        out.append(
            {
                "group": g or "-",
                "requests": req,
                "errors": int(err or 0),
                "cache_hits": int(hits or 0),
                "failovers": int(fo or 0),
                "input_tokens": int(tin or 0),
                "output_tokens": int(tout or 0),
                "cost_usd": int(cost or 0) / 1e6,
                "avg_latency_ms": round(int(lat or 0) / req, 1) if req else 0.0,
            }
        )
    return sorted(out, key=lambda r: (-r["cost_usd"], -r["requests"], r["group"]))


async def timeseries(
    session: AsyncSession, since: datetime, tenant_id: str | None = None
) -> list[dict[str, Any]]:
    q = select(
        UsageHourly.hour,
        func.sum(UsageHourly.requests),
        func.sum(UsageHourly.errors),
        func.sum(UsageHourly.cost_micros),
    ).group_by(UsageHourly.hour)
    rows = (await session.execute(_window(q, since, tenant_id).order_by(UsageHourly.hour))).all()
    return [
        {
            "hour": h if h.tzinfo else h.replace(tzinfo=UTC),
            "requests": int(r or 0),
            "errors": int(e or 0),
            "cost_usd": int(c or 0) / 1e6,
        }
        for h, r, e, c in rows
    ]


def _percentile(sorted_values: list[int], p: float) -> int:
    if not sorted_values:
        return 0
    k = min(len(sorted_values) - 1, max(0, round(p * (len(sorted_values) - 1))))
    return sorted_values[k]


async def latency(session: AsyncSession, since: datetime, tenant_id: str | None = None) -> dict[str, int]:
    """Latency percentiles of successful, uncached requests."""
    base = [RequestLog.ts >= since, RequestLog.status == 200, RequestLog.cache_hit.is_(False)]
    if tenant_id:
        base.append(RequestLog.tenant_id == tenant_id)
    if dialect(session) == "postgresql":
        q = select(
            func.count(),
            func.percentile_disc(0.5).within_group(RequestLog.latency_ms),
            func.percentile_disc(0.95).within_group(RequestLog.latency_ms),
            func.percentile_disc(0.99).within_group(RequestLog.latency_ms),
        ).where(*base)
        n, p50, p95, p99 = (await session.execute(q)).one()
        ttft = (
            await session.execute(
                select(func.percentile_disc(0.95).within_group(RequestLog.ttft_ms)).where(
                    *base, RequestLog.stream.is_(True)
                )
            )
        ).scalar()
        return {
            "requests": int(n),
            "p50_ms": int(p50 or 0),
            "p95_ms": int(p95 or 0),
            "p99_ms": int(p99 or 0),
            "p95_ttft_ms": int(ttft or 0),
        }
    values = sorted((await session.execute(select(RequestLog.latency_ms).where(*base))).scalars())
    ttfts = sorted(
        (
            await session.execute(select(RequestLog.ttft_ms).where(*base, RequestLog.stream.is_(True)))
        ).scalars()
    )
    return {
        "requests": len(values),
        "p50_ms": _percentile(values, 0.5),
        "p95_ms": _percentile(values, 0.95),
        "p99_ms": _percentile(values, 0.99),
        "p95_ttft_ms": _percentile(ttfts, 0.95),
    }


async def month_spend(session: AsyncSession, tenant_id: str) -> float:
    now = datetime.now(UTC)
    start = now.replace(day=1, hour=0, minute=0, second=0, microsecond=0)
    q = select(func.coalesce(func.sum(UsageHourly.cost_micros), 0)).where(
        UsageHourly.tenant_id == tenant_id, UsageHourly.hour >= start
    )
    return int((await session.execute(q)).scalar_one()) / 1e6


def spend_key(tenant_id: str, now: datetime | None = None) -> str:
    """The gateway's live spend counter for a tenant this month (see ratelimit/redis.go)."""
    now = now or datetime.now(UTC)
    return f"sluice:spend:{tenant_id}:{now:%Y%m}"


async def reconcile_spend(session: AsyncSession, redis: Any) -> int:
    """Raise each tenant's live spend counter in Redis to at least the spend recorded in
    PostgreSQL, so budgets survive a Redis restart or data loss. Counters are only ever
    raised, never lowered, and the update is an optimistic transaction so a concurrent
    increment by a gateway is never lost. Returns the number of counters raised."""
    from redis.exceptions import WatchError

    now = datetime.now(UTC)
    start = now.replace(day=1, hour=0, minute=0, second=0, microsecond=0)
    q = (
        select(UsageHourly.tenant_id, func.sum(UsageHourly.cost_micros))
        .where(UsageHourly.hour >= start)
        .group_by(UsageHourly.tenant_id)
    )
    raised = 0
    for tenant_id, recorded in (await session.execute(q)).all():
        recorded = int(recorded or 0)
        if recorded <= 0:
            continue
        key = spend_key(tenant_id, now)
        for _ in range(5):
            async with redis.pipeline(transaction=True) as pipe:
                try:
                    await pipe.watch(key)
                    live = int(await pipe.get(key) or 0)
                    if live >= recorded:
                        break
                    pipe.multi()
                    pipe.set(key, recorded, ex=40 * 24 * 3600)
                    await pipe.execute()
                    raised += 1
                    break
                except WatchError:
                    continue  # a gateway charged in between: look again
    return raised
