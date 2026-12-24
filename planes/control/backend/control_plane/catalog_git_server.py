"""git over HTTPS for catalogs: the control plane in front of the catalog git server.

Every catalog is a git repository on the catalog git server (walgit, the
``catalog-git`` service), which nobody reaches directly. A person works with a catalog
the way they work with any git repository, through the control plane's address:

    git clone https://<control plane>:3443/git/catalogs/<model catalog id>.git
    git push  https://<control plane>:3443/git/catalogs/<model catalog id>.git main

git asks for a username and a password; the password is a control plane API key, the
username anything. Cloning and fetching need ``model-catalog:read``; pushing needs
``model-catalog:write``, a privileged permission (``control_plane.permissions``). The
control plane checks both, then forwards the request, streamed both ways, with its own
token for the catalog git server, and names the person in ``X-Walgit-Principal``, so
the catalog git server's history says who pushed.

Every catalog follows the git repository it was added with, so a push to a catalog is
refused, naming the fork; a clone of a catalog the control plane has is forwarded, and
any other id is refused before the catalog git server sees it.

Smart HTTP, exactly: ``GET .../info/refs?service=git-upload-pack|git-receive-pack``,
``POST .../git-upload-pack`` and ``POST .../git-receive-pack``. A push is the
receive-pack service, by the query parameter or the path, and nothing else.
"""

import base64
import re
from collections.abc import AsyncIterator

import httpx
from fastapi import APIRouter, Depends, HTTPException, Request, status
from fastapi.responses import StreamingResponse
from sqlalchemy.ext.asyncio import AsyncSession

from control_plane.auth import User, git_http_user
from control_plane.config import settings
from control_plane.database import end_transaction_before_waiting, get_session
from control_plane.catalog_git import catalog_git_token
from control_plane.catalog_repositories import catalog_git_transport
from control_plane.log_expectations import log_expected_exception
from control_plane.catalog_sources import UPSTREAM_PUSH_REFUSED_REASON
from control_plane.models import ModelCatalogRow
from control_plane.outbound_http import internal_service_http_client
from control_plane.permissions import Permission

router = APIRouter(prefix="/git", tags=["model-catalog"])


#: A catalog's repository in the URL: its model catalog id, a UUID.
_REPOSITORY_PATH = re.compile(
    r"^catalogs/(?P<model_catalog_id>[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12})\.git/"
    r"(?P<rest>info/refs|git-upload-pack|git-receive-pack)$"
)

#: The request headers a git client sends that the catalog git server needs; nothing
#: else is forwarded (never the person's Authorization).
_FORWARDED_REQUEST_HEADERS = (
    "content-type",
    "content-encoding",
    "accept",
    "accept-encoding",
    "git-protocol",
    "user-agent",
)
_FORWARDED_RESPONSE_HEADERS = (
    "content-type",
    "content-encoding",
    "cache-control",
    "expires",
    "pragma",
)


def is_push(rest: str, service: str | None) -> bool:
    """Whether a smart HTTP request writes: the receive-pack service, nothing else."""
    return rest == "git-receive-pack" or (rest == "info/refs" and service == "git-receive-pack")


def _not_found(path: str) -> HTTPException:
    return HTTPException(
        status_code=status.HTTP_404_NOT_FOUND,
        detail=(
            f"{path} is not a catalog's git address: a catalog's address is "
            "/git/catalogs/<model catalog id>.git, ending in /info/refs, /git-upload-pack "
            "or /git-receive-pack as git adds them."
        ),
    )


async def _require_git_permission(
    request: Request, session: AsyncSession = Depends(get_session)
) -> User:
    """The person behind a git request, with the permission its service needs."""
    path = request.path_params["path"]
    match = _REPOSITORY_PATH.match(path)
    if match is None:
        raise _not_found(f"/git/{path}")
    required = (
        Permission.MODEL_CATALOG_WRITE
        if is_push(match["rest"], request.query_params.get("service"))
        else Permission.MODEL_CATALOG_READ
    )
    user = await git_http_user(request, session, required)
    # Only a catalog the control plane has gets a repository: a push to any other id
    # would create one that no catalog reads.
    model_catalog_id = match["model_catalog_id"]
    catalog = await session.get(ModelCatalogRow, model_catalog_id)
    if catalog is None:
        raise HTTPException(
            status_code=status.HTTP_404_NOT_FOUND,
            detail=(
                f"No catalog has the id {model_catalog_id!r}. The Catalogs page lists every "
                "catalog with its id; add the catalog there first."
            ),
        )
    if required is Permission.MODEL_CATALOG_WRITE and catalog.source_location is not None:
        # A catalog that follows an upstream takes its commits from there.
        raise HTTPException(status_code=status.HTTP_403_FORBIDDEN, detail=UPSTREAM_PUSH_REFUSED_REASON)
    # A clone or a push can take as long as its transfer, and reads nothing more here.
    await end_transaction_before_waiting(session)
    return user


_require_git_permission.required_permission = Permission.MODEL_CATALOG_READ  # type: ignore[attr-defined]


# Like the MCP endpoint, a protocol endpoint rather than a command: out of the OpenAPI
# document, so neither the MCP tools nor `onprem-ai-ctl api` list it. git is its client.
@router.api_route("/{path:path}", methods=["GET", "POST"], include_in_schema=False)
async def forward_git_request(
    path: str,
    request: Request,
    user: User = Depends(_require_git_permission),
) -> StreamingResponse:
    """Forward one smart HTTP git request to the catalog git server, streamed."""
    headers = {
        name: value
        for name in _FORWARDED_REQUEST_HEADERS
        if (value := request.headers.get(name)) is not None
    }
    headers["authorization"] = "Bearer " + catalog_git_token()
    headers["x-walgit-principal"] = user.username
    # The catalog git server is one of the control plane's own services: the
    # client never goes through the operator's proxy. The transport stays the
    # seam a test replaces (catalog_git_transport).
    client = await internal_service_http_client(
        base_url=settings.catalog_git_url,
        transport=catalog_git_transport(),
        timeout=httpx.Timeout(connect=10.0, read=3600.0, write=3600.0, pool=10.0),
    )
    upstream_request = client.build_request(
        request.method,
        "/" + path,
        params=request.query_params,
        headers=headers,
        content=request.stream() if request.method == "POST" else None,
    )
    try:
        upstream = await client.send(upstream_request, stream=True)
    except httpx.HTTPError as exc:
        await client.aclose()
        raise HTTPException(
            status_code=status.HTTP_502_BAD_GATEWAY,
            detail=(
                "The control plane's catalog git server does not answer "
                f"({type(exc).__name__}: {exc}). Check that the control plane's services "
                "all run (sudo onprem-ai-ctl status), then try again."
            ),
        ) from exc

    pushed = request.method == "POST" and path.endswith("/git-receive-pack")

    async def body() -> AsyncIterator[bytes]:
        try:
            async for chunk in upstream.aiter_raw():
                yield chunk
        finally:
            await upstream.aclose()
            await client.aclose()
            # A push is the catalog's next commit: import it, as a check for updates
            # does for a catalog that follows an upstream.
            if pushed and upstream.status_code == status.HTTP_200_OK:
                await _import_after_push(request, path)

    return StreamingResponse(
        body(),
        status_code=upstream.status_code,
        headers={
            name: value
            for name in _FORWARDED_RESPONSE_HEADERS
            if (value := upstream.headers.get(name)) is not None
        },
    )


async def _import_after_push(request: Request, path: str) -> None:
    """Start the import of the catalog a push just changed. A failure to start is
    logged with its reason; the catalog's status shows it at the next import."""
    from control_plane.catalog_import import start_model_catalog_fetch
    from control_plane.document_object_store import document_object_store_of

    match = _REPOSITORY_PATH.match(path)
    if match is None:
        return
    try:
        await start_model_catalog_fetch(match["model_catalog_id"], document_object_store_of(request))
    except Exception as exc:
        log_expected_exception(
            "The push to catalog %s was stored, but its import could not start (%s): %s; "
            "choose Update in the catalog's actions menu under Configuration -> Catalogs.",
            match["model_catalog_id"],
            type(exc).__name__,
            exc,
        )


def basic_credentials_password(header: str | None) -> str | None:
    """The password of an ``Authorization: Basic`` header (git sends the control plane
    API key there), or None when the header is absent or not Basic."""
    if header is None:
        return None
    scheme, _, encoded = header.partition(" ")
    if scheme.lower() != "basic" or not encoded.strip():
        return None
    try:
        decoded = base64.b64decode(encoded.strip(), validate=True).decode("utf-8")
    except (ValueError, UnicodeDecodeError):
        return None
    _, separator, password = decoded.partition(":")
    return password if separator and password else None
