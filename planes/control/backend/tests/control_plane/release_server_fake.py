"""A fake release server for the software update tests, on ``httpx.MockTransport``.

It answers the two routes the control plane calls: ``POST /v1/updates/get-next-update``
(docs/architecture/updates.md, "The request and the answer") and ``GET
/v1/downloads/platform/releases/v<x>/manifest.json``. The answer for each inference node
is built from the request the control plane sent, so a test names what the release
server decides for a node (``inference_node_answers``, else ``default_inference_node``)
and the node's machine_id is filled in from the request, the way the real server echoes
it. Every request body is kept in ``requests`` for the test to read.

``control_plane_runs`` makes the control plane report a release of the test's choosing
through the installed release's record (``INSTALLED_RELEASE_FILE``), so every module that
asks ``installed_build_version`` reads the same release.
"""

from __future__ import annotations

import json
from collections.abc import Callable
from pathlib import Path
from typing import Any

import httpx
import pytest

from control_plane.config import settings
from control_plane.software_updates.routes import DistributionServiceClient

GET_NEXT_UPDATE = "/v1/updates/get-next-update"
MANIFEST_PREFIX = "/v1/downloads/platform/releases/v"
MANIFEST_SUFFIX = "/manifest.json"


def manifest_bytes(release: str, files: list[dict[str, Any]] | None = None) -> bytes:
    """A release manifest as the release server serves it: its release field is the
    exact release identity."""
    return json.dumps(
        {
            "release": release,
            "version": release.split("-")[0],
            "files": files or [],
            "images": [],
        }
    ).encode()


def reason(code: str, message: str, details_url: str | None = None) -> dict[str, Any]:
    return {"code": code, "message": message, "details_url": details_url}


class FakeReleaseServer:
    """The release server's two routes, with answers a test sets."""

    def __init__(self, manifests: dict[str, bytes] | None = None) -> None:
        #: The manifests the downloads route serves, by exact release.
        self.manifests: dict[str, bytes] = dict(manifests or {})
        #: The newest release of the channel.
        self.newest_release: str | None = None
        #: The control plane's entry: next_release and reason (machine_id is filled in).
        self.control_plane: dict[str, Any] = {"next_release": None, "reason": None}
        #: The answer for one inference node by its id (machine_id is filled in).
        self.inference_node_answers: dict[str, dict[str, Any]] = {}
        #: The answer for every inference node not named above; None leaves it out.
        self.default_inference_node: dict[str, Any] | None = {
            "next_release": None,
            "update_method": None,
            "reason": None,
        }
        #: When set, the update API answers this status and body instead.
        self.failure: httpx.Response | None = None
        #: Every update API request body, in order.
        self.requests: list[dict[str, Any]] = []
        #: Called at the start of every request, of either route.
        self.on_request: Callable[[], None] = lambda: None

    def handler(self, request: httpx.Request) -> httpx.Response:
        self.on_request()
        path = request.url.path
        if path == GET_NEXT_UPDATE and request.method == "POST":
            body = json.loads(request.content)
            self.requests.append(body)
            if self.failure is not None:
                return self.failure
            return httpx.Response(200, json=self._answer(body))
        if path.startswith(MANIFEST_PREFIX) and path.endswith(MANIFEST_SUFFIX):
            release = path[len(MANIFEST_PREFIX) : -len(MANIFEST_SUFFIX)]
            if release in self.manifests:
                return httpx.Response(200, content=self.manifests[release])
        return httpx.Response(404)

    def _answer(self, body: dict[str, Any]) -> dict[str, Any]:
        control_planes = [
            {"machine_id": machine["machine_id"], **self.control_plane}
            for machine in body.get("control_planes", [])
        ] or [{"machine_id": "___probe___-no-control-plane-machine", **self.control_plane}]
        inference_nodes: list[dict[str, Any]] = []
        for node in body.get("inference_nodes") or []:
            answer = self.inference_node_answers.get(node["machine_id"], self.default_inference_node)
            if answer is not None:
                inference_nodes.append({"machine_id": node["machine_id"], **answer})
        return {
            "newest_release": self.newest_release,
            "control_planes": control_planes,
            "inference_nodes": inference_nodes,
        }

    def offers_every_node(
        self, next_release: str, update_method: str = "in-place", why: dict[str, Any] | None = None
    ) -> None:
        self.default_inference_node = {
            "next_release": next_release,
            "update_method": update_method,
            "reason": why,
        }

    def client(self, base_url: str | None = None) -> DistributionServiceClient:
        return DistributionServiceClient(
            http_client=httpx.AsyncClient(transport=httpx.MockTransport(self.handler)),
            base_url=base_url,
        )


def control_plane_runs(monkeypatch: pytest.MonkeyPatch, tmp_path: Path, release: str) -> None:
    """The control plane reports ``release``: its installed release's record names it."""
    record = tmp_path / "___probe___-installed-release.json"
    record.write_text(json.dumps({"release": release}), encoding="utf-8")
    monkeypatch.setattr(settings, "installed_release_file", str(record))
