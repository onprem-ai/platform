"""What a model image downloads, asked from its registry: the manifest's layer sizes,
the platform the node runs, the anonymous token dance, and every unknown answered as
None with its reason logged, never as a refusal."""

import asyncio
import json
import logging

import httpx
import pytest

from control_plane import image_registry_sizes
from control_plane.catalog import CatalogModelImage
from control_plane.image_registry_sizes import (
    DEFAULT_REGISTRY_HOST,
    image_download_bytes,
    image_registry_offer,
    image_repository,
)

DIGEST = "sha256:" + "2c" * 32
AMD64_DIGEST = "sha256:" + "a1" * 32
ARM64_DIGEST = "sha256:" + "b2" * 32
IMAGE = CatalogModelImage(image_reference="vllm/vllm-openai:v0.19.1-cu130", expected_digest=DIGEST)

INDEX = {
    "mediaType": "application/vnd.oci.image.index.v1+json",
    "manifests": [
        {"digest": AMD64_DIGEST, "platform": {"os": "linux", "architecture": "amd64"}},
        {"digest": ARM64_DIGEST, "platform": {"os": "linux", "architecture": "arm64"}},
    ],
}


def _manifest(*sizes: int) -> dict:
    return {
        "mediaType": "application/vnd.oci.image.manifest.v1+json",
        "layers": [{"digest": f"sha256:{index:064x}", "size": size} for index, size in enumerate(sizes)],
    }


def _registry(manifests: dict[str, dict], *, require_token: bool = True) -> httpx.MockTransport:
    """A registry that challenges for an anonymous token, then serves ``manifests``."""

    def handle(request: httpx.Request) -> httpx.Response:
        if request.url.host == "auth.docker.io":
            assert request.url.params["scope"] == "repository:vllm/vllm-openai:pull"
            return httpx.Response(200, json={"token": "___probe___token"})
        assert request.url.host == DEFAULT_REGISTRY_HOST
        if require_token and request.headers.get("authorization") != "Bearer ___probe___token":
            return httpx.Response(
                401,
                headers={
                    "www-authenticate": 'Bearer realm="https://auth.docker.io/token",'
                    'service="registry.docker.io",scope="repository:vllm/vllm-openai:pull"'
                },
            )
        reference = request.url.path.rsplit("/", 1)[-1]
        if reference not in manifests:
            return httpx.Response(404, json={"errors": [{"code": "MANIFEST_UNKNOWN"}]})
        return httpx.Response(200, content=json.dumps(manifests[reference]))

    return httpx.MockTransport(handle)


@pytest.mark.parametrize(
    "reference,registry_host,repository",
    [
        ("vllm/vllm-openai:v1", DEFAULT_REGISTRY_HOST, "vllm/vllm-openai"),
        ("ubuntu:24.04", DEFAULT_REGISTRY_HOST, "library/ubuntu"),
        ("nvcr.io/nvidia/tritonserver:25.01", "nvcr.io", "nvidia/tritonserver"),
        ("10.0.4.12:5000/models/engine:v2", "10.0.4.12:5000", "models/engine"),
        ("localhost/engine:dev", "localhost", "engine"),
    ],
)
def test_the_registry_and_repository_of_a_reference(reference, registry_host, repository) -> None:
    named = image_repository(reference)
    assert (named.registry_host, named.repository) == (registry_host, repository)


async def test_the_size_is_the_layers_of_the_nodes_platform() -> None:
    manifests = {DIGEST: INDEX, AMD64_DIGEST: _manifest(100, 200), ARM64_DIGEST: _manifest(7)}
    async with httpx.AsyncClient(transport=_registry(manifests)) as client:
        assert await image_download_bytes(client, IMAGE, "amd64") == 300
        assert await image_download_bytes(client, IMAGE, "arm64") == 7
        # A node that has not reported its architecture reads as amd64.
        assert await image_download_bytes(client, IMAGE, None) == 300


async def test_a_single_platform_manifest_is_summed_directly() -> None:
    async with httpx.AsyncClient(
        transport=_registry({DIGEST: _manifest(5, 6)}, require_token=False)
    ) as client:
        assert await image_download_bytes(client, IMAGE, "amd64") == 11


async def test_an_unknown_answer_is_none_with_its_reason_logged(caplog) -> None:
    caplog.set_level(logging.INFO, logger="uvicorn.error")
    async with httpx.AsyncClient(transport=_registry({})) as client:
        assert await image_download_bytes(client, IMAGE, "amd64") is None
    assert "vllm/vllm-openai:v0.19.1-cu130" in caplog.text
    assert "HTTP 404" in caplog.text
    assert "MANIFEST_UNKNOWN" in caplog.text


async def test_a_registry_that_needs_credentials_is_none() -> None:
    def handle(request: httpx.Request) -> httpx.Response:
        return httpx.Response(401, headers={"www-authenticate": 'Basic realm="private"'})

    async with httpx.AsyncClient(transport=httpx.MockTransport(handle)) as client:
        assert await image_download_bytes(client, IMAGE, "amd64") is None


async def test_an_unreachable_registry_is_none(caplog) -> None:
    caplog.set_level(logging.INFO, logger="uvicorn.error")

    def handle(request: httpx.Request) -> httpx.Response:
        raise httpx.ConnectError("Name or service not known", request=request)

    async with httpx.AsyncClient(transport=httpx.MockTransport(handle)) as client:
        assert await image_download_bytes(client, IMAGE, "amd64") is None
    assert "ConnectError" in caplog.text


async def test_a_registry_that_does_not_answer_is_none_within_the_bound(
    monkeypatch, caplog
) -> None:
    """The fake never answers (it waits on a gate nobody opens), so only the bound ends
    the lookup: the download request is never held longer than that."""
    caplog.set_level(logging.INFO, logger="uvicorn.error")
    monkeypatch.setattr(image_registry_sizes, "REGISTRY_LOOKUP_TIMEOUT_SECONDS", 0.01)
    never_opened = asyncio.Event()

    async def handle(request: httpx.Request) -> httpx.Response:
        await never_opened.wait()
        raise AssertionError("the gate was opened")

    async with httpx.AsyncClient(transport=httpx.MockTransport(handle)) as client:
        assert await image_download_bytes(client, IMAGE, "amd64") is None
    assert "no answer within" in caplog.text


async def test_an_index_without_the_nodes_platform_is_none() -> None:
    async with httpx.AsyncClient(transport=_registry({DIGEST: INDEX})) as client:
        assert await image_download_bytes(client, IMAGE, "s390x") is None


async def test_an_offer_asks_for_what_a_node_pulls() -> None:
    """By the pinned digest, by the tag only without one; a 404 for it is not-found."""
    by_tag = CatalogModelImage(image_reference=IMAGE.image_reference, expected_digest=None)
    async with httpx.AsyncClient(transport=_registry({DIGEST: INDEX})) as client:
        assert (await image_registry_offer(client, IMAGE)).result == "offered"
        gone = await image_registry_offer(client, by_tag)
    assert gone.result == "not-found"
    assert gone.detail is not None and "HTTP 404 for v0.19.1-cu130" in gone.detail


@pytest.mark.parametrize("status_code", [401, 403, 429, 500])
async def test_an_answer_that_says_nothing_about_the_image_is_not_checked(status_code: int) -> None:
    transport = httpx.MockTransport(lambda _request: httpx.Response(status_code))
    async with httpx.AsyncClient(transport=transport) as client:
        offer = await image_registry_offer(client, IMAGE)
    assert offer.result == "not-checked"
    assert offer.detail


async def test_a_registry_that_cannot_be_reached_is_not_checked() -> None:
    def refuse(request: httpx.Request) -> httpx.Response:
        raise httpx.ConnectError("connection refused", request=request)

    async with httpx.AsyncClient(transport=httpx.MockTransport(refuse)) as client:
        offer = await image_registry_offer(client, IMAGE)
    assert offer.result == "not-checked"
    assert offer.detail is not None and "connection refused" in offer.detail
