"""The five object storage settings and the two secret files.

All installation-time and environment-only: an operator sets them when the control plane
is installed and the Configuration page shows them read-only. The endpoint is validated
the way every other URL setting in this file is, and for one reason that matters more
here than anywhere else: an endpoint carrying a credential would end up in every log line
and every package_state_reason this store writes.
"""

from pathlib import Path

import pytest
from pydantic import ValidationError

from control_plane.config import Settings


def test_the_defaults_are_the_ones_the_dev_stack_provides() -> None:
    settings = Settings(_env_file=None)

    assert settings.object_storage_endpoint_url == "http://object-storage:9000"
    assert settings.object_storage_bucket == "onprem-ai-control-plane"
    assert settings.object_storage_region == "us-east-1"
    assert settings.object_storage_access_key_file == "/run/secrets/object_storage_access_key"
    assert settings.object_storage_secret_key_file == "/run/secrets/object_storage_secret_key"


def test_the_endpoint_is_read_from_the_environment() -> None:
    settings = Settings(
        _env_file=None,
        OBJECT_STORAGE_ENDPOINT_URL="https://objects.example.com",
        OBJECT_STORAGE_BUCKET="diagnostics",
        OBJECT_STORAGE_REGION="eu-central-1",
    )

    assert settings.object_storage_endpoint_url == "https://objects.example.com"
    assert settings.object_storage_bucket == "diagnostics"
    assert settings.object_storage_region == "eu-central-1"


@pytest.mark.parametrize(
    ("endpoint", "expected_reason"),
    [
        ("objects.example.com", "must be an absolute http or https URL"),
        ("http://key:secret@objects.example.com", "userinfo is not allowed"),
        ("http://objects.example.com/?X-Amz-Signature=abc", "must not contain a query"),
        ("http://objects.example.com/#fragment", "must not contain a query"),
    ],
)
def test_an_endpoint_that_could_carry_a_credential_is_refused(
    endpoint: str, expected_reason: str
) -> None:
    """Every reason names OBJECT_STORAGE_ENDPOINT_URL and what was wrong with it."""
    with pytest.raises(ValidationError) as refusal:
        Settings(_env_file=None, OBJECT_STORAGE_ENDPOINT_URL=endpoint)

    assert "OBJECT_STORAGE_ENDPOINT_URL" in str(refusal.value)
    assert expected_reason in str(refusal.value)


def test_a_trailing_slash_is_removed_so_one_endpoint_has_one_spelling() -> None:
    settings = Settings(_env_file=None, OBJECT_STORAGE_ENDPOINT_URL="http://object-storage:9000/")

    assert settings.object_storage_endpoint_url == "http://object-storage:9000"


def test_the_credentials_are_read_from_their_files(tmp_path: Path) -> None:
    access_key_path = tmp_path / "object_storage_access_key"
    secret_key_path = tmp_path / "object_storage_secret_key"
    access_key_path.write_text("GK___probe___0000000000000000\n", encoding="utf-8")
    secret_key_path.write_text("a-secret-nobody-may-see\n", encoding="utf-8")
    settings = Settings(
        _env_file=None,
        OBJECT_STORAGE_ACCESS_KEY_FILE=str(access_key_path),
        OBJECT_STORAGE_SECRET_KEY_FILE=str(secret_key_path),
    )

    assert settings.object_storage_access_key == "GK___probe___0000000000000000"
    assert settings.object_storage_secret_key == "a-secret-nobody-may-see"


def test_a_missing_credential_file_says_which_file_is_missing(tmp_path: Path) -> None:
    """The reason a control plane refuses to start must be the path an operator must fix
    (CLAUDE.md error transparency)."""
    missing = tmp_path / "not-here"
    settings = Settings(_env_file=None, OBJECT_STORAGE_ACCESS_KEY_FILE=str(missing))

    with pytest.raises(RuntimeError) as failure:
        _ = settings.object_storage_access_key

    assert str(missing) in str(failure.value)
    assert "No such file or directory" in str(failure.value)
