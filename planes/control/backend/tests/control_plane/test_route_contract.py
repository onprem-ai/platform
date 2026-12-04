"""Canonical HTTP paths for the control-plane application."""

from pathlib import Path

import pytest

from control_plane.config import settings


def test_canonical_and_removed_paths(tmp_path: Path, monkeypatch: pytest.MonkeyPatch) -> None:
    session_secret_path = tmp_path / "session-key"
    session_secret_path.write_text("test-session-secret", encoding="utf-8")
    monkeypatch.setattr(settings, "session_secret_file", str(session_secret_path))

    from control_plane.main import fastapi_app

    mounted_routes = []
    for route in fastapi_app.routes:
        included_router = getattr(route, "original_router", None)
        mounted_routes.extend(included_router.routes if included_router is not None else [route])
    routes = {
        (method, route.path)
        for route in mounted_routes
        for method in (getattr(route, "methods", None) or set())
    }

    expected = {
        ("GET", "/api/version"),
        ("GET", "/api/control-plane/status"),
        ("GET", "/health"),
        ("GET", "/api/v1/control-plane/software-updates/available"),
        ("GET", "/api/v1/control-plane/software-updates/status"),
        ("POST", "/api/v1/control-plane/request-software-update"),
        ("GET", "/api/v1/model-catalog/deploy-profiles/list"),
        ("GET", "/api/v1/model-catalog/deploy-profiles/get"),
        ("GET", "/api/v1/model-catalog/deploy-profiles/performance-benchmarks/get"),
        ("GET", "/api/v1/model-catalog/deploy-profiles/embedding-benchmarks/get"),
        ("GET", "/api/v1/model-catalog/deploy-profiles/ocr-benchmarks/get"),
        ("GET", "/api/v1/model-catalog/deploy-profiles/decision-benchmarks/get"),
        ("GET", "/api/v1/model-catalog/deploy-profiles/agentic-benchmarks/get"),
        ("GET", "/api/v1/model-catalog/deploy-profiles/document/get"),
        ("GET", "/api/v1/model-catalog/deploy-profiles/list-files"),
        ("GET", "/api/v1/model-catalog/deploy-profiles/read-file"),
        ("GET", "/api/v1/model-catalog/catalogs/list"),
        ("POST", "/api/v1/model-catalog/catalogs/add"),
        ("POST", "/api/v1/model-catalog/catalogs/remove"),
        ("POST", "/api/v1/model-catalog/catalogs/fetch-updates"),
        ("POST", "/api/v1/model-catalog/catalogs/check-updates"),
        ("POST", "/api/v1/model-catalog/catalogs/check-all-updates"),
        ("POST", "/api/v1/model-catalog/catalogs/update"),
        ("GET", "/api/v1/model-catalog/catalogs/git-access"),
        ("GET", "/api/v1/inference-nodes/list"),
        ("POST", "/api/v1/inference-nodes/set-administrative-state"),
        ("POST", "/api/v1/inference-nodes/set-nickname"),
        ("POST", "/api/v1/inference-nodes/join-tokens/create"),
        ("POST", "/api/v1/inference-nodes/cached-file-set-directory/change"),
        ("POST", "/api/v1/inference-nodes/restart"),
        ("POST", "/api/v1/inference-nodes/containers/inspect"),
        ("GET", "/api/v1/inference-nodes/model-artifacts/list"),
        ("POST", "/api/v1/inference-nodes/model-artifacts/request-download"),
        ("POST", "/api/v1/inference-nodes/cached-file-sets/remove"),
        ("POST", "/api/v1/inference-nodes/cached-file-sets/retry"),
        ("POST", "/api/v1/inference-nodes/model-artifacts/model-images/remove"),
        ("POST", "/api/v1/inference-nodes/model-artifacts/model-images/retry"),
        ("POST", "/api/v1/inference-nodes/model-artifacts/deploy-profiles/remove"),
        ("POST", "/api/v1/inference-services/begin-deploy"),
        ("POST", "/api/v1/inference-services/deploy"),
        ("POST", "/api/v1/inference-services/set-replicas"),
        ("POST", "/api/v1/inference-services/propose-replica-placement"),
        ("GET", "/api/v1/inference-services/list"),
        ("POST", "/api/v1/inference-services/get"),
        ("POST", "/api/v1/inference-services/undeploy"),
        ("POST", "/api/v1/inference-services/replicas/restart"),
        ("POST", "/api/v1/inference-services/replicas/retry"),
        ("POST", "/api/v1/error-reports/list"),
        ("POST", "/api/v1/error-reports/get"),
        ("POST", "/api/v1/error-reports/retrieve-package"),
        ("GET", "/api/v1/error-reports/download-package"),
        ("GET", "/api/v1/usage/gateway/token-usage"),
        ("GET", "/api/v1/usage/gateway/passthrough-request-usage"),
        ("GET", "/api/v1/usage/gateway/rejections-timeline"),
        ("GET", "/api/v1/usage/gateway/kv-cache-utilization"),
        ("GET", "/api/v1/usage/gpu/power-usage"),
    }
    assert expected <= routes

    removed = {
        ("GET", "/api/health"),
        ("GET", "/api/control/status"),
        ("GET", "/api/model-catalog/list"),
        ("POST", "/api/model-catalog/reload"),
        # Renamed to /api/v1/model-catalog/deploy-profiles/list when the listing
        # moved to the model catalog index; refresh became the per-catalog
        # catalogs/fetch-updates, so the old bulk reload has no successor path.
        ("GET", "/api/v1/model-catalog/list"),
        ("POST", "/api/v1/model-catalog/reload"),
        # The list answers short rows (CLAUDE.md), so the overview beside it went; the
        # full document of one profile is deploy-profiles/document/get, beside
        # deploy-profiles/get, the profile's record.
        ("GET", "/api/v1/model-catalog/deploy-profiles/overview"),
        ("GET", "/api/v1/model-catalog/deploy-profiles/detail"),
        ("GET", "/api/inference-nodes"),
        # The tokenless install command: joining needs a join token, so the dialog asks
        # for one with the commands that use it.
        ("GET", "/api/v1/inference-nodes/install-command"),
        ("GET", "/v1/admin/inference-services/list"),
        ("POST", "/v1/admin/error-reports/list"),
    }
    assert routes.isdisjoint(removed)


#: Path words browser privacy and ad filters block (EasyPrivacy, EasyList: applied by
#: uBlock Origin, AdGuard, Brave Shields and others). A request whose path holds one is
#: refused inside the browser: the control plane never sees it and writes no report
#: (CLAUDE.md, API design; docs/learnings/261104-privacy-filter-blocked-usage-page.md).
BLOCKED_PATH_WORDS = frozenset(
    {"metrics", "metric", "analytics", "telemetry", "tracking", "track", "tracker",
     "stats", "beacon", "collect", "pixel", "ads", "ad", "advert", "adverts"}
)


def test_no_route_path_holds_a_word_privacy_filters_block(
    tmp_path: Path, monkeypatch: pytest.MonkeyPatch
) -> None:
    """Every path the browser may call is free of the words privacy filters block, as a
    whole segment or as a dash-separated part of one (`/api/v1/metrics/...`,
    `/api/v1/usage/metrics-view`)."""
    session_secret_path = tmp_path / "session-key"
    session_secret_path.write_text("test-session-secret", encoding="utf-8")
    monkeypatch.setattr(settings, "session_secret_file", str(session_secret_path))

    from control_plane.main import fastapi_app

    paths: set[str] = set()
    for route in fastapi_app.routes:
        included_router = getattr(route, "original_router", None)
        for each in included_router.routes if included_router is not None else [route]:
            if (path := getattr(each, "path", None)) is not None:
                paths.add(path)
    offending = sorted(
        path
        for path in paths
        if any(
            part in BLOCKED_PATH_WORDS
            for segment in path.split("/")
            for part in segment.strip("{}").split("-")
        )
    )
    assert offending == [], (
        f"These paths hold a word browser privacy filters block, so a browser with such a "
        f"filter never sends the request: {offending}. Name the route after its page or "
        f"domain instead (CLAUDE.md, API design)."
    )
