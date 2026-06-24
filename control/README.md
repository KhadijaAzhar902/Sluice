# sluice-control

The control plane of the Sluice LLM gateway: tenants, API keys, budgets, usage analytics, the
dashboard and evaluations. The gateway reads keys from its database and sends usage events
through Redis; this service owns both.

```sh
uv venv --python 3.13
uv pip install -e ".[dev]"
.venv/bin/pytest -q
```

Settings come from `SLUICE_`-prefixed environment variables (see `src/sluice_control/config.py`).
`sluice --help` lists the CLI commands. See the repository's `docs/` for the API and operations.
