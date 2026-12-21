"""Regression coverage for removed Quality Assurance APIs."""

import ast
import re
from collections.abc import AsyncIterator
from pathlib import Path

import pytest
import uuid
from httpx import ASGITransport, AsyncClient

from control_plane.auth import require_user
from control_plane.config import settings
from tests.control_plane.accounts import account
from control_plane.permissions import Role


@pytest.fixture
async def control_plane_api(
    tmp_path: Path,
    monkeypatch: pytest.MonkeyPatch,
) -> AsyncIterator[tuple[AsyncClient, object]]:
    session_secret_path = tmp_path / "session-key"
    session_secret_path.write_text("test-session-secret", encoding="utf-8")
    monkeypatch.setattr(settings, "session_secret_file", str(session_secret_path))

    from control_plane.main import app, fastapi_app

    admin = account("admin", Role.ADMINISTRATOR, user_id=uuid.uuid4())
    fastapi_app.dependency_overrides[require_user] = lambda: admin
    async with AsyncClient(
        transport=ASGITransport(app=app),
        base_url="http://test",
    ) as client:
        yield client, fastapi_app
    fastapi_app.dependency_overrides.clear()


@pytest.mark.asyncio
@pytest.mark.parametrize(
    "method,path",
    [
        ("get", "/api/config/integrations"),
        ("get", "/api/harbor-bench/jobs"),
        ("post", "/api/capability-test"),
        ("post", "/api/inference-services/benchmark"),
        ("get", "/api/inference-services/benchmark/logs"),
    ],
)
async def test_removed_quality_assurance_route_returns_404(
    control_plane_api: tuple[AsyncClient, object],
    method: str,
    path: str,
) -> None:
    client, _application = control_plane_api
    response = await client.request(method, path)

    assert response.status_code == 404


def test_removed_quality_assurance_routes_are_absent_from_openapi(
    control_plane_api: tuple[AsyncClient, object],
) -> None:
    _client, application = control_plane_api
    # The removed features' paths. The replica benchmark
    # (/api/v1/inference-services/replicas/benchmark) and the capability tests
    # (/api/v1/inference-services/capability-tests) are current operations, so the
    # removed benchmark and the removed capability test are matched by their own
    # paths, not by the word.
    removed_terms = (
        "integrations",
        "harbor-bench",
        "/api/capability-test",
        "/api/inference-services/benchmark",
    )

    assert not [
        path
        for path in application.openapi()["paths"]
        if any(term in path for term in removed_terms)
    ]


OPERATOR_FACING_MODULES = (
    "inference_services.py",
    "deployment_plans.py",
    "inference_service_inventory.py",
    "socketio_server.py",
    "live_snapshots.py",
)

# An enum name is engineering vocabulary: INFERENCE_SERVICE_REPLICA_PHASE_MODEL_LOADING
# is a wire value the frontend turns into a label, and an operator reading an HTTP error
# must be told what happened in words, not handed a token.
_ENUM_TOKEN = re.compile(r"[A-Z]+_[A-Z_]+")


def _string_literals(node: ast.AST) -> list[str]:
    """Every literal piece of one expression, f-strings and concatenations included.

    Interpolated values are skipped on purpose: they hold ids and counts, and only the
    text the module itself writes is under this rule.
    """
    literals: list[str] = []
    for child in ast.walk(node):
        if isinstance(child, ast.Constant) and isinstance(child.value, str):
            literals.append(child.value)
    return literals


def _http_exception_details(source: str) -> list[tuple[int, str]]:
    """Every ``detail=`` string an ``HTTPException`` in this module raises, with its line."""
    details: list[tuple[int, str]] = []
    for node in ast.walk(ast.parse(source)):
        if not isinstance(node, ast.Call):
            continue
        called = node.func
        name = called.attr if isinstance(called, ast.Attribute) else getattr(called, "id", "")
        if name != "HTTPException":
            continue
        for keyword in node.keywords:
            if keyword.arg == "detail":
                details.extend(
                    (node.lineno, literal) for literal in _string_literals(keyword.value)
                )
    return details


def test_operator_facing_inference_service_messages_use_operator_words() -> None:
    """Engineering vocabulary must not leak into anything an operator reads.

    `lifecycle manager`, `management stream`, and `compute device` are internal names; an
    operator sees `inference node`, `the node's connection to the control plane`, and
    `GPU`. This scans the modules whose strings reach an operator directly.
    """
    control_plane_directory = Path(__file__).resolve().parents[2] / "control_plane"
    for module_name in OPERATOR_FACING_MODULES:
        source = (control_plane_directory / module_name).read_text(encoding="utf-8")
        for forbidden in ("lifecycle manager", "management stream", "compute device"):
            assert forbidden not in source.lower(), (
                f"{module_name} contains the internal term {forbidden!r}"
            )
        # "deployment plan" is the canonical name of what a replica runs; a bare
        # "deployment" is a synonym for an inference service.
        without_deployment_plans = source.lower().replace("deployment plan", "")
        for forbidden in ("deployment ", "job ", "worker ", "host agent"):
            assert forbidden not in without_deployment_plans, (
                f"{module_name} contains the banned synonym {forbidden!r}"
            )


def test_no_http_error_hands_an_operator_a_raw_enum_name() -> None:
    """A 4xx detail says what happened; a protobuf enum token says it to a programmer."""
    control_plane_directory = Path(__file__).resolve().parents[2] / "control_plane"
    offenders: list[str] = []
    for module_name in OPERATOR_FACING_MODULES:
        source = (control_plane_directory / module_name).read_text(encoding="utf-8")
        for line_number, detail in _http_exception_details(source):
            offenders.extend(
                f"{module_name}:{line_number} raises HTTPException(detail=...) "
                f"containing the enum name {token!r}"
                for token in _ENUM_TOKEN.findall(detail)
            )
    assert not offenders, "\n".join(offenders)


def test_operator_facing_strings_never_contain_em_dashes() -> None:
    """No string literal in the control plane contains an em dash.

    The same rule the panel's ESLint rule and the lifecycle manager's em dash
    gate carry, over this plane's own strings: what an operator reads never
    leans on U+2014, because it renders inconsistently across fonts and
    surfaces, and every sentence that uses one can be rewritten with a comma,
    a colon, parentheses, or a second sentence. Docstrings are the house
    style's own territory and are not checked; string literals (the messages,
    the API details, the operator words) are.
    """
    control_plane_directory = Path(__file__).resolve().parents[2] / "control_plane"

    def docstring_node_ids(tree: ast.AST) -> set[int]:
        ids: set[int] = set()
        for node in ast.walk(tree):
            if isinstance(node, (ast.Module, ast.FunctionDef, ast.AsyncFunctionDef, ast.ClassDef)):
                body = getattr(node, "body", [])
                if (
                    body
                    and isinstance(body[0], ast.Expr)
                    and isinstance(body[0].value, ast.Constant)
                ):
                    ids.add(id(body[0].value))
        return ids

    findings: list[str] = []
    for path in sorted(control_plane_directory.glob("*.py")):
        tree = ast.parse(path.read_text(encoding="utf-8"))
        docstrings = docstring_node_ids(tree)
        for node in ast.walk(tree):
            if (
                isinstance(node, ast.Constant)
                and isinstance(node.value, str)
                and "\u2014" in node.value
                and id(node) not in docstrings
            ):
                findings.append(f"{path.name}:{node.lineno}")
    assert findings == [], (
        "Em dash (U+2014) in string literals:\n  "
        + "\n  ".join(findings)
        + "\nOperator-facing text never contains em dashes; rewrite with a comma, "
        "a colon, parentheses, or a separate sentence."
    )
