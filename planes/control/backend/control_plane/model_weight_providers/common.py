"""What every model weight provider shares: the rules interface, the selection digest,
the directory-name check, and the display shape."""

import hashlib
from typing import Any, Protocol

from pydantic import BaseModel, ConfigDict

from onprem_ai.platform.v1 import inference_management_pb2 as pb

# Joins the parts of a model weights cache key.
ID_SEPARATOR = "--"
# Characters of a commit or a selection digest in a key: Git's short hash length.
SHORT_HASH_LENGTH = 7
# The longest directory name every supported filesystem accepts.
MAX_DIRECTORY_NAME_BYTES = 255


class ModelWeightDetail(BaseModel):
    """One labeled fact behind a model weight's id, for people: "Commit", "Files"."""

    model_config = ConfigDict(extra="forbid", strict=True)

    label: str
    value: str


class ModelWeightDisplay(BaseModel):
    """How people see one model weight: the organization that publishes it (None when
    the provider names none), a short title for lists, and the facts its model weights
    cache key encodes (commit, file selection, the key itself) for a details view."""

    model_config = ConfigDict(extra="forbid", strict=True)

    org: str | None
    title: str
    details: list[ModelWeightDetail]


class ModelWeightProviderRules(Protocol):
    """One provider's rules for its sources."""

    @property
    def name(self) -> str:
        """The provider directory name, as persisted and sent to the node."""
        ...

    def model_weights_cache_key(self, source: Any) -> str:
        """Derive the key; raises ``ValueError`` with the complete reason."""
        ...

    def display(self, source: Any) -> ModelWeightDisplay:
        """How people see the weight."""
        ...

    def to_protobuf(self, source: Any) -> pb.CachedFileSetSource:
        """The source as the desired state sends it."""
        ...


def validate_relative_paths(values: list[str] | None) -> list[str] | None:
    """Selected paths are relative paths inside the repository."""
    if values is None:
        return None
    seen: set[str] = set()
    for value in values:
        if (
            not value
            or value != value.strip()
            or value.startswith("/")
            or "\\" in value
            or any(ord(character) < 32 or ord(character) == 127 for character in value)
            or any(part in {"", ".", ".."} or part.startswith(".") for part in value.split("/"))
        ):
            raise ValueError(
                f"File path {value!r} must be a relative path using '/' separators, without "
                "empty, '.', '..' or hidden components, control characters, or surrounding spaces"
            )
        if value in seen:
            raise ValueError(f"File path {value!r} is selected twice")
        seen.add(value)
    return values


def selection_part(files: list[str] | None) -> str:
    """``--sel-<7 hex>`` for a selection, ``""`` for the whole repository: the start of
    the SHA-256 of the selected paths, sorted and joined with newlines, so the order of
    the list does not change the id. An empty selection has its own digest."""
    if files is None:
        return ""
    digest = hashlib.sha256("\n".join(sorted(files)).encode("utf-8")).hexdigest()
    return f"{ID_SEPARATOR}sel-{digest[:SHORT_HASH_LENGTH]}"


def check_directory_name(key: str) -> str:
    """Refuse a model weights cache key no filesystem can hold as a directory name or that
    could escape the provider directory; the same rule the inference node applies."""
    size = len(key.encode("utf-8"))
    if size > MAX_DIRECTORY_NAME_BYTES:
        raise ValueError(
            f"The model weights cache key {key!r} has {size} bytes, more than the "
            f"{MAX_DIRECTORY_NAME_BYTES} a directory name may have; use a shorter repository name"
        )
    if (
        not key
        or key != key.strip()
        or "/" in key
        or "\\" in key
        or key.startswith(".")
        or any(ord(character) < 32 or ord(character) == 127 for character in key)
    ):
        raise ValueError(
            f"The model weights cache key {key!r} is not one directory name: it must not be "
            "empty, contain '/' or '\\', start with '.', contain control characters, or have "
            "surrounding spaces"
        )
    return key


def selection_details(files: list[str] | None) -> list[ModelWeightDetail]:
    """The file selection as people read it."""
    if files is None:
        return [ModelWeightDetail(label="Files", value="Every file of the repository")]
    if not files:
        return [ModelWeightDetail(label="Files", value="No files selected")]
    count = len(files)
    return [ModelWeightDetail(label="Files", value=f"{count} selected file{'s' if count != 1 else ''}")]


def file_selection_to_protobuf(files: list[str] | None) -> pb.FileSelection | None:
    if files is None:
        return None
    return pb.FileSelection(files=files)
