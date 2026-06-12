"""Database models. The gateway reads tenants and api_keys directly (see the Go
package internal/auth), so their columns are part of the contract between the two."""

import uuid
from datetime import UTC, datetime

from sqlalchemy import (
    JSON,
    BigInteger,
    Boolean,
    DateTime,
    ForeignKey,
    Index,
    Integer,
    String,
    UniqueConstraint,
    false,
    func,
)
from sqlalchemy.dialects.postgresql import ARRAY
from sqlalchemy.orm import Mapped, mapped_column, relationship
from sqlalchemy.types import Uuid

from sluice_control.db import Base

# text[] on PostgreSQL (what the gateway queries), JSON elsewhere (SQLite in tests).
StringList = ARRAY(String).with_variant(JSON(), "sqlite")


def utcnow() -> datetime:
    return datetime.now(UTC)


class Tenant(Base):
    __tablename__ = "tenants"

    id: Mapped[uuid.UUID] = mapped_column(Uuid, primary_key=True, default=uuid.uuid4)
    name: Mapped[str] = mapped_column(String(100), unique=True)
    rpm: Mapped[int | None] = mapped_column(Integer)
    tpm: Mapped[int | None] = mapped_column(Integer)
    monthly_budget_micros: Mapped[int | None] = mapped_column(BigInteger)
    redact_pii: Mapped[bool] = mapped_column(Boolean, default=False, server_default=false())
    disabled: Mapped[bool] = mapped_column(Boolean, default=False, server_default=false())
    created_at: Mapped[datetime] = mapped_column(
        DateTime(timezone=True), default=utcnow, server_default=func.now()
    )

    keys: Mapped[list["ApiKey"]] = relationship(back_populates="tenant", cascade="all, delete-orphan")


class ApiKey(Base):
    __tablename__ = "api_keys"

    id: Mapped[uuid.UUID] = mapped_column(Uuid, primary_key=True, default=uuid.uuid4)
    tenant_id: Mapped[uuid.UUID] = mapped_column(ForeignKey("tenants.id", ondelete="CASCADE"), index=True)
    name: Mapped[str] = mapped_column(String(100))
    prefix: Mapped[str] = mapped_column(String(20))
    key_hash: Mapped[str] = mapped_column(String(64), unique=True)
    rpm: Mapped[int | None] = mapped_column(Integer)
    tpm: Mapped[int | None] = mapped_column(Integer)
    allowed_models: Mapped[list[str] | None] = mapped_column(StringList)
    revoked_at: Mapped[datetime | None] = mapped_column(DateTime(timezone=True))
    created_at: Mapped[datetime] = mapped_column(
        DateTime(timezone=True), default=utcnow, server_default=func.now()
    )

    tenant: Mapped[Tenant] = relationship(back_populates="keys")

    @property
    def active(self) -> bool:
        return self.revoked_at is None


class UsageHourly(Base):
    """Usage rolled up per hour, tenant, key, route and upstream model."""

    __tablename__ = "usage_hourly"
    __table_args__ = (
        UniqueConstraint("hour", "tenant_id", "key_id", "route", "model", name="uq_usage_hourly_bucket"),
    )

    id: Mapped[int] = mapped_column(
        BigInteger().with_variant(Integer, "sqlite"), primary_key=True, autoincrement=True
    )
    hour: Mapped[datetime] = mapped_column(DateTime(timezone=True))
    tenant_id: Mapped[str] = mapped_column(String(64))
    key_id: Mapped[str] = mapped_column(String(64))
    route: Mapped[str] = mapped_column(String(100))
    model: Mapped[str] = mapped_column(String(100))
    requests: Mapped[int] = mapped_column(BigInteger, default=0, server_default="0")
    errors: Mapped[int] = mapped_column(BigInteger, default=0, server_default="0")
    cache_hits: Mapped[int] = mapped_column(BigInteger, default=0, server_default="0")
    failovers: Mapped[int] = mapped_column(BigInteger, default=0, server_default="0")
    input_tokens: Mapped[int] = mapped_column(BigInteger, default=0, server_default="0")
    output_tokens: Mapped[int] = mapped_column(BigInteger, default=0, server_default="0")
    cost_micros: Mapped[int] = mapped_column(BigInteger, default=0, server_default="0")
    latency_ms_sum: Mapped[int] = mapped_column(BigInteger, default=0, server_default="0")


class RequestLog(Base):
    """One row per request (metadata only, never prompt text), kept for a limited time."""

    __tablename__ = "request_log"
    __table_args__ = (Index("ix_request_log_tenant_time", "tenant_id", "ts"),)

    request_id: Mapped[str] = mapped_column(String(64), primary_key=True)
    ts: Mapped[datetime] = mapped_column(DateTime(timezone=True), index=True)
    tenant_id: Mapped[str] = mapped_column(String(64))
    key_id: Mapped[str] = mapped_column(String(64))
    route: Mapped[str] = mapped_column(String(100))
    provider: Mapped[str] = mapped_column(String(100), default="", server_default="")
    model: Mapped[str] = mapped_column(String(100), default="", server_default="")
    status: Mapped[int] = mapped_column(Integer)
    error: Mapped[str] = mapped_column(String(500), default="", server_default="")
    stream: Mapped[bool] = mapped_column(Boolean, default=False, server_default=false())
    cache_hit: Mapped[bool] = mapped_column(Boolean, default=False, server_default=false())
    input_tokens: Mapped[int] = mapped_column(Integer, default=0, server_default="0")
    output_tokens: Mapped[int] = mapped_column(Integer, default=0, server_default="0")
    cost_micros: Mapped[int] = mapped_column(BigInteger, default=0, server_default="0")
    latency_ms: Mapped[int] = mapped_column(Integer, default=0, server_default="0")
    ttft_ms: Mapped[int] = mapped_column(Integer, default=0, server_default="0")
    failovers: Mapped[int] = mapped_column(Integer, default=0, server_default="0")
    stop_reason: Mapped[str] = mapped_column(String(20), default="", server_default="")
    redactions: Mapped[int] = mapped_column(Integer, default=0, server_default="0")
