"""The documentation API: the index and the one-document read, over the real
shipped tree.

The value of driving the real documentation tree (the same one the
secrets-documentation test reads) is that the assertions describe what the
Documentation page actually receives: every group carries complete
frontmatter, the concepts group serves the alert pages, the index never
leaks a group README as a document, and traversal-shaped names are refused
rather than resolved.
"""

import re
from pathlib import Path

import pytest
import uuid
from fastapi import FastAPI
from httpx import ASGITransport, AsyncClient

from control_plane.auth import require_user
from control_plane.docs import router
from control_plane.docs_content import (
    BUILT_IN_DOCUMENTATION_DIR_VARIABLE,
    DOCUMENTATION_DIRECTORY,
    PUBLISHED_GROUPS,
    check_documentation_directory,
    list_docs_groups,
    places_of,
    read_document,
    read_download,
    search_documents,
    SEARCH_TEXT_CHARACTERS,
)
from tests.control_plane.accounts import account
from control_plane.permissions import Role


GRAFANA_DASHBOARD_FILE = "grafana-inference-and-hardware-dashboard.json"


@pytest.fixture
async def harness():
    """The documentation routes as an authenticated user."""
    application = FastAPI()
    application.include_router(router)
    user = account("admin", Role.ADMINISTRATOR, user_id=uuid.uuid4())
    application.dependency_overrides[require_user] = lambda: user
    transport = ASGITransport(app=application)
    async with AsyncClient(transport=transport, base_url="http://test") as client:
        yield client


class TestIndex:
    async def test_every_group_lists_with_its_documents(self, harness) -> None:
        response = await harness.get("/api/docs/index")
        assert response.status_code == 200
        groups = response.json()
        by_name = {group["name"]: group for group in groups}
        assert set(by_name) >= {"guides", "concepts", "reference"}
        for group in groups:
            assert group["label"]
            assert group["description"]
            # Group READMEs are metadata, never documents.
            assert all(document["file"] != "README.md" for document in group["documents"])

    async def test_the_overview_names_every_document_of_the_index(self, harness) -> None:
        groups = (await harness.get("/api/docs/index")).json()
        overview = (await harness.get("/api/docs/overview")).json()
        assert [
            (each["group"], each["topic"], document["file"], document["title"])
            for each in overview["topics"]
            for document in each["documents"]
        ] == [
            (group["name"], document["topic"], document["file"], document["title"])
            for group in groups
            for document in group["documents"]
        ]
        assert overview["total"] == sum(len(group["documents"]) for group in groups)

    async def test_the_concepts_group_serves_the_alert_pages(self, harness) -> None:
        response = await harness.get("/api/docs/index")
        concepts = next(
            group for group in response.json() if group["name"] == "concepts"
        )
        files = [document["file"] for document in concepts["documents"]]
        assert "alert-coverage.md" in files
        assert "gpu-alert-reference.md" in files

    async def test_the_index_matches_the_pure_reader(self, harness) -> None:
        """The HTTP surface must not drift from the module the
        secrets-documentation test reads: one tree, one reader."""
        response = await harness.get("/api/docs/index")
        assert response.status_code == 200
        pure = [
            group.model_dump(mode="json") for group in list_docs_groups(DOCUMENTATION_DIRECTORY)
        ]
        assert response.json() == pure


class TestContent:
    async def test_one_document_comes_back_with_its_body(self, harness) -> None:
        response = await harness.get(
            "/api/docs/content",
            params={"group": "concepts", "file": "alert-coverage.md"},
        )
        assert response.status_code == 200
        document = response.json()
        assert document["group"] == "concepts"
        assert document["file"] == "alert-coverage.md"
        assert document["title"] == "Alert Coverage by Hardware"
        # The title lives in the frontmatter alone: the Documentation page draws
        # it above the body, so the body never repeats it as a heading.
        assert "# Alert Coverage by Hardware" not in document["content"]
        # Frontmatter is stripped: the page renders the body only.
        assert "title:" not in document["content"].splitlines()[0]

    async def test_a_missing_document_is_a_plain_404(self, harness) -> None:
        response = await harness.get(
            "/api/docs/content",
            params={"group": "concepts", "file": "no-such-page.md"},
        )
        assert response.status_code == 404
        assert "no-such-page.md" in response.json()["detail"]

    async def test_a_group_readme_is_not_a_document(self, harness) -> None:
        response = await harness.get(
            "/api/docs/content",
            params={"group": "concepts", "file": "README.md"},
        )
        assert response.status_code == 404

    @pytest.mark.parametrize("file", [".env", "../secrets/secrets.md", "guides/a.md"])
    async def test_traversal_shaped_names_are_refused(self, harness, file: str) -> None:
        response = await harness.get("/api/docs/content", params={"file": file})
        assert response.status_code == 400


class TestSearch:
    async def test_a_match_names_the_section_that_content_reads(self, harness) -> None:
        response = await harness.get("/api/docs/search", params={"query": "Realm KEYCLOAK"})
        assert response.status_code == 200, response.text
        found = response.json()
        assert 1 <= len(found["matches"]) <= found["total"]
        match = next(each for each in found["matches"] if each["file"] == "keycloak.md")
        assert (match["group"], match["topic"]) == ("guides", "authentication")
        read = await harness.get(
            "/api/docs/content",
            params={key: match[key] for key in ("group", "topic", "file", "section")},
        )
        assert read.status_code == 200, read.text
        assert match["line"].strip("…") in " ".join(read.json()["content"].split("\n"))

    async def test_the_best_match_comes_with_its_text(self, harness) -> None:
        """What `content` answers for it, so nobody has to ask again."""
        found = (await harness.get("/api/docs/search", params={"query": "admin UI port 3443"})).json()
        first = found["matches"][0]
        read = await harness.get(
            "/api/docs/content", params={"file": first["file"], "section": first["section"]}
        )
        assert found["best_match_text"] == read.json()["content"].strip()

    def test_a_long_section_is_left_to_content(self, tmp_path) -> None:
        _write_group(tmp_path, [("a.md", 1, None)])
        text = "---\ntitle: ___probe___\norder: 1\n---\n## Queue\n" + "queue " * 1000
        (tmp_path / "guides" / "a.md").write_text(text, encoding="utf-8")
        found = search_documents(tmp_path, "queue", limit=10)
        assert found.total == 1 and found.best_match_text is None

    async def test_no_match_is_an_empty_answer_and_blank_words_are_refused(self, harness) -> None:
        nothing = await harness.get("/api/docs/search", params={"query": "___probe___"})
        assert nothing.json() == {"best_match_text": None, "matches": [], "total": 0}
        blank = await harness.get("/api/docs/search", params={"query": "   "})
        assert blank.status_code == 422
        assert "at least one word" in blank.json()["detail"]

    async def test_without_a_full_match_the_closest_sections_name_what_they_lack(self, harness) -> None:
        answer = await harness.get("/api/docs/search", params={"query": "keycloak realm ___probe___"})
        found = answer.json()
        assert found["total"] >= 1
        assert all("___probe___" in match["missing_words"] for match in found["matches"])
        assert found["matches"][0]["file"] == "keycloak.md"
        assert found["matches"][0]["missing_words"] == ["___probe___"]

    async def test_a_page_of_matches_is_a_short_answer(self, harness) -> None:
        answer = await harness.get("/api/docs/search", params={"query": "the"})
        found = answer.json()
        assert len(found["matches"]) == 10 and found["total"] > 50
        assert len(answer.text) < 10 * 700 + SEARCH_TEXT_CHARACTERS

    @pytest.mark.parametrize(
        ("query", "heading"),
        [
            # What agents asked in tests/agent-tasks when they needed these sections.
            ("admin UI port 3443", "Changing the port of the web UI"),
            (
                "network settings change API port inference nodes move",
                "Changing the port of the API gateway and of the inference nodes",
            ),
            (
                "control plane address change inference node reconnect",
                "An inference node is disconnected since the control plane's address or port changed",
            ),
            ("change IP address of inference node", "An inference node's machine gets a new IP address"),
        ],
    )
    def test_a_question_finds_the_section_about_it_first(self, query: str, heading: str) -> None:
        """Not the longest guide, which holds every word somewhere."""
        first = search_documents(DOCUMENTATION_DIRECTORY, query, limit=3).matches[0]
        assert first.heading == heading

    def test_a_phrase_comes_before_a_heading_and_hides_scattered_words(self, tmp_path) -> None:
        _write_group(tmp_path, [("a.md", 1, None), ("b.md", 2, None)])
        head = "---\ntitle: ___probe___\norder: 1\n---\n"
        (tmp_path / "guides" / "a.md").write_text(
            head + "## First\nqueue, and later the limit\n## Queue\nthe limit\n", encoding="utf-8"
        )
        (tmp_path / "guides" / "b.md").write_text(
            head + "## Second\nThe Queue Limit is 5.\n", encoding="utf-8"
        )
        found = search_documents(tmp_path, "queue limit", limit=10)
        assert [(match.file, match.heading) for match in found.matches] == [
            ("b.md", "Second"), ("a.md", "Queue"),
        ]
        # The scattered words are noise beside these.
        assert found.total == 2
        assert found.matches[0].line == "The Queue Limit is 5."


class TestDownload:
    async def test_a_download_comes_back_unchanged_as_an_attachment(self, harness) -> None:
        response = await harness.get(
            "/api/docs/download",
            params={"group": "guides", "topic": "integrations", "file": GRAFANA_DASHBOARD_FILE},
        )
        assert response.status_code == 200
        assert response.headers["content-type"] == "application/json"
        assert (
            response.headers["content-disposition"]
            == f'attachment; filename="{GRAFANA_DASHBOARD_FILE}"'
        )
        assert response.content == (
            DOCUMENTATION_DIRECTORY / "guides" / "integrations" / GRAFANA_DASHBOARD_FILE
        ).read_bytes()

    async def test_a_download_is_never_listed_as_a_document(self, harness) -> None:
        response = await harness.get("/api/docs/index")
        files = [
            document["file"] for group in response.json() for document in group["documents"]
        ]
        assert all(file.endswith(".md") for file in files)

    async def test_a_document_is_not_a_download(self, harness) -> None:
        response = await harness.get(
            "/api/docs/download",
            params={"group": "guides", "topic": "integrations", "file": "grafana.md"},
        )
        assert response.status_code == 400
        assert ".json" in response.json()["detail"]

    async def test_a_missing_download_is_a_plain_404(self, harness) -> None:
        response = await harness.get(
            "/api/docs/download", params={"group": "guides", "file": "no-such-file.json"}
        )
        assert response.status_code == 404
        assert "no-such-file.json" in response.json()["detail"]

    async def test_traversal_shaped_names_are_refused(self, harness) -> None:
        response = await harness.get(
            "/api/docs/download", params={"group": "../secrets", "file": "keys.json"}
        )
        assert response.status_code == 400
        response = await harness.get(
            "/api/docs/download", params={"group": "guides", "file": "../guides/x.json"}
        )
        assert response.status_code == 400

    def test_every_link_to_a_download_names_a_file_that_exists(self) -> None:
        """A document offers a download by this API's own path, which the browser
        follows; a file that moves without its link leaves a link that answers 404."""
        link_pattern = re.compile(
            r"\]\(/api/docs/download\?group=([^&)\s]+)(?:&topic=([^&)\s]+))?&file=([^)\s]+)\)"
        )
        links = [
            (document_path, group, topic, file)
            for document_path in _published_documents()
            for group, topic, file in link_pattern.findall(
                document_path.read_text(encoding="utf-8")
            )
        ]
        assert ("guides", "integrations", GRAFANA_DASHBOARD_FILE) in [
            link[1:] for link in links
        ]
        broken_links = [
            f"{document_path.relative_to(DOCUMENTATION_DIRECTORY)} -> {group}/{topic}/{file}"
            for document_path, group, topic, file in links
            if read_download(DOCUMENTATION_DIRECTORY, group, file, topic or None) is None
        ]
        assert broken_links == []


class TestNoServerPathsInRefusals:
    async def test_a_group_readme_missing_frontmatter_names_the_group_not_the_path(
        self, tmp_path, monkeypatch
    ) -> None:
        """The refusal carries the group and the file, never the server's
        absolute path to them."""
        import control_plane.docs as docs_module

        broken_group = tmp_path / "concepts"
        broken_group.mkdir()
        (broken_group / "README.md").write_text(
            "---\norder: 1\n---\nno required fields here\n", encoding="utf-8"
        )
        monkeypatch.setattr(docs_module, "DOCUMENTATION_DIRECTORY", tmp_path)

        application = FastAPI()
        application.include_router(router)
        user = account("admin", Role.ADMINISTRATOR, user_id=uuid.uuid4())
        application.dependency_overrides[require_user] = lambda: user
        async with AsyncClient(
            transport=ASGITransport(app=application), base_url="http://test"
        ) as client:
            response = await client.get("/api/docs/index")

        assert response.status_code == 500, response.text
        detail = str(response.json().get("detail", ""))
        assert "docs group 'concepts' README.md frontmatter is missing 'label'" in detail
        assert str(tmp_path) not in detail
        assert "/workspace" not in detail


class TestLiveViews:
    async def test_the_operations_page_names_its_live_view(self, harness) -> None:
        response = await harness.get("/api/docs/index")
        by_group = {group["name"]: group for group in response.json()}
        api_reference = {
            document["file"]: document for document in by_group["reference"]["documents"]
        }
        concepts = {document["file"]: document for document in by_group["concepts"]["documents"]}
        assert api_reference["control-plane-operations.md"]["live"] == "operator-surfaces"
        assert concepts["alert-coverage.md"]["live"] is None

        content = await harness.get(
            "/api/docs/content",
            params={"group": "reference", "file": "control-plane-operations.md"},
        )
        assert content.json()["live"] == "operator-surfaces"
        assert content.json()["title"] == "API Reference"

    def test_a_live_view_that_does_not_exist_is_an_authoring_error(self, tmp_path) -> None:
        group = tmp_path / "concepts"
        group.mkdir()
        (group / "README.md").write_text(
            "---\nlabel: Reference\ndescription: ___probe___\n---\n", encoding="utf-8"
        )
        (group / "page.md").write_text(
            "---\ntitle: ___probe___\nlive: ___probe___-view\n---\nbody\n", encoding="utf-8"
        )

        with pytest.raises(ValueError, match="does not exist"):
            list_docs_groups(tmp_path)


def _published_documents() -> list[Path]:
    """Every markdown file of the published groups, in a group or in a topic."""
    return sorted(
        document_path
        for group in PUBLISHED_GROUPS
        for document_path in (DOCUMENTATION_DIRECTORY / group).rglob("*.md")
    )


def _write_group(directory, documents: list[tuple[str, int, str | None]]) -> None:
    """A docs group under ``directory``: one document per (file, order, topic), each
    in its topic's directory, or in the group's own for no topic. A topic's order is
    the order its first document gives it here."""
    group = directory / "guides"
    group.mkdir()
    (group / "README.md").write_text(
        "---\nlabel: Guides\ndescription: ___probe___\n---\n", encoding="utf-8"
    )
    for file, order, topic in documents:
        folder = group if topic is None else group / topic
        if not folder.is_dir():
            folder.mkdir()
            (folder / "README.md").write_text(
                f"---\nlabel: ___probe___ {topic}\norder: {order}\n---\n", encoding="utf-8"
            )
        (folder / file).write_text(
            f"---\ntitle: ___probe___\norder: {order}\n---\nbody\n", encoding="utf-8"
        )


class TestTopics:
    def test_the_guides_stand_in_topics_and_getting_started_before_them(self) -> None:
        """The guides are many, so each stands in a topic's folder; Getting Started
        stands in the group itself and is listed first. The other groups have no
        topics."""
        guides, concepts, reference = list_docs_groups(DOCUMENTATION_DIRECTORY)
        assert [document.file for document in guides.documents if document.topic is None] == [
            "getting-started.md"
        ]
        assert guides.documents[0].file == "getting-started.md"
        assert [topic.label for topic in guides.topics] == [
            "Installation",
            "Authentication",
            "Models and deployments",
            "Inference API",
            "Integrations",
            "Automation",
            "DevOps Agent",
            "Certificates and network",
            "Machine administration",
            "Errors and debugging",
        ]
        listed_topics = list(
            dict.fromkeys(document.topic for document in guides.documents if document.topic)
        )
        assert listed_topics == [topic.name for topic in guides.topics]
        assert concepts.topics == [] and reference.topics == []

    def test_a_group_lists_its_own_documents_then_each_topic_in_the_topics_order(
        self, tmp_path
    ) -> None:
        _write_group(
            tmp_path,
            [
                ("z.md", 9, "second"),
                ("b.md", 2, "first"),
                ("a.md", 3, "first"),
                ("own.md", 50, None),
            ],
        )
        (group,) = list_docs_groups(tmp_path)
        assert [(topic.name, topic.label) for topic in group.topics] == [
            ("first", "___probe___ first"),
            ("second", "___probe___ second"),
        ]
        assert [(document.file, document.topic) for document in group.documents] == [
            ("own.md", None),
            ("b.md", "first"),
            ("a.md", "first"),
            ("z.md", "second"),
        ]

    def test_a_group_without_topics_lists_none(self, tmp_path) -> None:
        _write_group(tmp_path, [("a.md", 1, None), ("b.md", 2, None)])
        (group,) = list_docs_groups(tmp_path)
        assert group.topics == []
        assert [document.topic for document in group.documents] == [None, None]

    def test_a_topic_without_its_readme_is_an_authoring_error(self, tmp_path) -> None:
        _write_group(tmp_path, [("a.md", 1, "installation")])
        (tmp_path / "guides" / "installation" / "README.md").unlink()
        with pytest.raises(ValueError, match="docs topic 'guides/installation' is missing"):
            list_docs_groups(tmp_path)

    def test_a_document_is_found_by_its_name_and_read_with_its_topic(self, tmp_path) -> None:
        _write_group(tmp_path, [("a.md", 1, "installation"), ("own.md", 2, None)])
        document = read_document(tmp_path, "guides", "a.md", topic="installation")
        assert document is not None and document.topic == "installation"
        assert places_of(tmp_path, "a.md") == [("guides", "installation")]
        assert places_of(tmp_path, "own.md") == [("guides", None)]
        assert places_of(tmp_path, "README.md") == []
        assert read_document(tmp_path, "guides", "a.md") is None
        assert read_document(tmp_path, "guides", "own.md", topic="installation") is None
        assert read_document(tmp_path, "guides", "README.md", topic="installation") is None
        with pytest.raises(ValueError, match="topic must be a plain name"):
            read_document(tmp_path, "guides", "a.md", topic="../guides")

    def test_every_document_has_a_name_of_its_own(self) -> None:
        """So an agent reads a document by its file name alone."""
        names = [
            document.file
            for group in list_docs_groups(DOCUMENTATION_DIRECTORY)
            for document in group.documents
        ]
        assert len(set(names)) == len(names)

    async def test_the_api_reads_a_guide_by_its_name_whatever_folder_is_named(self, harness) -> None:
        right = await harness.get(
            "/api/docs/content",
            params={"group": "guides", "topic": "authentication", "file": "keycloak.md"},
        )
        assert right.status_code == 200, right.text
        assert (right.json()["group"], right.json()["topic"]) == ("guides", "authentication")
        # What agents sent in tests/agent-tasks: no folder, the topic as the group, a wrong topic.
        for folder in (
            {}, {"group": "authentication"}, {"group": "guides"},
            {"group": "guides", "topic": "integrations"},
        ):
            answer = await harness.get(
                "/api/docs/content", params={**folder, "file": "keycloak.md"}
            )
            assert answer.status_code == 200, (folder, answer.text)
            assert answer.json() == right.json()

    async def test_a_name_that_two_documents_have_is_not_guessed(
        self, harness, tmp_path, monkeypatch
    ) -> None:
        _write_group(tmp_path, [("a.md", 1, "installation"), ("a.md", 2, "integrations")])
        monkeypatch.setattr("control_plane.docs.DOCUMENTATION_DIRECTORY", tmp_path)
        unclear = await harness.get("/api/docs/content", params={"file": "a.md"})
        assert unclear.status_code == 404
        assert "guides/installation, guides/integrations" in unclear.json()["detail"]
        named = await harness.get(
            "/api/docs/content",
            params={"group": "guides", "topic": "integrations", "file": "a.md"},
        )
        assert named.json()["topic"] == "integrations"


class TestLinksBetweenDocuments:
    def test_every_link_to_a_document_names_a_document_that_exists(self) -> None:
        """A link between documents is a relative path to a ``.md`` file; the
        Documentation page drops a link whose target it does not know, so a page
        that moves without its links leaves plain text where a link was."""
        link_pattern = re.compile(r"\]\(([^)\s#]+\.md)(?:#[^)]*)?\)")
        broken_links = [
            f"{document_path.relative_to(DOCUMENTATION_DIRECTORY)} -> {target}"
            for document_path in _published_documents()
            for target in link_pattern.findall(document_path.read_text(encoding="utf-8"))
            if "://" not in target and not (document_path.parent / target).resolve().is_file()
        ]
        assert broken_links == []


REPOSITORY_ROOT = Path(__file__).resolve().parents[5]
BACKEND_DOCKERFILE = REPOSITORY_ROOT / "planes/control/backend/Dockerfile"


class TestOnlyThePublishedGroupsAreDocumentation:
    """``docs/`` holds the developer documentation beside the user-facing groups
    (docs/proposals/documentation-layout.md): only the folders ``PUBLISHED_GROUPS``
    names are listed, served, copied into the image, or visible to its build."""

    def test_the_real_tree_lists_exactly_the_published_groups(self) -> None:
        assert (DOCUMENTATION_DIRECTORY / "architecture").is_dir()
        listed = {group.name for group in list_docs_groups(DOCUMENTATION_DIRECTORY)}
        assert listed == set(PUBLISHED_GROUPS)

    def test_a_folder_that_is_not_published_is_not_listed_and_not_served(self, tmp_path) -> None:
        _write_group(tmp_path, [("a.md", 1, None)])
        internal = tmp_path / "architecture"
        internal.mkdir()
        (internal / "README.md").write_text(
            "---\nlabel: ___probe___\ndescription: ___probe___\n---\n", encoding="utf-8"
        )
        (internal / "internal.md").write_text("___probe___ internal", encoding="utf-8")
        (internal / "internal.json").write_text("{}", encoding="utf-8")

        assert [group.name for group in list_docs_groups(tmp_path)] == ["guides"]
        assert list_docs_groups(tmp_path, group="architecture") == []
        assert read_document(tmp_path, "architecture", "internal.md") is None
        assert read_download(tmp_path, "architecture", "internal.json") is None
        assert read_document(tmp_path, "guides", "a.md") is not None

    async def test_the_api_answers_404_for_a_developer_document(self, harness) -> None:
        assert (DOCUMENTATION_DIRECTORY / "architecture" / "installation.md").is_file()
        response = await harness.get(
            "/api/docs/content", params={"group": "architecture", "file": "installation.md"}
        )
        assert response.status_code == 404, response.text

    def test_a_missing_published_group_stops_the_start_and_names_the_folder(
        self, tmp_path
    ) -> None:
        _write_group(tmp_path, [("a.md", 1, None)])
        with pytest.raises(RuntimeError) as refusal:
            check_documentation_directory(tmp_path)
        message = str(refusal.value)
        assert str(tmp_path) in message
        assert "concepts, reference" in message
        assert BUILT_IN_DOCUMENTATION_DIR_VARIABLE in message
        check_documentation_directory(DOCUMENTATION_DIRECTORY)

    def test_the_image_names_the_folder_and_a_checkout_uses_the_repository(
        self, monkeypatch
    ) -> None:
        from control_plane import docs_content

        monkeypatch.delenv(BUILT_IN_DOCUMENTATION_DIR_VARIABLE, raising=False)
        assert docs_content._documentation_directory() == REPOSITORY_ROOT / "docs"
        monkeypatch.setenv(BUILT_IN_DOCUMENTATION_DIR_VARIABLE, "/___probe___/docs")
        assert docs_content._documentation_directory() == Path("/___probe___/docs")

    def test_the_image_copies_exactly_the_published_groups(self) -> None:
        dockerfile = BACKEND_DOCKERFILE.read_text(encoding="utf-8")
        copied = re.findall(r"^COPY docs/(\S+) \./docs/(\S+)$", dockerfile, flags=re.MULTILINE)
        assert copied == [(group, group) for group in PUBLISHED_GROUPS]
        assert re.findall(r"^COPY (?:\./)?docs/?\s", dockerfile, flags=re.MULTILINE) == []
        assert "ENV BUILT_IN_DOCUMENTATION_DIR=/workspace/docs\n" in dockerfile

    def test_the_image_build_sees_only_the_backend_and_the_published_groups(self) -> None:
        """The ignore file hides everything first, so nothing a later Dockerfile line
        names can reach the image unless it is let in here."""
        lines = [
            line
            for line in (BACKEND_DOCKERFILE.parent / "Dockerfile.dockerignore")
            .read_text(encoding="utf-8")
            .splitlines()
            if line and not line.startswith("#")
        ]
        assert lines[0] == "*"
        let_in = [line for line in lines if line.startswith("!")]
        assert let_in == ["!planes/control/backend/"] + [
            f"!docs/{group}/" for group in PUBLISHED_GROUPS
        ]

    def test_the_documentation_index_says_which_folders_are_published(self) -> None:
        """docs/README.md tells a reader who each folder is for; it names every folder
        of docs/, the published ones as user-facing."""
        readme = (REPOSITORY_ROOT / "docs/README.md").read_text(encoding="utf-8")
        user_facing, _, for_engineers = readme.partition("**For the engineers")
        folders = sorted(path.name for path in (REPOSITORY_ROOT / "docs").iterdir() if path.is_dir())
        for folder in folders:
            section = user_facing if folder in PUBLISHED_GROUPS else for_engineers
            assert f"- [`{folder}/`]({folder}/)" in section, folder
        loose_pages = sorted(
            path.name for path in (REPOSITORY_ROOT / "docs").iterdir() if path.is_file()
        )
        assert loose_pages == ["README.md"]


class TestTheCommandLineGuideListsEveryCommand:
    """docs/guides/automation/command-line.md is the one page that lists what
    onprem-ai-ctl can do: every command its own help names, and every command its
    program answers to, is on the page."""

    PROGRAM = REPOSITORY_ROOT / "planes/control/ctl/cmd/onprem-ai-ctl/main.go"
    #: Commands the program answers to that are not an operator's: the steps its own
    #: service units and its update run, the help and version spellings, and the
    #: removed commands: catalog only says where catalogs are changed now, and apply
    #: only names config apply.
    NOT_AN_OPERATORS_COMMAND = frozenset(
        {
            "help",
            "--help",
            "-h",
            "--version",
            "-v",
            "catalog",
            "apply",
            "update-job",
            "run",
            "keeper-unit",
            "shutdown-stop",
        }
    )

    def _guide(self) -> str:
        document = read_document(
            DOCUMENTATION_DIRECTORY, "guides", "command-line.md", topic="automation"
        )
        assert document is not None
        return document.content

    def test_every_command_of_the_help_text_is_on_the_page(self) -> None:
        source = self.PROGRAM.read_text(encoding="utf-8")
        usage = source[source.index("const usageText = `") : source.index("\n`\n")]
        commands = set(re.findall(r"^  onprem-ai-ctl ([a-z-]+(?: [a-z-]+)?)", usage, re.MULTILINE))
        assert {"install", "login", "api", "error-reports list"} <= commands
        guide = self._guide()
        missing = sorted(
            command for command in commands if f"onprem-ai-ctl {command}" not in guide
        )
        assert missing == []

    def test_every_command_the_program_answers_to_is_on_the_page(self) -> None:
        source = self.PROGRAM.read_text(encoding="utf-8")
        dispatch = source[source.index("func run(") :]
        dispatch = dispatch[: dispatch.index("\n}\n")]
        commands = {
            name
            for case in re.findall(r"^\tcase (.+):$", dispatch, re.MULTILINE)
            for name in re.findall(r'"([^"]+)"', case)
        } - self.NOT_AN_OPERATORS_COMMAND
        assert {"status", "start", "stop", "restart", "doctor"} <= commands
        guide = self._guide()
        missing = sorted(
            command for command in commands if f"onprem-ai-ctl {command}" not in guide
        )
        assert missing == []
