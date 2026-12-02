"""A deploy profile's logo: the image its catalog card shows beside its name.

The logo is a file of the profile (``display.logo``, a path relative to the profile
directory, by convention ``assets/logo.svg``), so a catalog carries its own pictures and
a copied profile keeps its logo. The control plane serves it to the browser from the
catalog revision it imported (``GET /api/v1/model-catalog/deploy-profiles/read-logo``);
the inference node never receives it.

One judgement decides whether a file can be shown, used by the deploy profile checker
(``marker.logo-file``) and by the route that serves it, so the checker never passes a
logo the route refuses: an SVG, PNG or WebP image of at most ``MAX_LOGO_BYTES``, its type
read from its first bytes, never from its file name.
"""

from __future__ import annotations

from urllib.parse import urlencode

#: The largest logo the control plane serves. A card's logo is drawn 40 pixels high; a
#: vector logo is a few kilobytes, and a larger file is a picture that belongs elsewhere.
MAX_LOGO_BYTES = 256 * 1024

#: The route the browser loads a logo from.
READ_LOGO_PATH = "/api/v1/model-catalog/deploy-profiles/read-logo"

#: The types a logo may have, by the media type it is served with.
LOGO_MEDIA_TYPES = ("image/svg+xml", "image/png", "image/webp")

_PNG_SIGNATURE = b"\x89PNG\r\n\x1a\n"
#: How far into an SVG file its root element may start: an XML declaration, comments
#: and a doctype come first in files that editors write.
_SVG_ROOT_SEARCH_BYTES = 4096
#: What an SVG file starts with, after a byte order mark and white space.
_SVG_LEADING_MARKUP = (b"<?xml", b"<!--", b"<!DOCTYPE", b"<svg")


def logo_media_type(content: bytes) -> str | None:
    """The media type of a logo's bytes, read from its content; None when it is none
    of the types a logo may have."""
    if content.startswith(_PNG_SIGNATURE):
        return "image/png"
    if len(content) >= 12 and content[:4] == b"RIFF" and content[8:12] == b"WEBP":
        return "image/webp"
    head = content[:_SVG_ROOT_SEARCH_BYTES].removeprefix(b"\xef\xbb\xbf").lstrip()
    if head.startswith(_SVG_LEADING_MARKUP) and b"<svg" in head:
        return "image/svg+xml"
    return None


def logo_problem(path: str, content: bytes | None) -> str | None:
    """Why the file ``display.logo`` names cannot be shown, or None when it can.

    ``content`` is None when the profile holds no file at ``path``."""
    if content is None:
        return logo_missing_message(path)
    if len(content) > MAX_LOGO_BYTES:
        return logo_oversize_message(path, len(content))
    if logo_media_type(content) is None:
        return logo_type_message(path)
    return None


def logo_missing_message(path: str) -> str:
    return (
        f"display.logo names the file {path!r}, which is not part of the profile, so "
        "the card shows no logo"
    )


def logo_oversize_message(path: str, size_bytes: int) -> str:
    return (
        f"display.logo names the file {path!r} of {size_bytes} bytes, more than the "
        f"{MAX_LOGO_BYTES} a logo may have, so the card shows no logo"
    )


def logo_type_message(path: str) -> str:
    return (
        f"display.logo names the file {path!r}, which is not an SVG, PNG or WebP image "
        "(read from its first bytes, whatever its name), so the card shows no logo"
    )


def shown_logo_path(logo_path: str | None, profile_files: dict[str, bytes]) -> str | None:
    """``display.logo`` when the profile's file at it can be shown, else None: what the
    catalog listing records, so no card points at a logo the route would refuse."""
    if logo_path is None or logo_problem(logo_path, profile_files.get(logo_path)) is not None:
        return None
    return logo_path


def deploy_profile_logo_url(
    model_catalog_id: str,
    deploy_profile_path: str,
    model_catalog_revision_id: str | None,
    logo_path: str | None,
) -> str | None:
    """The URL the browser loads a profile's logo from, or None when the profile names
    no logo or no catalog revision is known.

    The revision is part of the URL, so the browser keeps a logo as long as it likes: a
    new revision is a new URL."""
    if logo_path is None or model_catalog_revision_id is None:
        return None
    query = urlencode(
        {
            "model_catalog_id": model_catalog_id,
            "deploy_profile_path": deploy_profile_path,
            "model_catalog_revision_id": model_catalog_revision_id,
        }
    )
    return f"{READ_LOGO_PATH}?{query}"


__all__ = [
    "LOGO_MEDIA_TYPES",
    "MAX_LOGO_BYTES",
    "READ_LOGO_PATH",
    "deploy_profile_logo_url",
    "logo_media_type",
    "logo_missing_message",
    "logo_oversize_message",
    "logo_problem",
    "logo_type_message",
    "shown_logo_path",
]
