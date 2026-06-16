"""Reads usage events from the gateway's Redis stream with a consumer group, so that
several control plane replicas share the work and nothing is lost if one crashes:
unacknowledged events are reclaimed and ingestion is idempotent."""

import asyncio
import logging
from typing import Any

from redis.asyncio import Redis
from redis.exceptions import ResponseError

from sluice_control.db import sessions
from sluice_control.redis_client import USAGE_STREAM
from sluice_control.usage import Event, ingest

log = logging.getLogger(__name__)
GROUP = "control"


async def ensure_group(redis: Redis) -> None:
    try:
        await redis.xgroup_create(USAGE_STREAM, GROUP, id="0", mkstream=True)
    except ResponseError as e:
        if "BUSYGROUP" not in str(e):
            raise


def _parse(messages: list[tuple[str, dict[str, str]]]) -> tuple[list[Event], list[str]]:
    events, ids = [], []
    for msg_id, fields in messages:
        ids.append(msg_id)
        try:
            events.append(Event.parse(fields["e"]))
        except (KeyError, ValueError, TypeError):
            log.warning("skipping malformed usage event %s", msg_id)
    return events, ids


async def process_once(redis: Redis, consumer: str, count: int = 500, block_ms: int = 1000) -> int:
    """Handle one batch: first reclaim events another consumer left pending for over a
    minute, then read new ones. Returns the number of events stored."""
    stored = 0
    reclaimed: Any = await redis.xautoclaim(USAGE_STREAM, GROUP, consumer, min_idle_time=60_000, count=count)
    claimed = reclaimed[1] if reclaimed else []
    batches = [claimed] if claimed else []
    resp: Any = await redis.xreadgroup(GROUP, consumer, {USAGE_STREAM: ">"}, count=count, block=block_ms)
    for _, messages in resp or []:
        batches.append(messages)
    for messages in batches:
        events, ids = _parse(messages)
        async with sessions()() as session:
            stored += await ingest(session, events)
        if ids:
            await redis.xack(USAGE_STREAM, GROUP, *ids)
    return stored


async def run(redis: Redis, consumer: str, stop: asyncio.Event) -> None:
    await ensure_group(redis)
    log.info("usage consumer %s started", consumer)
    while not stop.is_set():
        try:
            await process_once(redis, consumer)
        except asyncio.CancelledError:
            raise
        except Exception:
            log.exception("usage consumer error; retrying in 2s")
            await asyncio.sleep(2)
