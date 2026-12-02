"""The two guards that keep the control plane's outbound trust whole: every package in
the backend's lock is classified for the outbound TLS connections it can open, and every
HTTP library in the venv really trusts the shared bundle every control-plane container
reads.

The one-shot ``trusted-certificate-authorities-bundle-writer`` service (issue #350,
``control_plane.trusted_certificate_authorities_bundle``) merges the machine's
``/etc/onprem-ai/trusted-certificate-authorities/`` folder into the image's public roots, and each
control-plane image sets six variables at the one result in its ``ENV``. A
library that opens an outbound TLS connection then finds the roots to verify against
through one of those variables, or through truststore's injection of the system store,
which ``SSL_CERT_FILE`` sets. Neither is obvious, and both drift: a new dependency can
open TLS connections no variable covers, quietly, the way a single sign-on library once
read only certifi. So the first guard reads ``uv.lock`` and refuses a package that
neither list names: the person who adds it reads the installed source, classifies it,
and where it can open a connection, adds its trust check. The second guard starts a
local HTTPS server with a certificate from an authority the test generates, hands a
child process the same six variables at a bundle that holds that authority, and makes
one GET through every HTTP library the backend's venv can import; with a bundle that
lacks the authority, every library must refuse the connection with a certificate error.

Both lists are built from this lock, package by package, by reading the installed
sources in ``.venv/lib/python3.12/site-packages``: what a package imports and how its
client code builds its SSL context decides the list, never the package's name.
"""

import http.server
import json
import os
import ssl
import subprocess
import sys
import threading
import tomllib
from collections.abc import Iterator
from contextlib import contextmanager
from pathlib import Path
from typing import Literal, TypedDict

import certifi
import pytest

import control_plane

from tests.control_plane.operator_certificate_support import OperatorCertificateAuthority
from tests.control_plane.tls_http_server import TLSThreadingHTTPServer

#: The lock the first guard reads: the backend's own, the one ``uv sync --frozen``
#: installs the venv from.
LOCK_FILE = Path(control_plane.__file__).resolve().parents[1] / "uv.lock"

#: How each locked package that can open an outbound TLS connection finds the roots it
#: verifies against, read from the installed package's own source, and where in the
#: control plane it runs. A package new to ``uv.lock`` fails the guard until the person
#: who adds it writes its entry here, or below, after checking the installed source.
OUTBOUND_TLS_PACKAGES: dict[str, str] = {
    # The HTTP libraries the control plane itself speaks through.
    "httpx": (
        "SSL_CERT_FILE, which its own default context reads when trust_env is on "
        "(httpx/_config.py, create_ssl_context); certifi otherwise; truststore's "
        "injection loads the system store into every context as the backstop"
    ),
    "httpx2": (
        "SSL_CERT_FILE the same way, and otherwise truststore's own context, the system "
        "store (httpx2/_config.py, create_ssl_context); single sign-on, the MCP endpoint "
        "and the DevOps agent's model calls speak through it"
    ),
    "httpcore": (
        "the connection layer under httpx: it opens the TLS connection with the context "
        "httpx builds (SSL_CERT_FILE); it builds no context of its own"
    ),
    "httpcore2": (
        "the connection layer under httpx2: it opens the TLS connection with the context "
        "httpx2 builds (SSL_CERT_FILE, or truststore's); it builds no context of its own"
    ),
    "requests": (
        "REQUESTS_CA_BUNDLE, then CURL_CA_BUNDLE, then certifi "
        "(requests/sessions.py, merge_environment_settings)"
    ),
    "urllib3": (
        "the ssl module's default context, whose load_default_certs loads the OpenSSL "
        "default paths (SSL_CERT_FILE) (urllib3/connection.py, _ssl_wrap_socket_and_"
        "match_hostname); under requests it loads the REQUESTS_CA_BUNDLE file instead"
    ),
    "aiohttp": (
        "its default client context is ssl.create_default_context(), built at import "
        "time, which loads the OpenSSL default paths (SSL_CERT_FILE) "
        "(aiohttp/connector.py, _make_ssl_context); truststore's injection adds the "
        "system store to every context on top"
    ),
    "anyio": (
        "TLS streams: the context the caller passes, or the ssl module's default context "
        "when there is none (SSL_CERT_FILE) (anyio/streams/tls.py, TLSStream.wrap); the "
        "async transports of httpx and httpx2 run on it, with their own contexts"
    ),
    "authlib": (
        "single sign-on: its OAuth clients are httpx2/httpx clients "
        "(authlib/integrations/httpx_client), and the control plane's own transport for "
        "them is httpx2 (SSL_CERT_FILE)"
    ),
    # The AWS-shaped object storage stack.
    "botocore": (
        "AWS_CA_BUNDLE, its ca_bundle setting, loaded into the context it builds itself; "
        "certifi otherwise (botocore/configprovider.py, botocore/httpsession.py)"
    ),
    "aiobotocore": (
        "the object storage client: aiohttp carries its connections, with the "
        "certificate authority bundle botocore resolves for it (AWS_CA_BUNDLE) loaded "
        "into the context (aiobotocore/httpsession.py)"
    ),
    # The management stream.
    "grpcio": (
        "channels verify with the roots the gRPC core reads: "
        "GRPC_DEFAULT_SSL_ROOTS_FILE_PATH, then the image's system bundle; the control "
        "plane serves the management stream, so its own gRPC use is inbound"
    ),
    # The packages that ride on the HTTP libraries above.
    "onprem-ai-control-plane": (
        "the control plane itself: its outbound connections run through the libraries "
        "above it on this list, in the clients its own modules build"
    ),
    "openai": "the model client of the DevOps agent: httpx2 (SSL_CERT_FILE)",
    "langchain-openai": (
        "the DevOps agent's model calls, through openai's client: httpx2 (SSL_CERT_FILE)"
    ),
    "langchain-core": (
        "the DevOps agent's graph pieces: httpx for its SSRF-checked transport and "
        "requests for diagram rendering (SSL_CERT_FILE / REQUESTS_CA_BUNDLE)"
    ),
    "langsmith": (
        "tracing: requests (REQUESTS_CA_BUNDLE) and httpx2/httpx (SSL_CERT_FILE), "
        "whichever its own backend selector picks (langsmith/_httpx.py)"
    ),
    "langgraph-sdk": (
        "the client for a LangGraph server: httpx (SSL_CERT_FILE) and websockets; locked "
        "through langgraph, not used by the control plane"
    ),
    "tiktoken": (
        "downloads an encoding over HTTPS through requests (REQUESTS_CA_BUNDLE) when it "
        "is not in the cache (tiktoken/load.py)"
    ),
    "mcp": (
        "agent clients: the streamable HTTP and SSE transports are httpx2's "
        "(SSL_CERT_FILE); its OAuth client is authlib's"
    ),
    "websockets": (
        "wss clients: the ssl module's default context when the caller passes none "
        "(SSL_CERT_FILE) (websockets/asyncio/client.py, websockets/sync/client.py)"
    ),
    "simple-websocket": (
        "the sync WebSocket client of python-socketio: the ssl module's default context "
        "for wss addresses (SSL_CERT_FILE) (simple_websocket/ws.py); the control plane "
        "uses only its server side"
    ),
    "python-engineio": (
        "the client half, which the control plane does not use (it serves the frontend's "
        "real-time transport): polling through requests (REQUESTS_CA_BUNDLE), the "
        "websocket transport through aiohttp"
    ),
    "python-socketio": (
        "the client half, which the control plane does not use: it rides on "
        "python-engineio's requests/aiohttp connections and simple-websocket's"
    ),
    # Databases and caches that speak TLS when the server asks for it.
    "asyncpg": (
        "TLS to a PostgreSQL server that asks for it, through the ssl module's default "
        "context (SSL_CERT_FILE) (asyncpg/connect_utils.py)"
    ),
    "redis": (
        "TLS to a Redis server through the ssl module's default context (SSL_CERT_FILE) "
        "when the address is rediss:// (redis/connection.py); the control plane's Redis "
        "is an internal compose service without TLS"
    ),
    # Tools, not parts of the control plane's images: locked all the same, so the
    # classification states where each one's connections run.
    "jsonschema": (
        "a schema reference at a remote address, when one is resolved, through requests "
        "or urllib.request (REQUESTS_CA_BUNDLE / SSL_CERT_FILE) "
        "(jsonschema/validators.py, resolve_remote); the control plane resolves its "
        "schemas locally"
    ),
    "nodeenv": (
        "downloads a node distribution over HTTPS through urllib.request (SSL_CERT_FILE) "
        "when its installer is asked for one; pyright's installation is what asks"
    ),
    "pip": (
        "installs from an HTTPS index through its vendored requests, urllib3 and "
        "certifi, with an optional truststore mode (pip/_internal/network/session.py); a "
        "development tool locked through pip-audit, never in the control plane's images"
    ),
    "pip-audit": (
        "queries PyPI and OSV over HTTPS through requests (REQUESTS_CA_BUNDLE) "
        "(pip_audit/_cache.py); a development tool, never in the control plane's images"
    ),
    "pyright": (
        "its installer downloads the type checker over HTTPS through http.client "
        "(SSL_CERT_FILE) (pyright/_mureq.py); a development tool, never in the control "
        "plane's images"
    ),
    "setuptools": (
        "its pyproject validation can download the classifier list from PyPI through "
        "urllib.request (SSL_CERT_FILE) (setuptools/config/_validate_pyproject/"
        "formats.py); a build tool locked through grpcio-tools, never in the control "
        "plane's images"
    ),
}

#: Why each remaining locked package was reviewed as opening no outbound TLS connection.
#: The reasons name what the package does, and for the ones whose sources import network
#: code anyway, why that code opens no connection here.
PACKAGES_WITHOUT_OUTBOUND_TLS: dict[str, str] = {
    "aiohappyeyeballs": (
        "dials plain TCP addresses for aiohttp's happy-eyeballs resolver; TLS, when "
        "there is any, is aiohttp's"
    ),
    "aioitertools": "async iteration helpers for aiobotocore",
    "aiosignal": "installs asyncio signal handlers",
    "aiosqlite": "SQLite for the development stack's tests; SQLite has no network",
    "alembic": "schema migrations; the database connection belongs to the driver (asyncpg here)",
    "annotated-doc": "documentation typing for fastapi",
    "annotated-types": "typing constraints for pydantic",
    "argon2-cffi": "password hashing (pwdlib's argon2)",
    "argon2-cffi-bindings": "password hashing (pwdlib's argon2)",
    "attrs": "class decoration for jsonschema",
    "bidict": "bidirectional maps for python-socketio's rooms",
    "boolean-py": "license expression parsing for cyclonedx-python-lib",
    "cachecontrol": (
        "a caching adapter over requests' transports (pip-audit's); the connections are "
        "requests' and urllib3's"
    ),
    "certifi": (
        "the bundled public roots, what the packages above verify against when no "
        "variable names another bundle; it makes no connection"
    ),
    "cffi": "C bindings for argon2 and cryptography",
    "charset-normalizer": "text encoding detection for requests",
    "click": "command line parsing for pip-audit and uvicorn",
    "colorama": "terminal colors for pytest on Windows",
    "coverage": "test coverage; its socket use coordinates local processes",
    "cryptography": (
        "the certificate and key operations, all local; the authority this test's second "
        "guard generates comes from here"
    ),
    "cyclonedx-python-lib": "builds SBOM documents for pip-audit, from the local environment",
    "defusedxml": "XML parsing with refusals, for langchain-core",
    "distro": "names the Linux distribution for langsmith",
    "fastapi": (
        "serves the control plane's API; its http.client import names status codes for "
        "OpenAPI documents (fastapi/openapi/utils.py)"
    ),
    "filelock": "file locks; its socket use reads the host name",
    "frozenlist": "list structures for aiohttp",
    "googleapis-common-protos": (
        "protobuf definitions for Google APIs, the error details through grpcio-status; "
        "its installed sources import no client and no socket"
    ),
    "greenlet": "the coroutine bridge for sqlalchemy",
    "grpcio-status": "error detail protos for grpcio; the connection is grpcio's",
    "grpcio-tools": "generates the grpcio stubs; a development tool",
    "h11": "HTTP/1.1 parsing for httpcore and httpcore2; the connections are theirs",
    "httptools": "HTTP parsing for uvicorn",
    "httpx2-jsfetch": (
        "httpx2's transport on emscripten, where the browser holds the trust; the "
        "platform marker keeps it out of this venv"
    ),
    "idna": "international domain names for httpx and aiohttp",
    "iniconfig": "pytest configuration parsing",
    "itsdangerous": "signed values for the session",
    "jiter": "JSON parsing for openai",
    "jmespath": "JSON queries for botocore",
    "joserfc": "JWT and JOSE for single sign-on",
    "jsonpatch": "JSON patches for langchain-core",
    "jsonpointer": "JSON pointers for jsonpatch",
    "jsonschema-specifications": "the JSON schema vocabulary definitions for jsonschema",
    "langchain-protocol": (
        "the message protocol types between langchain packages; its installed sources "
        "import no client and no socket"
    ),
    "langgraph": (
        "runs the DevOps agent's graphs in this process; its httpx and requests imports "
        "only classify errors the libraries above raise (langgraph/_internal/_retry.py)"
    ),
    "langgraph-checkpoint": "graph checkpoint stores, local",
    "langgraph-prebuilt": "ready-made graph pieces, local",
    "license-expression": "license expression parsing for cyclonedx-python-lib",

    "mako": "templates for alembic",
    "markdown-it-py": "Markdown for rich",
    "markupsafe": "HTML escaping for mako",
    "mcp-types": "type definitions for mcp",
    "mdurl": "Markdown link parsing for markdown-it-py",
    "msgpack": "binary serialization for cachecontrol and redis",
    "multidict": "header maps for aiohttp",
    "opentelemetry-api": (
        "the tracing API surface mcp annotates with; no exporter of its own is locked"
    ),
    "orjson": "JSON serialization for the control plane",
    "ormsgpack": "MessagePack serialization for langgraph-checkpoint",
    "packageurl-python": "package URLs for cyclonedx-python-lib",
    "packaging": "version and requirement parsing",
    "pip-api": (
        "reads the installed environment for pip-audit; its urllib.request import "
        "converts local paths (pip_api/_parse_requirements.py)"
    ),
    "pip-requirements-parser": "parses requirement lines for pip-audit",
    "platformdirs": "platform directories for filelock",
    "pluggy": "pytest's hook system",
    "propcache": "property caching for yarl",
    "protobuf": "message serialization for the management contract",
    "pwdlib": "password hashing",
    "py-serializable": "serialization helpers for cyclonedx-python-lib",
    "pycparser": "C parsing for cffi",
    "pydantic": "models",
    "pydantic-core": "pydantic's Rust core",
    "pydantic-settings": (
        "settings from environment and files; its AWS Secrets Manager source would need "
        "boto3, which is not locked, and no deployment reads settings from it "
        "(pydantic_settings/sources/providers/aws.py)"
    ),
    "pygments": (
        "syntax highlighting; its urlopen calls sit in the maintenance script that "
        "generated the lexer tables (pygments/lexers/_lua_builtins.py)"
    ),
    "pyjwt": "JWT handling for mcp",
    "pyparsing": "packaging parsing for pip-audit",
    "pytest": "the test runner",
    "pytest-asyncio": "the async test loop",
    "pytest-cov": "coverage for pytest",
    "python-dateutil": "date parsing",
    "python-dotenv": "environment files",
    "python-multipart": "form parsing for fastapi",
    "pywin32": "Windows APIs for mcp on win32; the platform marker keeps it out of this venv",
    "pyyaml": "YAML for the deploy profiles and the catalogs",
    "referencing": "JSON schema registries for jsonschema",
    "regex": "regular expressions for tiktoken and the log search",
    "requests-toolbelt": (
        "adapters around requests for langsmith; the connections are requests' and "
        "urllib3's"
    ),
    "rfc3986-validator": "URI validation",
    "rich": "terminal output for pip-audit and pyright",
    "rpds-py": "persistent data structures for referencing",
    "ruff": "the linter, a local tool",
    "six": "compatibility helpers for python-dateutil",
    "sniffio": "async library detection for anyio",
    "sortedcontainers": "sorted containers for cyclonedx-python-lib",
    "sqlalchemy": (
        "the SQL toolkit; the connections belong to the driver (asyncpg here), and its "
        "ssl imports sit in dialects the control plane does not use"
    ),
    "sse-starlette": "the SSE-shaped responses of the MCP endpoint's own transport",
    "starlette": "serves under fastapi; its httpx and httpx2 imports are the local test client",
    "tenacity": "retrying for langchain-core",
    "tomli": "TOML reading for pip-audit",
    "tomli-w": "TOML writing",
    "truststore": (
        "injects the operating system's trust store into the ssl module, the backstop "
        "every package above leans on; it makes no connection of its own"
    ),
    "typing-extensions": "typing backports",
    "typing-inspection": "typing inspection for pydantic",
    "uuid-utils": "UUID helpers for langchain-core and langsmith",
    "uuid6": "the UUIDs the control plane's records use",
    "uvicorn": "serves the control plane's HTTP and WebSocket; no outbound connection",
    "uvloop": (
        "the event loop implementation; transports run on it, and the connections and "
        "their trust belong to the client libraries"
    ),
    "watchfiles": "file watching for uvicorn's development reload",
    "wrapt": "proxying for aiobotocore's event monitors",
    "wsproto": (
        "the WebSocket protocol for simple-websocket; the sockets are handed to it"
    ),
    "xxhash": "hashing for cachecontrol",
    "yarl": "URLs for aiohttp",
    "zstandard": "compression for langsmith",
}


def _locked_packages() -> set[str]:
    """Every package name ``uv.lock`` holds, the names ``uv sync --frozen`` installs."""
    with LOCK_FILE.open("rb") as lock_file:
        lock = tomllib.load(lock_file)
    return {package["name"] for package in lock["package"]}


def test_every_package_in_uv_lock_is_classified_for_outbound_tls() -> None:
    unclassified = sorted(
        _locked_packages()
        - OUTBOUND_TLS_PACKAGES.keys()
        - PACKAGES_WITHOUT_OUTBOUND_TLS.keys()
    )
    assert not unclassified, (
        f"uv.lock holds packages neither outbound-trust list names: {unclassified}. Read "
        "the installed package's source in .venv/lib/python3.12/site-packages: a package "
        "that can open an outbound TLS connection must say here how it finds the roots "
        "to verify against (SSL_CERT_FILE, REQUESTS_CA_BUNDLE, AWS_CA_BUNDLE, "
        "GRPC_DEFAULT_SSL_ROOTS_FILE_PATH or truststore's system store, the merged "
        "shared bundle every control-plane image's ENV names), and a "
        "package that cannot must say why it was reviewed as opening none. A connection "
        "no variable covers is the defect this guard exists to catch (issue #350)."
    )


def test_the_outbound_tls_lists_name_only_packages_uv_lock_holds() -> None:
    stale = sorted(
        (OUTBOUND_TLS_PACKAGES.keys() | PACKAGES_WITHOUT_OUTBOUND_TLS.keys())
        - _locked_packages()
    )
    assert not stale, (
        f"the outbound-trust lists name packages uv.lock no longer holds: {stale}; "
        "remove their entries, so both lists stay the lock's own"
    )


def test_no_package_is_classified_on_both_outbound_tls_lists() -> None:
    twice = sorted(OUTBOUND_TLS_PACKAGES.keys() & PACKAGES_WITHOUT_OUTBOUND_TLS.keys())
    assert not twice, (
        f"packages sit on both outbound-trust lists, so one of the two classifications "
        f"is wrong: {twice}"
    )


#: The six variables every control-plane image sets in its ENV at the shared bundle.
#: The second guard hands the same six to a child process, so what it proves is what
#: a container reads; the third guard holds the Dockerfiles to this list.
TRUST_BUNDLE_VARIABLES = (
    "SSL_CERT_FILE",
    "REQUESTS_CA_BUNDLE",
    "AWS_CA_BUNDLE",
    "GRPC_DEFAULT_SSL_ROOTS_FILE_PATH",
    "GIT_SSL_CAINFO",
    "CURL_CA_BUNDLE",
)

#: Every HTTP library the backend's venv can import. The probe makes one GET through
#: each; a library added to the venv joins this list and the probe, which is the whole
#: point of the guard.
PROBED_HTTP_LIBRARIES: tuple[str, ...] = (
    "httpx",
    "httpx2",
    "aiohttp",
    "requests",
    "urllib3",
    "urllib.request",
    "botocore",
)

#: The one answer every client gets: an S3 listing, the XML botocore's own parser
#: accepts, so one body serves every library, botocore included.
_S3_LIST_BUCKETS_ANSWER = (
    '<?xml version="1.0" encoding="UTF-8"?>'
    '<ListAllMyBucketsResult xmlns="http://s3.amazonaws.com/doc/2006-03-01/">'
    "<Owner><ID>___probe___</ID><DisplayName>___probe___</DisplayName></Owner>"
    "<Buckets></Buckets>"
    "</ListAllMyBucketsResult>"
)

#: One GET through every HTTP library, run in a child process: the environment is the
#: only thing that tells each library where its roots are, exactly as a control-plane
#: image's ENV hands the shared bundle to every process of the container. The probe
#: reports, per library, the answer or the whole exception chain with every class and
#: message, so a failure in the test names its own reason; it classifies nothing and
#: swallows nothing. Run as ``python -c <this code> <the server's address>``.
_ONE_GET_THROUGH_EACH_LIBRARY = r'''
import asyncio
import json
import sys
import urllib.request

# control_plane first: importing it injects truststore into the ssl module
# (control_plane/__init__.py), before any library below builds a context, as in
# every control-plane process. The assert proves the probe tests the injected
# process, not a plain one.
import ssl

import control_plane  # noqa: F401 -- imported for what importing it does
import truststore

assert ssl.SSLContext is truststore.SSLContext, "importing control_plane did not inject truststore"

address = sys.argv[1]
attempts = {}


def one_get(name, get):
    try:
        attempts[name] = {"outcome": "ok", "answer": get()}
    except BaseException as exc:  # every library raises its own family; keep them all
        chain, seen, current = [], set(), exc
        while current is not None and id(current) not in seen:
            seen.add(id(current))
            chain.append(
                f"{type(current).__module__}.{type(current).__name__}: "
                f"{current} {current.args!r}"
            )
            current = current.__cause__ if current.__cause__ is not None else current.__context__
        attempts[name] = {"outcome": "error", "chain": chain}


def through_httpx():
    import httpx

    async def call():
        async with httpx.AsyncClient(timeout=10) as client:
            return str((await client.get(address)).status_code)

    return asyncio.run(call())


def through_httpx2():
    import httpx2

    async def call():
        async with httpx2.AsyncClient(timeout=10) as client:
            return str((await client.get(address)).status_code)

    return asyncio.run(call())


def through_aiohttp():
    import aiohttp

    async def call():
        async with aiohttp.ClientSession(timeout=aiohttp.ClientTimeout(total=10)) as session:
            async with session.get(address) as answer:
                return str(answer.status)

    return asyncio.run(call())


def through_requests():
    import requests

    return str(requests.get(address, timeout=10).status_code)


def through_urllib3():
    import urllib3

    with urllib3.PoolManager(timeout=urllib3.Timeout(total=10)) as pool:
        return str(pool.request("GET", address).status)


def through_urllib_request():
    with urllib.request.urlopen(address, timeout=10) as answer:
        return str(answer.status)


def through_botocore():
    # One AWS-shaped call that reaches no AWS address: the endpoint is the test's own
    # server, the signing keys are the test's, and the answer is the S3 listing the
    # server hands every client. The certificate authority bundle botocore verifies
    # against is the one AWS_CA_BUNDLE names.
    import botocore.config
    import botocore.session

    session = botocore.session.get_session()
    client = session.create_client(
        "s3",
        region_name="us-east-1",
        endpoint_url=address,
        config=botocore.config.Config(
            connect_timeout=10, read_timeout=10, retries={"max_attempts": 0}
        ),
    )
    try:
        listing = client.list_buckets()
        return f"200, list_buckets answered {sorted(listing)}"
    finally:
        client.close()


for name, get in [
    ("httpx", through_httpx),
    ("httpx2", through_httpx2),
    ("aiohttp", through_aiohttp),
    ("requests", through_requests),
    ("urllib3", through_urllib3),
    ("urllib.request", through_urllib_request),
    ("botocore", through_botocore),
]:
    one_get(name, get)

print(json.dumps(attempts))
'''


class LibrarySuccess(TypedDict):
    """What one library answered when the GET went through: the answer, which names the
    HTTP status it reached."""

    outcome: Literal["ok"]
    answer: str


class LibraryRefusal(TypedDict):
    """What one library answered when the GET failed: every exception in the chain with
    its class and message, so the assertion that failed names the reason."""

    outcome: Literal["error"]
    chain: list[str]


#: What one library answered, as the child process reports it, discriminated by
#: ``outcome``.
LibraryAttempt = LibrarySuccess | LibraryRefusal


def _merged_bundles(
    scratch: Path, authority: OperatorCertificateAuthority
) -> tuple[Path, Path]:
    """(the merged bundle with the operator's authority in it, the same bundle without
    it): the public roots plus the authority's certificates, the shape the bundle writer
    publishes at every start, where the operator's authorities are added to the
    public roots and never given instead of them. certifi's bundle stands in for the
    image's public roots."""
    public_roots = Path(certifi.where()).read_text(encoding="ascii")
    with_the_authority = scratch / "merged-bundle-with-the-authority.pem"
    with_the_authority.write_text(
        public_roots + authority.intermediate_pem() + authority.root_pem, encoding="ascii"
    )
    without_the_authority = scratch / "merged-bundle-without-the-authority.pem"
    without_the_authority.write_text(public_roots, encoding="ascii")
    return with_the_authority, without_the_authority


@contextmanager
def _local_https_server(
    scratch: Path, authority: OperatorCertificateAuthority
) -> Iterator[str]:
    """One HTTPS server whose certificate chains to ``authority``, listening on an
    ephemeral port of the loopback interface; the address, stopped with the block."""
    _, chain, key = authority.server_certificate(["127.0.0.1"])
    certificate_file = scratch / "server-certificate.pem"
    key_file = scratch / "server-key.pem"
    certificate_file.write_text(chain, encoding="ascii")
    key_file.write_text(key, encoding="ascii")

    class Handler(http.server.BaseHTTPRequestHandler):
        def do_GET(self) -> None:  # noqa: N802 -- the base class's name
            body = _S3_LIST_BUCKETS_ANSWER.encode()
            self.send_response(200)
            self.send_header("content-type", "application/xml")
            self.send_header("content-length", str(len(body)))
            self.end_headers()
            self.wfile.write(body)

        def log_message(self, format: str, *args: object) -> None:  # noqa: A002
            return

    context = ssl.SSLContext(ssl.PROTOCOL_TLS_SERVER)
    context.load_cert_chain(certificate_file, key_file)
    server = TLSThreadingHTTPServer(("127.0.0.1", 0), Handler, context)
    thread = threading.Thread(target=server.serve_forever, daemon=True)
    thread.start()
    try:
        yield f"https://127.0.0.1:{server.server_address[1]}"
    finally:
        server.shutdown()
        server.server_close()
        thread.join()


def _one_get_through_each_library(
    address: str, bundle: Path, scratch: Path
) -> dict[str, LibraryAttempt]:
    """A child process with the six trust variables at ``bundle``, making one GET
    through every HTTP library; each library's answer, or the reason the child itself
    could not run."""
    environment = dict(os.environ)
    # A container's environment, not the test runner's: no inherited proxy, no
    # inherited trust variables, no AWS configuration of the machine that runs the
    # tests. The six variables come back set at the bundle, as the image sets
    # them, and botocore gets signing keys of the test's own; the server ignores them.
    for name in (
        *TRUST_BUNDLE_VARIABLES,
        "SSL_CERT_DIR",
        "HTTP_PROXY",
        "HTTPS_PROXY",
        "ALL_PROXY",
        "NO_PROXY",
        "http_proxy",
        "https_proxy",
        "all_proxy",
        "no_proxy",
        "AWS_ACCESS_KEY_ID",
        "AWS_SECRET_ACCESS_KEY",
        "AWS_CONFIG_FILE",
        "AWS_SHARED_CREDENTIALS_FILE",
        "AWS_PROFILE",
    ):
        environment.pop(name, None)
    for name in TRUST_BUNDLE_VARIABLES:
        environment[name] = str(bundle)
    environment["AWS_ACCESS_KEY_ID"] = "___probe___"
    environment["AWS_SECRET_ACCESS_KEY"] = "___probe___"
    environment["AWS_CONFIG_FILE"] = str(scratch / "aws-config")
    environment["AWS_SHARED_CREDENTIALS_FILE"] = str(scratch / "aws-credentials")
    (scratch / "aws-config").write_text("", encoding="ascii")
    (scratch / "aws-credentials").write_text("", encoding="ascii")

    answer = subprocess.run(
        [sys.executable, "-c", _ONE_GET_THROUGH_EACH_LIBRARY, address],
        capture_output=True,
        text=True,
        cwd=str(LOCK_FILE.parent),
        env=environment,
        check=False,
    )
    assert answer.returncode == 0, (
        f"the probe process itself failed, before any library answered, with exit "
        f"{answer.returncode}:\n{answer.stderr}"
    )
    return json.loads(answer.stdout)


def test_every_http_library_trusts_the_merged_bundle_and_refuses_without_the_authority(
    tmp_path: Path,
) -> None:
    """One GET through every HTTP library the backend's venv can import, twice: with the
    operator's certificate authority in the merged bundle every container starts with,
    and with a bundle that lacks it. The first proves each library finds its roots
    through the entrypoint's variables; the second proves the refusal is a certificate
    error, which is what tells the operator to copy the authority's file into
    trusted-certificate-authorities/ and restart (issue #350)."""
    authority = OperatorCertificateAuthority()
    with_the_authority, without_the_authority = _merged_bundles(tmp_path, authority)
    with _local_https_server(tmp_path, authority) as address:
        trusted = _one_get_through_each_library(address, with_the_authority, tmp_path)
        refused = _one_get_through_each_library(address, without_the_authority, tmp_path)

    assert set(trusted) == set(PROBED_HTTP_LIBRARIES), (
        f"the probe answered through {sorted(trusted)}, expected exactly these "
        f"libraries: {PROBED_HTTP_LIBRARIES}"
    )
    for name, attempt in trusted.items():
        assert attempt["outcome"] == "ok", (
            f"{name} did not trust the server whose certificate authority the merged "
            f"bundle holds; the entrypoint's six variables are how a container hands "
            f"the bundle to each library, so this is a gap in that chain: {attempt}"
        )
        assert attempt["answer"].startswith("200"), (
            f"{name} reached the server but not with a plain successful answer: {attempt}"
        )

    assert set(refused) == set(PROBED_HTTP_LIBRARIES), (
        f"the probe answered through {sorted(refused)}, expected exactly these "
        f"libraries: {PROBED_HTTP_LIBRARIES}"
    )
    for name, attempt in refused.items():
        assert attempt["outcome"] == "error", (
            f"{name} connected to the server although the bundle does not hold the "
            f"authority: {attempt}"
        )
        chain = " ".join(attempt["chain"])
        assert "CERTIFICATE_VERIFY_FAILED" in chain, (
            f"{name} refused the connection for a reason that is not a certificate "
            f"error; a bundle without the authority must make the library refuse with "
            f"one, or the first half of this test proves nothing: {chain}"
        )


#: Where the images' ENV points the six variables: the bundle the writer publishes on
#: the trusted-certificate-authorities-bundle volume.
SHARED_BUNDLE_FILE = (
    "/var/lib/onprem-ai/trusted-certificate-authorities-bundle/ca-bundle.pem"
)


@pytest.mark.parametrize(
    "dockerfile",
    [
        "backend/Dockerfile",
        "backend/Dockerfile.dev",
        "api-gateway/Dockerfile",
        "update-sidecar/Dockerfile",
    ],
)
def test_every_control_plane_image_sets_the_six_variables_at_the_shared_bundle(
    dockerfile: str,
) -> None:
    """The image, not an entrypoint, sets the trust: so the service command, a
    ``docker compose exec`` and a ``docker compose run`` all read the same bundle,
    and no image starts its command through a script."""
    text = (Path(__file__).resolve().parents[3] / dockerfile).read_text(encoding="utf-8")
    for name in TRUST_BUNDLE_VARIABLES:
        assert f"{name}={SHARED_BUNDLE_FILE}" in text, (
            f"{dockerfile} does not set {name} at {SHARED_BUNDLE_FILE}"
        )
    assert "ENTRYPOINT" not in text, f"{dockerfile} wraps its command in an entrypoint"
