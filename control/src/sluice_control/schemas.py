"""Request and response bodies for the admin API."""

import uuid
from datetime import datetime

from pydantic import BaseModel, ConfigDict, Field


class TenantIn(BaseModel):
    name: str = Field(min_length=1, max_length=100, pattern=r"^[a-zA-Z0-9][a-zA-Z0-9_.-]*$")
    rpm: int | None = Field(default=None, ge=1)
    tpm: int | None = Field(default=None, ge=1)
    monthly_budget_usd: float | None = Field(default=None, ge=0)
    redact_pii: bool = False


class TenantUpdate(BaseModel):
    rpm: int | None = Field(default=None, ge=1)
    tpm: int | None = Field(default=None, ge=1)
    monthly_budget_usd: float | None = Field(default=None, ge=0)
    redact_pii: bool | None = None
    disabled: bool | None = None


class TenantOut(BaseModel):
    model_config = ConfigDict(from_attributes=True)

    id: uuid.UUID
    name: str
    rpm: int | None
    tpm: int | None
    monthly_budget_usd: float | None
    redact_pii: bool
    disabled: bool
    created_at: datetime


class KeyIn(BaseModel):
    name: str = Field(min_length=1, max_length=100)
    rpm: int | None = Field(default=None, ge=1)
    tpm: int | None = Field(default=None, ge=1)
    allowed_models: list[str] | None = None


class KeyOut(BaseModel):
    model_config = ConfigDict(from_attributes=True)

    id: uuid.UUID
    tenant_id: uuid.UUID
    name: str
    prefix: str
    rpm: int | None
    tpm: int | None
    allowed_models: list[str] | None
    active: bool
    revoked_at: datetime | None
    created_at: datetime


class KeyCreated(KeyOut):
    key: str = Field(description="The full key. It is shown only once.")


class UsageRow(BaseModel):
    group: str
    requests: int
    errors: int
    cache_hits: int
    failovers: int
    input_tokens: int
    output_tokens: int
    cost_usd: float
    avg_latency_ms: float


class UsagePoint(BaseModel):
    hour: datetime
    requests: int
    errors: int
    cost_usd: float


class LatencySummary(BaseModel):
    requests: int
    p50_ms: int
    p95_ms: int
    p99_ms: int
    p95_ttft_ms: int
