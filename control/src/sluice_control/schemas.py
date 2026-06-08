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
