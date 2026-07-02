import json

from sluice_control import db, usage
from tests.test_usage import event


async def test_dashboard_requires_sign_in(client):
    r = await client.get("/")
    assert r.status_code == 303 and r.headers["location"] == "/login"
    bad = await client.post("/login", data={"token": "nope"})
    assert bad.status_code == 401


async def test_dashboard_flow(client):
    r = await client.post("/login", data={"token": "test-token"})
    assert r.status_code == 303
    client.cookies.set("sluice_admin", r.cookies["sluice_admin"])
    async with db.sessions()() as s:
        await usage.ingest(s, [usage.Event.parse(json.dumps(event(i))) for i in range(3)])
    page = await client.get("/")
    assert page.status_code == 200 and "claude-opus-5-5" in page.text and "Requests per hour" in page.text

    r = await client.post("/tenants", data={"name": "acme", "budget": "5", "redact": "1"})
    assert r.status_code == 303
    tenant_url = r.headers["location"]
    page = await client.get(tenant_url)
    assert "acme" in page.text and "$5.00" in page.text

    frag = await client.post(f"{tenant_url}/keys", data={"name": "web"})
    assert "shown only now" in frag.text and "sk-sluice-" in frag.text
    assert (await client.post("/tenants", data={"name": "acme"})).headers["location"] == "/tenants"


async def test_forms_need_admin(client):
    assert (await client.post("/tenants", data={"name": "x"})).status_code == 401
