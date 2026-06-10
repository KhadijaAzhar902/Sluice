"""API keys. The full key is returned once at creation; only its hash is stored."""

import uuid
from datetime import UTC, datetime

from fastapi import APIRouter, HTTPException, status
from sqlalchemy import select

from sluice_control import keys as keygen
from sluice_control import redis_client
from sluice_control.api.deps import Session, tenant_or_404
from sluice_control.models import ApiKey
from sluice_control.schemas import KeyCreated, KeyIn, KeyOut
from sluice_control.security import Admin

router = APIRouter(tags=["keys"], dependencies=[Admin])


@router.get("/api/tenants/{tenant_id}/keys", response_model=list[KeyOut])
async def list_keys(tenant_id: uuid.UUID, session: Session) -> list[ApiKey]:
    await tenant_or_404(session, tenant_id)
    rows = await session.scalars(
        select(ApiKey).where(ApiKey.tenant_id == tenant_id).order_by(ApiKey.created_at)
    )
    return list(rows)


@router.post("/api/tenants/{tenant_id}/keys", response_model=KeyCreated, status_code=status.HTTP_201_CREATED)
async def create_key(tenant_id: uuid.UUID, body: KeyIn, session: Session) -> KeyCreated:
    await tenant_or_404(session, tenant_id)
    raw = keygen.generate()
    key = ApiKey(
        tenant_id=tenant_id,
        name=body.name,
        prefix=keygen.display_prefix(raw),
        key_hash=keygen.hash_key(raw),
        rpm=body.rpm,
        tpm=body.tpm,
        allowed_models=body.allowed_models,
    )
    session.add(key)
    await session.commit()
    return KeyCreated(**KeyOut.model_validate(key).model_dump(), key=raw)


@router.post("/api/keys/{key_id}/revoke", response_model=KeyOut)
async def revoke_key(key_id: uuid.UUID, session: Session) -> ApiKey:
    key = await session.get(ApiKey, key_id)
    if key is None:
        raise HTTPException(status.HTTP_404_NOT_FOUND, "key not found")
    if key.revoked_at is None:
        key.revoked_at = datetime.now(UTC)
        await session.commit()
    # Gateways drop the key from their cache at once instead of after the TTL.
    await redis_client.invalidate(key.key_hash)
    return key
