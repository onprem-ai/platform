"""The cached file sets of content kind benchmarks reach every programmatic path: the
inventory's response schema in the OpenAPI document, which the MCP endpoint reads its
operations and their schemas from."""

from pathlib import Path

import pytest

from control_plane.config import settings


def test_the_inventory_schema_lists_benchmark_file_sets_beside_model_weights(
    tmp_path: Path, monkeypatch: pytest.MonkeyPatch
) -> None:
    session_secret_path = tmp_path / "session-key"
    session_secret_path.write_text("___probe___-session-secret", encoding="utf-8")
    monkeypatch.setattr(settings, "session_secret_file", str(session_secret_path))
    from control_plane import main

    schemas = main.fastapi_app.openapi()["components"]["schemas"]
    inventory = schemas["InferenceNodeModelArtifactInventory"]["properties"]
    assert {"model_weights_by_id", "benchmark_file_sets_by_id", "benchmark_file_set_keys"} <= set(inventory)
    status = schemas["BenchmarkFileSetStatus"]["properties"]
    assert {"cache_key", "provider", "phase", "size_bytes", "display_state", "usage"} <= set(status)
