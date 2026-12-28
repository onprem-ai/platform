"""The agents that do the tasks: how each client starts, with the platform's MCP endpoint
and nothing else (on machines of its own the relay adds a shell), and how its answer and tokens are read.

Every client runs in an empty folder, without memory, skills, plugins or tools of its own,
and reaches the platform only through the relay (relay.py), so no key reaches it. The folder
is outside the repository: a client tells its model the branch, the changed files and the
latest commits of the repository it runs in, which can give away what a task asks for.
"""

import base64
import json
import os
import shutil
import socket
import subprocess
import tempfile
import time
import urllib.parse
import urllib.request
from collections.abc import Iterator
from dataclasses import dataclass
from pathlib import Path
from typing import Any

CODEX_IN_THE_MAC_APP = "/Applications/ChatGPT.app/Contents/Resources/codex-cli/bin/codex"
CODEX_TOOLS_OFF = (
    "shell_tool", "apps", "plugins", "goals", "image_generation", "view_image", "sleep_tool",
    "daemon_auto_start",
)  # fmt: skip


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


def _run(command: list[str], question: str, folder: Path, limit: int) -> tuple[str, float]:
    """The events a client prints while it answers the question, and the seconds it took."""
    environment = {k: v for k, v in os.environ.items() if not k.startswith("CLAUDE")}
    transcript = folder / "transcript.jsonl"
    started = time.monotonic()
    with (
        tempfile.TemporaryDirectory() as empty,
        transcript.open("w") as out,
        (folder / "errors.log").open("w") as errors,
    ):
        subprocess.run(
            command, input=question, cwd=empty, env=environment, stdout=out, stderr=errors,
            text=True, timeout=limit, check=False,
        )  # fmt: skip
    return transcript.read_text(), time.monotonic() - started


def claude_code(model: str, question: str, relay: str, folder: Path, limit: int) -> Reply:
    servers = {"mcpServers": {"platform": {"type": "http", "url": f"{relay}/mcp"}}}
    command = [
        "claude", "-p", "--model", model, "--setting-sources", "", "--strict-mcp-config",
        "--mcp-config", json.dumps(servers), "--tools", "", "--allowedTools", "mcp__platform",
        "--disable-slash-commands", "--output-format", "stream-json", "--verbose",
    ]  # fmt: skip
    output, seconds = _run(command, question, folder, limit)
    for event in _events(output):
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
    raise RuntimeError(f"Claude Code gave no answer: {output[-400:]}")


def codex(model: str, question: str, relay: str, folder: Path, limit: int) -> Reply:
    """Codex with the person's own sign-in, and without the settings, skills and tools that
    come with it: its shell would run on this machine."""
    program = shutil.which("codex") or CODEX_IN_THE_MAC_APP
    settings = {
        "mcp_servers.platform.url": f"{relay}/mcp",
        "mcp_servers.platform.default_tools_approval_mode": "approve",
        "approval_policy": "never",
        "skills.include_instructions": False,
        "project_doc_max_bytes": 0,
    }
    command = [
        program, "exec", "--model", model, "--json", "--ephemeral", "--ignore-user-config",
        "--ignore-rules", "--skip-git-repo-check", "--sandbox", "read-only",
        "--web-search", "disabled", "--no-subagents",
        *(part for name in CODEX_TOOLS_OFF for part in ("--disable", name)),
        *(part for key, value in settings.items() for part in ("-c", f"{key}={json.dumps(value)}")),
    ]  # fmt: skip
    output, seconds = _run(command, question, folder, limit)
    answer, tokens = "", 0
    for event in _events(output):
        item = event.get("item") or {}
        if event.get("type") == "item.completed" and item.get("type") == "agent_message":
            answer = item.get("text") or answer
        if event.get("type") == "turn.completed":
            usage = event.get("usage") or {}
            # Its input counts the cached tokens too, its output the reasoning.
            tokens += sum(usage.get(name) or 0 for name in ("input_tokens", "output_tokens"))
    if not tokens:
        raise RuntimeError(f"Codex gave no answer: {output[-400:]}")
    return Reply(answer, tokens, seconds)


def opencode(model: str, question: str, relay: str, folder: Path, limit: int) -> Reply:
    """opencode with a model this platform serves. Its server starts first and connects to the
    tools, because a fresh opencode asks the model before its MCP tools are there."""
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
            _wait_for_tools(port, empty)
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


def _wait_for_tools(port: int, folder: str) -> None:
    """Until opencode's server, which connects at the first question about this folder, holds
    the tools of the MCP server."""
    place = urllib.parse.urlencode({"location[directory]": os.path.realpath(folder)})
    login = base64.b64encode(b"opencode:local").decode()
    request = urllib.request.Request(
        f"http://127.0.0.1:{port}/api/mcp?{place}", headers={"Authorization": f"Basic {login}"}
    )
    deadline = time.monotonic() + 60
    states: list[dict[str, str]] = []
    while True:
        try:
            with urllib.request.urlopen(request, timeout=10) as answer:
                states = [server["status"] for server in json.load(answer)["data"]]
        except urllib.error.HTTPError as error:
            if error.code != 503:  # 503: it is still starting
                raise
        if states and all(state["status"] == "connected" for state in states):
            return
        if time.monotonic() > deadline:
            raise RuntimeError(f"opencode did not connect to the tools: {states}")
        time.sleep(0.3)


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
CLIENTS = {"claude": claude_code, "codex": codex, "opencode": opencode}
