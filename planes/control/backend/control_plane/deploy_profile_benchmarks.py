"""A deploy profile's benchmark files: how fast the profile ran, on which GPUs.

A profile keeps each benchmark as a file of its own in ``benchmarks/``, named
``<YYYY-MM-DD>-<HHMM>Z-llmperfbench.yaml`` after the UTC time its run started (such as
``2026-11-10-0428Z-llmperfbench.yaml``), so the names of one day's runs sort in the order
they ran, and written against
``json_schemas/ai-deploy-profiles/v1.1.0/benchmark.schema.json`` (a file of
1.0.0, ``.../v1/...``, still reads). A replica benchmark answers
its result in this format (``control_plane.replica_benchmarks``), and anyone who measured
the profile on other GPUs, or after a tuning change, adds a file beside the others. The
marker never holds figures.

Results compare when their workload ids share a name and a major version
(``mixed-load/1.0.0`` with ``mixed-load/1.2.0``); the load generator defines every
workload and every figure.

The model card shows the newest benchmark on the GPUs the profile is qualified on; every
benchmark file is listed with the profile, with its highest rates (``peak_rates``), which
the card and the profile's overview page both show. Deployment never reads them.
"""

import posixpath
from datetime import UTC, datetime
from typing import Any, Literal, TypeVar, get_args

from pydantic import BaseModel, ConfigDict, Field

from control_plane.ai_deploy_schema import AiDeploySchemaError

#: Where a profile keeps its benchmark files, relative to its directory.
BENCHMARKS_DIRECTORY = "benchmarks"

#: The file name after the run's start time: <YYYY-MM-DD>-<HHMM>Z-llmperfbench.yaml.
BENCHMARK_FILE_SUFFIX = "llmperfbench"
#: An embeddings benchmark's file name: <YYYY-MM-DD>-<HHMM>Z-embedperfbench.yaml. The
#: name is for people; a file's ``$schema`` decides its kind.
EMBEDDING_BENCHMARK_FILE_SUFFIX = "embedperfbench"
#: An OCR benchmark's file name: <YYYY-MM-DD>-<HHMM>Z-ocrperfbench.yaml.
OCR_BENCHMARK_FILE_SUFFIX = "ocrperfbench"
#: A decision benchmark's file name: <YYYY-MM-DD>-<HHMM>Z-decisionperfbench.yaml.
DECISION_BENCHMARK_FILE_SUFFIX = "decisionperfbench"
#: An agentic benchmark's file name: <YYYY-MM-DD>-<HHMM>Z-agentbench-<suite>.yaml.
AGENTIC_BENCHMARK_FILE_SUFFIX = "agentbench"

#: The level series a result may carry, in the order a file writes them; every one is
#: an array with one value per level, in the order of ``concurrency``.
LEVEL_SERIES: tuple[str, ...] = (
    "window_seconds",
    "requests",
    "requests_failed",
    "requests_per_second",
    "prefill_tokens_per_second",
    "decode_tokens_per_second",
    "decode_tokens_per_second_cv",
    "time_to_first_token_seconds_p50",
    "time_to_first_token_seconds_p90",
    "time_to_first_token_seconds_p95",
    "inter_token_latency_seconds_p50",
    "inter_token_latency_seconds_p90",
    "inter_token_latency_seconds_p95",
    "request_latency_seconds_p50",
    "request_latency_seconds_p90",
    "request_latency_seconds_p95",
    "prompt_tokens_mean",
    "prompt_tokens_stddev",
    "completion_tokens_mean",
    "completion_tokens_stddev",
)

_DOCUMENT = ConfigDict(extra="forbid", strict=True, populate_by_name=True)

StopReason = Literal["plateau", "request-failed", "time-to-first-token-limit", "max-concurrency", "cancelled"]


class BenchmarkGpu(BaseModel):
    model_config = _DOCUMENT

    product: str
    count: int


class BenchmarkHardware(BaseModel):
    model_config = _DOCUMENT

    gpu: BenchmarkGpu


class BenchmarkEngine(BaseModel):
    model_config = _DOCUMENT

    image: str


class BenchmarkSubject(BaseModel):
    """What was measured."""

    model_config = _DOCUMENT

    hardware: BenchmarkHardware
    engine: BenchmarkEngine
    compose_sha256: str


class BenchmarkLoadGenerator(BaseModel):
    model_config = _DOCUMENT

    image: str
    version: str | None = None


class BenchmarkRun(BaseModel):
    model_config = _DOCUMENT

    load_generator: BenchmarkLoadGenerator


class BenchmarkLevels(BaseModel):
    """The levels of one result, as columns: one value per level in each series."""

    model_config = _DOCUMENT

    concurrency: list[int]
    window_seconds: list[float | None] | None = None
    requests: list[float | None] | None = None
    requests_failed: list[float | None] | None = None
    requests_per_second: list[float | None] | None = None
    prefill_tokens_per_second: list[float | None] | None = None
    decode_tokens_per_second: list[float | None] | None = None
    decode_tokens_per_second_cv: list[float | None] | None = None
    time_to_first_token_seconds_p50: list[float | None] | None = None
    time_to_first_token_seconds_p90: list[float | None] | None = None
    time_to_first_token_seconds_p95: list[float | None] | None = None
    inter_token_latency_seconds_p50: list[float | None] | None = None
    inter_token_latency_seconds_p90: list[float | None] | None = None
    inter_token_latency_seconds_p95: list[float | None] | None = None
    request_latency_seconds_p50: list[float | None] | None = None
    request_latency_seconds_p90: list[float | None] | None = None
    request_latency_seconds_p95: list[float | None] | None = None
    prompt_tokens_mean: list[float | None] | None = None
    prompt_tokens_stddev: list[float | None] | None = None
    completion_tokens_mean: list[float | None] | None = None
    completion_tokens_stddev: list[float | None] | None = None

    def at(self, series: str, concurrency: int) -> float | None:
        """The series' value at one concurrency; None when the level or the value is not
        there, or the series is shorter than the levels."""
        values = getattr(self, series)
        if values is None or concurrency not in self.concurrency:
            return None
        index = self.concurrency.index(concurrency)
        return values[index] if index < len(values) else None

    def series_of_other_length(self) -> list[str]:
        """Every series whose length differs from the number of levels."""
        return [
            name
            for name in LEVEL_SERIES
            if getattr(self, name) is not None and len(getattr(self, name)) != len(self.concurrency)
        ]


class BenchmarkResult(BaseModel):
    model_config = _DOCUMENT

    workload: str
    stop_reason: StopReason
    plateau_concurrency: int | None = None
    levels: BenchmarkLevels

    @property
    def workload_name(self) -> str:
        return self.workload.split("/", 1)[0]


class DeployProfileBenchmark(BaseModel):
    """One benchmark file of a profile, as written."""

    model_config = _DOCUMENT

    schema_id: str = Field(alias="$schema")
    #: The UTC time the run started (``2026-11-08T10:00:00Z``), or only its day
    #: (``2026-11-08``) in a file written before the time was recorded. Both sort as text:
    #: a day sorts before every time of that day.
    measured_on: str
    measured_by: str | None = None
    subject: BenchmarkSubject
    run: BenchmarkRun
    results: list[BenchmarkResult]
    journal: str | None = None

    def result(self, workload_name: str) -> BenchmarkResult | None:
        """The result of a workload by its name, whatever its version."""
        return next((result for result in self.results if result.workload_name == workload_name), None)


class BenchmarkFileProblem(BaseModel):
    """A benchmark file that could not be read, with the complete reason."""

    model_config = ConfigDict(extra="forbid", strict=True)

    path: str
    reason: str
    #: The benchmark file schema the file names, when a later release added it and this
    #: control plane ships no reader for it. Nothing is wrong with such a file: it is
    #: left off the card and reported as a hint. None for a file that is broken.
    schema_of_a_later_release: str | None = None


# --- embeddings benchmark files -----------------------------------------------------------

#: The level series an embeddings result may carry, in the order a file writes them.
EMBEDDING_LEVEL_SERIES: tuple[str, ...] = (
    "window_seconds",
    "requests",
    "requests_failed",
    "inputs_per_second",
    "input_tokens_per_second",
    "request_latency_seconds_p50",
    "request_latency_seconds_p90",
    "request_latency_seconds_p95",
)

EmbeddingStopReason = Literal["plateau", "request-failed", "max-concurrency", "cancelled"]


class EmbeddingBenchmarkLevels(BaseModel):
    """The levels of one embeddings result, as columns: one value per level in each series."""

    model_config = _DOCUMENT

    concurrency: list[int]
    window_seconds: list[float | None] | None = None
    requests: list[float | None] | None = None
    requests_failed: list[float | None] | None = None
    inputs_per_second: list[float | None] | None = None
    input_tokens_per_second: list[float | None] | None = None
    request_latency_seconds_p50: list[float | None] | None = None
    request_latency_seconds_p90: list[float | None] | None = None
    request_latency_seconds_p95: list[float | None] | None = None

    def series_of_other_length(self) -> list[str]:
        """Every series whose length differs from the number of levels."""
        return [
            name
            for name in EMBEDDING_LEVEL_SERIES
            if getattr(self, name) is not None and len(getattr(self, name)) != len(self.concurrency)
        ]


class EmbeddingBenchmarkResult(BaseModel):
    model_config = _DOCUMENT

    workload: str
    vector_dimensions: int | None = None
    stop_reason: EmbeddingStopReason
    plateau_concurrency: int | None = None
    levels: EmbeddingBenchmarkLevels


class NotRunWorkload(BaseModel):
    """A workload of the run that was not measured, and why."""

    model_config = _DOCUMENT

    workload: str
    reason: str


class DeployProfileEmbeddingBenchmark(BaseModel):
    """One embeddings benchmark file of a profile, as written."""

    model_config = _DOCUMENT

    schema_id: str = Field(alias="$schema")
    measured_on: str
    measured_by: str | None = None
    subject: BenchmarkSubject
    run: BenchmarkRun
    results: list[EmbeddingBenchmarkResult]
    not_run: list[NotRunWorkload] | None = None
    journal: str | None = None


def read_embedding_benchmark_files(
    profile_files: dict[str, bytes],
) -> tuple[list[tuple[str, DeployProfileEmbeddingBenchmark]], list[BenchmarkFileProblem]]:
    """Every embeddings benchmark file of a profile that reads, by path, and every one
    that names an embeddings benchmark schema and does not read, with its reason. A file
    that names no embeddings schema is a text generation benchmark's
    (``read_benchmark_files``)."""
    from control_plane.ai_deploy_profiles import benchmark_file_names_embedding_schema, parse_embedding_benchmark_file

    benchmarks: list[tuple[str, DeployProfileEmbeddingBenchmark]] = []
    problems: list[BenchmarkFileProblem] = []
    for path in benchmark_file_paths(profile_files):
        if not benchmark_file_names_embedding_schema(profile_files[path]):
            continue
        try:
            benchmarks.append((path, parse_embedding_benchmark_file(path, profile_files[path])))
        except AiDeploySchemaError as error:
            problems.append(BenchmarkFileProblem(path=path, reason=str(error)))
    return benchmarks, problems


def embedding_benchmark_file_name(run_started_at: datetime) -> str:
    """Where the embeddings benchmark of a run that started at that moment belongs in the
    profile directory: its UTC date, hour and minute, with ``Z`` saying the time is UTC."""
    started = run_started_at.astimezone(UTC)
    return f"{BENCHMARKS_DIRECTORY}/{started:%Y-%m-%d-%H%M}Z-{EMBEDDING_BENCHMARK_FILE_SUFFIX}.yaml"


def benchmark_file_paths(profile_files: dict[str, bytes]) -> list[str]:
    """The profile's benchmark files, by their path relative to the profile, sorted."""
    return sorted(
        path
        for path in profile_files
        if posixpath.dirname(path) == BENCHMARKS_DIRECTORY and path.endswith((".yaml", ".yml"))
    )


def read_benchmark_file(path: str, data: bytes) -> DeployProfileBenchmark:
    """One benchmark file, validated against its schema. Raises ``AiDeploySchemaError``
    with every violation, or for a file that is not YAML."""
    from control_plane.ai_deploy_profiles import parse_benchmark_file

    return parse_benchmark_file(path, data)


def read_benchmark_files(
    profile_files: dict[str, bytes],
) -> tuple[list[tuple[str, DeployProfileBenchmark]], list[BenchmarkFileProblem]]:
    """Every text generation benchmark file of a profile that reads, by path, and every
    one that does not with its reason. A file that names an embeddings, an OCR or a
    decision benchmark schema is read by ``read_embedding_benchmark_files``,
    ``read_ocr_benchmark_files`` or ``read_decision_benchmark_files``, one that names an
    agentic benchmark schema by ``read_agentic_benchmark_files``."""
    from control_plane.ai_deploy_profiles import (
        benchmark_file_names_agentic_schema,
        benchmark_file_names_decision_schema,
        benchmark_file_names_embedding_schema,
        benchmark_file_names_ocr_schema,
        benchmark_file_schema_of_a_later_release,
    )

    benchmarks: list[tuple[str, DeployProfileBenchmark]] = []
    problems: list[BenchmarkFileProblem] = []
    for path in benchmark_file_paths(profile_files):
        if (
            benchmark_file_names_embedding_schema(profile_files[path])
            or benchmark_file_names_ocr_schema(profile_files[path])
            or benchmark_file_names_decision_schema(profile_files[path])
            or benchmark_file_names_agentic_schema(profile_files[path])
        ):
            continue
        later_schema = benchmark_file_schema_of_a_later_release(profile_files[path])
        if later_schema is not None:
            # A kind or a version a later release added. A catalog is read by control
            # planes of many releases, so this is a correct file this one cannot read:
            # the checker reports it as a hint, never as a warning.
            problems.append(
                BenchmarkFileProblem(
                    path=path,
                    reason=(
                        f"{path} is a benchmark file in a format of a later release ({later_schema}), "
                        "which this control plane does not read"
                    ),
                    schema_of_a_later_release=later_schema,
                )
            )
            continue
        try:
            benchmarks.append((path, read_benchmark_file(path, profile_files[path])))
        except AiDeploySchemaError as error:
            problems.append(BenchmarkFileProblem(path=path, reason=str(error)))
    return benchmarks, problems


# --- OCR benchmark files -----------------------------------------------------------------

#: The level series an OCR result may carry, in the order a file writes them.
OCR_LEVEL_SERIES: tuple[str, ...] = (
    "window_seconds",
    "requests",
    "requests_failed",
    "pages_truncated",
    "pages_per_minute",
    "seconds_per_page_p50",
    "seconds_per_page_p90",
    "seconds_per_page_p95",
    "time_to_first_token_seconds_p50",
    "time_to_first_token_seconds_p95",
    "prompt_tokens_mean",
    "completion_tokens_mean",
)


class OcrBenchmarkLevels(BaseModel):
    """The levels of one OCR result, as columns: one value per level in each series."""

    model_config = _DOCUMENT

    concurrency: list[int]
    window_seconds: list[float | None] | None = None
    requests: list[float | None] | None = None
    requests_failed: list[float | None] | None = None
    pages_truncated: list[float | None] | None = None
    pages_per_minute: list[float | None] | None = None
    seconds_per_page_p50: list[float | None] | None = None
    seconds_per_page_p90: list[float | None] | None = None
    seconds_per_page_p95: list[float | None] | None = None
    time_to_first_token_seconds_p50: list[float | None] | None = None
    time_to_first_token_seconds_p95: list[float | None] | None = None
    prompt_tokens_mean: list[float | None] | None = None
    completion_tokens_mean: list[float | None] | None = None

    def series_of_other_length(self) -> list[str]:
        """Every series whose length differs from the number of levels."""
        return [
            name
            for name in OCR_LEVEL_SERIES
            if getattr(self, name) is not None and len(getattr(self, name)) != len(self.concurrency)
        ]


class OcrAccuracyGroup(BaseModel):
    """The accuracy of one group of the olmOCR-Bench checker's tests."""

    model_config = _DOCUMENT

    name: str
    tests: int
    score: float


class OcrAccuracy(BaseModel):
    """How right an OCR full pass's page texts are, as the olmOCR-Bench checker scores
    them: ``score`` is the mean of the groups' scores."""

    model_config = _DOCUMENT

    score: float
    groups: list[OcrAccuracyGroup]


class OcrFullPass(BaseModel):
    """An OCR workload's full pass: every page of its set read once."""

    model_config = _DOCUMENT

    concurrency: int
    window_seconds: float | None = None
    requests: int
    requests_failed: int | None = None
    pages_truncated: int | None = None
    pages_per_minute: float | None = None
    accuracy: OcrAccuracy | None = None


class OcrBenchmarkResult(BaseModel):
    model_config = _DOCUMENT

    workload: str
    stop_reason: EmbeddingStopReason
    plateau_concurrency: int | None = None
    levels: OcrBenchmarkLevels
    full_pass: OcrFullPass | None = None


class DeployProfileOcrBenchmark(BaseModel):
    """One OCR benchmark file of a profile, as written."""

    model_config = _DOCUMENT

    schema_id: str = Field(alias="$schema")
    measured_on: str
    measured_by: str | None = None
    subject: BenchmarkSubject
    run: BenchmarkRun
    results: list[OcrBenchmarkResult]
    not_run: list[NotRunWorkload] | None = None
    journal: str | None = None


def read_ocr_benchmark_files(
    profile_files: dict[str, bytes],
) -> tuple[list[tuple[str, DeployProfileOcrBenchmark]], list[BenchmarkFileProblem]]:
    """Every OCR benchmark file of a profile that reads, by path, and every one that names
    an OCR benchmark schema and does not read, with its reason."""
    from control_plane.ai_deploy_profiles import benchmark_file_names_ocr_schema, parse_ocr_benchmark_file

    benchmarks: list[tuple[str, DeployProfileOcrBenchmark]] = []
    problems: list[BenchmarkFileProblem] = []
    for path in benchmark_file_paths(profile_files):
        if not benchmark_file_names_ocr_schema(profile_files[path]):
            continue
        try:
            benchmarks.append((path, parse_ocr_benchmark_file(path, profile_files[path])))
        except AiDeploySchemaError as error:
            problems.append(BenchmarkFileProblem(path=path, reason=str(error)))
    return benchmarks, problems


def ocr_benchmark_file_name(run_started_at: datetime) -> str:
    """Where the OCR benchmark of a run that started at that moment belongs in the
    profile directory: its UTC date, hour and minute, with ``Z`` saying the time is UTC."""
    started = run_started_at.astimezone(UTC)
    return f"{BENCHMARKS_DIRECTORY}/{started:%Y-%m-%d-%H%M}Z-{OCR_BENCHMARK_FILE_SUFFIX}.yaml"


# --- decision benchmark files -------------------------------------------------------------

#: The level series a decision result may carry, in the order a file writes them.
DECISION_LEVEL_SERIES: tuple[str, ...] = (
    "window_seconds",
    "requests",
    "requests_failed",
    "decisions_correct",
    "decisions_per_second",
    "seconds_per_decision_p50",
    "seconds_per_decision_p90",
    "seconds_per_decision_p95",
    "prompt_tokens_mean",
)


class DecisionBenchmarkLevels(BaseModel):
    """The levels of one decision result, as columns: one value per level in each series."""

    model_config = _DOCUMENT

    concurrency: list[int]
    window_seconds: list[float | None] | None = None
    requests: list[float | None] | None = None
    requests_failed: list[float | None] | None = None
    decisions_correct: list[float | None] | None = None
    decisions_per_second: list[float | None] | None = None
    seconds_per_decision_p50: list[float | None] | None = None
    seconds_per_decision_p90: list[float | None] | None = None
    seconds_per_decision_p95: list[float | None] | None = None
    prompt_tokens_mean: list[float | None] | None = None

    def series_of_other_length(self) -> list[str]:
        """Every series whose length differs from the number of levels."""
        return [
            name
            for name in DECISION_LEVEL_SERIES
            if getattr(self, name) is not None and len(getattr(self, name)) != len(self.concurrency)
        ]


class DecisionAccuracyGroup(BaseModel):
    """The accuracy of one group of a full pass's cases."""

    model_config = _DOCUMENT

    name: str
    cases: int
    score: float


class DecisionAccuracy(BaseModel):
    """How right a decision full pass's answers are."""

    model_config = _DOCUMENT

    score: float
    expected_calibration_error: float | None = None
    groups: list[DecisionAccuracyGroup]


class DecisionFullPass(BaseModel):
    """A decision workload's full pass: every case of its set sent once."""

    model_config = _DOCUMENT

    concurrency: int
    window_seconds: float | None = None
    requests: int
    requests_failed: int | None = None
    decisions_per_second: float | None = None
    accuracy: DecisionAccuracy | None = None


class DecisionBenchmarkResult(BaseModel):
    model_config = _DOCUMENT

    workload: str
    stop_reason: EmbeddingStopReason
    plateau_concurrency: int | None = None
    levels: DecisionBenchmarkLevels
    full_pass: DecisionFullPass | None = None


class DeployProfileDecisionBenchmark(BaseModel):
    """One decision benchmark file of a profile, as written."""

    model_config = _DOCUMENT

    schema_id: str = Field(alias="$schema")
    measured_on: str
    measured_by: str | None = None
    subject: BenchmarkSubject
    run: BenchmarkRun
    results: list[DecisionBenchmarkResult]
    not_run: list[NotRunWorkload] | None = None
    journal: str | None = None


def read_decision_benchmark_files(
    profile_files: dict[str, bytes],
) -> tuple[list[tuple[str, DeployProfileDecisionBenchmark]], list[BenchmarkFileProblem]]:
    """Every decision benchmark file of a profile that reads, by path, and every one that
    names a decision benchmark schema and does not read, with its reason."""
    from control_plane.ai_deploy_profiles import benchmark_file_names_decision_schema, parse_decision_benchmark_file

    benchmarks: list[tuple[str, DeployProfileDecisionBenchmark]] = []
    problems: list[BenchmarkFileProblem] = []
    for path in benchmark_file_paths(profile_files):
        if not benchmark_file_names_decision_schema(profile_files[path]):
            continue
        try:
            benchmarks.append((path, parse_decision_benchmark_file(path, profile_files[path])))
        except AiDeploySchemaError as error:
            problems.append(BenchmarkFileProblem(path=path, reason=str(error)))
    return benchmarks, problems


def decision_benchmark_file_name(run_started_at: datetime) -> str:
    """Where the decision benchmark of a run that started at that moment belongs in the
    profile directory: its UTC date, hour and minute, with ``Z`` saying the time is UTC."""
    started = run_started_at.astimezone(UTC)
    return f"{BENCHMARKS_DIRECTORY}/{started:%Y-%m-%d-%H%M}Z-{DECISION_BENCHMARK_FILE_SUFFIX}.yaml"


_AnyBenchmark = TypeVar(
    "_AnyBenchmark",
    DeployProfileBenchmark,
    DeployProfileEmbeddingBenchmark,
    DeployProfileOcrBenchmark,
    DeployProfileDecisionBenchmark,
    "DeployProfileAgenticBenchmark",
)


def card_benchmark(
    benchmarks: list[tuple[str, _AnyBenchmark]], qualified_products: list[str]
) -> tuple[str, _AnyBenchmark] | None:
    """The benchmark the model card shows: the newest one on the GPUs the profile is
    qualified on, else the newest one at all; None when the profile has none."""
    if not benchmarks:
        return None
    on_qualified = [entry for entry in benchmarks if entry[1].subject.hardware.gpu.product in qualified_products]
    candidates = on_qualified or benchmarks
    return max(candidates, key=lambda entry: (entry[1].measured_on, entry[0]))


class PeakRate(BaseModel):
    """The highest rate a benchmark measured, and where: the workload and the
    concurrency of the level that measured it."""

    model_config = ConfigDict(extra="forbid", strict=True)

    tokens_per_second: float
    concurrency: int
    #: The workload id that measured it (``mixed-load/1.0.0``).
    workload: str


class BenchmarkPeakRates(BaseModel):
    """A benchmark's highest rates, each over every workload and level it holds; None
    where no workload measured the figure.

    - ``single_user_decode``: one request alone, 1 / ``inter_token_latency_seconds_p50``
      at concurrency 1.
    - ``single_user_prefill``: one request alone, ``prefill_tokens_per_second`` at
      concurrency 1.
    - ``concurrent_decode``, ``concurrent_prefill``: all requests together,
      ``decode_tokens_per_second`` and ``prefill_tokens_per_second`` at any concurrency.

    The one place these figures are computed: the model card and the profile's overview
    page both show them, so both always show the same value.
    """

    model_config = ConfigDict(extra="forbid", strict=True)

    single_user_decode: PeakRate | None
    single_user_prefill: PeakRate | None
    concurrent_decode: PeakRate | None
    concurrent_prefill: PeakRate | None


def _highest_rate(benchmark: DeployProfileBenchmark, series: str, *, single_user: bool) -> PeakRate | None:
    """The highest positive rate of one series over every workload and level; at
    concurrency 1 only when ``single_user``. An inter-token latency series is read as
    its rate, 1 / latency."""
    best: PeakRate | None = None
    for result in benchmark.results:
        values = getattr(result.levels, series) or []
        for concurrency, value in zip(result.levels.concurrency, values, strict=False):
            if value is None or value <= 0 or (single_user and concurrency != 1):
                continue
            rate = 1 / value if series == "inter_token_latency_seconds_p50" else value
            if best is None or rate > best.tokens_per_second:
                best = PeakRate(tokens_per_second=rate, concurrency=concurrency, workload=result.workload)
    return best


def peak_rates(benchmark: DeployProfileBenchmark) -> BenchmarkPeakRates:
    """The benchmark's highest rates (``BenchmarkPeakRates``)."""
    return BenchmarkPeakRates(
        single_user_decode=_highest_rate(benchmark, "inter_token_latency_seconds_p50", single_user=True),
        single_user_prefill=_highest_rate(benchmark, "prefill_tokens_per_second", single_user=True),
        concurrent_decode=_highest_rate(benchmark, "decode_tokens_per_second", single_user=False),
        concurrent_prefill=_highest_rate(benchmark, "prefill_tokens_per_second", single_user=False),
    )


def listed_benchmark_rates(listed_benchmarks: list[dict[str, Any]], shown_benchmark_path: str | None) -> dict[str, Any]:
    """The rate fields of a listed profile, recomputed from its listed benchmarks:
    each benchmark with its ``peak_rates``, and ``tps_decode`` and ``tps_prefill`` from
    the shown benchmark's single-user peaks (None without one)."""
    benchmarks: list[dict[str, Any]] = []
    shown: BenchmarkPeakRates | None = None
    for listed in listed_benchmarks:
        document = {key: value for key, value in listed.items() if key not in ("path", "peak_rates")}
        peaks = peak_rates(DeployProfileBenchmark.model_validate({"$schema": "listed", **document}, strict=False))
        benchmarks.append({**listed, "peak_rates": peaks.model_dump(mode="json")})
        if listed.get("path") == shown_benchmark_path:
            shown = peaks
    single_decode = shown.single_user_decode if shown is not None else None
    single_prefill = shown.single_user_prefill if shown is not None else None
    return {
        "benchmarks": benchmarks,
        "tps_decode": single_decode.tokens_per_second if single_decode is not None else None,
        "tps_prefill": single_prefill.tokens_per_second if single_prefill is not None else None,
    }


# --- embeddings peak figures --------------------------------------------------------------

#: The workloads the embeddings figures are read from: query latency from the one that
#: embeds a user's question, indexing throughput from the one that loads documents.
EMBEDDING_QUERY_WORKLOAD = "embed-text-query"
EMBEDDING_INDEXING_WORKLOAD = "embed-text-indexing"


class QueryLatency(BaseModel):
    """How long one search question waits for its vector, one request alone."""

    model_config = ConfigDict(extra="forbid", strict=True)

    #: ``request_latency_seconds_p50`` at concurrency 1.
    seconds_p50: float
    #: ``request_latency_seconds_p95`` at concurrency 1; None when the level has none.
    seconds_p95: float | None
    #: The workload id that measured it (``embed-text-query/1.0.0``).
    workload: str


class InputsRate(BaseModel):
    """The highest ``inputs_per_second`` of a workload, and the concurrency it was
    reached at."""

    model_config = ConfigDict(extra="forbid", strict=True)

    inputs_per_second: float
    concurrency: int
    workload: str


class EmbeddingPeakFigures(BaseModel):
    """An embeddings benchmark's card figures; None where its workload was not measured.

    - ``query_latency``: ``embed-text-query``, one request alone (concurrency 1).
    - ``query_throughput``: ``embed-text-query``, the highest ``inputs_per_second``: the
      questions per second one replica answers.
    - ``indexing_throughput``: ``embed-text-indexing``, the highest ``inputs_per_second``:
      the document chunks per second one replica embeds.

    The one place these figures are computed: the model card and the profile's overview
    page both show them.
    """

    model_config = ConfigDict(extra="forbid", strict=True)

    query_latency: QueryLatency | None
    query_throughput: InputsRate | None
    indexing_throughput: InputsRate | None


def _embedding_result(benchmark: DeployProfileEmbeddingBenchmark, name: str) -> EmbeddingBenchmarkResult | None:
    return next((result for result in benchmark.results if result.workload.split("/", 1)[0] == name), None)


def _highest_inputs_rate(result: EmbeddingBenchmarkResult | None) -> InputsRate | None:
    if result is None:
        return None
    best: InputsRate | None = None
    values = result.levels.inputs_per_second or []
    for concurrency, value in zip(result.levels.concurrency, values, strict=False):
        if value is not None and value > 0 and (best is None or value > best.inputs_per_second):
            best = InputsRate(inputs_per_second=value, concurrency=concurrency, workload=result.workload)
    return best


def embedding_peak_figures(benchmark: DeployProfileEmbeddingBenchmark) -> EmbeddingPeakFigures:
    """The embeddings benchmark's card figures (``EmbeddingPeakFigures``)."""
    query = _embedding_result(benchmark, EMBEDDING_QUERY_WORKLOAD)
    latency: QueryLatency | None = None
    if query is not None and 1 in query.levels.concurrency:
        index = query.levels.concurrency.index(1)
        p50_series = query.levels.request_latency_seconds_p50 or []
        p50 = p50_series[index] if index < len(p50_series) else None
        p95_series = query.levels.request_latency_seconds_p95 or []
        p95 = p95_series[index] if index < len(p95_series) else None
        if p50 is not None and p50 > 0:
            latency = QueryLatency(seconds_p50=p50, seconds_p95=p95, workload=query.workload)
    return EmbeddingPeakFigures(
        query_latency=latency,
        query_throughput=_highest_inputs_rate(query),
        indexing_throughput=_highest_inputs_rate(_embedding_result(benchmark, EMBEDDING_INDEXING_WORKLOAD)),
    )


def embedding_benchmark_summary(path: str, benchmark: DeployProfileEmbeddingBenchmark) -> dict[str, Any]:
    """One embeddings benchmark file, as the catalog listing carries it, with its
    ``peak_figures``."""
    return {
        "path": path,
        **benchmark.model_dump(mode="json", exclude_none=True, exclude={"schema_id"}),
        "peak_figures": embedding_peak_figures(benchmark).model_dump(mode="json"),
    }


def listed_embedding_benchmark_figures(
    listed_benchmarks: list[dict[str, Any]], shown_path: str | None
) -> dict[str, Any]:
    """The embeddings figures of a listed profile, recomputed from its listed embeddings
    benchmarks: each with its ``peak_figures``, and the card's two figures from the shown
    one (None without one)."""
    benchmarks: list[dict[str, Any]] = []
    shown: EmbeddingPeakFigures | None = None
    for listed in listed_benchmarks:
        document = {key: value for key, value in listed.items() if key not in ("path", "peak_figures")}
        figures = embedding_peak_figures(
            DeployProfileEmbeddingBenchmark.model_validate({"$schema": "listed", **document}, strict=False)
        )
        benchmarks.append({**listed, "peak_figures": figures.model_dump(mode="json")})
        if listed.get("path") == shown_path:
            shown = figures
    latency = shown.query_latency if shown is not None else None
    indexing = shown.indexing_throughput if shown is not None else None
    return {
        "embedding_benchmarks": benchmarks,
        "embedding_query_latency_seconds": latency.seconds_p50 if latency is not None else None,
        "embedding_indexing_inputs_per_second": indexing.inputs_per_second if indexing is not None else None,
    }


def benchmark_summary(path: str, benchmark: DeployProfileBenchmark) -> dict[str, Any]:
    """One benchmark file, as the catalog listing carries it, with its ``peak_rates``."""
    return {
        "path": path,
        **benchmark.model_dump(mode="json", exclude_none=True, exclude={"schema_id"}),
        "peak_rates": peak_rates(benchmark).model_dump(mode="json"),
    }


def benchmark_file_name(run_started_at: datetime) -> str:
    """Where the benchmark of a run that started at that moment belongs in the profile
    directory: its UTC date, hour and minute, with ``Z`` saying the time is UTC."""
    started = run_started_at.astimezone(UTC)
    return f"{BENCHMARKS_DIRECTORY}/{started:%Y-%m-%d-%H%M}Z-{BENCHMARK_FILE_SUFFIX}.yaml"


# --- OCR peak figures ---------------------------------------------------------------------


class FullPassAccuracy(BaseModel):
    """The accuracy score of a workload's full pass."""

    model_config = ConfigDict(extra="forbid", strict=True)

    #: ``full_pass.accuracy.score``, from 0 to 1: for a decision workload the share of its
    #: cases answered correctly; for an OCR workload the mean of the checker's groups.
    score: float
    workload: str


class SinglePage(BaseModel):
    """How long one page waits for its text, one page alone."""

    model_config = ConfigDict(extra="forbid", strict=True)

    #: ``seconds_per_page_p50`` at concurrency 1.
    seconds_p50: float
    #: The workload id that measured it (such as ``ocr-pages/1.1.0``).
    workload: str


class PagesRate(BaseModel):
    """The highest ``pages_per_minute`` of a benchmark, and the concurrency it was
    reached at."""

    model_config = ConfigDict(extra="forbid", strict=True)

    pages_per_minute: float
    concurrency: int
    workload: str


class OcrPeakFigures(BaseModel):
    """An OCR benchmark's card figures; None where no workload measured them.

    - ``single_page``: ``seconds_per_page_p50`` at concurrency 1: one document's wait
      per page.
    - ``peak_throughput``: the highest ``pages_per_minute`` at any concurrency: the pages
      one replica reads in a batch.
    - ``accuracy``: the olmOCR-Bench score of the first workload that made a full pass.

    The one place these figures are computed: the model card and the profile's overview
    page both show them.
    """

    model_config = ConfigDict(extra="forbid", strict=True)

    single_page: SinglePage | None
    peak_throughput: PagesRate | None
    accuracy: FullPassAccuracy | None


def ocr_peak_figures(benchmark: DeployProfileOcrBenchmark) -> OcrPeakFigures:
    """The OCR benchmark's card figures (``OcrPeakFigures``)."""
    single: SinglePage | None = None
    best: PagesRate | None = None
    accuracy: FullPassAccuracy | None = None
    for result in benchmark.results:
        levels = result.levels
        latencies = levels.seconds_per_page_p50 or []
        rates = levels.pages_per_minute or []
        for index, concurrency in enumerate(levels.concurrency):
            latency = latencies[index] if index < len(latencies) else None
            if concurrency == 1 and latency is not None and latency > 0 and (single is None or latency < single.seconds_p50):
                single = SinglePage(seconds_p50=latency, workload=result.workload)
            rate = rates[index] if index < len(rates) else None
            if rate is not None and rate > 0 and (best is None or rate > best.pages_per_minute):
                best = PagesRate(pages_per_minute=rate, concurrency=concurrency, workload=result.workload)
        if accuracy is None and result.full_pass is not None and result.full_pass.accuracy is not None:
            accuracy = FullPassAccuracy(score=result.full_pass.accuracy.score, workload=result.workload)
    return OcrPeakFigures(single_page=single, peak_throughput=best, accuracy=accuracy)


def ocr_benchmark_summary(path: str, benchmark: DeployProfileOcrBenchmark) -> dict[str, Any]:
    """One OCR benchmark file, as the catalog listing carries it, with its
    ``peak_figures``."""
    return {
        "path": path,
        **benchmark.model_dump(mode="json", exclude_none=True, exclude={"schema_id"}),
        "peak_figures": ocr_peak_figures(benchmark).model_dump(mode="json"),
    }


def listed_ocr_benchmark_figures(listed_benchmarks: list[dict[str, Any]], shown_path: str | None) -> dict[str, Any]:
    """The OCR figures of a listed profile, recomputed from its listed OCR benchmarks:
    each with its ``peak_figures``, and the card's figures from the shown one (None
    without one)."""
    benchmarks: list[dict[str, Any]] = []
    shown: OcrPeakFigures | None = None
    for listed in listed_benchmarks:
        document = {key: value for key, value in listed.items() if key not in ("path", "peak_figures")}
        figures = ocr_peak_figures(DeployProfileOcrBenchmark.model_validate({"$schema": "listed", **document}, strict=False))
        benchmarks.append({**listed, "peak_figures": figures.model_dump(mode="json")})
        if listed.get("path") == shown_path:
            shown = figures
    return {"ocr_benchmarks": benchmarks, **ocr_card_figures(shown)}


def ocr_card_figures(shown: OcrPeakFigures | None) -> dict[str, Any]:
    """The card's three OCR figures, from the shown benchmark's peak figures (None
    without one)."""
    single = shown.single_page if shown is not None else None
    peak = shown.peak_throughput if shown is not None else None
    accuracy = shown.accuracy if shown is not None else None
    return {
        "ocr_seconds_per_page": single.seconds_p50 if single is not None else None,
        "ocr_pages_per_minute": peak.pages_per_minute if peak is not None else None,
        "ocr_accuracy_score": accuracy.score if accuracy is not None else None,
    }


# --- decision peak figures ----------------------------------------------------------------


class SingleDecision(BaseModel):
    """How long one decision waits for its answer, one decision alone."""

    model_config = ConfigDict(extra="forbid", strict=True)

    #: ``seconds_per_decision_p50`` at concurrency 1.
    seconds_p50: float
    #: The workload id that measured it (such as ``decide-text/1.0.1``).
    workload: str


class DecisionsRate(BaseModel):
    """The highest ``decisions_per_second`` of a benchmark, and the concurrency it was
    reached at."""

    model_config = ConfigDict(extra="forbid", strict=True)

    decisions_per_second: float
    concurrency: int
    workload: str


class DecisionPeakFigures(BaseModel):
    """A decision benchmark's card figures; None where no workload measured them.

    - ``single_decision``: the lowest ``seconds_per_decision_p50`` at concurrency 1: what
      one decision in a request path waits.
    - ``peak_throughput``: the highest ``decisions_per_second`` at any concurrency: the
      decisions one replica answers in a batch.
    - ``accuracy``: the accuracy score of the first workload that made a full pass, in
      the order the workloads ran (the text workload before the image one).

    The one place these figures are computed: the model card and the profile's overview
    page both show them.
    """

    model_config = ConfigDict(extra="forbid", strict=True)

    single_decision: SingleDecision | None
    peak_throughput: DecisionsRate | None
    accuracy: FullPassAccuracy | None


def decision_peak_figures(benchmark: DeployProfileDecisionBenchmark) -> DecisionPeakFigures:
    """The decision benchmark's card figures (``DecisionPeakFigures``)."""
    single: SingleDecision | None = None
    best: DecisionsRate | None = None
    accuracy: FullPassAccuracy | None = None
    for result in benchmark.results:
        levels = result.levels
        latencies = levels.seconds_per_decision_p50 or []
        rates = levels.decisions_per_second or []
        for index, concurrency in enumerate(levels.concurrency):
            latency = latencies[index] if index < len(latencies) else None
            if concurrency == 1 and latency is not None and latency > 0 and (single is None or latency < single.seconds_p50):
                single = SingleDecision(seconds_p50=latency, workload=result.workload)
            rate = rates[index] if index < len(rates) else None
            if rate is not None and rate > 0 and (best is None or rate > best.decisions_per_second):
                best = DecisionsRate(decisions_per_second=rate, concurrency=concurrency, workload=result.workload)
        if accuracy is None and result.full_pass is not None and result.full_pass.accuracy is not None:
            accuracy = FullPassAccuracy(score=result.full_pass.accuracy.score, workload=result.workload)
    return DecisionPeakFigures(single_decision=single, peak_throughput=best, accuracy=accuracy)


def decision_benchmark_summary(path: str, benchmark: DeployProfileDecisionBenchmark) -> dict[str, Any]:
    """One decision benchmark file, as the catalog listing carries it, with its
    ``peak_figures``."""
    return {
        "path": path,
        **benchmark.model_dump(mode="json", exclude_none=True, exclude={"schema_id"}),
        "peak_figures": decision_peak_figures(benchmark).model_dump(mode="json"),
    }


def decision_card_figures(shown: DecisionPeakFigures | None) -> dict[str, Any]:
    """The card's three decision figures, from the shown benchmark's peak figures (None
    without one)."""
    single = shown.single_decision if shown is not None else None
    peak = shown.peak_throughput if shown is not None else None
    accuracy = shown.accuracy if shown is not None else None
    return {
        "decision_seconds_per_decision": single.seconds_p50 if single is not None else None,
        "decision_decisions_per_second": peak.decisions_per_second if peak is not None else None,
        "decision_accuracy_score": accuracy.score if accuracy is not None else None,
    }


def listed_decision_benchmark_figures(listed_benchmarks: list[dict[str, Any]], shown_path: str | None) -> dict[str, Any]:
    """The decision figures of a listed profile, recomputed from its listed decision
    benchmarks: each with its ``peak_figures``, and the card's figures from the shown one
    (None without one)."""
    benchmarks: list[dict[str, Any]] = []
    shown: DecisionPeakFigures | None = None
    for listed in listed_benchmarks:
        document = {key: value for key, value in listed.items() if key not in ("path", "peak_figures")}
        figures = decision_peak_figures(
            DeployProfileDecisionBenchmark.model_validate({"$schema": "listed", **document}, strict=False)
        )
        benchmarks.append({**listed, "peak_figures": figures.model_dump(mode="json")})
        if listed.get("path") == shown_path:
            shown = figures
    return {"decision_benchmarks": benchmarks, **decision_card_figures(shown)}


# --- agentic benchmark files -------------------------------------------------------------
#
# A run of an agentic benchmark suite: how many tasks of each benchmark the profile solved
# with the files and tools each task gives, why the others failed, and what each result
# cost. The method and the harness that writes these files live in the
# onprem-ai/model-benchmarks repository (accuracy/agentic/). Written against
# ``json_schemas/ai-deploy-profiles/v1.0.0/agentic-benchmark.schema.json``.

AgenticSuite = Literal["coding", "office"]
AgenticOutcome = Literal[
    "passed",
    "wrong_answer",
    "timeout",
    "context_exceeded",
    "tool_call_parse_error",
    "compile_error",
    "harness_error",
]


class AgenticBenchmarkModel(BaseModel):
    model_config = _DOCUMENT

    routing_model_id: str
    deploy_profile_path: str


class AgenticBenchmarkSettings(BaseModel):
    model_config = _DOCUMENT

    temperature: float | None
    top_p: float | None = None
    reasoning_effort: str | None


class AgenticBenchmarkConcurrency(BaseModel):
    model_config = _DOCUMENT

    agents_configured: int
    replica_agents_observed_max: int
    replica_request_limit: int | None


class AgenticBenchmarkRun(BaseModel):
    model_config = _DOCUMENT

    settings: AgenticBenchmarkSettings
    concurrency: AgenticBenchmarkConcurrency
    retry_policy: Literal["harness-errors-once"]
    token_source: Literal["gateway", "harness"]


class AgenticBenchmarkHarness(BaseModel):
    model_config = _DOCUMENT

    name: str
    version: str
    agent_timeout_seconds: int | None
    max_model_calls: int | None


class AgenticBenchmarkDataset(BaseModel):
    model_config = _DOCUMENT

    name: str
    revision: str


class AgenticBenchmarkDuration(BaseModel):
    model_config = _DOCUMENT

    started_at: str
    finished_at: str


class AgenticSettingsDeviation(BaseModel):
    model_config = _DOCUMENT

    temperature: float | None
    top_p: float | None
    reasoning_effort: str | None
    reason: str


class AgenticBenchmarkTask(BaseModel):
    model_config = _DOCUMENT

    task: str
    group: str | None = None
    attempt: int
    harness_retries: int
    outcome: AgenticOutcome
    started_at: str
    finished_at: str
    agent_seconds: float
    agent_timeout_seconds: int | None = None
    engine_queue_seconds: float | None = None
    model_calls: int | None
    input_tokens: int | None
    cached_input_tokens: int | None
    output_tokens: int | None
    reasoning_tokens: int | None
    max_prompt_tokens: int | None = None


class AgenticBenchmarkResult(BaseModel):
    model_config = _DOCUMENT

    benchmark: str
    harness: AgenticBenchmarkHarness
    dataset: AgenticBenchmarkDataset
    tasks_total: int
    attempts_per_task: int
    duration: AgenticBenchmarkDuration
    grouped_by: str | None = None
    settings_deviation: AgenticSettingsDeviation | None = None
    tasks: list[AgenticBenchmarkTask]

    @property
    def benchmark_name(self) -> str:
        return self.benchmark.split("/", 1)[0]

    def attempts_without_line(self) -> int:
        """How many of the ``tasks_total`` x ``attempts_per_task`` attempts have no line:
        a task without any line, or a task without a line for one of its attempts."""
        lines = {(task.task, task.attempt) for task in self.tasks if 1 <= task.attempt <= self.attempts_per_task}
        tasks = {task for task, _attempt in lines}
        tasks_without_line = max(0, self.tasks_total - len(tasks))
        return tasks_without_line * self.attempts_per_task + sum(
            self.attempts_per_task - len({attempt for task, attempt in lines if task == name}) for name in tasks
        )

    def task_line_problems(self) -> list[str]:
        """How the task lines differ from ``tasks_total`` and ``attempts_per_task``: an
        attempt that has no line, a line beyond them, or a line written twice. Empty when
        there is one line per attempt of every task."""
        attempts: dict[str, list[int]] = {}
        for task in self.tasks:
            attempts.setdefault(task.task, []).append(task.attempt)
        problems: list[str] = []
        if len(attempts) < self.tasks_total:
            missing = self.tasks_total - len(attempts)
            problems.append(f"{missing} of its {self.tasks_total} tasks have no line")
        elif len(attempts) > self.tasks_total:
            problems.append(f"it has lines for {len(attempts)} tasks, more than its {self.tasks_total} tasks")
        expected = set(range(1, self.attempts_per_task + 1))
        for name, numbers in attempts.items():
            if missing_attempts := sorted(expected - set(numbers)):
                problems.append(f"task {name} has no line for attempt {', '.join(map(str, missing_attempts))}")
            if extra_attempts := sorted(set(numbers) - expected):
                problems.append(
                    f"task {name} has a line for attempt {', '.join(map(str, extra_attempts))}, "
                    f"beyond its {self.attempts_per_task} attempts"
                )
            if repeated := sorted({number for number in numbers if numbers.count(number) > 1}):
                problems.append(f"task {name} has more than one line for attempt {', '.join(map(str, repeated))}")
        return problems


class DeployProfileAgenticBenchmark(BaseModel):
    """One agentic benchmark file of a profile, as written."""

    model_config = _DOCUMENT

    schema_id: str = Field(alias="$schema")
    measured_on: str
    measured_by: str | None = None
    suite: AgenticSuite
    model: AgenticBenchmarkModel
    subject: BenchmarkSubject
    run: AgenticBenchmarkRun
    results: list[AgenticBenchmarkResult]
    journal: str | None = None


def read_agentic_benchmark_files(
    profile_files: dict[str, bytes],
) -> tuple[list[tuple[str, DeployProfileAgenticBenchmark]], list[BenchmarkFileProblem]]:
    """Every agentic benchmark file of a profile that reads, by path, and every one that
    names an agentic benchmark schema and does not read, with its reason."""
    from control_plane.ai_deploy_profiles import benchmark_file_names_agentic_schema, parse_agentic_benchmark_file

    benchmarks: list[tuple[str, DeployProfileAgenticBenchmark]] = []
    problems: list[BenchmarkFileProblem] = []
    for path in benchmark_file_paths(profile_files):
        if not benchmark_file_names_agentic_schema(profile_files[path]):
            continue
        try:
            benchmarks.append((path, parse_agentic_benchmark_file(path, profile_files[path])))
        except AiDeploySchemaError as error:
            problems.append(BenchmarkFileProblem(path=path, reason=str(error)))
    return benchmarks, problems


def agentic_benchmark_file_name(run_started_at: datetime, suite: AgenticSuite) -> str:
    """Where the agentic benchmark of a run that started at that moment belongs in the
    profile directory: its UTC date, hour and minute, ``Z``, and its suite."""
    started = run_started_at.astimezone(UTC)
    return f"{BENCHMARKS_DIRECTORY}/{started:%Y-%m-%d-%H%M}Z-{AGENTIC_BENCHMARK_FILE_SUFFIX}-{suite}.yaml"


#: How the profile page names a benchmark, by the name part of its versioned id. A
#: benchmark without an entry is shown by its id's name.
AGENTIC_BENCHMARK_DISPLAY_NAMES: dict[str, str] = {
    "terminal-bench-subset40": "Terminal-Bench (40-task subset)",
    "swe-bench-verified-mini": "SWE-bench Verified Mini",
    "swe-bench-polyglot60": "SWE-bench polyglot (60)",
    "aider-polyglot-pass1": "Aider Polyglot (pass@1)",
}


#: The radar groups of a benchmark whose own task groups are too many or too fine for one
#: axis each, by versioned benchmark id: each radar group with the benchmark's task groups
#: (the file's ``group`` values) it takes, in the order the radar draws them. A benchmark
#: without an entry has one axis per task group.
AGENTIC_RADAR_GROUPS: dict[str, list[tuple[str, tuple[str, ...]]]] = {
    "terminal-bench-subset40/1.0.0": [
        ("Software engineering", ("software-engineering", "debugging", "games")),
        ("Data processing", ("data-processing", "data-querying", "file-operations")),
        ("Data science & ML", ("data-science", "model-training")),
        ("Science & math", ("scientific-computing", "mathematics")),
        ("Systems & security", ("security", "system-administration", "personal-assistant")),
    ],
}

#: The fewest groups a benchmark's radar is drawn with: with two, a radar is a line, and
#: the benchmark's line shows its groups' figures as numbers instead.
AGENTIC_RADAR_MIN_AXES = 3


def agentic_unmapped_task_groups(result: AgenticBenchmarkResult) -> list[str]:
    """The task groups of a result that its benchmark's radar groups
    (``AGENTIC_RADAR_GROUPS``) do not name, sorted; empty for a benchmark without radar
    groups. Each is drawn as an axis of its own and named by the checker."""
    radar_groups = AGENTIC_RADAR_GROUPS.get(result.benchmark)
    if radar_groups is None:
        return []
    mapped = {task_group for _label, task_groups in radar_groups for task_group in task_groups}
    return sorted({task.group for task in result.tasks if task.group is not None and task.group not in mapped})


def agentic_benchmark_display_name(benchmark: str) -> str:
    """The name the profile page shows for a versioned benchmark id."""
    name = benchmark.split("/", 1)[0]
    return AGENTIC_BENCHMARK_DISPLAY_NAMES.get(name, name)


class AgenticTaskGroupFigures(BaseModel):
    """How many tasks of a group of a benchmark passed. ``group`` is a task group of the
    file (``task_groups`` is then that one group), or one of the benchmark's radar groups
    (``AGENTIC_RADAR_GROUPS``, with the task groups it takes). ``tasks_total`` counts the
    group's tasks, ``passed`` its passed attempts, and ``pass_rate`` is ``passed`` over
    the group's attempts (``tasks_total`` times the result's ``attempts_per_task``)."""

    model_config = ConfigDict(extra="forbid", strict=True)

    benchmark: str
    display_name: str
    group: str
    label: str
    task_groups: list[str]
    tasks_total: int
    passed: int
    pass_rate: float


class AgenticOutcomeCounts(BaseModel):
    """How many task lines of a benchmark ended each way."""

    model_config = ConfigDict(extra="forbid", strict=True)

    passed: int
    wrong_answer: int
    timeout: int
    context_exceeded: int
    tool_call_parse_error: int
    compile_error: int
    harness_error: int


class AgenticMeasureFigures(BaseModel):
    """One measurement of a benchmark's task lines, summed up over the lines that have
    the value (a line where the harness or the engine reported none is left out, never
    counted as 0):

    - ``tasks_counted``: how many task lines have the value;
    - ``passed_counted``: how many of those passed;
    - ``per_task``: the mean over the counted lines;
    - ``total``: their sum, unrounded;
    - ``total_per_passed``: ``total`` over ``passed_counted``, what one solved task cost.
      Both come from the same counted lines, so a passed attempt without the value
      neither adds to the total nor divides it.

    ``per_task`` and ``total`` are None when no line has the value, ``total_per_passed``
    also when no counted line passed.
    """

    model_config = ConfigDict(extra="forbid", strict=True)

    per_task: float | None
    tasks_counted: int
    passed_counted: int
    total: float | None
    total_per_passed: float | None


class AgenticEfficiencyFigures(BaseModel):
    """What a benchmark's results cost, from its task lines: the tokens, the model calls,
    the agent's time, the wait in the engine's queue, and each attempt's whole time
    (``trial_seconds``: ``finished_at`` minus ``started_at``)."""

    model_config = ConfigDict(extra="forbid", strict=True)

    input_tokens: AgenticMeasureFigures
    cached_input_tokens: AgenticMeasureFigures
    output_tokens: AgenticMeasureFigures
    reasoning_tokens: AgenticMeasureFigures
    model_calls: AgenticMeasureFigures
    agent_seconds: AgenticMeasureFigures
    engine_queue_seconds: AgenticMeasureFigures
    trial_seconds: AgenticMeasureFigures


class AgenticResultFigures(BaseModel):
    """One benchmark's figures, computed from its task lines: ``passed`` attempts,
    ``pass_rate`` over every attempt (``tasks_total`` times ``attempts_per_task``, the
    file's facts), the ``outcomes`` by kind, the ``efficiency``, the benchmark's
    ``wall_seconds`` (from ``duration``), and the pass rate of each task group."""

    model_config = ConfigDict(extra="forbid", strict=True)

    benchmark: str
    display_name: str
    tasks_total: int
    attempts_per_task: int
    #: ``tasks_total`` x ``attempts_per_task``: the task lines the benchmark's facts call for.
    task_lines_expected: int
    #: The task lines the file has.
    task_lines: int
    #: The attempts of ``task_lines_expected`` that have no line. Each counts as not
    #: passed in ``pass_rate``; more than 0 makes the result incomplete
    #: (``benchmark.agentic-task-lines`` names them).
    attempts_without_line: int
    passed: int
    pass_rate: float
    outcomes: AgenticOutcomeCounts
    efficiency: AgenticEfficiencyFigures
    wall_seconds: float
    grouped_by: str | None
    #: Every task group of the file, by name.
    groups: list[AgenticTaskGroupFigures]
    #: The tasks of a grouped benchmark whose line names no group: they count in every
    #: total and the pass rate, and in no group or radar axis.
    tasks_without_group: int
    #: The benchmark's radar: its radar groups (``AGENTIC_RADAR_GROUPS``) with every task
    #: group they do not name as an axis of its own, or else one axis per task group.
    #: A radar group without a task has no axis. Empty with fewer than
    #: ``AGENTIC_RADAR_MIN_AXES`` axes: the line shows ``groups``.
    radar_axes: list[AgenticTaskGroupFigures]


class AgenticBenchmarkProblem(BaseModel):
    """What the checker finds in an agentic benchmark file's content, the same problems
    its rules report: ``rule_id`` (``benchmark.agentic-task-lines`` or
    ``benchmark.agentic-task-groups``), the ``benchmark`` it concerns, and what to do."""

    model_config = ConfigDict(extra="forbid", strict=True)

    rule_id: str
    benchmark: str
    message: str
    next_step: str


def agentic_benchmark_problems(benchmark: DeployProfileAgenticBenchmark) -> list[AgenticBenchmarkProblem]:
    """The checker's problems of an agentic benchmark file's content, in the file's order
    of results: the one place they are worded, for the checker's rules and for the
    catalog listing beside the figures."""
    problems: list[AgenticBenchmarkProblem] = []
    for result in benchmark.results:
        problems.extend(
            AgenticBenchmarkProblem(
                rule_id="benchmark.agentic-task-lines",
                benchmark=result.benchmark,
                message=f"{result.benchmark}: {problem}",
                next_step=(
                    "write one task line per attempt of each task, attempts numbered from 1 to "
                    "attempts_per_task, or correct tasks_total and attempts_per_task to the benchmark's facts"
                ),
            )
            for problem in result.task_line_problems()
        )
        radar_groups = AGENTIC_RADAR_GROUPS.get(result.benchmark, [])
        problems.extend(
            AgenticBenchmarkProblem(
                rule_id="benchmark.agentic-task-groups",
                benchmark=result.benchmark,
                message=(
                    f"{result.benchmark}: task group {group!r} is in none of the benchmark's radar groups "
                    f"({', '.join(label for label, _task_groups in radar_groups)}); "
                    "the radar draws it as an axis of its own"
                ),
                next_step=(
                    "check the task's group against the benchmark's own task definition; a new category of "
                    "the benchmark needs a radar group added to the control plane"
                ),
            )
            for group in agentic_unmapped_task_groups(result)
        )
    return problems


class AgenticBenchmarkFigures(BaseModel):
    """An agentic benchmark file's figures, computed from its task lines when it is read:
    per benchmark its results (``AgenticResultFigures``, each with its own radar), and
    ``agents_observed_max``: the most of this run's task attempts that were running at
    once, from their ``started_at`` and ``finished_at``."""

    model_config = ConfigDict(extra="forbid", strict=True)

    results: list[AgenticResultFigures]
    agents_observed_max: int
    #: The checker's problems of the file's content (``agentic_benchmark_problems``).
    problems: list[AgenticBenchmarkProblem]


def _pass_rate(passed: int, attempts: int) -> float:
    return passed / attempts if attempts else 0.0


def _utc_moment(value: str) -> datetime:
    """A file's UTC timestamp (``2026-11-27T21:22:56Z``) as a moment."""
    return datetime.fromisoformat(value)


def _measure(values: list[float | int | None], passed: list[bool]) -> AgenticMeasureFigures:
    """``AgenticMeasureFigures`` over the task lines' values of one measurement, with
    whether each line passed."""
    present = [(float(value), line_passed) for value, line_passed in zip(values, passed, strict=True) if value is not None]
    if not present:
        return AgenticMeasureFigures(
            per_task=None, tasks_counted=0, passed_counted=0, total=None, total_per_passed=None
        )
    total = sum(value for value, _line_passed in present)
    passed_counted = sum(1 for _value, line_passed in present if line_passed)
    return AgenticMeasureFigures(
        per_task=total / len(present),
        tasks_counted=len(present),
        passed_counted=passed_counted,
        total=total,
        total_per_passed=total / passed_counted if passed_counted else None,
    )


def _efficiency(tasks: list[AgenticBenchmarkTask]) -> AgenticEfficiencyFigures:
    passed = [task.outcome == "passed" for task in tasks]

    def of(values: list[float | int | None]) -> AgenticMeasureFigures:
        return _measure(values, passed)

    return AgenticEfficiencyFigures(
        input_tokens=of([task.input_tokens for task in tasks]),
        cached_input_tokens=of([task.cached_input_tokens for task in tasks]),
        output_tokens=of([task.output_tokens for task in tasks]),
        reasoning_tokens=of([task.reasoning_tokens for task in tasks]),
        model_calls=of([task.model_calls for task in tasks]),
        agent_seconds=of([task.agent_seconds for task in tasks]),
        engine_queue_seconds=of([task.engine_queue_seconds for task in tasks]),
        trial_seconds=of(
            [(_utc_moment(task.finished_at) - _utc_moment(task.started_at)).total_seconds() for task in tasks]
        ),
    )


def _agents_observed_max(benchmark: DeployProfileAgenticBenchmark) -> int:
    """The most task attempts of the run that were running at once. An attempt that ends
    the moment another starts did not run beside it."""
    events: list[tuple[datetime, int]] = []
    for result in benchmark.results:
        for task in result.tasks:
            events.append((_utc_moment(task.started_at), 1))
            events.append((_utc_moment(task.finished_at), -1))
    running = highest = 0
    # At the same moment an end (-1) sorts before a start (+1).
    for _moment, change in sorted(events):
        running += change
        highest = max(highest, running)
    return highest


def _group_figures(
    result: AgenticBenchmarkResult, display_name: str, group: str, task_groups: list[str]
) -> AgenticTaskGroupFigures:
    """The figures of the tasks of ``result`` whose group is one of ``task_groups``."""
    names = {task.task for task in result.tasks if task.group in task_groups}
    passed = sum(1 for task in result.tasks if task.group in task_groups and task.outcome == "passed")
    return AgenticTaskGroupFigures(
        benchmark=result.benchmark,
        display_name=display_name,
        group=group,
        label=f"{display_name}: {group}",
        task_groups=task_groups,
        tasks_total=len(names),
        passed=passed,
        pass_rate=_pass_rate(passed, len(names) * result.attempts_per_task),
    )


def _radar_axes(
    result: AgenticBenchmarkResult, display_name: str, groups: list[AgenticTaskGroupFigures]
) -> list[AgenticTaskGroupFigures]:
    """A benchmark's radar axes (``AgenticResultFigures.radar_axes``)."""
    radar_groups = AGENTIC_RADAR_GROUPS.get(result.benchmark)
    if radar_groups is None:
        axes = groups
    else:
        present = {group.group for group in groups}
        # A radar group none of whose task groups has a task has no axis: 0 of 0 is no rate.
        axes = [
            _group_figures(result, display_name, label, [name for name in task_groups if name in present])
            for label, task_groups in radar_groups
            if any(name in present for name in task_groups)
        ] + [group for group in groups if group.group in agentic_unmapped_task_groups(result)]
    return axes if len(axes) >= AGENTIC_RADAR_MIN_AXES else []


def agentic_benchmark_figures(benchmark: DeployProfileAgenticBenchmark) -> AgenticBenchmarkFigures:
    """The figures of an agentic benchmark file (``AgenticBenchmarkFigures``), computed
    from its task lines: the file holds the measurements, never a figure derived from
    them."""
    results: list[AgenticResultFigures] = []
    for result in benchmark.results:
        display_name = agentic_benchmark_display_name(result.benchmark)
        outcome_counts = {outcome: 0 for outcome in get_args(AgenticOutcome)}
        for task in result.tasks:
            outcome_counts[task.outcome] += 1
        passed_total = outcome_counts["passed"]
        groups = [
            _group_figures(result, display_name, name, [name])
            for name in sorted({task.group for task in result.tasks if task.group is not None})
        ]
        results.append(
            AgenticResultFigures(
                benchmark=result.benchmark,
                display_name=display_name,
                tasks_total=result.tasks_total,
                attempts_per_task=result.attempts_per_task,
                task_lines_expected=result.tasks_total * result.attempts_per_task,
                task_lines=len(result.tasks),
                attempts_without_line=result.attempts_without_line(),
                passed=passed_total,
                pass_rate=_pass_rate(passed_total, result.tasks_total * result.attempts_per_task),
                outcomes=AgenticOutcomeCounts(**outcome_counts),
                efficiency=_efficiency(result.tasks),
                wall_seconds=(
                    _utc_moment(result.duration.finished_at) - _utc_moment(result.duration.started_at)
                ).total_seconds(),
                grouped_by=result.grouped_by,
                groups=groups,
                tasks_without_group=(
                    len({task.task for task in result.tasks if task.group is None}) if groups else 0
                ),
                radar_axes=_radar_axes(result, display_name, groups),
            )
        )
    return AgenticBenchmarkFigures(
        results=results,
        agents_observed_max=_agents_observed_max(benchmark),
        problems=agentic_benchmark_problems(benchmark),
    )


def agentic_benchmark_summary(path: str, benchmark: DeployProfileAgenticBenchmark) -> dict[str, Any]:
    """One agentic benchmark file, as the catalog listing carries it, with its
    ``figures``."""
    return {
        "path": path,
        **benchmark.model_dump(mode="json", exclude={"schema_id"}),
        "figures": agentic_benchmark_figures(benchmark).model_dump(mode="json"),
    }


def agentic_benchmark_name(benchmark: str) -> str:
    """The name part of a versioned benchmark id (``swe-bench-polyglot60`` of
    ``swe-bench-polyglot60/1.0.0``)."""
    return benchmark.split("/", 1)[0]


def shown_agentic_results_by_suite(
    benchmarks: list[tuple[str, DeployProfileAgenticBenchmark]], qualified_products: list[str]
) -> dict[str, list[dict[str, str]]]:
    """The results the profile page shows for each suite the profile has a file of: for
    each benchmark of the suite its newest result, from the newest file that holds it on
    the GPUs the profile is qualified on, else from the newest that holds it at all. A
    newer version of a benchmark replaces an older one. Each entry names the result's
    ``benchmark`` id and the ``path`` of its file; the entries follow their files, newest
    first, and within a file the file's order."""
    shown: dict[str, list[dict[str, str]]] = {}
    for suite in sorted({benchmark.suite for _path, benchmark in benchmarks}):
        in_suite = [item for item in benchmarks if item[1].suite == suite]
        names = sorted({agentic_benchmark_name(result.benchmark) for _path, item in in_suite for result in item.results})
        chosen: list[tuple[str, str, int, str]] = []
        for name in names:
            holding = [
                item
                for item in in_suite
                if any(agentic_benchmark_name(result.benchmark) == name for result in item[1].results)
            ]
            entry = card_benchmark(holding, qualified_products)
            if entry is None:
                continue
            path, benchmark = entry
            index, result = next(
                (position, result)
                for position, result in enumerate(benchmark.results)
                if agentic_benchmark_name(result.benchmark) == name
            )
            chosen.append((benchmark.measured_on, path, index, result.benchmark))
        # Newest file first; within a file, its own order.
        chosen.sort(key=lambda item: (item[0], item[1], -item[2]), reverse=True)
        shown[suite] = [{"benchmark": benchmark_id, "path": path} for _measured_on, path, _index, benchmark_id in chosen]
    return shown


def listed_agentic_benchmark_figures(
    listed_benchmarks: list[dict[str, Any]], qualified_products: list[str]
) -> dict[str, Any]:
    """The agentic benchmarks of a listed profile with their ``figures`` recomputed from
    the stored files, and the results the page shows for each suite
    (``shown_agentic_results_by_suite``), so a summary stored by an older release answers
    the same as a new import."""
    benchmarks: list[dict[str, Any]] = []
    read: list[tuple[str, DeployProfileAgenticBenchmark]] = []
    for listed in listed_benchmarks:
        document = {key: value for key, value in listed.items() if key not in ("path", "figures")}
        benchmark = DeployProfileAgenticBenchmark.model_validate({"$schema": "listed", **document}, strict=False)
        read.append((listed["path"], benchmark))
        benchmarks.append({**listed, "figures": agentic_benchmark_figures(benchmark).model_dump(mode="json")})
    return {
        "agentic_benchmarks": benchmarks,
        "shown_agentic_results_by_suite": shown_agentic_results_by_suite(read, qualified_products),
    }
