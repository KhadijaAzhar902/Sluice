"""Redis connection and the key-invalidation channel the gateway listens on."""

import contextlib

from redis.asyncio import Redis

from sluice_control.config import get_settings

INVALIDATE_CHANNEL = "sluice:keys:invalidate"
USAGE_STREAM = "sluice:usage"

_client: Redis | None = None


def get_redis() -> Redis:
    global _client
    if _client is None:
        _client = Redis.from_url(get_settings().redis_url, decode_responses=True)
    return _client


def set_redis(client: Redis | None) -> None:
    """Replace the client (tests use fakeredis)."""
    global _client
    _client = client


async def invalidate(key_hash: str | None = None) -> None:
    """Tell every gateway to forget a cached key, or all keys. Best effort: the
    gateway's cache expires within a minute anyway."""
    with contextlib.suppress(Exception):
        await get_redis().publish(INVALIDATE_CHANNEL, key_hash or "*")
