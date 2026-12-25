"""The documentation API: the operator docs tree served to the Documentation page.

The published groups of the repository's ``docs/`` folder are the one source of truth for operator
documentation, and ``docs_content.py`` is its pure reader (frontmatter,
groups, documents) -- the secrets-documentation test reads the same module,
so the page and the test can never disagree about what ships. This module
adds only the HTTP surface: the index the page lists, one document's
content, fetched lazily on first view, the search for the sections that hold some
words, and the files a document offers for
download, which a document links to by this API's own path.

The page renders the markdown and resolves cross-page links itself; the
backend serves text, never rendered HTML. The path stays ``/api/docs`` --
the Documentation page's existing contract, unchanged by this module.
"""

import asyncio

from fastapi import APIRouter, Depends, HTTPException, Query, Response
from pydantic import BaseModel, ConfigDict

from control_plane.agent_reads import agents_only, replaced_for_agents, shared_with_agents
from control_plane.auth import require_permission, User
from control_plane.permissions import Permission
from control_plane.docs_content import (
    DOCUMENTATION_DIRECTORY,
    DocsGroup,
    DocumentationSearch,
    DocumentContent,
    list_docs_groups,
    read_document,
    read_download,
    search_documents,
    topics_holding,
)
from control_plane.admin_ui import admin_ui
from control_plane.text_sections import section_numbers, section_text

router = APIRouter(prefix="/api/docs", tags=["documentation"])


@router.get("/index", **admin_ui(replaced_for_agents("docs.overview")))
async def get_documentation_index(
    _user: User = Depends(require_permission(Permission.DOCUMENTATION_READ)),
) -> list[DocsGroup]:
    """Every documentation group with its topics and its document listings, without
    the documents' text.

    Group, topic and document order come from the tree's frontmatter, so the
    page's navigation is authored where the content is. A group directory
    without complete README frontmatter is an authoring error and raises
    here rather than shipping a half-described group.
    """
    try:
        return list_docs_groups(DOCUMENTATION_DIRECTORY)
    except ValueError as error:
        raise HTTPException(status_code=500, detail=str(error)) from error


class DocumentTitle(BaseModel):
    model_config = ConfigDict(extra="forbid", strict=True)

    file: str
    title: str


class DocumentsOfTopic(BaseModel):
    model_config = ConfigDict(extra="forbid", strict=True)

    group: str
    #: Null: the documents that stand in the group itself.
    topic: str | None
    documents: list[DocumentTitle]


class DocumentationOverview(BaseModel):
    model_config = ConfigDict(extra="forbid", strict=True)

    topics: list[DocumentsOfTopic]
    total: int


@router.get("/overview", **agents_only())
async def get_documentation_overview(
    _user: User = Depends(require_permission(Permission.DOCUMENTATION_READ)),
) -> DocumentationOverview:
    """Every document's title, by group and topic, with the file name `content` takes.
    A question's words: search."""
    try:
        groups = await asyncio.to_thread(list_docs_groups, DOCUMENTATION_DIRECTORY)
    except ValueError as error:
        raise HTTPException(status_code=500, detail=str(error)) from error
    topics: list[DocumentsOfTopic] = []
    for group in groups:
        for document in group.documents:
            if not topics or (topics[-1].group, topics[-1].topic) != (group.name, document.topic):
                topics.append(DocumentsOfTopic(group=group.name, topic=document.topic, documents=[]))
            topics[-1].documents.append(DocumentTitle(file=document.file, title=document.title))
    return DocumentationOverview(
        topics=topics, total=sum(len(group.documents) for group in groups)
    )


@router.get("/search", **shared_with_agents())
async def search_documentation(
    query: str = Query(
        min_length=1,
        max_length=200,
        description="The words to find, for example 'maximum queue': two or three telling ones, "
        "in any order. Case does not count, and a word also matches inside a longer one",
    ),
    limit: int = Query(
        default=10, ge=1, le=50, description="How many sections to answer at most; `total` counts all"
    ),
    _user: User = Depends(require_permission(Permission.DOCUMENTATION_READ)),
) -> DocumentationSearch:
    """The sections of the operator documentation that hold every one of the words, best
    match first: sections with the words as a phrase, then sections with a word in the
    heading. When no section holds every word, those that hold the most, each with its
    ``missing_words``. Each match names its document and its section number, which `content` reads,
    and shows the line that matches. An empty list: no section holds any of the words.
    """
    try:
        # Reads every published document from disk.
        return await asyncio.to_thread(
            search_documents, DOCUMENTATION_DIRECTORY, query, limit=limit
        )
    except ValueError as error:
        raise HTTPException(status_code=422, detail=str(error)) from error


def _where_to_look(group: str, file: str) -> str:
    """The next step after a document that was not found: the topics that hold its name,
    else the search and the index."""
    topics = topics_holding(DOCUMENTATION_DIRECTORY, group, file)
    if topics:
        return f". It stands in the topic{'s' if len(topics) > 1 else ''} {', '.join(topics)}: name one in `topic`"
    return (
        "; /api/docs/search finds a document by the words in it, and /api/docs/index (over MCP: "
        "overview) lists every document with its topic"
    )


@router.get("/content", **admin_ui(shared_with_agents()))
async def get_documentation_content(
    group: str = Query(description="The documentation group's directory name"),
    file: str = Query(description="The document's file name, including .md"),
    topic: str | None = Query(
        default=None,
        description="Optional. The directory name of the document's topic, as the index and the "
        "search answer it; needed only when two topics of the group hold a document of this name",
    ),
    section: int | None = Query(
        default=None,
        ge=0,
        description="Optional. One section of the document, by its number in the answer's "
        "table_of_contents; leave it out for the whole document",
    ),
    _user: User = Depends(require_permission(Permission.DOCUMENTATION_READ)),
) -> DocumentContent:
    """One document's frontmatter fields and its markdown body; with `section`, one
    section of the body. A document longer than 1500 characters starts with its table
    of contents: its length and its sections (its ## headings, each with what stands
    under it), each with its number and the character it starts at in the body. A
    section number the document does not have answers 404 with the ones it has.

    README.md is group metadata, never a document. A name carrying path
    separators is refused as a bad request; a well-formed name that names
    no document is a plain 404. A file name that two topics of the group hold is a
    404 that names the topics.
    """
    try:
        document = read_document(DOCUMENTATION_DIRECTORY, group, file, topic)
    except ValueError as error:
        raise HTTPException(status_code=400, detail=str(error)) from error
    if document is None:
        raise HTTPException(
            status_code=404,
            detail=f"No documentation document {file!r} in group {group!r}"
            + (f", topic {topic!r}" if topic is not None else "")
            + _where_to_look(group, file),
        )
    if section is not None:
        text = section_text(document.content, section)
        if text is None:
            raise HTTPException(
                status_code=404,
                detail=f"The document {file!r} has no section {section}. Its sections are "
                f"{', '.join(map(str, section_numbers(document.content)))}.",
            )
        document = document.model_copy(update={"content": text})
    return document


@router.get("/download", **shared_with_agents())
async def download_documentation_file(
    group: str = Query(description="The documentation group's directory name"),
    file: str = Query(
        description="The file's name as the document links to it, for example "
        "grafana-inference-and-hardware-dashboard.json"
    ),
    topic: str | None = Query(
        default=None,
        description="The directory name of the file's document's topic, as the index answers it in the "
        "document's `topic`; leave it out for a document whose `topic` is null",
    ),
    _user: User = Depends(require_permission(Permission.DOCUMENTATION_READ)),
) -> Response:
    """One file a document offers for download, unchanged, as an attachment.

    A document links here by path, and the browser saves the file. A name carrying
    path separators, or one that is not a download (a document's own .md file), is
    refused as a bad request; a well-formed name that names no file is a plain 404.
    """
    try:
        download = read_download(DOCUMENTATION_DIRECTORY, group, file, topic)
    except ValueError as error:
        raise HTTPException(status_code=400, detail=str(error)) from error
    if download is None:
        raise HTTPException(
            status_code=404,
            detail=f"No documentation download {file!r} in group {group!r}"
            + (f", topic {topic!r}" if topic is not None else ""),
        )
    return Response(
        content=download.content,
        media_type=download.media_type,
        headers={"Content-Disposition": f'attachment; filename="{download.file}"'},
    )
