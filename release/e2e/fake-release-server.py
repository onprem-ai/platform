#!/usr/bin/env python3
"""The machine end-to-end test's release server: the downloads and the update API.

Serves the files under ROOT as the release server's downloads (GET /v1/downloads/...,
the same layout get.onprem.ai has), each install script under its release too
(GET /node/v9.9.0-rc.1, which installs exactly that release), and answers the update API,
POST /v1/updates/get-next-update (docs/architecture/updates.md), the way the real one
does for the steps the test takes: the control plane's next release is the release the
test names in ROOT/next-release (written by publish_pointer), or none when the control
plane runs it already; an inference node's next release is always its control plane's
installed release, in place, or none when it runs it already. Every request is
appended to ROOT/update-api-requests.jsonl, so a failed run shows what was asked.

    fake-release-server.py ROOT ADDRESS PORT
"""

import json
import re
import sys
from functools import partial
from http.server import SimpleHTTPRequestHandler, ThreadingHTTPServer
from pathlib import Path

GET_NEXT_UPDATE = "/v1/updates/get-next-update"


def next_update_answer(root: Path, request: dict) -> dict:
    named = (root / "next-release").read_text().strip() if (root / "next-release").exists() else ""
    control_planes = []
    installed = None
    for entry in request.get("control_planes") or []:
        installed = installed or entry.get("installed_release")
        runs_it = entry.get("installed_release") == named
        control_planes.append(
            {"machine_id": entry.get("machine_id"), "next_release": None if runs_it or not named else named, "reason": None}
        )
    inference_nodes = []
    for entry in request.get("inference_nodes") or []:
        runs_it = entry.get("installed_release") == installed
        inference_nodes.append(
            {
                "machine_id": entry.get("machine_id"),
                "next_release": None if runs_it or installed is None else installed,
                "update_method": None if runs_it or installed is None else "in-place",
                "reason": None,
            }
        )
    return {"newest_release": named or None, "control_planes": control_planes, "inference_nodes": inference_nodes}


class Handler(SimpleHTTPRequestHandler):
    def do_GET(self) -> None:  # noqa: N802 (the standard library's name)
        namespace, _, release = self.path.strip("/").partition("/v")
        if namespace not in ("platform", "node", "control-plane") or not release:
            super().do_GET()
            return
        script = (Path(self.directory) / namespace).read_text()
        script = re.sub("(?m)^RELEASE= # .*", f"RELEASE={release}", script, count=1)
        self.answer(script.encode(), "text/x-shellscript")

    def do_POST(self) -> None:  # noqa: N802 (the standard library's name)
        root = Path(self.directory)
        if self.path != GET_NEXT_UPDATE:
            self.send_error(404)
            return
        body = self.rfile.read(int(self.headers.get("Content-Length") or 0))
        try:
            request = json.loads(body)
        except json.JSONDecodeError as error:
            self.send_error(422, f"the request body is not JSON: {error}")
            return
        with open(root / "update-api-requests.jsonl", "a", encoding="utf-8") as log:
            log.write(json.dumps(request) + "\n")
        self.answer(json.dumps(next_update_answer(root, request)).encode(), "application/json")

    def answer(self, answer: bytes, content_type: str) -> None:
        self.send_response(200)
        self.send_header("Content-Type", content_type)
        self.send_header("Content-Length", str(len(answer)))
        self.end_headers()
        self.wfile.write(answer)


def main() -> None:
    root, address, port = sys.argv[1], sys.argv[2], int(sys.argv[3])
    ThreadingHTTPServer((address, port), partial(Handler, directory=root)).serve_forever()


if __name__ == "__main__":
    main()
