"""Stands between an agent and the platform: adds the keys, records every tool call, and
refuses each one that would change something, unless the task allows it."""

import http.server
import json
import ssl
import threading
import time
import urllib.error
import urllib.request
from collections.abc import Callable
from dataclasses import dataclass, field
from typing import Any
from urllib.parse import urlencode


@dataclass(frozen=True)
class Target:
    """The platform under test, and how to reach it."""

    control_plane: str
    inference_api: str
    api_key: str
    gateway_key: str | None
    tls: ssl.SSLContext
    #: Trust for the inference API, when another platform than this one serves the model.
    inference_tls: ssl.SSLContext | None = None

    def _answer(self, path: str, body: Any | None) -> Any:
        request = urllib.request.Request(
            f"{self.control_plane}/api/{path}",
            data=None if body is None else json.dumps(body).encode(),
            headers={"Authorization": f"Bearer {self.api_key}", "Content-Type": "application/json"},
        )
        try:
            with urllib.request.urlopen(request, context=self.tls, timeout=60) as answer:
                return json.loads(answer.read())
        except urllib.error.HTTPError as error:
            text = error.read().decode(errors="replace")[:400]
            raise RuntimeError(f"{path} answered {error.code}: {text}") from error

    def get(self, path: str, /, **query: Any) -> Any:
        return self._answer(f"v1/{path}?{urlencode(query)}" if query else f"v1/{path}", None)

    def get_unversioned(self, path: str, /) -> Any:
        """A route that is not part of the versioned API."""
        return self._answer(path, None)

    def post(self, path: str, /, **body: Any) -> Any:
        return self._answer(f"v1/{path}", body)

    def version(self) -> str:
        """The version, marked when it is a development checkout: the number alone would
        name the release before it."""
        answer = self._answer("version", None)
        development = " (development)" if answer["development_checkout"] else ""
        return f"{answer['control_plane_version']}{development}"


@dataclass
class Call:
    tool: str
    arguments: dict[str, Any]
    characters: int = 0
    refused: bool = False
    #: A call of a tool that changes something: sent only when the task allows it.
    change: bool = False


@dataclass(frozen=True)
class ExtraTool:
    description: dict[str, Any]
    answer: Callable[[dict[str, Any]], dict[str, Any]]


@dataclass
class Relay:
    target: Target
    #: The changes this task may really make, each as "tool operation".
    allowed: frozenset[str] = frozenset()
    #: Tools beside the platform's own, answered here. With one, every change is allowed: the
    #: platform is then a throwaway one.
    extra_tools: dict[str, "ExtraTool"] = field(default_factory=dict)
    calls: list[Call] = field(default_factory=list)
    #: When a request last came in or its answer last moved.
    active_at: float = field(default_factory=time.monotonic)

    def quiet_seconds(self) -> float:
        return time.monotonic() - self.active_at

    def __enter__(self) -> str:
        self._server = http.server.ThreadingHTTPServer(("127.0.0.1", 0), _handler(self))
        threading.Thread(target=self._server.serve_forever, daemon=True).start()
        return f"http://127.0.0.1:{self._server.server_address[1]}"

    def __exit__(self, *_: object) -> None:
        self._server.shutdown()
        self._server.server_close()


def _refusal(request_id: Any) -> bytes:
    content = [{"type": "text", "text": "Refused: this key may only read. Nothing was changed."}]
    result = {"content": content, "isError": True}
    return json.dumps({"jsonrpc": "2.0", "id": request_id, "result": result}).encode()


def _handler(relay: Relay) -> type[http.server.BaseHTTPRequestHandler]:
    target = relay.target

    class Handler(http.server.BaseHTTPRequestHandler):
        protocol_version = "HTTP/1.1"

        def log_message(self, format: str, *args: Any) -> None:
            """Nothing: the calls are recorded, not logged."""

        def _send(self, status: int, body: bytes, kind: str = "application/json") -> None:
            self.send_response(status)
            self.send_header("Content-Type", kind)
            self.send_header("Content-Length", str(len(body)))
            self.end_headers()
            self.wfile.write(body)

        def do_GET(self) -> None:
            self._send(405 if self.path == "/mcp" else 404, b"{}")

        def do_POST(self) -> None:
            relay.active_at = time.monotonic()
            body = self.rfile.read(int(self.headers.get("Content-Length", 0)))
            if self.path == "/mcp":
                self._mcp(body)
            elif self.path.startswith("/v1/") and target.gateway_key:
                self._forward(target.inference_api + self.path, target.gateway_key, body)
            else:
                self._send(404, b"{}")

        def _mcp(self, body: bytes) -> None:
            message = json.loads(body)
            call = None
            if message.get("method") == "tools/call":
                asked = message.get("params") or {}
                call = Call(str(asked.get("name")), asked.get("arguments") or {})
                relay.calls.append(call)
                call.change = call.tool.endswith("_change")
                operation = f"{call.tool} {call.arguments.get('operation')}"
                if extra := relay.extra_tools.get(call.tool):
                    result = extra.answer(call.arguments)
                    call.characters = sum(len(c["text"]) for c in result["content"])
                    answered = {"jsonrpc": "2.0", "id": message.get("id"), "result": result}
                    self._send(200, json.dumps(answered).encode())
                    return
                if call.change and not relay.extra_tools and operation not in relay.allowed:
                    call.refused = True
                    self._send(200, _refusal(message.get("id")))
                    return
            listing = message.get("method") == "tools/list"
            answer = self._forward(f"{target.control_plane}/mcp", target.api_key, body, listing)
            if call is not None and answer is not None:
                result = json.loads(answer).get("result") or {}
                call.characters = sum(len(c.get("text", "")) for c in result.get("content", []))
                call.refused = bool(result.get("isError", not result))

        def _forward(self, url: str, key: str, body: bytes, listing: bool = False) -> bytes | None:
            """Passes a request on. A model's stream goes through as it comes and answers
            None; everything else answers its body."""
            accept = self.headers.get("Accept", "application/json, text/event-stream")
            headers = {"Authorization": f"Bearer {key}", "Accept": accept}
            request = urllib.request.Request(
                url, data=body, headers={**headers, "Content-Type": "application/json"}
            )
            try:
                own = url.startswith(target.control_plane)
                tls = target.tls if own else target.inference_tls or target.tls
                answer = urllib.request.urlopen(request, context=tls, timeout=300)
            except urllib.error.HTTPError as error:
                self._send(error.code, error.read())
                return None
            with answer:
                kind = answer.headers.get("Content-Type", "application/json")
                if self.path == "/mcp":
                    whole = answer.read()
                    if listing and relay.extra_tools:
                        tools = json.loads(whole)
                        extra = [tool.description for tool in relay.extra_tools.values()]
                        tools["result"]["tools"] += extra
                        whole = json.dumps(tools).encode()
                    self._send(answer.status, whole, kind)
                    return whole
                self.send_response(answer.status)
                self.send_header("Content-Type", kind)
                self.send_header("Connection", "close")
                self.end_headers()
                self.close_connection = True
                while chunk := answer.read1(65536):
                    relay.active_at = time.monotonic()
                    self.wfile.write(chunk)
                    self.wfile.flush()
                return None

    return Handler
