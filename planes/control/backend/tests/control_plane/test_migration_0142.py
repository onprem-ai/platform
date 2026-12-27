"""Migration 0142: the host of a LAN base URL set by hand stays a name of the certificates."""

import importlib.util
import json
from pathlib import Path

import pytest
import sqlalchemy as sa
from alembic.operations import Operations
from alembic.runtime.migration import MigrationContext

MIGRATION = (
    Path(__file__).resolve().parents[2] / "migrations/versions/0142_lan_url_certificate_name.py"
)
PUBLIC = "https://ai.example.test"


def _load():
    spec = importlib.util.spec_from_file_location("migration_0142", MIGRATION)
    assert spec is not None and spec.loader is not None
    module = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(module)
    return module


@pytest.mark.parametrize(
    ("public_url", "mode", "lan_url", "names", "expected"),
    [
        (PUBLIC, "manual", "https://AI.lan.example.test:8443/v1", [], ["ai.lan.example.test"]),
        (PUBLIC, "manual", "https://[2001:DB8::9]", ["a.test"], ["a.test", "2001:db8::9"]),
        (PUBLIC, "manual", "https://a.test", ["a.test"], ["a.test"]),
        (PUBLIC, "manual", PUBLIC, [], []),
        (PUBLIC, "manual", None, [], []),
        (PUBLIC, "automatic", "https://192.0.2.40", [], []),
        (PUBLIC, "manual", "https://b.test", [f"a{n}.test" for n in range(32)], [f"a{n}.test" for n in range(32)] + ["b.test"]),
        # The host of the only URL becomes API_ADDRESS.
        (None, "manual", "https://ai.lan.example.test", [], []),
    ],
)
def test_the_host_clients_in_the_lan_use_stays_on_the_certificate(
    public_url: str | None, mode: str, lan_url: str | None, names: list[str], expected: list[str]
) -> None:
    migration = _load()
    assert (migration.revision, migration.down_revision) == (
        "0142_lan_url_certificate_name",
        "0141_machine_addresses_reported",
    )
    assert len(migration.revision) <= 32
    with sa.create_engine("sqlite:///:memory:").connect() as connection:
        connection.exec_driver_sql(
            "CREATE TABLE control_plane_settings (api_gateway_public_base_url TEXT, "
            "api_gateway_lan_base_url_mode TEXT, api_gateway_lan_base_url TEXT, "
            "additional_certificate_names JSON)"
        )
        connection.exec_driver_sql(
            "INSERT INTO control_plane_settings VALUES (?, ?, ?, ?)",
            (public_url, mode, lan_url, json.dumps(names)),
        )
        with Operations.context(MigrationContext.configure(connection)):
            migration.upgrade()
        stored = connection.exec_driver_sql(
            "SELECT additional_certificate_names FROM control_plane_settings"
        ).scalar_one()
    assert json.loads(stored) == expected


def test_an_installation_without_settings_is_left_alone() -> None:
    with sa.create_engine("sqlite:///:memory:").connect() as connection:
        connection.exec_driver_sql(
            "CREATE TABLE control_plane_settings (api_gateway_public_base_url TEXT, "
            "api_gateway_lan_base_url_mode TEXT, api_gateway_lan_base_url TEXT, "
            "additional_certificate_names JSON)"
        )
        with Operations.context(MigrationContext.configure(connection)):
            _load().upgrade()
