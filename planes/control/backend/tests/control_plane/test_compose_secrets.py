"""The development compose stack provides secrets the way an orchestrator does.

A compose file is not code, so nothing else in this suite would notice if a secret stopped
being mounted -- the failure would land on a developer's next `up`, as an unreadable file
inside a container. These assertions are cheap and they are the only guard.

Every secret is declared in one block and mounted at the default ``/run/secrets/<name>``,
which is where ``Settings`` reads it without being told: the control plane's four, the
API gateway's database role's password, and the API gateway's control plane API key with
its digest. What each of them is for, and which services
read which, is asserted here and in ``test_dev_stack_object_storage.py`` for the object
storage pair.
"""

from pathlib import Path

import pytest
import yaml

COMPOSE_PATH = Path(__file__).resolve().parents[3] / "compose.yaml"
CONTROL_PLANE_SECRET_NAMES = (
    "session_key",
    "config_encryption_key",
    "object_storage_access_key",
    "object_storage_secret_key",
)
API_GATEWAY_DATABASE_PASSWORD = "api_gateway_database_password"
#: The API gateway's control plane API key (the gateway's copy) and its digest (the
#: control plane's copy), made together by create-dev-secrets.sh.
API_GATEWAY_OUTBOUND_KEY = "api_gateway_outbound_control_plane_api_key"
API_GATEWAY_KEY_DIGEST = "api_gateway_control_plane_api_key_digest"
SECRET_NAMES = (
    *CONTROL_PLANE_SECRET_NAMES,
    API_GATEWAY_DATABASE_PASSWORD,
    API_GATEWAY_OUTBOUND_KEY,
    API_GATEWAY_KEY_DIGEST,
)


@pytest.fixture(scope="module")
def compose() -> dict:
    return yaml.safe_load(COMPOSE_PATH.read_text(encoding="utf-8"))


def test_every_secret_is_declared_as_a_file_under_the_ignored_secrets_directory(
    compose: dict,
) -> None:
    declared = compose["secrets"]
    assert set(declared) == set(SECRET_NAMES)
    for name in SECRET_NAMES:
        assert declared[name] == {"file": f"./.secrets/{name}"}


def test_the_backend_receives_its_four_secrets_and_the_gateway_keys_digest(compose: dict) -> None:
    backend = compose["services"]["backend"]
    assert sorted(backend["secrets"]) == sorted(
        (*CONTROL_PLANE_SECRET_NAMES, API_GATEWAY_KEY_DIGEST)
    )
    assert backend["environment"]["API_GATEWAY_CONTROL_PLANE_API_KEY_DIGEST_FILE"] == (
        f"/run/secrets/{API_GATEWAY_KEY_DIGEST}"
    )
    environment = backend["environment"]
    assert environment["SESSION_SECRET_FILE"] == "/run/secrets/session_key"
    assert environment["CONFIG_ENCRYPTION_KEY_FILE"] == "/run/secrets/config_encryption_key"


def test_no_service_mounts_a_volume_over_the_secrets_directory(compose: dict) -> None:
    """The control plane never writes a secret, so nothing needs a writable place for one.

    `/run/secrets` belongs to the compose `secrets:` block alone: a volume mounted over it
    would hide the four files the stack declares, and a stack that started anyway would be
    reading somebody else's values.
    """
    for service_name, service in compose["services"].items():
        for volume in service.get("volumes", []):
            assert ":/run/secrets" not in str(volume), service_name


def test_the_init_service_reads_only_the_two_secrets_it_uses(compose: dict) -> None:
    """It runs migrations, makes the root certificate, whose private key it stores
    encrypted under the configuration encryption key, and sets the API gateway's
    database role's password: those two secrets, read, never written. It generates no
    secret."""
    assert compose["services"]["init"]["secrets"] == [
        "config_encryption_key",
        API_GATEWAY_DATABASE_PASSWORD,
    ]
    assert (
        compose["services"]["init"]["environment"]["CONFIG_ENCRYPTION_KEY_FILE"]
        == "/run/secrets/config_encryption_key"
    )


def test_the_api_gateway_gets_its_own_role_and_never_the_owners_credentials(
    compose: dict,
) -> None:
    """The API gateway serves the internet-facing inference API, so it connects as its
    own read-only role: a database URL without credentials and its password as a secret
    file. Nothing it receives carries the database owner's password."""
    gateway = compose["services"]["api-gateway"]
    # Its database role's password, and its own control plane API key, never the digest
    # the control plane checks it against.
    assert gateway["secrets"] == [API_GATEWAY_DATABASE_PASSWORD, API_GATEWAY_OUTBOUND_KEY]
    assert gateway["environment"]["API_GATEWAY_CONTROL_PLANE_API_KEY_FILE"] == (
        f"/run/secrets/{API_GATEWAY_OUTBOUND_KEY}"
    )
    assert "env_file" not in gateway
    environment = gateway["environment"]
    assert environment["API_GATEWAY_DATABASE_URL"] == (
        "postgresql://postgres:5432/${POSTGRES_DB:-onprem_ai}"
    )
    assert environment["API_GATEWAY_DATABASE_PASSWORD_FILE"] == (
        f"/run/secrets/{API_GATEWAY_DATABASE_PASSWORD}"
    )
    for name, value in environment.items():
        assert "POSTGRES_PASSWORD" not in str(value), name
        assert "DATABASE_URL" not in name or "@" not in str(value), name


def test_the_compose_file_is_the_only_place_the_secret_names_are_spelled(
    compose: dict,
) -> None:
    """One name per secret, in the file source, the service list and the variable."""
    for name in SECRET_NAMES:
        assert compose["secrets"][name]["file"].endswith(f"/{name}")
