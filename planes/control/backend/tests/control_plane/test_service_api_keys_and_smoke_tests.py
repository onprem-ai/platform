"""The service API gateway key manager and the smoke test's request building."""

import re

import pytest

from control_plane.ai_deploy_profiles import AiDeployApiEntry, AiDeployApis
from control_plane.service_api_keys import (
    SERVICE_API_KEYS,
    SYSTEM_USER_ID,
    ServiceApiKeyManager,
    service_api_key_name,
)
from control_plane.smoke_tests import build_smoke_test_request


def _api_entry(kind: str = "openai", **overrides: object) -> AiDeployApiEntry:
    """One API of the given kind, overridable field by field; a passthrough API
    defaults to the path_prefix '/{routing_model_id}'."""
    fields: dict[str, object] = {
        "container": "inference",
        "port": 8080,
        "endpoints": ["POST /v1/chat/completions"],
    }
    if kind == "passthrough":
        fields["path_prefix"] = "/{routing_model_id}"
    fields.update(overrides)
    apis = AiDeployApis.model_validate(
        {
            "routing_model_id": "___probe___-model",
            kind: [fields] if kind == "passthrough" else fields,
        }
    )
    (entry,) = apis.entries()
    return entry


@pytest.fixture(autouse=True)
def _config_encryption_secret(tmp_path, monkeypatch):
    """The stored copies are keyed by a per-test secret, never a real one."""
    from control_plane.config import settings

    secret_path = tmp_path / "config-encryption-key"
    secret_path.write_text("test-only-encryption-secret", encoding="utf-8")
    monkeypatch.setattr(settings, "config_encryption_key_file", str(secret_path))


class TestServiceApiKeyManager:
    async def _sessions(self, tmp_path):
        from tests.control_plane.sqlite_test_engine import create_sqlite_sessions
        from pathlib import Path

        return await create_sqlite_sessions(Path(tmp_path) / "keys.sqlite")

    async def test_a_key_exists_for_every_registered_service(self, tmp_path):
        engine, sessions = await self._sessions(tmp_path)
        try:
            manager = ServiceApiKeyManager()
            await manager.ensure_service_keys(sessions)
            for service in SERVICE_API_KEYS:
                key = manager.key_for(service)
                assert re.fullmatch(r"onprem-gw-[A-Za-z0-9]{32}", key), service
            assert "smoke-test" in SERVICE_API_KEYS
            assert "playground" in SERVICE_API_KEYS
        finally:
            await engine.dispose()

    async def test_the_key_is_stable_across_restarts(self, tmp_path):
        """A second manager reuses the stored secret: the key survives restarts."""
        engine, sessions = await self._sessions(tmp_path)
        try:
            first = ServiceApiKeyManager()
            await first.ensure_service_keys(sessions)
            secret = first.key_for("smoke-test")

            second = ServiceApiKeyManager()
            await second.ensure_service_keys(sessions)
            assert second.key_for("smoke-test") == secret, (
                "the stored copy must be reused, not a fresh key"
            )
        finally:
            await engine.dispose()

    async def test_rotation_replaces_the_secret_and_the_stored_copy(self, tmp_path):
        engine, sessions = await self._sessions(tmp_path)
        try:
            manager = ServiceApiKeyManager()
            await manager.ensure_service_keys(sessions)
            first = manager.key_for("smoke-test")
            await manager.rotate("smoke-test", sessions)
            assert manager.key_for("smoke-test") != first

            # The rotated key is the one a fresh manager reads back.
            fresh = ServiceApiKeyManager()
            await fresh.ensure_service_keys(sessions)
            assert fresh.key_for("smoke-test") == manager.key_for("smoke-test")
        finally:
            await engine.dispose()

    async def test_an_unknown_service_is_refused(self, tmp_path):
        engine, sessions = await self._sessions(tmp_path)
        try:
            manager = ServiceApiKeyManager()
            with pytest.raises(ValueError, match="not a registered service API gateway key"):
                await manager.rotate("not-a-service", sessions)
        finally:
            await engine.dispose()

    async def test_the_rows_are_the_system_users_and_carry_stored_copies(
        self, tmp_path
    ):
        from sqlalchemy import select
        from control_plane.models import ApiGatewayKeyRow

        engine, sessions = await self._sessions(tmp_path)
        try:
            for _ in range(2):
                manager = ServiceApiKeyManager()
                await manager.ensure_service_keys(sessions)
            async with sessions() as session:
                rows = (
                    (await session.execute(select(ApiGatewayKeyRow))).scalars().all()
                )
            by_name = {row.name: row for row in rows}
            assert set(by_name) == {service_api_key_name(s) for s in SERVICE_API_KEYS}
            for name, row in by_name.items():
                assert row.created_by_user_id == SYSTEM_USER_ID, name
                assert row.encrypted_secret_value is not None, (
                    f"{name} must store its secret for restart reuse and reveal"
                )
        finally:
            await engine.dispose()


class TestBuildSmokeTestRequest:
    def test_the_openai_default_is_the_old_probes_payload(self):
        request = build_smoke_test_request(
            _api_entry(), routing_model_id="qwen3.8-27b"
        )
        assert request is not None
        assert request.request_target == "default:openai"
        assert request.path == "/v1/chat/completions"
        assert request.body == {
            "model": "qwen3.8-27b",
            "messages": [{"role": "user", "content": "say hello in one word"}],
            "max_tokens": 5,
            "temperature": 0,
            "stream": False,
        }

    def test_the_anthropic_default_runs_when_openai_is_absent(self):
        request = build_smoke_test_request(
            _api_entry("anthropic", endpoints=["POST /v1/messages"]),
            routing_model_id="glm-5-2",
        )
        assert request is not None
        assert request.request_target == "default:anthropic"
        assert request.path == "/v1/messages"
        assert request.headers["anthropic-version"] == "2023-06-01"
        assert request.body["model"] == "glm-5-2"
        assert request.body["max_tokens"] == 5

    def test_openai_is_preferred_over_anthropic_when_both_exist(self):
        request = build_smoke_test_request(
            _api_entry(
                endpoints=["POST /v1/messages", "POST /v1/chat/completions"]
            ),
            routing_model_id="m",
        )
        assert request is not None
        assert request.request_target == "default:openai"

    def test_an_openai_embeddings_api_gets_the_default_embedding(self):
        request = build_smoke_test_request(
            _api_entry(endpoints=["POST /v1/embeddings", "GET /v1/models"]),
            routing_model_id="qwen3-vl-embedding-2b",
        )
        assert request is not None
        assert request.request_target == "default:openai-embeddings"
        assert request.path == "/v1/embeddings"
        assert request.headers == {}
        assert request.body == {"model": "qwen3-vl-embedding-2b", "input": "hello"}

    def test_chat_completions_win_over_embeddings_on_one_openai_api(self):
        request = build_smoke_test_request(
            _api_entry(endpoints=["POST /v1/embeddings", "POST /v1/chat/completions"]),
            routing_model_id="m",
        )
        assert request is not None
        assert request.request_target == "default:openai"

    def test_an_anthropic_api_listing_embeddings_gets_no_embeddings_default(self):
        """/v1/embeddings is an OpenAI API path: the Anthropic API has no such default."""
        request = build_smoke_test_request(
            _api_entry("anthropic", endpoints=["POST /v1/embeddings"]),
            routing_model_id="m",
        )
        assert request is None

    def test_a_declared_smoke_test_targets_the_embeddings_endpoint(self):
        request = build_smoke_test_request(
            _api_entry(
                endpoints=["POST /v1/embeddings"],
                smoke_test={
                    "request": {"headers": {}, "body": {"input": ["a photo of a cat"]}},
                    "expect": {"status": 200},
                },
            ),
            routing_model_id="svc-embed",
        )
        assert request is not None
        assert request.request_target == "declared:/v1/embeddings"
        assert request.path == "/v1/embeddings"
        assert request.body == {"input": ["a photo of a cat"], "model": "svc-embed"}

    def test_a_passthrough_api_without_a_smoke_test_is_skipped(self):
        request = build_smoke_test_request(
            _api_entry("passthrough", endpoints=["POST /layout-parsing"]),
            routing_model_id="paddleocr-vl",
        )
        assert request is None

    def test_a_declared_smoke_test_wins_and_targets_the_openai_surface(self):
        request = build_smoke_test_request(
            _api_entry(
                smoke_test={
                    "request": {
                        "headers": {"Content-Type": "application/json"},
                        "body": {"messages": [{"role": "user", "content": "hi"}]},
                    },
                    "expect": {"status": 200},
                }
            ),
            routing_model_id="svc-model",
        )
        assert request is not None
        assert request.request_target == "declared:/v1/chat/completions"
        assert request.path == "/v1/chat/completions"
        # The model name is injected: it is this service's own label.
        assert request.body["model"] == "svc-model"

    def test_a_declared_smoke_test_on_a_passthrough_api_targets_its_one_endpoint(self):
        request = build_smoke_test_request(
            _api_entry(
                "passthrough",
                endpoints=["POST /layout-parsing"],
                smoke_test={
                    "request": {
                        "headers": {"Content-Type": "application/json"},
                        "body": {"file": "iVBORw0KGgo=", "fileType": 1},
                    },
                    "expect": {"status": 200},
                },
            ),
            routing_model_id="paddleocr-vl",
        )
        assert request is not None
        assert request.request_target == "declared:/paddleocr-vl/layout-parsing"
        assert request.path == "/paddleocr-vl/layout-parsing"
        # No model injection on a passthrough API: its request shape is its own.
        assert "model" not in request.body

    def test_a_declared_smoke_test_targets_the_rendered_path_prefix_and_the_endpoint(self):
        """The endpoint is relative to the path_prefix, also when it starts with /v1:
        the request goes through the passthrough path, never the body-routed /v1 path,
        which needs a model field the passthrough API's body does not carry."""
        smoke_test = {
            "request": {"headers": {}, "body": {"prompt": "a red fox"}},
            "expect": {"status": 200},
        }
        request = build_smoke_test_request(
            _api_entry(
                "passthrough",
                path_prefix="/{routing_model_id}/images",
                endpoints=["POST /v1/images/generations"],
                smoke_test=smoke_test,
            ),
            routing_model_id="z-image-prod",
        )
        assert request is not None
        assert request.path == "/z-image-prod/images/v1/images/generations"
        assert request.request_target == "declared:/z-image-prod/images/v1/images/generations"
        assert request.body == {"prompt": "a red fox"}

        literal = build_smoke_test_request(
            _api_entry(
                "passthrough",
                path_prefix="/ocr",
                endpoints=["POST /parse"],
                smoke_test=smoke_test,
            ),
            routing_model_id="z-image-prod",
        )
        assert literal is not None
        assert literal.path == "/ocr/parse"

    def test_a_declared_smoke_test_on_a_passthrough_api_with_two_endpoints_is_skipped(self):
        request = build_smoke_test_request(
            _api_entry(
                "passthrough",
                endpoints=["POST /parse", "POST /layout"],
                smoke_test={
                    "request": {"headers": {}, "body": {}},
                    "expect": {"status": 200},
                },
            ),
            routing_model_id="m",
        )
        assert request is None


class TestOneSmokeTestPerService:
    """The enumeration rule: one model, one check, on the main API."""

    def _target(self, *entries: AiDeployApiEntry):
        from control_plane.smoke_tests import _ServiceTarget

        return _ServiceTarget(
            inference_service_id="svc-1",
            routing_model_id="m",
            model_catalog_id="catalog",
            deploy_profile_path="profile",
            api_entries=list(entries),
        )

    def _runner(self):
        from control_plane.smoke_tests import SmokeTestRunner

        return SmokeTestRunner(service_api_keys=None)

    def test_a_two_surface_profile_is_checked_once_on_its_main_api(self):
        requests = self._runner()._requests_for(
            self._target(
                _api_entry(endpoints=["POST /v1/chat/completions"]),
                _api_entry("anthropic", endpoints=["POST /v1/messages"]),
            )
        )
        # The OpenAI entry is the main one (first in every two-surface
        # profile), and the Anthropic surface is reachable but not checked.
        assert [request.request_target for request in requests] == ["default:openai"]

    def test_the_main_entrys_declared_smoke_test_is_the_one_check(self):
        requests = self._runner()._requests_for(
            self._target(
                _api_entry(
                    "passthrough",
                    endpoints=["POST /layout-parsing"],
                    smoke_test={
                        "request": {
                            "headers": {"Content-Type": "application/json"},
                            "body": {"file": "iVBORw0KGgo=", "fileType": 1},
                        },
                        "expect": {"status": 200},
                    },
                )
            )
        )
        # The path_prefix '/{routing_model_id}' is filled in with the routing model id,
        # the name clients call.
        assert [request.request_target for request in requests] == [
            "declared:/m/layout-parsing"
        ]

    def test_a_service_without_apis_answers_no_requests(self):
        assert self._runner()._requests_for(self._target()) == []


class TestSmokeTestSeries:
    """The VictoriaMetrics samples one check writes."""

    def _target(self):
        from control_plane.smoke_tests import _ServiceTarget

        return _ServiceTarget(
            inference_service_id="svc-1",
            routing_model_id="m",
            model_catalog_id="catalog",
            deploy_profile_path="profile",
        )

    def _request(self):
        from control_plane.smoke_tests import SmokeTestRequest

        return SmokeTestRequest(
            request_target="default:openai", path="/v1/chat/completions", headers={}, body={}
        )

    def _outcome(self, **fields):
        from datetime import UTC, datetime

        from control_plane.smoke_tests import SmokeTestOutcome

        values = {
            "checked_at": datetime(2026, 9, 30, 12, 0, tzinfo=UTC),
            "ok": False,
            "status_code": 503,
            "latency_ms": 4,
            "reason": "model_not_available",
            "error_message": "HTTP 503: busy",
        }
        values.update(fields)
        return SmokeTestOutcome(**values)

    def test_a_failed_answered_check_writes_every_series_with_its_reason_and_moment(self):
        from control_plane.smoke_tests import victoria_metrics_payload

        payload = victoria_metrics_payload(self._target(), self._request(), self._outcome())
        labels = (
            '{inference_service_id="svc-1",routing_model_id="m",'
            'request_target="default:openai",reason="model_not_available"}'
        )
        # The check's own moment, in milliseconds: a sample held back while the
        # store was down still lands where the check ran.
        stamp = "1790769600000"
        assert payload.splitlines() == [
            f"onprem_ai_control_plane_smoke_test_ok{labels} 0 {stamp}",
            f"onprem_ai_control_plane_smoke_test_latency_seconds{labels} 0.004 {stamp}",
            f"onprem_ai_control_plane_smoke_test_status_code{labels} 503 {stamp}",
        ]

    def test_a_passing_check_carries_no_reason_label(self):
        from control_plane.smoke_tests import victoria_metrics_payload

        payload = victoria_metrics_payload(
            self._target(),
            self._request(),
            self._outcome(ok=True, status_code=200, reason=None, error_message=None),
        )
        assert "reason=" not in payload
        assert payload.startswith(
            'onprem_ai_control_plane_smoke_test_ok{inference_service_id="svc-1",routing_model_id="m",'
            'request_target="default:openai"} 1 '
        )

    def test_a_check_without_a_response_writes_neither_status_code_nor_latency(self):
        from control_plane.smoke_tests import victoria_metrics_payload

        payload = victoria_metrics_payload(
            self._target(),
            self._request(),
            self._outcome(
                status_code=None,
                latency_ms=None,
                reason="timeout",
                error_message="ReadTimeout: timed out",
            ),
        )
        # No response has no status code and no response time: absent is the truth,
        # never an invented 0 that reads as a fast answer.
        assert "onprem_ai_control_plane_smoke_test_status_code" not in payload
        assert "onprem_ai_control_plane_smoke_test_latency_seconds" not in payload
        assert 'reason="timeout"' in payload

    def test_label_values_are_escaped(self):
        from control_plane.smoke_tests import SmokeTestRequest, victoria_metrics_payload

        payload = victoria_metrics_payload(
            self._target(),
            SmokeTestRequest(
                request_target='declared:/a"b\\c', path="/x", headers={}, body={}
            ),
            self._outcome(),
        )
        assert 'request_target="declared:/a\\"b\\\\c"' in payload
