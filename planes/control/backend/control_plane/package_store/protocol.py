"""What every package store can do, and what it says when it cannot (docs/architecture/error-reports.md, "Storage on the control plane").

One interface, two implementations, and no third: `S3PackageStore` in production and
`MemoryPackageStore` in unit tests. A local-directory implementation is
deliberately absent -- keeping one would keep a control-plane backend instance's data
directory alive, which is the whole point of moving these bytes out.

Every failure raised here carries the complete reason an operator can act on: what the
store was asked to do, which package file, which endpoint and bucket, and the object
storage error code and message (CLAUDE.md error transparency). The access key and the
secret key are never part of a message.
"""

import uuid
from collections.abc import AsyncIterator
from pathlib import Path, PurePosixPath
from typing import Protocol, runtime_checkable


# Top-level object-storage prefixes are constants so each durable object type has one
# explicit namespace. Add future object types beside this one rather than putting their
# keys at the bucket root.
ERROR_REPORTS_OBJECT_STORAGE_PREFIX = "error-reports"


def package_file_key(error_report_id: str, name: str) -> str:
    """The one key an error report package file is stored under (error-reports.md, "Storage on the control plane").

    `error-reports/<error_report_id>/<name>`, where `name` is the file's path inside the
    package. One function so nothing else concatenates, and so the prefix a package is
    listed and deleted by is derived from the same string.

    Both components are validated here, at the one construction point every store
    implementation and every presigned URL share: the id must be the UUID every error
    report id is, and the name must be a plain package-relative path. Ids and names
    arrive from outside this process -- an involved object's id, a file a collector
    staged -- and a crafted one (`..` segments, an absolute path, a separator tricks)
    must be refused here, where refusing it protects every caller at once, rather than
    trusted at each.
    """
    _require_error_report_id(error_report_id)
    _require_package_relative_name(name)
    return f"{package_prefix(error_report_id)}{name}"


def package_prefix(error_report_id: str) -> str:
    """Every package file of one error report, and nothing of any other object."""
    _require_error_report_id(error_report_id)
    return f"{ERROR_REPORTS_OBJECT_STORAGE_PREFIX}/{error_report_id}/"


def _require_error_report_id(error_report_id: str) -> None:
    """The id must be the UUID every error report id is (`new_error_report_id`)."""
    try:
        if not isinstance(error_report_id, uuid.UUID):
            uuid.UUID(error_report_id)
    except (ValueError, AttributeError, TypeError) as parse_error:
        raise PackageStoreError(
            f"the error report id {error_report_id!r} is not the id shape every "
            f"error report has, so no package file can be stored under it "
            f"({parse_error})"
        ) from parse_error


def _require_package_relative_name(name: str) -> None:
    """A plain package-relative path: no absolute path, no parent escape, no
    backslash, and never empty."""
    if not name:
        raise PackageStoreError("a package file name cannot be empty")
    if "\\" in name:
        raise PackageStoreError(
            f"the package file name {name!r} contains a backslash, which no "
            "package-relative path does"
        )
    path = PurePosixPath(name)
    if path.is_absolute() or ".." in path.parts:
        raise PackageStoreError(
            f"the package file name {name!r} is not a path inside the package: "
            "it must be relative and stay inside it, with no parent directory"
        )


class PackageStoreError(RuntimeError):
    """The package store could not do what it was asked, and this is the whole reason."""


class PackageFileNotFound(PackageStoreError):
    """The store holds no package file under that name.

    Its own class because it is the one failure a caller acts on differently: a download
    leaves the file out of the zip and says so, and the detail view shows the operator
    why the stack trace is not there instead of an empty box.
    """


@runtime_checkable
class PackageStore(Protocol):
    """Where the bytes of error report packages live.

    `open_file` is written without `async` on purpose: it is an **async generator**, so
    calling it returns the iterator without an await, which is what `async for` needs.
    The implementations declare it `async def ... -> AsyncIterator[bytes]` with `yield`,
    which is the same thing spelled the way Python spells an async generator function.
    """

    async def put_file(self, error_report_id: str, name: str, source: Path) -> int:
        """Store one package file from a path; returns the bytes stored."""
        ...

    async def put_bytes(self, error_report_id: str, name: str, data: bytes) -> int:
        """Store one package file from memory; returns the bytes stored."""
        ...

    def open_file(self, error_report_id: str, name: str) -> AsyncIterator[bytes]:
        """Read one package file back in bounded chunks."""
        ...

    async def read_text(self, error_report_id: str, name: str, *, limit: int) -> str:
        """The first `limit` bytes of one package file, decoded as UTF-8."""
        ...

    async def list_names(self, error_report_id: str) -> list[str]:
        """The names this store holds for one package, sorted.

        Used by eviction and by the migration of package 2. `package_files` in PostgreSQL
        is what the operator surface reads (error-reports.md, "Storage on the control plane"); the bucket is never listed
        to answer a UI request.
        """
        ...

    async def list_names_with_sizes(self, error_report_id: str) -> dict[str, int]:
        """The same names with the bytes each one holds; one listing instead of two."""
        ...

    async def delete_package(self, error_report_id: str) -> int:
        """Delete every package file of one report; returns the bytes freed."""
        ...

    async def check_reachable(self) -> None:
        """Raise `PackageStoreError` with the complete reason if this store is unusable."""
        ...

    async def aclose(self) -> None:
        """Release the connections this store holds. Deterministic, per CLAUDE.md."""
