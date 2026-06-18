"""Admin API routers."""

from sluice_control.api import keys, tenants, usage

routers = [tenants.router, keys.router, usage.router]
