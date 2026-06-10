"""Admin API routers."""

from sluice_control.api import keys, tenants

routers = [tenants.router, keys.router]
