"""``GET /llms.txt`` tells an agent how to operate this control plane programmatically.

It is read before the agent holds a key, so it is open; it names the address the agent
used, the release that answers, every skill, and the documentation of that release.
It names nothing that sells the product: no prices, no hardware, no other language.
"""

from collections.abc import AsyncIterator
from pathlib import Path

import pytest
from httpx import ASGITransport, AsyncClient

from control_plane.agent_skills import PLATFORM_REPOSITORY_URL, list_skills
from control_plane.llms_txt import llms_txt, website_documentation_url


@pytest.fixture
async def control_plane_api(tmp_path: Path, monkeypatch: pytest.MonkeyPatch) -> AsyncIterator[AsyncClient]:
    """The control plane answering HTTP, with the installed release recorded as 5.10.4."""
    from control_plane.config import settings

    session_secret_path = tmp_path / "session-key"
    session_secret_path.write_text("test-session-secret", encoding="utf-8")
    monkeypatch.setattr(settings, "session_secret_file", str(session_secret_path))
    installed_release = tmp_path / "release.json"
    installed_release.write_text('{"release": "5.10.4"}', encoding="utf-8")
    monkeypatch.setattr(settings, "installed_release_file", str(installed_release))
    from control_plane.main import fastapi_app

    async with AsyncClient(transport=ASGITransport(app=fastapi_app), base_url="https://10.0.4.10:3443") as client:
        yield client


async def test_llms_txt_is_open_and_names_the_address_and_release(control_plane_api: AsyncClient) -> None:
    answer = await control_plane_api.get("/llms.txt", headers={"x-forwarded-proto": "https"})

    assert answer.status_code == 200
    assert answer.headers["content-type"].startswith("text/markdown")
    text = answer.text
    assert text.startswith("# onprem.ai control plane\n")
    assert "release 5.10.4" in text
    assert "https://10.0.4.10:3443/mcp." in text
    assert "https://10.0.4.10:3443/api/v1/openapi.json" in text
    assert "https://10.0.4.10:3443/mcp-access" in text
    assert "onprem-ai-ctl login 10.0.4.10:3443" in text
    assert "https://www.onprem.ai/en/platform/docs/v5.10/llms.txt" in text
    website = text.index("https://www.onprem.ai/en/platform/docs/v5.10/llms.txt")
    built_in = text.index("Built into this control plane")
    assert website < built_in, "without a key, the website documentation comes first"
    assert "Reading it needs the key" in text
    assert "Reading a skill needs the key" in text
    assert "[Source code](https://github.com/onprem-ai/platform)" in text
    assert "one Git tag per release (`v<version>`)" in text


async def test_llms_txt_is_no_operation_of_the_api(control_plane_api: AsyncClient) -> None:
    """It is no MCP tool: the OpenAPI document, which the MCP endpoint is built from, omits it."""
    document = (await control_plane_api.get("/api/v1/openapi.json")).json()

    assert "/llms.txt" not in document["paths"]


def test_every_skill_is_listed_with_its_description() -> None:
    skills = list_skills()
    text = llms_txt("https://10.0.4.10:3443", "5.10.4", skills)

    assert skills
    for skill in skills:
        assert f"- `{skill.name}`: {skill.description}" in text
    assert '`POST /api/v1/agent-skills/get` (body: `{"name": "<skill>"}`)' in text


def test_the_text_says_a_person_can_copy_instructions_that_need_no_key() -> None:
    """The instructions themselves hold a ticket for one account, so they are not in
    this open text: it tells the agent to ask its person for them."""
    text = llms_txt("https://10.0.4.10:3443", "5.10.4", [])

    get_access = text[text.index("## Get access") : text.index("## Ways in")]
    assert "No key has to be created by hand" in get_access
    assert "copy instructions for their AI agent under Settings > MCP access" in get_access
    assert "Ask your person for them" in get_access
    assert "ticket=" not in text
    assert "agent-key-half-digest" not in text


def test_without_a_host_the_text_names_paths_only() -> None:
    text = llms_txt("", "5.10.4", [])

    assert "Run `onprem-ai-ctl login <address>` once" in text
    assert " /mcp." in text
    for public_address in ("https://www.onprem.ai/", "https://llmstxt.org", PLATFORM_REPOSITORY_URL):
        text = text.replace(public_address, "")
    assert "https://" not in text


def test_the_text_is_for_operating_the_control_plane_only() -> None:
    text = llms_txt("https://10.0.4.10:3443", "5.10.4", list_skills()).lower()

    for word in ("pricing", "price", "eur", "/de/", "server s2", "dell", "rtx"):
        assert word not in text, word


@pytest.mark.parametrize(
    ("release", "url"),
    [
        ("5.10.4", "https://www.onprem.ai/en/platform/docs/v5.10/llms.txt"),
        ("5.11.0-rc.2", "https://www.onprem.ai/en/platform/docs/v5.11/llms.txt"),
        ("12.0.0", "https://www.onprem.ai/en/platform/docs/v12.0/llms.txt"),
        ("unknown", "https://www.onprem.ai/en/platform/docs/llms.txt"),
    ],
)
def test_the_website_documentation_is_that_of_the_minor_release(release: str, url: str) -> None:
    assert website_documentation_url(release) == url
