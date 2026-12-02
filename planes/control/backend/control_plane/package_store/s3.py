"""The one production package store: S3-compatible object storage (docs/architecture/error-reports.md, "Storage on the control plane").

One reusable `aiobotocore` client for the lifetime of this object, path-style addressing
because that is what a self-hosted store answers, and SigV4. A package file above 8 MiB
is stored in parts; every read comes back in bounded chunks, so a 200 MiB package never
sits in this process's memory.

Every failure becomes a `PackageStoreError` carrying the object storage error code and
its message, the endpoint and the bucket -- the complete reason an operator can act on
(CLAUDE.md error transparency). The access key and the secret key are never interpolated
into any string here, and `OBJECT_STORAGE_ENDPOINT_URL` is validated to carry no userinfo
and no query, so naming the endpoint cannot leak one.
"""

import asyncio
import logging
from collections.abc import AsyncIterator
from contextlib import AsyncExitStack
from pathlib import Path
from typing import IO

from typing import Any

from aiobotocore.session import get_session
from botocore.config import Config
from botocore.exceptions import BotoCoreError, ClientError

from control_plane.package_store.protocol import (
    PackageFileNotFound,
    PackageStoreError,
    package_file_key,
    package_prefix,
)
from control_plane.redaction import redact_text
from control_plane.log_expectations import log_expected_exception

logger = logging.getLogger("uvicorn.error")

#: Above this a package file is stored in parts rather than in one request.
MULTIPART_THRESHOLD_BYTES = 8 * (1 << 20)
#: One part, and one read off the event loop.
MULTIPART_PART_BYTES = 8 * (1 << 20)
#: One chunk of a bounded streaming read.
DOWNLOAD_CHUNK_BYTES = 1 << 20
#: The S3 limit on one `DeleteObjects` request.
DELETE_BATCH_SIZE = 1000
CONNECT_TIMEOUT_SECONDS = 5.0
READ_TIMEOUT_SECONDS = 60.0
REQUEST_ATTEMPT_LIMIT = 3
#: What an object storage answer says when the key is not there. Two spellings because a
#: `GetObject` answers `NoSuchKey`, while a store that sends no error document at all
#: leaves botocore with only the status to report.
_NOT_FOUND_CODES = frozenset({"NoSuchKey", "NotFound", "404"})


def _read_up_to(source: Path, limit: int) -> bytes:
    """At most ``limit`` bytes of one file: the bounded read the small-file
    branch's threshold assumes. Runs off the event loop."""
    with source.open("rb") as handle:
        return handle.read(limit)


def _read_part(handle: IO[bytes], size: int) -> bytes:
    """One part off the event loop; its own function so `to_thread` has a name to call."""
    return handle.read(size)


class S3PackageStore:
    """Error report package files in S3-compatible object storage."""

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
        # Held to build the one client and never read again; nothing formats them into a
        # message, and nothing outside this object can reach them.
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
        """The one client, built on first use and kept for the life of this store.

        After `aclose()` this refuses rather than building a second client: a store whose
        connections were released is finished, and quietly opening new ones would hide a
        use-after-close behind a leak.
        """
        if self._closed:
            raise PackageStoreError(
                f"The package store for object storage at {self._endpoint_url} was "
                f"closed and cannot be used again."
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

    def _failure(self, what: str, subject: str, exc: Exception) -> PackageStoreError:
        """One failure, with everything an operator can act on and nothing they cannot.

        A `ClientError` carries the store's own code and message -- "NoSuchBucket", "the
        cluster is out of space" -- and those are the whole point: an operator told only
        "HTTP 403" cannot tell a wrong key from a missing grant. A `BotoCoreError` never
        reached the store at all, and its own message is the reason.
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
        return PackageStoreError(redact_text(detail))

    async def put_bytes(self, error_report_id: str, name: str, data: bytes) -> int:
        client = await self._connected_client()
        key = package_file_key(error_report_id, name)
        try:
            await client.put_object(Bucket=self._bucket, Key=key, Body=data)
        except (ClientError, BotoCoreError) as exc:
            raise self._failure("store", key, exc) from exc
        return len(data)

    async def put_file(self, error_report_id: str, name: str, source: Path) -> int:
        """Store one package file from disk, in parts when it is large.

        `stat` and every read are offloaded: the path is a real file on a disk this
        process does not control. The bytes are never all in memory -- one part at a time.

        The size `stat` reports chooses the branch and nothing else. What comes back is
        what was actually stored, counted from the bytes that were read: a file still
        being written, or truncated between the measurement and the reads, must not be
        recorded on the row or counted against the eviction cap as bigger than what the
        store holds.
        """
        try:
            byte_size = await asyncio.to_thread(lambda: source.stat().st_size)
        except OSError as exc:
            raise PackageStoreError(
                redact_text(
                    f"The package file {name} of error report {error_report_id} could not "
                    f"be measured before it was stored ({type(exc).__name__}): {exc}"
                )
            ) from exc
        if byte_size <= MULTIPART_THRESHOLD_BYTES:
            try:
                # At most the threshold plus one byte: a file still being
                # written can grow past the threshold between the measurement
                # and this read, and one unbounded buffer is exactly what the
                # threshold exists to prevent -- the plus-one detects the
                # growth and the parts path takes the file instead.
                data = await asyncio.to_thread(
                    _read_up_to, source, MULTIPART_THRESHOLD_BYTES + 1
                )
            except OSError as exc:
                raise PackageStoreError(
                    redact_text(
                        f"The package file {name} of error report {error_report_id} could "
                        f"not be read before it was stored ({type(exc).__name__}): {exc}"
                    )
                ) from exc
            if len(data) <= MULTIPART_THRESHOLD_BYTES:
                return await self.put_bytes(error_report_id, name, data)
        return await self._put_file_in_parts(error_report_id, name, source)

    async def _put_file_in_parts(self, error_report_id: str, name: str, source: Path) -> int:
        client = await self._connected_client()
        key = package_file_key(error_report_id, name)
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
                while chunk := await asyncio.to_thread(
                    _read_part, handle, MULTIPART_PART_BYTES
                ):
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
            # Cleanup, not a swallowed failure: the parts already stored are charged for
            # until they are abandoned, and the original reason is raised below either
            # way (CLAUDE.md).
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

    async def open_file(self, error_report_id: str, name: str) -> AsyncIterator[bytes]:
        """One package file, in bounded chunks. An async generator: iterate, do not await."""
        client = await self._connected_client()
        key = package_file_key(error_report_id, name)
        try:
            response = await client.get_object(Bucket=self._bucket, Key=key)
        except ClientError as exc:
            if exc.response.get("Error", {}).get("Code") in _NOT_FOUND_CODES:
                raise PackageFileNotFound(
                    redact_text(
                        f"Object storage at {self._endpoint_url} holds no {key} in bucket "
                        f"{self._bucket}; nothing was stored under that name."
                    )
                ) from exc
            raise self._failure("read", key, exc) from exc
        except BotoCoreError as exc:
            raise self._failure("read", key, exc) from exc
        try:
            async with response["Body"] as body:
                while chunk := await body.read(DOWNLOAD_CHUNK_BYTES):
                    yield chunk
        except Exception as exc:
            # Broader than the `ClientError`/`BotoCoreError` pair every other boundary
            # catches, and deliberately: a store that dies mid-body surfaces through the
            # transport, and `aiobotocore` runs on aiohttp (or httpx), whose payload
            # errors are neither. One escaped here as a raw `aiohttp.ClientPayloadError`.
            # Nothing is lost -- the class name and the whole message are in the reason --
            # and nothing else runs inside this block: a failure raised by the consumer of
            # this generator closes it rather than passing through the `yield`.
            raise self._failure("read", key, exc) from exc

    async def read_text(self, error_report_id: str, name: str, *, limit: int) -> str:
        collected = bytearray()
        stream = self.open_file(error_report_id, name)
        try:
            async for chunk in stream:
                collected.extend(chunk)
                if len(collected) >= limit:
                    break
        finally:
            # Explicit, so the connection behind a read that stopped early is released
            # now rather than when the generator is collected (CLAUDE.md: deterministic
            # cleanup).
            aclose = getattr(stream, "aclose", None)
            if aclose is not None:
                await aclose()
        return collected[:limit].decode("utf-8", errors="replace")

    async def list_names(self, error_report_id: str) -> list[str]:
        return sorted(await self.list_names_with_sizes(error_report_id))

    async def list_names_with_sizes(self, error_report_id: str) -> dict[str, int]:
        client = await self._connected_client()
        prefix = package_prefix(error_report_id)
        named: dict[str, int] = {}
        try:
            paginator = client.get_paginator("list_objects_v2")
            async for page in paginator.paginate(Bucket=self._bucket, Prefix=prefix):
                for entry in page.get("Contents", []):
                    named[entry["Key"][len(prefix) :]] = entry["Size"]
        except (ClientError, BotoCoreError) as exc:
            raise self._failure("list the package files of", prefix, exc) from exc
        return named

    async def delete_package(self, error_report_id: str) -> int:
        """Delete every package file of one report; returns the bytes freed.

        Listed first because the bytes freed are what the eviction sweep subtracts from
        the total it is bringing under the cap, and because a package whose files are
        already gone must free nothing rather than fail.

        `DeleteObjects` is the one call here that reports a failure **inside a successful
        answer**: it replies 200 and puts the keys it refused in `Errors`. Reading only
        the status would tell an operator a package was evicted while its bytes still
        occupy the bucket, and would let the sweep subtract bytes it never freed. A
        refusal therefore raises, naming every key with its code and message; the bytes
        that *were* freed are stated in that reason, since a call that raises cannot also
        return a count. The next sweep retries the rest.
        """
        client = await self._connected_client()
        prefix = package_prefix(error_report_id)
        named = await self.list_names_with_sizes(error_report_id)
        if not named:
            return 0
        keys = [{"Key": f"{prefix}{name}"} for name in sorted(named)]
        refused: list[dict[str, str]] = []
        deleted_so_far = 0
        try:
            for start in range(0, len(keys), DELETE_BATCH_SIZE):
                answer = await client.delete_objects(
                    Bucket=self._bucket,
                    Delete={"Objects": keys[start : start + DELETE_BATCH_SIZE]},
                )
                refused.extend(answer.get("Errors", []))
                deleted_so_far += 1
        except (ClientError, BotoCoreError) as exc:
            # The batches before the failure did delete their files, and a
            # reason that says only "could not delete" reports a package as
            # fully present while most of its bytes are already gone.
            batch_count = -(-len(keys) // DELETE_BATCH_SIZE)
            raise PackageStoreError(
                redact_text(
                    f"Object storage at {self._endpoint_url} could not delete the "
                    f"package files of {prefix} in bucket {self._bucket} "
                    f"({type(exc).__name__}): {exc}. "
                    f"{deleted_so_far} of the {batch_count} batches were deleted "
                    "before the failure; the files in them are gone, the rest "
                    "remain and are deleted by the next sweep."
                )
            ) from exc
        refused_keys = {failure.get("Key") for failure in refused}
        freed_bytes = sum(
            byte_size
            for name, byte_size in named.items()
            if f"{prefix}{name}" not in refused_keys
        )
        if refused:
            raise PackageStoreError(
                redact_text(
                    f"Object storage at {self._endpoint_url} refused to delete "
                    f"{len(refused)} of the {len(named)} package files of {prefix} in "
                    f"bucket {self._bucket}: "
                    + "; ".join(
                        f"{failure.get('Key') or 'an unnamed key'} "
                        f"({failure.get('Code') or 'no code stated'}): "
                        f"{failure.get('Message') or 'no message stated'}"
                        for failure in refused
                    )
                    + f". The other package files were deleted, freeing {freed_bytes} "
                    f"bytes; those still in the bucket are deleted by the next sweep."
                )
            )
        return freed_bytes

    async def check_reachable(self) -> None:
        """Is this store usable at all? Called once, in the lifespan.

        One listing of one key rather than a `HeadBucket`, for a reason CLAUDE.md decides:
        a `HeadBucket` is an HTTP HEAD, so the store's answer carries no body, and a
        refusal arrives as the bare status -- "HTTP 507, 507: Insufficient Storage" --
        with the store's own code and message lost. A `ListObjectsV2` answers with the
        error document, so the operator is told "InsufficientStorage: the cluster is out
        of space" rather than a number. It is also the stronger probe: it fails on a
        bucket that does not exist *and* on a key pair that may not read it.
        """
        client = await self._connected_client()
        try:
            await client.list_objects_v2(Bucket=self._bucket, MaxKeys=1)
        except (ClientError, BotoCoreError) as exc:
            raise self._failure("be reached", "for error report packages", exc) from exc

    async def aclose(self) -> None:
        self._closed = True
        await self._exit_stack.aclose()
        self._client = None
