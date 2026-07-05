import json
import random

import httpx

from sluice_control import evals


def gateway(handler_answers: dict[str, str], judge_reply: str, fail_model: str = "") -> httpx.MockTransport:
    def handler(request: httpx.Request) -> httpx.Response:
        body = json.loads(request.content)
        model = body["model"]
        assert request.headers["X-Sluice-Cache"] == "off"
        if model == fail_model:
            return httpx.Response(503, json={"error": {"message": "down"}})
        if model == "judge":
            text = judge_reply
            # Point the verdict at whichever slot holds the "good" answer.
            prompt = body["messages"][-1]["content"]
            if judge_reply == "auto":
                good_is_a = (
                    prompt.index("Answer A:") < prompt.index("good answer") < prompt.index("Answer B:")
                )
                text = json.dumps({"winner": "A" if good_is_a else "B", "reason": "more complete"})
        else:
            text = handler_answers[model]
        return httpx.Response(
            200,
            headers={"X-Sluice-Cost-Micros": "250"},
            json={
                "choices": [{"message": {"content": text}, "finish_reason": "stop"}],
                "usage": {"prompt_tokens": 10, "completion_tokens": 5},
            },
        )

    return httpx.MockTransport(handler)


ITEMS = [evals.Item(id=str(i), prompt=f"question {i}") for i in range(20)]


async def test_judge_picks_the_better_answer_regardless_of_position():
    t = gateway({"smart": "a good answer", "fast": "meh"}, "auto")
    async with httpx.AsyncClient(transport=t, base_url="http://gw") as c:
        report = await evals.run(c, ITEMS, ["smart", "fast"], "judge", seed=1)
    s, f = report.stats("smart"), report.stats("fast")
    assert s["win_rate"] == 1.0 and f["win_rate"] == 0.0
    assert s["cost_usd"] == 20 * 250 / 1e6
    assert "| `smart` | 100% |" in report.markdown()


async def test_failures_are_reported_not_judged():
    t = gateway({"smart": "x", "fast": "y"}, '{"winner": "tie", "reason": "same"}', fail_model="fast")
    async with httpx.AsyncClient(transport=t, base_url="http://gw") as c:
        report = await evals.run(c, ITEMS[:3], ["smart", "fast"], "judge")
    assert report.stats("fast")["errors"] == 3
    assert all(v.winner == "" for v in report.verdicts)


def test_parse_verdict_tolerates_prose():
    assert evals.parse_verdict('Sure! {"winner": "B", "reason": "r"} hope that helps') == ("B", "r")
    assert evals.parse_verdict('{"winner":"TIE"}') == ("tie", "")
    assert evals.parse_verdict("B is better") is None
    assert evals.parse_verdict('{"winner": "C"}') is None


def test_dataset_and_results(tmp_path):
    p = tmp_path / "d.jsonl"
    p.write_text('{"id": "a", "prompt": "hi", "criteria": "polite"}\n\n{"prompt": "bye"}\n', encoding="utf-8")
    items = evals.load_dataset(p)
    assert [i.id for i in items] == ["a", "3"] and items[0].criteria == "polite"
    report = evals.Report(
        models=["m1", "m2"],
        judge="j",
        items=1,
        answers={"m1": [evals.Answer("m1", "x")], "m2": [evals.Answer("m2", "y")]},
        verdicts=[evals.Verdict("a", "m1")],
    )
    md, jl = evals.write_results(report, tmp_path / "out")
    assert "m1" in md.read_text() and json.loads(jl.read_text())["verdict"]["winner"] == "m1"
    assert random.Random(0).random() == random.Random(0).random()
