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

A catalog that follows an upstream takes its commits from there, so a push to it is
refused, naming the fork; a clone of a catalog the control plane has is forwarded, and
any other id is refused before the catalog git server sees it.

A draft has no repository of its own: it is the branch ``drafts/<draft name>`` of its
catalog's repository, cloned and pushed there:

    git clone --branch drafts/<draft name> https://<control plane>:3443/git/catalogs/<model catalog id>.git
    git push origin drafts/<draft name>

Every push is imported, and git prints the outcome. The control plane reads the refs a
push names before it forwards anything, and takes only what it imports: the catalog's
own branch and the branches of its drafts. Any other ref (a branch no draft has, a tag,
a deleted branch) is refused in git's own answer, with the reason and the next step,
and nothing is stored. After the catalog git server took the commits, the control
plane imports each changed catalog or draft, as a commit over the file routes is
imported, and adds the outcome to git's output.

Smart HTTP, exactly: ``GET .../info/refs?service=git-upload-pack|git-receive-pack``,
``POST .../git-upload-pack`` and ``POST .../git-receive-pack``. A push is the
receive-pack service, by the query parameter or the path, and nothing else.
"""

import base64
import re
import zlib
from collections.abc import AsyncIterator

import httpx
from fastapi import APIRouter, Depends, HTTPException, Request, status
from fastapi.responses import Response, StreamingResponse
from pydantic import BaseModel, ConfigDict
from sqlalchemy import select
from sqlalchemy.ext.asyncio import AsyncSession

from control_plane.auth import User, git_http_user
from control_plane.config import settings
from control_plane.database import get_session, session_factory
from control_plane.catalog_git import catalog_git_token
from control_plane.catalog_repositories import catalog_git_transport, imported_branch
from control_plane.log_expectations import log_expected_exception
from control_plane.catalog_sources import UPSTREAM_PUSH_REFUSED_REASON
from control_plane.models import ModelCatalogRevisionRow, ModelCatalogRow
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
    if catalog.draft_of_model_catalog_id is not None:
        # A draft is a branch of its catalog's repository; the catalog git server holds
        # no repository under the draft's id, and a push to it would make a stray one.
        raise HTTPException(
            status_code=status.HTTP_404_NOT_FOUND,
            detail=(
                f"{model_catalog_id} is a draft, and a draft has no repository of its own. "
                f"Cause: it is the branch {catalog.git_ref!r} of its catalog's repository. "
                f"Fix: clone and push /git/catalogs/{catalog.draft_of_model_catalog_id}.git "
                f"with the branch {catalog.git_ref!r}; GET "
                "/api/v1/model-catalog/catalogs/git-access answers the address and the "
                "clone command for the draft's id."
            ),
        )
    if required is Permission.MODEL_CATALOG_WRITE and catalog.source_location is not None:
        # A catalog that follows an upstream takes its commits from there.
        raise HTTPException(status_code=status.HTTP_403_FORBIDDEN, detail=UPSTREAM_PUSH_REFUSED_REASON)
    return user


_require_git_permission.required_permission = Permission.MODEL_CATALOG_READ  # type: ignore[attr-defined]


#: How long a push waits for the import of what it pushed before git is told that the
#: import is still running: the wait of the file routes (FETCH_UPDATES_WAIT_SECONDS),
#: far below the edge proxy's read timeout for /git/.
PUSH_IMPORT_WAIT_SECONDS = 240.0

#: The most bytes of a push's ref commands the control plane reads before it decides:
#: a command is about 100 bytes, so this is thousands of refs.
_MAX_PUSH_COMMAND_BYTES = 1 << 20

_FLUSH = b"0000"
_RECEIVE_PACK_RESULT = "application/x-git-receive-pack-result"
_PUSH_COMMAND = re.compile(
    r"^(?P<old>[0-9a-f]{40}|[0-9a-f]{64}) (?P<new>[0-9a-f]{40}|[0-9a-f]{64}) (?P<ref>\S+)$"
)
#: Who speaks in git's output ("remote: ..."): the product, never a component's name.
_SPEAKER = "OnPrem AI control plane"
_CATALOGS_PAGE = "Configuration -> Catalogs"
#: The dash the catalog git server writes in its lines (U+2014), built here so that no
#: string of the control plane holds one: operator text never does.
_LONG_DASH = chr(0x2014)


class _PushedRef(BaseModel):
    """One ref a push changes: a line of the receive-pack request's command section."""

    model_config = ConfigDict(extra="forbid", frozen=True)

    ref: str
    new_commit: str

    @property
    def deletes(self) -> bool:
        return set(self.new_commit) == {"0"}


class _PushCommands(BaseModel):
    """What a push asks for, read from the head of its request, and the bytes read."""

    model_config = ConfigDict(extra="forbid", frozen=True)

    refs: tuple[_PushedRef, ...]
    capabilities: frozenset[str]
    #: The request's bytes up to and including the flush that ends the commands.
    head: bytes


class _ImportTarget(BaseModel):
    """A pushed ref the control plane imports: the catalog or draft it is the branch of."""

    model_config = ConfigDict(extra="forbid", frozen=True)

    ref: str
    new_commit: str
    model_catalog_id: str
    #: The catalog or draft in a person's words, for git's output.
    label: str


def _pkt_line(data: bytes) -> bytes:
    return f"{len(data) + 4:04x}".encode("ascii") + data


class _PktLineReader:
    """git's pkt-line framing, read incrementally: ``feed`` answers each complete
    packet's payload, None for a flush. A length that is no pkt-line raises ValueError.
    With ``stop_at_flush``, nothing after the first flush is read: what follows a push's
    commands is its pack, which is no pkt-line."""

    def __init__(self, *, stop_at_flush: bool = False) -> None:
        self.buffer = bytearray()
        self._stop_at_flush = stop_at_flush

    def feed(self, chunk: bytes) -> list[bytes | None]:
        self.buffer += chunk
        packets: list[bytes | None] = []
        while len(self.buffer) >= 4:
            try:
                length = int(bytes(self.buffer[:4]).decode("ascii"), 16)
            except (ValueError, UnicodeDecodeError) as error:
                raise ValueError(f"{bytes(self.buffer[:4])!r} is no pkt-line length") from error
            if length == 0:
                del self.buffer[:4]
                packets.append(None)
                if self._stop_at_flush:
                    break
                continue
            if length < 4:
                raise ValueError(f"the pkt-line length {length} is not one a push or its answer holds")
            if len(self.buffer) < length:
                break
            packets.append(bytes(self.buffer[4:length]))
            del self.buffer[:length]
        return packets


def _not_a_push(reason: str) -> HTTPException:
    return HTTPException(
        status_code=status.HTTP_400_BAD_REQUEST,
        detail=(
            f"The control plane cannot read this push, so nothing was stored. Cause: {reason}. "
            "Fix: push with git (git push <the catalog's git address> <branch>); the "
            "address is on the catalog's page and in GET "
            "/api/v1/model-catalog/catalogs/git-access."
        ),
    )


async def _gunzipped(stream: AsyncIterator[bytes]) -> AsyncIterator[bytes]:
    """A gzip request body, as its bytes: git may compress what it posts."""
    decompressor = zlib.decompressobj(16 + zlib.MAX_WBITS)
    async for chunk in stream:
        data = decompressor.decompress(chunk)
        if data:
            yield data
    tail = decompressor.flush()
    if tail:
        yield tail


async def _read_push_commands(stream: AsyncIterator[bytes]) -> _PushCommands:
    """Read a push's command section from the head of its request: the refs it changes
    and what the git client can read in the answer. Reads up to the flush that ends the
    commands and at most one chunk past it, which ``head`` keeps; the pack that follows
    stays in ``stream``. A request that holds no commands (git's probe before a large
    push, an empty body) has no refs."""
    reader = _PktLineReader(stop_at_flush=True)
    refs: list[_PushedRef] = []
    capabilities: frozenset[str] = frozenset()
    head = bytearray()
    first = True
    async for chunk in stream:
        head += chunk
        try:
            packets = reader.feed(chunk)
        except ValueError as error:
            raise _not_a_push(f"its request does not start with git's ref commands ({error})") from error
        for packet in packets:
            if packet is None:
                # Whatever followed the flush in this chunk (push options, the pack)
                # is in ``head`` and is forwarded with it.
                return _PushCommands(refs=tuple(refs), capabilities=capabilities, head=bytes(head))
            line = packet.rstrip(b"\n")
            if first:
                line, _, advertised = line.partition(b"\0")
                capabilities = frozenset(advertised.decode("utf-8", errors="replace").split())
                first = False
            text = line.decode("utf-8", errors="replace")
            if text.startswith("shallow "):
                continue
            command = _PUSH_COMMAND.match(text)
            if command is None:
                raise _not_a_push(f"the control plane does not know the command {text[:200]!r}")
            refs.append(_PushedRef(ref=command["ref"], new_commit=command["new"]))
        if len(head) > _MAX_PUSH_COMMAND_BYTES:
            raise _not_a_push(
                f"it names more refs than fit in {_MAX_PUSH_COMMAND_BYTES} bytes; push fewer branches at once"
            )
    if reader.buffer:
        raise _not_a_push("its request ends in the middle of a ref command")
    return _PushCommands(refs=tuple(refs), capabilities=capabilities, head=bytes(head))


def _catalog_label(catalog: ModelCatalogRow) -> str:
    return f"catalog {catalog.name or catalog.model_catalog_id}"


async def _sort_pushed_refs(
    session: AsyncSession, catalog: ModelCatalogRow, commands: _PushCommands
) -> tuple[list[_ImportTarget], dict[str, tuple[str, str]]]:
    """Each pushed ref as the catalog or draft whose branch it is, or as refused:
    ``ref -> (git's one-line reason, what to do)``. Only a branch the control plane
    imports is taken, so nothing pushed is ever stored and not imported."""
    drafts = {
        f"refs/heads/{draft.git_ref}": draft
        for draft in (
            await session.scalars(
                select(ModelCatalogRow).where(
                    ModelCatalogRow.draft_of_model_catalog_id == catalog.model_catalog_id
                )
            )
        ).all()
    }
    own_branch = imported_branch(catalog)
    own_ref = f"refs/heads/{own_branch}"
    label = _catalog_label(catalog)
    targets: list[_ImportTarget] = []
    refused: dict[str, tuple[str, str]] = {}
    for pushed in commands.refs:
        draft = drafts.get(pushed.ref)
        if pushed.ref == own_ref and pushed.deletes:
            refused[pushed.ref] = (
                "the catalog's branch cannot be deleted",
                f"Remove the catalog on its page under {_CATALOGS_PAGE} "
                "(API: POST /api/v1/model-catalog/catalogs/remove).",
            )
        elif pushed.ref == own_ref:
            targets.append(
                _ImportTarget(
                    ref=pushed.ref,
                    new_commit=pushed.new_commit,
                    model_catalog_id=catalog.model_catalog_id,
                    label=label,
                )
            )
        elif draft is not None and pushed.deletes:
            refused[pushed.ref] = (
                "a draft's branch is deleted by discarding the draft",
                f"Choose Discard for the draft on the catalog's page under {_CATALOGS_PAGE} "
                "(API: POST /api/v1/model-catalog/catalogs/drafts/discard).",
            )
        elif draft is not None:
            targets.append(
                _ImportTarget(
                    ref=pushed.ref,
                    new_commit=pushed.new_commit,
                    model_catalog_id=draft.model_catalog_id,
                    label=f"draft {draft.git_ref.removeprefix('drafts/')!r} of {label}",
                )
            )
        elif pushed.ref.startswith("refs/heads/drafts/"):
            draft_name = pushed.ref.removeprefix("refs/heads/drafts/")
            refused[pushed.ref] = (
                f"the catalog has no draft named {draft_name!r}",
                f"Start the draft first, on the catalog's page under {_CATALOGS_PAGE}, Drafts "
                "(API: POST /api/v1/model-catalog/catalogs/drafts/create), then push again.",
            )
        else:
            refused[pushed.ref] = (
                f"only the branch {own_branch!r} and the drafts' branches are imported",
                f"Push to {own_branch!r} (git push origin HEAD:{own_branch}), or to a draft's "
                "branch drafts/<draft name>.",
            )
    return targets, refused


def _side_band_limit(capabilities: frozenset[str]) -> int | None:
    """The most bytes one side-band packet carries for this git client, or None when
    it reads no side-band: then the answer is the report alone."""
    if "side-band-64k" in capabilities:
        return 65515
    if "side-band" in capabilities:
        return 995
    return None


def _side_band(band: int, data: bytes, limit: int) -> bytes:
    return b"".join(
        _pkt_line(bytes([band]) + data[offset : offset + limit]) for offset in range(0, len(data), limit)
    )


def _said(lines: list[str], limit: int) -> bytes:
    """Lines for the person at the terminal: git prints each as ``remote: <line>``."""
    return b"".join(_side_band(2, f"{line}\n".encode(), limit) for line in lines)


def _refused_push_answer(
    commands: _PushCommands, catalog: ModelCatalogRow, refused: dict[str, tuple[str, str]]
) -> bytes:
    """git's own answer to a push the control plane does not take: every ref ``ng``
    with its reason, which git prints as ``! [remote rejected] ... (<reason>)``, and the
    reasons with their next steps as ``remote:`` lines. Nothing of the push was stored,
    so a ref that could have been taken is refused with the others and says so."""
    report = _pkt_line(b"unpack ok\n")
    lines = [f"{_SPEAKER}: the push to {_catalog_label(catalog)} was refused. Nothing was stored."]
    for pushed in commands.refs:
        if pushed.ref in refused:
            reason, fix = refused[pushed.ref]
            lines += [f"Ref: {pushed.ref}", f"Cause: {reason}.", f"Fix: {fix}"]
        else:
            reason = "not stored: another ref of this push was refused"
        report += _pkt_line(f"ng {pushed.ref} {reason}\n".encode())
    report += _FLUSH
    limit = _side_band_limit(commands.capabilities)
    if limit is None:
        return report
    return _said(lines, limit) + _side_band(1, report, limit) + _FLUSH


def _in_the_products_words(text: str, pushed_to: str) -> str:
    """A line the catalog git server says, as the product says it: no internal name,
    and none of its long dashes."""
    text = re.sub(
        rf"walgit: catalogs/[0-9a-f-]+ {_LONG_DASH} push by ", f"{_SPEAKER}: push to {pushed_to} by ", text
    )
    text = text.replace("walgit: ", "catalog git server: ").replace("walgit", "the catalog git server")
    return text.replace(f" {_LONG_DASH} ", ": ").replace(_LONG_DASH, "-")


def _report_in_the_products_words(report: bytes, pushed_to: str) -> tuple[bytes, set[str]]:
    """The push's report (``unpack``, then ``ok``/``ng`` per ref) in the product's words,
    and the refs it refuses. A report that does not parse is answered as it came."""
    reader = _PktLineReader()
    try:
        packets = reader.feed(report)
    except ValueError:
        return report, set()
    if reader.buffer:
        return report, set()
    rewritten = b""
    refused: set[str] = set()
    for packet in packets:
        if packet is None:
            rewritten += _FLUSH
            continue
        line = packet.decode("utf-8", errors="replace")
        if line.startswith("ng "):
            refused.add(line.split(" ", 2)[1].strip())
        rewritten += _pkt_line(_in_the_products_words(line, pushed_to).encode())
    return rewritten, refused


async def _current_counts(model_catalog_id: str) -> tuple[ModelCatalogRow | None, int, int]:
    async with session_factory() as session:
        catalog = await session.get(ModelCatalogRow, model_catalog_id)
        if catalog is None or catalog.current_model_catalog_revision_id is None:
            return catalog, 0, 0
        revision = (
            await session.scalars(
                select(ModelCatalogRevisionRow).where(
                    ModelCatalogRevisionRow.model_catalog_id == model_catalog_id,
                    ModelCatalogRevisionRow.model_catalog_revision_id
                    == catalog.current_model_catalog_revision_id,
                )
            )
        ).one_or_none()
        if revision is None:
            return catalog, 0, 0
        return catalog, revision.deploy_profile_count, revision.invalid_deploy_profile_count


async def _import_pushed(request: Request, target: _ImportTarget) -> list[str]:
    """Import what a push stored for one catalog or draft, as a commit over the file
    routes is imported (the import checks every profile), and say the outcome in the
    lines git prints. A failure to import never hides: the commit is stored, and the
    lines say why it is not imported and what to do."""
    from control_plane.catalog_import import start_model_catalog_fetch
    from control_plane.catalog_update_checks import wait_for_model_catalog_import
    from control_plane.document_object_store import document_object_store_of

    commit = target.new_commit
    try:
        object_store = document_object_store_of(request)
        started = await start_model_catalog_fetch(target.model_catalog_id, object_store, commit)
        finished = await wait_for_model_catalog_import(target.model_catalog_id, PUSH_IMPORT_WAIT_SECONDS)
        catalog, valid, invalid = await _current_counts(target.model_catalog_id)
        if finished and not started and catalog is not None and catalog.current_model_catalog_revision_id != commit:
            # An import that ran already was joined, and it read an earlier commit.
            await start_model_catalog_fetch(target.model_catalog_id, object_store, commit)
            finished = await wait_for_model_catalog_import(target.model_catalog_id, PUSH_IMPORT_WAIT_SECONDS)
            catalog, valid, invalid = await _current_counts(target.model_catalog_id)
    except Exception as exc:
        log_expected_exception(
            "The push to %s (%s) was stored, but its import could not start (%s): %s; "
            "choose Update in the catalog's actions menu under Configuration -> Catalogs.",
            target.label,
            target.model_catalog_id,
            type(exc).__name__,
            exc,
        )
        return [
            f"{_SPEAKER}: commit {commit[:12]} is stored in {target.label}, but its import could not start.",
            f"Cause: {type(exc).__name__}: {exc}",
            f"Fix: choose Update in the catalog's actions menu under {_CATALOGS_PAGE} "
            "(API: POST /api/v1/model-catalog/catalogs/fetch-updates with model_catalog_id "
            f"{target.model_catalog_id}).",
        ]
    if catalog is None:
        return [
            f"{_SPEAKER}: commit {commit[:12]} is stored, but {target.label} was removed "
            "while the push ran, so nothing was imported."
        ]
    if not finished:
        return [
            f"{_SPEAKER}: commit {commit[:12]} is stored in {target.label}. Its import still "
            f"runs after {PUSH_IMPORT_WAIT_SECONDS:.0f} seconds.",
            f"Fix: read the outcome on the catalog's page under {_CATALOGS_PAGE} (API: GET "
            "/api/v1/model-catalog/catalogs/list, last_fetch_status). Do not push again.",
        ]
    if catalog.last_fetch_status != "ok" or catalog.current_model_catalog_revision_id != commit:
        return [
            f"{_SPEAKER}: commit {commit[:12]} is stored in {target.label}, but its import failed. "
            "The earlier content stays in use.",
            f"Cause: {catalog.last_fetch_reason or 'the import gave no reason'}",
            "Fix: correct the files, commit and push again.",
        ]
    lines = [
        f"{_SPEAKER}: imported commit {commit[:12]} into {target.label}: {valid} deploy "
        f"profile{'' if valid == 1 else 's'} checked"
        + (f", {invalid} more cannot be read." if invalid else ".")
    ]
    lines.append(
        "Check results: the model's page, Check results (API: POST "
        f"/api/v1/model-catalog/deploy-profiles/check with model_catalog_id {target.model_catalog_id})."
    )
    return lines


# Like the MCP endpoint, a protocol endpoint rather than a command: out of the OpenAPI
# document, so neither the MCP tools nor `onprem-ai-ctl api` list it. git is its client.
@router.api_route("/{path:path}", methods=["GET", "POST"], include_in_schema=False)
async def forward_git_request(
    path: str,
    request: Request,
    user: User = Depends(_require_git_permission),
    session: AsyncSession = Depends(get_session),
) -> Response:
    """Forward one smart HTTP git request to the catalog git server, streamed. A push
    is read first (its ref commands), refused in git's own answer when the control
    plane would not import it, and imported after the catalog git server took it."""
    headers = {
        name: value
        for name in _FORWARDED_REQUEST_HEADERS
        if (value := request.headers.get(name)) is not None
    }
    headers["authorization"] = "Bearer " + catalog_git_token()
    headers["x-walgit-principal"] = user.username

    content: AsyncIterator[bytes] | None = None
    commands: _PushCommands | None = None
    targets: list[_ImportTarget] = []
    pushed_to = ""
    if request.method == "POST":
        content = request.stream()
        if path.endswith("/git-receive-pack"):
            match = _REPOSITORY_PATH.match(path)
            catalog = await session.get(ModelCatalogRow, match["model_catalog_id"]) if match else None
            if catalog is None:
                raise _not_found(f"/git/{path}")
            pushed_to = _catalog_label(catalog)
            if headers.pop("content-encoding", "").lower() == "gzip":
                content = _gunzipped(content)
            elif request.headers.get("content-encoding"):
                raise _not_a_push(
                    f"its content encoding {request.headers['content-encoding']!r} is not one git uses"
                )
            commands = await _read_push_commands(content)
            targets, refused = await _sort_pushed_refs(session, catalog, commands)
            if refused:
                # The rest of the request (the pack) is read and dropped: git reads
                # the answer only after it sent everything.
                async for _ in content:
                    pass
                return Response(
                    content=_refused_push_answer(commands, catalog, refused),
                    media_type=_RECEIVE_PACK_RESULT,
                    headers={"cache-control": "no-cache"},
                )
            content = _after(commands.head, content)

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
        content=content,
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

    async def forwarded() -> AsyncIterator[bytes]:
        try:
            async for chunk in upstream.aiter_raw():
                yield chunk
        finally:
            await upstream.aclose()
            await client.aclose()

    took_push = (
        commands is not None
        and upstream.status_code == status.HTTP_200_OK
        and upstream.headers.get("content-type", "").startswith(_RECEIVE_PACK_RESULT)
    )
    return StreamingResponse(
        _push_answer(request, forwarded(), commands, targets, pushed_to)
        if took_push and commands is not None
        else forwarded(),
        status_code=upstream.status_code,
        headers={
            name: value
            for name in _FORWARDED_RESPONSE_HEADERS
            if (value := upstream.headers.get(name)) is not None
        },
    )


async def _after(head: bytes, rest: AsyncIterator[bytes]) -> AsyncIterator[bytes]:
    yield head
    async for chunk in rest:
        yield chunk


async def _push_answer(
    request: Request,
    answer: AsyncIterator[bytes],
    commands: _PushCommands,
    targets: list[_ImportTarget],
    pushed_to: str,
) -> AsyncIterator[bytes]:
    """The catalog git server's answer to a push it took, as git gets it: its lines in
    the product's words, and before the answer ends, the import of every ref it stored
    with the outcome as ``remote:`` lines. A git client that reads no side-band gets the
    report alone, and the import runs as the answer ends."""
    limit = _side_band_limit(commands.capabilities)
    if limit is None:
        report = b""
        async for chunk in answer:
            report += chunk
        rewritten, refused = _report_in_the_products_words(report, pushed_to)
        for target in targets:
            if target.ref not in refused:
                await _import_pushed(request, target)
        yield rewritten
        return
    reader = _PktLineReader()
    report = b""
    ended = False
    async for chunk in answer:
        if ended:
            yield chunk
            continue
        try:
            packets = reader.feed(chunk)
        except ValueError:
            # Not the answer git's protocol describes: it goes out as it came, and the
            # import still runs, so a stored commit is never left without one.
            ended = True
            yield _side_band(1, report, limit) + bytes(reader.buffer)
            reader.buffer.clear()
            report = b""
            for target in targets:
                await _import_pushed(request, target)
            continue
        for packet in packets:
            if packet is None:
                rewritten, refused = _report_in_the_products_words(report, pushed_to)
                report = b""
                if rewritten:
                    yield _side_band(1, rewritten, limit)
                for target in targets:
                    if target.ref not in refused:
                        yield _said(await _import_pushed(request, target), limit)
                yield _FLUSH
                ended = True
            elif packet[:1] == b"\x01":
                # The report: kept until the answer ends, where its refused refs decide
                # what is imported.
                report += packet[1:]
            elif packet[:1] in (b"\x02", b"\x03"):
                text = _in_the_products_words(packet[1:].decode("utf-8", errors="replace"), pushed_to)
                yield _pkt_line(packet[:1] + text.encode())
            else:
                yield _pkt_line(packet)
    if not ended:
        # The answer stopped before its end: what was held goes out, so git reports
        # the broken answer itself.
        yield _side_band(1, report, limit) + bytes(reader.buffer) if report or reader.buffer else b""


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
