"""Copy the stored files from Garage, the object storage of releases before RustFS.

A one-time service of the release's own start (``object-storage-copy`` in the compose
file), before the control plane's services: it runs however the release was started, by
an update from the Updates page, by ``onprem-ai-ctl update`` (which may be an earlier
release's program), by an install or by a restart. The compose file runs it as:

    python -m control_plane.object_storage_copy \\
        --source-endpoint-url http://garage:3900 --source-region garage \\
        --source-bucket onprem-ai-error-reports \\
        --destination-endpoint-url http://object-storage:9000 --destination-region us-east-1 \\
        --destination-bucket onprem-ai-control-plane

What one run does:

- **A machine that never ran Garage** (Garage answers, but holds no key: it was never
  set up) has nothing to copy, and the run ends at once.
- **The first run** copies every object of the source bucket into the destination
  bucket, under the same key, streamed through a scratch file (never the whole object in
  memory), checks each copy by its SHA-256, and then writes the marker object
  ``object-storage-copy/from-garage.json`` into the destination, with the time the copy
  started. An interrupted run writes no marker, so the next start copies again; an
  object already in the destination with the same content is left as it is.
- **Every later run** copies only the objects Garage changed after the marker's time:
  the files an earlier release wrote after an update went back to it. Older objects are
  never copied again, so a file the control plane deleted in the new store (error report
  eviction, a catalog revision it dropped) stays deleted. The marker then moves to this
  run's start.

Nothing is deleted from either store, and the control plane's services start only after
this run ended well, so nothing writes to either store while it copies. The same access
key pair, the control plane's object storage secrets, signs the requests to both stores.
"""

import argparse
import asyncio
import hashlib
import json
import sys
import tempfile
from collections.abc import Callable
from datetime import UTC, datetime, timedelta
from pathlib import Path

from pydantic import BaseModel, ConfigDict

from control_plane.document_object_store import (
    DocumentObjectKeyNotFound,
    DocumentObjectStoreError,
    S3DocumentObjectStore,
)
from control_plane.redaction import redact_text

#: The marker of a finished copy, in the destination bucket.
COPY_MARKER_KEY = "object-storage-copy/from-garage.json"

#: How much earlier than a run's start the next run looks: two stores' clocks on one
#: machine agree, and an object Garage wrote during the run is copied again rather than
#: missed.
CLOCK_MARGIN = timedelta(minutes=5)

#: What Garage answers for a key it does not hold: a Garage that was never set up has no
#: key at all, which is how a machine installed with RustFS looks.
_NO_SUCH_KEY_MARKER = "No such key"


class ObjectCopyResult(BaseModel):
    """What one run did and what it found."""

    model_config = ConfigDict(extra="forbid", frozen=True, strict=True)

    #: False when the source was never set up: nothing to copy, no marker written.
    source_in_use: bool
    copied_keys: int
    unchanged_keys: int
    #: Objects older than the marker, which a later run never copies again.
    skipped_keys: int
    copied_bytes: int
    #: Keys the destination lacks or holds with other content after the copy.
    differing_keys: list[str]


async def _sha256_of(store: S3DocumentObjectStore, key: str) -> str:
    digest = hashlib.sha256()
    async for chunk in store.open_object(key):
        digest.update(chunk)
    return digest.hexdigest()


def _write_chunk(path: Path, chunk: bytes) -> None:
    with path.open("ab") as handle:
        handle.write(chunk)


async def _copy_one(
    source: S3DocumentObjectStore,
    destination: S3DocumentObjectStore,
    key: str,
    scratch_directory: Path,
) -> tuple[str, int]:
    """Copy one object through a scratch file; returns its SHA-256 and its size."""
    staged = scratch_directory / "object"
    staged.unlink(missing_ok=True)
    staged.touch()
    digest = hashlib.sha256()
    async for chunk in source.open_object(key):
        digest.update(chunk)
        await asyncio.to_thread(_write_chunk, staged, chunk)
    stored = await destination.write_object_from_file(key, staged)
    staged.unlink()
    return digest.hexdigest(), stored


async def _copied_since(destination: S3DocumentObjectStore) -> datetime | None:
    """The time from which the source's objects are still to be copied; None before the
    first copy finished."""
    try:
        marker = json.loads(await destination.read_object(COPY_MARKER_KEY))
    except DocumentObjectKeyNotFound:
        return None
    return datetime.fromisoformat(marker["copied_since"])


async def copy_from_garage(
    source: S3DocumentObjectStore,
    destination: S3DocumentObjectStore,
    *,
    say: Callable[[str], None],
    now: Callable[[], datetime] = lambda: datetime.now(UTC),
) -> ObjectCopyResult:
    """Copy, check, and move the marker; see the module's description."""
    started_at = now()
    try:
        source_keys = await source.list_keys_with_sizes_and_times("")
    except DocumentObjectStoreError as exc:
        if _NO_SUCH_KEY_MARKER in str(exc):
            say("Garage was never set up on this machine: there are no stored files to copy.")
            return ObjectCopyResult(
                source_in_use=False,
                copied_keys=0,
                unchanged_keys=0,
                skipped_keys=0,
                copied_bytes=0,
                differing_keys=[],
            )
        raise
    copied_since = await _copied_since(destination)
    if copied_since is None:
        to_copy = dict(source_keys)
        say(f"Copying the stored files from Garage: {len(to_copy)} objects "
            f"({sum(size for size, _ in to_copy.values())} bytes).")
    else:
        to_copy = {key: value for key, value in source_keys.items() if value[1] >= copied_since}
        say(f"Garage's files were copied before; {len(to_copy)} of its {len(source_keys)} "
            f"objects changed since {copied_since.isoformat()}.")
    destination_keys = await destination.list_keys_with_sizes("")
    copied_keys = unchanged_keys = copied_bytes = 0
    source_digests: dict[str, str] = {}
    with tempfile.TemporaryDirectory(prefix="object-storage-copy-") as scratch:
        scratch_directory = Path(scratch)
        for key in sorted(to_copy):
            source_digest = await _sha256_of(source, key)
            source_digests[key] = source_digest
            if destination_keys.get(key) == to_copy[key][0]:
                if await _sha256_of(destination, key) == source_digest:
                    unchanged_keys += 1
                    continue
            copied_digest, stored = await _copy_one(source, destination, key, scratch_directory)
            if copied_digest != source_digest:
                # Nothing writes to Garage while this runs; the check below names the key.
                say(f"{key} changed in Garage while it was copied")
            copied_keys += 1
            copied_bytes += stored
    differing_keys = [
        key
        for key, source_digest in source_digests.items()
        if await _sha256_of(destination, key) != source_digest
    ]
    if not differing_keys:
        marker = {
            "copied_since": (started_at - CLOCK_MARGIN).isoformat(),
            "source_bucket": source.bucket,
            "written_at": now().isoformat(),
        }
        await destination.write_object(COPY_MARKER_KEY, json.dumps(marker).encode())
    return ObjectCopyResult(
        source_in_use=True,
        copied_keys=copied_keys,
        unchanged_keys=unchanged_keys,
        skipped_keys=len(source_keys) - len(to_copy),
        copied_bytes=copied_bytes,
        differing_keys=differing_keys,
    )


def _argument_parser() -> argparse.ArgumentParser:
    parser = argparse.ArgumentParser(
        prog="python -m control_plane.object_storage_copy",
        description=(
            "Copy the stored files from Garage into the object storage of this release, "
            "check each by its SHA-256, and record the copy in the destination bucket "
            "(object-storage-copy/from-garage.json). A later run copies only what Garage "
            "changed since. Nothing is deleted from either store. The release's own "
            "start runs it before the control plane's services."
        ),
    )
    parser.add_argument("--source-endpoint-url", required=True, metavar="URL")
    parser.add_argument("--source-region", required=True, metavar="REGION")
    parser.add_argument("--source-bucket", required=True, metavar="BUCKET")
    parser.add_argument("--destination-endpoint-url", required=True, metavar="URL")
    parser.add_argument("--destination-region", required=True, metavar="REGION")
    parser.add_argument("--destination-bucket", required=True, metavar="BUCKET")
    return parser


async def _run(arguments: argparse.Namespace) -> int:
    from control_plane.config import settings

    def store(endpoint_url: str, region: str, bucket: str) -> S3DocumentObjectStore:
        return S3DocumentObjectStore(
            endpoint_url=endpoint_url,
            bucket=bucket,
            region=region,
            access_key=settings.object_storage_access_key,
            secret_key=settings.object_storage_secret_key,
        )

    if (arguments.source_endpoint_url, arguments.source_bucket) == (
        arguments.destination_endpoint_url,
        arguments.destination_bucket,
    ):
        print(
            f"The source and the destination are the same bucket ({arguments.source_bucket} "
            f"at {arguments.source_endpoint_url}); nothing to copy.",
            file=sys.stderr,
        )
        return 2
    source = store(arguments.source_endpoint_url, arguments.source_region, arguments.source_bucket)
    destination = store(
        arguments.destination_endpoint_url,
        arguments.destination_region,
        arguments.destination_bucket,
    )
    try:
        result = await copy_from_garage(
            source, destination, say=lambda line: print(line, flush=True)
        )
    except DocumentObjectStoreError as exc:
        print(f"The copy stopped: {exc}", file=sys.stderr)
        return 1
    finally:
        await source.aclose()
        await destination.aclose()
    if not result.source_in_use:
        return 0
    print(
        f"copied {result.copied_keys} objects ({result.copied_bytes} bytes); "
        f"{result.unchanged_keys} were already in the destination with the same content; "
        f"{result.skipped_keys} were copied by an earlier start."
    )
    if result.differing_keys:
        print(
            f"{len(result.differing_keys)} objects are missing in the destination or differ "
            "from the source after the copy, so the copy is not recorded and the next start "
            "copies again:",
            file=sys.stderr,
        )
        for key in result.differing_keys:
            print(f"  {redact_text(key)}", file=sys.stderr)
        return 1
    return 0


def main(argv: list[str] | None = None) -> int:
    return asyncio.run(_run(_argument_parser().parse_args(argv)))


if __name__ == "__main__":
    sys.exit(main())
