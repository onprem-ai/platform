"""Fixtures every control-plane test module may ask for by name.

One definition of the object storage a collection runs against, because a collection has
two processes in it: the backend instance that seeds and the collector child that stores.
A copy of this setup that drifted would point them at two different stores, and the test
that noticed would be a confusing one.
"""

import os
import tempfile
from collections.abc import AsyncIterator, Iterator
from pathlib import Path

import pytest

from tests.control_plane.machine_address_support import MachineAddressesFile
from tests.control_plane.fake_object_storage import (
    COLLECTOR_TEST_BUCKET,
    TEST_ACCESS_KEY,
    TEST_SECRET_KEY,
    RunningFakeObjectStorage,
)


@pytest.fixture
async def object_storage(
    tmp_path: Path, monkeypatch: pytest.MonkeyPatch
) -> AsyncIterator[RunningFakeObjectStorage]:
    """Object storage a collector child can reach, and credentials it can read.

    The child is a real process: it builds its own package store from the environment
    ``spawn_collector`` hands it, so the endpoint and the two credential files have to be
    in that environment. ``TMPDIR`` is there for the same reason -- the child derives the
    scratch directory itself, and it must derive the one the test wrote.

    The same five values are put on this process's own ``settings`` as well, because a
    test that calls ``collect`` in this process reads them from there: ``Settings`` was
    built when ``control_plane.config`` was imported, and setting the environment again
    would change nothing.
    """
    from control_plane.config import settings

    access_key_path = tmp_path / "object_storage_access_key"
    secret_key_path = tmp_path / "object_storage_secret_key"
    access_key_path.write_text(TEST_ACCESS_KEY, encoding="utf-8")
    secret_key_path.write_text(TEST_SECRET_KEY, encoding="utf-8")
    async with RunningFakeObjectStorage(bucket=COLLECTOR_TEST_BUCKET) as running:
        for name, value in (
            ("OBJECT_STORAGE_ENDPOINT_URL", running.endpoint_url),
            ("OBJECT_STORAGE_BUCKET", COLLECTOR_TEST_BUCKET),
            ("OBJECT_STORAGE_REGION", "us-east-1"),
            ("OBJECT_STORAGE_ACCESS_KEY_FILE", str(access_key_path)),
            ("OBJECT_STORAGE_SECRET_KEY_FILE", str(secret_key_path)),
            ("TMPDIR", str(tmp_path)),
        ):
            monkeypatch.setenv(name, value)
        monkeypatch.setattr(settings, "object_storage_endpoint_url", running.endpoint_url)
        monkeypatch.setattr(settings, "object_storage_bucket", COLLECTOR_TEST_BUCKET)
        monkeypatch.setattr(settings, "object_storage_region", "us-east-1")
        monkeypatch.setattr(settings, "object_storage_access_key_file", str(access_key_path))
        monkeypatch.setattr(settings, "object_storage_secret_key_file", str(secret_key_path))
        monkeypatch.setattr(tempfile, "tempdir", str(tmp_path))
        yield running


@pytest.fixture(autouse=True)
def machine_addresses_file(
    tmp_path_factory: pytest.TempPathFactory, monkeypatch: pytest.MonkeyPatch
) -> MachineAddressesFile:
    """Every test reads this machine's addresses from its own file, never from the
    detector's file on the machine running the tests.

    The file does not exist until the test writes it, so a test that writes nothing
    sees a detector that has not run yet.
    """
    path = tmp_path_factory.mktemp("machine-addresses") / "machine-addresses.json"
    monkeypatch.setenv("MACHINE_ADDRESSES_FILE", str(path))
    return MachineAddressesFile(path)


@pytest.fixture(autouse=True)
def files_are_written_as_an_installer_writes_them() -> Iterator[None]:
    """Every file and folder a test writes gets the mode an installer gives: umask
    022, so group and others cannot write it.

    The trusted-certificate-authorities reader refuses a folder or a file that group
    or others can write (docs/proposals/trusted-certificate-authorities-per-machine.md,
    rule 3). A machine whose login umask is 002 would otherwise make every test that
    copies a certificate into a folder see it refused."""
    previous = os.umask(0o022)
    yield
    os.umask(previous)


@pytest.fixture(autouse=True)
def model_catalog_built_states_forgotten() -> Iterator[None]:
    """Every test starts with no built model catalog state: the control plane holds it
    in memory for its whole life, and a test process runs many starts, so a catalog
    another test built is never answered from here."""
    from control_plane.model_catalog_built_state import model_catalog_built_states

    model_catalog_built_states.clear()
    yield
    model_catalog_built_states.clear()


@pytest.fixture(autouse=True)
def failed_keys_forgotten() -> Iterator[None]:
    """Every test starts with no failed control plane API keys: the control plane counts
    them per address in memory, and every test's requests come from one address."""
    from control_plane.failed_key_limit import failed_key_limit

    failed_key_limit.clear()
    yield
    failed_key_limit.clear()


@pytest.fixture(autouse=True)
def catalog_histories_forgotten() -> Iterator[None]:
    """Every test starts with no kept catalog history: the control plane keeps the last
    few in memory, each a task of the event loop that read it, and a test's loop is gone
    when the next test runs."""
    from control_plane.deploy_profile_revisions import forget_catalog_histories

    forget_catalog_histories()
    yield
    forget_catalog_histories()


@pytest.fixture(autouse=True)
def trusted_certificate_authorities_not_loaded(monkeypatch: pytest.MonkeyPatch) -> None:
    """Every test loads the trusted-certificate-authorities folder as this test's own
    settings point at it, never the set an earlier test in this process loaded.

    The control plane loads the folder once at start and keeps that one set for its
    whole life (issue #350, decision C6). A test process runs many starts, one per
    test: this unloads the set and its load time before each, so a test's first use
    loads the folder as the test configured it. A test that changes the folder
    midway reloads it with ``load_trusted_certificate_authorities_at_start``, which
    is the restart a real deployment runs.
    """
    import control_plane.trusted_certificate_authorities as trust_module

    monkeypatch.setattr(trust_module, "_loaded", None)
    monkeypatch.setattr(trust_module, "_loaded_at", None)


@pytest.fixture
def socket_account_holds_every_permission(monkeypatch: pytest.MonkeyPatch) -> None:
    """The account a test's socket connected as holds every permission.

    A subscription is checked against the account its socket connected as, read from the
    socket's session and the account's roles in the database. A test that calls the
    ``subscribe`` handler directly, with no connection behind it, stands in for that
    check here; the check itself is tested with a real account in
    ``test_socketio_channel_permissions.py``.
    """
    from control_plane import socketio_server

    async def holds(_socket_id: str, _required) -> bool:
        return True

    monkeypatch.setattr(socketio_server, "_socket_holds", holds)
