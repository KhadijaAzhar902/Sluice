"""End-to-end check of a running stack (docker compose up): the control plane creates a
tenant and key, the gateway serves requests through the mock upstream, usage reaches
the control plane through Redis, and revoking the key locks it out immediately.

    python scripts/e2e.py [--gateway http://localhost:8080] [--control http://localhost:8000]

Needs only httpx. Exits non-zero on the first failed check.
"""

import argparse
import json
import os
import sys
import time
import uuid

import httpx


def check(cond: bool, what: str) -> None:
    print(("ok   " if cond else "FAIL ") + what)
    if not cond:
        sys.exit(1)


def wait_ready(url: str, path: str, timeout: float = 90) -> None:
    deadline = time.time() + timeout
    while time.time() < deadline:
        try:
            if httpx.get(url + path, timeout=2).status_code == 200:
                return
        except httpx.HTTPError:
            pass
        time.sleep(1)
    check(False, f"{url}{path} became ready")


def main() -> None:
    ap = argparse.ArgumentParser()
    ap.add_argument("--gateway", default="http://localhost:8080")
    ap.add_argument("--control", default="http://localhost:8000")
    ap.add_argument("--token", default=os.environ.get("SLUICE_ADMIN_TOKEN", "change-me"))
    a = ap.parse_args()
    wait_ready(a.control, "/health")
    wait_ready(a.gateway, "/readyz")

    admin = httpx.Client(base_url=a.control, headers={"Authorization": f"Bearer {a.token}"}, timeout=10)
    name = f"e2e-{uuid.uuid4().hex[:8]}"
    t = admin.post("/api/tenants", json={"name": name, "redact_pii": True, "monthly_budget_usd": 50}).json()
    check("id" in t, f"tenant {name} created")
    k = admin.post(f"/api/tenants/{t['id']}/keys", json={"name": "e2e", "allowed_models": ["mock", "mock-cached"]}).json()
    key = k["key"]
    check(key.startswith("sk-sluice-"), "key created")

    gw = httpx.Client(base_url=a.gateway, headers={"Authorization": f"Bearer {key}"}, timeout=30)
    body = {"model": "mock", "messages": [{"role": "user", "content": "[[echo]] write to ann@example.org"}]}
    r = gw.post("/v1/chat/completions", json=body)
    check(r.status_code == 200, f"chat completion through the gateway ({r.status_code})")
    text = r.json()["choices"][0]["message"]["content"]
    check("ann@example.org" in text, "PII was restored in the answer")
    check(int(r.headers.get("X-Sluice-Cost-Micros", "0")) > 0, "cost header present")

    with gw.stream("POST", "/v1/chat/completions", json={**body, "stream": True}) as s:
        lines = [ln for ln in s.iter_lines() if ln.startswith("data: ")]
    check(lines[-1] == "data: [DONE]" and len(lines) > 3, f"streamed {len(lines)} chunks")

    first = gw.post("/v1/chat/completions", json={**body, "model": "mock-cached"})
    second = gw.post("/v1/chat/completions", json={**body, "model": "mock-cached"})
    check(first.headers["X-Sluice-Cache"] == "miss" and second.headers["X-Sluice-Cache"] == "hit", "response cache")
    check(gw.post("/v1/chat/completions", json={**body, "model": "smart"}).status_code == 403, "model allow-list")

    deadline = time.time() + 30
    rows: list[dict[str, object]] = []
    while time.time() < deadline:
        rows = admin.get("/api/usage/summary", params={"hours": 1, "group_by": "tenant", "tenant_id": t["id"]}).json()
        if rows and rows[0]["requests"] >= 4:
            break
        time.sleep(1)
    check(bool(rows) and rows[0]["requests"] >= 4, f"usage reached the control plane: {json.dumps(rows)[:160]}")

    admin.post(f"/api/keys/{k['id']}/revoke")
    time.sleep(0.5)
    check(gw.post("/v1/chat/completions", json=body).status_code == 401, "revoked key rejected immediately")
    admin.delete(f"/api/tenants/{t['id']}")
    print("all end-to-end checks passed")


if __name__ == "__main__":
    main()
