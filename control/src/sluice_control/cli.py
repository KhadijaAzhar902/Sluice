"""`sluice` command line: manage tenants and keys through the admin API, read usage,
and run model evaluations through the gateway."""

import asyncio
import os
from pathlib import Path
from typing import Annotated, Any

import httpx
import typer

from sluice_control import evals

app = typer.Typer(help="Sluice control plane CLI.", no_args_is_help=True)
tenants = typer.Typer(help="Tenants.", no_args_is_help=True)
keys = typer.Typer(help="API keys.", no_args_is_help=True)
app.add_typer(tenants, name="tenants")
app.add_typer(keys, name="keys")

ControlURL = Annotated[str, typer.Option(envvar="SLUICE_CONTROL_URL", help="Control plane URL")]
Token = Annotated[str, typer.Option(envvar="SLUICE_ADMIN_TOKEN", help="Admin token")]


def api(url: str, token: str) -> httpx.Client:
    return httpx.Client(base_url=url, headers={"Authorization": f"Bearer {token}"}, timeout=30)


def check(resp: httpx.Response) -> Any:
    if resp.status_code >= 400:
        try:
            detail = resp.json().get("detail", resp.text)
        except ValueError:
            detail = resp.text
        typer.secho(f"Error {resp.status_code}: {detail}", fg="red", err=True)
        raise typer.Exit(1)
    return resp.json() if resp.content else None


def tenant_id(c: httpx.Client, name_or_id: str) -> str:
    for t in check(c.get("/api/tenants")):
        if name_or_id in (t["name"], t["id"]):
            return str(t["id"])
    typer.secho(f"No tenant {name_or_id!r}", fg="red", err=True)
    raise typer.Exit(1)


@tenants.command("list")
def tenants_list(url: ControlURL = "http://localhost:8000", token: Token = "") -> None:
    with api(url, token) as c:
        for t in check(c.get("/api/tenants")):
            budget = "none" if t["monthly_budget_usd"] is None else f"${t['monthly_budget_usd']:,.2f}"
            state = "disabled" if t["disabled"] else "active"
            typer.echo(
                f"{t['name']:<24} budget {budget:<12} pii {'masked' if t['redact_pii'] else '-':<7} {state}"
            )


@tenants.command("create")
def tenants_create(
    name: str,
    budget: Annotated[float | None, typer.Option(help="Monthly budget in USD")] = None,
    rpm: Annotated[int | None, typer.Option(help="Default requests per minute for its keys")] = None,
    redact_pii: Annotated[bool, typer.Option(help="Mask personal data before it reaches a model")] = False,
    url: ControlURL = "http://localhost:8000",
    token: Token = "",
) -> None:
    with api(url, token) as c:
        t = check(
            c.post(
                "/api/tenants",
                json={"name": name, "monthly_budget_usd": budget, "rpm": rpm, "redact_pii": redact_pii},
            )
        )
    typer.echo(f"Created tenant {t['name']} ({t['id']})")


@keys.command("create")
def keys_create(
    tenant: str,
    name: str,
    model: Annotated[
        list[str] | None, typer.Option(help="Allowed model alias (repeatable); default all")
    ] = None,
    url: ControlURL = "http://localhost:8000",
    token: Token = "",
) -> None:
    with api(url, token) as c:
        k = check(
            c.post(f"/api/tenants/{tenant_id(c, tenant)}/keys", json={"name": name, "allowed_models": model})
        )
    typer.echo(k["key"])
    typer.secho("This key is shown only once.", fg="yellow", err=True)


@keys.command("list")
def keys_list(tenant: str, url: ControlURL = "http://localhost:8000", token: Token = "") -> None:
    with api(url, token) as c:
        for k in check(c.get(f"/api/tenants/{tenant_id(c, tenant)}/keys")):
            typer.echo(f"{k['id']}  {k['prefix']}…  {k['name']:<24} {'active' if k['active'] else 'revoked'}")


@keys.command("revoke")
def keys_revoke(key_id: str, url: ControlURL = "http://localhost:8000", token: Token = "") -> None:
    with api(url, token) as c:
        check(c.post(f"/api/keys/{key_id}/revoke"))
    typer.echo("Revoked. Gateways stop accepting it immediately.")


@app.command()
def usage(
    hours: int = 24,
    by: Annotated[str, typer.Option(help="tenant, key, route or model")] = "model",
    url: ControlURL = "http://localhost:8000",
    token: Token = "",
) -> None:
    """Requests, tokens and spend over the last N hours."""
    with api(url, token) as c:
        rows = check(c.get("/api/usage/summary", params={"hours": hours, "group_by": by}))
        lat = check(c.get("/api/usage/latency", params={"hours": hours}))
    typer.echo(f"{by:<28}{'requests':>10}{'errors':>8}{'tokens in':>12}{'tokens out':>12}{'spend':>12}")
    for r in rows:
        typer.echo(
            f"{r['group'][:27]:<28}{r['requests']:>10,}{r['errors']:>8}{r['input_tokens']:>12,}"
            f"{r['output_tokens']:>12,}{'$' + format(r['cost_usd'], ',.4f'):>12}"
        )
    typer.echo(f"\nlatency p50 {lat['p50_ms']} ms, p95 {lat['p95_ms']} ms, p99 {lat['p99_ms']} ms")


@app.command("eval")
def eval_cmd(
    dataset: Annotated[Path, typer.Argument(exists=True, dir_okay=False, help="JSON Lines prompt set")],
    model: Annotated[list[str], typer.Option(help="Model alias to compare (give two or more)")],
    judge: Annotated[str, typer.Option(help="Model alias that judges the answers")],
    gateway: Annotated[str, typer.Option(envvar="SLUICE_GATEWAY_URL")] = "http://localhost:8080",
    key: Annotated[str, typer.Option(envvar="SLUICE_API_KEY", help="Gateway API key")] = "",
    out: Path = Path("eval-results"),
    concurrency: int = 8,
    seed: int = 0,
) -> None:
    """Compare model aliases on a prompt set, with a model as the judge."""
    items = evals.load_dataset(dataset)
    if len(model) < 2:
        typer.secho("Give at least two --model options.", fg="red", err=True)
        raise typer.Exit(2)

    async def go() -> evals.Report:
        async with httpx.AsyncClient(
            base_url=gateway, headers={"Authorization": f"Bearer {key}"}, timeout=300
        ) as c:
            return await evals.run(c, items, model, judge, concurrency, seed)

    report = asyncio.run(go())
    md, jl = evals.write_results(report, out)
    typer.echo(report.markdown())
    typer.echo(f"Wrote {md} and {jl}")


def main() -> None:  # pragma: no cover
    os.environ.setdefault("PYTHONUTF8", "1")
    app()
