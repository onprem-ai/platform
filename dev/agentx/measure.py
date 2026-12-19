"""Measure one agent experience run from its transcripts, never from the agent's words.

Reads the stream-json transcripts that run.sh wrote into the run's folder (one per
task, then verdict.jsonl) and writes measurements.json and summary.md beside them:
per step the MCP calls, the calls the endpoint refused, the characters it answered,
the change operations the agent called with their arguments, tokens, cost and time,
and the agent's final answer; the verdict verbatim.

    python3 measure.py <run folder>
"""

import json
import sys
from pathlib import Path

MCP_TOOL_PREFIX = "mcp__platform__"


def _text_of(content: object) -> str:
    """The text of a tool result's content, which is a string or a list of blocks."""
    if isinstance(content, str):
        return content
    if isinstance(content, list):
        return "".join(
            block.get("text", "") for block in content if isinstance(block, dict)
        )
    return ""


def measure_step(transcript: Path) -> dict:
    calls: list[dict] = []
    calls_by_id: dict[str, dict] = {}
    final_answer = ""
    result: dict = {}
    loaded: dict = {}
    for line in transcript.read_text(encoding="utf-8").splitlines():
        if not line.strip():
            continue
        event = json.loads(line)
        if event.get("type") == "system" and event.get("subtype") == "init":
            loaded = {
                key: event.get(key)
                for key in (
                    "model",
                    "claude_code_version",
                    "tools",
                    "mcp_servers",
                    "skills",
                    "plugins",
                    "agents",
                    "slash_commands",
                )
            }
        elif event.get("type") == "assistant":
            for block in event["message"].get("content", []):
                if block.get("type") == "tool_use":
                    call = {
                        "tool": block["name"].removeprefix(MCP_TOOL_PREFIX),
                        "arguments": block.get("input", {}),
                        "refused": False,
                        "answer_characters": 0,
                    }
                    calls.append(call)
                    calls_by_id[block["id"]] = call
                elif block.get("type") == "text" and block.get("text", "").strip():
                    final_answer = block["text"]
        elif event.get("type") == "user":
            content = event.get("message", {}).get("content", [])
            for block in content if isinstance(content, list) else []:
                if block.get("type") != "tool_result":
                    continue
                call = calls_by_id.get(block.get("tool_use_id", ""))
                if call is None:
                    continue
                call["refused"] = bool(block.get("is_error"))
                call["answer_characters"] = len(_text_of(block.get("content")))
        elif event.get("type") == "result":
            result = event
            final_answer = event.get("result") or final_answer
    usage = result.get("usage", {})
    return {
        "step": transcript.stem,
        "loaded": loaded,
        "mcp_calls": len(calls),
        "refused_calls": sum(call["refused"] for call in calls),
        "answer_characters": sum(call["answer_characters"] for call in calls),
        "change_calls": [
            {"tool": call["tool"], "arguments": call["arguments"]}
            for call in calls
            if call["tool"].endswith("_change")
        ],
        "calls": calls,
        "input_tokens": usage.get("input_tokens", 0)
        + usage.get("cache_read_input_tokens", 0)
        + usage.get("cache_creation_input_tokens", 0),
        "output_tokens": usage.get("output_tokens", 0),
        "cost_usd": result.get("total_cost_usd"),
        "duration_seconds": round(result.get("duration_ms", 0) / 1000, 1),
        "ended": result.get("subtype"),
        "final_answer": final_answer,
    }


def main(run_folder: Path) -> None:
    run = json.loads((run_folder / "run.json").read_text(encoding="utf-8"))
    tasks = sorted(path.stem for path in (run_folder / "tasks").glob("*.md"))
    steps = [measure_step(run_folder / f"{name}.jsonl") for name in [*tasks, "verdict"]]
    measurements = {"run": run, "steps": steps}
    (run_folder / "measurements.json").write_text(
        json.dumps(measurements, indent=2, ensure_ascii=False) + "\n", encoding="utf-8"
    )

    lines = [
        f"# Agent experience run {run['started_at']}",
        "",
        f"Model `{run['model']}`, Claude Code {run['claude_code_version']}, "
        f"platform commit `{run['platform_commit']}`.",
        "",
        "What the agent had (the first step's init event): "
        + json.dumps(
            {k: steps[0]["loaded"].get(k) for k in ("tools", "mcp_servers")},
            ensure_ascii=False,
        ),
        "",
        "| Step | MCP calls | Refused | Characters answered | Change calls | Tokens in | Tokens out | Seconds |",
        "|---|---|---|---|---|---|---|---|",
    ]
    for step in steps:
        lines.append(
            f"| {step['step']} | {step['mcp_calls']} | {step['refused_calls']} | "
            f"{step['answer_characters']} | {len(step['change_calls'])} | "
            f"{step['input_tokens']} | {step['output_tokens']} | {step['duration_seconds']} |"
        )
    for step, name in zip(steps, [*tasks, "verdict"]):
        lines += ["", f"## {name}", ""]
        if name != "verdict":
            lines += [
                "Task: "
                + (run_folder / "tasks" / f"{name}.md").read_text(encoding="utf-8").strip(),
                "",
            ]
            for change in step["change_calls"]:
                lines.append(
                    f"- change call: `{change['tool']}` "
                    + json.dumps(change["arguments"], ensure_ascii=False)
                )
            lines.append("")
        lines.append(step["final_answer"].strip())
    (run_folder / "summary.md").write_text("\n".join(lines) + "\n", encoding="utf-8")
    print(run_folder / "summary.md")


if __name__ == "__main__":
    main(Path(sys.argv[1]))
