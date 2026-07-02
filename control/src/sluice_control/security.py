"""Admin authentication: a bearer token for the API, a signed cookie for the dashboard."""

import hashlib
import hmac
from typing import Annotated

from fastapi import Depends, HTTPException, Request, status
from fastapi.security import HTTPAuthorizationCredentials, HTTPBearer

from sluice_control.config import Settings, get_settings

bearer = HTTPBearer(auto_error=False)
COOKIE = "sluice_admin"


def token_matches(given: str, settings: Settings) -> bool:
    return hmac.compare_digest(given.encode(), settings.admin_token.get_secret_value().encode())


def session_value(settings: Settings) -> str:
    """Cookie value derived from the admin token, so rotating the token logs everyone out."""
    secret = settings.admin_token.get_secret_value().encode()
    return hmac.new(secret, b"dashboard-session", hashlib.sha256).hexdigest()


def require_admin(
    request: Request,
    creds: Annotated[HTTPAuthorizationCredentials | None, Depends(bearer)],
    settings: Annotated[Settings, Depends(get_settings)],
) -> None:
    if creds is not None and token_matches(creds.credentials, settings):
        return
    cookie = request.cookies.get(COOKIE)
    if cookie and hmac.compare_digest(cookie, session_value(settings)):
        return
    raise HTTPException(
        status.HTTP_401_UNAUTHORIZED, "admin token required", headers={"WWW-Authenticate": "Bearer"}
    )


Admin = Depends(require_admin)
