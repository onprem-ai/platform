"""The agents that do the tasks: how each client starts, with the platform's MCP endpoint
and nothing else (on machines of its own the relay adds a shell), and how its answer and tokens are read.

Every client runs in an empty folder, without memory, skills, plugins or tools of its own,
and reaches the platform only through the relay (relay.py), so no key reaches it. The folder
is outside the repository: a client tells its model the branch, the changed files and the
latest commits of the repository it runs in, which can give away what a task asks for.
"""

import json
import os
import shutil
import socket
import subprocess
import tempfile
import time
from collections.abc import Iterator
from dataclasses import dataclass
from pathlib import Path
from typing import Any


@dataclass(frozen=True)
class Reply:
    answer: str
    tokens: int
    seconds: float


def _events(output: str) -> Iterator[dict[str, Any]]:
    for line in output.splitlines():
        try:
            event = json.loads(line)
        except ValueError:
            continue
        if isinstance(event, dict):
            yield event


def claude_code(model: str, question: str, relay: str, folder: Path, limit: int) -> Reply:
    servers = {"mcpServers": {"platform": {"type": "http", "url": f"{relay}/mcp"}}}
    environment = {k: v for k, v in os.environ.items() if not k.startswith("CLAUDE")}
    started = time.monotonic()
    with tempfile.TemporaryDirectory() as empty:
        done = subprocess.run(
            [
                "claude", "-p", "--model", model, "--setting-sources", "", "--strict-mcp-config",
                "--mcp-config", json.dumps(servers), "--tools", "", "--allowedTools", "mcp__platform",
                "--disable-slash-commands", "--output-format", "stream-json", "--verbose",
            ],
            input=question, cwd=empty, env=environment, capture_output=True, text=True, timeout=limit,
            check=False,
        )  # fmt: skip
    seconds = time.monotonic() - started
    (folder / "transcript.jsonl").write_text(done.stdout)
    for event in _events(done.stdout):
        if event.get("type") == "result" and not event.get("is_error"):
            usage = event.get("usage") or {}
            tokens = sum(
                usage.get(name) or 0
                for name in (
                    "input_tokens", "cache_creation_input_tokens", "cache_read_input_tokens",
                    "output_tokens",
                )
            )  # fmt: skip
            return Reply(str(event.get("result") or ""), tokens, seconds)
    raise RuntimeError(f"Claude Code gave no answer: {(done.stderr or done.stdout)[-400:]}")


def opencode(model: str, question: str, relay: str, folder: Path, limit: int) -> Reply:
    """opencode with a model this platform serves. Its server starts first and answers one
    short message, because a fresh opencode asks the model before its MCP tools are there."""
    program = shutil.which("opencode") or str(Path.home() / ".opencode/bin/opencode")
    home = folder / "home"
    home.mkdir()
    served = {
        "npm": "@ai-sdk/openai-compatible",
        "options": {"baseURL": f"{relay}/v1", "apiKey": "the-relay-adds-it"},
        "models": {model: {"tool_call": True, "reasoning": True}},
    }
    endpoint = {"type": "remote", "url": f"{relay}/mcp", "oauth": False, "enabled": True}
    settings = {
        "autoupdate": False, "share": "disabled", "model": f"served/{model}",
        "provider": {"served": served}, "mcp": {"platform": {**endpoint, "timeout": 60000}},
        "permission": {"*": "deny", "platform_*": "allow"},
    }  # fmt: skip
    environment = {
        "OPENCODE_CONFIG_CONTENT": json.dumps(settings),
        "PATH": os.environ["PATH"], "HOME": str(home), "TERM": "dumb",
        "XDG_CONFIG_HOME": str(home / ".config"), "XDG_DATA_HOME": str(home / ".local/share"),
        "XDG_CACHE_HOME": str(folder.parent / "opencode-cache"),
        "OPENCODE_SERVER_PASSWORD": "local", "OPENCODE_PASSWORD": "local",
    }  # fmt: skip
    with socket.socket() as probe:
        probe.bind(("127.0.0.1", 0))
        port = probe.getsockname()[1]

    def ask(text: str, seconds: float, empty: str) -> str:
        """The events of one question. The program sometimes stays after its last step, so a
        finished answer ends the wait too."""
        command = [program, "run", "--server", f"http://127.0.0.1:{port}", "--format", "json", text]
        events = folder / "transcript.jsonl"
        with events.open("w") as out:
            client = subprocess.Popen(
                command, cwd=empty, env=environment, stdout=out, stderr=subprocess.DEVNULL,
                stdin=subprocess.DEVNULL,
            )  # fmt: skip
        deadline = time.monotonic() + seconds
        try:
            while client.poll() is None and not _finished(events.read_text()):
                if time.monotonic() > deadline:
                    raise subprocess.TimeoutExpired(command[:2], seconds)
                time.sleep(0.3)
        finally:
            client.kill()
            client.wait(10)
        return events.read_text()

    with (folder / "opencode-server.log").open("w") as log, tempfile.TemporaryDirectory() as empty:
        server = subprocess.Popen(
            [program, "serve", "--port", str(port)],
            cwd=empty, env=environment, stdout=log, stderr=log, stdin=subprocess.DEVNULL,
        )  # fmt: skip
        try:
            _wait_for_port(port)
            ask("Reply with OK.", 90, empty)
            started = time.monotonic()
            output = ask(question, limit, empty)
            seconds = time.monotonic() - started
        finally:
            server.terminate()
            server.wait(10)
    answer, tokens = "", 0
    for event in _events(output):
        part = event.get("part") or {}
        if event.get("type") == "text":
            answer = part.get("text") or answer
        if event.get("type") == "step_finish":
            used = part.get("tokens") or {}
            cache = used.get("cache") or {}
            tokens += sum(used.get(name) or 0 for name in ("input", "output", "reasoning"))
            tokens += sum(cache.get(name) or 0 for name in ("read", "write"))
    if not answer:
        raise RuntimeError(f"opencode gave no answer: {output[-400:]}")
    return Reply(answer, tokens, seconds)


def _finished(output: str) -> bool:
    """Whether opencode's last step ended with an answer, not with a tool call."""
    ends = [e["part"] for e in _events(output) if e.get("type") == "step_finish" and "part" in e]
    return bool(ends) and ends[-1].get("reason") == "stop"


def _wait_for_port(port: int) -> None:
    deadline = time.monotonic() + 20
    while time.monotonic() < deadline:
        with socket.socket() as probe:
            if probe.connect_ex(("127.0.0.1", port)) == 0:
                return
        time.sleep(0.2)
    raise RuntimeError("opencode's server did not start within 20 seconds")


#: The clients by the name ``--agent client:model`` takes.
CLIENTS = {"claude": claude_code, "opencode": opencode}
