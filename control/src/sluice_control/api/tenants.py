"""Tenants: who pays, their default limits, budget and PII policy."""

import uuid

from fastapi import APIRouter, HTTPException, status
from sqlalchemy import select
from sqlalchemy.exc import IntegrityError

from sluice_control import redis_client
from sluice_control.api.deps import Session, tenant_or_404
from sluice_control.models import Tenant
from sluice_control.schemas import TenantIn, TenantOut, TenantUpdate
from sluice_control.security import Admin

router = APIRouter(prefix="/api/tenants", tags=["tenants"], dependencies=[Admin])


def to_out(t: Tenant) -> TenantOut:
    budget = t.monthly_budget_micros / 1e6 if t.monthly_budget_micros is not None else None
    return TenantOut(
        id=t.id,
        name=t.name,
        rpm=t.rpm,
        tpm=t.tpm,
        monthly_budget_usd=budget,
        redact_pii=t.redact_pii,
        disabled=t.disabled,
        created_at=t.created_at,
    )


def micros(usd: float | None) -> int | None:
    return None if usd is None else round(usd * 1_000_000)


@router.get("", response_model=list[TenantOut])
async def list_tenants(session: Session) -> list[TenantOut]:
    rows = await session.scalars(select(Tenant).order_by(Tenant.name))
    return [to_out(t) for t in rows]


@router.post("", response_model=TenantOut, status_code=status.HTTP_201_CREATED)
async def create_tenant(body: TenantIn, session: Session) -> TenantOut:
    t = Tenant(
        name=body.name,
        rpm=body.rpm,
        tpm=body.tpm,
        monthly_budget_micros=micros(body.monthly_budget_usd),
        redact_pii=body.redact_pii,
    )
    session.add(t)
    try:
        await session.commit()
    except IntegrityError:
        await session.rollback()
        raise HTTPException(status.HTTP_409_CONFLICT, f"tenant {body.name!r} already exists") from None
    return to_out(t)


@router.get("/{tenant_id}", response_model=TenantOut)
async def get_tenant(tenant_id: uuid.UUID, session: Session) -> TenantOut:
    return to_out(await tenant_or_404(session, tenant_id))


@router.patch("/{tenant_id}", response_model=TenantOut)
async def update_tenant(tenant_id: uuid.UUID, body: TenantUpdate, session: Session) -> TenantOut:
    t = await tenant_or_404(session, tenant_id)
    fields = body.model_dump(exclude_unset=True)
    if "monthly_budget_usd" in fields:
        t.monthly_budget_micros = micros(fields.pop("monthly_budget_usd"))
    for name, value in fields.items():
        setattr(t, name, value)
    await session.commit()
    # Limits, budget, PII policy and disabled state are cached by the gateways.
    await redis_client.invalidate()
    return to_out(t)


@router.delete("/{tenant_id}", status_code=status.HTTP_204_NO_CONTENT)
async def delete_tenant(tenant_id: uuid.UUID, session: Session) -> None:
    t = await tenant_or_404(session, tenant_id)
    await session.delete(t)
    await session.commit()
    await redis_client.invalidate()
