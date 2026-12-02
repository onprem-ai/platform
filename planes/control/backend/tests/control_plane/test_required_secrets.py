"""Startup refuses to continue without every secret, and says which.

The complete reason matters more here than anywhere else in this control plane: the
operator reading it is standing in front of an orchestrator they configured by hand, and
the difference between "the control plane failed to start" and "CONFIG_ENCRYPTION_KEY_FILE
names /run/secrets/config_encryption_key, which does not exist" is the difference between
a support call and a one-line fix. So every unusable secret is reported, not the first.

The object storage credentials are on this list for the same reason: a
control-plane backend instance that cannot read them cannot store or serve one error
report package, and finding that out at the first collection is a worse trade than
refusing to start.
"""

from pathlib import Path

import pytest

from control_plane.config import (
    REQUIRED_SECRET_FILES,
    read_required_secret,
    settings,
    verify_required_secrets,
)


def _provide_all_secrets(tmp_path: Path, monkeypatch: pytest.MonkeyPatch) -> dict[str, Path]:
    """Write one file per required secret and point the settings at them."""
    paths: dict[str, Path] = {}
    for environment_variable, attribute_name in REQUIRED_SECRET_FILES:
        path = tmp_path / attribute_name
        path.write_text(f"value-for-{environment_variable}", encoding="utf-8")
        monkeypatch.setattr(settings, attribute_name, str(path))
        paths[attribute_name] = path
    return paths


def test_every_secret_the_orchestrator_provides_is_named_once() -> None:
    """The list is the contract between compose, the settings and the helper script."""
    assert [environment_variable for environment_variable, _ in REQUIRED_SECRET_FILES] == [
        "SESSION_SECRET_FILE",
        "CONFIG_ENCRYPTION_KEY_FILE",
        "OBJECT_STORAGE_ACCESS_KEY_FILE",
        "OBJECT_STORAGE_SECRET_KEY_FILE",
    ]
    for _environment_variable, attribute_name in REQUIRED_SECRET_FILES:
        assert hasattr(settings, attribute_name)


def test_all_present_is_silent(tmp_path: Path, monkeypatch: pytest.MonkeyPatch) -> None:
    _provide_all_secrets(tmp_path, monkeypatch)

    verify_required_secrets(settings)


def test_a_missing_secret_names_the_variable_the_path_and_the_reason(
    tmp_path: Path, monkeypatch: pytest.MonkeyPatch
) -> None:
    paths = _provide_all_secrets(tmp_path, monkeypatch)
    paths["config_encryption_key_file"].unlink()

    with pytest.raises(RuntimeError) as refusal:
        verify_required_secrets(settings)

    reason = str(refusal.value)
    assert "CONFIG_ENCRYPTION_KEY_FILE" in reason
    assert str(paths["config_encryption_key_file"]) in reason
    assert "No such file or directory" in reason
    # The one that is fine is not mentioned, and no secret value ever appears.
    assert "SESSION_SECRET_FILE" not in reason
    assert "value-for-SESSION_SECRET_FILE" not in reason


def test_an_empty_secret_is_refused_by_path(
    tmp_path: Path, monkeypatch: pytest.MonkeyPatch
) -> None:
    """An orchestrator that mounted a placeholder is a different mistake with the same cost."""
    paths = _provide_all_secrets(tmp_path, monkeypatch)
    paths["session_secret_file"].write_text("   \n", encoding="utf-8")

    with pytest.raises(RuntimeError) as refusal:
        verify_required_secrets(settings)

    reason = str(refusal.value)
    assert "SESSION_SECRET_FILE" in reason
    assert str(paths["session_secret_file"]) in reason
    assert "is empty" in reason


def test_several_missing_secrets_are_all_reported_at_once(
    tmp_path: Path, monkeypatch: pytest.MonkeyPatch
) -> None:
    paths = _provide_all_secrets(tmp_path, monkeypatch)
    paths["session_secret_file"].unlink()
    paths["config_encryption_key_file"].unlink()

    with pytest.raises(RuntimeError) as refusal:
        verify_required_secrets(settings)

    reason = str(refusal.value)
    assert "SESSION_SECRET_FILE" in reason
    assert "CONFIG_ENCRYPTION_KEY_FILE" in reason
    assert "/run/secrets/" in reason  # the sentence that says where these come from
    assert "create-dev-secrets.sh" in reason


def test_read_required_secret_still_names_the_path_it_could_not_read(tmp_path: Path) -> None:
    """The boundary every caller depends on, locked so no refactor quietly loses it."""
    missing = tmp_path / "not-there"

    with pytest.raises(RuntimeError) as refusal:
        read_required_secret(str(missing))

    assert str(missing) in str(refusal.value)
    assert "No such file or directory" in str(refusal.value)
