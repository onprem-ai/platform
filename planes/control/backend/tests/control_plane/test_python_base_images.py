"""The control plane's Alpine images (the backend, the API gateway, the update-sidecar
and the edge proxy) pin their base image by digest and name no package with an exact
version.

Alpine's index keeps only the newest build of each package, so an exact version stops
installing on the day Alpine replaces it, and every image that names it stops building
(SECURITY.md, supply-chain policy). Each image upgrades its base image's packages in
its build instead, and the release's image scan is the gate on the result. One base
digest for the three Python images, so an image is never left behind when the others
move.
"""

import re
from pathlib import Path

REPOSITORY_ROOT = Path(__file__).resolve().parents[5]
PYTHON_IMAGES = {
    "backend": REPOSITORY_ROOT / "planes" / "control" / "backend" / "Dockerfile",
    "api-gateway": REPOSITORY_ROOT / "planes" / "control" / "api-gateway" / "Dockerfile",
    "update-sidecar": REPOSITORY_ROOT / "planes" / "control" / "update-sidecar" / "Dockerfile",
}
#: The other Alpine images.
OTHER_ALPINE_IMAGES = {
    "frontend": REPOSITORY_ROOT / "planes" / "control" / "frontend" / "Dockerfile",
}
ALPINE_IMAGES = PYTHON_IMAGES | OTHER_ALPINE_IMAGES


def _runtime_stage(dockerfile: Path) -> str:
    text = dockerfile.read_text()
    return text[text.rindex("\nFROM ") :]


def _commands(stage: str) -> list[str]:
    """The stage's RUN instructions without comments, each split into its commands."""
    instructions = re.findall(r"^RUN ((?:[^\n]*\\\n)*[^\n]*)", stage, re.MULTILINE)
    return [command.strip() for instruction in instructions for command in instruction.replace("\\\n", " ").split("&&")]


def test_the_three_python_images_use_one_alpine_base_digest() -> None:
    digests = {
        name: set(re.findall(r"^FROM python:3\.12-alpine@(sha256:[0-9a-f]{64})", path.read_text(), re.MULTILINE))
        for name, path in PYTHON_IMAGES.items()
    }
    assert all(len(found) == 1 for found in digests.values()), digests
    assert len({next(iter(found)) for found in digests.values()}) == 1, digests


def test_every_alpine_base_image_is_pinned_by_digest() -> None:
    for name, dockerfile in ALPINE_IMAGES.items():
        for line in re.findall(r"^FROM (?:--platform=\S+ )?(\S+)", dockerfile.read_text(), re.MULTILINE):
            assert re.search(r"@sha256:[0-9a-f]{64}$", line), f"{name}: FROM {line} is not pinned by digest"


def test_every_image_upgrades_its_base_images_packages() -> None:
    for name, dockerfile in ALPINE_IMAGES.items():
        assert "apk upgrade --no-cache" in _commands(_runtime_stage(dockerfile)), (
            f"{name} does not upgrade its base image's packages, so it ships the base image's known findings"
        )


def test_no_package_is_named_with_an_exact_version() -> None:
    for name, dockerfile in ALPINE_IMAGES.items():
        stage = _runtime_stage(dockerfile)
        for command in _commands(stage):
            if not command.startswith("apk "):
                continue
            for word in command.split()[2:]:
                assert not re.search(r"[=<>~]", word), (
                    f"{name} runs `{command}`: {word} names a version, and Alpine stops serving a version "
                    "on the day it replaces it"
                )
        assert not re.search(r"^ARG [A-Z0-9_]+_VERSION=\S+-r[0-9]+$", stage, re.MULTILINE), (
            f"{name} still declares an Alpine package version"
        )


def test_no_image_keeps_the_base_images_pip() -> None:
    for name, dockerfile in PYTHON_IMAGES.items():
        stage = _runtime_stage(dockerfile)
        assert "python -m pip uninstall --yes --quiet pip" in stage, name
        assert "rm -rf /usr/local/lib/python3.12/ensurepip" in stage, name
