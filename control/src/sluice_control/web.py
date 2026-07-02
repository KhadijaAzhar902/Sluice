"""Server-rendered admin dashboard (Jinja2 + HTMX). Sign-in uses the admin token."""

import uuid
from datetime import UTC, datetime, timedelta
from pathlib import Path
from typing import Annotated, Any

from fastapi import APIRouter, Depends, Form, HTTPException, Request
from fastapi.responses import HTMLResponse, RedirectResponse, Response
from fastapi.templating import Jinja2Templates
from sqlalchemy import select
from sqlalchemy.exc import IntegrityError

from sluice_control import keys as keygen
from sluice_control import redis_client, usage
from sluice_control.api.deps import Session, tenant_or_404
from sluice_control.config import Settings, get_settings
from sluice_control.models import ApiKey, Tenant
from sluice_control.security import COOKIE, require_admin, session_value, token_matches

templates = Jinja2Templates(directory=Path(__file__).parent / "web_templates")
router = APIRouter(include_in_schema=False)


def money(v: float) -> str:
    return f"${v:,.4f}" if v < 1 else f"${v:,.2f}"


templates.env.filters["money"] = money


def logged_in(request: Request, settings: Settings) -> bool:
    try:
        require_admin(request, None, settings)
        return True
    except HTTPException:
        return False


def bars(points: list[dict[str, Any]], hours: int) -> list[dict[str, Any]]:
    """Hourly request counts as bar geometry for an inline SVG chart."""
    now = datetime.now(UTC).replace(minute=0, second=0, microsecond=0)
    by_hour = {p["hour"]: p for p in points}
    slots = [now - timedelta(hours=hours - 1 - i) for i in range(hours)]
    peak = max([by_hour.get(h, {}).get("requests", 0) for h in slots] + [1])
    out = []
    for i, h in enumerate(slots):
        p = by_hour.get(h, {"requests": 0, "errors": 0})
        height = 100 * p["requests"] / peak
        out.append({"x": i * (100 / hours), "w": 100 / hours * 0.8, "h": height, "hour": h, **p})
    return out


@router.get("/", response_class=HTMLResponse)
async def overview(
    request: Request, session: Session, settings: Annotated[Settings, Depends(get_settings)]
) -> Response:
    if not logged_in(request, settings):
        return RedirectResponse("/login", status_code=303)
    since = datetime.now(UTC) - timedelta(hours=24)
    by_model = await usage.summary(session, since, "model")
    by_tenant = await usage.summary(session, since, "tenant")
    names = {str(t.id): t.name for t in await session.scalars(select(Tenant))}
    for row in by_tenant:
        row["group"] = names.get(row["group"], row["group"])
    totals = {
        "requests": sum(r["requests"] for r in by_model),
        "errors": sum(r["errors"] for r in by_model),
        "cost": sum(r["cost_usd"] for r in by_model),
        "cache_hits": sum(r["cache_hits"] for r in by_model),
    }
    lat = await usage.latency(session, since)
    chart = bars(await usage.timeseries(session, since), 24)
    return templates.TemplateResponse(
        request,
        "overview.html",
        {"by_model": by_model, "by_tenant": by_tenant, "totals": totals, "latency": lat, "chart": chart},
    )


@router.get("/login", response_class=HTMLResponse)
async def login_form(request: Request) -> Response:
    return templates.TemplateResponse(request, "login.html", {"error": None})


@router.post("/login", response_model=None)
async def login(
    request: Request, token: Annotated[str, Form()], settings: Annotated[Settings, Depends(get_settings)]
) -> Response:
    if not token_matches(token, settings):
        return templates.TemplateResponse(request, "login.html", {"error": "Wrong token."}, status_code=401)
    resp = RedirectResponse("/", status_code=303)
    resp.set_cookie(
        COOKIE, session_value(settings), httponly=True, samesite="strict", secure=settings.is_production
    )
    return resp


@router.post("/logout")
async def logout() -> Response:
    resp = RedirectResponse("/login", status_code=303)
    resp.delete_cookie(COOKIE)
    return resp


@router.get("/tenants", response_class=HTMLResponse)
async def tenants_page(
    request: Request, session: Session, settings: Annotated[Settings, Depends(get_settings)]
) -> Response:
    if not logged_in(request, settings):
        return RedirectResponse("/login", status_code=303)
    tenants = list(await session.scalars(select(Tenant).order_by(Tenant.name)))
    spend = {t.id: await usage.month_spend(session, str(t.id)) for t in tenants}
    return templates.TemplateResponse(request, "tenants.html", {"tenants": tenants, "spend": spend})


@router.post("/tenants", dependencies=[Depends(require_admin)])
async def create_tenant_form(
    session: Session,
    name: Annotated[str, Form()],
    budget: Annotated[str, Form()] = "",
    redact: Annotated[str, Form()] = "",
) -> Response:
    t = Tenant(name=name.strip(), redact_pii=bool(redact))
    if budget.strip():
        t.monthly_budget_micros = round(float(budget) * 1_000_000)
    session.add(t)
    try:
        await session.commit()
    except IntegrityError:
        await session.rollback()
        return RedirectResponse("/tenants", status_code=303)  # name already taken
    return RedirectResponse(f"/tenants/{t.id}", status_code=303)


@router.get("/tenants/{tenant_id}", response_class=HTMLResponse)
async def tenant_page(
    tenant_id: uuid.UUID,
    request: Request,
    session: Session,
    settings: Annotated[Settings, Depends(get_settings)],
) -> Response:
    if not logged_in(request, settings):
        return RedirectResponse("/login", status_code=303)
    t = await tenant_or_404(session, tenant_id)
    keys = list(
        await session.scalars(select(ApiKey).where(ApiKey.tenant_id == t.id).order_by(ApiKey.created_at))
    )
    since = datetime.now(UTC) - timedelta(days=30)
    by_route = await usage.summary(session, since, "route", str(t.id))
    spent = await usage.month_spend(session, str(t.id))
    return templates.TemplateResponse(
        request, "tenant.html", {"t": t, "keys": keys, "by_route": by_route, "spent": spent, "new_key": None}
    )


@router.post("/tenants/{tenant_id}/keys", response_class=HTMLResponse, dependencies=[Depends(require_admin)])
async def create_key_form(
    tenant_id: uuid.UUID, request: Request, session: Session, name: Annotated[str, Form()]
) -> Response:
    t = await tenant_or_404(session, tenant_id)
    raw = keygen.generate()
    session.add(
        ApiKey(
            tenant_id=t.id,
            name=name.strip() or "key",
            prefix=keygen.display_prefix(raw),
            key_hash=keygen.hash_key(raw),
        )
    )
    await session.commit()
    keys = list(
        await session.scalars(select(ApiKey).where(ApiKey.tenant_id == t.id).order_by(ApiKey.created_at))
    )
    return templates.TemplateResponse(request, "_keys.html", {"t": t, "keys": keys, "new_key": raw})


@router.post("/keys/{key_id}/revoke", response_class=HTMLResponse, dependencies=[Depends(require_admin)])
async def revoke_key_form(key_id: uuid.UUID, request: Request, session: Session) -> Response:
    key = await session.get(ApiKey, key_id)
    if key is None:
        raise HTTPException(404, "key not found")
    if key.revoked_at is None:
        key.revoked_at = datetime.now(UTC)
        await session.commit()
    await redis_client.invalidate(key.key_hash)
    t = await tenant_or_404(session, key.tenant_id)
    keys = list(
        await session.scalars(select(ApiKey).where(ApiKey.tenant_id == t.id).order_by(ApiKey.created_at))
    )
    return templates.TemplateResponse(request, "_keys.html", {"t": t, "keys": keys, "new_key": None})
