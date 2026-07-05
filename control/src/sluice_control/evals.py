"""Compare model aliases on a prompt set, through the gateway.

Each prompt goes to every candidate alias. A judge alias then compares the answers
of the first two candidates pairwise, with the order shuffled per item to cancel the
judge's position bias. The report gives win rates, latency percentiles, refusals,
errors and cost, so a cheaper route can be adopted only when it holds up.

Dataset format (JSON Lines), one object per line:
    {"id": "q1", "prompt": "...", "system": "optional", "criteria": "optional, for the judge"}
"""

import asyncio
import json
import random
import re
import time
from collections.abc import Sequence
from dataclasses import asdict, dataclass, field
from pathlib import Path
from typing import Any

import httpx

JUDGE_SYSTEM = (
    "You compare two answers to the same request and decide which one serves the user better: "
    "correct, complete, clear, and no longer than needed. Judge content, not length or style. "
    'Reply with only a JSON object: {"winner": "A" | "B" | "tie", "reason": "<one sentence>"}.'
)


@dataclass
class Item:
    id: str
    prompt: str
    system: str = ""
    criteria: str = ""


@dataclass
class Answer:
    model: str
    text: str = ""
    latency_ms: int = 0
    input_tokens: int = 0
    output_tokens: int = 0
    cost_micros: int = 0
    finish_reason: str = ""
    error: str = ""

    @property
    def refused(self) -> bool:
        return self.finish_reason == "content_filter"

    @property
    def ok(self) -> bool:
        return not self.error and not self.refused


@dataclass
class Verdict:
    item_id: str
    winner: str  # model alias, "tie", or "" when not judged
    reason: str = ""


@dataclass
class Report:
    models: list[str]
    judge: str
    items: int
    answers: dict[str, list[Answer]] = field(default_factory=dict)
    verdicts: list[Verdict] = field(default_factory=list)

    def stats(self, model: str) -> dict[str, Any]:
        ans = self.answers[model]
        lat = sorted(a.latency_ms for a in ans if a.ok)
        judged = [v for v in self.verdicts if v.winner]
        wins = sum(v.winner == model for v in judged)
        ties = sum(v.winner == "tie" for v in judged)
        return {
            "model": model,
            "ok": sum(a.ok for a in ans),
            "errors": sum(bool(a.error) for a in ans),
            "refusals": sum(a.refused for a in ans),
            "p50_ms": pct(lat, 0.5),
            "p95_ms": pct(lat, 0.95),
            "output_tokens": sum(a.output_tokens for a in ans),
            "cost_usd": sum(a.cost_micros for a in ans) / 1e6,
            "win_rate": (wins + ties / 2) / len(judged) if judged else None,
        }

    def markdown(self) -> str:
        lines = [
            f"# Evaluation: {' vs '.join(self.models)}",
            "",
            f"{self.items} prompts, judged pairwise by `{self.judge}` (order shuffled per item).",
            "",
            "| Model | Win rate | OK | Errors | Refusals | p50 ms | p95 ms | Output tokens | Cost |",
            "|---|---|---|---|---|---|---|---|---|",
        ]
        for m in self.models:
            s = self.stats(m)
            wr = "-" if s["win_rate"] is None else f"{s['win_rate']:.0%}"
            lines.append(
                f"| `{m}` | {wr} | {s['ok']} | {s['errors']} | {s['refusals']} | {s['p50_ms']} | "
                f"{s['p95_ms']} | {s['output_tokens']:,} | ${s['cost_usd']:.4f} |"
            )
        ties = sum(v.winner == "tie" for v in self.verdicts)
        unjudged = sum(not v.winner for v in self.verdicts)
        lines += [
            "",
            f"Ties: {ties}. Not judged (an answer failed or the judge's reply was unusable): {unjudged}.",
        ]
        return "\n".join(lines) + "\n"


def pct(sorted_values: Sequence[int], p: float) -> int:
    if not sorted_values:
        return 0
    return sorted_values[min(len(sorted_values) - 1, round(p * (len(sorted_values) - 1)))]


def load_dataset(path: Path) -> list[Item]:
    items = []
    for n, line in enumerate(path.read_text(encoding="utf-8").splitlines(), 1):
        if not line.strip():
            continue
        d = json.loads(line)
        if "prompt" not in d:
            raise ValueError(f"{path}:{n}: missing 'prompt'")
        items.append(
            Item(
                id=str(d.get("id", n)),
                prompt=d["prompt"],
                system=d.get("system", ""),
                criteria=d.get("criteria", ""),
            )
        )
    return items


async def ask(
    client: httpx.AsyncClient, model: str, prompt: str, system: str = "", max_tokens: int = 1024
) -> Answer:
    messages = ([{"role": "system", "content": system}] if system else []) + [
        {"role": "user", "content": prompt}
    ]
    start = time.perf_counter()
    try:
        resp = await client.post(
            "/v1/chat/completions",
            json={"model": model, "messages": messages, "max_tokens": max_tokens},
            headers={"X-Sluice-Cache": "off"},
        )
    except httpx.HTTPError as e:
        return Answer(model=model, error=f"{type(e).__name__}: {e}")
    latency = round((time.perf_counter() - start) * 1000)
    if resp.status_code != 200:
        try:
            msg = resp.json()["error"]["message"]
        except (ValueError, KeyError, TypeError):
            msg = resp.text[:200]
        return Answer(model=model, latency_ms=latency, error=f"HTTP {resp.status_code}: {msg}")
    body = resp.json()
    choice = body["choices"][0]
    return Answer(
        model=model,
        text=choice["message"]["content"] or "",
        latency_ms=latency,
        input_tokens=body["usage"]["prompt_tokens"],
        output_tokens=body["usage"]["completion_tokens"],
        cost_micros=int(resp.headers.get("X-Sluice-Cost-Micros", "0") or 0),
        finish_reason=choice["finish_reason"],
    )


_JSON_RE = re.compile(r"\{.*\}", re.DOTALL)


def parse_verdict(text: str) -> tuple[str, str] | None:
    """Extract ("A"|"B"|"tie", reason) from the judge's reply, tolerating prose around it."""
    m = _JSON_RE.search(text)
    if not m:
        return None
    try:
        d = json.loads(m.group(0))
    except json.JSONDecodeError:
        return None
    winner = str(d.get("winner", "")).strip()
    if winner.lower() == "tie":
        winner = "tie"
    if winner not in {"A", "B", "tie"}:
        return None
    return winner, str(d.get("reason", ""))


async def judge_pair(
    client: httpx.AsyncClient, judge: str, item: Item, first: Answer, second: Answer, rng: random.Random
) -> Verdict:
    if not (first.ok and second.ok):
        return Verdict(item.id, "")
    swap = rng.random() < 0.5
    a, b = (second, first) if swap else (first, second)
    prompt = f"Request:\n{item.prompt}\n\n"
    if item.criteria:
        prompt += f"What a good answer needs: {item.criteria}\n\n"
    prompt += f"Answer A:\n{a.text}\n\nAnswer B:\n{b.text}"
    reply = await ask(client, judge, prompt, JUDGE_SYSTEM, max_tokens=300)
    parsed = parse_verdict(reply.text) if reply.ok else None
    if parsed is None:
        return Verdict(item.id, "", reply.error or "unusable judge reply")
    winner, reason = parsed
    if winner == "tie":
        return Verdict(item.id, "tie", reason)
    return Verdict(item.id, (a if winner == "A" else b).model, reason)


async def run(
    client: httpx.AsyncClient,
    items: list[Item],
    models: list[str],
    judge: str,
    concurrency: int = 8,
    seed: int = 0,
) -> Report:
    if len(models) < 2:
        raise ValueError("compare at least two models")
    sem = asyncio.Semaphore(concurrency)
    rng = random.Random(seed)

    async def bounded(coro: Any) -> Any:
        async with sem:
            return await coro

    report = Report(models=models, judge=judge, items=len(items))
    for m in models:
        report.answers[m] = list(
            await asyncio.gather(*(bounded(ask(client, m, it.prompt, it.system)) for it in items))
        )
    first, second = report.answers[models[0]], report.answers[models[1]]
    rngs = [random.Random(rng.random()) for _ in items]
    report.verdicts = list(
        await asyncio.gather(
            *(
                bounded(judge_pair(client, judge, it, first[i], second[i], rngs[i]))
                for i, it in enumerate(items)
            )
        )
    )
    return report


def write_results(report: Report, out_dir: Path) -> tuple[Path, Path]:
    out_dir.mkdir(parents=True, exist_ok=True)
    md = out_dir / "report.md"
    md.write_text(report.markdown(), encoding="utf-8")
    jl = out_dir / "results.jsonl"
    with jl.open("w", encoding="utf-8") as f:
        for i in range(report.items):
            row = {m: asdict(report.answers[m][i]) for m in report.models}
            row["verdict"] = asdict(report.verdicts[i])
            f.write(json.dumps(row) + "\n")
    return md, jl
