import hashlib

from sluice_control import keys as keygen
from tests.conftest import ADMIN


async def test_admin_token_required(client):
    assert (await client.get("/api/tenants")).status_code == 401
    assert (await client.get("/api/tenants", headers={"Authorization": "Bearer wrong"})).status_code == 401
    assert (await client.get("/api/tenants", headers=ADMIN)).status_code == 200


async def test_tenant_lifecycle(client, redis):
    pubsub = redis.pubsub()
    await pubsub.subscribe("sluice:keys:invalidate")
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
    msgs = [m async for m in _drain(pubsub)]
    assert "*" in msgs, "tenant changes must invalidate gateway caches"
    assert (await client.delete(f"/api/tenants/{t['id']}", headers=ADMIN)).status_code == 204
    assert (await client.get(f"/api/tenants/{t['id']}", headers=ADMIN)).status_code == 404


async def _drain(pubsub):
    # get_message returns None for the subscribe confirmation too, so poll a few times.
    for _ in range(10):
        m = await pubsub.get_message(ignore_subscribe_messages=True, timeout=0.05)
        if m is not None:
            yield m["data"]


async def test_keys_are_shown_once_and_stored_hashed(client, redis):
    t = (await client.post("/api/tenants", json={"name": "acme"}, headers=ADMIN)).json()
    r = await client.post(
        f"/api/tenants/{t['id']}/keys", json={"name": "backend", "allowed_models": ["smart"]}, headers=ADMIN
    )
    assert r.status_code == 201
    created = r.json()
    raw = created["key"]
    assert raw.startswith("sk-sluice-") and len(raw) == len("sk-sluice-") + 32
    assert created["prefix"] == raw[:16] and created["allowed_models"] == ["smart"]
    listed = (await client.get(f"/api/tenants/{t['id']}/keys", headers=ADMIN)).json()
    assert "key" not in listed[0] and listed[0]["active"] is True

    pubsub = redis.pubsub()
    await pubsub.subscribe("sluice:keys:invalidate")
    r = await client.post(f"/api/keys/{created['id']}/revoke", headers=ADMIN)
    assert r.json()["active"] is False
    assert hashlib.sha256(raw.encode()).hexdigest() in [m async for m in _drain(pubsub)]


def test_key_format_matches_the_gateway():
    # The Go gateway hashes keys with SHA-256 hex (auth.Hash); both sides must agree.
    assert keygen.hash_key("sk-sluice-dev") == hashlib.sha256(b"sk-sluice-dev").hexdigest()
    assert len({keygen.generate() for _ in range(100)}) == 100


async def test_health(client):
    r = await client.get("/health")
    assert r.status_code == 200 and r.json() == {"database": "ok", "redis": "ok"}
    assert (await client.head("/health")).status_code == 200
