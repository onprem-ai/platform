"""The control plane's three Python images (the backend, the API gateway, the
update-sidecar) are built on one Alpine base image, pinned by digest, and every
package the control plane's Alpine images upgrade or add (the three, the edge proxy,
the object storage setup) is pinned to an exact version.

Alpine keeps only the current build of each package, so a pinned version that is
replaced fails the build instead of installing a different one: the pin is what makes a
rebuild install the same bytes (SECURITY.md, supply-chain policy). One digest and one
version of each shared package for the three, so an image is never left behind when
the others move.
"""

import re
from pathlib import Path

REPOSITORY_ROOT = Path(__file__).resolve().parents[5]
PYTHON_IMAGES = {
    "backend": REPOSITORY_ROOT / "planes" / "control" / "backend" / "Dockerfile",
    "api-gateway": REPOSITORY_ROOT / "planes" / "control" / "api-gateway" / "Dockerfile",
    "update-sidecar": REPOSITORY_ROOT / "planes" / "control" / "update-sidecar" / "Dockerfile",
}


#: The other Alpine images, which share the package pins with the three.
OTHER_ALPINE_IMAGES = {
    "frontend": REPOSITORY_ROOT / "planes" / "control" / "frontend" / "Dockerfile",
}
ALPINE_IMAGES = PYTHON_IMAGES | OTHER_ALPINE_IMAGES


def _runtime_stage(dockerfile: Path) -> str:
    text = dockerfile.read_text()
    return text[text.rindex("\nFROM ") :]


def _arguments(stage: str) -> dict[str, str]:
    return dict(re.findall(r"^ARG ([A-Z0-9_]+_VERSION)=(\S+)$", stage, re.MULTILINE))


def test_the_three_python_images_use_one_alpine_base_digest() -> None:
    digests = {
        name: set(re.findall(r"^FROM python:3\.12-alpine@(sha256:[0-9a-f]{64})", path.read_text(), re.MULTILINE))
        for name, path in PYTHON_IMAGES.items()
    }
    assert all(len(found) == 1 for found in digests.values()), digests
    assert len({next(iter(found)) for found in digests.values()}) == 1, digests


def test_every_package_an_image_adds_is_pinned_to_an_exact_version() -> None:
    for name, dockerfile in ALPINE_IMAGES.items():
        stage = _runtime_stage(dockerfile)
        installs = re.findall(r"apk add --no-cache((?:[^\n]*\\\n)*[^\n]*)", stage)
        assert installs, f"{name} adds no packages; its upgrades are pinned there"
        arguments = _arguments(stage)
        for install in installs:
            # The packages run up to the next command of the same RUN.
            packages = install.replace("\\\n", " ").split("&&", 1)[0]
            for package in re.findall(r'"?([a-z0-9][a-z0-9.+_-]*(?:=[^"\s\\]+)?)"?', packages):
                if package.startswith("-"):
                    continue
                assert "=" in package, f"{name} adds {package} without an exact version"
                version = package.split("=", 1)[1]
                resolved = re.sub(r"\$\{([A-Z0-9_]+)\}", lambda match: arguments[match.group(1)], version)
                assert re.fullmatch(r"[0-9][0-9a-z._+]*-r[0-9]+", resolved), (
                    f"{name} pins {package} to {resolved!r}, not an Alpine package version"
                )


def test_the_shared_packages_have_one_version() -> None:
    versions: dict[str, set[str]] = {}
    for dockerfile in ALPINE_IMAGES.values():
        for argument, value in _arguments(_runtime_stage(dockerfile)).items():
            versions.setdefault(argument, set()).add(value)
    assert {argument: found for argument, found in versions.items() if len(found) > 1} == {}


def test_every_alpine_base_image_is_pinned_by_digest() -> None:
    for name, dockerfile in ALPINE_IMAGES.items():
        for line in re.findall(r"^FROM (?:--platform=\S+ )?(\S+)", dockerfile.read_text(), re.MULTILINE):
            assert re.search(r"@sha256:[0-9a-f]{64}$", line), f"{name}: FROM {line} is not pinned by digest"


def test_no_image_keeps_the_base_images_pip() -> None:
    for name, dockerfile in PYTHON_IMAGES.items():
        stage = _runtime_stage(dockerfile)
        assert "python -m pip uninstall --yes --quiet pip" in stage, name
        assert "rm -rf /usr/local/lib/python3.12/ensurepip" in stage, name
