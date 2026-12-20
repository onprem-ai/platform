"""`planes/control/dev/create-dev-secrets.sh`.

The script is the only thing in this repository that creates a secret, and it runs on a
developer's machine, never in a deployment. It is tested here rather than by hand for the
behaviours that are expensive to get wrong: every value it writes has the shape its
consumer requires, no value is ever printed, a value that already exists is never
replaced, and an interrupted run leaves nothing a later run would mistake for a secret.
"""

import os
import re
import subprocess
from pathlib import Path

SCRIPT_PATH = (
    Path(__file__).resolve().parents[3] / "dev" / "create-dev-secrets.sh"
)
SECRET_NAMES = (
    "session_key",
    "config_encryption_key",
    "object_storage_access_key",
    "object_storage_secret_key",
)
#: The object storage is started with this pair; plain hexadecimal, so no character in it
#: needs quoting anywhere it is passed.
ACCESS_KEY_PATTERN = re.compile(r"^[0-9a-f]{24}$")
SECRET_KEY_PATTERN = re.compile(r"^[0-9a-f]{64}$")


def run_script(secrets_directory: Path, *arguments: str) -> subprocess.CompletedProcess[str]:
    return subprocess.run(
        [
            "bash",
            str(SCRIPT_PATH),
            "--secrets-directory",
            str(secrets_directory),
            *arguments,
        ],
        capture_output=True,
        text=True,
        timeout=60,
    )


def test_the_script_is_executable() -> None:
    assert SCRIPT_PATH.is_file()
    assert os.access(SCRIPT_PATH, os.X_OK)


def test_it_creates_all_four_secrets_in_the_shapes_their_consumers_require(
    tmp_path: Path,
) -> None:
    secrets_directory = tmp_path / ".secrets"

    result = run_script(secrets_directory)

    assert result.returncode == 0, result.stderr
    assert secrets_directory.stat().st_mode & 0o777 == 0o700
    for name in SECRET_NAMES:
        path = secrets_directory / name
        assert path.read_text(encoding="utf-8").strip() != ""
        assert path.stat().st_mode & 0o777 == 0o444
        assert f"created {path}" in result.stdout
    access_key = (secrets_directory / "object_storage_access_key").read_text().strip()
    secret_key = (secrets_directory / "object_storage_secret_key").read_text().strip()
    assert ACCESS_KEY_PATTERN.match(access_key), access_key
    assert SECRET_KEY_PATTERN.match(secret_key)
    # The output names paths, never values: it is read over a shoulder and scrolls into
    # a terminal's history. The access key id an operator does see comes from the object
    # storage initialisation's own output, not from here.
    for name in SECRET_NAMES:
        value = (secrets_directory / name).read_text(encoding="utf-8").strip()
        assert value not in result.stdout
        assert value not in result.stderr
    # Two runs of the generator must not agree.
    assert (
        (secrets_directory / "session_key").read_text()
        != (secrets_directory / "config_encryption_key").read_text()
    )


def test_a_second_run_keeps_every_value_and_says_so(tmp_path: Path) -> None:
    """Idempotent, because a developer runs it again after adding a fifth secret."""
    secrets_directory = tmp_path / ".secrets"
    run_script(secrets_directory)
    before = {name: (secrets_directory / name).read_text() for name in SECRET_NAMES}

    result = run_script(secrets_directory)

    assert result.returncode == 0, result.stderr
    assert {name: (secrets_directory / name).read_text() for name in SECRET_NAMES} == before
    for name in SECRET_NAMES:
        assert f"kept {secrets_directory / name}" in result.stdout


def test_usage_text_names_object_storage_never_s3_or_bucket(tmp_path: Path) -> None:
    result = run_script(tmp_path / ".secrets", "--help")

    assert result.returncode == 0, result.stderr
    assert "object storage access key id" in result.stdout
    assert "object storage secret key" in result.stdout
    assert "S3" not in result.stdout
    assert "bucket" not in result.stdout


def test_a_stray_tmp_file_from_an_earlier_interrupted_run_is_replaced_not_trusted(
    tmp_path: Path,
) -> None:
    """A crash between the temp write and the rename must not leave a half-written secret."""
    secrets_directory = tmp_path / ".secrets"
    secrets_directory.mkdir(parents=True)
    secrets_directory.chmod(0o700)
    (secrets_directory / "session_key.tmp").write_text("half-written", encoding="utf-8")

    result = run_script(secrets_directory)

    assert result.returncode == 0, result.stderr
    assert f"created {secrets_directory / 'session_key'}" in result.stdout
    assert not (secrets_directory / "session_key.tmp").exists()
    assert (secrets_directory / "session_key").read_text().strip() != "half-written"
    assert (secrets_directory / "session_key").stat().st_mode & 0o777 == 0o444


def test_an_interrupted_run_that_left_an_empty_file_is_repaired(tmp_path: Path) -> None:
    """A zero-byte file is what an interrupted run leaves behind, and it passes every
    "the file is there" check. Kept, it would fail much later as a signature the object
    storage rejects or a session cookie nothing can sign."""
    secrets_directory = tmp_path / ".secrets"
    secrets_directory.mkdir(parents=True)
    secrets_directory.chmod(0o700)
    (secrets_directory / "object_storage_secret_key").write_text("", encoding="utf-8")

    result = run_script(secrets_directory)

    assert result.returncode == 0, result.stderr
    secret_key = (secrets_directory / "object_storage_secret_key").read_text().strip()
    assert SECRET_KEY_PATTERN.match(secret_key)


def test_an_argument_it_does_not_understand_is_refused_by_name(tmp_path: Path) -> None:
    """CLAUDE.md error transparency: the reason names the argument, and nothing is
    written -- a mistyped `--secrets-directory` must not quietly fill the default one."""
    secrets_directory = tmp_path / ".secrets"

    result = run_script(secrets_directory, "--into", str(tmp_path))

    assert result.returncode != 0
    assert "--into" in result.stderr
    assert not secrets_directory.exists()


def test_a_container_user_other_than_the_developer_can_read_every_secret(
    tmp_path: Path,
) -> None:
    """The API gateway reads its database password as uid 1000, which is not the
    developer on every machine (#107): each file is readable by every user, and the
    directory, open to the developer only, keeps the files private on the machine."""
    secrets_directory = tmp_path / ".secrets"
    run_script(secrets_directory)

    assert secrets_directory.stat().st_mode & 0o777 == 0o700
    for name in SECRET_NAMES:
        assert (secrets_directory / name).stat().st_mode & 0o004, name


def test_a_second_run_makes_secrets_of_an_earlier_mode_readable(tmp_path: Path) -> None:
    """A machine set up before #107 has its secrets at 0600; the next start repairs
    them and keeps their values."""
    secrets_directory = tmp_path / ".secrets"
    run_script(secrets_directory)
    for name in SECRET_NAMES:
        (secrets_directory / name).chmod(0o600)
    before = {name: (secrets_directory / name).read_text() for name in SECRET_NAMES}

    result = run_script(secrets_directory)

    assert result.returncode == 0, result.stderr
    for name in SECRET_NAMES:
        assert (secrets_directory / name).stat().st_mode & 0o777 == 0o444, name
    assert {name: (secrets_directory / name).read_text() for name in SECRET_NAMES} == before
