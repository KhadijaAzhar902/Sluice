from collections.abc import AsyncIterator

import pytest

import sluice_control.models  # noqa: F401  (registers the tables on db.Base)
from sluice_control import db
from sluice_control.config import get_settings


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
