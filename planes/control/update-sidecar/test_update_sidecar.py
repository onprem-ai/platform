"""The update-sidecar's tests: standard library only, like the sidecar.

    python3 -m unittest planes/control/update-sidecar/test_update_sidecar.py

A fake distribution service and a fake container-admission-control run on loopback ports in
threads; the sidecar's own HTTP server runs the same way, so every test drives the real
request path.
"""

from __future__ import annotations

import hashlib
import http.client
import json
import tempfile
import threading
import unittest
from datetime import UTC, datetime, timedelta
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from pathlib import Path
from typing import Any

import update_sidecar

TARGET = "3.3.0-rc.2"
REQUEST_ID = "0b7f7a3c-9a9e-4b1e-8f0e-2d9c3a1b4c5d"
JOB_DIGEST = "sha256:" + "c" * 64


def manifest_bytes(release: str = TARGET, images: list[dict[str, str]] | None = None) -> bytes:
    if images is None:
        images = [
            {"component": "backend", "reference": "r/backend:v" + release, "digest": "sha256:" + "a" * 64},
            {"component": "update-job", "reference": "r/update-job:v" + release, "digest": JOB_DIGEST},
        ]
    return json.dumps({"release": release, "images": images}).encode()


class _Recorder(BaseHTTPRequestHandler):
    """A loopback server whose answers the test sets; records every request."""

    answers: dict[tuple[str, str], tuple[int, bytes]] = {}
    seen: list[tuple[str, str, Any]] = []

    def _handle(self) -> None:
        length = int(self.headers.get("Content-Length") or 0)
        body = json.loads(self.rfile.read(length)) if length else None
        type(self).seen.append((self.command, self.path, body))
        status, payload = type(self).answers.get((self.command, self.path), (404, b'{"message":"not here"}'))
        self.send_response(status)
        self.send_header("Content-Type", "application/json")
        self.send_header("Content-Length", str(len(payload)))
        self.end_headers()
        self.wfile.write(payload)

    do_GET = do_POST = _handle

    def log_message(self, format: str, *args: Any) -> None:  # noqa: A002
        return


def _serve(handler: type[BaseHTTPRequestHandler]) -> ThreadingHTTPServer:
    server = ThreadingHTTPServer(("127.0.0.1", 0), handler)
    threading.Thread(target=server.serve_forever, daemon=True).start()
    return server


class UpdateSidecarTest(unittest.TestCase):
    def setUp(self) -> None:
        self.distribution_handler = type("Distribution", (_Recorder,), {"answers": {}, "seen": []})
        self.proxy_handler = type("Proxy", (_Recorder,), {"answers": {}, "seen": []})
        self.distribution = _serve(self.distribution_handler)
        self.proxy = _serve(self.proxy_handler)
        self.sidecar = _serve(update_sidecar.UpdateSidecarHandler)
        self.state = Path(tempfile.mkdtemp())
        self._saved = (
            update_sidecar.DISTRIBUTION_BASE_URL,
            update_sidecar.CONTAINER_ADMISSION_CONTROL,
            update_sidecar.STATE_DIRECTORY,
        )
        update_sidecar.DISTRIBUTION_BASE_URL = f"http://127.0.0.1:{self.distribution.server_port}"
        update_sidecar.CONTAINER_ADMISSION_CONTROL = f"127.0.0.1:{self.proxy.server_port}"
        update_sidecar.STATE_DIRECTORY = self.state

    def tearDown(self) -> None:
        for server in (self.distribution, self.proxy, self.sidecar):
            server.shutdown()
            server.server_close()
        (
            update_sidecar.DISTRIBUTION_BASE_URL,
            update_sidecar.CONTAINER_ADMISSION_CONTROL,
            update_sidecar.STATE_DIRECTORY,
        ) = self._saved

    def request(self, method: str, path: str, body: Any = None) -> tuple[int, dict[str, Any]]:
        connection = http.client.HTTPConnection("127.0.0.1", self.sidecar.server_port, timeout=10)
        payload = json.dumps(body).encode() if body is not None else None
        connection.request(method, path, body=payload, headers={"Content-Type": "application/json"})
        response = connection.getresponse()
        answer = json.loads(response.read())
        connection.close()
        return response.status, answer

    def publish(self, manifest: bytes) -> str:
        self.distribution_handler.answers[
            ("GET", f"/v1/downloads/platform/releases/v{TARGET}/manifest.json")
        ] = (200, manifest)
        return hashlib.sha256(manifest).hexdigest()

    def start_body(self, manifest_sha256: str) -> dict[str, str]:
        return {"target_release": TARGET, "manifest_sha256": manifest_sha256, "update_request_id": REQUEST_ID}

    def test_it_starts_the_update_job_the_release_names(self) -> None:
        manifest_sha256 = self.publish(manifest_bytes())
        self.proxy_handler.answers[("POST", "/update-jobs/create")] = (201, b'{"Id":"aaaaaaaaaaaa1111"}')
        self.proxy_handler.answers[("POST", "/update-jobs/aaaaaaaaaaaa1111/start")] = (204, b"")

        status, answer = self.request(
            "POST", "/api/v1/control-plane-updates/start-update-job", self.start_body(manifest_sha256)
        )

        self.assertEqual((status, answer), (201, {"update_job_container_id": "aaaaaaaaaaaa1111"}))
        self.assertEqual(
            self.proxy_handler.seen[0],
            (
                "POST",
                "/update-jobs/create",
                {
                    "image_digest": JOB_DIGEST,
                    "target_release": TARGET,
                    "manifest_sha256": manifest_sha256,
                    "update_request_id": REQUEST_ID,
                },
            ),
        )
        self.assertEqual(self.proxy_handler.seen[1][:2], ("POST", "/update-jobs/aaaaaaaaaaaa1111/start"))
        # It writes nothing: the state directory is the update-job's.
        self.assertEqual(list(self.state.iterdir()), [])

    def test_a_manifest_that_is_not_the_checked_one_starts_nothing(self) -> None:
        self.publish(manifest_bytes())
        status, answer = self.request(
            "POST", "/api/v1/control-plane-updates/start-update-job", self.start_body("f" * 64)
        )
        self.assertEqual(status, 409)
        self.assertIn("does not match the one the control plane checked", answer["message"])
        self.assertEqual(self.proxy_handler.seen, [])

    def test_a_release_without_exactly_one_update_job_starts_nothing(self) -> None:
        for images in ([], [{"component": "update-job", "digest": JOB_DIGEST}] * 2):
            with self.subTest(images=len(images)):
                manifest_sha256 = self.publish(manifest_bytes(images=images))
                status, answer = self.request(
                    "POST", "/api/v1/control-plane-updates/start-update-job", self.start_body(manifest_sha256)
                )
                self.assertEqual(status, 409)
                self.assertIn(f"names {len(images)} update-job images", answer["message"])
        self.assertEqual(self.proxy_handler.seen, [])

    def test_the_distribution_services_refusal_is_passed_on_whole(self) -> None:
        status, answer = self.request(
            "POST", "/api/v1/control-plane-updates/start-update-job", self.start_body("f" * 64)
        )
        self.assertEqual(status, 502)
        self.assertIn("answered HTTP 404", answer["message"])
        self.assertIn("not here", answer["message"])

    def test_the_proxys_refusal_is_passed_on_whole(self) -> None:
        manifest_sha256 = self.publish(manifest_bytes())
        self.proxy_handler.answers[("POST", "/update-jobs/create")] = (
            502,
            b'{"message":"Docker refused pulling x (HTTP 502): ___probe___ manifest unknown"}',
        )
        status, answer = self.request(
            "POST", "/api/v1/control-plane-updates/start-update-job", self.start_body(manifest_sha256)
        )
        self.assertEqual(status, 502)
        self.assertIn("___probe___ manifest unknown", answer["message"])

    def test_a_request_outside_its_shape_is_refused(self) -> None:
        good = self.start_body("a" * 64)
        cases = {
            "an extra field": {**good, "image_digest": JOB_DIGEST},
            "a missing field": {k: v for k, v in good.items() if k != "update_request_id"},
            "a release that is not one": {**good, "target_release": "latest"},
            "a short sha256": {**good, "manifest_sha256": "abc"},
            "a request id that is no uuid": {**good, "update_request_id": "../x"},
        }
        for name, body in cases.items():
            with self.subTest(name):
                status, _ = self.request("POST", "/api/v1/control-plane-updates/start-update-job", body)
                self.assertEqual(status, 400)
        self.assertEqual(self.distribution_handler.seen, [])
        self.assertEqual(self.proxy_handler.seen, [])

    def test_the_status_reads_the_state_directory_and_the_running_job(self) -> None:
        (self.state / "installed-release").mkdir()
        (self.state / "installed-release" / "release.json").write_text(json.dumps({"release": "3.3.0-rc.1", "manifest_sha256": "a" * 64}))
        (self.state / "update-status.json").write_text(
            json.dumps({"update_request_id": REQUEST_ID, "phase": "verifying", "message": "Waiting."})
        )
        self.proxy_handler.answers[("GET", f"/update-jobs/by-request/{REQUEST_ID}")] = (
            200,
            json.dumps({"State": {"Running": True, "ExitCode": 0}}).encode(),
        )
        status, answer = self.request("GET", "/api/v1/control-plane-updates/read-status")
        self.assertEqual(status, 200)
        self.assertEqual(answer["installed"]["release"], "3.3.0-rc.1")
        self.assertEqual(answer["update_status"]["phase"], "verifying")
        self.assertEqual(answer["update_job"], {"update_request_id": REQUEST_ID, "running": True, "exit_code": 0})

    def test_a_queued_update_reports_its_job_and_the_last_lines_of_its_log(self) -> None:
        (self.state / "update-status.json").write_text(
            json.dumps({"update_request_id": REQUEST_ID, "phase": "queued", "message": "Waits."})
        )
        (self.state / "updates").mkdir()
        lines = "\n".join(f"line {n}" for n in range(1, 8)) + "\n\n"
        (self.state / "updates" / f"{REQUEST_ID}.log").write_text(lines)
        self.proxy_handler.answers[("GET", f"/update-jobs/by-request/{REQUEST_ID}")] = (
            200,
            json.dumps({"State": {"Running": False, "ExitCode": 137}}).encode(),
        )
        status, answer = self.request("GET", "/api/v1/control-plane-updates/read-status")
        self.assertEqual(status, 200)
        self.assertEqual(answer["update_job"], {"update_request_id": REQUEST_ID, "running": False, "exit_code": 137})
        self.assertEqual(answer["update_log_tail"], "line 3 | line 4 | line 5 | line 6 | line 7")

    def _proxy_restarts(self, phase: str, minutes_ago: float) -> None:
        """The update is in this phase since minutes_ago, and the proxy does not answer."""
        written = datetime.now(UTC) - timedelta(minutes=minutes_ago)
        (self.state / "update-status.json").write_text(
            json.dumps({
                "update_request_id": REQUEST_ID, "phase": phase, "message": "Waiting.",
                "updated_at": written.strftime("%Y-%m-%dT%H:%M:%SZ"),
            })
        )
        self.proxy.shutdown()
        self.proxy.server_close()

    def test_a_proxy_that_restarts_with_the_update_is_reported_restarting_with_its_deadline(self) -> None:
        # The update-job recreates the container-admission-control while it switches:
        # that silence is the restart, so the job is running and restarting until a
        # time the status names.
        self._proxy_restarts("verifying", minutes_ago=3)
        status, answer = self.request("GET", "/api/v1/control-plane-updates/read-status")
        self.assertEqual(status, 200)
        job = answer["update_job"]
        self.assertEqual((job["update_request_id"], job["running"]), (REQUEST_ID, True))
        until = datetime.fromisoformat(job["restarting_until"])
        expected = datetime.now(UTC) - timedelta(minutes=3) + update_sidecar.RESTART_DEADLINE
        self.assertLess(abs((until - expected).total_seconds()), 5)

    def test_a_restart_past_its_deadline_is_a_failure_with_the_updates_log(self) -> None:
        (self.state / "updates").mkdir()
        (self.state / "updates" / f"{REQUEST_ID}.log").write_text("___probe___ backend unhealthy\n")
        self._proxy_restarts("verifying", minutes_ago=31)
        status, answer = self.request("GET", "/api/v1/control-plane-updates/read-status")
        self.assertEqual(status, 502)
        self.assertIn("did not come back from the update", answer["message"])
        self.assertIn("longer than the 30 minutes", answer["message"])
        self.assertIn("___probe___ backend unhealthy", answer["message"])

    def test_a_silent_proxy_outside_a_restart_is_a_failure(self) -> None:
        self._proxy_restarts("downloading", minutes_ago=1)
        status, answer = self.request("GET", "/api/v1/control-plane-updates/read-status")
        self.assertEqual(status, 502)
        self.assertIn("could not reach the container-admission-control", answer["message"])

    def test_a_proxy_that_answers_with_a_failure_is_still_passed_on(self) -> None:
        (self.state / "update-status.json").write_text(
            json.dumps({"update_request_id": REQUEST_ID, "phase": "verifying", "message": "Waiting."})
        )
        self.proxy_handler.answers[("GET", f"/update-jobs/by-request/{REQUEST_ID}")] = (
            500,
            b'{"message":"___probe___ Docker failed"}',
        )
        status, answer = self.request("GET", "/api/v1/control-plane-updates/read-status")
        self.assertEqual(status, 502)
        self.assertIn("___probe___ Docker failed", answer["message"])

    def test_a_fresh_install_has_nothing_to_report(self) -> None:
        status, answer = self.request("GET", "/api/v1/control-plane-updates/read-status")
        self.assertEqual(
            (status, answer),
            (200, {"installed": None, "update_status": None, "update_status_error": None, "update_job": None, "update_log_tail": None}),
        )

    def test_an_unreadable_status_file_is_said_so(self) -> None:
        (self.state / "update-status.json").write_text("{not json")
        status, answer = self.request("GET", "/api/v1/control-plane-updates/read-status")
        # The rest of the answer stays readable, so the page can say how to go on.
        self.assertEqual(status, 200)
        self.assertIsNone(answer["update_status"])
        self.assertIn("update-status.json in the state directory is not readable", answer["update_status_error"])


if __name__ == "__main__":
    unittest.main()
