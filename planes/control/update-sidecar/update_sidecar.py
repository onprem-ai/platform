"""The control plane's update-sidecar: the trigger for the control plane's own updates.

The control plane asks it, over the compose network, to start an update-job for one
release; it asks the container-admission-control to create and start that update-job, and it reads
the update's status back out of the state directory the update-job writes. It holds no
Docker socket (the proxy does) and no secret (it mounts the install directory's
``state/`` only, read-only: it writes nothing), and it publishes no port: only the
control plane reaches it.

The update-job image is the target release's own, named by digest in that release's
manifest: the sidecar fetches the manifest itself, checks it against the sha256 the
control plane already verified, and takes the update-job's digest from its ``images``.
An update-job of one release installs that release; there is no image the caller
chooses.

Standard library only: the image is a Python base with this file, and nothing is
resolved at build time (SECURITY.md, supply-chain discipline).

Endpoints (JSON in, JSON out):

- ``POST /api/v1/control-plane-updates/start-update-job``
  ``{target_release, manifest_sha256, update_request_id}`` -> ``{update_job_container_id}``
- ``GET /api/v1/control-plane-updates/read-status`` -> the update-job's status file,
  the installed release, the running update-job's state if one exists, and the
  last lines of that update's log (``update_log_tail``)
- ``GET /health``
"""

from __future__ import annotations

import hashlib
import http.client
import json
import os
import re
import sys
import urllib.error
import urllib.request
from datetime import UTC, datetime, timedelta
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from pathlib import Path
from typing import Any

LISTEN_PORT = int(os.environ.get("UPDATE_SIDECAR_PORT", "8460"))
STATE_DIRECTORY = Path(os.environ.get("CONTROL_PLANE_STATE_DIRECTORY", "/state"))
CONTAINER_ADMISSION_CONTROL = os.environ.get("CONTAINER_ADMISSION_CONTROL_ADDRESS", "container-admission-control:2375")
DISTRIBUTION_BASE_URL = os.environ.get("DISTRIBUTION_BASE_URL", "https://get.onprem.ai").rstrip("/")
# The default download address before 5.0 serves the same files; a deployment
# that still names it reads the current one. A mirror stays as given.
if DISTRIBUTION_BASE_URL.strip() == "https://license.api.onprem.ai":
    DISTRIBUTION_BASE_URL = "https://get.onprem.ai"
UPDATE_JOB_COMPONENT = "update-job"

_RELEASE = re.compile(r"^[0-9]+\.[0-9]+\.[0-9]+(-[a-z]+\.[0-9]+)?$")
_HEX_SHA256 = re.compile(r"^[0-9a-f]{64}$")
_UUID = re.compile(r"^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$")
_DIGEST = re.compile(r"^sha256:[0-9a-f]{64}$")
MAX_REQUEST_BYTES = 4096
MAX_MANIFEST_BYTES = 4 * 1024 * 1024

#: The phases in which the update-job recreates the control plane's services, the
#: container-admission-control among them (onprem-ai-ctl's switchRelease and
#: StartAndWaitHealthy, planes/control/ctl/internal/controlplane/update.go).
RESTART_PHASES = frozenset({"switching", "verifying"})

#: How long after the update-job's last status the services may still be restarting.
#: From "verifying" it waits up to UpdateHealthTimeout (5 minutes) for the new release;
#: going back stops the stack, puts the database back and waits up to 5 minutes again,
#: all without writing a new status. Past this the restart has not happened as it must,
#: and the status says so instead of waiting on.
RESTART_DEADLINE = timedelta(minutes=30)


class UpdateRefused(Exception):
    """A request this sidecar cannot carry out, with the status and the whole reason."""

    def __init__(self, status: int, message: str) -> None:
        super().__init__(message)
        self.status = status
        self.message = message


class ProxyUnreachable(UpdateRefused):
    """The container-admission-control did not answer at all. While an update switches
    the control plane this is expected for a while: the update-job recreates every
    service, the container-admission-control among them (update_job_state)."""


def validate_start_request(body: Any) -> tuple[str, str, str]:
    """``(target_release, manifest_sha256, update_request_id)``, or the refusal naming the field."""
    if not isinstance(body, dict) or set(body) != {
        "target_release",
        "manifest_sha256",
        "update_request_id",
    }:
        raise UpdateRefused(
            400,
            "the request must be exactly {target_release, manifest_sha256, update_request_id}",
        )
    target_release = body["target_release"]
    manifest_sha256 = body["manifest_sha256"]
    update_request_id = body["update_request_id"]
    if not isinstance(target_release, str) or not _RELEASE.match(target_release):
        raise UpdateRefused(400, f"target_release {target_release!r} is not a release like 3.3.0")
    if not isinstance(manifest_sha256, str) or not _HEX_SHA256.match(manifest_sha256):
        raise UpdateRefused(400, f"manifest_sha256 {manifest_sha256!r} is not 64 lowercase hex")
    if not isinstance(update_request_id, str) or not _UUID.match(update_request_id):
        raise UpdateRefused(400, f"update_request_id {update_request_id!r} is not a lowercase UUID")
    return target_release, manifest_sha256, update_request_id


def update_job_digest(manifest_bytes: bytes, target_release: str, manifest_sha256: str) -> str:
    """The update-job image digest the release's manifest names, after checking the manifest."""
    actual = hashlib.sha256(manifest_bytes).hexdigest()
    if actual != manifest_sha256:
        raise UpdateRefused(
            409,
            f"the release record of {target_release} does not match the one the control plane "
            f"checked (expected {manifest_sha256}, got {actual})",
        )
    try:
        manifest = json.loads(manifest_bytes)
    except json.JSONDecodeError as error:
        raise UpdateRefused(502, f"the release record of {target_release} is not JSON: {error}") from error
    if not isinstance(manifest, dict) or manifest.get("release") != target_release:
        raise UpdateRefused(
            502,
            f"the release record fetched for {target_release} names release "
            f"{manifest.get('release') if isinstance(manifest, dict) else None!r}",
        )
    images = manifest.get("images")
    matches = [
        image
        for image in images
        if isinstance(image, dict) and image.get("component") == UPDATE_JOB_COMPONENT
    ] if isinstance(images, list) else []
    if len(matches) != 1:
        raise UpdateRefused(
            409,
            f"release {target_release} names {len(matches)} update-job images; a release this "
            "control plane can update to names exactly one",
        )
    digest = matches[0].get("digest")
    if not isinstance(digest, str) or not _DIGEST.match(digest):
        raise UpdateRefused(502, f"the update-job digest of {target_release} is {digest!r}, not sha256")
    return digest


def fetch_release_manifest(target_release: str) -> bytes:
    url = f"{DISTRIBUTION_BASE_URL}/v1/downloads/platform/releases/v{target_release}/manifest.json"
    try:
        with urllib.request.urlopen(url, timeout=30) as response:  # noqa: S310 -- a fixed https base
            body = response.read(MAX_MANIFEST_BYTES + 1)
    except urllib.error.HTTPError as error:
        detail = error.read(2000).decode("utf-8", "replace").strip()
        raise UpdateRefused(
            502, f"the distribution service answered HTTP {error.code} for {url}: {detail}"
        ) from error
    except (urllib.error.URLError, TimeoutError, OSError) as error:
        raise UpdateRefused(
            502, f"could not reach the distribution service at {url} ({type(error).__name__}): {error}"
        ) from error
    if len(body) > MAX_MANIFEST_BYTES:
        raise UpdateRefused(502, f"the release record at {url} is over {MAX_MANIFEST_BYTES} bytes")
    return body


def proxy_request(method: str, path: str, body: dict[str, str] | None = None) -> tuple[int, bytes]:
    host, _, port = CONTAINER_ADMISSION_CONTROL.partition(":")
    connection = http.client.HTTPConnection(host, int(port or "2375"), timeout=600)
    try:
        payload = json.dumps(body).encode() if body is not None else None
        headers = {"Content-Type": "application/json"} if payload is not None else {}
        connection.request(method, path, body=payload, headers=headers)
        response = connection.getresponse()
        return response.status, response.read(1024 * 1024)
    except OSError as error:
        raise ProxyUnreachable(
            502, f"could not reach the container-admission-control at {CONTAINER_ADMISSION_CONTROL} ({type(error).__name__}): {error}"
        ) from error
    finally:
        connection.close()


def proxy_message(body: bytes) -> str:
    try:
        return str(json.loads(body).get("message", body.decode("utf-8", "replace")))
    except (json.JSONDecodeError, AttributeError):
        return body.decode("utf-8", "replace").strip()


def start_update_job(target_release: str, manifest_sha256: str, update_request_id: str) -> str:
    digest = update_job_digest(fetch_release_manifest(target_release), target_release, manifest_sha256)
    status, body = proxy_request(
        "POST",
        "/update-jobs/create",
        {
            "image_digest": digest,
            "target_release": target_release,
            "manifest_sha256": manifest_sha256,
            "update_request_id": update_request_id,
        },
    )
    if status != 201:
        raise UpdateRefused(502, f"the update-job could not be created: {proxy_message(body)}")
    container_id = json.loads(body).get("Id", "")
    status, body = proxy_request("POST", f"/update-jobs/{container_id}/start")
    if status not in (204, 304):
        raise UpdateRefused(502, f"the update-job {container_id} could not be started: {proxy_message(body)}")
    return container_id


def read_json_file(path: Path) -> dict[str, Any] | None:
    try:
        value = json.loads(path.read_text())
    except FileNotFoundError:
        return None
    except (OSError, json.JSONDecodeError) as error:
        raise UpdateRefused(500, f"{path.name} in the state directory is not readable: {error}") from error
    if not isinstance(value, dict):
        raise UpdateRefused(500, f"{path.name} in the state directory is not a JSON object")
    return value


#: How many of an update's last log lines the status carries, and its length.
UPDATE_LOG_TAIL_LINES = 5
UPDATE_LOG_TAIL_LIMIT = 1000


def update_log_tail(request_id: str) -> str | None:
    """The last lines of the update's log, state/updates/<request id>.log, that hold
    text, joined with " | " and cropped; None when there is no log."""
    path = STATE_DIRECTORY / "updates" / f"{request_id}.log"
    try:
        with path.open("rb") as log:
            log.seek(0, os.SEEK_END)
            size = log.tell()
            log.seek(max(0, size - 64 * 1024))
            text = log.read().decode("utf-8", errors="replace")
    except FileNotFoundError:
        return None
    except OSError as error:
        return f"(the update's log {path.name} is not readable: {error})"
    lines = [line.strip() for line in text.splitlines() if line.strip()][-UPDATE_LOG_TAIL_LINES:]
    tail = " | ".join(lines)
    if len(tail) > UPDATE_LOG_TAIL_LIMIT:
        tail = tail[: UPDATE_LOG_TAIL_LIMIT - 13].rstrip() + " [shortened]"
    return tail


def restarting_until(update_status: dict[str, Any]) -> datetime | None:
    """When the restart the update-job is in must be over: RESTART_DEADLINE after its
    last status, while that status is a phase that restarts the services; None when the
    update is in no such phase, or its status names no time."""
    if update_status.get("phase") not in RESTART_PHASES:
        return None
    try:
        written = datetime.fromisoformat(str(update_status.get("updated_at", "")))
    except ValueError:
        return None
    if written.tzinfo is None:
        written = written.replace(tzinfo=UTC)
    return written + RESTART_DEADLINE


def update_job_state(update_status: dict[str, Any], request_id: str, log_tail: str | None) -> dict[str, Any]:
    """Whether the update-job of this request still runs, through the proxy.

    The update-job recreates the container-admission-control with the rest of the
    control plane, so the proxy does not answer for a moment of every update. While the
    update is in a phase that restarts the services, and within RESTART_DEADLINE of its
    last status, that silence is the restart: the job is reported running and
    restarting, with the time the restart must be over by. A silence in any other phase,
    or past that time, is the failure it then is, and is answered as one.
    """
    try:
        status, body = proxy_request("GET", f"/update-jobs/by-request/{request_id}")
    except ProxyUnreachable as unreachable:
        until = restarting_until(update_status)
        if until is None:
            raise
        if datetime.now(UTC) <= until:
            return {
                "update_request_id": request_id,
                "running": True,
                "exit_code": None,
                "restarting_until": until.isoformat(),
            }
        log = f" The update's last log lines: {log_tail}" if log_tail else ""
        raise UpdateRefused(
            502,
            f"the control plane's services did not come back from the update: it has been "
            f"{update_status.get('phase')} since {update_status.get('updated_at')}, longer than the "
            f"{int(RESTART_DEADLINE.total_seconds() // 60)} minutes this may take, and "
            f"{unreachable.message}.{log}",
        ) from unreachable
    if status == 200:
        state = json.loads(body).get("State", {})
        return {
            "update_request_id": request_id,
            "running": bool(state.get("Running")),
            "exit_code": state.get("ExitCode"),
        }
    if status == 404:
        return {"update_request_id": request_id, "running": False, "exit_code": None}
    raise UpdateRefused(502, f"could not read the update-job: {proxy_message(body)}")


def read_status() -> dict[str, Any]:
    """What the control plane shows: the installed release, the last update's status file,
    and whether the update-job that writes it still runs.

    The update-job is found through the proxy by the request id its status file names,
    so the sidecar writes nothing: it mounts the state directory read-only.
    """
    update_status: dict[str, Any] | None = None
    update_status_error: str | None = None
    try:
        update_status = read_json_file(STATE_DIRECTORY / "update-status.json")
    except UpdateRefused as unreadable:
        # Answered, not refused: the page still reads the rest and says how to go on.
        update_status_error = unreadable.message
    job_state: dict[str, Any] | None = None
    request_id = update_status.get("update_request_id") if update_status else None
    log_tail: str | None = None
    if isinstance(request_id, str) and _UUID.match(request_id):
        log_tail = update_log_tail(request_id)
        job_state = update_job_state(update_status, request_id, log_tail)
    return {
        # The installed release's record, in its own directory, which the
        # backend mounts alone (onprem-ai-ctl's Layout.ReleaseFile).
        "installed": read_json_file(STATE_DIRECTORY / "installed-release" / "release.json"),
        "update_status": update_status,
        "update_status_error": update_status_error,
        "update_job": job_state,
        "update_log_tail": log_tail,
    }


class UpdateSidecarHandler(BaseHTTPRequestHandler):
    server_version = "update-sidecar"

    def _answer(self, status: int, body: dict[str, Any]) -> None:
        payload = json.dumps(body).encode()
        self.send_response(status)
        self.send_header("Content-Type", "application/json")
        self.send_header("Content-Length", str(len(payload)))
        self.end_headers()
        self.wfile.write(payload)

    def do_GET(self) -> None:  # noqa: N802 -- the standard library's name
        try:
            if self.path == "/health":
                self._answer(200, {"status": "healthy"})
            elif self.path == "/api/v1/control-plane-updates/read-status":
                self._answer(200, read_status())
            else:
                self._answer(404, {"message": f"no such endpoint: GET {self.path}"})
        except UpdateRefused as refusal:
            self._answer(refusal.status, {"message": refusal.message})

    def do_POST(self) -> None:  # noqa: N802 -- the standard library's name
        try:
            if self.path != "/api/v1/control-plane-updates/start-update-job":
                raise UpdateRefused(404, f"no such endpoint: POST {self.path}")
            length = int(self.headers.get("Content-Length") or 0)
            if length > MAX_REQUEST_BYTES:
                raise UpdateRefused(413, f"the request body is over {MAX_REQUEST_BYTES} bytes")
            try:
                body = json.loads(self.rfile.read(length) or b"null")
            except json.JSONDecodeError as error:
                raise UpdateRefused(400, f"the request body is not JSON: {error}") from error
            target_release, manifest_sha256, update_request_id = validate_start_request(body)
            container_id = start_update_job(target_release, manifest_sha256, update_request_id)
            self._answer(201, {"update_job_container_id": container_id})
        except UpdateRefused as refusal:
            self.log_message("refused: %s", refusal.message)
            self._answer(refusal.status, {"message": refusal.message})

    def log_message(self, format: str, *args: Any) -> None:  # noqa: A002 -- the standard library's name
        sys.stderr.write(f"update-sidecar: {format % args}\n")


def main() -> None:
    server = ThreadingHTTPServer(("0.0.0.0", LISTEN_PORT), UpdateSidecarHandler)  # noqa: S104
    sys.stderr.write(f"update-sidecar: serving on {LISTEN_PORT}, state {STATE_DIRECTORY}\n")
    server.serve_forever()


if __name__ == "__main__":
    main()
