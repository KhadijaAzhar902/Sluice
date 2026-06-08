"""Admin authentication: a bearer token for the API."""

import hmac
from typing import Annotated

from fastapi import Depends, HTTPException, status
from fastapi.security import HTTPAuthorizationCredentials, HTTPBearer

from sluice_control.config import Settings, get_settings

bearer = HTTPBearer(auto_error=False)


def token_matches(given: str, settings: Settings) -> bool:
    return hmac.compare_digest(given.encode(), settings.admin_token.get_secret_value().encode())


def require_admin(
    creds: Annotated[HTTPAuthorizationCredentials | None, Depends(bearer)],
    settings: Annotated[Settings, Depends(get_settings)],
) -> None:
    if creds is not None and token_matches(creds.credentials, settings):
        return
    raise HTTPException(
        status.HTTP_401_UNAUTHORIZED, "admin token required", headers={"WWW-Authenticate": "Bearer"}
    )


Admin = Depends(require_admin)
