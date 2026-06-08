import hashlib

from sluice_control import keys as keygen
from tests.conftest import ADMIN


async def test_admin_token_required(client):
    assert (await client.get("/api/tenants")).status_code == 401
    assert (await client.get("/api/tenants", headers={"Authorization": "Bearer wrong"})).status_code == 401
    assert (await client.get("/api/tenants", headers=ADMIN)).status_code == 200


async def test_tenant_lifecycle(client):
    r = await client.post(
        "/api/tenants", json={"name": "acme", "monthly_budget_usd": 12.5, "redact_pii": True}, headers=ADMIN
    )
    assert r.status_code == 201, r.text
    t = r.json()
    assert t["monthly_budget_usd"] == 12.5 and t["redact_pii"] is True
    dup = await client.post("/api/tenants", json={"name": "acme"}, headers=ADMIN)
    assert dup.status_code == 409
    bad = await client.post("/api/tenants", json={"name": "no spaces"}, headers=ADMIN)
    assert bad.status_code == 422
    r = await client.patch(
        f"/api/tenants/{t['id']}", json={"disabled": True, "monthly_budget_usd": None}, headers=ADMIN
    )
    assert r.json()["disabled"] is True and r.json()["monthly_budget_usd"] is None
    assert (await client.delete(f"/api/tenants/{t['id']}", headers=ADMIN)).status_code == 204
    assert (await client.get(f"/api/tenants/{t['id']}", headers=ADMIN)).status_code == 404


def test_key_format_matches_the_gateway():
    # The Go gateway hashes keys with SHA-256 hex (auth.Hash); both sides must agree.
    assert keygen.hash_key("sk-sluice-dev") == hashlib.sha256(b"sk-sluice-dev").hexdigest()
    assert len({keygen.generate() for _ in range(100)}) == 100


async def test_health(client):
    r = await client.get("/health")
    assert r.status_code == 200 and r.json() == {"database": "ok"}
    assert (await client.head("/health")).status_code == 200
