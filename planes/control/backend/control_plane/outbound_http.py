"""The two builders of an outbound HTTP client, one per kind of destination.

``external_http_client()`` builds the client for a destination outside the
machine: an identity provider, a git server, a license server, a model storage,
an image registry. It verifies TLS with the system trust store
(``ssl.create_default_context``, which honors ``SSL_CERT_FILE``) plus every
certificate authority this process loaded at start from the machine's
/etc/onprem-ai/trusted-certificate-authorities/ folder, mounted read-only into
the control plane at ``TRUSTED_CERTIFICATE_AUTHORITIES_DIRECTORY``
(``control_plane.trusted_certificate_authorities``), and it takes the
operator's proxy from the environment (``HTTPS_PROXY``, ``NO_PROXY``, ...).

``internal_service_http_client()`` builds the client for the control plane's own
services in the deployment's compose file: victoria-metrics, vmalert,
vmalertmanager, api-gateway, update-sidecar, object-storage, garage, catalog-git,
another control-plane backend instance. That traffic never leaves the machine,
so the client ignores the proxy environment entirely (``trust_env=False``): an
operator's proxy cannot capture it, and no operator has to list the service
names in ``NO_PROXY``.

Both builders are ``async def``, the one execution model. Building the SSL
context loads the certificate authorities this process read from the folder
once, at start (``load_trusted_certificate_authorities_at_start``, called from
the lifespan before any client is built), into the context: blocking
cryptographic work, and blocking file I/O only in a process that has not
loaded the set yet, so ``external_http_client`` builds it through
``asyncio.to_thread``: no caller has to remember to, and no event loop waits
on it.

Every other ``httpx.AsyncClient`` option (``timeout``, ``base_url``,
``headers``, ``follow_redirects``, ``transport``, ...) is passed to the client
unchanged. ``verify`` and ``trust_env`` are not: each builder supplies them
itself, so no client's trust or proxy setting can differ from the control
plane's, and supplying one is a ``TypeError`` that says which setting the
builder owns and why.

``certificate_failure_layout`` holds the layout of the one connection failure an
operator fixes on the control plane's machine: a destination whose certificate
this control plane does not trust (issue #350, decision C7, the message half).
Every client ``external_http_client`` builds verifies TLS with the system trust
store plus the operator's certificate authorities loaded at start, so such a
destination is refused before the request is sent. The first line, the Cause
lines and the Fix steps it returns reach the operator through ``operator_message``
(control_plane.smoke_test_failures): a call site whose own message already says
what failed puts the Cause lines and the Fix steps under its own first line, with
the original error text kept as the last Cause line, and the single sign-on
connection test shows the whole layout as its next step. The Fix steps name the
folder on the control plane's machine and ``sudo onprem-ai-ctl restart``. A
connection refused for any other reason changes nothing.
"""

import asyncio
import ssl
from collections.abc import Iterator
from typing import Any, TypeAlias

import httpx
from pydantic import BaseModel, ConfigDict

from control_plane.trusted_certificate_authorities import OPERATOR_FOLDER, ssl_context

#: The client both builders return, as a name the rest of the control plane
#: imports: ruff's TID251 (the banned-api list in pyproject.toml, issue #350)
#: bans every reference to ``httpx.AsyncClient`` outside this module, a type
#: annotation included, so every other module annotates one of these clients
#: with this alias.
AsyncHttpClient: TypeAlias = httpx.AsyncClient

#: Why each builder owns each of the two ``httpx.AsyncClient`` options it refuses,
#: as the message a caller that supplies one receives. A caller that could pass
#: them could give one client a trust or proxy setting every other client does
#: not have.
_OWNED_OPTIONS: dict[str, dict[str, str]] = {
    "external_http_client": {
        "verify": (
            "it verifies with the system trust store plus every certificate "
            f"authority in {OPERATOR_FOLDER}"
        ),
        "trust_env": "it takes the operator's proxy from the environment",
    },
    "internal_service_http_client": {
        "verify": (
            "no client of the control plane's own services verifies differently "
            "from the rest"
        ),
        "trust_env": (
            "it never sends the control plane's own traffic through the "
            "operator's proxy"
        ),
    },
}


def _refuse_owned_options(builder: str, options: dict[str, Any]) -> None:
    """Refuse the two options the builder owns, with the setting, what the builder
    does instead, and the next step: remove the argument. A silent acceptance
    would let one client's trust or proxy setting differ from every other's."""
    for name, reason in _OWNED_OPTIONS[builder].items():
        if name in options:
            raise TypeError(f"{builder}() does not accept {name}=: {reason}. Remove the argument.")


async def external_http_client(**options: Any) -> AsyncHttpClient:
    """A client for a destination outside the machine: TLS verified with the
    system trust store plus trusted-certificate-authorities/, the operator's
    proxy taken from the environment. The module docstring says which builder to
    use when."""
    _refuse_owned_options("external_http_client", options)
    # Reading the trusted folder and loading the certificates into the SSL
    # context is blocking file and cryptographic work: off the event loop.
    context = await asyncio.to_thread(ssl_context)
    return httpx.AsyncClient(verify=context, trust_env=True, **options)


async def internal_service_http_client(**options: Any) -> AsyncHttpClient:
    """A client for one of the control plane's own services, never through the
    operator's proxy (``trust_env=False``). The module docstring says which
    builder to use when."""
    _refuse_owned_options("internal_service_http_client", options)
    return httpx.AsyncClient(trust_env=False, **options)


#: The folder's address on the control plane's machine, as the guide "Trusting your
#: own certificate authority" gives it to the operator: the path a certificate
#: failure's next step sends the operator to. The folder is the machine's, not the
#: install directory's, so it is the reader's own path.
OPERATOR_FOLDER_ON_THE_MACHINE = OPERATOR_FOLDER


class CertificateFailureText(BaseModel):
    """The layout parts of a certificate failure, as ``operator_message`` renders
    them (issue #350, decision C7): the first line, the Cause lines and the Fix
    steps. A call site whose own message already says what failed uses the Cause
    lines and the Fix steps under its own first line; the single sign-on
    connection test shows the whole layout as its next step."""

    model_config = ConfigDict(extra="forbid", frozen=True)

    #: The failure's first line: the destination and the certificate it presented.
    what: str
    #: The reason in keywords: the SSL reason in short, and when the fix applies.
    cause: list[str]
    #: The next step: the folder on the control plane's machine, and the restart
    #: that applies the file.
    fix: list[str]


def certificate_failure_layout(
    exc: BaseException, destination_description: str
) -> CertificateFailureText | None:
    """The layout of a connection failure whose cause is a certificate this
    control plane does not trust, or None when the failure is not one.

    Every client ``external_http_client`` builds verifies TLS with the system trust
    store plus the operator's certificate authorities loaded at start, so a
    destination whose certificate chains to none of them is refused before the
    request is sent: an expected error whose message names the destination and the
    next step (issue #350, decision C7). The HTTP libraries wrap that refusal --
    ``httpx.ConnectError``, ``httpx2.ConnectError``, a bare ``ssl.SSLError`` -- with
    the ``ssl.SSLCertVerificationError`` left in the exception's cause chain, so the
    whole chain is walked: the failure is a certificate failure exactly when the
    chain holds one, and a connection refused for any other reason returns None.

    ``destination_description`` names the destination in operator terms, as the
    first line's subject ("The license server", "The image registry nvcr.io"). The
    parts are the layout whole, ready for ``operator_message``; the caller that
    already states what failed keeps its own first line and puts these Cause lines
    under it, with the original error text as the last of them. Synchronous, like
    every helper here that holds no more than the exception in memory.
    """
    reason = _certificate_verification_reason(exc)
    if reason is None:
        return None
    return CertificateFailureText(
        what=(
            f"{destination_description} presents a certificate this control "
            "plane does not trust."
        ),
        cause=[
            f"the certificate did not verify ({reason})",
            (
                "a proxy inspects TLS on this network, or the server uses your "
                "own certificate authority"
            ),
        ],
        fix=[
            (
                "Copy that certificate authority's PEM file into "
                f"{OPERATOR_FOLDER_ON_THE_MACHINE} on the control plane's machine"
            ),
            "sudo onprem-ai-ctl restart",
        ],
    )


def _certificate_verification_reason(exc: BaseException) -> str | None:
    """The SSL reason of the certificate verification failure in ``exc``'s cause
    chain, in operator terms, or None when the chain holds no such failure. The
    whole SSL message stays in the caller's own reason; this is the reason in
    short, the one line an operator scans for."""
    for item in _exception_chain(exc):
        if isinstance(item, ssl.SSLCertVerificationError):
            reason = getattr(item, "verify_message", "")
            return reason if isinstance(reason, str) and reason else str(item)
        if isinstance(item, ssl.SSLError) and "CERTIFICATE_VERIFY_FAILED" in str(item):
            # The equivalent the standard library raises without the subclass some
            # paths go through: the reason the message names, with the bracketed
            # code kept, so nothing of the SSL message is invented here.
            return str(item)
    return None


def _exception_chain(exc: BaseException) -> Iterator[BaseException]:
    """Every exception in ``exc``'s cause chain: the exception itself, then each
    ``__cause__`` or ``__context__`` below it, once each. The HTTP libraries chain
    the SSL error either way -- httpcore and httpcore2 leave it as the
    ``httpcore.ConnectError``'s ``__context__`` -- so both links are followed, and a
    chain that loops yields each exception once."""
    seen: set[int] = set()
    current: BaseException | None = exc
    while current is not None and id(current) not in seen:
        seen.add(id(current))
        yield current
        current = current.__cause__ or current.__context__
