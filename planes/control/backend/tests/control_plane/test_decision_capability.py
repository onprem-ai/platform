"""A deploy profile's decisions capability and the decision endpoint it declares.

``model.capabilities.decisions`` says the deployment answers typed decisions; one of
its APIs declaring a decision endpoint (``POST /v1/decisions``) says through which API.
Where the two disagree, the deploy profile checker reports it (``marker.decisions``)
with the reason; the profile stays readable. How a model
answers its decisions (a publisher's prompt protocol, its calibration data, its own
code) is the profile's own business, shipped as container files: the format names no
part of it.
"""


from control_plane.catalog_import import _parse_catalog_files
from control_plane.deploy_profile_checks import check_catalog
from tests.control_plane.catalog_test_support import DEPLOY_PROFILE_FIXTURES

CATALOG = DEPLOY_PROFILE_FIXTURES


def _profile_files(*, capability: str | None, endpoint: bool) -> dict[str, bytes]:
    """The jev-27b-vl profile with its decisions capability and endpoint replaced."""
    root = CATALOG / "rtx6k/jev-27b-vl"
    prefix = "rtx6k/___probe___decisions/"
    files = {
        prefix + path.relative_to(root).as_posix(): path.read_bytes()
        for path in root.rglob("*")
        if path.is_file()
    }
    marker = prefix + "ai-deploy.yaml"
    text = files[marker].decode()
    text = text.replace(
        "    decisions: true\n", "" if capability is None else f"    decisions: {capability}\n"
    )
    if not endpoint:
        text = text.replace("    - POST /v1/decisions\n", "")
    files[marker] = text.encode()
    return files


def _parsed(files: dict[str, bytes]):
    return next(
        profile
        for profile in _parse_catalog_files(files, None)
        if "___probe___" in profile.deploy_profile_path
    )


def test_the_jev_cards_declare_decisions_and_are_listed_with_them() -> None:
    files = {
        path.relative_to(CATALOG).as_posix(): path.read_bytes()
        for path in CATALOG.rglob("*")
        if path.is_file()
    }
    parsed = {profile.deploy_profile_path: profile for profile in _parse_catalog_files(files, None)}
    for deploy_profile_path in ("rtx6k/jev-9b", "rtx6k/jev-27b-vl"):
        assert parsed[deploy_profile_path].valid, parsed[deploy_profile_path].error
        assert parsed[deploy_profile_path].summary["decisions"] is True
    assert parsed["rtx6k/qwen38-27b-nvfp4"].summary["decisions"] is False


async def _decisions_findings(files: dict[str, bytes]) -> list[str]:
    """The checker's ``marker.decisions`` findings for the probe profile, after the
    import kept it readable."""
    profile = _parsed(files)
    assert profile.valid, profile.error
    (check,) = [
        check
        for check in await check_catalog(files, None)
        if "___probe___" in check.deploy_profile_path
    ]
    return [
        problem.message
        for problem in check.report.problems
        if problem.rule_id == "marker.decisions"
    ]


async def test_the_capability_without_a_decision_endpoint_is_a_finding() -> None:
    (finding,) = await _decisions_findings(_profile_files(capability="true", endpoint=False))
    assert "model.capabilities.decisions is true, but no API declares a decision endpoint" in (
        finding
    )
    assert "POST /v1/decisions" in finding


async def test_a_decision_endpoint_without_the_capability_is_a_finding() -> None:
    for capability in (None, "false"):
        (finding,) = await _decisions_findings(
            _profile_files(capability=capability, endpoint=True)
        )
        assert "declares the decision endpoint 'POST /v1/decisions'" in finding
        assert "model.capabilities.decisions is not true" in finding


def test_a_profile_with_neither_is_valid_and_not_listed_as_deciding() -> None:
    profile = _parsed(_profile_files(capability=None, endpoint=False))
    assert profile.valid, profile.error
    assert profile.summary["decisions"] is False
