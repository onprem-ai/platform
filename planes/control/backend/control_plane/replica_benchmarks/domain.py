"""A replica benchmark: the load generator as a replica job, read into the agreed results.

The control plane runs the load generator (``onprem-ai-load-generator``,
planes/inference/load-generator) as one replica job: a container on
the replica's network that measures one versioned workload after the other and writes
one JSON line per record (its WORKLOADS.md). This module builds the job's command,
folds the job's output lines into the results, and renders a finished run as a deploy
profile benchmark file of its kind: a text generation run as
``json_schemas/ai-deploy-profiles/v1.1.0/benchmark.schema.json``, an embeddings run as
``.../v1.0.0/embedding-benchmark.schema.json``, an OCR run as
``.../v1.1.0/ocr-benchmark.schema.json``, a decision run as
``.../v1.0.0/decision-benchmark.schema.json``. The load generator defines every workload and
every figure; nothing here repeats them. The inference node knows none of this: it runs
the job and mounts the cached file sets it names.
"""

import hashlib
import json
import uuid
from datetime import UTC, datetime
from typing import Annotated, Any, Literal

import yaml
from pydantic import BaseModel, ConfigDict, Field

from control_plane.ai_deploy_schema import (
    BENCHMARK_SCHEMA_ID,
    DECISION_BENCHMARK_SCHEMA_ID,
    EMBEDDING_BENCHMARK_SCHEMA_ID,
    OCR_BENCHMARK_SCHEMA_ID,
)
from control_plane.deploy_profile_benchmarks import (
    DECISION_LEVEL_SERIES,
    EMBEDDING_LEVEL_SERIES,
    LEVEL_SERIES,
    OCR_LEVEL_SERIES,
    benchmark_file_name,
    decision_benchmark_file_name,
    embedding_benchmark_file_name,
    ocr_benchmark_file_name,
)
from control_plane.replica_jobs import ReplicaJobView
from control_plane.replica_jobs.broker import ReplicaJobCancellationView


#: Every text generation workload the load generator release this control plane pins
#: measures (POST /v1/chat/completions). The definitions are the load generator's
#: (``onprem-ai-load-generator --list-workloads``); the control plane names the ids it may
#: ask for, so a request is checked before a job starts.
WORKLOAD_IDS: tuple[str, ...] = ("max-prefill/1.0.0", "max-decode/1.1.0", "mixed-load/1.1.0")
#: Earlier text generation workload versions the load generator still measures, so a run
#: that repeats an older benchmark's workloads compares with it. Never run by default.
EARLIER_WORKLOAD_IDS: tuple[str, ...] = ("max-decode/1.0.0", "mixed-load/1.0.0")
#: The coding workloads: text generation workloads that send the real prompts of the
#: coding prompt set (``CODING_PROMPT_SET``) and let every answer end where the model
#: ends it, for choosing speculative decoding settings.
CODING_WORKLOAD_IDS: tuple[str, ...] = ("coding-greedy/1.0.0", "coding-sampled/1.0.0")
#: What a text generation run measures when it names no workloads: the full benchmark. The
#: model card shows one benchmark file, so one run measures all a card shows; random words
#: alone do not show what speculative decoding gains on real text.
FULL_BENCHMARK_WORKLOAD_IDS: tuple[str, ...] = (*WORKLOAD_IDS, "coding-greedy/1.0.0")
#: Later text generation workload versions: the 1.1.0 ladders continued past 1024 to 4096,
#: for replicas on the largest nodes. Run only when named, until the node's connection
#: limits are checked at 4096 requests in flight.
LATER_WORKLOAD_IDS: tuple[str, ...] = ("max-decode/1.2.0", "mixed-load/1.2.0")

#: The highest concurrency a start may choose (``concurrency_levels``), and the smallest
#: sample per level (``requests_per_level``): the load generator's own limits.
MAX_CHOSEN_CONCURRENCY = 4096
MIN_CHOSEN_REQUESTS_PER_LEVEL = 4
#: The stop reason of a workload that measured every chosen level.
STOP_REQUESTED_LEVELS = "requested-levels"
#: Every embeddings workload it measures (POST /v1/embeddings).
EMBEDDING_WORKLOAD_IDS: tuple[str, ...] = ("embed-text-query/1.0.0", "embed-text-indexing/1.1.0")
#: Earlier embeddings workload versions the load generator still measures, so a run that
#: repeats an older benchmark's workloads compares with it. Never run by default.
EARLIER_EMBEDDING_WORKLOAD_IDS: tuple[str, ...] = ("embed-text-indexing/1.0.0",)

#: Every OCR workload it measures: one page image per POST /v1/chat/completions, read
#: from the page set the job mounts (``OCR_PAGE_SET``), then every page once (the full
#: pass), scored by the olmOCR-Bench checker the OCR load generator image carries. Run
#: only when named.
OCR_WORKLOAD_IDS: tuple[str, ...] = ("ocr-pages/1.1.0",)
#: Earlier OCR workload versions the load generator still measures: the levels only, with
#: no full pass and no accuracy. Never run by default.
EARLIER_OCR_WORKLOAD_IDS: tuple[str, ...] = ("ocr-pages/1.0.0",)
#: Every OCR workload id a run may name.
ALL_OCR_WORKLOAD_IDS: tuple[str, ...] = (*OCR_WORKLOAD_IDS, *EARLIER_OCR_WORKLOAD_IDS)
#: Where the OCR load generator image keeps the checker that scores a full pass: the
#: program the load generator's --ocr-checker names.
OCR_CHECKER_CONTAINER_PATH = "/opt/ocr-checker/score.py"
#: A deploy profile's OCR answer converter, by its path in the profile: a Python file that
#: defines ``to_markdown(answer: str) -> str``, for a model that answers a page in a
#: format of its own and not in the Markdown the checker reads. It is a file of the
#: profile's ``benchmarks/`` directory because only a benchmark uses it: it is never
#: sent to an engine. A profile without the file is scored on its answers as they are.
OCR_ANSWER_CONVERTER_PATH = "benchmarks/ocr-answer-to-markdown.py"
#: The largest converter a run takes: its text travels to the job as one command
#: argument, and an argument has a limit of its own (131,072 bytes on Linux).
MAX_OCR_ANSWER_CONVERTER_BYTES = 64 * 1024


class OcrAnswerConverterProblem(Exception):
    """A deploy profile's OCR answer converter cannot be used. The message is for an
    operator: what is wrong with the file, and the next step."""


def ocr_answer_converter_of(profile_files: dict[str, bytes]) -> str | None:
    """The text of a deploy profile's OCR answer converter, or None when the profile has
    none. Raises ``OcrAnswerConverterProblem`` for a file that cannot travel to the job."""
    content = profile_files.get(OCR_ANSWER_CONVERTER_PATH)
    if content is None:
        return None
    if len(content) > MAX_OCR_ANSWER_CONVERTER_BYTES:
        raise OcrAnswerConverterProblem(
            f"The deploy profile's OCR answer converter {OCR_ANSWER_CONVERTER_PATH} has {len(content)} bytes, "
            f"more than the {MAX_OCR_ANSWER_CONVERTER_BYTES} a benchmark run can hand to the checker. Make the "
            "file smaller (it converts one page's text; it needs no data of its own), then deploy the profile "
            "again and start the benchmark again."
        )
    try:
        text = content.decode("utf-8")
    except UnicodeDecodeError as error:
        raise OcrAnswerConverterProblem(
            f"The deploy profile's OCR answer converter {OCR_ANSWER_CONVERTER_PATH} is not UTF-8 text ({error}). "
            "Save the file as UTF-8, then deploy the profile again and start the benchmark again."
        ) from error
    if not text.strip():
        raise OcrAnswerConverterProblem(
            f"The deploy profile's OCR answer converter {OCR_ANSWER_CONVERTER_PATH} is empty. Write the function "
            "to_markdown(answer: str) -> str in it, or remove the file to score the model's answers as they "
            "are, then deploy the profile again and start the benchmark again."
        )
    return text

#: A deploy profile's OCR prompt, by its path in the profile: the text an OCR benchmark
#: sends after every page image, for a model that reads a page only when it is asked in
#: its own words (its task tokens, or a sentence). It is a file of the profile, found by
#: its name, because the words are the model's own: the deploy profile format gains no
#: field for them. A profile without the file is sent the page image alone.
OCR_PROMPT_PATH = "benchmarks/ocr-prompt.txt"
#: The longest prompt a run takes: it travels to the job as one command argument, and
#: every request of the run carries it.
MAX_OCR_PROMPT_BYTES = 4 * 1024


class OcrPromptProblem(Exception):
    """A deploy profile's OCR prompt cannot be used. The message is for an operator: what
    is wrong with the file, and the next step."""


def ocr_prompt_of(profile_files: dict[str, bytes]) -> str | None:
    """The text of a deploy profile's OCR prompt, or None when the profile has none: the
    file's text without the line break at its end, every other character as written.
    Raises ``OcrPromptProblem`` for a file that cannot travel to the job."""
    content = profile_files.get(OCR_PROMPT_PATH)
    if content is None:
        return None
    again = "then deploy the profile again and start the benchmark again."
    if len(content) > MAX_OCR_PROMPT_BYTES:
        raise OcrPromptProblem(
            f"The deploy profile's OCR prompt {OCR_PROMPT_PATH} has {len(content)} bytes, more than the "
            f"{MAX_OCR_PROMPT_BYTES} a benchmark run sends with every page. Shorten the text to what the "
            f"model needs to read a page, {again}"
        )
    try:
        text = content.decode("utf-8")
    except UnicodeDecodeError as error:
        raise OcrPromptProblem(
            f"The deploy profile's OCR prompt {OCR_PROMPT_PATH} is not UTF-8 text ({error}). Save the file "
            f"as UTF-8, {again}"
        ) from error
    if "\x00" in text:
        raise OcrPromptProblem(
            f"The deploy profile's OCR prompt {OCR_PROMPT_PATH} holds a NUL character, which a benchmark "
            f"run cannot hand to its job. Remove it, {again}"
        )
    text = text.rstrip("\r\n")
    if not text.strip():
        raise OcrPromptProblem(
            f"The deploy profile's OCR prompt {OCR_PROMPT_PATH} is empty. Write the text the model needs "
            f"after a page image in it, or remove the file to send the page image alone, {again}"
        )
    return text


#: Every decision workload it measures: one typed decision per POST /v1/decisions, read
#: from the case set the job mounts (``DECISION_CASE_SET``), with a full pass over every
#: case and its accuracy after the levels. Run only when named.
DECISION_WORKLOAD_IDS: tuple[str, ...] = ("decide-text/1.0.1", "decide-image/1.0.1")
#: The decision workloads whose cases carry an image.
DECISION_IMAGE_WORKLOAD_IDS: tuple[str, ...] = ("decide-image/1.0.1",)
#: The decision workload ids that cannot run, by the workload that replaces each. The
#: first release with the decision benchmark shipped them pinned to case files that were
#: never published, so no load generator can read their cases (WORKLOADS.md names the
#: release). Each successor sends the same requests, so their
#: results compare. A benchmark file that names one of them still reads: a file names
#: the workload that measured it.
UNMEASURABLE_DECISION_WORKLOAD_IDS: dict[str, str] = {
    "decide-text/1.0.0": "decide-text/1.0.1",
    "decide-image/1.0.0": "decide-image/1.0.1",
}

RunState = Literal["running", "succeeded", "failed", "cancelled"]
#: The kind of benchmark file a run writes, by its ``$schema``: it decides the shape of
#: the run's results, as ``$schema`` decides a file's. One run measures one kind.
BenchmarkFileSchema = Literal[
    "https://schemas.onprem.ai/ai-deploy-profiles/v1.1.0/benchmark.schema.json",
    "https://schemas.onprem.ai/ai-deploy-profiles/v1.0.0/embedding-benchmark.schema.json",
    "https://schemas.onprem.ai/ai-deploy-profiles/v1.1.0/ocr-benchmark.schema.json",
    "https://schemas.onprem.ai/ai-deploy-profiles/v1.0.0/decision-benchmark.schema.json",
]
TEXT_GENERATION_FILE_SCHEMA: Literal["https://schemas.onprem.ai/ai-deploy-profiles/v1.1.0/benchmark.schema.json"] = (
    "https://schemas.onprem.ai/ai-deploy-profiles/v1.1.0/benchmark.schema.json"
)
EMBEDDINGS_FILE_SCHEMA: Literal["https://schemas.onprem.ai/ai-deploy-profiles/v1.0.0/embedding-benchmark.schema.json"] = (
    "https://schemas.onprem.ai/ai-deploy-profiles/v1.0.0/embedding-benchmark.schema.json"
)
OCR_FILE_SCHEMA: Literal["https://schemas.onprem.ai/ai-deploy-profiles/v1.1.0/ocr-benchmark.schema.json"] = (
    "https://schemas.onprem.ai/ai-deploy-profiles/v1.1.0/ocr-benchmark.schema.json"
)
DECISIONS_FILE_SCHEMA: Literal["https://schemas.onprem.ai/ai-deploy-profiles/v1.0.0/decision-benchmark.schema.json"] = (
    "https://schemas.onprem.ai/ai-deploy-profiles/v1.0.0/decision-benchmark.schema.json"
)
assert (TEXT_GENERATION_FILE_SCHEMA, EMBEDDINGS_FILE_SCHEMA, OCR_FILE_SCHEMA, DECISIONS_FILE_SCHEMA) == (
    BENCHMARK_SCHEMA_ID,
    EMBEDDING_BENCHMARK_SCHEMA_ID,
    OCR_BENCHMARK_SCHEMA_ID,
    DECISION_BENCHMARK_SCHEMA_ID,
), "the run's benchmark file schemas are the schemas the control plane writes"

#: Where the job sees the benchmark file set it reads: the directory the load generator's
#: --pages (OCR), --prompts (coding) or --cases (decisions) names.
BENCHMARK_FILES_CONTAINER_PATH = "/benchmark-files"


class BenchmarkFileSet(BaseModel):
    """A cached file set a workload reads: an OnPrem AI model storage repository of
    benchmark files (the OCR page images, the coding prompts, the decision cases), downloaded once into the
    inference node's cache (content kind ``benchmarks``) and mounted read-only into the
    job. The load generator pins the set's content (the sha256 of its SHA256SUMS) and
    refuses another."""

    model_config = ConfigDict(extra="forbid", strict=True, frozen=True)

    provider: Literal["onprem-ai"] = "onprem-ai"
    #: The published repository, by the name the license server stores it under.
    repository: str

    @property
    def cache_key(self) -> str:
        """The set's cache key: the repository's name, as for model weights."""
        return self.repository

    @property
    def cached_file_set_path(self) -> str:
        """``<provider>/<cache_key>``: where the node keeps the set and the job mounts
        it."""
        return f"{self.provider}/{self.cache_key}"


#: The page set of every ocr-pages/1.x workload.
OCR_PAGE_SET = BenchmarkFileSet(repository="onprem-ai--olmOCR-bench--pages-200dpi")
#: The prompt set of every coding 1.x workload.
CODING_PROMPT_SET = BenchmarkFileSet(repository="onprem-ai--coding-prompts--v1")
#: The case set of every decide-text/1.x and decide-image/1.x workload.
DECISION_CASE_SET = BenchmarkFileSet(repository="onprem-ai--decision-cases--v1")


def benchmark_file_set_of(workloads: list[str]) -> BenchmarkFileSet | None:
    """The cached file set a run of known workloads reads, or None when it reads none.
    One run measures one kind, and the kinds that read a set read one each: OCR reads
    the page set, a decision run reads the case set, and a text generation run that
    names a coding workload reads the prompt set."""
    if any(workload in ALL_OCR_WORKLOAD_IDS for workload in workloads):
        return OCR_PAGE_SET
    if any(workload in DECISION_WORKLOAD_IDS for workload in workloads):
        return DECISION_CASE_SET
    if any(workload in CODING_WORKLOAD_IDS for workload in workloads):
        return CODING_PROMPT_SET
    return None


def benchmark_file_schema_of(workloads: list[str]) -> BenchmarkFileSchema | None:
    """The kind of benchmark file a list of known workload ids writes; None when it names
    workloads of more than one kind."""
    embedding_workload_ids = (*EMBEDDING_WORKLOAD_IDS, *EARLIER_EMBEDDING_WORKLOAD_IDS)
    kinds: set[BenchmarkFileSchema] = {
        OCR_FILE_SCHEMA
        if workload in ALL_OCR_WORKLOAD_IDS
        else DECISIONS_FILE_SCHEMA
        if workload in DECISION_WORKLOAD_IDS
        else EMBEDDINGS_FILE_SCHEMA
        if workload in embedding_workload_ids
        else TEXT_GENERATION_FILE_SCHEMA
        for workload in workloads
    }
    if len(kinds) != 1:
        return None
    return kinds.pop()


def default_workloads(embedding_model: bool) -> list[str]:
    """The workloads a run measures when none are named: the embeddings workloads for a
    profile that declares ``model.capabilities.embedding``, else the full text generation
    benchmark."""
    return list(EMBEDDING_WORKLOAD_IDS if embedding_model else FULL_BENCHMARK_WORKLOAD_IDS)


class BenchmarkTarget(BaseModel):
    """What a benchmark of one replica needs, read from the control plane's records."""

    model_config = ConfigDict(extra="forbid", strict=True)

    inference_service_replica_id: str
    inference_service_id: str
    inference_node_id: uuid.UUID
    inference_node_display_name: str
    routing_model_id: str | None
    #: The replica's OpenAI-compatible container and its port inside the replica.
    container_name: str
    port: int
    #: Whether the API gateway routes clients to the replica now.
    routable: bool
    #: The replica's GPUs' product id; None when they are of several products or unknown.
    gpu_product: str | None
    gpu_count: int
    max_context_length: int | None
    #: The replica's first model image, as the profile names it; None when it has none.
    engine_image: str | None
    #: sha256 of the deployed compose file.
    compose_sha256: str
    #: Whether the deployed profile declares ``model.capabilities.embedding``.
    embedding_model: bool = False
    #: Whether the deployed profile's ``model.capabilities.input`` names ``image``.
    image_input: bool = False
    #: Whether the deployed profile declares ``model.capabilities.decisions``.
    decisions: bool = False
    #: The snapshot the replica's profile was deployed with: where a run reads a file of
    #: the profile from, such as its OCR answer converter.
    deployed_profile_snapshot_digest: str | None = None
    #: The model catalog the replica's profile comes from: the signing policy a benchmark
    #: file set is verified with.
    model_catalog_id: str | None = None


class BenchmarkLevels(BaseModel):
    """One result's levels, as columns: one value per finished level in each series."""

    model_config = ConfigDict(extra="forbid", strict=True)

    concurrency: list[int]
    window_seconds: list[float | None]
    requests: list[float | None]
    requests_failed: list[float | None]
    requests_per_second: list[float | None]
    prefill_tokens_per_second: list[float | None]
    decode_tokens_per_second: list[float | None]
    decode_tokens_per_second_cv: list[float | None]
    time_to_first_token_seconds_p50: list[float | None]
    time_to_first_token_seconds_p90: list[float | None]
    time_to_first_token_seconds_p95: list[float | None]
    inter_token_latency_seconds_p50: list[float | None]
    inter_token_latency_seconds_p90: list[float | None]
    inter_token_latency_seconds_p95: list[float | None]
    request_latency_seconds_p50: list[float | None]
    request_latency_seconds_p90: list[float | None]
    request_latency_seconds_p95: list[float | None]
    prompt_tokens_mean: list[float | None]
    prompt_tokens_stddev: list[float | None]
    completion_tokens_mean: list[float | None]
    completion_tokens_stddev: list[float | None]


class BenchmarkResult(BaseModel):
    """One workload of a run: why it stopped, and its levels so far."""

    model_config = ConfigDict(extra="forbid", strict=True)

    workload: str = Field(description="The versioned workload id.")
    stop_reason: str | None = Field(
        description=(
            "plateau, request-failed, time-to-first-token-limit, max-concurrency, requested-levels "
            "(every chosen concurrency level was measured) or cancelled; null while it runs."
        )
    )
    plateau_concurrency: int | None
    first_failure: str | None = Field(description="The first failed request's complete reason; null when none failed.")
    levels: BenchmarkLevels


class EmbeddingBenchmarkLevels(BaseModel):
    """One embeddings result's levels, as columns: one value per finished level."""

    model_config = ConfigDict(extra="forbid", strict=True)

    concurrency: list[int]
    window_seconds: list[float | None]
    requests: list[float | None]
    requests_failed: list[float | None]
    inputs_per_second: list[float | None]
    input_tokens_per_second: list[float | None]
    request_latency_seconds_p50: list[float | None]
    request_latency_seconds_p90: list[float | None]
    request_latency_seconds_p95: list[float | None]


class EmbeddingBenchmarkResult(BaseModel):
    """One embeddings workload of a run: why it stopped, and its levels so far."""

    model_config = ConfigDict(extra="forbid", strict=True)

    workload: str = Field(description="The versioned workload id.")
    vector_dimensions: int | None = Field(
        description="The length of the vectors the engine answered; null until one was answered."
    )
    stop_reason: str | None = Field(
        description=(
            "plateau, request-failed, max-concurrency, requested-levels (every chosen concurrency "
            "level was measured) or cancelled; null while it runs."
        )
    )
    plateau_concurrency: int | None
    first_failure: str | None = Field(description="The first failed request's complete reason; null when none failed.")
    levels: EmbeddingBenchmarkLevels


class OcrBenchmarkLevels(BaseModel):
    """One OCR result's levels, as columns: one value per finished level."""

    model_config = ConfigDict(extra="forbid", strict=True)

    concurrency: list[int]
    window_seconds: list[float | None]
    requests: list[float | None]
    requests_failed: list[float | None]
    pages_truncated: list[float | None]
    pages_per_minute: list[float | None]
    seconds_per_page_p50: list[float | None]
    seconds_per_page_p90: list[float | None]
    seconds_per_page_p95: list[float | None]
    time_to_first_token_seconds_p50: list[float | None]
    time_to_first_token_seconds_p95: list[float | None]
    prompt_tokens_mean: list[float | None]
    completion_tokens_mean: list[float | None]


class OcrAccuracyGroupView(BaseModel):
    """The accuracy of one group of the olmOCR-Bench checker's tests."""

    model_config = ConfigDict(extra="forbid", strict=True)

    name: str = Field(
        description="The group, as the checker names it: a test definition file (such as arxiv_math), or baseline."
    )
    tests: int = Field(description="How many tests the group holds.")
    score: float = Field(description="The share of the group's tests that pass, from 0 to 1.")


class OcrAccuracyView(BaseModel):
    """How right an OCR full pass's page texts are, as the olmOCR-Bench checker scores them."""

    model_config = ConfigDict(extra="forbid", strict=True)

    score: float = Field(
        description=(
            "The mean of the groups' scores, from 0 to 1: the score olmOCR-Bench publishes (there "
            "as a percentage), so it compares with published results. It is not the share of all "
            "tests that pass: every group counts the same, whatever its number of tests."
        )
    )
    groups: list[OcrAccuracyGroupView] = Field(description="The checker's groups, sorted by name.")


class OcrFullPassView(BaseModel):
    """An OCR workload's full pass: every page of its set read once, after the levels."""

    model_config = ConfigDict(extra="forbid", strict=True)

    concurrency: int = Field(description="The requests in flight during the pass: the workload's plateau concurrency.")
    window_seconds: float | None = Field(description="From the first page sent to the last answered.")
    requests: int = Field(description="Every page of the set: one request is one page.")
    requests_failed: int = Field(
        description=(
            "The pages whose request failed. A failed request does not end the pass: its page has "
            "no text, so every test of it fails in accuracy."
        )
    )
    pages_truncated: int = Field(
        description=(
            "The pass's answers that stopped at the workload's answer limit: their text may be cut, "
            "and the checker scores what is there."
        )
    )
    pages_per_minute: float | None = Field(
        description=(
            "The pass's answered pages per minute of it, its start and its end included: below the "
            "best level's figure."
        )
    )
    accuracy: OcrAccuracyView | None = Field(
        description=(
            "The pass's accuracy; null when no page was answered, and when the checker could not "
            "score (accuracy_failure says why)."
        )
    )
    accuracy_failure: str | None = Field(
        description=(
            "Why the checker gave no accuracy, with the end of its output; null when it scored, and "
            "when no page was answered. The pass's speed figures stand without it."
        )
    )
    first_failure: str | None = Field(
        description=(
            "The reason of the first request that failed during the full pass, complete, with the "
            "page it sent; null when none failed in the pass."
        )
    )


class OcrBenchmarkResult(BaseModel):
    """One OCR workload of a run: why it stopped, its levels so far, and its full pass."""

    model_config = ConfigDict(extra="forbid", strict=True)

    workload: str = Field(description="The versioned workload id.")
    stop_reason: str | None = Field(
        description=(
            "plateau, request-failed, max-concurrency, requested-levels (every chosen concurrency "
            "level was measured) or cancelled; null while it runs."
        )
    )
    plateau_concurrency: int | None
    first_failure: str | None = Field(
        description=(
            "The reason of the request that failed during the levels and ended them, complete, with "
            "the page it sent; null when no level failed. A failure during the full pass is in "
            "full_pass.first_failure."
        )
    )
    levels: OcrBenchmarkLevels
    prompt: str | None = Field(
        default=None,
        description=(
            "The text every request of the workload sent after its page image: the deploy profile's "
            "benchmarks/ocr-prompt.txt as it was deployed. Null when the requests held the page image "
            "alone. It is not written into the benchmark file: the profile holds it."
        ),
    )
    full_pass: OcrFullPassView | None = Field(
        description=(
            "Every page of the workload's set read once at its plateau concurrency, with the "
            "accuracy of the page texts. Null while the levels run, for ocr-pages/1.0.0 (it makes "
            "none), for a run at chosen levels, and when the levels ended for a failed request or a "
            "cancellation."
        )
    )


class DecisionBenchmarkLevels(BaseModel):
    """One decision result's levels, as columns: one value per finished level."""

    model_config = ConfigDict(extra="forbid", strict=True)

    concurrency: list[int]
    window_seconds: list[float | None]
    requests: list[float | None]
    requests_failed: list[float | None]
    decisions_correct: list[float | None]
    decisions_per_second: list[float | None]
    seconds_per_decision_p50: list[float | None]
    seconds_per_decision_p90: list[float | None]
    seconds_per_decision_p95: list[float | None]
    prompt_tokens_mean: list[float | None]


class DecisionAccuracyGroupView(BaseModel):
    """The accuracy of one group of a full pass's cases."""

    model_config = ConfigDict(extra="forbid", strict=True)

    name: str = Field(description="The group: the source its cases come from, such as aegis2.")
    cases: int = Field(description="How many cases the group holds, answered or not.")
    score: float = Field(description="The share of the group's cases answered with their gold answer, from 0 to 1.")


class DecisionAccuracyView(BaseModel):
    """How right a decision full pass's answers are."""

    model_config = ConfigDict(extra="forbid", strict=True)

    score: float = Field(
        description=(
            "The share of the set's cases answered with their gold answer, from 0 to 1: the same kind "
            "of figure as a level's decisions_correct over its requests."
        )
    )
    expected_calibration_error: float | None = Field(
        description=(
            "How far the answers' stated probability for their own selection is from their share of "
            "correct answers, over all cases together in 10 equal-width bins: 0 when a stated 80 percent is right 80 "
            "percent of the time. Null when no answer stated one."
        )
    )
    groups: list[DecisionAccuracyGroupView] = Field(description="The set's groups, sorted by name.")


class DecisionFullPassView(BaseModel):
    """A decision workload's full pass: every case of its set sent once, after the levels."""

    model_config = ConfigDict(extra="forbid", strict=True)

    concurrency: int = Field(description="The requests in flight during the pass: the workload's plateau concurrency.")
    window_seconds: float | None = Field(description="From the first case sent to the last answered.")
    requests: int = Field(description="Every case of the set: one request is one decision.")
    requests_failed: int = Field(
        description=(
            "The cases whose request failed. A failed request does not end the pass: its case "
            "counts as not correct in accuracy."
        )
    )
    decisions_per_second: float | None = Field(
        description=(
            "The pass's answered decisions per second of it, its start and its end included: below "
            "the best level's figure."
        )
    )
    accuracy: DecisionAccuracyView | None = Field(description="The pass's accuracy; null when no case was answered.")
    first_failure: str | None = Field(
        description=(
            "The reason of the first request that failed during the full pass, complete, with the "
            "case it sent; null when none failed in the pass."
        )
    )


class DecisionBenchmarkResult(BaseModel):
    """One decision workload of a run: why it stopped, its levels so far, and its full pass."""

    model_config = ConfigDict(extra="forbid", strict=True)

    workload: str = Field(description="The versioned workload id.")
    stop_reason: str | None = Field(
        description=(
            "plateau, request-failed, max-concurrency, requested-levels (every chosen concurrency "
            "level was measured) or cancelled; null while it runs."
        )
    )
    plateau_concurrency: int | None
    first_failure: str | None = Field(
        description=(
            "The reason of the request that failed during the levels and ended them, complete, with "
            "the case it sent; null when no level failed. A failure during the full pass is in "
            "full_pass.first_failure."
        )
    )
    levels: DecisionBenchmarkLevels
    full_pass: DecisionFullPassView | None = Field(
        description=(
            "Every case of the workload's set sent once at its plateau concurrency, with the accuracy "
            "of the answers. Null while the levels run, for a run at chosen levels, and when the "
            "levels ended for a failed request or a cancellation."
        )
    )


class NotRunWorkloadView(BaseModel):
    """A workload of the run that was not measured, and why."""

    model_config = ConfigDict(extra="forbid", strict=True)

    workload: str
    reason: str


class _BenchmarkRunFields(BaseModel):
    """What every replica benchmark run answers, whatever endpoint it measures."""

    model_config = ConfigDict(extra="forbid", strict=True)

    inference_service_replica_job_id: str
    inference_service_replica_id: str
    inference_service_id: str
    inference_node_id: uuid.UUID
    routing_model_id: str | None
    state: RunState = Field(
        description=(
            "running; succeeded (every workload stopped on its own); failed (the run could not "
            "measure, see failure); cancelled (someone stopped it, or the replica was stopped). "
            "Finished levels stay in every state."
        )
    )
    started_at: datetime
    finished_at: datetime | None
    failure: str | None = Field(description="Why the run failed, complete; null unless it failed.")
    cancellation: ReplicaJobCancellationView | None = Field(
        default=None,
        description=(
            "Why the run was stopped, with the next step: cancelled on request, its replica "
            "stopped or replaced, its inference node entered maintenance or its software "
            "stopped. Null unless the run is cancelled. A stopped run is not started again "
            "by itself: start it again with POST .../benchmark/start."
        ),
    )
    load_generator_image: str
    load_generator_version: str | None
    not_run: list[NotRunWorkloadView] = Field(
        description=(
            "Every workload asked for that was not started, and why, decided before it sent a "
            "request (such as inputs longer than the model's context). A workload that started "
            "and then failed is in results, with stop_reason request-failed and its first_failure."
        )
    )
    benchmark_file: str | None = Field(
        description=(
            "The run as a deploy profile benchmark file (YAML text), written against "
            "benchmark_file_schema. Nothing is written or stored anywhere: commit it yourself "
            "to the deploy profile, at benchmark_file_path. The model card shows the newest file "
            "only: a later file with fewer workloads hides the others, so commit the file of a "
            "run that measured them all. Null while the run runs, and when "
            "it has none (benchmark_file_unavailable_reason)."
        )
    )
    benchmark_file_path: str | None = Field(
        description=(
            "Where benchmark_file goes, relative to the deploy profile's directory: "
            "benchmarks/<YYYY-MM-DD>-<HHMM>Z-llmperfbench.yaml for text generation, "
            "-embedperfbench.yaml for embeddings, -ocrperfbench.yaml for OCR, "
            "-decisionperfbench.yaml for decisions, the UTC date, "
            "hour and minute the run started (started_at); a new file beside the earlier "
            "runs', never a replacement. Null when benchmark_file is null."
        )
    )
    benchmark_file_unavailable_reason: str | None


_BENCHMARK_FILE_SCHEMA_DESCRIPTION = (
    "The kind of benchmark the run measures, named by the $schema value its benchmark_file "
    "carries. It decides the shape of results: "
    f"{TEXT_GENERATION_FILE_SCHEMA} for text generation workloads, {EMBEDDINGS_FILE_SCHEMA} "
    f"for embeddings workloads, {OCR_FILE_SCHEMA} for OCR workloads, {DECISIONS_FILE_SCHEMA} "
    "for decision workloads. It is an identifier: "
    "nothing fetches the URL, and the control plane validates against its own copy. One run "
    "measures one kind; a start naming workloads of two kinds is refused."
)


class TextGenerationBenchmarkRunView(_BenchmarkRunFields):
    """A replica benchmark of text generation workloads (POST /v1/chat/completions)."""

    benchmark_file_schema: Literal["https://schemas.onprem.ai/ai-deploy-profiles/v1.1.0/benchmark.schema.json"] = Field(
        description=_BENCHMARK_FILE_SCHEMA_DESCRIPTION
    )
    results: list[BenchmarkResult] = Field(
        description="One entry per text generation workload that started, in the order they ran."
    )


class EmbeddingsBenchmarkRunView(_BenchmarkRunFields):
    """A replica benchmark of embeddings workloads (POST /v1/embeddings)."""

    benchmark_file_schema: Literal[
        "https://schemas.onprem.ai/ai-deploy-profiles/v1.0.0/embedding-benchmark.schema.json"
    ] = Field(description=_BENCHMARK_FILE_SCHEMA_DESCRIPTION)
    results: list[EmbeddingBenchmarkResult] = Field(
        description="One entry per embeddings workload that started, in the order they ran."
    )


class OcrBenchmarkRunView(_BenchmarkRunFields):
    """A replica benchmark of OCR workloads: one page image per POST /v1/chat/completions."""

    benchmark_file_schema: Literal["https://schemas.onprem.ai/ai-deploy-profiles/v1.1.0/ocr-benchmark.schema.json"] = Field(
        description=_BENCHMARK_FILE_SCHEMA_DESCRIPTION
    )
    results: list[OcrBenchmarkResult] = Field(
        description="One entry per OCR workload that started, in the order they ran."
    )


class DecisionsBenchmarkRunView(_BenchmarkRunFields):
    """A replica benchmark of decision workloads: one typed decision per POST /v1/decisions."""

    benchmark_file_schema: Literal["https://schemas.onprem.ai/ai-deploy-profiles/v1.0.0/decision-benchmark.schema.json"] = Field(
        description=_BENCHMARK_FILE_SCHEMA_DESCRIPTION
    )
    results: list[DecisionBenchmarkResult] = Field(
        description="One entry per decision workload that started, in the order they ran."
    )


AnyBenchmarkRunView = (
    TextGenerationBenchmarkRunView | EmbeddingsBenchmarkRunView | OcrBenchmarkRunView | DecisionsBenchmarkRunView
)

#: One replica benchmark, read from its replica job: its shape is the one its
#: benchmark_file_schema names.
BenchmarkRunView = Annotated[AnyBenchmarkRunView, Field(discriminator="benchmark_file_schema")]


def load_generator_command(
    target: BenchmarkTarget,
    workloads: list[str],
    concurrency_levels: list[int] | None = None,
    requests_per_level: int | None = None,
    ocr_answer_converter: str | None = None,
    ocr_prompt: str | None = None,
) -> list[str]:
    """The load generator's arguments: the versioned workloads, aimed at the replica's
    container by its name on the replica network; an OCR run also names where the job
    sees its page set, a coding run where it sees its prompt set, a decision run where
    it sees its case set, and a run at chosen levels names them (and its sample size)."""
    command = [
        "--base-url", f"http://{target.container_name}:{target.port}/v1",
        "--workload", ",".join(workloads),
    ]
    if target.max_context_length:
        command += ["--max-context-tokens", str(target.max_context_length)]
    if any(workload in ALL_OCR_WORKLOAD_IDS for workload in workloads):
        command += ["--pages", BENCHMARK_FILES_CONTAINER_PATH]
    if any(workload in OCR_WORKLOAD_IDS for workload in workloads):
        # Only for a workload that makes a full pass: an image from before the checker
        # does not know the flag, and ocr-pages/1.0.0 needs none.
        command += ["--ocr-checker", OCR_CHECKER_CONTAINER_PATH]
        if ocr_answer_converter is not None:
            # The profile's own converter, as text: a job mounts cached file sets only,
            # so the file itself cannot reach it.
            command += ["--ocr-answer-converter-source", ocr_answer_converter]
        if ocr_prompt is not None:
            # The profile's own prompt, sent after every page image. Only for a current
            # workload: an image from before the flag does not know it.
            command += ["--ocr-prompt", ocr_prompt]
    if any(workload in CODING_WORKLOAD_IDS for workload in workloads):
        command += ["--prompts", BENCHMARK_FILES_CONTAINER_PATH]
    if any(workload in DECISION_WORKLOAD_IDS for workload in workloads):
        command += ["--cases", BENCHMARK_FILES_CONTAINER_PATH]
    if concurrency_levels:
        command += ["--concurrency", ",".join(str(level) for level in concurrency_levels)]
        if requests_per_level:
            command += ["--requests-per-level", str(requests_per_level)]
    return command


def compose_sha256(compose_bytes: bytes) -> str:
    return hashlib.sha256(compose_bytes).hexdigest()


class _Folded(BaseModel):
    """The load generator's records, folded."""

    model_config = ConfigDict(extra="forbid", strict=True)

    version: str | None = None
    #: A start record said its levels were chosen (``concurrency_levels``).
    levels_chosen: bool = False
    results: list[BenchmarkResult] = []
    embeddings_results: list[EmbeddingBenchmarkResult] = []
    ocr_results: list[OcrBenchmarkResult] = []
    decision_results: list[DecisionBenchmarkResult] = []
    not_run: list[NotRunWorkloadView] = []
    tool_error: str | None = None


def _empty_levels() -> BenchmarkLevels:
    return BenchmarkLevels(concurrency=[], **{name: [] for name in LEVEL_SERIES})


def _empty_embedding_levels() -> EmbeddingBenchmarkLevels:
    return EmbeddingBenchmarkLevels(concurrency=[], **{name: [] for name in EMBEDDING_LEVEL_SERIES})


def _empty_ocr_levels() -> OcrBenchmarkLevels:
    return OcrBenchmarkLevels(concurrency=[], **{name: [] for name in OCR_LEVEL_SERIES})


def _empty_decision_levels() -> DecisionBenchmarkLevels:
    return DecisionBenchmarkLevels(concurrency=[], **{name: [] for name in DECISION_LEVEL_SERIES})


def _ocr_full_pass_of(record: dict[str, Any]) -> OcrFullPassView:
    """An OCR workload's full-pass record, read."""
    accuracy = record.get("accuracy")
    window = record.get("window_seconds")
    rate = record.get("pages_per_minute")
    return OcrFullPassView(
        concurrency=int(record["concurrency"]),
        window_seconds=None if window is None else float(window),
        requests=int(record["requests"]),
        requests_failed=int(record.get("requests_failed") or 0),
        pages_truncated=int(record.get("pages_truncated") or 0),
        pages_per_minute=None if rate is None else float(rate),
        accuracy=(
            OcrAccuracyView(
                score=float(accuracy["score"]),
                groups=[
                    OcrAccuracyGroupView(name=str(group["name"]), tests=int(group["tests"]), score=float(group["score"]))
                    for group in accuracy.get("groups") or []
                ],
            )
            if isinstance(accuracy, dict)
            else None
        ),
        accuracy_failure=None if record.get("accuracy_failure") is None else str(record["accuracy_failure"]),
        first_failure=None if record.get("first_failure") is None else str(record["first_failure"]),
    )


def _full_pass_of(record: dict[str, Any]) -> DecisionFullPassView:
    """A decision workload's full-pass record, read."""
    accuracy = record.get("accuracy")
    window = record.get("window_seconds")
    rate = record.get("decisions_per_second")
    calibration_error = accuracy.get("expected_calibration_error") if isinstance(accuracy, dict) else None
    return DecisionFullPassView(
        concurrency=int(record["concurrency"]),
        window_seconds=None if window is None else float(window),
        requests=int(record["requests"]),
        requests_failed=int(record.get("requests_failed") or 0),
        decisions_per_second=None if rate is None else float(rate),
        accuracy=(
            DecisionAccuracyView(
                score=float(accuracy["score"]),
                expected_calibration_error=None if calibration_error is None else float(calibration_error),
                groups=[
                    DecisionAccuracyGroupView(name=str(group["name"]), cases=int(group["cases"]), score=float(group["score"]))
                    for group in accuracy.get("groups") or []
                ],
            )
            if isinstance(accuracy, dict)
            else None
        ),
        first_failure=None if record.get("first_failure") is None else str(record["first_failure"]),
    )


def fold_output(job: ReplicaJobView) -> _Folded:
    """The job's standard output lines, read as the load generator's JSON records. A line
    that is not one of them (standard error, progress) is skipped: the job keeps it."""
    folded = _Folded()
    current: BenchmarkResult | EmbeddingBenchmarkResult | OcrBenchmarkResult | DecisionBenchmarkResult | None = None
    for line in job.output_lines:
        if line.stream != "stdout" or not line.text.startswith("{"):
            continue
        try:
            record = json.loads(line.text)
        except json.JSONDecodeError:
            continue
        record_type = record.get("type")
        if record_type == "start":
            folded.version = record.get("tool_version") or folded.version
            folded.levels_chosen = folded.levels_chosen or record.get("levels_chosen") is True
            if record.get("workload") in ALL_OCR_WORKLOAD_IDS:
                current = OcrBenchmarkResult(
                    workload=record.get("workload") or "",
                    stop_reason=None,
                    plateau_concurrency=None,
                    first_failure=None,
                    levels=_empty_ocr_levels(),
                    prompt=record.get("prompt") or None,
                    full_pass=None,
                )
                folded.ocr_results.append(current)
            elif record.get("endpoint") == "/v1/decisions":
                current = DecisionBenchmarkResult(
                    workload=record.get("workload") or "",
                    stop_reason=None,
                    plateau_concurrency=None,
                    first_failure=None,
                    levels=_empty_decision_levels(),
                    full_pass=None,
                )
                folded.decision_results.append(current)
            elif record.get("endpoint") == "/v1/embeddings":
                current = EmbeddingBenchmarkResult(
                    workload=record.get("workload") or "",
                    vector_dimensions=None,
                    stop_reason=None,
                    plateau_concurrency=None,
                    first_failure=None,
                    levels=_empty_embedding_levels(),
                )
                folded.embeddings_results.append(current)
            else:
                current = BenchmarkResult(
                    workload=record.get("workload") or "",
                    stop_reason=None,
                    plateau_concurrency=None,
                    first_failure=None,
                    levels=_empty_levels(),
                )
                folded.results.append(current)
        elif record_type == "level" and current is not None:
            series = (
                OCR_LEVEL_SERIES
                if isinstance(current, OcrBenchmarkResult)
                else DECISION_LEVEL_SERIES
                if isinstance(current, DecisionBenchmarkResult)
                else EMBEDDING_LEVEL_SERIES
                if isinstance(current, EmbeddingBenchmarkResult)
                else LEVEL_SERIES
            )
            current.levels.concurrency.append(int(record["concurrency"]))
            for name in series:
                value = record.get(name)
                getattr(current.levels, name).append(None if value is None else float(value))
            if record.get("first_failure") and current.first_failure is None:
                current.first_failure = str(record["first_failure"])
        elif record_type == "full-pass" and isinstance(current, DecisionBenchmarkResult):
            current.full_pass = _full_pass_of(record)
        elif record_type == "full-pass" and isinstance(current, OcrBenchmarkResult):
            current.full_pass = _ocr_full_pass_of(record)
        elif record_type == "end" and current is not None:
            current.stop_reason = record.get("stop_reason")
            plateau = record.get("plateau_concurrency")
            current.plateau_concurrency = None if plateau is None else int(plateau)
            if isinstance(current, EmbeddingBenchmarkResult):
                dimensions = record.get("vector_dimensions")
                current.vector_dimensions = None if dimensions is None else int(dimensions)
        elif record_type == "not-run":
            folded.not_run.append(
                NotRunWorkloadView(workload=str(record.get("workload") or ""), reason=str(record.get("reason") or ""))
            )
        elif record_type == "error":
            folded.tool_error = str(record.get("message"))
    return folded


def benchmark_run_from_job(
    job: ReplicaJobView, target: BenchmarkTarget, benchmark_file_schema: BenchmarkFileSchema | None = None
) -> AnyBenchmarkRunView:
    """The benchmark a replica job holds, with its benchmark file once it ended.
    ``benchmark_file_schema`` is the kind the run measures: the caller that started it
    knows; a later read takes it from the load generator's records
    (``benchmark_file_schema_of_job``)."""
    folded = fold_output(job)
    if benchmark_file_schema is None:
        benchmark_file_schema = benchmark_file_schema_of_job(job, target)
    failure = job.failure
    unknown_flag = _unknown_chosen_levels_flag(job)
    if unknown_flag is not None:
        failure = (
            f"The load generator image {job.image} is from a release before chosen concurrency "
            f"levels: it does not know {unknown_flag}, so it measured nothing. Start the benchmark "
            "again without concurrency_levels and requests_per_level, or set the current release's "
            "load generator with PUT /api/config/replica-benchmark (replica_benchmark_image; null "
            "runs the installed release's own)."
        )
    elif folded.tool_error is not None:
        failure = f"The load generator stopped: {folded.tool_error}"
    else:
        measured: list[BenchmarkResult | EmbeddingBenchmarkResult | OcrBenchmarkResult | DecisionBenchmarkResult] = [
            *folded.results,
            *folded.embeddings_results,
            *folded.ocr_results,
            *folded.decision_results,
        ]
        for result in measured:
            if result.stop_reason == "request-failed":
                concurrency = result.levels.concurrency[-1] if result.levels.concurrency else None
                failure = (
                    f"Workload {result.workload}: a request to the replica failed at concurrency "
                    f"{concurrency}: {result.first_failure or 'the load generator gave no reason'}"
                )
                break
    state: RunState = job.state
    if state == "succeeded" and failure is not None:
        state = "failed"
    fields = {
        "inference_service_replica_job_id": job.inference_service_replica_job_id,
        "inference_service_replica_id": target.inference_service_replica_id,
        "inference_service_id": target.inference_service_id,
        "inference_node_id": target.inference_node_id,
        "routing_model_id": target.routing_model_id,
        "state": state,
        "started_at": job.started_at,
        "finished_at": job.finished_at,
        "failure": failure if state == "failed" else None,
        "cancellation": job.cancellation if state == "cancelled" else None,
        "load_generator_image": job.image,
        "load_generator_version": folded.version,
        "not_run": folded.not_run,
        "benchmark_file": None,
        "benchmark_file_path": None,
        "benchmark_file_unavailable_reason": None,
    }
    view: AnyBenchmarkRunView
    if benchmark_file_schema == OCR_FILE_SCHEMA:
        view = OcrBenchmarkRunView(benchmark_file_schema=OCR_FILE_SCHEMA, results=folded.ocr_results, **fields)
    elif benchmark_file_schema == DECISIONS_FILE_SCHEMA:
        view = DecisionsBenchmarkRunView(
            benchmark_file_schema=DECISIONS_FILE_SCHEMA, results=folded.decision_results, **fields
        )
    elif benchmark_file_schema == EMBEDDINGS_FILE_SCHEMA:
        view = EmbeddingsBenchmarkRunView(
            benchmark_file_schema=EMBEDDINGS_FILE_SCHEMA, results=folded.embeddings_results, **fields
        )
    else:
        view = TextGenerationBenchmarkRunView(
            benchmark_file_schema=TEXT_GENERATION_FILE_SCHEMA, results=folded.results, **fields
        )
    if state == "running":
        return view
    reason = _CHOSEN_LEVELS_NO_FILE if folded.levels_chosen else _unavailable_reason(target)
    document: dict[str, Any] | None = None
    if reason is None:
        if isinstance(view, OcrBenchmarkRunView):
            document = ocr_benchmark_file_document(view, target)
        elif isinstance(view, DecisionsBenchmarkRunView):
            document = decision_benchmark_file_document(view, target)
        elif isinstance(view, EmbeddingsBenchmarkRunView):
            document = embedding_benchmark_file_document(view, target)
        else:
            document = benchmark_file_document(view, target)
    if document is not None and not document["results"]:
        document, reason = None, "no workload finished a level without a failed request, so there is no figure to keep"
    if document is None:
        view.benchmark_file_unavailable_reason = reason
        return view
    view.benchmark_file = render_benchmark_file(document)
    if isinstance(view, OcrBenchmarkRunView):
        view.benchmark_file_path = ocr_benchmark_file_name(view.started_at)
    elif isinstance(view, DecisionsBenchmarkRunView):
        view.benchmark_file_path = decision_benchmark_file_name(view.started_at)
    elif isinstance(view, EmbeddingsBenchmarkRunView):
        view.benchmark_file_path = embedding_benchmark_file_name(view.started_at)
    else:
        view.benchmark_file_path = benchmark_file_name(view.started_at)
    return view


def benchmark_file_schema_of_job(job: ReplicaJobView, target: BenchmarkTarget) -> BenchmarkFileSchema:
    """The kind a run measures, read from the load generator's records: the one its start
    records name, else the one of the workloads it did not run. A run that wrote no
    record yet measures the kind its replica's profile is benchmarked on by default."""
    folded = fold_output(job)
    if folded.ocr_results:
        return OCR_FILE_SCHEMA
    if folded.decision_results:
        return DECISIONS_FILE_SCHEMA
    if folded.embeddings_results:
        return EMBEDDINGS_FILE_SCHEMA
    if folded.results:
        return TEXT_GENERATION_FILE_SCHEMA
    workloads = [entry.workload for entry in folded.not_run]
    if workloads:
        return benchmark_file_schema_of(workloads) or TEXT_GENERATION_FILE_SCHEMA
    return EMBEDDINGS_FILE_SCHEMA if target.embedding_model else TEXT_GENERATION_FILE_SCHEMA


class _BenchmarkFileDumper(yaml.SafeDumper):
    """Writes each level series as one inline row, so the columns read side by side."""


def _represent_series(dumper: yaml.SafeDumper, values: list[Any]) -> yaml.Node:
    flow = all(value is None or isinstance(value, (int, float)) for value in values)
    return dumper.represent_sequence("tag:yaml.org,2002:seq", values, flow_style=flow)


def _represent_number(dumper: yaml.SafeDumper, value: float) -> yaml.Node:
    """A whole number is written without a fraction (20, not 20.0)."""
    if value.is_integer():
        return dumper.represent_int(int(value))
    return dumper.represent_float(value)


_BenchmarkFileDumper.add_representer(list, _represent_series)
_BenchmarkFileDumper.add_representer(float, _represent_number)


def render_benchmark_file(document: dict[str, Any]) -> str:
    return yaml.dump(document, Dumper=_BenchmarkFileDumper, sort_keys=False, allow_unicode=True, width=4096)


#: Why a run at chosen levels writes no benchmark file: a model card shows its newest
#: benchmark file, and a probe of a few levels would replace a full benchmark there.
_CHOSEN_LEVELS_NO_FILE = (
    "the run measured chosen concurrency levels (concurrency_levels): it is a quick comparison, "
    "not a benchmark of the workloads' own ladders, so it offers no benchmark file to commit (a "
    "model card shows the newest committed one, and a few levels must not stand in for a "
    "benchmark there); read its figures from results, and start a run without "
    "concurrency_levels for a benchmark file to commit"
)

#: The flags of chosen levels, as Go's flag package names an unknown one on standard error.
_CHOSEN_LEVELS_FLAGS = ("-concurrency", "-requests-per-level")


def _unknown_chosen_levels_flag(job: ReplicaJobView) -> str | None:
    """The chosen-levels flag a load generator from an earlier release refused, read from
    its standard error; None when it refused none."""
    if job.state != "failed":
        return None
    for line in job.output_lines:
        if line.stream != "stderr":
            continue
        for flag in _CHOSEN_LEVELS_FLAGS:
            if line.text.strip() == f"flag provided but not defined: {flag}":
                return f"--{flag.lstrip('-')}"
    return None


def _unavailable_reason(target: BenchmarkTarget) -> str | None:
    """A benchmark file names the GPUs and the engine image; without them it describes
    nothing anyone could compare."""
    if target.gpu_product is None or target.gpu_count == 0:
        return (
            "the replica's GPUs are not all one product the inference node reported by name, so the "
            "figures cannot be written as a benchmark of one GPU product; read them from results"
        )
    if target.engine_image is None:
        return "the replica names no model image, so the benchmark file cannot name the engine it measured"
    return None


def _envelope(view: _BenchmarkRunFields, target: BenchmarkTarget, schema_id: str) -> dict[str, Any]:
    """The fields every benchmark file kind shares, in the agreed order."""
    # The UTC second the run started, the moment the file is also named after.
    measured_on = f"{view.started_at.astimezone(UTC):%Y-%m-%dT%H:%M:%S}Z"
    run: dict[str, Any] = {"load_generator": {"image": view.load_generator_image}}
    if view.load_generator_version:
        run["load_generator"]["version"] = view.load_generator_version
    return {
        "$schema": schema_id,
        "measured_on": measured_on,
        "subject": {
            "hardware": {"gpu": {"product": target.gpu_product, "count": target.gpu_count}},
            "engine": {"image": target.engine_image},
            "compose_sha256": target.compose_sha256,
        },
        "run": run,
    }


def embedding_benchmark_file_document(view: EmbeddingsBenchmarkRunView, target: BenchmarkTarget) -> dict[str, Any]:
    """An embeddings run as its benchmark file's document, in the agreed order. A level
    with a failed request is left out: it measured no figure. A workload that never ended
    is left out; a workload that was not run is listed in ``not_run`` with its reason."""
    results: list[dict[str, Any]] = []
    for result in view.results:
        if result.stop_reason is None:
            continue
        keep = [index for index, failed in enumerate(result.levels.requests_failed) if not failed]
        if not keep:
            continue
        levels: dict[str, Any] = {"concurrency": [result.levels.concurrency[index] for index in keep]}
        for name in EMBEDDING_LEVEL_SERIES:
            levels[name] = [getattr(result.levels, name)[index] for index in keep]
        entry: dict[str, Any] = {"workload": result.workload}
        if result.vector_dimensions is not None:
            entry["vector_dimensions"] = result.vector_dimensions
        entry["stop_reason"] = result.stop_reason
        if result.plateau_concurrency is not None:
            entry["plateau_concurrency"] = result.plateau_concurrency
        entry["levels"] = levels
        results.append(entry)
    document = {**_envelope(view, target, EMBEDDING_BENCHMARK_SCHEMA_ID), "results": results}
    if view.not_run:
        document["not_run"] = [{"workload": entry.workload, "reason": entry.reason} for entry in view.not_run]
    return document


def ocr_benchmark_file_document(view: OcrBenchmarkRunView, target: BenchmarkTarget) -> dict[str, Any]:
    """An OCR run as its benchmark file's document, in the agreed order. A level with a
    failed request is left out: it measured no figure. A workload that never ended is
    left out; a workload that was not run is listed in ``not_run`` with its reason. A
    workload's full pass follows its levels, with its accuracy inside it; the reasons of
    a failed request and of a checker that could not score stay in the run, a file holds
    figures."""
    results: list[dict[str, Any]] = []
    for result in view.results:
        if result.stop_reason is None:
            continue
        keep = [index for index, failed in enumerate(result.levels.requests_failed) if not failed]
        if not keep:
            continue
        levels: dict[str, Any] = {"concurrency": [result.levels.concurrency[index] for index in keep]}
        for name in OCR_LEVEL_SERIES:
            levels[name] = [getattr(result.levels, name)[index] for index in keep]
        entry: dict[str, Any] = {"workload": result.workload, "stop_reason": result.stop_reason}
        if result.plateau_concurrency is not None:
            entry["plateau_concurrency"] = result.plateau_concurrency
        entry["levels"] = levels
        if result.full_pass is not None:
            entry["full_pass"] = result.full_pass.model_dump(
                mode="json", exclude_none=True, exclude={"first_failure", "accuracy_failure"}
            )
        results.append(entry)
    document = {**_envelope(view, target, OCR_BENCHMARK_SCHEMA_ID), "results": results}
    if view.not_run:
        document["not_run"] = [{"workload": entry.workload, "reason": entry.reason} for entry in view.not_run]
    return document


def decision_benchmark_file_document(view: DecisionsBenchmarkRunView, target: BenchmarkTarget) -> dict[str, Any]:
    """A decision run as its benchmark file's document, in the agreed order. A level with
    a failed request is left out: it measured no figure. A workload that never ended is
    left out; a workload that was not run is listed in ``not_run`` with its reason. A
    workload's full pass follows its levels, with its accuracy inside it; the reason of a
    failed request stays in the run, a file holds figures."""
    results: list[dict[str, Any]] = []
    for result in view.results:
        if result.stop_reason is None:
            continue
        keep = [index for index, failed in enumerate(result.levels.requests_failed) if not failed]
        if not keep:
            continue
        levels: dict[str, Any] = {"concurrency": [result.levels.concurrency[index] for index in keep]}
        for name in DECISION_LEVEL_SERIES:
            levels[name] = [getattr(result.levels, name)[index] for index in keep]
        entry: dict[str, Any] = {"workload": result.workload, "stop_reason": result.stop_reason}
        if result.plateau_concurrency is not None:
            entry["plateau_concurrency"] = result.plateau_concurrency
        entry["levels"] = levels
        if result.full_pass is not None:
            entry["full_pass"] = result.full_pass.model_dump(mode="json", exclude_none=True, exclude={"first_failure"})
        results.append(entry)
    document = {**_envelope(view, target, DECISION_BENCHMARK_SCHEMA_ID), "results": results}
    if view.not_run:
        document["not_run"] = [{"workload": entry.workload, "reason": entry.reason} for entry in view.not_run]
    return document


def benchmark_file_document(view: TextGenerationBenchmarkRunView, target: BenchmarkTarget) -> dict[str, Any]:
    """A text generation run as its benchmark file's document, in the agreed order. A
    level with a failed request is left out: it measured no figure. A workload that never
    ended is left out."""
    results: list[dict[str, Any]] = []
    for result in view.results:
        if result.stop_reason is None:
            continue
        keep = [
            index
            for index, failed in enumerate(result.levels.requests_failed)
            if not failed
        ]
        if not keep:
            continue
        levels: dict[str, Any] = {"concurrency": [result.levels.concurrency[index] for index in keep]}
        for name in LEVEL_SERIES:
            levels[name] = [getattr(result.levels, name)[index] for index in keep]
        entry: dict[str, Any] = {"workload": result.workload, "stop_reason": result.stop_reason}
        if result.plateau_concurrency is not None:
            entry["plateau_concurrency"] = result.plateau_concurrency
        entry["levels"] = levels
        results.append(entry)
    return {**_envelope(view, target, BENCHMARK_SCHEMA_ID), "results": results}
