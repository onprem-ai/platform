"""The control plane's version has exactly one source: its release tag.

`planes/control/backend/pyproject.toml` carries the release version, and an annotated
`v<version>` tag on that commit is what makes a release. The running process reads the version
back out of its installed distribution metadata, so a literal version anywhere else in
`control_plane/` would silently keep advertising a version the build never carried. The places
the version leaves the process are `/api/version`, which the browser reads to label the control
plane, and `/llms.txt`, which tells an agent the release it operates; the inference node's own version is a separate per-node number on the Servers page.
"""

from collections.abc import AsyncIterator
from pathlib import Path

import pytest
from httpx import ASGITransport, AsyncClient

from control_plane.build_version import (
    CONTROL_PLANE_DISTRIBUTION_NAME,
    UNREPORTED_BUILD_VERSION,
    installed_build_version,
)

CONTROL_PLANE_PACKAGE = Path(__file__).resolve().parents[2] / "control_plane"


@pytest.fixture
async def control_plane_api(tmp_path: Path, monkeypatch: pytest.MonkeyPatch) -> AsyncIterator[AsyncClient]:
    """The control plane answering HTTP, with the secrets a running instance needs.

    The session secret is staged, and a database: the version is a property of the
    artifact, but the features beside it read which beta features are switched on.
    """
    session_secret_path = tmp_path / "session-key"
    session_secret_path.write_text("test-session-secret", encoding="utf-8")
    from control_plane.config import settings

    monkeypatch.setattr(settings, "session_secret_file", str(session_secret_path))

    from control_plane.database import get_session
    from control_plane.main import app, fastapi_app
    from tests.control_plane.sqlite_test_engine import create_sqlite_sessions

    engine, sessions = await create_sqlite_sessions(tmp_path / "version.sqlite")

    async def override_get_session():
        async with sessions() as database_session:
            yield database_session

    fastapi_app.dependency_overrides[get_session] = override_get_session
    async with AsyncClient(transport=ASGITransport(app=app), base_url="http://test") as client:
        yield client
    fastapi_app.dependency_overrides.clear()
    await engine.dispose()


async def test_the_control_plane_answers_with_its_own_version(control_plane_api: AsyncClient) -> None:
    """The browser reads this instead of carrying a version baked into its bundle, so a
    frontend built earlier cannot keep advertising a release the API has moved past."""
    response = await control_plane_api.get("/api/version")

    assert response.status_code == 200
    assert response.json() == {
        "control_plane_version": installed_build_version(),
        "development_checkout": False,
        # Every beta feature is off until an administrator switches it on.
        "features": {"devops_agent": False, "locations": False},
    }


async def test_a_development_checkout_says_so(
    control_plane_api: AsyncClient, monkeypatch: pytest.MonkeyPatch
) -> None:
    """The development stack sets CONTROL_PLANE_DEVELOPMENT_CHECKOUT=1; the page then
    labels the version "dev"."""
    from control_plane.config import settings

    monkeypatch.setattr(settings, "control_plane_development_checkout", True)

    response = await control_plane_api.get("/api/version")

    assert response.json()["development_checkout"] is True
    # A development checkout switches no beta feature on: that is the switch's alone.
    assert response.json()["features"] == {"devops_agent": False, "locations": False}


@pytest.mark.parametrize(("raw", "expected"), [("1", True), ("", False), (None, False)])
def test_the_development_checkout_marker_is_1_or_unset(raw: str | None, expected: bool) -> None:
    from control_plane.config import Settings

    assert Settings._validate_control_plane_development_checkout(raw) is expected


@pytest.mark.parametrize("raw", ["true", "yes", "0", "2"])
def test_any_other_development_checkout_value_stops_startup_with_the_next_step(raw: str) -> None:
    from control_plane.config import Settings

    with pytest.raises(ValueError) as refused:
        Settings._validate_control_plane_development_checkout(raw)
    message = str(refused.value)
    assert "must be 1 or unset" in message
    assert "remove it from the deployment's environment" in message


def test_the_control_plane_version_needs_no_session() -> None:
    """It is advertised on the login page too, so the route must not require a user."""
    main_source = (CONTROL_PLANE_PACKAGE / "main.py").read_text(encoding="utf-8")
    route_line = next(line for line in main_source.splitlines() if '"/api/version"' in line)

    assert "Depends" not in route_line


def test_the_version_resolves_from_the_installed_artifact_metadata() -> None:
    assert installed_build_version() != UNREPORTED_BUILD_VERSION


def test_the_declared_release_version_is_the_one_in_the_project_metadata() -> None:
    pyproject = (CONTROL_PLANE_PACKAGE.parent / "pyproject.toml").read_text(encoding="utf-8")

    assert f'version = "{installed_build_version()}"' in pyproject


def test_the_advertised_version_is_resolved_rather_than_written_out() -> None:
    main_source = (CONTROL_PLANE_PACKAGE / "main.py").read_text(encoding="utf-8")

    assert "version=installed_build_version()," in main_source


#: Lines that name a release as a fixed fact of the platform's history, not as this
#: build's version: they may equal the version of the release that introduced the fact
#: (4.4.0 introduced the pin-only desired state), and they must stay what they are when
#: later releases are built. Each is matched by its whole definition, so the version
#: written anywhere else in the same file is still caught.
_HISTORICAL_RELEASE_LINES = frozenset(
    {
        'FIRST_RELEASE_UPDATABLE_ACROSS_MAJOR_VERSIONS = ReleaseVersion(exact="4.4.0")',
        # The release that brought inference node maintenance: a fact about the
        # past, which stays when the version moves on.
        'FIRST_RELEASE_WITH_MAINTENANCE = ReleaseVersion(exact="5.4.0-rc.2")',
        'FIRST_STABLE_RELEASE_WITH_MAINTENANCE = "5.4.0"',
        # The first release whose inference nodes take --control-plane-addresses: what
        # a person or an agent reads about older nodes.
        '"inference node software before release 5.10.9, set "',
        '"the outbound proxy saved there. Node software before release 5.10.9 knows "',
        # The release whose inference nodes first measure their disk use by type.
        'FIRST_RELEASE_REPORTING_DISK_USE = "5.10.11"',
    }
)


def test_the_version_is_not_written_out_as_a_literal_anywhere_in_the_control_plane() -> None:
    release_version = installed_build_version()
    offenders = [
        f"{path.relative_to(CONTROL_PLANE_PACKAGE).as_posix()}: {line.strip()}"
        for path in CONTROL_PLANE_PACKAGE.rglob("*.py")
        if path.name not in {"build_version.py", "__init__.py"}
        for line in path.read_text(encoding="utf-8").splitlines()
        if release_version in line and line.strip() not in _HISTORICAL_RELEASE_LINES
    ]

    assert not offenders


def test_the_distribution_name_is_the_one_the_project_declares() -> None:
    pyproject = (CONTROL_PLANE_PACKAGE.parent / "pyproject.toml").read_text(encoding="utf-8")

    assert f'name = "{CONTROL_PLANE_DISTRIBUTION_NAME}"' in pyproject


def test_the_control_plane_version_is_the_declared_release() -> None:
    """The control plane reports its package version, and its own update compares it with
    the offered release: the package version, its lock entry, and the repository's
    declared release (VERSION.toml) are one number, moved together by release.sh."""
    repository_root = CONTROL_PLANE_PACKAGE.parents[3]
    declared = next(
        line.split('"')[1]
        for line in (repository_root / "VERSION.toml").read_text(encoding="utf-8").splitlines()
        if line.startswith("version = ")
    )
    pyproject = (CONTROL_PLANE_PACKAGE.parent / "pyproject.toml").read_text(encoding="utf-8")
    lock = (CONTROL_PLANE_PACKAGE.parent / "uv.lock").read_text(encoding="utf-8")

    assert f'version = "{declared}"' in pyproject.split("[project.optional-dependencies]")[0]
    assert f'name = "onprem-ai-control-plane"\nversion = "{declared}"' in lock


def test_an_installed_control_plane_reports_the_exact_release_its_record_names(
    tmp_path: Path, monkeypatch: pytest.MonkeyPatch
) -> None:
    """A candidate's package carries its base version (5.1.0), so the record
    onprem-ai-ctl writes names what runs (5.1.0-rc.2)."""
    from control_plane.build_version import package_version
    from control_plane.config import settings

    record = tmp_path / "release.json"
    record.write_text('{"release": "9.8.7-rc.6", "manifest_sha256": "a"}', encoding="utf-8")
    monkeypatch.setattr(settings, "installed_release_file", str(record))
    assert installed_build_version() == "9.8.7-rc.6"

    # A record that cannot be read leaves the package's version, never a guess.
    record.write_text("{not json", encoding="utf-8")
    assert installed_build_version() == package_version()
    record.write_text('{"release": ""}', encoding="utf-8")
    assert installed_build_version() == package_version()
    record.unlink()
    assert installed_build_version() == package_version()

    # Where no installer ran, the package's version stands.
    monkeypatch.setattr(settings, "installed_release_file", None)
    assert installed_build_version() == package_version()
