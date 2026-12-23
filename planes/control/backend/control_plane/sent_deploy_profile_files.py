"""A whole deploy profile sent in a request: its text files in ``files``, its binary ones
in ``files_base64``, by their path inside the profile directory. The profile check and
the deploy take the same two arguments, read the same way."""

import base64
import binascii

from fastapi import HTTPException, status

from control_plane.catalog_checksums import CatalogChecksumsError, require_safe_catalog_path

#: The bounds on files sent: a deploy profile is a marker, a compose file, a few OpenAPI
#: documents and small container files.
MAX_SENT_FILE_COUNT = 200
MAX_SENT_TOTAL_BYTES = 8 * (1 << 20)


def sent_profile_files(
    files: dict[str, str] | None, files_base64: dict[str, str] | None
) -> dict[str, bytes]:
    """The profile's files as bytes; refused (422, 413) naming the file and the reason."""
    sent: dict[str, bytes] = {path: text.encode("utf-8") for path, text in (files or {}).items()}
    for path, encoded in (files_base64 or {}).items():
        if path in sent:
            raise _refused(f"{path!r} is in files and in files_base64; send each file once")
        try:
            sent[path] = base64.b64decode(encoded, validate=True)
        except binascii.Error as error:
            raise _refused(
                f"files_base64[{path!r}] is not base64 ({error}); encode the file's bytes"
            ) from error
    for path in sent:
        try:
            require_safe_catalog_path(path, context="The deploy profile sent")
        except CatalogChecksumsError as error:
            raise _refused(str(error)) from error
    total = sum(len(data) for data in sent.values())
    if len(sent) > MAX_SENT_FILE_COUNT or total > MAX_SENT_TOTAL_BYTES:
        raise HTTPException(
            status_code=status.HTTP_413_CONTENT_TOO_LARGE,
            detail=(
                f"The deploy profile sent has {len(sent)} files and {total} bytes; at most "
                f"{MAX_SENT_FILE_COUNT} files and {MAX_SENT_TOTAL_BYTES} bytes can be sent. "
                "Send the profile's own directory only."
            ),
        )
    return sent


def _refused(reason: str) -> HTTPException:
    return HTTPException(status_code=status.HTTP_422_UNPROCESSABLE_CONTENT, detail=reason)
