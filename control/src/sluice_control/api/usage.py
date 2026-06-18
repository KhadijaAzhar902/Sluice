"""Usage analytics."""

from datetime import UTC, datetime, timedelta
from typing import Annotated, Literal

from fastapi import APIRouter, Query

from sluice_control import usage
from sluice_control.api.deps import Session
from sluice_control.schemas import LatencySummary, UsagePoint, UsageRow
from sluice_control.security import Admin

router = APIRouter(prefix="/api/usage", tags=["usage"], dependencies=[Admin])

Hours = Annotated[int, Query(ge=1, le=24 * 90, description="Look-back window in hours")]


def since(hours: int) -> datetime:
    return datetime.now(UTC) - timedelta(hours=hours)


@router.get("/summary", response_model=list[UsageRow])
async def summary(
    session: Session,
    hours: Hours = 24,
    group_by: Literal["tenant", "key", "route", "model"] = "model",
    tenant_id: str | None = None,
) -> list[dict[str, object]]:
    return await usage.summary(session, since(hours), group_by, tenant_id)


@router.get("/timeseries", response_model=list[UsagePoint])
async def timeseries(
    session: Session, hours: Hours = 24, tenant_id: str | None = None
) -> list[dict[str, object]]:
    return await usage.timeseries(session, since(hours), tenant_id)


@router.get("/latency", response_model=LatencySummary)
async def latency(session: Session, hours: Hours = 24, tenant_id: str | None = None) -> dict[str, int]:
    return await usage.latency(session, since(hours), tenant_id)
