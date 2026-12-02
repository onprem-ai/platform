"""``contracts/metrics.md`` lists every metric family the platform writes, and only those.

Each writer spells its family names once, as string literals in its own source: the
lifecycle manager's exposition, the API gateway's registry, and the control plane's
series modules. This test reads those literals and compares them with the families the
contract's tables name, so a family added, renamed or removed in code without the
contract (or the other way round) fails here.
"""

import re
from pathlib import Path

REPOSITORY_ROOT = Path(__file__).resolve().parents[5]
CONTRACT = REPOSITORY_ROOT / "contracts" / "metrics.md"

INFERENCE_NODE_SOURCES = [
    REPOSITORY_ROOT / "planes/inference/lifecycle-manager/internal/telemetry" / name
    for name in ("prometheus.go", "container_series.go")
]
API_GATEWAY_SOURCES = [REPOSITORY_ROOT / "planes/control/api-gateway/api_gateway/gateway_metrics.py"]
CONTROL_PLANE_SOURCES = [
    REPOSITORY_ROOT / "planes/control/backend/control_plane" / name
    for name in (
        "node_liveness_series.py",
        "certificate_expiry_series.py",
        "refused_request_series.py",
        "operator_actions.py",
        "smoke_tests.py",
        "error_reports/rings.py",
    )
]

_FAMILY_LITERAL = re.compile(r'"(onprem_ai_[a-z_]+)"')
_CONTRACT_ROW = re.compile(r"^\| `(onprem_ai_[a-z_]+)` \|", re.MULTILINE)


def _families_in(sources: list[Path], prefix: str) -> set[str]:
    written: set[str] = set()
    for source in sources:
        written |= {
            name
            for name in _FAMILY_LITERAL.findall(source.read_text(encoding="utf-8"))
            if name.startswith(prefix)
        }
    return written


def _contract_families() -> list[str]:
    return _CONTRACT_ROW.findall(CONTRACT.read_text(encoding="utf-8"))


def test_the_contract_names_each_family_once() -> None:
    families = _contract_families()
    assert len(families) == len(set(families)), sorted(
        name for name in set(families) if families.count(name) > 1
    )


def test_the_contract_lists_every_family_each_writer_writes() -> None:
    written = (
        _families_in(INFERENCE_NODE_SOURCES, "onprem_ai_")
        | _families_in(API_GATEWAY_SOURCES, "onprem_ai_api_gateway_")
        | _families_in(CONTROL_PLANE_SOURCES, "onprem_ai_control_plane_")
    )
    listed = set(_contract_families())
    assert written - listed == set(), "written but not in contracts/metrics.md"
    assert listed - written == set(), "in contracts/metrics.md but written by no source"


def test_every_family_carries_the_one_prefix_and_its_writer() -> None:
    for name in _families_in(API_GATEWAY_SOURCES, "onprem_ai_"):
        assert name.startswith("onprem_ai_api_gateway_"), name
    for name in _families_in(CONTROL_PLANE_SOURCES, "onprem_ai_"):
        assert name.startswith("onprem_ai_control_plane_"), name
