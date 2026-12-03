"""Where the bytes of documents live: model catalog content, deployment plans, and
console log archives.

A document is a file the control plane reads and acts on as a whole -- a deploy
profile's marker, its compose file, a deployment plan's rendered compose file -- never
a record in PostgreSQL. Each kind has one top-level object-storage prefix, beside
``error-reports/`` (the convention in ``control_plane.package_store.protocol``: each
durable object type gets one explicit namespace rather than keys at the bucket root):

```text
model-catalogs/<model_catalog_id>/revisions/<model_catalog_revision_id>/<catalog-relative-path>
deployment-plans/<deployment_plan_digest>/<plan-relative-path>
console-log-archives/<console_log_stream_id>/console.log
```

A catalog revision's directory is named by its revision id and written once, before any
row names the revision, and never changed: a record pinned to a revision reads exactly
the files it was pinned to, whatever was imported since. Every revision's directory
holds a ``SHA256SUMS`` of its files at its root (``control_plane.catalog_checksums``). A
deployment plan's directory is
named by its content digest and written once; its keys are built in
``control_plane.deployment_plans``.

Which source a catalog has (built-in, git, pushed) lives in PostgreSQL, not here.
A console log archive's key is built in ``control_plane.console_logs.archive``.

Most documents are small — YAML, journals, licenses, logos, chat templates — and are
one request each. A console log archive can be tens of MiB, so it is written from its
staged file in parts (``write_object_from_file``) and read back in bounded chunks
(``open_object``): it never sits whole in this process's memory. Every failure carries
the complete reason an operator can act on (endpoint, bucket, the store's own error
code and message) and never a credential (CLAUDE.md error transparency).
"""

import asyncio
from datetime import datetime
from collections.abc import AsyncIterator
from contextlib import AsyncExitStack
from http import HTTPStatus
from pathlib import Path
from typing import IO, Protocol, runtime_checkable

from typing import Any

from aiobotocore.session import get_session
from botocore.config import Config
from botocore.exceptions import BotoCoreError, ClientError
from fastapi import HTTPException, Request

from control_plane.log_expectations import log_expected_exception
from control_plane.redaction import redact_text

#: The one top-level prefix every model catalog's content lives under.
MODEL_CATALOGS_OBJECT_STORAGE_PREFIX = "model-catalogs"
#: The longest object key S3-compatible object storage accepts, in UTF-8 bytes.
OBJECT_KEY_MAX_BYTES = 1024
#: The longest catalog id (``ModelCatalogAddRequest.model_catalog_id``).
MODEL_CATALOG_ID_MAX_LENGTH = 64
#: The longest catalog revision id: a pushed catalog's ``tree-<sha256>`` (69); a git
#: commit is 40.
MODEL_CATALOG_REVISION_ID_MAX_LENGTH = len("tree-") + 64
#: The longest path a file may have inside a catalog, in UTF-8 bytes, so its object key
#: fits whatever the catalog's id and revision: the key is
#: ``model-catalogs/<catalog id>/revisions/<revision id>/<path>``. 873 bytes.
#: https://github.com/onprem-ai/deployment-catalog/blob/main/spec/docs/format.md
#: ("The directory") explains it, and
#: the deploy profile checker's ``catalog.path-length`` rule reports a path beyond it.
CATALOG_FILE_PATH_MAX_BYTES = OBJECT_KEY_MAX_BYTES - len(
    f"{MODEL_CATALOGS_OBJECT_STORAGE_PREFIX}/{'x' * MODEL_CATALOG_ID_MAX_LENGTH}/"
    f"revisions/{'x' * MODEL_CATALOG_REVISION_ID_MAX_LENGTH}/"
)
#: What an object storage answer says when the key is not there. Two spellings because
#: a `GetObject` answers `NoSuchKey`, while a store that sends no error document at all
#: leaves botocore with only the status to report.
_NOT_FOUND_CODES = frozenset({"NoSuchKey", "NotFound", "404"})


def _read_up_to(source: Path, limit: int) -> bytes:
    """At most ``limit`` bytes of one file. Runs off the event loop."""
    with source.open("rb") as handle:
        return handle.read(limit)


def _read_part(handle: IO[bytes], size: int) -> bytes:
    """One part off the event loop; its own function so `to_thread` has a name to call."""
    return handle.read(size)


def _check_range(offset: int, length: int) -> None:
    """Refuse a range no caller should ask for: the caller's defect, not the store's."""
    if offset < 0 or length < 1:
        raise ValueError(
            f"a ranged read needs offset >= 0 and length >= 1, got offset {offset} "
            f"and length {length}"
        )
#: The S3 limit on one `DeleteObjects` request.
DELETE_BATCH_SIZE = 1000
#: Above this a file is stored in parts rather than in one request, and one part is
#: one read off the event loop: the same numbers the error report package store uses.
MULTIPART_THRESHOLD_BYTES = 8 * (1 << 20)
MULTIPART_PART_BYTES = 8 * (1 << 20)
#: One chunk of a bounded streaming read.
STREAMING_READ_CHUNK_BYTES = 1 << 20
CONNECT_TIMEOUT_SECONDS = 5.0
READ_TIMEOUT_SECONDS = 60.0
REQUEST_ATTEMPT_LIMIT = 3


class DocumentObjectStoreError(RuntimeError):
    """The document object store could not do what it was asked to.

    The message is the whole reason an operator can act on: what the store was asked
    to do, which key or prefix, which endpoint and bucket, and the store's own error
    code and message. It is redacted before it is built, so callers may persist or
    display it as it is.
    """


class DocumentObjectKeyNotFound(DocumentObjectStoreError):
    """The store holds no object under that key."""


def model_catalog_prefix(model_catalog_id: str) -> str:
    """Every object of one model catalog (its revisions), and nothing of any other catalog: what a removal deletes."""
    return f"{MODEL_CATALOGS_OBJECT_STORAGE_PREFIX}/{model_catalog_id}/"


def model_catalog_revision_prefix(model_catalog_id: str, model_catalog_revision_id: str) -> str:
    """Every file of one catalog revision, written once and never changed."""
    return f"{model_catalog_prefix(model_catalog_id)}revisions/{model_catalog_revision_id}/"


def model_catalog_built_prefix(model_catalog_id: str, model_catalog_revision_id: str) -> str:
    """The built states of one catalog revision: beside the revision's content, never
    inside it, so no catalog file can collide with one. Pruning the revision deletes it
    with the content."""
    return f"{model_catalog_prefix(model_catalog_id)}built/{model_catalog_revision_id}/"


def model_catalog_built_key(
    model_catalog_id: str,
    model_catalog_revision_id: str,
    code_version: str,
    hardware_catalog_digest: str,
) -> str:
    """The one file a catalog revision's state built by one code version against one
    hardware catalog is stored in (``control_plane.model_catalog_built_state``)."""
    return (
        f"{model_catalog_built_prefix(model_catalog_id, model_catalog_revision_id)}"
        f"{code_version}-{hardware_catalog_digest}.json"
    )


def model_catalog_object_key(
    model_catalog_id: str, model_catalog_revision_id: str, path: str
) -> str:
    """The one key a catalog file of one revision is stored under; ``path`` is relative
    to the catalog's root.

    One function so nothing else concatenates, and so the prefix a revision is listed
    and pruned by is derived from the same string.
    """
    return f"{model_catalog_revision_prefix(model_catalog_id, model_catalog_revision_id)}{path}"


@runtime_checkable
class DocumentObjectStore(Protocol):
    """What documents -- model catalog content, deployment plans -- are read and written
    through.

    PostgreSQL holds every record; this store holds only bytes. The listing reads
    PostgreSQL alone and never comes here.
    """

    async def list_keys_with_sizes(self, prefix: str) -> dict[str, int]:
        """Every object key under ``prefix``, with its size; key minus the prefix."""
        ...

    async def read_object(self, key: str) -> bytes:
        """One object's bytes in full. Catalog files are bounded by the importer's caps."""
        ...

    async def read_object_range(self, key: str, offset: int, length: int) -> bytes:
        """At most ``length`` bytes of one object from ``offset``; empty past its end.

        What a download served in chunks reads, so a large file never sits whole in
        memory and a resumed download starts where the receiver stopped.
        """
        ...

    async def write_object(self, key: str, data: bytes) -> None:
        """One object, overwritten wholesale."""

    async def write_object_from_file(self, key: str, source: Path) -> int:
        """One object from a file on this instance's disk, in parts when it is large;
        returns the bytes stored. The file is never read whole into memory."""
        ...

    def open_object(self, key: str) -> AsyncIterator[bytes]:
        """One object's bytes in bounded chunks. An async generator: iterate, do not
        await. Raises ``DocumentObjectKeyNotFound`` when nothing is stored there."""
        ...

    async def delete_prefix(self, prefix: str) -> None:
        """Every object under ``prefix``, for a re-publish or a removal."""

    async def aclose(self) -> None:
        """Release the store's connections; a closed store refuses further use."""


def document_object_store_of(request: Request) -> DocumentObjectStore:
    """The document object store this control-plane backend instance holds.

    Set on the application state by the lifespan, beside the error-report package
    store. A request that arrives before it was set -- or on an app that never built
    one, as in a test -- is told so, with the operator-facing consequence, rather than
    meeting an `AttributeError` that says nothing.
    """
    object_store = getattr(request.app.state, "document_object_store", None)
    if object_store is None:
        raise HTTPException(
            status_code=HTTPStatus.SERVICE_UNAVAILABLE,
            detail=(
                "The document object store is not available on this "
                "control-plane backend instance; the control plane could not reach "
                "object storage at startup, and model catalog content and deployment "
                "plans cannot be read or written until it can. Retry once object "
                "storage is reachable; the Configuration page shows its endpoint."
            ),
        )
    return object_store


class S3DocumentObjectStore:
    """Documents in S3-compatible object storage.

    Same shape as the error-report package store's client: one reusable
    ``aiobotocore`` client for the lifetime of this object, path-style addressing
    because that is what a self-hosted store answers, and SigV4.
    """

    def __init__(
        self,
        *,
        endpoint_url: str,
        bucket: str,
        region: str,
        access_key: str,
        secret_key: str,
    ) -> None:
        self._endpoint_url = endpoint_url
        self._bucket = bucket
        self._region = region
        # Held to build the one client and never read again; nothing formats them into
        # a message, and nothing outside this object can reach them.
        self._access_key = access_key
        self._secret_key = secret_key
        self._exit_stack = AsyncExitStack()
        self._client = None
        self._closed = False
        self._connecting = asyncio.Lock()

    @property
    def endpoint_url(self) -> str:
        """The endpoint, for the Configuration page. It carries no credential by design."""
        return self._endpoint_url

    @property
    def bucket(self) -> str:
        return self._bucket

    async def _connected_client(self) -> Any:
        """The one client, built on first use and kept for the life of this store."""
        if self._closed:
            raise DocumentObjectStoreError(
                f"The document object store for object storage at "
                f"{self._endpoint_url} was closed and cannot be used again."
            )
        if self._client is not None:
            return self._client
        async with self._connecting:
            if self._client is None:
                self._client = await self._exit_stack.enter_async_context(
                    get_session().create_client(
                        "s3",
                        endpoint_url=self._endpoint_url,
                        region_name=self._region,
                        aws_access_key_id=self._access_key,
                        aws_secret_access_key=self._secret_key,
                        config=Config(
                            signature_version="s3v4",
                            # A self-hosted store answers on its own host name, not on
                            # `<bucket>.<host>`, so the bucket belongs in the path.
                            s3={"addressing_style": "path"},
                            connect_timeout=CONNECT_TIMEOUT_SECONDS,
                            read_timeout=READ_TIMEOUT_SECONDS,
                            retries={
                                "max_attempts": REQUEST_ATTEMPT_LIMIT,
                                "mode": "standard",
                            },
                        ),
                    )
                )
        return self._client

    def _failure(self, what: str, subject: str, exc: Exception) -> DocumentObjectStoreError:
        """One failure, with everything an operator can act on and nothing they cannot.

        A `ClientError` carries the store's own code and message -- "NoSuchBucket", "the
        cluster is out of space" -- and those are the whole point. A `BotoCoreError`
        never reached the store at all, and its own message is the reason.
        """
        if isinstance(exc, ClientError):
            error = exc.response.get("Error", {})
            status = exc.response.get("ResponseMetadata", {}).get("HTTPStatusCode")
            detail = (
                f"Object storage at {self._endpoint_url} could not {what} {subject} in "
                f"bucket {self._bucket} (HTTP {status}, {error.get('Code')}): "
                f"{error.get('Message')}"
            )
        else:
            detail = (
                f"Object storage at {self._endpoint_url} could not {what} {subject} in "
                f"bucket {self._bucket} ({type(exc).__name__}): {exc}"
            )
        # Redacted here, once, so every caller may persist or display the reason as it is.
        return DocumentObjectStoreError(redact_text(detail))

    async def list_keys_with_sizes(self, prefix: str) -> dict[str, int]:
        """Every object key under ``prefix``, as ``key minus the prefix`` -> size."""
        client = await self._connected_client()
        named: dict[str, int] = {}
        try:
            paginator = client.get_paginator("list_objects_v2")
            async for page in paginator.paginate(Bucket=self._bucket, Prefix=prefix):
                for entry in page.get("Contents", []):
                    named[entry["Key"][len(prefix) :]] = entry["Size"]
        except (ClientError, BotoCoreError) as exc:
            raise self._failure("list the documents of", prefix, exc) from exc
        return named

    async def list_keys_with_sizes_and_times(self, prefix: str) -> dict[str, tuple[int, datetime]]:
        """Every object key under ``prefix``, as ``key minus the prefix`` -> (size, the
        store's last-modified time). Only the S3 store has it: the object storage copy
        (control_plane.object_storage_copy) is the one reader."""
        client = await self._connected_client()
        named: dict[str, tuple[int, datetime]] = {}
        try:
            paginator = client.get_paginator("list_objects_v2")
            async for page in paginator.paginate(Bucket=self._bucket, Prefix=prefix):
                for entry in page.get("Contents", []):
                    named[entry["Key"][len(prefix) :]] = (entry["Size"], entry["LastModified"])
        except (ClientError, BotoCoreError) as exc:
            raise self._failure("list the documents of", prefix, exc) from exc
        return named

    async def read_object(self, key: str) -> bytes:
        return await self._get_object_body(key, byte_range=None)

    async def read_object_range(self, key: str, offset: int, length: int) -> bytes:
        _check_range(offset, length)
        return await self._get_object_body(
            key, byte_range=f"bytes={offset}-{offset + length - 1}"
        )

    async def _get_object_body(self, key: str, *, byte_range: str | None) -> bytes:
        client = await self._connected_client()
        ranged = {} if byte_range is None else {"Range": byte_range}
        try:
            response = await client.get_object(Bucket=self._bucket, Key=key, **ranged)
        except ClientError as exc:
            code = exc.response.get("Error", {}).get("Code")
            if byte_range is not None and code == "InvalidRange":
                # The range starts at or past the object's end: nothing is left to read.
                return b""
            if code in _NOT_FOUND_CODES:
                raise DocumentObjectKeyNotFound(
                    redact_text(
                        f"Object storage at {self._endpoint_url} holds no {key} in bucket "
                        f"{self._bucket}; the document it belonged to is not there."
                    )
                ) from exc
            raise self._failure("read", key, exc) from exc
        except BotoCoreError as exc:
            raise self._failure("read", key, exc) from exc
        try:
            async with response["Body"] as body:
                return await body.read()
        except Exception as exc:
            # Broader than the `ClientError`/`BotoCoreError` pair every other boundary
            # catches, and deliberately: a store that dies mid-body surfaces through the
            # transport, whose payload errors are neither. Nothing is lost -- the class
            # name and the whole message are in the reason.
            raise self._failure("read", key, exc) from exc

    async def write_object(self, key: str, data: bytes) -> None:
        client = await self._connected_client()
        try:
            await client.put_object(Bucket=self._bucket, Key=key, Body=data)
        except (ClientError, BotoCoreError) as exc:
            raise self._failure("store", key, exc) from exc

    async def write_object_from_file(self, key: str, source: Path) -> int:
        """Store one file, in parts above the threshold; returns the bytes read and stored.

        Every read is offloaded: the path is a real file on a disk this process does not
        control. The small branch reads at most the threshold plus one byte, so a file
        that grew after the caller measured it takes the parts path instead of becoming
        one unbounded buffer.
        """
        try:
            head = await asyncio.to_thread(_read_up_to, source, MULTIPART_THRESHOLD_BYTES + 1)
        except OSError as exc:
            raise DocumentObjectStoreError(
                redact_text(
                    f"The file for {key} could not be read before it was stored "
                    f"({type(exc).__name__}): {exc}"
                )
            ) from exc
        if len(head) <= MULTIPART_THRESHOLD_BYTES:
            await self.write_object(key, head)
            return len(head)
        return await self._write_object_in_parts(key, source)

    async def _write_object_in_parts(self, key: str, source: Path) -> int:
        client = await self._connected_client()
        try:
            created = await client.create_multipart_upload(Bucket=self._bucket, Key=key)
        except (ClientError, BotoCoreError) as exc:
            raise self._failure("begin storing", key, exc) from exc
        upload_id = created["UploadId"]
        parts: list[dict[str, object]] = []
        stored_bytes = 0
        try:
            handle = await asyncio.to_thread(source.open, "rb")
            try:
                while chunk := await asyncio.to_thread(_read_part, handle, MULTIPART_PART_BYTES):
                    part_number = len(parts) + 1
                    stored = await client.upload_part(
                        Bucket=self._bucket,
                        Key=key,
                        UploadId=upload_id,
                        PartNumber=part_number,
                        Body=chunk,
                    )
                    parts.append({"ETag": stored["ETag"], "PartNumber": part_number})
                    stored_bytes += len(chunk)
            finally:
                await asyncio.to_thread(handle.close)
            await client.complete_multipart_upload(
                Bucket=self._bucket,
                Key=key,
                UploadId=upload_id,
                MultipartUpload={"Parts": parts},
            )
        except (ClientError, BotoCoreError, OSError) as exc:
            # Cleanup, not a swallowed failure: the stored parts are charged for until
            # they are abandoned, and the original reason is raised below either way.
            try:
                await client.abort_multipart_upload(
                    Bucket=self._bucket, Key=key, UploadId=upload_id
                )
            except (ClientError, BotoCoreError) as abort_failure:
                log_expected_exception(
                    "Object storage could not abandon the incomplete parts of %s after "
                    "storing it failed (%s): %s; they occupy the bucket until its own "
                    "expiry rules remove them",
                    key,
                    type(abort_failure).__name__,
                    abort_failure,
                )
            raise self._failure("store", key, exc) from exc
        return stored_bytes

    async def open_object(self, key: str) -> AsyncIterator[bytes]:
        """One object, in bounded chunks. An async generator: iterate, do not await."""
        client = await self._connected_client()
        try:
            response = await client.get_object(Bucket=self._bucket, Key=key)
        except ClientError as exc:
            if exc.response.get("Error", {}).get("Code") in _NOT_FOUND_CODES:
                raise DocumentObjectKeyNotFound(
                    redact_text(
                        f"Object storage at {self._endpoint_url} holds no {key} in bucket "
                        f"{self._bucket}; the document it belonged to is not there."
                    )
                ) from exc
            raise self._failure("read", key, exc) from exc
        except BotoCoreError as exc:
            raise self._failure("read", key, exc) from exc
        try:
            async with response["Body"] as body:
                while chunk := await body.read(STREAMING_READ_CHUNK_BYTES):
                    yield chunk
        except Exception as exc:
            # A store that dies mid-body surfaces through the transport, whose payload
            # errors are neither botocore class; the class name and the whole message
            # are in the reason.
            raise self._failure("read", key, exc) from exc

    async def delete_prefix(self, prefix: str) -> None:
        """Delete every object under ``prefix``.

        `DeleteObjects` is the one call that reports a failure **inside a successful
        answer**: it replies 200 and puts the keys it refused in `Errors`. A refusal
        therefore raises, naming every key with its code and message, rather than
        letting a caller believe content is gone while its bytes still occupy the
        bucket.
        """
        client = await self._connected_client()
        named = await self.list_keys_with_sizes(prefix)
        if not named:
            return
        keys = [{"Key": f"{prefix}{name}"} for name in sorted(named)]
        refused: list[dict[str, str]] = []
        try:
            for start in range(0, len(keys), DELETE_BATCH_SIZE):
                answer = await client.delete_objects(
                    Bucket=self._bucket,
                    Delete={"Objects": keys[start : start + DELETE_BATCH_SIZE]},
                )
                refused.extend(answer.get("Errors", []))
        except (ClientError, BotoCoreError) as exc:
            raise self._failure("delete the documents of", prefix, exc) from exc
        if refused:
            raise DocumentObjectStoreError(
                redact_text(
                    f"Object storage at {self._endpoint_url} refused to delete "
                    f"{len(refused)} of the {len(named)} objects of "
                    f"{prefix} in bucket {self._bucket}: "
                    + "; ".join(
                        f"{failure.get('Key')} ({failure.get('Code')}): "
                        f"{failure.get('Message')}"
                        for failure in refused
                    )
                )
            )

    async def aclose(self) -> None:
        self._closed = True
        await self._exit_stack.aclose()
        self._client = None


class MemoryDocumentObjectStore:
    """The whole store in one dict, for unit tests.

    The S3 store's twin by signature, so an importer test and a route test exercise the
    same calls production makes -- with content a test builds in place instead of a
    store it has to reach.
    """

    def __init__(self) -> None:
        self._objects: dict[str, bytes] = {}
        self._closed = False

    def _refuse_if_closed(self) -> None:
        if self._closed:
            raise DocumentObjectStoreError(
                "The memory document object store was closed and cannot be used "
                "again."
            )

    async def list_keys_with_sizes(self, prefix: str) -> dict[str, int]:
        self._refuse_if_closed()
        return {
            key[len(prefix) :]: len(data)
            for key, data in sorted(self._objects.items())
            if key.startswith(prefix)
        }

    async def read_object(self, key: str) -> bytes:
        self._refuse_if_closed()
        try:
            return self._objects[key]
        except KeyError as exc:
            raise DocumentObjectKeyNotFound(
                f"The memory document object store holds no {key}; the document "
                "it belonged to is not there."
            ) from exc

    async def read_object_range(self, key: str, offset: int, length: int) -> bytes:
        _check_range(offset, length)
        return (await self.read_object(key))[offset : offset + length]

    async def write_object(self, key: str, data: bytes) -> None:
        self._refuse_if_closed()
        self._objects[key] = data

    async def write_object_from_file(self, key: str, source: Path) -> int:
        self._refuse_if_closed()
        data = await asyncio.to_thread(source.read_bytes)
        self._objects[key] = data
        return len(data)

    async def open_object(self, key: str) -> AsyncIterator[bytes]:
        stored = await self.read_object(key)
        for start in range(0, len(stored), STREAMING_READ_CHUNK_BYTES):
            yield stored[start : start + STREAMING_READ_CHUNK_BYTES]

    async def delete_prefix(self, prefix: str) -> None:
        self._refuse_if_closed()
        for key in [key for key in self._objects if key.startswith(prefix)]:
            del self._objects[key]

    async def aclose(self) -> None:
        self._closed = True


def build_document_object_store() -> S3DocumentObjectStore:
    """The document object store this process talks to, from its environment.

    The same object storage the error-report package store uses, reached through the
    same settings; a separate client, because the two stores are closed and failed
    independently and neither is a facet of the other.
    """
    from control_plane.config import settings

    return S3DocumentObjectStore(
        endpoint_url=settings.object_storage_endpoint_url,
        bucket=settings.object_storage_bucket,
        region=settings.object_storage_region,
        access_key=settings.object_storage_access_key,
        secret_key=settings.object_storage_secret_key,
    )


__all__ = [
    "CATALOG_FILE_PATH_MAX_BYTES",
    "MODEL_CATALOGS_OBJECT_STORAGE_PREFIX",
    "MODEL_CATALOG_ID_MAX_LENGTH",
    "MODEL_CATALOG_REVISION_ID_MAX_LENGTH",
    "OBJECT_KEY_MAX_BYTES",
    "MemoryDocumentObjectStore",
    "DocumentObjectKeyNotFound",
    "DocumentObjectStore",
    "DocumentObjectStoreError",
    "S3DocumentObjectStore",
    "build_document_object_store",
    "model_catalog_object_key",
    "document_object_store_of",
    "model_catalog_prefix",
    "model_catalog_revision_prefix",
    "model_catalog_built_key",
    "model_catalog_built_prefix",
]
