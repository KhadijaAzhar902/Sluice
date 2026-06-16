import os
from collections.abc import AsyncIterator

import fakeredis
import httpx
import pytest

os.environ["SLUICE_ADMIN_TOKEN"] = "test-token"
os.environ["SLUICE_RUN_CONSUMER"] = "false"

import sluice_control.models  # noqa: F401  (registers the tables on db.Base)
from sluice_control import db, redis_client
from sluice_control.config import get_settings

ADMIN = {"Authorization": "Bearer test-token"}


@pytest.fixture(autouse=True)
async def database(tmp_path, monkeypatch) -> AsyncIterator[None]:
    monkeypatch.setenv("SLUICE_DATABASE_URL", f"sqlite+aiosqlite:///{tmp_path / 'test.db'}")
    get_settings.cache_clear()
    await db.dispose()
    async with db.engine().begin() as conn:
        await conn.run_sync(db.Base.metadata.create_all)
    yield
    await db.dispose()
    get_settings.cache_clear()


@pytest.fixture(autouse=True)
def redis() -> fakeredis.FakeAsyncRedis:
    client = fakeredis.FakeAsyncRedis(decode_responses=True)
    redis_client.set_redis(client)
    yield client
    redis_client.set_redis(None)


@pytest.fixture
async def client() -> AsyncIterator[httpx.AsyncClient]:
    from sluice_control.main import create_app

    app = create_app()
    async with httpx.AsyncClient(transport=httpx.ASGITransport(app=app), base_url="http://test") as c:
        yield c
