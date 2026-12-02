"""A minimal S3-compatible object storage server, in this process, for tests.

It answers exactly the requests `S3PackageStore` and `S3DocumentObjectStore` make and
nothing else: `PutObject`, `GetObject` (whole, or one `bytes=<first>-<last>` range),
`DeleteObject`, `DeleteObjects`, `ListObjectsV2` -- which is also the
reachability probe -- and the three calls of a multipart store. It is built on Starlette
and uvicorn, which the control plane already depends on, so no test-only server dependency
is added.

It does **not** verify the SigV4 signature: it is a store, not an authorization test
double. What it proves is that the store's requests and the parsing of their answers are
right; that the credentials are right is proven against a real RustFS by the gated tests
in `test_package_store_s3.py`.

It also ignores every request **header**, and one consequence belongs in the Task 5 report
rather than in a surprise: botocore 1.43 computes a flexible checksum for every `PutObject`
and `UploadPart` by default and sends `x-amz-checksum-crc32` with
`x-amz-sdk-checksum-algorithm`. This fake drops them on the floor, so nothing here proves
that the real store accepts, verifies or rejects them. Only the gated run against RustFS
does. If RustFS ever refuses those headers, the fix is a `request_checksum_calculation`
setting on the client's `Config`, and the gated run is what will say so.

The refusal methods below are how a test provokes a failure. Each one names the request it
refuses, so a test reads as the failure it is arranging.
"""

import asyncio
import logging
import re
from collections.abc import AsyncIterator
from xml.sax.saxutils import escape

import uvicorn
from starlette.applications import Starlette
from starlette.requests import Request
from starlette.responses import Response, StreamingResponse
from starlette.routing import Route

XMLNS = "http://s3.amazonaws.com/doc/2006-03-01/"


class FakeObjectStorage:
    """One bucket, held in a dictionary, served over HTTP on an ephemeral port."""

    def __init__(self, *, bucket: str) -> None:
        self.bucket = bucket
        self.package_files: dict[str, bytes] = {}
        #: A key's last-modified time as listings report it; a key not named here answers
        #: 2026-09-07T10:00:00Z.
        self.last_modified: dict[str, str] = {}
        self.multipart: dict[str, dict[int, bytes]] = {}
        self.refuse_with: tuple[int, str, str] | None = None
        self.refuse_deletes_with: tuple[int, str, str] | None = None
        self.refuse_part_upload: tuple[int, tuple[int, str, str]] | None = None
        self.refuse_abandonment_with: tuple[int, str, str] | None = None
        #: package file key -> (code, message), reported per key inside a 200 `DeleteResult`.
        self.deletion_failures: dict[str, tuple[str, str]] = {}
        #: A package file key whose download stops halfway through the declared length.
        self.cut_short_key: str | None = None
        #: How many package files this store accepts before `refuse_with` starts applying,
        #: or `None` for "from the very next request".
        self.refuse_after_uploads: int | None = None
        #: Package files stored so far, so "refuse after N" is a count and not a timing.
        self.stored_uploads = 0
        self._next_upload = 0

    def refuse_every_request(self, *, status: int, code: str, message: str) -> None:
        """Answer everything with one object storage error, for the failure-path tests."""
        self.refuse_with = (status, code, message)

    def refuse_after_this_many_uploads(
        self, uploads: int, *, status: int, code: str, message: str
    ) -> None:
        """Store the next ``uploads`` package files, then refuse everything after them.

        A count rather than a delay, so a test that stops a collection halfway names the
        exact file it stops at and says the same thing on every machine.
        """
        self.refuse_after_uploads = uploads
        self.refuse_with = (status, code, message)

    def refuse_the_delete_request(self, *, status: int, code: str, message: str) -> None:
        """Refuse only `POST ?delete`, so the listing `delete_package` does first succeeds."""
        self.refuse_deletes_with = (status, code, message)

    def fail_the_deletion_of(self, key: str, *, code: str, message: str) -> None:
        """Report one key as failed inside an otherwise successful `DeleteObjects`.

        This is the answer that matters most and is easiest to miss: `DeleteObjects`
        answers **200** and puts the per-key refusals in `<Error>` elements of the same
        document as the deletions.
        """
        self.deletion_failures[key] = (code, message)

    def refuse_the_upload_of_part(
        self, part_number: int, *, status: int, code: str, message: str
    ) -> None:
        """Refuse one part of a multipart store, leaving the upload begun but unfinished."""
        self.refuse_part_upload = (part_number, (status, code, message))

    def refuse_the_abandonment_of_parts(
        self, *, status: int, code: str, message: str
    ) -> None:
        """Refuse `AbortMultipartUpload`, so the parts stay in the bucket as an orphan."""
        self.refuse_abandonment_with = (status, code, message)

    def cut_the_download_short(self, key: str) -> None:
        """Send half of one package file under a full `Content-Length`, then stop.

        A store that dies mid-body, which is the failure a bounded streaming read has to
        survive without letting a transport exception escape.
        """
        self.cut_short_key = key

    def build_app(self) -> Starlette:
        return Starlette(
            routes=[
                Route("/{bucket}", self._bucket, methods=["GET", "HEAD", "POST"]),
                Route(
                    "/{bucket}/{key:path}",
                    self._package_file,
                    methods=["GET", "HEAD", "PUT", "POST", "DELETE"],
                ),
            ]
        )

    def _error(self, status: int, code: str, message: str, key: str = "") -> Response:
        body = (
            f'<?xml version="1.0" encoding="UTF-8"?><Error><Code>{code}</Code>'
            f"<Message>{escape(message)}</Message><Key>{escape(key)}</Key>"
            f"<BucketName>{escape(self.bucket)}</BucketName></Error>"
        )
        return Response(body, status_code=status, media_type="application/xml")

    async def _refusal(self, request: Request) -> Response | None:
        """The one error this fake was told to answer with, or ``None``.

        The request body is read even though the answer does not need it. A refusal that
        answers a `PutObject` without reading what was being sent leaves the rest of the
        upload in the socket, and the next request on that reused connection is parsed out
        of the leftovers -- which arrives at the client as an unexplained HTTP 400 instead
        of the object storage error the test is asserting.
        """
        if self.refuse_with is None:
            return None
        if (
            self.refuse_after_uploads is not None
            and self.stored_uploads < self.refuse_after_uploads
        ):
            return None
        await request.body()
        status, code, message = self.refuse_with
        return self._error(status, code, message)

    async def _bucket(self, request: Request) -> Response:
        refusal = await self._refusal(request)
        if refusal is not None:
            return refusal
        if request.path_params["bucket"] != self.bucket:
            return self._error(404, "NoSuchBucket", "The specified bucket does not exist")
        if request.method in ("GET", "HEAD") and "list-type" in request.query_params:
            prefix = request.query_params.get("prefix", "")
            names = sorted(key for key in self.package_files if key.startswith(prefix))
            contents = "".join(
                f"<Contents><Key>{escape(name)}</Key>"
                f"<Size>{len(self.package_files[name])}</Size>"
                f"<LastModified>{self.last_modified.get(name, '2026-09-07T10:00:00.000Z')}</LastModified>"
                f'<ETag>"{len(self.package_files[name])}"</ETag>'
                f"<StorageClass>STANDARD</StorageClass></Contents>"
                for name in names
            )
            body = (
                f'<?xml version="1.0" encoding="UTF-8"?>'
                f'<ListBucketResult xmlns="{XMLNS}"><Name>{escape(self.bucket)}</Name>'
                f"<Prefix>{escape(prefix)}</Prefix><KeyCount>{len(names)}</KeyCount>"
                f"<MaxKeys>1000</MaxKeys><IsTruncated>false</IsTruncated>{contents}"
                f"</ListBucketResult>"
            )
            return Response(body, media_type="application/xml")
        if request.method == "POST" and "delete" in request.query_params:
            if self.refuse_deletes_with is not None:
                status, code, message = self.refuse_deletes_with
                return self._error(status, code, message)
            payload = (await request.body()).decode("utf-8")
            answers = []
            for key in re.findall(r"<Key>(.*?)</Key>", payload, re.DOTALL):
                failure = self.deletion_failures.get(key)
                if failure is not None:
                    code, message = failure
                    answers.append(
                        f"<Error><Key>{escape(key)}</Key><Code>{escape(code)}</Code>"
                        f"<Message>{escape(message)}</Message></Error>"
                    )
                    continue
                self.package_files.pop(key, None)
                answers.append(f"<Deleted><Key>{escape(key)}</Key></Deleted>")
            body = (
                f'<?xml version="1.0" encoding="UTF-8"?><DeleteResult xmlns="{XMLNS}">'
                + "".join(answers)
                + "</DeleteResult>"
            )
            return Response(body, media_type="application/xml")
        return Response(status_code=200)

    async def _package_file(self, request: Request) -> Response:
        refusal = await self._refusal(request)
        if refusal is not None:
            return refusal
        if request.path_params["bucket"] != self.bucket:
            return self._error(404, "NoSuchBucket", "The specified bucket does not exist")
        key = request.path_params["key"]
        query = request.query_params
        if request.method == "POST" and "uploads" in query:
            self._next_upload += 1
            upload_id = f"upload-{self._next_upload}"
            self.multipart[upload_id] = {}
            body = (
                f'<?xml version="1.0" encoding="UTF-8"?>'
                f'<InitiateMultipartUploadResult xmlns="{XMLNS}">'
                f"<Bucket>{escape(self.bucket)}</Bucket><Key>{escape(key)}</Key>"
                f"<UploadId>{upload_id}</UploadId></InitiateMultipartUploadResult>"
            )
            return Response(body, media_type="application/xml")
        if request.method == "PUT" and "uploadId" in query:
            part_number = int(query["partNumber"])
            if (
                self.refuse_part_upload is not None
                and self.refuse_part_upload[0] == part_number
            ):
                # Read the part before refusing it. A store that answers while the client
                # is still sending leaves that client writing into a socket nobody is
                # draining, and the call then ends on the read timeout -- sixty seconds
                # per test -- instead of on the refusal the test is about.
                await request.body()
                status, code, message = self.refuse_part_upload[1]
                return self._error(status, code, message, key)
            self.multipart[query["uploadId"]][part_number] = await request.body()
            return Response(status_code=200, headers={"ETag": f'"part-{part_number}"'})
        if request.method == "POST" and "uploadId" in query:
            parts = self.multipart.pop(query["uploadId"], {})
            self.package_files[key] = b"".join(parts[number] for number in sorted(parts))
            self.stored_uploads += 1
            body = (
                f'<?xml version="1.0" encoding="UTF-8"?>'
                f'<CompleteMultipartUploadResult xmlns="{XMLNS}">'
                f"<Location>/{escape(self.bucket)}/{escape(key)}</Location>"
                f"<Bucket>{escape(self.bucket)}</Bucket><Key>{escape(key)}</Key>"
                f'<ETag>"complete"</ETag></CompleteMultipartUploadResult>'
            )
            return Response(body, media_type="application/xml")
        if request.method == "DELETE" and "uploadId" in query:
            if self.refuse_abandonment_with is not None:
                status, code, message = self.refuse_abandonment_with
                return self._error(status, code, message, key)
            self.multipart.pop(query["uploadId"], None)
            return Response(status_code=204)
        if request.method == "PUT":
            self.package_files[key] = await request.body()
            self.stored_uploads += 1
            return Response(status_code=200, headers={"ETag": '"stored"'})
        if request.method in ("GET", "HEAD"):
            stored = self.package_files.get(key)
            if stored is None:
                return self._error(404, "NoSuchKey", "The specified key does not exist.", key)
            if key == self.cut_short_key:
                return self._half_a_package_file(stored)
            byte_range = request.headers.get("range")
            if byte_range is not None:
                return self._byte_range(stored, byte_range, key)
            return Response(stored, media_type="application/octet-stream")
        if request.method == "DELETE":
            self.package_files.pop(key, None)
            return Response(status_code=204)
        return self._error(405, "MethodNotAllowed", "This fake serves a package store", key)

    def _byte_range(self, stored: bytes, byte_range: str, key: str) -> Response:
        """`bytes=<first>-<last>` as S3 answers it: 206 with the slice, 416 past the end."""
        matched = re.fullmatch(r"bytes=(\d+)-(\d+)", byte_range)
        if matched is None:
            return self._error(400, "InvalidArgument", f"Unsupported range {byte_range}", key)
        first, last = int(matched.group(1)), int(matched.group(2))
        if first >= len(stored):
            return self._error(
                416, "InvalidRange", "The requested range is not satisfiable", key
            )
        last = min(last, len(stored) - 1)
        return Response(
            stored[first : last + 1],
            status_code=206,
            media_type="application/octet-stream",
            headers={"content-range": f"bytes {first}-{last}/{len(stored)}"},
        )

    def _half_a_package_file(self, stored: bytes) -> StreamingResponse:
        """The first half of a package file under the full `Content-Length`, then silence.

        uvicorn closes the connection when the body runs out early, which is what the
        client sees when a store dies mid-download.
        """

        async def half() -> AsyncIterator[bytes]:
            yield stored[: len(stored) // 2]

        return StreamingResponse(
            half(),
            media_type="application/octet-stream",
            headers={"content-length": str(len(stored))},
        )


class RunningFakeObjectStorage:
    """The fake, listening on an ephemeral port of the loopback interface.

    An async context manager rather than a fixture so the collector tests -- which start
    a child process that must reach it -- can hold it open across a subprocess call.
    """

    def __init__(self, *, bucket: str) -> None:
        self.storage = FakeObjectStorage(bucket=bucket)
        self._server: uvicorn.Server | None = None
        self._task: asyncio.Task[None] | None = None
        self._access_log_propagated: bool | None = None
        self._access_log_handlers: list[logging.Handler] = []
        self.endpoint_url = ""

    async def __aenter__(self) -> "RunningFakeObjectStorage":
        # `access_log=False` makes `uvicorn.Config` empty this process's `uvicorn.access`
        # handlers and turn its propagation off -- permanently, because nothing turns it
        # back on when the server stops. The fake serves requests; it does not own this
        # process's logging, so what it changes it puts back in `__aexit__`.
        access_logger = logging.getLogger("uvicorn.access")
        self._access_log_propagated = access_logger.propagate
        self._access_log_handlers = list(access_logger.handlers)
        # `log_config=None` and no `log_level`: constructing a `uvicorn.Config` otherwise
        # runs `dictConfig` over this process's logging, which pins `uvicorn.error` to
        # WARNING and stops it propagating -- and every later test that reads that logger
        # through `caplog` would then see nothing. The fake serves requests; it does not
        # own this process's logging.
        self._server = uvicorn.Server(
            uvicorn.Config(
                self.storage.build_app(),
                host="127.0.0.1",
                port=0,
                log_config=None,
                access_log=False,
            )
        )
        self._task = asyncio.create_task(self._server.serve())
        try:
            while not self._server.started:
                if self._task.done():
                    # Whatever stopped it before it listened is the reason the test needs;
                    # `result()` re-raises it. Waiting for `started` forever would hide it.
                    self._task.result()
                    raise RuntimeError(
                        "The fake object storage server stopped before it began listening."
                    )
                await asyncio.sleep(0.01)
            port = self._server.servers[0].sockets[0].getsockname()[1]
        except BaseException:
            # `__aexit__` never runs for a context manager whose `__aenter__` raised, so
            # the logging this changed above is put back here instead. The failure itself
            # is what the caller must see, so it goes straight back out.
            self._restore_access_logging()
            self._server.should_exit = True
            await asyncio.gather(self._task, return_exceptions=True)
            raise
        self.endpoint_url = f"http://127.0.0.1:{port}"
        return self

    def _restore_access_logging(self) -> None:
        """Give this process's `uvicorn.access` logger back what the server took."""
        if self._access_log_propagated is None:
            return
        access_logger = logging.getLogger("uvicorn.access")
        access_logger.propagate = self._access_log_propagated
        access_logger.handlers = self._access_log_handlers
        self._access_log_propagated = None

    async def __aexit__(self, exception_type, *_rest) -> None:
        self._restore_access_logging()
        if self._server is not None:
            self._server.should_exit = True
        if self._task is None:
            return
        if exception_type is not None:
            # A failure is already on its way out and it is the interesting one; do not
            # replace it with whatever the server did while it was being torn down.
            await asyncio.gather(self._task, return_exceptions=True)
            return
        # Nothing else failed, so a server that died has to say so rather than be dropped.
        await self._task


#: The bucket every test of this backend's own collection path uses. It is the default of
#: `OBJECT_STORAGE_BUCKET`, so a test reads like the deployment it stands for.
COLLECTOR_TEST_BUCKET = "onprem-ai-control-plane"
#: Never a real credential, and asserted absent from every message a test provokes.
TEST_ACCESS_KEY = "GKtestaccesskey"
TEST_SECRET_KEY = "test-secret-key"
