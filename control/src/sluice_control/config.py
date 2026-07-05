"""Settings from environment variables (prefix SLUICE_)."""

from functools import lru_cache

from pydantic import Field, SecretStr
from pydantic_settings import BaseSettings, SettingsConfigDict


class Settings(BaseSettings):
    model_config = SettingsConfigDict(env_prefix="SLUICE_", env_file=".env", extra="ignore")

    env: str = "development"
    database_url: str = "sqlite+aiosqlite:///./sluice.db"
    redis_url: str = "redis://localhost:6379/0"
    admin_token: SecretStr = SecretStr("change-me")
    gateway_url: str = "http://localhost:8080"
    usage_retention_days: int = Field(default=30, ge=1)
    consumer_name: str = "control-1"
    run_consumer: bool = True

    @property
    def is_production(self) -> bool:
        return self.env == "production"


@lru_cache
def get_settings() -> Settings:
    return Settings()
