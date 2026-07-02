"""FastAPI application: admin API, dashboard and background workers."""

import asyncio
import contextlib
import logging
from collections.abc import AsyncIterator
from contextlib import asynccontextmanager

from fastapi import FastAPI, Response
from sqlalchemy import text

from sluice_control import __version__, consumer, db, usage
from sluice_control.api import routers
from sluice_control.config import get_settings
from sluice_control.redis_client import get_redis
from sluice_control.web import router as web_router

log = logging.getLogger("sluice_control")


async def retention_loop(stop: asyncio.Event) -> None:
    settings = get_settings()
    while not stop.is_set():
        try:
            async with db.sessions()() as session:
                removed = await usage.purge(session, settings.usage_retention_days)
            if removed:
                log.info("purged %d request rows past retention", removed)
        except Exception:
            log.exception("retention purge failed")
        with contextlib.suppress(TimeoutError):
            await asyncio.wait_for(stop.wait(), timeout=3600)


async def reconcile_loop(stop: asyncio.Event) -> None:
    """Keep the gateway's live spend counters at least as high as recorded usage."""
    while not stop.is_set():
        try:
            async with db.sessions()() as session:
                raised = await usage.reconcile_spend(session, get_redis())
            if raised:
                log.warning("restored %d tenant spend counters in Redis from recorded usage", raised)
        except Exception:
            log.exception("spend reconciliation failed")
        with contextlib.suppress(TimeoutError):
            await asyncio.wait_for(stop.wait(), timeout=300)


@asynccontextmanager
async def lifespan(app: FastAPI) -> AsyncIterator[None]:
    settings = get_settings()
    logging.basicConfig(level=logging.INFO, format="%(asctime)s %(levelname)s %(name)s %(message)s")
    if not settings.is_production:
        # Development convenience; production schemas come from Alembic migrations.
        async with db.engine().begin() as conn:
            await conn.run_sync(db.Base.metadata.create_all)
    stop = asyncio.Event()
    tasks = [asyncio.create_task(retention_loop(stop)), asyncio.create_task(reconcile_loop(stop))]
    if settings.run_consumer:
        tasks.append(asyncio.create_task(consumer.run(get_redis(), settings.consumer_name, stop)))
    try:
        yield
    finally:
        stop.set()
        for t in tasks:
            t.cancel()
        await asyncio.gather(*tasks, return_exceptions=True)
        await db.dispose()


def create_app() -> FastAPI:
    app = FastAPI(
        title="Sluice control plane",
        version=__version__,
        lifespan=lifespan,
        description="Tenants, API keys, budgets and usage analytics for the Sluice gateway.",
    )
    for r in routers:
        app.include_router(r)
    app.include_router(web_router)

    @app.api_route("/health", methods=["GET", "HEAD"], tags=["health"])
    async def health(response: Response) -> dict[str, str]:
        status = {"database": "ok", "redis": "ok"}
        try:
            async with db.engine().connect() as conn:
                await conn.execute(text("SELECT 1"))
        except Exception:
            status["database"] = "unavailable"
        try:
            await get_redis().ping()
        except Exception:
            status["redis"] = "unavailable"
        if "unavailable" in status.values():
            response.status_code = 503
        return status

    return app


app = create_app()
