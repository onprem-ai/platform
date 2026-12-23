"""What kind of file some bytes are, read from the bytes and never from a name.

The kinds a deploy profile holds beside its text files: a logo, a sample a multipart
smoke test sends, a small data file. Bytes of no kind listed here have no media type
(None), never a guess."""

from control_plane.deploy_profile_logos import logo_media_type

#: Leading bytes that identify a format, with its registered media type.
_SIGNATURES = (
    (b"\xff\xd8\xff", "image/jpeg"),
    (b"GIF87a", "image/gif"),
    (b"GIF89a", "image/gif"),
    (b"%PDF-", "application/pdf"),
    (b"PK\x03\x04", "application/zip"),
    (b"\x1f\x8b", "application/gzip"),
    (b"fLaC", "audio/flac"),
    (b"OggS", "application/ogg"),
    (b"ID3", "audio/mpeg"),
)


def media_type_of_bytes(content: bytes) -> str | None:
    """The media type the first bytes identify; None when they identify none known here."""
    if content[:4] == b"RIFF" and content[8:12] == b"WAVE":
        return "audio/wav"
    for signature, media_type in _SIGNATURES:
        if content.startswith(signature):
            return media_type
    return logo_media_type(content)
