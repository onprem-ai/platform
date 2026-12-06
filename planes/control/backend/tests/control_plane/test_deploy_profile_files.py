"""Show definition: a deploy profile's directory as a file tree, and one file of it as text.

The two routes read the catalog content the import wrote to object storage, through
the same index lookup the profile detail uses, so the tests import a real fixture
catalog and call the route functions over it.
"""

from pathlib import Path
from types import SimpleNamespace
from urllib.parse import quote

import pytest
from fastapi import HTTPException
from sqlalchemy import select

from control_plane import catalog
from control_plane.document_object_store import (
    MemoryDocumentObjectStore,
    model_catalog_object_key,
)
from control_plane.deploy_profile_logos import MAX_LOGO_BYTES
from control_plane.models import ModelCatalogRow
# Aliased so pytest does not collect the helpers as tests of this module.
from tests.control_plane.catalog_test_support import (
    CatalogDirectoryForTests,
    import_test_catalog,
    catalog_directory_for_tests,
    test_profile_compose as profile_compose,
    test_profile_marker as profile_marker,
)
from tests.control_plane.sqlite_test_engine import create_sqlite_sessions

_A_USER = SimpleNamespace(username="operator")
PROFILE_PATH = "rtx6k/converted"


def _marker_with_logo() -> str:
    return profile_marker("converted").replace(
        "  subtitle: Test subtitle\n", "  subtitle: Test subtitle\n  logo: assets/logo.svg\n"
    )


#: The fixture profile's logo: a small SVG, as a catalog ships it.
LOGO_SVG = b'<?xml version="1.0"?>\n<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 1 1"/>\n'


def _request_with(object_store: MemoryDocumentObjectStore) -> SimpleNamespace:
    return SimpleNamespace(
        app=SimpleNamespace(state=SimpleNamespace(document_object_store=object_store))
    )


#: The fixture catalog's id, in the form the control plane generates.
FIXTURE_CATALOG_ID = "0199e1a2-0000-7000-8000-00000000f17e"


@pytest.fixture
async def indexed_catalog(tmp_path: Path, monkeypatch: pytest.MonkeyPatch):
    root = tmp_path / "catalog"
    entry = root / "rtx6k" / "converted"
    (entry / "journal").mkdir(parents=True)
    (entry / "licenses").mkdir()
    (entry / "container-files").mkdir()
    (entry / "assets").mkdir()
    (entry / "assets" / "logo.svg").write_bytes(LOGO_SVG)
    (entry / "ai-deploy.yaml").write_text(_marker_with_logo(), encoding="utf-8")
    (entry / "compose.yaml").write_text(profile_compose(), encoding="utf-8")
    (entry / "journal" / "2026-04-25_notes.md").write_text("# Notes\n", encoding="utf-8")
    (entry / "licenses" / "source-0-LICENSE.txt").write_text("MIT\n", encoding="utf-8")
    (entry / "container-files" / "settings.json").write_text('{"a": 1}\n', encoding="utf-8")
    (entry / "container-files" / "chat_template.jinja").write_text("{{ x }}\n", encoding="utf-8")
    (entry / "container-files" / "latin1.txt").write_bytes(b"caf\xe9\n")
    monkeypatch.setattr(CatalogDirectoryForTests, "path", root)
    engine, sessions = await create_sqlite_sessions(tmp_path / "catalog.sqlite")
    object_store = MemoryDocumentObjectStore()
    await import_test_catalog(sessions, object_store, catalog_directory_for_tests(), FIXTURE_CATALOG_ID)
    try:
        yield sessions, object_store
    finally:
        await engine.dispose()


async def _list_files(sessions, object_store, deploy_profile_path: str = PROFILE_PATH):
    async with sessions() as database_session:
        return await catalog.list_deploy_profile_files(
            request=_request_with(object_store),
            model_catalog_id=FIXTURE_CATALOG_ID,
            deploy_profile_path=deploy_profile_path,
            model_catalog_revision_id=None,
            _user=_A_USER,
            database_session=database_session,
        )


async def _read_file(sessions, object_store, path: str):
    async with sessions() as database_session:
        return await catalog.read_deploy_profile_file(
            request=_request_with(object_store),
            model_catalog_id=FIXTURE_CATALOG_ID,
            deploy_profile_path=PROFILE_PATH,
            path=path,
            model_catalog_revision_id=None,
            _user=_A_USER,
            database_session=database_session,
        )


async def test_the_file_tree_nests_directories_first_and_marks_what_opens(
    indexed_catalog,
) -> None:
    sessions, object_store = indexed_catalog
    listing = await _list_files(sessions, object_store)

    assert listing.marker_path == "ai-deploy.yaml"
    # The card's name and subtitle, so a page opened from a link titles itself.
    assert listing.deploy_profile_display_name == "Test Model"
    assert listing.deploy_profile_display_subtitle == "Test subtitle"
    # The card's logo, so the page's title carries the same mark as the card: the URL
    # of the profile's own file at the revision the listing shows.
    assert listing.deploy_profile_display_logo_url == (
        "/api/v1/model-catalog/deploy-profiles/read-logo?"
        f"model_catalog_id={FIXTURE_CATALOG_ID}&deploy_profile_path={quote(PROFILE_PATH, safe='')}"
        f"&model_catalog_revision_id={await _current_revision(sessions)}"
    )
    # Without a README.md, the compose file opens first, ahead of the marker.
    assert listing.default_open_path == "compose.yaml"
    assert [node.name for node in listing.files] == [
        "assets",
        "container-files",
        "journal",
        "licenses",
        "ai-deploy.yaml",
        "compose.yaml",
    ]
    container_files = listing.files[1]
    assert container_files.kind == "directory"
    assert container_files.size_bytes is None
    by_name = {node.name: node for node in container_files.children}
    assert by_name["settings.json"].path == "container-files/settings.json"
    assert by_name["settings.json"].language == "json"
    assert by_name["settings.json"].viewable is True
    # A file of a type the view does not render is listed, but not opened.
    assert by_name["chat_template.jinja"].language is None
    assert by_name["chat_template.jinja"].viewable is False
    assert listing.files[2].children[0].language == "markdown"
    assert listing.files[3].children[0].language == "text"
    assert listing.files[4].language == "yaml"


def _file_node(name: str, *, viewable: bool = True) -> catalog.DeployProfileFileNode:
    return catalog.DeployProfileFileNode(
        name=name,
        path=name,
        kind="file",
        size_bytes=1,
        language="text" if viewable else None,
        viewable=viewable,
        children=[],
    )


@pytest.mark.parametrize(
    ("names", "expected"),
    [
        (["ai-deploy.yaml", "app.yaml", "compose.yaml", "README.md"], "README.md"),
        (["ai-deploy.yaml", "app.yaml", "compose.yaml"], "compose.yaml"),
        (["ai-deploy.yaml", "app.yaml"], "app.yaml"),
        (["ai-deploy.yaml"], "ai-deploy.yaml"),
    ],
)
def test_the_file_opened_first_prefers_readme_then_compose_then_app_then_marker(
    names: list[str], expected: str
) -> None:
    files = [_file_node(name) for name in names]
    assert catalog._default_open_path(files, "ai-deploy.yaml") == expected


def test_a_preferred_file_the_view_cannot_open_is_passed_over() -> None:
    files = [_file_node("README.md", viewable=False), _file_node("ai-deploy.yaml")]
    assert catalog._default_open_path(files, "ai-deploy.yaml") == "ai-deploy.yaml"


@pytest.mark.parametrize(
    ("path", "language", "content"),
    [
        ("journal/2026-04-25_notes.md", "markdown", "# Notes\n"),
        ("licenses/source-0-LICENSE.txt", "text", "MIT\n"),
        ("container-files/settings.json", "json", '{"a": 1}\n'),
    ],
)
async def test_each_rendered_type_is_served_as_text_with_its_language(
    indexed_catalog, path: str, language: str, content: str
) -> None:
    sessions, object_store = indexed_catalog
    served = await _read_file(sessions, object_store, path)
    assert (served.path, served.language, served.content) == (path, language, content)


async def test_the_marker_is_served_byte_for_byte(indexed_catalog) -> None:
    sessions, object_store = indexed_catalog
    served = await _read_file(sessions, object_store, "ai-deploy.yaml")
    assert served.language == "yaml"
    assert served.content == _marker_with_logo()


@pytest.mark.parametrize(
    "path",
    ["../onprem/ai-deploy.yaml", "/ai-deploy.yaml", "journal/../ai-deploy.yaml", "journal"],
)
async def test_a_path_that_is_not_a_listed_file_is_refused_with_the_next_step(
    indexed_catalog, path: str
) -> None:
    sessions, object_store = indexed_catalog
    with pytest.raises(HTTPException) as refusal:
        await _read_file(sessions, object_store, path)
    assert refusal.value.status_code == 404
    assert path in refusal.value.detail
    assert "Reload the page" in refusal.value.detail


async def test_a_file_type_the_view_does_not_render_is_refused_naming_what_it_shows(
    indexed_catalog,
) -> None:
    sessions, object_store = indexed_catalog
    with pytest.raises(HTTPException) as refusal:
        await _read_file(sessions, object_store, "container-files/chat_template.jinja")
    assert refusal.value.status_code == 422
    assert "YAML, JSON, Markdown, and text" in refusal.value.detail


async def test_an_oversized_file_is_refused_before_its_bytes_are_read(
    indexed_catalog, monkeypatch: pytest.MonkeyPatch
) -> None:
    sessions, object_store = indexed_catalog
    async with sessions() as database_session:
        revision_id = await database_session.scalar(
            select(ModelCatalogRow.current_model_catalog_revision_id).where(
                ModelCatalogRow.model_catalog_id == FIXTURE_CATALOG_ID
            )
        )
    key = model_catalog_object_key(FIXTURE_CATALOG_ID, revision_id, "rtx6k/converted/journal/huge.md")
    object_store._objects[key] = b"x" * (catalog.MAX_VIEWABLE_DEPLOY_PROFILE_FILE_BYTES + 1)

    listing = await _list_files(sessions, object_store)
    huge = next(node for node in listing.files[2].children if node.name == "huge.md")
    assert huge.viewable is False

    async def refuse_read(read_key: str) -> bytes:
        raise AssertionError(f"read {read_key} although its size refuses it")

    monkeypatch.setattr(object_store, "read_object", refuse_read)
    with pytest.raises(HTTPException) as refusal:
        await _read_file(sessions, object_store, "journal/huge.md")
    assert refusal.value.status_code == 422
    assert str(catalog.MAX_VIEWABLE_DEPLOY_PROFILE_FILE_BYTES + 1) in refusal.value.detail


async def test_a_file_that_is_not_utf8_is_refused_with_the_decoder_reason(
    indexed_catalog,
) -> None:
    sessions, object_store = indexed_catalog
    with pytest.raises(HTTPException) as refusal:
        await _read_file(sessions, object_store, "container-files/latin1.txt")
    assert refusal.value.status_code == 422
    assert "not UTF-8 text" in refusal.value.detail
    assert "0xe9" in refusal.value.detail


async def test_an_unknown_profile_is_refused_the_way_its_detail_is(indexed_catalog) -> None:
    sessions, object_store = indexed_catalog
    with pytest.raises(HTTPException) as refusal:
        await _list_files(sessions, object_store, "rtx6k/___probe___missing")
    assert refusal.value.status_code == 404
    assert "Reload the model list" in refusal.value.detail


async def test_a_disabled_catalog_is_refused_with_where_to_enable_it(indexed_catalog) -> None:
    sessions, object_store = indexed_catalog
    async with sessions() as database_session:
        registry_row = await database_session.get(ModelCatalogRow, FIXTURE_CATALOG_ID)
        assert registry_row is not None
        registry_row.enabled = False
        await database_session.commit()
    with pytest.raises(HTTPException) as refusal:
        await _list_files(sessions, object_store)
    assert refusal.value.status_code == 422
    assert "Configuration → Catalogs" in refusal.value.detail


async def _read_logo(sessions, object_store, model_catalog_revision_id: str):
    async with sessions() as database_session:
        return await catalog.read_deploy_profile_logo(
            request=_request_with(object_store),
            model_catalog_id=FIXTURE_CATALOG_ID,
            deploy_profile_path=PROFILE_PATH,
            model_catalog_revision_id=model_catalog_revision_id,
            _user=_A_USER,
            database_session=database_session,
        )


async def _current_revision(sessions) -> str:
    async with sessions() as database_session:
        revision_id = await database_session.scalar(
            select(ModelCatalogRow.current_model_catalog_revision_id).where(
                ModelCatalogRow.model_catalog_id == FIXTURE_CATALOG_ID
            )
        )
    assert revision_id is not None
    return revision_id


def _logo_key(revision_id: str) -> str:
    return model_catalog_object_key(FIXTURE_CATALOG_ID, revision_id, "rtx6k/converted/assets/logo.svg")


async def test_the_logo_is_served_from_the_profile_with_its_type_and_a_safe_policy(
    indexed_catalog,
) -> None:
    sessions, object_store = indexed_catalog
    served = await _read_logo(sessions, object_store, await _current_revision(sessions))
    assert served.body == LOGO_SVG
    assert served.media_type == "image/svg+xml"
    # The browser keeps to the type read from the bytes, and an SVG runs no script.
    assert served.headers["X-Content-Type-Options"] == "nosniff"
    assert "default-src 'none'" in served.headers["Content-Security-Policy"]
    assert "sandbox" in served.headers["Content-Security-Policy"]
    # The URL names the revision, so the browser may keep the logo for good.
    assert "immutable" in served.headers["Cache-Control"]


async def test_a_logo_at_another_revision_is_refused_with_the_next_step(indexed_catalog) -> None:
    sessions, object_store = indexed_catalog
    with pytest.raises(HTTPException) as refusal:
        await _read_logo(sessions, object_store, "___probe___revision")
    assert refusal.value.status_code == 404
    assert "Reload the page" in refusal.value.detail


async def test_a_logo_file_that_is_not_an_image_is_refused_naming_the_file(
    indexed_catalog,
) -> None:
    sessions, object_store = indexed_catalog
    revision_id = await _current_revision(sessions)
    object_store._objects[_logo_key(revision_id)] = b"<html><script>alert(1)</script></html>"
    with pytest.raises(HTTPException) as refusal:
        await _read_logo(sessions, object_store, revision_id)
    assert refusal.value.status_code == 422
    assert "assets/logo.svg" in refusal.value.detail
    assert "not an SVG, PNG or WebP image" in refusal.value.detail


async def test_an_oversized_logo_is_refused_before_its_bytes_are_read(
    indexed_catalog, monkeypatch: pytest.MonkeyPatch
) -> None:
    sessions, object_store = indexed_catalog
    revision_id = await _current_revision(sessions)
    object_store._objects[_logo_key(revision_id)] = b"x" * (MAX_LOGO_BYTES + 1)

    async def refuse_read(read_key: str) -> bytes:
        raise AssertionError(f"read {read_key} although its size refuses it")

    monkeypatch.setattr(object_store, "read_object", refuse_read)
    with pytest.raises(HTTPException) as refusal:
        await _read_logo(sessions, object_store, revision_id)
    assert refusal.value.status_code == 422
    assert str(MAX_LOGO_BYTES + 1) in refusal.value.detail


async def test_a_missing_logo_file_is_refused_naming_the_path(indexed_catalog) -> None:
    sessions, object_store = indexed_catalog
    revision_id = await _current_revision(sessions)
    del object_store._objects[_logo_key(revision_id)]
    with pytest.raises(HTTPException) as refusal:
        await _read_logo(sessions, object_store, revision_id)
    assert refusal.value.status_code == 404
    assert "assets/logo.svg" in refusal.value.detail


async def _find(sessions, path: str):
    async with sessions() as database_session:
        return await catalog.find_deploy_profile_by_path(
            model_catalog_id=FIXTURE_CATALOG_ID,
            path=path,
            _user=_A_USER,
            database_session=database_session,
        )


@pytest.mark.parametrize(
    ("path", "path_in_profile"),
    [
        ("rtx6k/converted", None),
        ("/rtx6k/converted/", None),
        ("rtx6k/converted/compose.yaml", "compose.yaml"),
        ("rtx6k/converted/journal/2026-04-25_notes.md", "journal/2026-04-25_notes.md"),
        ("rtx6k/converted/journal", "journal"),
        # Not checked to exist: read-file says whether it does.
        ("rtx6k/converted/___probe___-missing.yaml", "___probe___-missing.yaml"),
    ],
)
async def test_a_repository_path_is_split_at_the_profile_that_holds_it(
    indexed_catalog, path: str, path_in_profile: str | None
) -> None:
    """A page address names a file by its path from the repository's root, the way a git
    hosting site does; the control plane says which profile holds it."""
    sessions, _object_store = indexed_catalog
    found = await _find(sessions, path)
    assert found.deploy_profile_path == PROFILE_PATH
    assert found.path_in_profile == path_in_profile


@pytest.mark.parametrize("path", ["rtx6k", "rtx6k/converted-other/compose.yaml", "___probe___/x"])
async def test_a_path_no_profile_holds_is_refused_naming_where_paths_come_from(
    indexed_catalog, path: str
) -> None:
    sessions, _object_store = indexed_catalog
    with pytest.raises(HTTPException) as refusal:
        await _find(sessions, path)
    assert refusal.value.status_code == 404
    assert repr(path.strip("/")) in refusal.value.detail
    assert "deploy_profile_path" in refusal.value.detail


def test_the_longest_profile_path_holding_a_path_wins() -> None:
    assert catalog.deploy_profile_holding(["a", "a/b"], "a/b/c.yaml") == ("a/b", "c.yaml")
    assert catalog.deploy_profile_holding(["a/b", "a"], "a/x.yaml") == ("a", "x.yaml")
    assert catalog.deploy_profile_holding(["a/b"], "a/bc") is None
