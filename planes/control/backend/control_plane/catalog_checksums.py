"""A catalog revision's SHA256SUMS: the checksum of every file, in ``sha256sum`` format.

Every revision stores one at its root, written at import beside the files it lists:
one line per file, ``<64 lowercase hex>  <path>``, sorted by path -- exactly what GNU
``sha256sum`` writes and ``sha256sum -c SHA256SUMS`` checks, and the format model weight
directories already carry. A push compares the pusher's list with the current
revision's to learn which files changed and which it must upload
(``docs/architecture/catalogs.md``, "Pushing a local directory").

The revision id of a pushed or built-in catalog is the tree digest over the same
values (``control_plane.tree_digest``), so the list and the id can never disagree.
"""

import hashlib
import re

from control_plane.document_object_store import CATALOG_FILE_PATH_MAX_BYTES

#: The file at a revision's root; a catalog may not hold a file of its own by this name.
SHA256SUMS_FILENAME = "SHA256SUMS"
_LINE = re.compile(r"^([0-9a-f]{64}) [ *](.+)$")


class CatalogChecksumsError(Exception):
    """A SHA256SUMS list cannot be read; the message names the line and the fix."""


def catalog_checksums(files: dict[str, bytes]) -> dict[str, str]:
    """Every file's SHA-256, lowercase hex, by path."""
    return {path: hashlib.sha256(data).hexdigest() for path, data in files.items()}


def render_sha256sums(checksums: dict[str, str]) -> bytes:
    """The SHA256SUMS bytes for these checksums, sorted by path as sha256sum lists them
    when given sorted paths."""
    return "".join(f"{checksums[path]}  {path}\n" for path in sorted(checksums)).encode("utf-8")


def parse_sha256sums(data: bytes, *, context: str) -> dict[str, str]:
    """The checksums a SHA256SUMS lists, by path; refuses anything ``sha256sum`` would
    not have written, a path listed twice, and an unsafe path, naming the line."""
    try:
        text = data.decode("utf-8")
    except UnicodeDecodeError as exc:
        raise CatalogChecksumsError(f"{context} is not UTF-8 text: {exc}.") from exc
    checksums: dict[str, str] = {}
    for number, line in enumerate(text.splitlines(), start=1):
        if not line:
            continue
        match = _LINE.match(line)
        if match is None:
            raise CatalogChecksumsError(
                f"{context} line {number} is not '<64 lowercase hex digits>  <path>', the "
                "format sha256sum writes; generate the list with sha256sum."
            )
        checksum, path = match.groups()
        require_safe_catalog_path(path, context=f"{context} line {number}")
        if path in checksums:
            raise CatalogChecksumsError(f"{context} lists {path!r} twice (line {number}).")
        checksums[path] = checksum
    return checksums


def require_safe_catalog_path(path: str, *, context: str) -> str:
    """A path a catalog file may have: relative, slash-separated, no '.' or '..' parts,
    no backslash, short enough for its object storage key, and never the revision's own
    SHA256SUMS."""
    parts = path.split("/")
    if (
        not path
        or path.startswith("/")
        or "\\" in path
        or "\0" in path
        or any(part in ("", ".", "..") for part in parts)
    ):
        raise CatalogChecksumsError(
            f"{context} names the path {path!r}, which is not a relative path inside the "
            "catalog: no leading '/', no '.' or '..' parts, no backslashes."
        )
    length = len(path.encode("utf-8"))
    if length > CATALOG_FILE_PATH_MAX_BYTES:
        raise CatalogChecksumsError(
            f"{context} names the path {path[:120]!r}... of {length} bytes, more than the "
            f"{CATALOG_FILE_PATH_MAX_BYTES} a catalog file's path can have: the control "
            "plane stores each file under its path, and object storage refuses a longer "
            "name. Shorten the directory names or the file's name."
        )
    if path == SHA256SUMS_FILENAME:
        raise CatalogChecksumsError(
            f"{context} names a file {SHA256SUMS_FILENAME} at the catalog's root. That name "
            "is the catalog revision's own list of checksums; rename the file."
        )
    return path


__all__ = [
    "SHA256SUMS_FILENAME",
    "CatalogChecksumsError",
    "catalog_checksums",
    "parse_sha256sums",
    "render_sha256sums",
    "require_safe_catalog_path",
]
