"""Which load generator image a replica benchmark runs.

The load generator (planes/inference/load-generator) is built once per change of its
source, never once per release (release/built-once-images.txt), and every release names
its digest as an on-demand image: in the release manifest, never in the compose file, so
no install pulls it. The installer writes its reference and digest into
the installed release's record (``on_demand_images``), which this control plane mounts
read-only (INSTALLED_RELEASE_FILE). A benchmark runs that image, by digest, unless an
operator set another one (``control_plane_settings.replica_benchmark_image``, the
Configuration API); the inference node pulls it the first time a benchmark starts.

An OCR benchmark runs a second image, the OCR load generator (the same program with the
olmOCR-Bench checker and the headless browser its math tests need,
planes/inference/load-generator/Dockerfile.ocr): the release's ``load-generator-ocr``,
or the operator's ``control_plane_settings.replica_ocr_benchmark_image``. The other
benchmarks never pull it.

A development checkout runs from no installed release, so its benchmarks need the
setting: the locally built image, set once.
"""

import json
import logging
import re
from pathlib import Path

from pydantic import BaseModel, ConfigDict
from sqlalchemy import select
from sqlalchemy.ext.asyncio import AsyncSession

from control_plane.config import settings
from control_plane.models import ControlPlaneSettingsRow

logger = logging.getLogger("uvicorn.error")

#: The load generator's component name in the release manifest and its record.
LOAD_GENERATOR_COMPONENT = "load-generator"
#: The OCR load generator's component name: the image an OCR benchmark runs.
OCR_LOAD_GENERATOR_COMPONENT = "load-generator-ocr"

#: A job plan's image: ``<repository>:<tag>@sha256:<digest>`` (the inference node's job
#: plan subset refuses anything else).
IMAGE_REFERENCE_PATTERN = re.compile(r"^[a-z0-9][a-z0-9._:/-]*:[A-Za-z0-9_][A-Za-z0-9_.-]{0,127}@sha256:[0-9a-f]{64}$")
_DIGEST_PATTERN = re.compile(r"^sha256:[0-9a-f]{64}$")


class BenchmarkImage(BaseModel):
    """The image a benchmark runs and where it comes from."""

    model_config = ConfigDict(extra="forbid", strict=True, frozen=True)

    image: str
    #: "setting": an operator's; "release": the installed release's own.
    source: str


class BenchmarkImageUnavailable(Exception):
    """No image to run: no setting, and no installed release names one. The message
    says what to do."""


def release_load_generator_image(record_path: Path | None, component: str = LOAD_GENERATOR_COMPONENT) -> str | None:
    """The installed release's load generator of that component (the load generator, or
    the OCR load generator), ``<repository>:<tag>@<digest>``; None when no release record
    is mounted, or it names none (a release from before that image was published). An
    unreadable record is logged and answers None."""
    if record_path is None:
        return None
    try:
        record = json.loads(record_path.read_text(encoding="utf-8"))
    except FileNotFoundError:
        return None
    except (OSError, ValueError) as error:
        logger.warning(
            "The installed release's record %s cannot be read (%s: %s), so its load generator "
            "image is unknown; a benchmark needs the replica benchmark image setting until it is.",
            record_path,
            type(error).__name__,
            error,
        )
        return None
    images = record.get("on_demand_images") if isinstance(record, dict) else None
    for image in images if isinstance(images, list) else []:
        if not isinstance(image, dict) or image.get("component") != component:
            continue
        reference, digest = image.get("reference"), image.get("digest")
        if isinstance(reference, str) and isinstance(digest, str) and _DIGEST_PATTERN.match(digest):
            return f"{reference.split('@', 1)[0]}@{digest}"
    return None


async def benchmark_image(database_session: AsyncSession, *, ocr: bool = False) -> BenchmarkImage:
    """The image a benchmark runs now: the operator's setting, else the release's own;
    for an OCR benchmark (``ocr``), the OCR load generator's. Raises
    ``BenchmarkImageUnavailable`` when there is neither."""
    column = (
        ControlPlaneSettingsRow.replica_ocr_benchmark_image if ocr else ControlPlaneSettingsRow.replica_benchmark_image
    )
    configured = await database_session.scalar(select(column))
    if configured:
        return BenchmarkImage(image=configured, source="setting")
    record = Path(settings.installed_release_file) if settings.installed_release_file else None
    released = release_load_generator_image(
        record, OCR_LOAD_GENERATOR_COMPONENT if ocr else LOAD_GENERATOR_COMPONENT
    )
    if released is not None:
        return BenchmarkImage(image=released, source="release")
    if ocr:
        raise BenchmarkImageUnavailable(
            "This control plane has no OCR load generator image to benchmark an OCR model with: it "
            "runs from no installed release that names one (a development checkout, or a release "
            "before the OCR load generator was published). Set one under Configuration with "
            "PUT /api/config/replica-benchmark (replica_ocr_benchmark_image, "
            "<repository>:<tag>@sha256:<digest>), then start the benchmark again. The other "
            "benchmarks do not need it."
        )
    raise BenchmarkImageUnavailable(
        "This control plane has no load generator image to benchmark with: it runs from no "
        "installed release that names one (a development checkout, or a release before the "
        "load generator was published). Set one under Configuration with "
        "PUT /api/config/replica-benchmark (replica_benchmark_image, "
        "<repository>:<tag>@sha256:<digest>), then start the benchmark again."
    )
