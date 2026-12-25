"""What the deploy profile reads answer, projected from a profile's built listing entry.

A catalog's built state holds one listing entry per profile (its summary, every
benchmark file with its computed figures, its check counts). The reads answer parts of
it, each by one function here, so they can never disagree:

- ``DeployProfileListRow``: one short row per profile, what a list page draws and
  filters by (GET .../deploy-profiles/list).
- ``DeployProfileRecord``: one profile, the row's fields and what the profile page
  shows besides: one short entry per benchmark file, the agentic results it shows, and
  the stored check result (GET .../deploy-profiles/get).
- ``DeployProfile<Kind>BenchmarkFile``: one benchmark file in full, with the figures the
  control plane computes from it (GET .../deploy-profiles/<kind>-benchmarks/get).

A row's and a record's fields keep the listing entry's own names; a part too long for a
row becomes the fields a person scans of it (``shown_benchmark_file`` of the entry's
``benchmarks`` and ``shown_benchmark_path``).
"""

from __future__ import annotations

from datetime import datetime
from typing import Any, Literal

from pydantic import BaseModel, ConfigDict, JsonValue

from control_plane.ai_deploy_profiles import Capability
from control_plane.deploy_profile_benchmarks import (
    AgenticBenchmarkFigures,
    BenchmarkPeakRates,
    DecisionPeakFigures,
    EmbeddingPeakFigures,
    OcrPeakFigures,
)
from control_plane.deploy_profile_checks.report import CheckReport
from control_plane.model_weight_providers.common import ModelWeightDisplay

#: A benchmark file's kind: the route that answers it is ``<kind>-benchmarks/get``.
BenchmarkKind = Literal["performance", "embedding", "ocr", "decision", "agentic"]

#: Each kind's array in a listing entry, the key of the figures the control plane
#: computes for each of its files, and the entry's path of the file the card shows
#: (None: the agentic results are chosen per suite, ``shown_agentic_results_by_suite``).
BENCHMARK_KIND_FIELDS: dict[BenchmarkKind, tuple[str, str, str | None]] = {
    "performance": ("benchmarks", "peak_rates", "shown_benchmark_path"),
    "embedding": ("embedding_benchmarks", "peak_figures", "shown_embedding_benchmark_path"),
    "ocr": ("ocr_benchmarks", "peak_figures", "shown_ocr_benchmark_path"),
    "decision": ("decision_benchmarks", "peak_figures", "shown_decision_benchmark_path"),
    "agentic": ("agentic_benchmarks", "figures", None),
}

_ROW_CONFIG = ConfigDict(extra="forbid")


class DeployProfileRowDisplay(BaseModel):
    """What the profile's card shows: the marker's ``display`` keys, and ``logo_url``,
    the URL of GET .../deploy-profiles/read-logo that answers the logo (null without
    one to show)."""

    model_config = _ROW_CONFIG

    name: str | None = None
    subtitle: str | None = None
    logo: str | None = None
    logo_url: str | None = None
    short_description: str | None = None
    maturity: str | None = None
    author: str | None = None


class DeployProfileLicense(BaseModel):
    """The model's license as the profile states it in ``model.license``."""

    model_config = _ROW_CONFIG

    expression: str | None = None
    name: str | None = None
    url: str | None = None


class DeployProfileModelWeightSource(BaseModel):
    """One weights source an inference node can download for the profile."""

    model_config = _ROW_CONFIG

    provider: str
    model_weights_cache_key: str
    display: ModelWeightDisplay


class DeployProfileModelImage(BaseModel):
    model_config = _ROW_CONFIG

    model_image_id: str


class DeployProfileSmokeTestPart(BaseModel):
    """One part of a multipart smoke test request: a value, or a file of the profile."""

    model_config = _ROW_CONFIG

    name: str
    value: str | None
    file: str | None
    filename: str | None
    content_type: str | None
    size_bytes: int | None


class DeployProfilePassthroughSmokeTest(BaseModel):
    """The request the profile's passthrough API smoke test sends through the API
    gateway, and the status it expects."""

    model_config = _ROW_CONFIG

    method: str
    path: str
    headers: dict[str, str]
    # The request body as the profile writes it: the operator's own JSON.
    body: dict[str, JsonValue] | None
    multipart: list[DeployProfileSmokeTestPart] | None
    expected_status: int


class DeployProfilePassthroughEndpoint(BaseModel):
    """One endpoint a passthrough API declares: its method and its full API gateway path
    (the rendered ``path_prefix``, then the endpoint), sent after the API gateway's base
    URL as it is."""

    model_config = _ROW_CONFIG

    method: str
    path: str


class DeployProfileBenchmarkFileEntry(BaseModel):
    """One benchmark file of a profile, in short: what it is, when and on which GPUs it
    was measured. ``path`` is relative to the profile; GET
    .../deploy-profiles/<kind>-benchmarks/get answers the file in full."""

    model_config = _ROW_CONFIG

    kind: BenchmarkKind
    path: str
    measured_on: str
    gpu_product: str | None
    gpu_count: int | None


class DeployProfileListRow(BaseModel):
    """One deploy profile as GET .../deploy-profiles/list answers it: what the pages
    draw a card or a table line from, and filter and sort by. The whole record of one
    profile, with the weights and images a download fetches: GET .../deploy-profiles/get."""

    model_config = _ROW_CONFIG

    model_catalog_id: str
    deploy_profile_path: str
    routing_model_id: str
    display: DeployProfileRowDisplay
    issue_description: str | None = None
    tested_on: list[str]
    license: DeployProfileLicense | None = None
    gpu_count: int
    runtime: str | None = None
    weight_format: str | None = None
    speculative_decoding: str | None = None
    params_b: int | float | None = None
    active_params_b: int | float | None = None
    context_length: int | None = None
    release_date: str | None = None
    multimodal: bool = False
    image_input: bool = False
    image_output: bool = False
    reasoning: bool = False
    tool_use: bool = False
    moe: bool = False
    embedding: bool = False
    decisions: bool = False
    # What the deployment takes in and puts out: text, image, audio, video.
    input_modalities: list[str] = []
    output_modalities: list[str] = []
    # What the deployment offers (vision, tools, OCR, decisions, ...), from what the
    # profile declares: the Models page's Capability filter.
    capabilities: list[Capability] = []
    mtp: bool = False
    # The card's figures, each from the shown file of its kind (null without one).
    tps_decode: int | float | None = None
    tps_prefill: int | float | None = None
    plateau_concurrency: int | None = None
    embedding_query_latency_seconds: int | float | None = None
    embedding_indexing_inputs_per_second: int | float | None = None
    ocr_seconds_per_page: int | float | None = None
    ocr_pages_per_minute: int | float | None = None
    ocr_accuracy_score: int | float | None = None
    decision_seconds_per_decision: int | float | None = None
    decision_decisions_per_second: int | float | None = None
    decision_accuracy_score: int | float | None = None
    # The file each kind's card figures come from (null without one).
    shown_benchmark_file: DeployProfileBenchmarkFileEntry | None = None
    shown_embedding_benchmark_file: DeployProfileBenchmarkFileEntry | None = None
    shown_ocr_benchmark_file: DeployProfileBenchmarkFileEntry | None = None
    shown_decision_benchmark_file: DeployProfileBenchmarkFileEntry | None = None
    gateway_path: str | None = None
    passthrough_endpoints: list[DeployProfilePassthroughEndpoint] = []
    passthrough_smoke_test: DeployProfilePassthroughSmokeTest | None = None
    # How many errors and warnings the deploy profile checker reports for the profile.
    check_errors: int
    check_warnings: int


class DeployProfileShownAgenticResult(BaseModel):
    model_config = _ROW_CONFIG

    benchmark: str
    path: str


class DeployProfileRecord(DeployProfileListRow):
    """One deploy profile as GET .../deploy-profiles/get answers it: the list row's
    fields, the weights and images a download fetches, every benchmark file in short,
    the agentic results the profile page shows, and the check result stored with the
    build."""

    sources: list[DeployProfileModelWeightSource]
    images: list[DeployProfileModelImage]

    #: The catalog revision this record was built from.
    built_from_revision_id: str
    #: Every benchmark file of the profile, newest first within each kind.
    benchmark_files: list[DeployProfileBenchmarkFileEntry]
    #: Per agentic suite, the result the page shows for each benchmark and its file.
    shown_agentic_results_by_suite: dict[str, list[DeployProfileShownAgenticResult]]
    #: Container images the profile names that could not be read, with the reason.
    image_errors: list[str]
    #: Everything the deploy profile checker found when the build ran it: the
    #: profile's files at ``built_from_revision_id``, the running checker and the
    #: hardware catalog. POST .../deploy-profiles/check runs the rules again.
    stored_check_result: CheckReport
    #: When the build ran the checker.
    checked_at: datetime


class _DeployProfileBenchmarkFile(BaseModel):
    model_config = _ROW_CONFIG

    model_catalog_id: str
    deploy_profile_path: str
    built_from_revision_id: str
    #: The file's path relative to the profile.
    path: str
    #: The file's content as written, without its ``$schema`` key.
    benchmark: dict[str, JsonValue]


class DeployProfilePerformanceBenchmarkFile(_DeployProfileBenchmarkFile):
    computed_figures: BenchmarkPeakRates


class DeployProfileEmbeddingBenchmarkFile(_DeployProfileBenchmarkFile):
    computed_figures: EmbeddingPeakFigures


class DeployProfileOcrBenchmarkFile(_DeployProfileBenchmarkFile):
    computed_figures: OcrPeakFigures


class DeployProfileDecisionBenchmarkFile(_DeployProfileBenchmarkFile):
    computed_figures: DecisionPeakFigures


class DeployProfileAgenticBenchmarkFile(_DeployProfileBenchmarkFile):
    computed_figures: AgenticBenchmarkFigures


BENCHMARK_FILE_MODELS: dict[BenchmarkKind, type[_DeployProfileBenchmarkFile]] = {
    "performance": DeployProfilePerformanceBenchmarkFile,
    "embedding": DeployProfileEmbeddingBenchmarkFile,
    "ocr": DeployProfileOcrBenchmarkFile,
    "decision": DeployProfileDecisionBenchmarkFile,
    "agentic": DeployProfileAgenticBenchmarkFile,
}


def _benchmark_file_entry(kind: BenchmarkKind, listed: dict[str, Any]) -> DeployProfileBenchmarkFileEntry:
    subject = listed.get("subject")
    gpu = subject.get("hardware", {}).get("gpu") if isinstance(subject, dict) else None
    gpu = gpu if isinstance(gpu, dict) else {}
    return DeployProfileBenchmarkFileEntry(
        kind=kind,
        path=listed["path"],
        measured_on=listed["measured_on"],
        gpu_product=gpu.get("product"),
        gpu_count=gpu.get("count"),
    )


def _shown_file(entry: dict[str, Any], kind: BenchmarkKind) -> DeployProfileBenchmarkFileEntry | None:
    array_key, _figures_key, shown_key = BENCHMARK_KIND_FIELDS[kind]
    shown_path = entry.get(shown_key) if shown_key is not None else None
    if shown_path is None:
        return None
    listed = next((each for each in entry.get(array_key) or [] if each.get("path") == shown_path), None)
    return _benchmark_file_entry(kind, listed) if listed is not None else None


def _row_fields(entry: dict[str, Any], model: type[BaseModel]) -> dict[str, Any]:
    return {name: entry[name] for name in model.model_fields if name in entry}


def deploy_profile_list_row(entry: dict[str, Any]) -> DeployProfileListRow:
    """The list row of one profile, projected from its built listing entry."""
    return DeployProfileListRow.model_validate(
        {
            **_row_fields(entry, DeployProfileListRow),
            "shown_benchmark_file": _shown_file(entry, "performance"),
            "shown_embedding_benchmark_file": _shown_file(entry, "embedding"),
            "shown_ocr_benchmark_file": _shown_file(entry, "ocr"),
            "shown_decision_benchmark_file": _shown_file(entry, "decision"),
        }
    )


def deploy_profile_record(
    entry: dict[str, Any],
    built_from_revision_id: str,
    stored_check_result: CheckReport,
    checked_at: datetime,
) -> DeployProfileRecord:
    """The record of one profile, projected from its built listing entry: the row's
    fields from ``deploy_profile_list_row``, so the two never disagree."""
    row = deploy_profile_list_row(entry)
    benchmark_files = [
        _benchmark_file_entry(kind, listed)
        for kind, (array_key, _figures_key, _shown_key) in BENCHMARK_KIND_FIELDS.items()
        for listed in entry.get(array_key) or []
    ]
    return DeployProfileRecord.model_validate(
        {
            **row.model_dump(),
            "sources": entry.get("sources") or [],
            "images": entry.get("images") or [],
            "built_from_revision_id": built_from_revision_id,
            "benchmark_files": [each.model_dump() for each in benchmark_files],
            "shown_agentic_results_by_suite": entry.get("shown_agentic_results_by_suite") or {},
            "image_errors": entry.get("image_errors") or [],
            "stored_check_result": stored_check_result,
            "checked_at": checked_at,
        }
    )


def deploy_profile_benchmark_file(
    entry: dict[str, Any],
    kind: BenchmarkKind,
    path: str,
    built_from_revision_id: str,
) -> _DeployProfileBenchmarkFile | None:
    """One benchmark file of a profile in full, by its kind and its path relative to the
    profile; None when the profile has no readable file of that kind at that path."""
    array_key, figures_key, _shown_key = BENCHMARK_KIND_FIELDS[kind]
    listed = next((each for each in entry.get(array_key) or [] if each.get("path") == path), None)
    if listed is None:
        return None
    return BENCHMARK_FILE_MODELS[kind].model_validate(
        {
            "model_catalog_id": entry["model_catalog_id"],
            "deploy_profile_path": entry["deploy_profile_path"],
            "built_from_revision_id": built_from_revision_id,
            "path": path,
            "benchmark": {key: value for key, value in listed.items() if key not in ("path", figures_key)},
            "computed_figures": listed[figures_key],
        }
    )


__all__ = [
    "BENCHMARK_FILE_MODELS",
    "BENCHMARK_KIND_FIELDS",
    "BenchmarkKind",
    "DeployProfileAgenticBenchmarkFile",
    "DeployProfileBenchmarkFileEntry",
    "DeployProfileDecisionBenchmarkFile",
    "DeployProfileEmbeddingBenchmarkFile",
    "DeployProfileListRow",
    "DeployProfileOcrBenchmarkFile",
    "DeployProfilePerformanceBenchmarkFile",
    "DeployProfileRecord",
    "deploy_profile_benchmark_file",
    "deploy_profile_list_row",
    "deploy_profile_record",
]
