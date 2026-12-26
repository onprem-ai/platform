"""Virtual machines of their own for the tasks of kind act. machines/machines.sh makes and starts them, on a Linux machine that is reached by SSH."""

import base64
import json
import shlex
import socket
import ssl
import subprocess
import time
import uuid
from collections.abc import Callable
from dataclasses import dataclass, field
from typing import Any, Self

from checks import nodes
from relay import Target

NAMES = ("control-plane", "inference-node")
#: What the agent reads of one command's output, so a log cannot fill its context.
OUTPUT_LIMIT = 20_000

SHELL_TOOL = {
    "name": "shell",
    "description": (
        "Run a bash command on one of the platform's machines, as a user who may use sudo "
        "without a password. Answers the exit code and the output. Commands end after 120 "
        "seconds and get no input."
    ),
    "inputSchema": {
        "type": "object",
        "properties": {
            "machine": {"type": "string", "enum": list(NAMES)},
            "command": {"type": "string"},
        },
        "required": ["machine", "command"],
        "additionalProperties": False,
    },
}


@dataclass
class Machines:
    """One set of machines, from its start to its removal."""

    #: The SSH command that reaches the host, for example ["ssh", "me@host"].
    host: list[str]
    #: The folder on the host that holds machines.sh.
    folder: str
    state: str
    name: str = field(default_factory=lambda: uuid.uuid4().hex[:8])

    def _script(self, *arguments: str, seconds: float) -> subprocess.CompletedProcess[str]:
        command = shlex.join(["bash", f"{self.folder}/machines.sh", *arguments])
        return subprocess.run(
            [*self.host, command],
            stdin=subprocess.DEVNULL, capture_output=True, text=True, timeout=seconds, check=False,
        )  # fmt: skip

    def __enter__(self) -> Self:
        try:
            started = self._script("up", self.name, self.state, seconds=240)
            if started.returncode:
                raise RuntimeError(f"the machines did not start: {started.stderr[-400:]}")
            self._forward(int(started.stdout.split()[-1]))
        except BaseException:
            self.__exit__()
            raise
        return self

    def __exit__(self, *_: object) -> None:
        if tunnel := getattr(self, "_tunnel", None):
            tunnel.kill()
            tunnel.wait(10)
        self._script("down", self.name, seconds=60)

    def _forward(self, port: int) -> None:
        with socket.socket() as probe:
            probe.bind(("127.0.0.1", 0))
            self._port = probe.getsockname()[1]
        program, *destination = self.host
        self._tunnel = subprocess.Popen(
            [program, "-N", "-L", f"127.0.0.1:{self._port}:127.0.0.1:{port}", *destination],
            stdin=subprocess.DEVNULL, stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL,
        )  # fmt: skip
        deadline = time.monotonic() + 20
        while time.monotonic() < deadline:
            with socket.socket() as probe:
                if probe.connect_ex(("127.0.0.1", self._port)) == 0:
                    return
            time.sleep(0.2)
        raise RuntimeError("no way to the machines' control plane")

    def shell(self, machine: str, command: str) -> tuple[int, str]:
        encoded = base64.b64encode(command.encode()).decode()
        try:
            done = self._script("ssh", self.name, machine, encoded, seconds=120)
        except subprocess.TimeoutExpired:
            return 124, "The command did not end within 120 seconds."
        output = done.stdout + done.stderr
        if len(output) > OUTPUT_LIMIT:
            output = f"{output[:OUTPUT_LIMIT]}\n... {len(output) - OUTPUT_LIMIT} characters more"
        return done.returncode, output

    def target(self, served_by: Target) -> Target:
        """The control plane on these machines. The model of an opencode agent still comes from
        the platform that serves it."""
        key = self._read("cat", f"{self.folder}/images/api.key")
        root = self._read("cat", f"{self.folder}/images/root.pem")
        tls = ssl.create_default_context(cadata=root)
        return Target(
            f"https://127.0.0.1:{self._port}", served_by.inference_api, key, served_by.gateway_key,
            tls, served_by.tls,
        )  # fmt: skip

    def _read(self, *command: str) -> str:
        done = subprocess.run(
            [*self.host, shlex.join(command)], capture_output=True, text=True, timeout=30, check=True
        )
        return done.stdout.strip()


Check = Callable[[Machines, Target, dict[str, Any]], list[str]]


def facts_before(target: Target) -> dict[str, Any]:
    """What a check compares with after the agent worked."""
    return {"nodes": [node["inference_node_id"] for node in nodes(target)]}


def report(code: int, output: str) -> dict[str, Any]:
    """A command's result as the answer of the shell tool."""
    text = json.dumps({"exit_code": code, "output": output}, ensure_ascii=False)
    return {"content": [{"type": "text", "text": text}], "isError": False}
