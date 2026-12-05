"""The Grafana dashboard the documentation offers reads only metrics the platform writes.

The dashboard (``docs/guides/integrations/grafana-inference-and-hardware-dashboard.json``)
is imported into an operator's own Grafana, where a renamed or removed metric family
shows as an empty panel and nothing reports it. This test reads every query of the
dashboard and compares the families it names with ``contracts/metrics.md``, so a
family that changes without the dashboard fails here.
"""

import json
import re
from pathlib import Path
from typing import Any

from control_plane.docs_content import DOCUMENTATION_DIRECTORY

REPOSITORY_ROOT = Path(__file__).resolve().parents[5]
CONTRACT = REPOSITORY_ROOT / "contracts" / "metrics.md"
DASHBOARD = (
    DOCUMENTATION_DIRECTORY
    / "guides"
    / "integrations"
    / "grafana-inference-and-hardware-dashboard.json"
)

_CONTRACT_ROW = re.compile(r"^\| `(onprem_ai_[a-z_]+)` \| ([a-z]+) \|", re.MULTILINE)
_FAMILY_IN_QUERY = re.compile(r"onprem_ai_[a-z_]+")
#: The series a histogram family is stored as, which a query names instead of the family.
_HISTOGRAM_SERIES_SUFFIXES = ("_bucket", "_count", "_sum")


def _contract_family_kinds() -> dict[str, str]:
    return dict(_CONTRACT_ROW.findall(CONTRACT.read_text(encoding="utf-8")))


def _strings_in(value: Any) -> list[str]:
    if isinstance(value, str):
        return [value]
    if isinstance(value, dict):
        return [text for item in value.values() for text in _strings_in(item)]
    if isinstance(value, list):
        return [text for item in value for text in _strings_in(item)]
    return []


def _dashboard() -> dict[str, Any]:
    return json.loads(DASHBOARD.read_text(encoding="utf-8"))


def _families_the_dashboard_reads() -> set[str]:
    return {
        name for text in _strings_in(_dashboard()) for name in _FAMILY_IN_QUERY.findall(text)
    }


def test_the_dashboard_reads_only_families_of_the_contract() -> None:
    kinds = _contract_family_kinds()
    unknown = set()
    for name in _families_the_dashboard_reads():
        if name in kinds:
            continue
        family = next(
            (
                name.removesuffix(suffix)
                for suffix in _HISTOGRAM_SERIES_SUFFIXES
                if name.endswith(suffix) and kinds.get(name.removesuffix(suffix)) == "histogram"
            ),
            None,
        )
        if family is None:
            unknown.add(name)
    assert unknown == set(), "read by the dashboard but not in contracts/metrics.md"


def test_the_dashboard_reads_the_platform_metrics() -> None:
    """The comparison above passes for a file with no query at all; this pins that
    the dashboard is the one the guide describes."""
    families = _families_the_dashboard_reads()
    assert len(families) > 40
    assert "onprem_ai_gpu_utilization_percent" in families


def test_the_dashboard_names_no_data_source_of_one_installation() -> None:
    """Every panel reads the data source the operator picks on the dashboard, so the
    file imports into any Grafana."""
    dashboard = _dashboard()
    data_source_uids = set()

    def collect(value: Any) -> None:
        if isinstance(value, dict):
            data_source = value.get("datasource")
            if isinstance(data_source, dict) and "uid" in data_source:
                data_source_uids.add(data_source["uid"])
            for item in value.values():
                collect(item)
        elif isinstance(value, list):
            for item in value:
                collect(item)

    collect(dashboard)
    assert data_source_uids == {"${datasource}"}
