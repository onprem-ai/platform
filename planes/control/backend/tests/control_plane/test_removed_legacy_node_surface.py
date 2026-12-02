"""Regression coverage for the retired Kubernetes-shaped inference node description.

`/api/nodes` answered with a second description of the same inference node: a `name`
that was really the row id, an `os_hostname` to tell it apart, schedulability copied
from a kubelet, a `kubelet_version`, and an `is_current` flag that was computed as
"connected" and claimed to identify one node in a plane where every instance is
interchangeable. The control plane now answers with its own `InferenceNodeResponse`
on HTTP and on the `inference_node_inventory` channel, so the version an operator
reads is `lifecycle_manager_version` -- the version the inference node itself
reported -- on both paths.
"""

from collections.abc import AsyncIterator
from pathlib import Path

import pytest
import uuid
from httpx import ASGITransport, AsyncClient

from control_plane.auth import require_user
from control_plane.config import settings
from control_plane.inference_nodes import InferenceNodeResponse
from tests.control_plane.accounts import account
from control_plane.permissions import Role


@pytest.fixture
async def control_plane_api(
    tmp_path: Path,
    monkeypatch: pytest.MonkeyPatch,
) -> AsyncIterator[AsyncClient]:
    session_secret_path = tmp_path / "session-key"
    session_secret_path.write_text("test-session-secret", encoding="utf-8")
    monkeypatch.setattr(settings, "session_secret_file", str(session_secret_path))

    from control_plane.main import app, fastapi_app

    fastapi_app.dependency_overrides[require_user] = lambda: account("admin", Role.ADMINISTRATOR, user_id=uuid.uuid4())
    async with AsyncClient(
        transport=ASGITransport(app=app),
        base_url="http://test",
    ) as client:
        yield client
    fastapi_app.dependency_overrides.clear()


@pytest.mark.asyncio
async def test_the_retired_node_route_is_not_served(control_plane_api: AsyncClient) -> None:
    response = await control_plane_api.get("/api/nodes")

    assert response.status_code == 404


def test_the_retired_node_route_is_absent_from_openapi() -> None:
    from control_plane.main import fastapi_app

    assert not [path for path in fastapi_app.openapi()["paths"] if path == "/api/nodes"]


@pytest.mark.parametrize("retired_name", ["LegacyNodeResponse", "read_legacy_inference_nodes"])
def test_the_retired_converter_is_gone(retired_name: str) -> None:
    """One description of an inference node, named the same way everywhere.

    The legacy shape had no `internal_ip`, `os_image`, or `kubelet_version` to fill, so
    its converters hardcoded them; leaving the class behind would have invited a second
    reader to trust those fields again.
    """
    from control_plane import inference_nodes

    assert not hasattr(inference_nodes, retired_name)


def test_the_version_an_operator_reads_is_the_one_the_inference_node_reported() -> None:
    """`agent_version` named a component that no longer exists; the contract calls the
    version the node reports `lifecycle_manager_version`, and so does everything else."""
    fields = InferenceNodeResponse.model_fields

    assert "lifecycle_manager_version" in fields
    assert not [name for name in fields if "agent" in name]


@pytest.mark.parametrize(
    "source",
    [
        Path(__file__).resolve().parents[2] / "control_plane" / "socketio_server.py",
        Path(__file__).resolve().parents[2] / "control_plane" / "inference_nodes.py",
    ],
)
def test_the_retired_field_names_are_absent(source: Path) -> None:
    """`is_current`, `gpu_count`, and `agent_version` were fields of the retired shape.

    `gpu_count` is not banned outright: an inference service replica legitimately asks
    for a number of GPUs. These are the two modules that described the node itself.
    """
    text = source.read_text(encoding="utf-8")

    for retired_field in ("is_current", "agent_version", "os_hostname", "kubelet_version"):
        assert retired_field not in text, f"{source.name} still carries {retired_field}"
