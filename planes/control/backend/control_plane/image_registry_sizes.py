"""How much a model image downloads, asked from its registry at the moment it is needed.

A download request judges whether a deploy profile's artifacts fit the inference node.
The images' part is asked here, from each image's registry, by the digest the profile
pins: the manifest lists every layer with its compressed size, and the sum is what the
pull downloads. It is a lower bound of the space the image takes once unpacked -- a
pull extracts the layers, usually to more -- so a check built on it refuses only what
cannot fit even then.

Nothing here is stored or cached: every request asks again, and nothing is written into
a deploy profile. An answer the registry cannot give (unreachable, needs credentials,
an unknown manifest shape, slow) is an unknown size, never a refusal: the caller judges
without the image, as it would with no registry at all, and the reason is logged -- as
the operator layout when the reason is a certificate this control plane does not
trust (``certificate_failure_layout``).

The control plane asks anonymously, as the registry's own token endpoint allows for
public images; a registry that requires credentials answers 401 and the size is
unknown. Inference nodes keep their own registry access, which this module never uses.

The preview of a prune or of one image's removal asks the registry one more thing here:
whether it still offers an image at all (``image_registry_offer``).
"""

import asyncio
import logging
import re
from typing import Any, Literal

import httpx
from pydantic import BaseModel, ConfigDict
from starlette.requests import Request

from control_plane.build_version import CONTROL_PLANE_DISTRIBUTION_NAME, installed_build_version
from control_plane.catalog import CatalogModelImage
from control_plane.outbound_http import (
    AsyncHttpClient,
    certificate_failure_layout,
    external_http_client,
)
from control_plane.smoke_test_failures import operator_message

logger = logging.getLogger("uvicorn.error")

#: The registry an image reference without a registry host names.
DEFAULT_REGISTRY_HOST = "registry-1.docker.io"
#: The namespace Docker Hub gives a one-component repository ("ubuntu" is
#: "library/ubuntu").
_DOCKER_HUB_OFFICIAL_NAMESPACE = "library"
#: How long one image's whole lookup (token and manifests) may take: the download
#: request waits for it, so a slow registry costs the operator at most this, once.
REGISTRY_LOOKUP_TIMEOUT_SECONDS = 3.0
#: How long asking whether a registry still has one image may take (token and manifest):
#: a first connection to Docker Hub takes more than 3 seconds, and an unanswered question
#: leaves the operator to decide without it.
REGISTRY_OFFER_TIMEOUT_SECONDS = 10.0

_MANIFEST_MEDIA_TYPES = ", ".join(
    (
        "application/vnd.oci.image.index.v1+json",
        "application/vnd.oci.image.manifest.v1+json",
        "application/vnd.docker.distribution.manifest.list.v2+json",
        "application/vnd.docker.distribution.manifest.v2+json",
    )
)
_INDEX_MEDIA_TYPES = frozenset(
    {
        "application/vnd.oci.image.index.v1+json",
        "application/vnd.docker.distribution.manifest.list.v2+json",
    }
)
_CHALLENGE_PARAMETER = re.compile(r'(\w+)="([^"]*)"')

_STRICT = ConfigDict(extra="forbid", strict=True, frozen=True)


async def image_registry_http_client() -> AsyncHttpClient:
    """The control plane's one pool for registry questions, owned by the application.

    An image registry is a destination outside the machine, so the pool is built by
    ``external_http_client`` (control_plane.outbound_http): TLS is verified with the
    system trust store plus every certificate authority in
    trusted-certificate-authorities/, and the operator's proxy is taken from the
    environment, as httpx reads it. It follows redirects (a registry hands manifests and
    tokens to other hosts).
    """
    return await external_http_client(
        follow_redirects=True,
        timeout=httpx.Timeout(REGISTRY_LOOKUP_TIMEOUT_SECONDS),
        headers={"User-Agent": f"{CONTROL_PLANE_DISTRIBUTION_NAME}/{installed_build_version()}"},
    )


def image_registry_client_of(request: Request) -> AsyncHttpClient:
    """The process's one registry client (main.py's lifespan creates and closes it)."""
    return request.app.state.image_registry_client


class ImageRegistrySizeUnknown(Exception):
    """The registry could not say how much an image downloads; the message says why."""


class ImageRepository(BaseModel):
    """Where one image lives: the registry host and the repository path on it."""

    model_config = _STRICT

    registry_host: str
    repository: str


def image_repository(image_reference: str) -> ImageRepository:
    """The registry host and repository of ``<registry/>repository:tag``.

    The first path component is a registry host when it has a dot or a port or is
    ``localhost``, as Docker reads a reference; otherwise the image is on Docker Hub.
    """
    name = image_reference.rsplit(":", 1)[0] if _has_tag(image_reference) else image_reference
    first, separator, rest = name.partition("/")
    if separator and ("." in first or ":" in first or first == "localhost"):
        return ImageRepository(registry_host=first, repository=rest)
    if not separator:
        return ImageRepository(
            registry_host=DEFAULT_REGISTRY_HOST,
            repository=f"{_DOCKER_HUB_OFFICIAL_NAMESPACE}/{name}",
        )
    return ImageRepository(registry_host=DEFAULT_REGISTRY_HOST, repository=name)


def _has_tag(image_reference: str) -> bool:
    """Whether the last ``:`` separates a tag, not a registry port."""
    last_colon = image_reference.rfind(":")
    return last_colon > image_reference.rfind("/")


def _bearer_challenge(response: httpx.Response) -> dict[str, str] | None:
    header = response.headers.get("www-authenticate", "")
    scheme, _, parameters = header.partition(" ")
    if scheme.lower() != "bearer":
        return None
    return dict(_CHALLENGE_PARAMETER.findall(parameters))


async def _anonymous_token(
    client: AsyncHttpClient, challenge: dict[str, str], repository: str
) -> str:
    realm = challenge.get("realm")
    if not realm:
        raise ImageRegistrySizeUnknown("the registry asked for a token but named no realm")
    params = {"scope": challenge.get("scope") or f"repository:{repository}:pull"}
    if challenge.get("service"):
        params["service"] = challenge["service"]
    response = await client.get(realm, params=params)
    if response.status_code != httpx.codes.OK:
        raise ImageRegistrySizeUnknown(
            f"the registry's token endpoint answered HTTP {response.status_code} for "
            f"anonymous pull access: {response.text[:300]}"
        )
    body = response.json()
    token = body.get("token") or body.get("access_token")
    if not isinstance(token, str) or not token:
        raise ImageRegistrySizeUnknown("the registry's token endpoint answered no token")
    return token


async def _manifest_response(
    client: AsyncHttpClient,
    repository: ImageRepository,
    reference: str,
    token: str | None,
    method: Literal["GET", "HEAD"] = "GET",
) -> tuple[httpx.Response, str | None]:
    """The registry's answer for one manifest and the token to keep using; asks for a
    token once when challenged."""
    url = f"https://{repository.registry_host}/v2/{repository.repository}/manifests/{reference}"
    headers = {"Accept": _MANIFEST_MEDIA_TYPES}
    if token is not None:
        headers["Authorization"] = f"Bearer {token}"
    response = await client.request(method, url, headers=headers)
    if response.status_code == httpx.codes.UNAUTHORIZED and token is None:
        challenge = _bearer_challenge(response)
        if challenge is None:
            raise ImageRegistrySizeUnknown(
                "the registry requires credentials the control plane does not hold"
            )
        token = await _anonymous_token(client, challenge, repository.repository)
        return await _manifest_response(client, repository, reference, token, method)
    return response, token


async def _manifest(
    client: AsyncHttpClient, repository: ImageRepository, reference: str, token: str | None
) -> tuple[dict[str, Any], str | None]:
    """One manifest and the token to keep using."""
    response, token = await _manifest_response(client, repository, reference, token)
    if response.status_code != httpx.codes.OK:
        raise ImageRegistrySizeUnknown(
            f"the registry answered HTTP {response.status_code} for manifest {reference}: "
            f"{response.text[:300]}"
        )
    return response.json(), token


def _platform_manifest_digest(index: dict[str, Any], architecture: str | None) -> str:
    """The linux manifest of an index for ``architecture`` (the node's), else amd64."""
    wanted = architecture or "amd64"
    for entry in index.get("manifests") or []:
        platform = entry.get("platform") or {}
        if platform.get("os") == "linux" and platform.get("architecture") == wanted:
            digest = entry.get("digest")
            if isinstance(digest, str):
                return digest
    raise ImageRegistrySizeUnknown(f"the image's index lists no linux/{wanted} manifest")


def _layers_size(manifest: dict[str, Any]) -> int:
    layers = manifest.get("layers")
    if not isinstance(layers, list) or not layers:
        raise ImageRegistrySizeUnknown("the image's manifest lists no layers")
    total = 0
    for layer in layers:
        size = layer.get("size") if isinstance(layer, dict) else None
        if not isinstance(size, int) or size < 0:
            raise ImageRegistrySizeUnknown("a layer of the image's manifest has no size")
        total += size
    return total


async def _image_download_bytes(
    client: AsyncHttpClient, image: CatalogModelImage, architecture: str | None
) -> int:
    repository = image_repository(image.image_reference)
    # A tag-only image is sized by its tag as the registry answers it now: the image a
    # node pulling it today would get.
    reference = image.expected_digest or image.image_reference.rsplit(":", 1)[1]
    manifest, token = await _manifest(client, repository, reference, None)
    if manifest.get("mediaType") in _INDEX_MEDIA_TYPES or "manifests" in manifest:
        platform_digest = _platform_manifest_digest(manifest, architecture)
        manifest, _ = await _manifest(client, repository, platform_digest, token)
    return _layers_size(manifest)


async def image_download_bytes(
    client: AsyncHttpClient, image: CatalogModelImage, architecture: str | None
) -> int | None:
    """What pulling ``image`` downloads, in bytes, for a node of ``architecture``
    (``amd64``, ``arm64``; None reads as amd64); None when the registry cannot say.

    Bounded by REGISTRY_LOOKUP_TIMEOUT_SECONDS. An unknown is logged with its reason and
    answered as None, because a size the control plane could not learn is never a
    reason to refuse a download.
    """
    try:
        async with asyncio.timeout(REGISTRY_LOOKUP_TIMEOUT_SECONDS):
            return await _image_download_bytes(client, image, architecture)
    except (ImageRegistrySizeUnknown, httpx.HTTPError, TimeoutError, ValueError) as exc:
        if isinstance(exc, TimeoutError):
            reason = f"no answer within {REGISTRY_LOOKUP_TIMEOUT_SECONDS:g} seconds"
        else:
            reason = f"{type(exc).__name__}: {exc}"
        # A certificate this control plane does not trust is the one unknown whose
        # fix the operator can act on: the log line is
        # the operator layout -- the certificate failure's Cause lines and Fix
        # steps under this unknown's first line, the original error text kept as
        # the last Cause line -- and the size stays unknown as before, never a
        # refusal. Every other unknown keeps the one line it always had.
        certificate_failure = certificate_failure_layout(
            exc,
            f"The image registry {image_repository(image.image_reference).registry_host}",
        )
        if certificate_failure is not None:
            logged = operator_message(
                f"The download size of model image {image.image_reference} is unknown, "
                "so the download's space check leaves it out.",
                [certificate_failure.what, *certificate_failure.cause, reason],
                certificate_failure.fix,
            )
        else:
            logged = (
                f"The download size of model image {image.image_reference} is unknown, "
                f"so the download's space check leaves it out: {reason}"
            )
        logger.info("%s", logged)
        return None


class ImageRegistryOffer(BaseModel):
    """What an image's registry answered when asked whether it still has the image."""

    model_config = _STRICT

    result: Literal["offered", "not-found", "not-checked"]
    #: What the registry answered, or why it could not be asked; None when offered.
    detail: str | None


async def image_registry_offer(client: AsyncHttpClient, image: CatalogModelImage) -> ImageRegistryOffer:
    """Whether the registry still has what a node pulls for ``image``: its pinned digest,
    or its tag when none is pinned.

    Only the registry's own 404 for that manifest is ``not-found``. Every other answer
    that is no manifest (credentials needed, unreachable, slow) is ``not-checked`` with
    its reason: it says nothing about the image. Asked with HEAD, which Docker Hub does
    not count as a pull. Bounded by REGISTRY_OFFER_TIMEOUT_SECONDS.
    """
    repository = image_repository(image.image_reference)
    tag = image.image_reference.rsplit(":", 1)[1] if _has_tag(image.image_reference) else "latest"
    reference = image.expected_digest or tag
    try:
        async with asyncio.timeout(REGISTRY_OFFER_TIMEOUT_SECONDS):
            response, _ = await _manifest_response(client, repository, reference, None, "HEAD")
    except TimeoutError:
        reason = f"{repository.registry_host}: no answer within {REGISTRY_OFFER_TIMEOUT_SECONDS:g} seconds"
        return ImageRegistryOffer(result="not-checked", detail=reason)
    except (ImageRegistrySizeUnknown, httpx.HTTPError, ValueError) as exc:
        reason = f"{repository.registry_host}: {type(exc).__name__}: {exc}"
        return ImageRegistryOffer(result="not-checked", detail=reason)
    if response.status_code == httpx.codes.OK:
        return ImageRegistryOffer(result="offered", detail=None)
    answer = f"{repository.registry_host} answered HTTP {response.status_code} for {reference}"
    if response.status_code == httpx.codes.NOT_FOUND:
        return ImageRegistryOffer(result="not-found", detail=answer)
    return ImageRegistryOffer(result="not-checked", detail=answer)
