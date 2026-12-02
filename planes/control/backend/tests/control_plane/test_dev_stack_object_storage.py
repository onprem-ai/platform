"""The control plane's object storage: RustFS in the development stack.

The compose file is the only place a developer's object storage is described, and these
things about it have to hold or the stack starts without a usable store: the two secrets
are mounted where the store and the backend read them, the one-shot initialisation runs
before the backend, and nothing in the stack creates a credential -- the pair is
generated on the developer's machine by `dev/create-dev-secrets.sh`, and the store is
started with it.

The compose assertions read checked-in files, so they run on any machine and need no
container engine. The initialisation script is driven end to end against a small S3
server in this process that checks each request's SigV4 credential the way the store
does, under every POSIX shell this machine has.
"""

import hashlib
import hmac
import http.server
import os
import shutil
import subprocess
import threading
from collections.abc import Iterator
from pathlib import Path
from urllib.parse import urlsplit

import pytest
import yaml

from control_plane.config import Settings

CONTROL_PLANE_DIRECTORY = Path(__file__).resolve().parents[3]
COMPOSE_FILE = CONTROL_PLANE_DIRECTORY / "compose.yaml"
ENVIRONMENT_EXAMPLE_FILE = CONTROL_PLANE_DIRECTORY / ".env.example"
INITIALIZE_OBJECT_STORAGE_SCRIPT = (
    CONTROL_PLANE_DIRECTORY / "object-storage/initialize-object-storage.sh"
)
RUSTFS_IMAGE = (
    "rustfs/rustfs:1.0.4@sha256:"
    "e287e99762a4a3e7b706526e01f2ff755f67db165e9be9f6b907adc6fb6d6ee1"
)

#: Where a compose secret lands by default, and what `Settings` reads without being
#: told: `/run/secrets` belongs to the compose `secrets:` block, so both credentials sit
#: beside the other secrets.
ACCESS_KEY_TARGET = "/run/secrets/object_storage_access_key"
SECRET_KEY_TARGET = "/run/secrets/object_storage_secret_key"

ACCESS_KEY = "___probe___access0001"
SECRET_KEY = "___probe___secret000000000000000000000001"


@pytest.fixture(scope="module")
def compose() -> dict:
    return yaml.safe_load(COMPOSE_FILE.read_text(encoding="utf-8"))


def test_the_object_storage_is_pinned_and_keeps_its_data_in_a_volume(compose: dict) -> None:
    """Pinned by digest, one durable volume, a health check on its readiness route."""
    store = compose["services"]["object-storage"]

    assert store["image"] == RUSTFS_IMAGE
    # Not the image's own /data: an engine copies that directory's owner (the
    # image's uid 10001) into an empty volume at the first start, after
    # directory-preparation gave the volume to uid 1000 in the release.
    assert "object-storage-data:/var/lib/object-storage" in store["volumes"]
    assert store["command"] == ["/var/lib/object-storage"]
    assert "object-storage-data" in compose["volumes"]
    assert store["healthcheck"]["test"][-1] == "http://127.0.0.1:9000/health/ready"


def test_the_object_storage_is_started_with_the_key_pair_from_its_secret_files(
    compose: dict,
) -> None:
    """The store's own key pair is the developer's generated pair, read from files, never
    a value in the compose file."""
    store = compose["services"]["object-storage"]

    assert store["environment"]["RUSTFS_ACCESS_KEY_FILE"] == ACCESS_KEY_TARGET
    assert store["environment"]["RUSTFS_SECRET_KEY_FILE"] == SECRET_KEY_TARGET
    assert "RUSTFS_ACCESS_KEY" not in store["environment"]
    assert "RUSTFS_SECRET_KEY" not in store["environment"]


def test_the_two_object_storage_secrets_come_from_files_the_developer_generated(
    compose: dict,
) -> None:
    declared = compose["secrets"]

    assert declared["object_storage_access_key"] == {
        "file": "./.secrets/object_storage_access_key"
    }
    assert declared["object_storage_secret_key"] == {
        "file": "./.secrets/object_storage_secret_key"
    }


@pytest.mark.parametrize("service_name", ["object-storage", "object-storage-init", "backend"])
def test_each_service_that_reads_the_credentials_gets_them_at_the_default_target(
    compose: dict, service_name: str
) -> None:
    """Plain names, so the engine mounts each at `/run/secrets/<name>` -- which is what
    `Settings`, the store and the initialisation script read. An explicit target here
    would be a second place the path is spelled, and the two would drift."""
    service = compose["services"][service_name]

    assert "object_storage_access_key" in service["secrets"]
    assert "object_storage_secret_key" in service["secrets"]
    assert all(isinstance(entry, str) for entry in service["secrets"])
    assert "OBJECT_STORAGE_ACCESS_KEY_FILE" not in service.get("environment", {})
    assert "OBJECT_STORAGE_SECRET_KEY_FILE" not in service.get("environment", {})


def test_the_default_target_is_the_path_the_settings_already_carry() -> None:
    """Nothing in compose spells these paths for the backend, so the code defaults are
    the only place they exist. If one moved, the mounted file and the file the store
    opens would be different files and every request would fail its signature."""
    fields = Settings.model_fields

    assert fields["object_storage_access_key_file"].default == ACCESS_KEY_TARGET
    assert fields["object_storage_secret_key_file"].default == SECRET_KEY_TARGET
    script = INITIALIZE_OBJECT_STORAGE_SCRIPT.read_text(encoding="utf-8")
    assert f"OBJECT_STORAGE_ACCESS_KEY_FILE:-{ACCESS_KEY_TARGET}" in script
    assert f"OBJECT_STORAGE_SECRET_KEY_FILE:-{SECRET_KEY_TARGET}" in script


def test_the_backend_is_told_which_object_storage_to_use(compose: dict) -> None:
    environment = compose["services"]["backend"]["environment"]

    assert environment["OBJECT_STORAGE_ENDPOINT_URL"] == (
        "${OBJECT_STORAGE_ENDPOINT_URL:-http://object-storage:9000}"
    )
    assert environment["OBJECT_STORAGE_BUCKET"] == (
        "${OBJECT_STORAGE_BUCKET:-onprem-ai-control-plane}"
    )
    assert environment["OBJECT_STORAGE_REGION"] == "${OBJECT_STORAGE_REGION:-us-east-1}"


def test_the_initialisation_creates_the_bucket_the_backend_uses(compose: dict) -> None:
    """One variable names the bucket for both, so the two cannot disagree; the catalog
    git server's bucket is the second."""
    initialisation = compose["services"]["object-storage-init"]["environment"]

    assert initialisation["OBJECT_STORAGE_BUCKETS"] == (
        "${OBJECT_STORAGE_BUCKET:-onprem-ai-control-plane} onprem-ai-catalog-git"
    )


def test_no_backend_instance_starts_before_the_object_storage_is_initialised(
    compose: dict,
) -> None:
    """A backend instance fails its startup reachability check against a bucket that is
    not there yet, so the one-shot step has to have finished first."""
    depends_on = compose["services"]["backend"]["depends_on"]

    assert depends_on["object-storage-init"] == {
        "condition": "service_completed_successfully"
    }


def test_the_migrations_do_not_wait_for_the_object_storage(compose: dict) -> None:
    """`init` upgrades the database, which must still be possible while object storage is
    down: an operator recovering a stack fixes the schema first and the store second."""
    assert "object-storage-init" not in compose["services"]["init"]["depends_on"]


def test_the_initialisation_waits_for_the_object_storage_to_be_healthy(
    compose: dict,
) -> None:
    initialisation = compose["services"]["object-storage-init"]

    assert initialisation["image"] == RUSTFS_IMAGE
    assert initialisation["depends_on"]["object-storage"] == {"condition": "service_healthy"}
    assert initialisation["restart"] == "no"


def test_the_object_storage_settings_are_documented_for_an_operator() -> None:
    example = ENVIRONMENT_EXAMPLE_FILE.read_text(encoding="utf-8")

    for setting_name in (
        "OBJECT_STORAGE_ENDPOINT_URL",
        "OBJECT_STORAGE_BUCKET",
        "OBJECT_STORAGE_REGION",
        "OBJECT_STORAGE_ACCESS_KEY_FILE",
        "OBJECT_STORAGE_SECRET_KEY_FILE",
    ):
        assert setting_name in example
    # The files are mounted; their contents are never written into an environment file.
    assert "OBJECT_STORAGE_ACCESS_KEY=" not in example
    assert "OBJECT_STORAGE_SECRET_KEY=" not in example


# The initialisation script, end to end


class _SigningS3Handler(http.server.BaseHTTPRequestHandler):
    """The requests the initialisation makes, answered the way an S3 store answers them:
    the readiness route, `PUT /<bucket>` (creating one that exists is accepted), and
    `HEAD /<bucket>`. Every bucket request must carry a SigV4 Authorization header signed
    with the configured secret; a wrong one gets the store's 403 with its own reason."""

    server: "_SigningS3Server"

    def log_message(self, format: str, *args: object) -> None:  # noqa: A002 -- the base class's name
        return None

    def _answer(self, status: int, body: bytes = b"") -> None:
        self.send_response(status)
        self.send_header("Content-Length", str(len(body)))
        self.end_headers()
        if self.command != "HEAD" and body:
            self.wfile.write(body)

    def _signed_with_the_secret(self) -> bool:
        authorization = self.headers.get("Authorization", "")
        if not authorization.startswith("AWS4-HMAC-SHA256 "):
            return False
        fields = dict(
            part.strip().split("=", 1) for part in authorization[len("AWS4-HMAC-SHA256 ") :].split(",")
        )
        access_key, date, region, service, _ = fields["Credential"].split("/")
        if access_key != self.server.access_key:
            return False
        signed_headers = fields["SignedHeaders"].split(";")
        canonical_headers = "".join(
            f"{name}:{(self.headers.get(name) or '').strip()}\n" for name in signed_headers
        )
        payload_hash = self.headers.get("x-amz-content-sha256") or hashlib.sha256(b"").hexdigest()
        path = urlsplit(self.path).path
        canonical_request = "\n".join(
            [self.command, path, "", canonical_headers, ";".join(signed_headers), payload_hash]
        )
        amz_date = self.headers.get("x-amz-date", "")
        scope = f"{date}/{region}/{service}/aws4_request"
        string_to_sign = "\n".join(
            [
                "AWS4-HMAC-SHA256",
                amz_date,
                scope,
                hashlib.sha256(canonical_request.encode()).hexdigest(),
            ]
        )
        key = f"AWS4{self.server.secret_key}".encode()
        for part in (date, region, service, "aws4_request"):
            key = hmac.new(key, part.encode(), hashlib.sha256).digest()
        expected = hmac.new(key, string_to_sign.encode(), hashlib.sha256).hexdigest()
        return hmac.compare_digest(expected, fields["Signature"])

    def _bucket_request(self) -> None:
        bucket = urlsplit(self.path).path.strip("/")
        if not self._signed_with_the_secret():
            self._answer(
                403,
                b"<Error><Code>SignatureDoesNotMatch</Code><Message>The request signature "
                b"we calculated does not match the signature you provided.</Message></Error>",
            )
            return
        if self.command == "PUT":
            self.server.buckets.add(bucket)
            self._answer(200)
        elif bucket in self.server.buckets:
            self._answer(200)
        else:
            self._answer(404)

    def do_GET(self) -> None:  # noqa: N802 -- the standard library's name
        if self.path == "/health/ready":
            self._answer(200 if self.server.ready else 503, b"{}")
        else:
            self._answer(404)

    def do_PUT(self) -> None:  # noqa: N802 -- the standard library's name
        self._bucket_request()

    def do_HEAD(self) -> None:  # noqa: N802 -- the standard library's name
        self._bucket_request()


class _SigningS3Server(http.server.ThreadingHTTPServer):
    def __init__(self, access_key: str, secret_key: str) -> None:
        super().__init__(("127.0.0.1", 0), _SigningS3Handler)
        self.access_key = access_key
        self.secret_key = secret_key
        self.buckets: set[str] = set()
        self.ready = True


@pytest.fixture
def s3_server() -> Iterator[_SigningS3Server]:
    server = _SigningS3Server(ACCESS_KEY, SECRET_KEY)
    thread = threading.Thread(target=server.serve_forever, daemon=True)
    thread.start()
    try:
        yield server
    finally:
        server.shutdown()
        server.server_close()


def _available_posix_shells() -> list[tuple[str, tuple[str, ...] | None]]:
    """Every POSIX shell on this machine, as `(id, argv prefix)`. The script runs under
    busybox `ash` in the store's Alpine image, so it has to hold in more than bash's
    `sh`; its own `#!/bin/sh` is always exercised."""
    shells: list[tuple[str, tuple[str, ...] | None]] = [("bin-sh", None)]
    busybox = shutil.which("busybox")
    if busybox is not None:
        shells.append(("busybox-ash", (busybox, "sh")))
    dash = shutil.which("dash")
    if dash is not None:
        shells.append(("dash", (dash,)))
    return shells


POSIX_SHELLS = _available_posix_shells()


def _initialize_object_storage(
    tmp_path: Path,
    server: _SigningS3Server,
    *,
    secret_key: str = SECRET_KEY,
    write_secret_key: bool = True,
    buckets: str = "onprem-ai-control-plane onprem-ai-catalog-git",
    shell: tuple[str, ...] | None = None,
    ready_attempts: int | None = None,
) -> subprocess.CompletedProcess[str]:
    credentials = tmp_path / "object-storage-secrets"
    credentials.mkdir(exist_ok=True)
    (credentials / "access_key").write_text(ACCESS_KEY, encoding="ascii")
    if write_secret_key:
        (credentials / "secret_key").write_text(secret_key, encoding="ascii")
    environment = os.environ.copy()
    environment["OBJECT_STORAGE_ENDPOINT_URL"] = f"http://127.0.0.1:{server.server_port}"
    environment["OBJECT_STORAGE_BUCKETS"] = buckets
    environment["OBJECT_STORAGE_ACCESS_KEY_FILE"] = str(credentials / "access_key")
    environment["OBJECT_STORAGE_SECRET_KEY_FILE"] = str(credentials / "secret_key")
    if ready_attempts is not None:
        environment["OBJECT_STORAGE_READY_ATTEMPTS"] = str(ready_attempts)
    return subprocess.run(
        [*(shell or ("sh",)), str(INITIALIZE_OBJECT_STORAGE_SCRIPT)],
        capture_output=True,
        text=True,
        env=environment,
        timeout=60,
    )


@pytest.mark.parametrize(
    "shell", [shell for _, shell in POSIX_SHELLS], ids=[name for name, _ in POSIX_SHELLS]
)
def test_the_initialisation_creates_every_bucket_and_checks_each(
    tmp_path: Path, s3_server: _SigningS3Server, shell: tuple[str, ...] | None
) -> None:
    result = _initialize_object_storage(tmp_path, s3_server, shell=shell)

    assert result.returncode == 0, result.stderr
    assert s3_server.buckets == {"onprem-ai-control-plane", "onprem-ai-catalog-git"}
    assert "Bucket onprem-ai-control-plane is ready." in result.stdout
    assert "Bucket onprem-ai-catalog-git is ready." in result.stdout
    assert "Object storage is ready" in result.stdout


def test_the_initialisation_changes_nothing_the_second_time(
    tmp_path: Path, s3_server: _SigningS3Server
) -> None:
    """Every start runs it; a bucket that exists is accepted, not an error."""
    assert _initialize_object_storage(tmp_path, s3_server).returncode == 0

    result = _initialize_object_storage(tmp_path, s3_server)

    assert result.returncode == 0, result.stderr
    assert "Object storage is ready" in result.stdout


@pytest.mark.parametrize(
    "shell", [shell for _, shell in POSIX_SHELLS], ids=[name for name, _ in POSIX_SHELLS]
)
def test_a_wrong_secret_stops_the_initialisation_with_the_stores_reason_and_no_secret(
    tmp_path: Path, s3_server: _SigningS3Server, shell: tuple[str, ...] | None
) -> None:
    """CLAUDE.md: the store's own reason survives; the credential never appears."""
    wrong_secret = "___probe___wrong-secret-a\\tb"
    result = _initialize_object_storage(
        tmp_path, s3_server, secret_key=wrong_secret, shell=shell
    )

    assert result.returncode != 0
    assert "refused to create bucket onprem-ai-control-plane (HTTP 403)" in result.stderr
    assert "SignatureDoesNotMatch" in result.stderr
    assert "key pair the object storage was started with" in result.stderr
    assert wrong_secret not in result.stderr
    assert wrong_secret not in result.stdout
    assert s3_server.buckets == set()


def test_a_missing_credential_file_stops_the_initialisation_and_names_it(
    tmp_path: Path, s3_server: _SigningS3Server
) -> None:
    """It never creates a key of its own: the pair flows in."""
    result = _initialize_object_storage(tmp_path, s3_server, write_secret_key=False)

    assert result.returncode != 0
    assert str(tmp_path / "object-storage-secrets/secret_key") in result.stderr
    assert "create-dev-secrets.sh" in result.stderr


def test_a_store_that_never_becomes_ready_stops_the_initialisation(
    tmp_path: Path, s3_server: _SigningS3Server
) -> None:
    s3_server.ready = False

    result = _initialize_object_storage(tmp_path, s3_server, ready_attempts=2)

    assert result.returncode != 0
    assert "did not answer its readiness check within 2 seconds" in result.stderr
