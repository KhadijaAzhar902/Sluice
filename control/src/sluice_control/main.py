"""FastAPI application: admin API and background workers."""

import asyncio
import logging
from collections.abc import AsyncIterator
from contextlib import asynccontextmanager

from fastapi import FastAPI, Response
from sqlalchemy import text

from sluice_control import __version__, consumer, db
from sluice_control.api import routers
from sluice_control.config import get_settings
from sluice_control.redis_client import get_redis


@asynccontextmanager
async def lifespan(app: FastAPI) -> AsyncIterator[None]:
    settings = get_settings()
    logging.basicConfig(level=logging.INFO, format="%(asctime)s %(levelname)s %(name)s %(message)s")
    if not settings.is_production:
        # Development convenience; production schemas come from Alembic migrations.
        async with db.engine().begin() as conn:
            await conn.run_sync(db.Base.metadata.create_all)
    stop = asyncio.Event()
    tasks: list[asyncio.Task[None]] = []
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
