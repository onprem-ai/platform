"""A real git server over HTTPS for tests: git's own smart-HTTP backend behind a TLS
listener with a throwaway certificate for 127.0.0.1.

Git catalogs are fetched over HTTPS only, so the fetcher's tests need a server that
speaks git's HTTP protocol over TLS. This one runs ``git http-backend`` (the CGI program
every git hosting stack wraps) per request, in a thread of the test process; the test
trusts its certificate by copying it into a trusted-certificate-authorities folder
(``trust_certificate``), as an operator does for an on-premises git server with a
private authority.
"""

import datetime
import http.server
import ipaddress
import os
import ssl
import subprocess
import threading
from collections.abc import Iterator
from contextlib import contextmanager
from pathlib import Path

from cryptography import x509
from cryptography.hazmat.primitives import hashes, serialization
from cryptography.hazmat.primitives.asymmetric import ec
from cryptography.x509.oid import NameOID

from tests.control_plane.tls_http_server import TLSThreadingHTTPServer

GIT_IDENTITY = ["-c", "user.name=___probe___", "-c", "user.email=___probe___@example.invalid"]


def _write_certificate(directory: Path) -> tuple[Path, Path]:
    key = ec.generate_private_key(ec.SECP256R1())
    name = x509.Name([x509.NameAttribute(NameOID.COMMON_NAME, "127.0.0.1")])
    now = datetime.datetime.now(datetime.UTC)
    certificate = (
        x509.CertificateBuilder()
        .subject_name(name)
        .issuer_name(name)
        .public_key(key.public_key())
        .serial_number(x509.random_serial_number())
        .not_valid_before(now - datetime.timedelta(minutes=1))
        .not_valid_after(now + datetime.timedelta(hours=1))
        .add_extension(
            x509.SubjectAlternativeName([x509.IPAddress(ipaddress.ip_address("127.0.0.1"))]),
            critical=False,
        )
        .add_extension(x509.BasicConstraints(ca=True, path_length=None), critical=True)
        .sign(key, hashes.SHA256())
    )
    certificate_path = directory / "server-certificate.pem"
    key_path = directory / "server-key.pem"
    certificate_path.write_bytes(certificate.public_bytes(serialization.Encoding.PEM))
    key_path.write_bytes(
        key.private_bytes(
            serialization.Encoding.PEM,
            serialization.PrivateFormat.PKCS8,
            serialization.NoEncryption(),
        )
    )
    return certificate_path, key_path


def _handler(
    project_root: Path, redirect_to: str | None, bearer_token: str | None = None
) -> type[http.server.BaseHTTPRequestHandler]:
    class GitHttpBackendHandler(http.server.BaseHTTPRequestHandler):
        def _request_body(self) -> bytes:
            """The request's body: by its length, or chunk by chunk, as a proxy that
            streams a body it does not know the length of sends it (the control plane
            forwards a git request that way)."""
            if "chunked" not in self.headers.get("Transfer-Encoding", "").lower():
                return self.rfile.read(int(self.headers.get("Content-Length") or 0))
            body = b""
            while True:
                size = int(self.rfile.readline().split(b";", 1)[0].strip() or b"0", 16)
                if size == 0:
                    # The trailer section, which ends with an empty line.
                    while self.rfile.readline().strip():
                        pass
                    return body
                body += self.rfile.read(size)
                self.rfile.readline()

        def _serve(self) -> None:
            if bearer_token is not None and self.headers.get("Authorization") != f"Bearer {bearer_token}":
                self.send_response(401)
                self.send_header("Content-Length", "0")
                self.end_headers()
                return
            if redirect_to is not None:
                self.send_response(301)
                self.send_header("Location", f"{redirect_to}{self.path}")
                self.send_header("Content-Length", "0")
                self.end_headers()
                return
            path, _, query = self.path.partition("?")
            body = self._request_body()
            environment = {
                "GIT_PROJECT_ROOT": str(project_root),
                "GIT_HTTP_EXPORT_ALL": "1",
                "PATH_INFO": path,
                "QUERY_STRING": query,
                "REQUEST_METHOD": self.command,
                "CONTENT_TYPE": self.headers.get("Content-Type", ""),
                "CONTENT_LENGTH": str(len(body)),
                "REMOTE_ADDR": "127.0.0.1",
                "PATH": os.environ.get("PATH", "/usr/bin:/bin"),
                "GIT_CONFIG_NOSYSTEM": "1",
                "GIT_CONFIG_GLOBAL": os.devnull,
            }
            if self.headers.get("Git-Protocol"):
                environment["GIT_PROTOCOL"] = self.headers["Git-Protocol"]
            output = subprocess.run(
                ["git", "http-backend"], input=body, env=environment, capture_output=True, check=False
            ).stdout
            head, _, payload = output.partition(b"\r\n\r\n")
            status = 200
            headers: list[tuple[str, str]] = []
            for line in head.decode("latin-1").split("\r\n"):
                key, _, value = line.partition(": ")
                if key.lower() == "status":
                    status = int(value.split()[0])
                elif key:
                    headers.append((key, value))
            self.send_response(status)
            for key, value in headers:
                self.send_header(key, value)
            self.send_header("Content-Length", str(len(payload)))
            self.end_headers()
            self.wfile.write(payload)

        do_GET = _serve
        do_POST = _serve

        def log_message(self, format: str, *args: object) -> None:  # noqa: A002 -- the base class's name
            return

    return GitHttpBackendHandler


class GitHttpsServer:
    """One served project root; ``url(name)`` is the address of ``<root>/<name>.git``."""

    def __init__(self, root: Path, port: int, certificate_path: Path) -> None:
        self.root = root
        self.port = port
        self.certificate_path = certificate_path

    def url(self, name: str) -> str:
        return f"https://127.0.0.1:{self.port}/{name}.git"

    def create_repository(self, name: str, files: dict[str, bytes], branch: str = "main") -> str:
        """A bare repository with one commit of ``files`` on ``branch``; the commit."""
        work = self.root / f"{name}-work"
        work.mkdir()
        git = ["git", *GIT_IDENTITY, "-C", str(work)]
        subprocess.run([*git, "init", "--quiet", "--initial-branch", branch], check=True)
        return self.commit(name, files, branch, work=work, first=True)

    def commit(
        self,
        name: str,
        files: dict[str, bytes],
        branch: str = "main",
        *,
        work: Path | None = None,
        first: bool = False,
        tag: str | None = None,
    ) -> str:
        """Replace the branch's files with ``files`` in a new commit; the commit."""
        work = work or self.root / f"{name}-work"
        git = ["git", *GIT_IDENTITY, "-C", str(work)]
        for existing in work.iterdir():
            if existing.name != ".git":
                subprocess.run(["rm", "-rf", str(existing)], check=True)
        for relative, data in files.items():
            target = work / relative
            target.parent.mkdir(parents=True, exist_ok=True)
            target.write_bytes(data)
        subprocess.run([*git, "add", "--all"], check=True)
        subprocess.run([*git, "commit", "--quiet", "--allow-empty", "-m", "___probe___"], check=True)
        if tag is not None:
            subprocess.run([*git, "tag", "-a", tag, "-m", tag], check=True)
        bare = self.root / f"{name}.git"
        if first:
            subprocess.run(["git", "init", "--quiet", "--bare", str(bare)], check=True)
        subprocess.run([*git, "push", "--quiet", "--tags", str(bare), f"HEAD:refs/heads/{branch}"], check=True)
        return subprocess.run(
            [*git, "rev-parse", "HEAD"], check=True, capture_output=True, text=True
        ).stdout.strip()


@contextmanager
def git_https_server(root: Path, *, redirect_to: str | None = None) -> Iterator[GitHttpsServer]:
    """A running server for ``root``, stopped when the block ends."""
    root.mkdir(parents=True, exist_ok=True)
    certificate_path, key_path = _write_certificate(root)
    context = ssl.SSLContext(ssl.PROTOCOL_TLS_SERVER)
    context.load_cert_chain(certificate_path, key_path)
    server = TLSThreadingHTTPServer(("127.0.0.1", 0), _handler(root, redirect_to), context)
    thread = threading.Thread(target=server.serve_forever, daemon=True)
    thread.start()
    try:
        yield GitHttpsServer(root, server.server_address[1], certificate_path)
    finally:
        server.shutdown()
        server.server_close()
        thread.join()


def trust_certificate(monkeypatch, folder: Path, certificate: Path) -> Path:
    """Trust ``certificate`` the way an operator does: copy it into the folder the
    control plane reads its own certificate authorities from, point the control plane
    at that folder, and load the folder as the control plane loads it at start
    (``load_trusted_certificate_authorities_at_start``, issue #350, decision C6).
    The test's load stands for the operator's ``sudo onprem-ai-ctl restart``: the
    control plane keeps what it loaded until the next start."""
    from control_plane.config import settings
    from control_plane.trusted_certificate_authorities import (
        load_trusted_certificate_authorities_at_start,
    )

    folder.mkdir(parents=True, exist_ok=True)
    target = folder / certificate.name
    target.write_bytes(certificate.read_bytes())
    monkeypatch.setattr(settings, "trusted_certificate_authorities_directory", str(folder))
    load_trusted_certificate_authorities_at_start()
    return target


@contextmanager
def git_http_server(root: Path, bearer_token: str) -> Iterator[GitHttpsServer]:
    """A running plain-http server for ``root`` that answers only the bearer token, as
    the control plane's catalog git server does on the internal network."""
    root.mkdir(parents=True, exist_ok=True)
    server = http.server.ThreadingHTTPServer(("127.0.0.1", 0), _handler(root, None, bearer_token))
    thread = threading.Thread(target=server.serve_forever, daemon=True)
    thread.start()
    try:
        yield GitHttpsServer(root, server.server_address[1], root / "no-certificate")
    finally:
        server.shutdown()
        server.server_close()


class FakeCatalogGitServer:
    """The catalog git server, for tests: a plain-http git server answering only the
    control plane's token, holding ``catalogs/<id>.git``. What walgit's follow does every
    interval, ``follow`` does at once: it makes the catalog's repository equal to an
    upstream repository (``mirror``), so a test decides when the copy happens."""

    def __init__(self, server: GitHttpsServer) -> None:
        self.server = server

    @property
    def url(self) -> str:
        return f"http://127.0.0.1:{self.server.port}"

    def follow(self, model_catalog_id: str, upstream: Path) -> None:
        """Copy every ref of the upstream bare repository into the catalog's repository."""
        target = self.server.root / "catalogs" / f"{model_catalog_id}.git"
        target.parent.mkdir(parents=True, exist_ok=True)
        if not target.exists():
            subprocess.run(["git", "init", "--quiet", "--bare", str(target)], check=True)
        subprocess.run(
            ["git", "--git-dir", str(upstream), "push", "--quiet", "--force", "--mirror", str(target)],
            check=True,
        )


@contextmanager
def fake_catalog_git_server(root: Path, monkeypatch) -> Iterator[FakeCatalogGitServer]:
    """A catalog git server for one test: the control plane's settings point at it, its
    token is the control plane's, and making a repository or setting its upstream
    succeeds (the follow itself is ``FakeCatalogGitServer.follow``)."""
    import httpx

    from control_plane import catalog_repositories
    from control_plane.catalog_git import catalog_git_token
    from control_plane.config import settings

    secret_key_file = root / "object_storage_secret_key"
    root.mkdir(parents=True, exist_ok=True)
    secret_key_file.write_text("___probe___-secret", encoding="utf-8")
    monkeypatch.setattr(settings, "object_storage_secret_key_file", str(secret_key_file))
    with git_http_server(root / "walgit", catalog_git_token()) as server:
        monkeypatch.setattr(settings, "catalog_git_url", f"http://127.0.0.1:{server.port}")

        def answer(request: httpx.Request) -> httpx.Response:
            if request.method == "PUT" and request.url.path.count("/") == 2:
                return httpx.Response(201, text="created")
            return httpx.Response(200, json={"revision": 1})

        monkeypatch.setattr(catalog_repositories, "catalog_git_transport", lambda: httpx.MockTransport(answer))
        yield FakeCatalogGitServer(server)
