"""Filesystem-backed operator documentation: frontmatter parsing and tree reading.

Pure module (stdlib + pydantic only, no FastAPI, no DI) over the user-facing
documentation in the repository's ``docs/`` folder. Tree layout:
``docs/<group>/<file>.md`` and ``docs/<group>/<topic>/<file>.md``: a group's
documents stand in the group's directory itself or one level below it, in a topic's
directory. Each group directory and each topic directory holds a ``README.md`` with
its label and order in frontmatter (a group's also its description). ``README.md``
files are metadata, never listed as documents.

``docs/`` also holds the developer documentation (architecture, proposals,
learnings). Only the groups named in ``PUBLISHED_GROUPS`` are documentation for
operators: this module lists and reads those and nothing else, and the backend image
holds no other folder of ``docs/`` (``docs/proposals/documentation-layout.md``).

A topic is the heading its documents are listed under in the group's index, and a
part of each document's address: ``guides/authentication/keycloak.md``. A group's own
documents are listed first, then each topic in the topics' order.

The published groups ship in the backend image and are the one source of truth for
operator documentation. ``control_plane.docs`` serves it to the Documentation page, and the
secrets-documentation test reads it through this same module (every secret the
deployment must provide is documented there, and the test pins that).

A document may name a live view in its ``live`` frontmatter field (``LIVE_VIEWS``):
the page then draws that view, built from the running control plane, below the
document's markdown. Facts that change with the code -- the control plane's
operations -- are read from the code, never copied into a document.

A group or topic directory may also hold files a document offers for download, such as a
Grafana dashboard (``DOWNLOAD_MEDIA_TYPES`` names the kinds). They sit beside the
document that links to them, are never listed as documents, and are served
unchanged by ``read_download``.
"""

import math
import os
import re
from pathlib import Path

from pydantic import BaseModel, Field

from control_plane.text_sections import sections_of, table_of_contents

#: The groups that are documentation for operators, by folder name: the complete
#: list of what the Documentation page, the docs API and the agents read. A folder
#: of ``docs/`` that is not named here is never listed and never served.
PUBLISHED_GROUPS = ("guides", "concepts", "reference")

#: The environment variable the backend image sets to the folder its Dockerfile
#: copied the published groups to. Not an operator's setting: nothing but the image
#: sets it, and the development stack's compose file for its mounted copy.
BUILT_IN_DOCUMENTATION_DIR_VARIABLE = "BUILT_IN_DOCUMENTATION_DIR"


def _documentation_directory() -> Path:
    """The folder that holds the published groups: the one the image names, or, in a
    checkout (the tests), the repository's ``docs/``."""
    named_by_the_image = os.environ.get(BUILT_IN_DOCUMENTATION_DIR_VARIABLE)
    if named_by_the_image is not None:
        return Path(named_by_the_image)
    # control_plane/docs_content.py -> planes/control/backend/control_plane -> docs/
    return Path(__file__).resolve().parents[4] / "docs"


DOCUMENTATION_DIRECTORY = _documentation_directory()


def check_documentation_directory(docs_dir: Path) -> None:
    """Fail loudly when a published group is not where the documentation is read
    from, naming the folder looked at: a control plane without its documentation
    starts with an empty Documentation page and agents that find no guide."""
    missing = [group for group in PUBLISHED_GROUPS if not (docs_dir / group).is_dir()]
    if missing:
        raise RuntimeError(
            f"the documentation folder {docs_dir} holds no {', '.join(missing)}: the control "
            f"plane reads its documentation ({', '.join(PUBLISHED_GROUPS)}) from the folder "
            f"{BUILT_IN_DOCUMENTATION_DIR_VARIABLE} names, or from the repository's docs/ "
            "when it is not set"
        )

_FRONTMATTER_PATTERN = re.compile(r"^---\r?\n([\s\S]*?)\r?\n---\r?\n?([\s\S]*)$")

GROUP_README_NAME = "README.md"
DEFAULT_ORDER = 999

#: The kinds of file a document may offer for download, by file name suffix, each
#: with the media type it is served as. Markdown is not among them: a document is
#: read through ``read_document``.
DOWNLOAD_MEDIA_TYPES = {".json": "application/json"}


#: The live views a document may name in its ``live`` frontmatter field. A live
#: document is authored like any other -- its title, order and description in
#: frontmatter, its introduction in markdown -- and the Documentation page draws
#: the named view, built from the running control plane, below its body.
LIVE_VIEWS = frozenset({"operator-surfaces"})


class DocumentSummary(BaseModel):
    """One markdown document's listing entry, without the document's text."""

    file: str
    title: str
    order: int = Field(
        description=(
            "The document's place among the documents of its topic, or, when `topic` is "
            "null, among the documents that stand in the group itself; lower first."
        )
    )
    description: str
    #: The live view the page draws below the body; None for a plain document.
    live: str | None = None
    topic: str | None = Field(
        default=None,
        description=(
            "The directory name of the topic the document stands in: the `name` of one "
            "of the group's `topics`, and the `topic` to read the document with. Null "
            "for a document that stands in the group's directory itself."
        ),
    )


class DocsTopic(BaseModel):
    """One topic of a group: a directory of documents, listed under one heading."""

    name: str = Field(description="The topic's directory name, for example 'authentication'.")
    label: str = Field(description="The heading the topic's documents are listed under.")
    order: int = Field(description="The topic's place among the group's topics; lower first.")


class DocsGroup(BaseModel):
    """One docs group (directory) with its topics and its document listing."""

    name: str
    label: str
    order: int
    description: str
    topics: list[DocsTopic] = Field(
        description="The group's topics in their order; empty for a group without topics."
    )
    documents: list[DocumentSummary] = Field(
        description=(
            "Every document of the group, as the index lists them: first the documents "
            "that stand in the group itself (`topic` null), then each topic's documents, "
            "the topics in their order."
        )
    )


class DocumentContent(BaseModel):
    """A full document: frontmatter fields plus the stripped markdown body."""

    #: First, so an agent that reads only the start of a long document sees what it
    #: holds (``control_plane.text_sections``); None for a short one.
    table_of_contents: str | None = None
    group: str
    #: The topic directory the document stands in; None for a document of the group itself.
    topic: str | None = None
    file: str
    title: str
    description: str
    content: str
    live: str | None = None


#: The most characters of a matching line that a search answers.
SEARCH_LINE_CHARACTERS = 200

#: The longest section a search answers whole: 19 of 20 sections are shorter.
SEARCH_TEXT_CHARACTERS = 4000


class DocumentationSearchMatch(BaseModel):
    """One section that holds the searched words, with what reads it."""

    group: str
    topic: str | None = Field(description="Null for a document of the group itself.")
    file: str
    title: str = Field(description="The document's title.")
    section: int = Field(
        description="The section's number: the `section` to read it with (operation content)."
    )
    heading: str = Field(description="The section's heading; 'intro' for the text before the first.")
    line: str = Field(description="The line of the section that matches best, shortened.")
    missing_words: list[str] = Field(
        description="The searched words the section does not hold: empty when it holds every one."
    )


class DocumentationSearch(BaseModel):
    """The sections a search found, best match first."""

    best_match_text: str | None = Field(
        description="The first match's section, whole: no second call for it. Null: nothing "
        f"matches, or longer than {SEARCH_TEXT_CHARACTERS} characters (read it with content)."
    )
    matches: list[DocumentationSearchMatch]
    total: int = Field(description="How many sections match, with those past `limit`.")


class DocumentationDownload(BaseModel):
    """A file a document offers for download, as it is stored in the tree."""

    group: str
    topic: str | None = None
    file: str
    media_type: str
    content: bytes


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


def _document_summary_from_file(document_path: Path, topic: str | None) -> DocumentSummary:
    fields, _body = parse_frontmatter(document_path.read_text(encoding="utf-8"))
    return DocumentSummary(
        file=document_path.name,
        title=fields.get("title", document_path.stem),
        order=int(fields.get("order", DEFAULT_ORDER)),
        description=fields.get("description", ""),
        live=_live_view(fields, document_path),
        topic=topic,
    )


def _documents_of(directory: Path, topic: str | None) -> list[DocumentSummary]:
    """The documents that stand in one directory, in their order."""
    return sorted(
        (
            _document_summary_from_file(document_path, topic)
            for document_path in sorted(directory.glob("*.md"))
            if document_path.name != GROUP_README_NAME
        ),
        key=lambda summary: summary.order,
    )


def _readme_fields(directory: Path, what: str, required: tuple[str, ...]) -> dict[str, str]:
    """The frontmatter of a group's or a topic's README.md. Incomplete metadata is an
    authoring error, named by what it describes and never by the server's path."""
    readme_path = directory / GROUP_README_NAME
    if not readme_path.is_file():
        raise ValueError(f"{what} is missing {GROUP_README_NAME}")
    fields, _ = parse_frontmatter(readme_path.read_text(encoding="utf-8"))
    for required_field in required:
        if required_field not in fields:
            raise ValueError(
                f"{what} {GROUP_README_NAME} frontmatter is missing '{required_field}'"
            )
    return fields


def list_docs_groups(docs_dir: Path, group: str | None = None) -> list[DocsGroup]:
    """List the published docs groups (optionally one) with their topics and their
    document summaries.

    Fails loudly (ValueError) when a group directory or a topic directory is missing
    its README.md or the README lacks a required field -- incomplete metadata is an
    authoring error, not something to paper over.
    """
    if group is not None:
        _validate_plain_name(group, "group")
    groups: list[DocsGroup] = []
    for group_dir in (docs_dir / published for published in PUBLISHED_GROUPS):
        if not group_dir.is_dir() or (group is not None and group_dir.name != group):
            continue
        readme_fields = _readme_fields(
            group_dir, f"docs group '{group_dir.name}'", ("label", "description")
        )
        topics: list[DocsTopic] = []
        for topic_dir in sorted(path for path in group_dir.iterdir() if path.is_dir()):
            topic_fields = _readme_fields(
                topic_dir, f"docs topic '{group_dir.name}/{topic_dir.name}'", ("label", "order")
            )
            topics.append(
                DocsTopic(
                    name=topic_dir.name,
                    label=topic_fields["label"],
                    order=int(topic_fields["order"]),
                )
            )
        topics.sort(key=lambda topic: topic.order)
        documents = _documents_of(group_dir, None)
        for topic in topics:
            documents.extend(_documents_of(group_dir / topic.name, topic.name))
        groups.append(
            DocsGroup(
                name=group_dir.name,
                label=readme_fields["label"],
                order=int(readme_fields.get("order", DEFAULT_ORDER)),
                description=readme_fields["description"],
                topics=topics,
                documents=documents,
            )
        )
    groups.sort(key=lambda docs_group: docs_group.order)
    return groups


def _directory_of(docs_dir: Path, group: str, topic: str | None) -> Path | None:
    """The directory a group's or a topic's files stand in; None for a group that is
    not published. Raises ValueError on a name that is not a plain name."""
    _validate_plain_name(group, "group")
    if topic is not None:
        _validate_plain_name(topic, "topic")
    if group not in PUBLISHED_GROUPS:
        return None
    return docs_dir / group if topic is None else docs_dir / group / topic


def places_of(docs_dir: Path, file: str) -> list[tuple[str, str | None]]:
    """The group and the topic of every published document of this name."""
    _validate_plain_name(file, "file")
    return [
        (group.name, document.topic)
        for group in list_docs_groups(docs_dir)
        for document in group.documents
        if document.file == file
    ]


#: How the search ranks: Okapi BM25 with its usual constants. A word in the section's heading
#: counts as five in its text, one in the document's title as two.
_HEADING_WEIGHT, _TITLE_WEIGHT = 5, 2
_BM25_K1, _BM25_B = 1.2, 0.75
#: Sections that score less than this part of the best one are noise beside it.
_WORTH_SHOWING = 2 / 3
_ENDINGS = ("ing", "ed", "es", "s", "e")


def _word_pattern(word: str) -> re.Pattern[str]:
    """Finds a searched word where one begins with it, whatever its ending: "changed" finds
    "change" and "changing", "port" finds "ports" and API_HTTPS_PORT, never "support"."""
    ending = next(
        (end for end in _ENDINGS if word.endswith(end) and len(word) - len(end) >= 4), ""
    )
    return re.compile(r"(?<![a-z0-9])" + re.escape(word.removesuffix(ending)))


def _matching_line(text: str, phrase: str, patterns: list[re.Pattern[str]]) -> str:
    """The line of a section that shows best why it matched: the one with the phrase,
    else the one with the most of the words."""
    lines = [line.strip() for line in text.splitlines() if line.strip()]
    best = max(
        lines,
        key=lambda line: (
            phrase in line.casefold(),
            sum(bool(pattern.search(line.casefold())) for pattern in patterns),
        ),
    )
    if len(best) <= SEARCH_LINE_CHARACTERS:
        return best
    folded = best.casefold()
    found = [match.start() for pattern in patterns if (match := pattern.search(folded))]
    first = folded.find(phrase) if phrase in folded else min(found, default=0)
    start = max(first - SEARCH_LINE_CHARACTERS // 4, 0)
    end = start + SEARCH_LINE_CHARACTERS
    return ("…" if start else "") + best[start:end].strip() + ("…" if end < len(best) else "")


def search_documents(docs_dir: Path, query: str, *, limit: int) -> DocumentationSearch:
    """The sections of the published documents that answer the words of ``query`` best, each
    naming the words it lacks.

    Case and a word's ending do not count. A word that few sections hold counts more than one
    that most hold, a word in a heading more than one in the text, and a short section about
    the words more than a long one that holds them too: an agent that searches for "address
    changed" wants the section about that, not the longest guide. The words as one phrase
    count once more.
    """
    words = list(dict.fromkeys(filter(None, (w.strip(".,:;?!\"'()") for w in query.casefold().split()))))
    if not words:
        raise ValueError("the search text is empty; give at least one word")
    phrase = " ".join(query.casefold().split())
    patterns = [_word_pattern(word) for word in words]
    # Each section: what a match answers, its text, how often it holds each word, its length.
    sections: list[tuple[DocumentationSearchMatch, str, list[int], int]] = []
    for group in list_docs_groups(docs_dir):
        for summary in group.documents:
            document = read_document(docs_dir, group.name, summary.file, summary.topic)
            if document is None:
                raise RuntimeError(
                    f"the documentation index lists {group.name}/{summary.file}, which cannot be read"
                )
            title = document.title.casefold()
            for section in sections_of(document.content):
                text = document.content[section.start : section.end]
                heading, folded = section.title.casefold(), text.casefold()
                counts = [
                    _HEADING_WEIGHT * len(pattern.findall(heading))
                    + _TITLE_WEIGHT * len(pattern.findall(title))
                    + len(pattern.findall(folded))
                    for pattern in patterns
                ]
                match = DocumentationSearchMatch(
                    group=group.name,
                    topic=summary.topic,
                    file=summary.file,
                    title=document.title,
                    section=section.number,
                    heading=section.title,
                    line="",
                    missing_words=[w for w, count in zip(words, counts, strict=True) if not count],
                )
                sections.append((match, text, counts, len(folded.split())))
    average_length = sum(length for *_, length in sections) / max(len(sections), 1)
    holding = [sum(counts[i] > 0 for _, _, counts, _ in sections) for i in range(len(words))]
    rarity = [math.log(1 + (len(sections) - n + 0.5) / (n + 0.5)) for n in holding]

    def score(text: str, counts: list[int], length: int) -> float:
        lengthy = _BM25_K1 * (1 - _BM25_B + _BM25_B * length / average_length)
        total = sum(
            rare * count * (_BM25_K1 + 1) / (count + lengthy)
            for rare, count in zip(rarity, counts, strict=True)
        )
        as_phrase = len(words) > 1 and phrase in " ".join(text.casefold().split())
        return total + (sum(rarity) if as_phrase else 0)

    ranked = sorted(
        ((score(text, counts, length), match, text) for match, text, counts, length in sections),
        key=lambda each: -each[0],
    )
    found = [each for each in ranked if each[0] > 0 and each[0] >= _WORTH_SHOWING * ranked[0][0]]
    best = found[0][2].strip() if found else None
    return DocumentationSearch(
        best_match_text=best if best and len(best) <= SEARCH_TEXT_CHARACTERS else None,
        matches=[
            match.model_copy(update={"line": _matching_line(text, phrase, patterns)})
            for _, match, text in found[:limit]
        ],
        total=len(found),
    )


def read_document(
    docs_dir: Path, group: str, file: str, topic: str | None = None
) -> DocumentContent | None:
    """Read one document; None when it does not exist.

    ``topic`` is the document's topic directory, None for a document of the group itself
    (``places_of`` finds both by the file's name). Raises ValueError on path-traversal
    attempts (separators, dot-prefix). README.md is metadata and not readable as a
    document, and a folder that is not a published group holds no document.
    """
    directory = _directory_of(docs_dir, group, topic)
    _validate_plain_name(file, "file")
    if directory is None or file == GROUP_README_NAME:
        return None
    document_path = directory / file
    if not document_path.is_file():
        return None
    fields, body = parse_frontmatter(document_path.read_text(encoding="utf-8"))
    return DocumentContent(
        table_of_contents=table_of_contents(body),
        group=group,
        topic=topic,
        file=file,
        title=fields.get("title", document_path.stem),
        description=fields.get("description", ""),
        content=body,
        live=_live_view(fields, document_path),
    )


def read_download(
    docs_dir: Path, group: str, file: str, topic: str | None = None
) -> DocumentationDownload | None:
    """Read one file a document offers for download; None when it does not exist.

    The file stands beside its document, so ``topic`` is the document's. Raises
    ValueError on path-traversal attempts (separators, dot-prefix) and on a file name
    whose kind is not offered for download, so the route never serves a document's
    source or anything else that happens to lie in the tree.
    """
    directory = _directory_of(docs_dir, group, topic)
    _validate_plain_name(file, "file")
    media_type = DOWNLOAD_MEDIA_TYPES.get(Path(file).suffix)
    if media_type is None:
        raise ValueError(
            f"file must name a download ({', '.join(sorted(DOWNLOAD_MEDIA_TYPES))}), got: {file!r}"
        )
    if directory is None or not (directory / file).is_file():
        return None
    return DocumentationDownload(
        group=group,
        topic=topic,
        file=file,
        media_type=media_type,
        content=(directory / file).read_bytes(),
    )
