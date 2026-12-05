"""The documentation API: the index and the one-document read, over the real
shipped tree.

The value of driving the real ``docs_content/`` tree (the same one the
secrets-documentation test reads) is that the assertions describe what the
Documentation page actually receives: every group carries complete
frontmatter, the concepts group serves the alert pages, the index never
leaks a group README as a document, and traversal-shaped names are refused
rather than resolved.
"""

import re

import pytest
import uuid
from fastapi import FastAPI
from httpx import ASGITransport, AsyncClient

from control_plane.auth import require_user
from control_plane.docs import router
from control_plane.docs_content import DOCS_CONTENT_DIR, list_docs_groups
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
        assert set(by_name) >= {"guides", "concepts", "api-reference"}
        for group in groups:
            assert group["label"]
            assert group["description"]
            # Group READMEs are metadata, never documents.
            assert all(document["file"] != "README.md" for document in group["documents"])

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
            group.model_dump(mode="json") for group in list_docs_groups(DOCS_CONTENT_DIR)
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

    async def test_traversal_shaped_names_are_refused(self, harness) -> None:
        response = await harness.get(
            "/api/docs/content",
            params={"group": "../secrets", "file": "secrets.md"},
        )
        assert response.status_code == 400
        response = await harness.get(
            "/api/docs/content",
            params={"group": "concepts", "file": ".env"},
        )
        assert response.status_code == 400


class TestDownload:
    async def test_a_download_comes_back_unchanged_as_an_attachment(self, harness) -> None:
        response = await harness.get(
            "/api/docs/download",
            params={"group": "guides", "file": GRAFANA_DASHBOARD_FILE},
        )
        assert response.status_code == 200
        assert response.headers["content-type"] == "application/json"
        assert (
            response.headers["content-disposition"]
            == f'attachment; filename="{GRAFANA_DASHBOARD_FILE}"'
        )
        assert response.content == (DOCS_CONTENT_DIR / "guides" / GRAFANA_DASHBOARD_FILE).read_bytes()

    async def test_a_download_is_never_listed_as_a_document(self, harness) -> None:
        response = await harness.get("/api/docs/index")
        files = [
            document["file"] for group in response.json() for document in group["documents"]
        ]
        assert all(file.endswith(".md") for file in files)

    async def test_a_document_is_not_a_download(self, harness) -> None:
        response = await harness.get(
            "/api/docs/download", params={"group": "guides", "file": "grafana.md"}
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
        link_pattern = re.compile(r"\]\(/api/docs/download\?group=([^&)\s]+)&file=([^)\s]+)\)")
        links = [
            (document_path, group, file)
            for document_path in sorted(DOCS_CONTENT_DIR.glob("*/*.md"))
            for group, file in link_pattern.findall(document_path.read_text(encoding="utf-8"))
        ]
        assert ("guides", GRAFANA_DASHBOARD_FILE) in [(group, file) for _, group, file in links]
        broken_links = [
            f"{document_path.relative_to(DOCS_CONTENT_DIR)} -> {group}/{file}"
            for document_path, group, file in links
            if not (DOCS_CONTENT_DIR / group / file).is_file()
        ]
        assert broken_links == []


class TestNoServerPathsInRefusals:
    async def test_a_group_readme_missing_frontmatter_names_the_group_not_the_path(
        self, tmp_path, monkeypatch
    ) -> None:
        """The refusal carries the group and the file, never the server's
        absolute path to them."""
        import control_plane.docs as docs_module

        broken_group = tmp_path / "broken-group"
        broken_group.mkdir()
        (broken_group / "README.md").write_text(
            "---\norder: 1\n---\nno required fields here\n", encoding="utf-8"
        )
        monkeypatch.setattr(docs_module, "DOCS_CONTENT_DIR", tmp_path)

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
        assert "docs group 'broken-group' README.md frontmatter is missing 'label'" in detail
        assert str(tmp_path) not in detail
        assert "/workspace" not in detail


class TestLiveViews:
    async def test_the_operations_page_names_its_live_view(self, harness) -> None:
        response = await harness.get("/api/docs/index")
        by_group = {group["name"]: group for group in response.json()}
        api_reference = {
            document["file"]: document for document in by_group["api-reference"]["documents"]
        }
        concepts = {document["file"]: document for document in by_group["concepts"]["documents"]}
        assert api_reference["control-plane-operations.md"]["live"] == "operator-surfaces"
        assert concepts["alert-coverage.md"]["live"] is None

        content = await harness.get(
            "/api/docs/content",
            params={"group": "api-reference", "file": "control-plane-operations.md"},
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


def _write_group(directory, documents: list[tuple[str, int, str | None]]) -> None:
    """A docs group under ``directory``: one document per (file, order, topic)."""
    group = directory / "guides"
    group.mkdir()
    (group / "README.md").write_text(
        "---\nlabel: Guides\ndescription: ___probe___\n---\n", encoding="utf-8"
    )
    for file, order, topic in documents:
        topic_line = f"topic: {topic}\n" if topic is not None else ""
        (group / file).write_text(
            f"---\ntitle: ___probe___\norder: {order}\n{topic_line}---\nbody\n",
            encoding="utf-8",
        )


class TestTopics:
    def test_every_guide_is_listed_under_a_topic(self) -> None:
        """The guides are many, so the page lists them under topics; the other groups
        are short and list their documents without."""
        (guides,) = list_docs_groups(DOCS_CONTENT_DIR, group="guides")
        topics = list(dict.fromkeys(document.topic for document in guides.documents))
        assert None not in topics
        assert topics[0] == "Getting started"
        assert 1 < len(topics) < len(guides.documents)

    def test_a_document_is_listed_with_its_topic(self, tmp_path) -> None:
        _write_group(tmp_path, [("a.md", 1, "Installation"), ("b.md", 2, "Sign-in")])
        (group,) = list_docs_groups(tmp_path)
        assert [(document.file, document.topic) for document in group.documents] == [
            ("a.md", "Installation"),
            ("b.md", "Sign-in"),
        ]

    def test_a_group_without_topics_lists_none(self, tmp_path) -> None:
        _write_group(tmp_path, [("a.md", 1, None), ("b.md", 2, None)])
        (group,) = list_docs_groups(tmp_path)
        assert [document.topic for document in group.documents] == [None, None]

    def test_a_document_without_a_topic_among_topics_is_an_authoring_error(
        self, tmp_path
    ) -> None:
        _write_group(tmp_path, [("a.md", 1, "Installation"), ("b.md", 2, None)])
        with pytest.raises(ValueError, match=r"b\.md names none"):
            list_docs_groups(tmp_path)

    def test_a_topic_listed_in_two_places_is_an_authoring_error(self, tmp_path) -> None:
        _write_group(
            tmp_path,
            [("a.md", 1, "Installation"), ("b.md", 2, "Sign-in"), ("c.md", 3, "Installation")],
        )
        with pytest.raises(ValueError, match=r"'Installation' in two places: 'c\.md'"):
            list_docs_groups(tmp_path)


class TestLinksBetweenDocuments:
    def test_every_link_to_a_document_names_a_document_that_exists(self) -> None:
        """A link between documents is a relative path to a ``.md`` file; the
        Documentation page drops a link whose target it does not know, so a page
        that moves without its links leaves plain text where a link was."""
        link_pattern = re.compile(r"\]\(([^)\s#]+\.md)(?:#[^)]*)?\)")
        broken_links = [
            f"{document_path.relative_to(DOCS_CONTENT_DIR)} -> {target}"
            for document_path in sorted(DOCS_CONTENT_DIR.glob("*/*.md"))
            for target in link_pattern.findall(document_path.read_text(encoding="utf-8"))
            if "://" not in target and not (document_path.parent / target).resolve().is_file()
        ]
        assert broken_links == []
