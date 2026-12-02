"""Filesystem-backed operator documentation: frontmatter parsing and tree reading.

Pure module (stdlib + pydantic only, no FastAPI, no DI) over the ``docs_content/``
tree. Tree layout: ``docs_content/<group>/<file>.md``, with a ``README.md`` per
group directory holding the group's label/order/description frontmatter.
``README.md`` files are group metadata, never listed as documents.

The tree ships in the backend image and is the one source of truth for operator
documentation. ``control_plane.docs`` serves it to the Documentation page, and the
secrets-documentation test reads it through this same module (every secret the
deployment must provide is documented there, and the test pins that).

A document may name a live view in its ``live`` frontmatter field (``LIVE_VIEWS``):
the page then draws that view, built from the running control plane, below the
document's markdown. Facts that change with the code -- the control plane's
operations -- are read from the code, never copied into a document.
"""

import re
from pathlib import Path

from pydantic import BaseModel

# One level up: control_plane/docs_content.py -> docs_content/
DOCS_CONTENT_DIR = Path(__file__).resolve().parents[1] / "docs_content"

_FRONTMATTER_PATTERN = re.compile(r"^---\r?\n([\s\S]*?)\r?\n---\r?\n?([\s\S]*)$")

GROUP_README_NAME = "README.md"
DEFAULT_ORDER = 999


#: The live views a document may name in its ``live`` frontmatter field. A live
#: document is authored like any other -- its title, order and description in
#: frontmatter, its introduction in markdown -- and the Documentation page draws
#: the named view, built from the running control plane, below its body.
LIVE_VIEWS = frozenset({"operator-surfaces"})


class DocumentSummary(BaseModel):
    """One markdown document's listing entry (no content)."""

    file: str
    title: str
    order: int
    description: str
    #: The live view the page draws below the body; None for a plain document.
    live: str | None = None


class DocsGroup(BaseModel):
    """One docs group (directory) with its document listing."""

    name: str
    label: str
    order: int
    description: str
    documents: list[DocumentSummary]


class DocumentContent(BaseModel):
    """A full document: frontmatter fields plus the stripped markdown body."""

    group: str
    file: str
    title: str
    description: str
    content: str
    live: str | None = None


def _live_view(fields: dict[str, str], document_path: Path) -> str | None:
    """The document's live view, checked against the ones that exist: a name no view
    answers to is an authoring error, refused where it is made."""
    live = fields.get("live")
    if live is None:
        return None
    if live not in LIVE_VIEWS:
        raise ValueError(
            f"docs document '{document_path.parent.name}/{document_path.name}' names the "
            f"live view {live!r}, which does not exist; the live views are "
            f"{', '.join(sorted(LIVE_VIEWS))}"
        )
    return live


def parse_frontmatter(text: str) -> tuple[dict[str, str], str]:
    """Split markdown into (frontmatter fields, body).

    Values may contain colons (only the first ':' separates the key).
    Text without a frontmatter block returns ({}, text) unchanged.
    """
    match = _FRONTMATTER_PATTERN.match(text)
    if not match:
        return {}, text
    fields: dict[str, str] = {}
    for line in match.group(1).splitlines():
        key, separator, value = line.partition(":")
        if separator:
            fields[key.strip()] = value.strip()
    return fields, match.group(2)


def _validate_plain_name(value: str, param_name: str) -> None:
    """Reject path separators and dot-prefixes -- flat names only."""
    if "/" in value or "\\" in value or value.startswith("."):
        raise ValueError(f"{param_name} must be a plain name, got: {value!r}")


def _document_summary_from_file(document_path: Path) -> DocumentSummary:
    fields, _body = parse_frontmatter(document_path.read_text(encoding="utf-8"))
    return DocumentSummary(
        file=document_path.name,
        title=fields.get("title", document_path.stem),
        order=int(fields.get("order", DEFAULT_ORDER)),
        description=fields.get("description", ""),
        live=_live_view(fields, document_path),
    )


def list_docs_groups(docs_dir: Path, group: str | None = None) -> list[DocsGroup]:
    """List docs groups (optionally one) with their document summaries.

    Fails loudly (ValueError) when a group directory is missing its
    README.md or the README lacks label/description -- incomplete group
    metadata is an authoring error, not something to paper over.
    """
    if group is not None:
        _validate_plain_name(group, "group")
    groups: list[DocsGroup] = []
    for group_dir in sorted(path for path in docs_dir.iterdir() if path.is_dir()):
        if group is not None and group_dir.name != group:
            continue
        readme_path = group_dir / GROUP_README_NAME
        if not readme_path.is_file():
            raise ValueError(f"docs group '{group_dir.name}' is missing {GROUP_README_NAME}")
        readme_fields, _ = parse_frontmatter(readme_path.read_text(encoding="utf-8"))
        for required_field in ("label", "description"):
            if required_field not in readme_fields:
                raise ValueError(
                    f"docs group '{group_dir.name}' {GROUP_README_NAME} frontmatter "
                    f"is missing '{required_field}'"
                )
        documents = sorted(
            (
                _document_summary_from_file(document_path)
                for document_path in sorted(group_dir.glob("*.md"))
                if document_path.name != GROUP_README_NAME
            ),
            key=lambda summary: summary.order,
        )
        groups.append(
            DocsGroup(
                name=group_dir.name,
                label=readme_fields["label"],
                order=int(readme_fields.get("order", DEFAULT_ORDER)),
                description=readme_fields["description"],
                documents=documents,
            )
        )
    groups.sort(key=lambda docs_group: docs_group.order)
    return groups


def read_document(docs_dir: Path, group: str, file: str) -> DocumentContent | None:
    """Read one document; None when it does not exist.

    Raises ValueError on path-traversal attempts (separators, dot-prefix).
    README.md is group metadata and not readable as a document.
    """
    _validate_plain_name(group, "group")
    _validate_plain_name(file, "file")
    if file == GROUP_README_NAME:
        return None
    document_path = docs_dir / group / file
    if not document_path.is_file():
        return None
    fields, body = parse_frontmatter(document_path.read_text(encoding="utf-8"))
    return DocumentContent(
        group=group,
        file=file,
        title=fields.get("title", document_path.stem),
        description=fields.get("description", ""),
        content=body,
        live=_live_view(fields, document_path),
    )
