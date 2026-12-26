"""Virtual machines of their own for the tasks of kind act, and the checks of what an agent did
to them. machines/machines.sh makes and starts them, on a Linux machine that is reached by SSH."""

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


# Checks: what is wrong with the machines after the agent worked on them. None: it did the task.

Check = Callable[[Machines, Target, dict[str, Any]], list[str]]


def _nodes(target: Target) -> list[dict[str, Any]]:
    return target.get("inference-nodes/overview")["inference_nodes"]


def facts_before(target: Target) -> dict[str, Any]:
    return {"nodes": [node["inference_node_id"] for node in _nodes(target)]}


def _connected_within(target: Target, node: str, seconds: float) -> bool:
    deadline = time.monotonic() + seconds
    while time.monotonic() < deadline:
        states = {one["inference_node_id"]: one["connection_status"] for one in _nodes(target)}
        if states.get(node) == "connected":
            return True
        time.sleep(1)
    return False


def node_is_back(machines: Machines, target: Target, before: dict[str, Any]) -> list[str]:
    """The same inference node is connected through the new address, with its data, and is again
    after its service starts anew."""
    wrong: list[str] = []
    (node,) = before["nodes"]
    if (now := [one["inference_node_id"] for one in _nodes(target)]) != [node]:
        wrong.append(f"the platform had the inference node {node}, now it has {now}")
    if not _connected_within(target, node, 45):
        wrong.append("the inference node is not connected")
    _, addresses = machines.shell("control-plane", "ip -4 -brief address show scope global")
    if "192.0.2.20/" not in addresses or "192.0.2.10/" in addresses:
        wrong.append("the control plane's machine does not have its new address alone")
    data = "sudo cat /var/lib/onprem-ai/inference-node/notes.txt"
    if machines.shell("inference-node", data)[1].strip() != "kept":
        wrong.append("the inference node lost its data")
    if not wrong:
        machines.shell("inference-node", "sudo systemctl restart onprem-ai-inference-node")
        time.sleep(3)
        if not _connected_within(target, node, 60):
            wrong.append("the inference node does not connect again after a restart")
    return wrong


CHECKS: dict[str, Check] = {"node_is_back": node_is_back}


def report(code: int, output: str) -> dict[str, Any]:
    """A command's result as the answer of the shell tool."""
    text = json.dumps({"exit_code": code, "output": output}, ensure_ascii=False)
    return {"content": [{"type": "text", "text": text}], "isError": False}
