"""The ai-deploy profile format: the document models, and the listing summary built
from them.

``ai-deploy.yaml`` is the Inference Deployment Profile marker, one directory per profile
beside its ``compose.yaml``, ``journal/``, ``licenses/``, and ``container-files/``. What a valid
marker is, the JSON Schema it declares says -- and only it (`control_plane.ai_deploy_schema`):
every marker is validated against that schema, its defaults filled in from the schema,
and only then read into the models here. The models carry the document's shape for the
code that reads it and no rules of their own; a rule belongs in the schema, where
profile authors and their editors see it too.

What code still refuses after the schema accepted a marker is what a schema cannot say:
a capability this control plane lacks yet (alternatives, OCI weights -- the format
defines them, the control plane catches up), and the checks that look
beyond the one document (the compose file agreeing with the marker, referenced files
existing), which live beside the code that reads those files.

The marker carries identity, attribution, hardware, weights, and the API; the compose
file carries the images and the topology. The field-by-field mapping from the marker to
the listing summary is documented on `deployment_profile_summary`.
"""

import functools
import json
import posixpath
from typing import Annotated, Any, Literal

import yaml
from pydantic import BaseModel, ConfigDict, Field, TypeAdapter

from control_plane.ai_deploy_schema import (
    load_profile_yaml,
    AiDeploySchemaError,
    BenchmarkReadAsShippedVersion,
    benchmark_document_as_read_here,
    benchmark_schema_of_a_later_release,
    is_agentic_benchmark_document,
    is_decision_benchmark_document,
    is_embedding_benchmark_document,
    is_ocr_benchmark_document,
    readable_profile_document,
    validate_agentic_benchmark_document,
    validate_benchmark_document,
    validate_decision_benchmark_document,
    validate_embedding_benchmark_document,
    validate_ocr_benchmark_document,
    with_schema_defaults,
)
from control_plane.deploy_profile_benchmarks import (
    DeployProfileAgenticBenchmark,
    DeployProfileBenchmark,
    DeployProfileDecisionBenchmark,
    DeployProfileEmbeddingBenchmark,
    DeployProfileOcrBenchmark,
    agentic_benchmark_summary,
    benchmark_summary,
    decision_benchmark_summary,
    decision_card_figures,
    decision_peak_figures,
    read_agentic_benchmark_files,
    read_decision_benchmark_files,
    shown_agentic_results_by_suite,
    ocr_benchmark_summary,
    ocr_card_figures,
    ocr_peak_figures,
    read_ocr_benchmark_files,
    embedding_benchmark_summary,
    embedding_peak_figures,
    read_embedding_benchmark_files,
    peak_rates,
    card_benchmark,
    read_benchmark_files,
)
from control_plane.catalog import (
    CatalogModelImage,
    DeployProfileError,
    catalog_model_image_from_reference,
)
from control_plane.model_weight_providers import (
    HuggingFaceModelWeightSource,
    ModelWeightSourceModel,
    OnpremAiModelWeightSource,
    model_weight_display,
    model_weights_cache_key_for,
)

#: The recognized ai-deploy marker filenames. Exactly one of these makes a directory a
#: profile.
AI_DEPLOY_MARKER_FILENAMES = ("ai-deploy.yaml", "ai-deploy.yml", "ai-deploy.json")
HUGGINGFACE_WEIGHTS_SOURCE = "huggingface"
ONPREM_AI_WEIGHTS_SOURCE = "onprem-ai"
OCI_WEIGHTS_SOURCE = "oci"
#: The weights role a compose volume binds the main model's download by.
MODEL_WEIGHTS_ROLE = "model"

#: The models read a document the schema already accepted, so they only restate its
#: shape. Not strict: JSON Schema counts 2.0 as the whole number 2, so a model reading
#: a count must accept it as 2 -- every other type the schema has already pinned.
_DOCUMENT = ConfigDict(extra="forbid", frozen=True)


class AiDeployProfileError(Exception):
    """An ai-deploy profile cannot be used; the message carries the complete reason."""


# --------------------------------------------------------------------------------------
# The marker, as read-only document models (the schema holds every rule)
# --------------------------------------------------------------------------------------


class AiDeployLicense(BaseModel):
    model_config = _DOCUMENT

    expression: str
    name: str
    url: str | None = None
    file: str | None = None


class AiDeployHuggingFaceWeights(BaseModel):
    """Weights downloaded from one Hugging Face repository at one pinned commit:
    ``files`` left out downloads every file, a list exactly those (none when empty)."""

    model_config = _DOCUMENT

    provider: Literal["huggingface"]
    repository: str
    revision: str
    files: list[str] | None = None


class AiDeployOciWeights(BaseModel):
    """Weights packaged as a digest-pinned OCI artifact (not acquirable yet)."""

    model_config = _DOCUMENT

    provider: Literal["oci"]
    reference: str


class AiDeployOnpremAiWeights(BaseModel):
    """Weights published in OnPrem AI model storage, downloaded from ``repository``:
    ``files`` left out downloads every file, a list exactly those (none when empty)."""

    model_config = _DOCUMENT

    provider: Literal["onprem-ai"]
    repository: str
    files: list[str] | None = None


AiDeployWeights = Annotated[
    AiDeployHuggingFaceWeights | AiDeployOnpremAiWeights | AiDeployOciWeights,
    Field(discriminator="provider"),
]


class AiDeployCapabilities(BaseModel):
    """What this deployment exposes -- not every theoretical capability upstream."""

    model_config = _DOCUMENT

    input: list[str]
    output: list[str]
    reasoning: bool
    tool_use: bool
    embedding: bool
    # The deployment answers typed decisions (a decision endpoint such as
    # ``POST /v1/decisions`` declared by one of its APIs).
    decisions: bool
    # The deployment is made to read documents: page images to their text. None in a
    # profile of a version before 1.2.0, which does not define it.
    ocr: bool | None = None
    max_context_length: int | None = None


class AiDeployModel(BaseModel):
    model_config = _DOCUMENT

    creator: str | None = None
    homepage: str | None = None
    released_at: str | None = None
    parameter_count: int | None = None
    active_parameter_count: int | None = None
    architecture: str | None = None
    mixture_of_experts: bool
    weights_disk_size_bytes: int | None = None
    license: AiDeployLicense | None = None
    format: str
    quantization: str
    capabilities: AiDeployCapabilities
    # The speculative decoding technique the profile runs with (``mtp``, ``dflash``,
    # ...): a catalog fact; the engine's own flags in the compose file enable it.
    speculative_decoding: str | None = None
    #: The weights by role, in the order the marker declares them.
    weights: dict[str, AiDeployWeights]


class AiDeployComputeDevice(BaseModel):
    """One accelerator requirement: an exact product, a count, and the allocation."""

    model_config = _DOCUMENT

    product: str
    count: int
    memory_bytes_per_device: int


def dotted_version_numbers(value: str) -> tuple[int, ...] | None:
    """The numbers of a dotted version ("595.71.05" is (595, 71, 5)), or None when
    the value is not one.

    Versions compare number by number, never as text: "12.0" is above "9.0", and
    "595.71.05" above "580.1".
    """
    parts = value.split(".")
    if not value or not all(part.isdigit() and part.isascii() for part in parts):
        return None
    return tuple(int(number) for number in parts)


def dotted_version_is_below(version: tuple[int, ...], minimum: tuple[int, ...]) -> bool:
    """Whether ``version`` is below ``minimum``; missing trailing numbers count as zero,
    so "12" and "12.0" are the same version."""
    width = max(len(version), len(minimum))
    return version + (0,) * (width - len(version)) < minimum + (0,) * (width - len(minimum))


class AiDeployNvidiaGpu(BaseModel):
    """What only NVIDIA GPUs have: the ``nvidia`` block of ``hardware.gpu``."""

    model_config = _DOCUMENT

    # The model needs one MIG slice of this profile (``1g.24gb``) instead of whole GPUs;
    # ``count`` then counts slices (it must be 1) and ``memory_bytes_per_device`` is
    # booked on the slice. A name the hardware catalog lists for ``product``.
    mig_profile: str | None = None


class AiDeployGpu(AiDeployComputeDevice):
    """A GPU requirement: the exact product first, and the optional minimums the deploy
    checks on top of it. A GPU or inference node that misses one still deploys, with a
    warning: the product is the qualification, the attributes are advice."""

    min_driver_version: str | None = None
    min_cuda_version: str | None = None
    nvidia: AiDeployNvidiaGpu | None = None

    @property
    def mig_profile(self) -> str | None:
        """The MIG profile the model needs, or None for whole GPUs."""
        return self.nvidia.mig_profile if self.nvidia is not None else None


class AiDeployCpu(BaseModel):
    model_config = _DOCUMENT

    product: str | None = None
    architecture: str | None = None
    minimum_cores: int | None = None
    instruction_sets: list[str] | None = None


class AiDeployMemory(BaseModel):
    """Host memory beside discrete devices, or unified memory -- never both."""

    model_config = _DOCUMENT

    host_bytes: int | None = None
    unified_bytes: int | None = None


class AiDeployHardware(BaseModel):
    model_config = _DOCUMENT

    gpu: AiDeployGpu | None = None
    tpu: AiDeployComputeDevice | None = None
    npu: AiDeployComputeDevice | None = None
    cpu: AiDeployCpu | None = None
    memory: AiDeployMemory | None = None


class AiDeployMeasuredGpuMemory(BaseModel):
    """How the engine used GPU memory at its peak, on each GPU, measured on a running
    replica of the profile as written while it was benchmarked. Information only:
    nothing reads these values to configure or place anything. The parts add up to the
    peak, which stays at or below the hardware booking
    (``hardware.gpu.memory_bytes_per_device``). A part the profile does not have is left
    out, never 0."""

    model_config = _DOCUMENT

    #: The model's weights loaded on the GPU (its share under tensor parallelism); a
    #: drafter whose layers sit in the main weights' files is counted here.
    model_weights: int | None = None
    #: Every speculative-decoding drafter together whose memory can be told apart: its
    #: weights, its own KV cache and buffers.
    drafters: int | None = None
    cuda_graphs: int | None = None
    #: The activation peak, the CUDA context, the communication buffers, and what the
    #: engine took beyond its booking under load.
    runtime_overhead: int | None = None
    #: The KV cache pool the engine allocated.
    kv_cache: int | None = None

    def parts(self) -> dict[str, int]:
        """The parts the profile states, by key, in the format's order."""
        return {
            key: value
            for key, value in self.model_dump(exclude_none=True).items()
            if isinstance(value, int)
        }

    def peak_bytes(self) -> int:
        """The measured peak: the sum of the stated parts."""
        return sum(self.parts().values())


class AiDeployRuntime(BaseModel):
    """How the inference node runs the profile: the inference server inside the
    containers, and the profile's Docker Compose file that runs them."""

    model_config = _DOCUMENT

    # The inference server inside the containers, such as ``vllm``: the catalog shows
    # it and the platform reads the server's log lines by it. The compose file starts
    # it, not the platform.
    engine: str
    # The compose file, relative to the profile directory.
    compose: str
    #: The engine booking: the GPU memory the engine is told to use on each GPU. Below
    #: the hardware booking (``hardware.gpu.memory_bytes_per_device``), because engines
    #: take more than they are told under load. None: the engine's option is the one the
    #: compose file writes.
    engine_memory_booking_bytes_per_device: int | None = None
    measured_gpu_memory_bytes_per_device: AiDeployMeasuredGpuMemory | None = None
    #: The tokens the replica's KV cache holds across all its GPUs, as the engine
    #: reported it; present exactly when ``measured_gpu_memory_bytes_per_device`` names
    #: ``kv_cache`` (the schema holds that).
    measured_kv_cache_tokens_per_replica: int | None = None


class AiDeploySmokeTestExpect(BaseModel):
    """What a passing smoke test response looks like. The response body is validated
    against the entry's own OpenAPI document; the status is what that cannot pin."""

    model_config = _DOCUMENT

    status: int


#: The media type a multipart file part is sent with when it names none.
DEFAULT_MULTIPART_FILE_CONTENT_TYPE = "application/octet-stream"


class AiDeploySmokeTestMultipartPart(BaseModel):
    """One part of a smoke test's multipart/form-data form: a text field (``value``)
    or a file of the profile (``file``), never both (the schema holds that).

    A file part's content is the profile file's bytes, read from the profile as the
    control plane stores it; its filename is the file's base name."""

    model_config = _DOCUMENT

    name: str
    value: str | None = None
    # Relative to the profile directory, such as ``smoke-test/hello.wav``.
    file: str | None = None
    # The file part's media type; None on a file part means
    # ``DEFAULT_MULTIPART_FILE_CONTENT_TYPE``, and a text field has none.
    content_type: str | None = None


class AiDeploySmokeTestRequest(BaseModel):
    """The request the smoke test sends: headers and exactly one of a JSON object
    ``body`` or a ``multipart`` form (the schema holds that). The endpoint and the
    model name are not stated here: the request targets one of the entry's declared
    endpoints, and the model name is injected into a JSON body."""

    model_config = _DOCUMENT

    headers: dict[str, str]
    body: dict[str, Any] | None = None
    multipart: list[AiDeploySmokeTestMultipartPart] | None = None


class AiDeploySmokeTest(BaseModel):
    """The profile's own verification request, run through the API gateway; without
    it, an OpenAI or Anthropic surface gets the default one-token completion."""

    model_config = _DOCUMENT

    request: AiDeploySmokeTestRequest
    expect: AiDeploySmokeTestExpect


class AiDeployGatewayUpstream(BaseModel):
    """A port of one of the compose file's services that the API gateway connects to
    (the service listens; the gateway connects): the ``container`` and ``port`` of one
    API or engine event of the marker, as the rest of the control plane consumes them.
    The port must be in that service's ``expose``; every exposed port no marker entry
    names is reachable only by the model's own services."""

    model_config = _DOCUMENT

    # The service's name in the compose file (``services:``): one container of the
    # replica.
    container: str
    port: int


class AiDeployModelRoutedApi(BaseModel):
    """The OpenAI-compatible API or the Anthropic Messages API: clients call the API
    gateway's ``/v1/...`` paths and name the model by the body's ``model`` field."""

    model_config = _DOCUMENT

    # The compose service that answers this API, and the port inside it (one the
    # service lists in ``expose``) that the API gateway connects to.
    container: str
    port: int
    openapi: str | None = None
    # Left out: the API's standard endpoints.
    endpoints: list[str] | None = None
    smoke_test: AiDeploySmokeTest | None = None

    def gateway_upstream(self) -> AiDeployGatewayUpstream:
        """The container and port the API gateway connects to, as one value."""
        return AiDeployGatewayUpstream(container=self.container, port=self.port)


class AiDeployPassthroughApi(BaseModel):
    """One HTTP API the API gateway forwards as it is, routed by its path."""

    model_config = _DOCUMENT

    # The path prefix clients call on the API gateway (whole path segments;
    # '{routing_model_id}' is the name the model is deployed under). The API gateway
    # removes it and puts ``upstream_path_prefix`` in its place.
    path_prefix: str
    upstream_path_prefix: str | None = None
    # The compose service that answers this API, and the port inside it (one the
    # service lists in ``expose``) that the API gateway connects to.
    container: str
    port: int
    openapi: str | None = None
    # Relative to ``path_prefix``, as the client sends them after it.
    endpoints: list[str] | None = None
    smoke_test: AiDeploySmokeTest | None = None

    def gateway_upstream(self) -> AiDeployGatewayUpstream:
        """The container and port the API gateway connects to, as one value."""
        return AiDeployGatewayUpstream(container=self.container, port=self.port)


#: The kind of one API a profile declares: the key it is written under in ``api``.
AiDeployApiKind = Literal["openai", "anthropic", "passthrough"]


class AiDeployApiEntry(BaseModel):
    """One API of a profile with its kind and where it is written in the marker."""

    model_config = _DOCUMENT

    kind: AiDeployApiKind
    # Where the API is written: ``api.openai``, ``api.passthrough[0]``.
    location: str
    api: AiDeployModelRoutedApi | AiDeployPassthroughApi


class AiDeployApis(BaseModel):
    """The APIs the deployed model answers through the API gateway."""

    model_config = _DOCUMENT

    # The name clients send to reach this model: the ``model`` value of an OpenAI or
    # Anthropic request, and the '{routing_model_id}' in a passthrough path_prefix.
    routing_model_id: str
    openai: AiDeployModelRoutedApi | None = None
    anthropic: AiDeployModelRoutedApi | None = None
    passthrough: list[AiDeployPassthroughApi] | None = None

    def passthrough_apis(self) -> list[AiDeployPassthroughApi]:
        """The passthrough APIs in declaration order; empty when the profile has none."""
        return list(self.passthrough or [])

    def entries(self) -> list[AiDeployApiEntry]:
        """Every declared API with its kind, in the fixed order: openai, anthropic,
        then each passthrough API in declaration order. The first is the main API."""
        entries: list[AiDeployApiEntry] = []
        if self.openai is not None:
            entries.append(AiDeployApiEntry(kind="openai", location="api.openai", api=self.openai))
        if self.anthropic is not None:
            entries.append(
                AiDeployApiEntry(kind="anthropic", location="api.anthropic", api=self.anthropic)
            )
        entries.extend(
            AiDeployApiEntry(
                kind="passthrough", location=f"api.passthrough[{index}]", api=passthrough
            )
            for index, passthrough in enumerate(self.passthrough_apis())
        )
        return entries


class AiDeployEngineEvent(BaseModel):
    """One event stream the platform reads from the engine; clients never reach it."""

    model_config = _DOCUMENT

    kind: Literal["kv-cache-events"]
    # The compose service that publishes the events, and the port inside it (one the
    # service lists in ``expose``) that the platform reads the event stream from.
    container: str
    port: int

    def gateway_upstream(self) -> AiDeployGatewayUpstream:
        """The container and port the platform reads the event stream from, as one value."""
        return AiDeployGatewayUpstream(container=self.container, port=self.port)


class AiDeployDisplay(BaseModel):
    """How the catalog shows a profile: text and pictures for people, and values the
    catalog view filters by. Deployment never acts on them."""

    model_config = _DOCUMENT

    name: str
    #: One short line under the name, where the author highlights what sets this
    #: profile apart ("1M context", "NVFP4 · MTP").
    subtitle: str | None = None
    #: The logo the card shows: a file of the profile, relative to its directory (by
    #: convention ``assets/logo.svg``); served by ``control_plane.deploy_profile_logos``.
    logo: str | None = None
    short_description: str
    #: How far the profile is tested, not how mature the model is. None when the profile
    #: names a maturity this control plane does not know (one a later release added, or a
    #: misspelt one): the label gates nothing, so the profile is read without it.
    maturity: Literal["experimental", "validated", "stable", "deprecated", "unsupported"] | None = None
    #: Who wrote this deploy profile; not the model's creator (``model.creator``).
    author: str


class AiDeployProfileDocument(BaseModel):
    """One ai-deploy marker, after the schema accepted it and filled its defaults."""

    model_config = _DOCUMENT

    schema_reference: str = Field(alias="$schema")
    display: AiDeployDisplay
    model: AiDeployModel
    hardware: AiDeployHardware
    runtime: AiDeployRuntime
    # Filled with its schema default (no events) when the profile leaves it out.
    engine_events: list[AiDeployEngineEvent]
    api: AiDeployApis
    #: Defined by the format; refused by `parse_ai_deploy_profile` until the control
    #: plane can list them.
    alternatives: dict[str, Any] | None = None


_PROFILE_ADAPTER: TypeAdapter[AiDeployProfileDocument] = TypeAdapter(AiDeployProfileDocument)


def _without_nulls(value: Any) -> Any:
    """An explicit null means "not set", exactly like a left-out field; dropping the
    nulls lets the models see one spelling of "not set"."""
    if isinstance(value, dict):
        return {key: _without_nulls(item) for key, item in value.items() if item is not None}
    if isinstance(value, list):
        return [_without_nulls(item) for item in value]
    return value


def parse_ai_deploy_profile(marker: Any) -> AiDeployProfileDocument:
    """Validate one marker against its schema and read it; raises `AiDeployProfileError`.

    A field the schema does not define is left out, never refused: it may be a field of a
    newer minor version of the format (the deploy profile checker names each one). The
    schema decides what is valid of the rest, naming every violation. The models then read
    the accepted document with its defaults; a refusal from them means the models and
    the schema disagree, which is a defect, so it propagates as itself instead of
    wearing the profile author's blame. What the format defines but this control plane
    cannot use yet is refused last, with the reason.
    """
    try:
        readable, version = readable_profile_document(marker)
    except AiDeploySchemaError as error:
        raise AiDeployProfileError(str(error)) from error
    document = _PROFILE_ADAPTER.validate_python(
        _without_nulls(with_schema_defaults(readable, version.validated_schema_id))
    )
    if document.alternatives:
        raise AiDeployProfileError(
            "the profile declares alternatives, which this control plane cannot list "
            "yet: split each alternative into a sibling profile directory (its own "
            "marker and compose file) for now"
        )
    return document


# --------------------------------------------------------------------------------------
# What the runtime and the weights contribute
# --------------------------------------------------------------------------------------


def weights_sources(document: AiDeployProfileDocument) -> list[ModelWeightSourceModel]:
    """The model weight sources a profile's weights become, in declaration order.

    Hugging Face and OnPrem AI weights map one-to-one onto the sources the download
    pipeline acquires. Raises ``AiDeployProfileError`` with the first reason of
    ``weights_problems`` for a profile whose weights cannot all be downloaded; the
    deploy profile checker reports every reason (``model.weights-downloadable``).
    """
    return list(weights_sources_by_role(document).values())


def weights_problems(document: AiDeployProfileDocument) -> list[str]:
    """Why a profile's weights cannot all be downloaded, one complete reason each; empty
    when every weights entry becomes an identifiable model weight source.

    OCI weights are defined by the format, but this control plane cannot acquire them
    yet, and a profile that looks downloadable but is not is the worse outcome. A source
    whose model weights cache key cannot be derived has no directory on an inference node.
    """
    problems: list[str] = []
    for role, weight in document.model.weights.items():
        if isinstance(weight, AiDeployOciWeights):
            problems.append(
                f"the {role!r} weights use provider 'oci' ({weight.reference}), which "
                "this control plane cannot acquire yet: only Hugging Face and OnPrem AI "
                "weights are downloadable today"
            )
            continue
        try:
            model_weights_cache_key_for(_weights_source(weight))
        except ValueError as error:
            problems.append(f"the {role!r} weights cannot be identified: {error}")
    return problems


def _weights_source(
    weight: AiDeployHuggingFaceWeights | AiDeployOnpremAiWeights,
) -> ModelWeightSourceModel:
    if isinstance(weight, AiDeployOnpremAiWeights):
        return OnpremAiModelWeightSource(
            repository=weight.repository,
            files=None if weight.files is None else list(weight.files),
        )
    return HuggingFaceModelWeightSource(
        repository=weight.repository,
        revision=weight.revision,
        files=None if weight.files is None else list(weight.files),
    )


def weights_sources_by_role(
    document: AiDeployProfileDocument,
) -> dict[str, ModelWeightSourceModel]:
    """`weights_sources`, keyed by the role a compose volume binds each download by."""
    problems = weights_problems(document)
    if problems:
        raise AiDeployProfileError(problems[0])
    return {
        role: _weights_source(weight)  # type: ignore[arg-type]
        for role, weight in document.model.weights.items()
    }


def compose_file_images(
    compose_document: dict[str, Any], context: str
) -> tuple[list[CatalogModelImage], list[str]]:
    """Every image a compose file's services declare, and why any other cannot be
    used: a reference that is not an image, or one reference pinned to two digests.

    The same image referenced by several services is one image. The reasons are the
    deploy profile checker's to report (``compose.images-pinned``); a deploy refuses
    on them, because the node cannot pull such an image.
    """
    services = compose_document.get("services")
    if not isinstance(services, dict) or not services:
        raise AiDeployProfileError(
            f"{context} has no services mapping, so it describes nothing to run"
        )
    images_by_id: dict[str, CatalogModelImage] = {}
    image_errors: list[str] = []
    for service_name in sorted(services):
        service = services[service_name]
        if not isinstance(service, dict):
            raise AiDeployProfileError(
                f"{context} service {service_name!r} is not a mapping"
            )
        image = service.get("image")
        if image is None:
            continue
        try:
            model_image = catalog_model_image_from_reference(
                str(image), f"{context} services.{service_name}.image"
            )
        except DeployProfileError as error:
            # The reference parser's own refusal, naming the image and where
            # it is declared; a defect in this loop propagates as itself.
            image_errors.append(str(error))
            continue
        existing = images_by_id.get(model_image.model_image_id)
        if existing is not None and existing.expected_digest != model_image.expected_digest:
            image_errors.append(
                f"{context} services.{service_name}.image declares "
                f"{model_image.image_reference!r} with digest "
                f"{model_image.expected_digest}, but another service pins it to "
                f"{existing.expected_digest}; one image reference has one digest"
            )
            continue
        images_by_id.setdefault(model_image.model_image_id, model_image)
    return (
        [images_by_id[image_id] for image_id in sorted(images_by_id)],
        image_errors,
    )


def parse_compose_file(data: bytes, context: str) -> dict[str, Any]:
    """One compose file's document; refuses anything that is not a YAML object."""
    try:
        parsed = load_profile_yaml(data)
    except yaml.YAMLError as error:
        raise AiDeployProfileError(
            f"{context} is not valid YAML ({type(error).__name__}): {error}"
        ) from error
    if not isinstance(parsed, dict):
        raise AiDeployProfileError(
            f"{context} must be a YAML object, found {type(parsed).__name__}"
        )
    return parsed


def compose_file_path(document: AiDeployProfileDocument) -> str:
    """The compose file's path relative to the profile directory (the schema holds
    it to a plain 'compose[.<name>].yaml' file name)."""
    return document.runtime.compose


#: The endpoints that answer typed decisions: a question about some input, answered
#: with a probability for every answer. One per decision API the platform knows; a
#: profile with ``model.capabilities.decisions`` declares one of them, and one of them
#: declared needs the capability.
DECISION_ENDPOINTS = ("POST /v1/decisions",)


def declared_decision_endpoints(document: AiDeployProfileDocument) -> list[str]:
    """The decision endpoints the profile's APIs declare, in the fixed API order."""
    return [
        endpoint
        for entry in document.api.entries()
        for endpoint in entry.api.endpoints or []
        if " ".join(endpoint.split()) in DECISION_ENDPOINTS
    ]


#: What a deployment offers: the kinds of input and output it handles (vision, audio,
#: image generation, ...) and the tasks it serves (tools, OCR, embeddings, decisions,
#: ...). The Models page filters by it and the playground picks its panel by it. Every value comes from what the profile declares
#: (``profile_capabilities``), never from its name or its description.
Capability = Literal[
    "tools",
    "vision",
    "audio",
    "transcription",
    "audio-gen",
    "image-gen",
    "video-gen",
    "ocr",
    "embeddings",
    "reranking",
    "decisions",
]

#: The standard endpoints that name a capability when an API declares one of them.
TRANSCRIPTION_ENDPOINTS = ("POST /v1/audio/transcriptions",)
IMAGE_GENERATION_ENDPOINTS = ("POST /v1/images/generations",)
RERANK_ENDPOINTS = ("POST /v1/rerank",)


def _declares_endpoint(document: AiDeployProfileDocument, endpoints: tuple[str, ...]) -> bool:
    """Whether one of the profile's APIs declares one of ``endpoints``."""
    return any(
        " ".join(endpoint.split()) in endpoints
        for entry in document.api.entries()
        for endpoint in entry.api.endpoints or []
    )


def profile_input_modalities(document: AiDeployProfileDocument) -> list[str]:
    """What the deployment takes in: ``model.capabilities.input``, and ``audio`` when an
    API declares a transcription endpoint."""
    declared = list(document.model.capabilities.input)
    takes_audio = _declares_endpoint(document, TRANSCRIPTION_ENDPOINTS)
    return [*declared, "audio"] if takes_audio and "audio" not in declared else declared


def profile_output_modalities(document: AiDeployProfileDocument) -> list[str]:
    """What the deployment puts out: ``model.capabilities.output``, and ``image`` when an
    API declares an image generation endpoint."""
    declared = list(document.model.capabilities.output)
    makes_images = _declares_endpoint(document, IMAGE_GENERATION_ENDPOINTS)
    return [*declared, "image"] if makes_images and "image" not in declared else declared


def profile_capabilities(document: AiDeployProfileDocument) -> list[Capability]:
    """The profile's capabilities, in the order of ``Capability``, from what it declares.

    ``tools``          ``model.capabilities.tool_use``
    ``vision``         ``model.capabilities.input`` names ``image`` or ``video``
    ``audio``          ``model.capabilities.input`` names ``audio``, or an API declares
                       a transcription endpoint (it takes audio)
    ``transcription``  an API declares ``POST /v1/audio/transcriptions``
    ``audio-gen``      ``model.capabilities.output`` names ``audio``
    ``image-gen``      ``model.capabilities.output`` names ``image``, or an API declares
                       ``POST /v1/images/generations``
    ``video-gen``      ``model.capabilities.output`` names ``video``
    ``ocr``            ``model.capabilities.ocr``
    ``embeddings``     ``model.capabilities.embedding``, and no rerank endpoint
    ``reranking``      an API declares ``POST /v1/rerank``
    ``decisions``      ``model.capabilities.decisions``
    """
    capabilities = document.model.capabilities
    inputs = set(profile_input_modalities(document))
    outputs = set(profile_output_modalities(document))
    transcription = _declares_endpoint(document, TRANSCRIPTION_ENDPOINTS)
    reranking = _declares_endpoint(document, RERANK_ENDPOINTS)
    held: dict[Capability, bool] = {
        "tools": capabilities.tool_use,
        "vision": bool(inputs & {"image", "video"}),
        "audio": "audio" in inputs,
        "transcription": transcription,
        "audio-gen": "audio" in outputs,
        "image-gen": "image" in outputs,
        "video-gen": "video" in outputs,
        "ocr": bool(capabilities.ocr),
        "embeddings": capabilities.embedding and not reranking,
        "reranking": reranking,
        "decisions": bool(capabilities.decisions),
    }
    return [capability for capability, has in held.items() if has]


def decision_capability_mismatch(document: AiDeployProfileDocument) -> str | None:
    """Why the decisions capability and the declared endpoints disagree, or None."""
    capable = bool(document.model.capabilities.decisions)
    endpoints = declared_decision_endpoints(document)
    if capable and not endpoints:
        return (
            "model.capabilities.decisions is true, but no API declares a decision "
            f"endpoint ({', '.join(DECISION_ENDPOINTS)})"
        )
    if endpoints and not capable:
        return (
            f"an API declares the decision endpoint {endpoints[0]!r}, but "
            "model.capabilities.decisions is not true"
        )
    return None


#: The APIs the API gateway routes by the request's ``model`` field, each to one port
#: of the model; a ``passthrough`` API is routed by its path instead.
MODEL_ROUTED_API_FAMILIES = ("openai", "anthropic")
#: The one variable a passthrough path_prefix may name: the model's routing model id.
ROUTING_MODEL_ID_VARIABLE = "{routing_model_id}"
#: The API gateway's own first path segments: a passthrough path_prefix under them is
#: never routed to a model.
GATEWAY_RESERVED_PATH_SEGMENTS = ("v1", "_debug", "healthz")


def gateway_link_problems(document: "AiDeployProfileDocument", exposed: dict[str, set[int]]) -> list[str]:
    """What is wrong between the marker's gateway upstreams and the compose file
    (``exposed``: each service's ``expose`` ports): an upstream naming a service the
    compose file does not have or a port it does not expose, one port used both for
    requests and for events, and passthrough path prefixes that overlap or sit under
    the gateway's own paths."""
    problems: list[str] = []
    use_of_port: dict[tuple[str, int], str] = {}

    def resolve(upstream: AiDeployGatewayUpstream, where: str, use: str) -> None:
        if upstream.container not in exposed:
            known = ", ".join(sorted(exposed)) or "none"
            problems.append(
                f"{where} names the container {upstream.container!r}, which the compose "
                f"file does not declare (its services: {known})"
            )
            return
        if upstream.port not in exposed[upstream.container]:
            problems.append(
                f"{where} names port {upstream.port} of {upstream.container!r}, which that "
                "service does not list in 'expose'"
            )
            return
        other = use_of_port.setdefault((upstream.container, upstream.port), use)
        if other != use:
            problems.append(
                f"{where} names port {upstream.port} of {upstream.container!r}, which "
                f"another entry uses for {other}; one port carries either client requests "
                "or engine events"
            )

    for entry in document.api.entries():
        resolve(entry.api.gateway_upstream(), entry.location, "client requests")
    for index, event in enumerate(document.engine_events):
        resolve(event.gateway_upstream(), f"engine_events[{index}] ({event.kind})", "engine events")
    problems.extend(passthrough_path_problems(document))
    return problems


def _path_segments(path: str) -> list[str]:
    return [segment for segment in path.split("/") if segment]


def passthrough_path_problems(document: "AiDeployProfileDocument") -> list[str]:
    """Passthrough path prefixes that overlap within the profile (one is the other or a
    prefix of it by whole segments) or start with one of the API gateway's own
    segments."""
    problems: list[str] = []
    paths = [
        (f"api.passthrough[{index}]", passthrough.path_prefix)
        for index, passthrough in enumerate(document.api.passthrough_apis())
    ]
    for where, path in paths:
        segments = _path_segments(path)
        if segments and segments[0] in GATEWAY_RESERVED_PATH_SEGMENTS:
            problems.append(
                f"{where} path_prefix {path!r} starts with '/{segments[0]}', a path the "
                "API gateway answers itself; requests there never reach the model"
            )
    for position, (where, path) in enumerate(paths):
        for other_where, other in paths[position + 1 :]:
            first, second = _path_segments(path), _path_segments(other)
            shorter, longer = sorted((first, second), key=len)
            if longer[: len(shorter)] == shorter:
                problems.append(
                    f"{where} path_prefix {path!r} and {other_where} path_prefix {other!r} "
                    "overlap; each URL has one owner, so give each API its own path_prefix"
                )
    return problems


def render_path_prefix(path_prefix: str, routing_model_id: str) -> str:
    """A passthrough path_prefix with its variable filled in: the path the API gateway
    routes."""
    return path_prefix.replace(ROUTING_MODEL_ID_VARIABLE, routing_model_id)


def passthrough_gateway_path(path_prefix: str, routing_model_id: str, endpoint_path: str) -> str:
    """The full API gateway path of one passthrough endpoint: the rendered path_prefix,
    then the endpoint path, which is relative to it. ``/{routing_model_id}/ocr`` with
    ``/parse`` is ``/<id>/ocr/parse``. The join leaves no double slash: a path_prefix
    ``/`` adds nothing, and an endpoint ``/`` is the path_prefix itself."""
    prefix = render_path_prefix(path_prefix, routing_model_id).rstrip("/")
    endpoint = "/" + endpoint_path.lstrip("/")
    if endpoint == "/":
        return prefix or "/"
    return prefix + endpoint


def local_openapi_paths(document: AiDeployProfileDocument) -> list[str]:
    """The profile-relative paths of every OpenAPI document referenced locally: every
    reference that is not an http(s) URL (the schema holds those under ``api/``)."""
    return [
        entry.api.openapi
        for entry in document.api.entries()
        if entry.api.openapi is not None
        and not entry.api.openapi.startswith(("https://", "http://"))
    ]


class AiDeploySmokeTestFileReference(BaseModel):
    """One profile file a smoke test's multipart form sends, and where it is named."""

    model_config = _DOCUMENT

    # The profile-relative path, as ``multipart[].file`` writes it.
    path: str
    # Where it is written: ``api.passthrough[0].smoke_test.request.multipart[1].file``.
    location: str


def smoke_test_file_references(
    document: AiDeployProfileDocument,
) -> list[AiDeploySmokeTestFileReference]:
    """Every profile file a smoke test's multipart form sends, in declaration order.

    These files belong to the profile as the control plane stores it: the smoke test
    reads them from there and sends them through the API gateway; they are never
    shipped to the inference node with the model."""
    references: list[AiDeploySmokeTestFileReference] = []
    for entry in document.api.entries():
        smoke_test = entry.api.smoke_test
        if smoke_test is None:
            continue
        for index, part in enumerate(smoke_test.request.multipart or []):
            if part.file is not None:
                references.append(
                    AiDeploySmokeTestFileReference(
                        path=part.file,
                        location=(
                            f"{entry.location}.smoke_test.request.multipart[{index}].file"
                        ),
                    )
                )
    return references


# --------------------------------------------------------------------------------------
# The listing summary
# --------------------------------------------------------------------------------------


def _multipart_part_summary(
    part: AiDeploySmokeTestMultipartPart, profile_file_sizes: dict[str, int]
) -> dict[str, Any]:
    """One multipart part as the summary gives it: a text field's value, or a file
    part's path, filename, media type and size -- never the file's bytes. A file the
    profile does not hold has no size (None); that the file is missing is the deploy
    profile checker's finding (``marker.smoke-test-files``), not a reason to refuse
    the profile."""
    if part.file is None:
        return {
            "name": part.name,
            "value": part.value,
            "file": None,
            "filename": None,
            "content_type": None,
            "size_bytes": None,
        }
    size_bytes = profile_file_sizes.get(part.file)
    return {
        "name": part.name,
        "value": None,
        "file": part.file,
        "filename": posixpath.basename(part.file),
        "content_type": part.content_type or DEFAULT_MULTIPART_FILE_CONTENT_TYPE,
        "size_bytes": size_bytes,
    }


def passthrough_endpoints(document: AiDeployProfileDocument) -> list[dict[str, str]]:
    """Every endpoint the profile's passthrough APIs declare, in order: its method and
    its full API gateway path (the rendered ``path_prefix``, then the endpoint). The
    playground sends its requests to these paths."""
    endpoints: list[dict[str, str]] = []
    for passthrough in document.api.passthrough_apis():
        for endpoint in passthrough.endpoints or []:
            # The schema holds each endpoint to "<METHOD> <path>".
            method, endpoint_path = endpoint.split(None, 1)
            endpoints.append(
                {
                    "method": method,
                    "path": passthrough_gateway_path(
                        passthrough.path_prefix, document.api.routing_model_id, endpoint_path.strip()
                    ),
                }
            )
    return endpoints


def passthrough_smoke_test(
    document: AiDeployProfileDocument, profile_file_sizes: dict[str, int] | None = None
) -> dict[str, Any] | None:
    """The request the platform's smoke test sends to the first passthrough API, or
    None when there is none to give.

    The smoke test names no endpoint of its own: it targets the API's one declared
    endpoint, so an API without a smoke test, or with no or several endpoints, has
    none. The path is the full API gateway path (the rendered ``path_prefix``, then the
    endpoint), so a client sends it after the API gateway's base URL as it is.

    The request carries exactly one of ``body`` (a JSON object) and ``multipart`` (the
    form's parts in order); the other is None. A file part names its profile file, its
    filename (the base name), its media type and its size from ``profile_file_sizes``
    (sizes by profile-relative path); raises `AiDeployProfileError` when the file is not
    among them.
    """
    passthrough = next(iter(document.api.passthrough_apis()), None)
    if passthrough is None or passthrough.smoke_test is None:
        return None
    endpoints = passthrough.endpoints or []
    if len(endpoints) != 1:
        return None
    # The schema holds each endpoint to "<METHOD> <path>".
    method, endpoint_path = endpoints[0].split(None, 1)
    request = passthrough.smoke_test.request
    return {
        "method": method,
        "path": passthrough_gateway_path(
            passthrough.path_prefix, document.api.routing_model_id, endpoint_path.strip()
        ),
        "headers": dict(request.headers),
        "body": dict(request.body) if request.body is not None else None,
        "multipart": (
            [
                _multipart_part_summary(part, profile_file_sizes or {})
                for part in request.multipart
            ]
            if request.multipart is not None
            else None
        ),
        "expected_status": passthrough.smoke_test.expect.status,
    }


class _BenchmarkDocument(BaseModel):
    """A benchmark file's YAML document as this control plane reads it, parsed once: the
    document (``benchmark_document_as_read_here``) and how it was read, or why it is not
    YAML."""

    model_config = ConfigDict(frozen=True)

    document: Any = None
    read_as: BenchmarkReadAsShippedVersion | None = None
    yaml_error: str | None = None


#: How many distinct benchmark files the parse caches below keep. A catalog revision of
#: the official catalog holds about 80; drafts and a second catalog fit as well.
_BENCHMARK_FILE_CACHE_SIZE = 512


@functools.lru_cache(maxsize=_BENCHMARK_FILE_CACHE_SIZE)
def _benchmark_document(data: bytes) -> _BenchmarkDocument:
    """A benchmark file's document, parsed once per content: every reader of a file (its
    kind, its version, each kind's reader, the summary and every check rule) shares one
    parse. A file of a newer minor version of a kind it ships comes back as the newest
    version it ships, without the fields that version does not define. A file that is
    not YAML comes back with the parser's reason, the same for every caller."""
    try:
        loaded = load_profile_yaml(data)
    except yaml.YAMLError as error:
        return _BenchmarkDocument(yaml_error=str(error))
    document, read_as = benchmark_document_as_read_here(loaded)
    return _BenchmarkDocument(document=document, read_as=read_as)


def _readable_benchmark_document(path: str, data: bytes) -> Any:
    """The document of a benchmark file a kind's reader validates. Raises
    ``AiDeploySchemaError`` for a file that is not YAML."""
    parsed = _benchmark_document(data)
    if parsed.yaml_error is not None:
        raise AiDeploySchemaError(f"{path} is not valid YAML: {parsed.yaml_error}")
    return parsed.document


def benchmark_file_read_as_shipped_version(data: bytes) -> BenchmarkReadAsShippedVersion | None:
    """How a benchmark file of a newer minor version was read here: with which version,
    and without which fields. None for a file read as written, and for one that is not
    read at all (not YAML, broken, or of a later release this control plane cannot read
    with a version it ships)."""
    return _benchmark_document(data).read_as


_AnyBenchmark = (
    DeployProfileBenchmark
    | DeployProfileEmbeddingBenchmark
    | DeployProfileOcrBenchmark
    | DeployProfileDecisionBenchmark
    | DeployProfileAgenticBenchmark
)


class _ValidatedBenchmark(BaseModel):
    """One benchmark file validated as one kind, once per path and content: the model, or
    the complete reason it does not read."""

    model_config = ConfigDict(frozen=True)

    benchmark: _AnyBenchmark | None = None
    refusal: str | None = None


_BenchmarkKind = Literal["performance", "embedding", "ocr", "decision", "agentic"]


@functools.lru_cache(maxsize=_BENCHMARK_FILE_CACHE_SIZE)
def _validated_benchmark(kind: _BenchmarkKind, path: str, data: bytes) -> _ValidatedBenchmark:
    """A benchmark file validated against its kind's schema and read into its model,
    once per kind, path and content; a refusal is kept the same way, so a broken file
    costs one validation, not one per caller."""
    try:
        document = _readable_benchmark_document(path, data)
        validate, model = _BENCHMARK_VALIDATION[kind]
        try:
            validate(document, what=path)
        except AiDeploySchemaError as error:
            raise AiDeploySchemaError(f"{path}: {error}") from error
        return _ValidatedBenchmark(benchmark=model.model_validate(document))
    except AiDeploySchemaError as error:
        return _ValidatedBenchmark(refusal=str(error))


_BENCHMARK_VALIDATION: dict[_BenchmarkKind, tuple[Any, type[_AnyBenchmark]]] = {
    "performance": (validate_benchmark_document, DeployProfileBenchmark),
    "embedding": (validate_embedding_benchmark_document, DeployProfileEmbeddingBenchmark),
    "ocr": (validate_ocr_benchmark_document, DeployProfileOcrBenchmark),
    "decision": (validate_decision_benchmark_document, DeployProfileDecisionBenchmark),
    "agentic": (validate_agentic_benchmark_document, DeployProfileAgenticBenchmark),
}


def _parsed_benchmark(kind: _BenchmarkKind, path: str, data: bytes) -> Any:
    validated = _validated_benchmark(kind, path, data)
    if validated.refusal is not None:
        raise AiDeploySchemaError(validated.refusal)
    return validated.benchmark


def parse_benchmark_file(path: str, data: bytes) -> DeployProfileBenchmark:
    """One of the profile's benchmark files (``benchmarks/*.yaml``), validated against
    its schema. Raises ``AiDeploySchemaError`` with every violation."""
    return _parsed_benchmark("performance", path, data)


def benchmark_file_schema_of_a_later_release(data: bytes) -> str | None:
    """The benchmark file schema a file names, when a later release added it and this
    control plane ships no reader for it (``benchmark_schema_of_a_later_release``). None
    for a file this control plane reads, and for one that is not YAML or names no
    benchmark file schema: its reader reports why it does not read."""
    parsed = _benchmark_document(data)
    if parsed.yaml_error is not None:
        return None
    return benchmark_schema_of_a_later_release(parsed.document)


def benchmark_file_names_embedding_schema(data: bytes) -> bool:
    """Whether a benchmark file names an embeddings benchmark schema. A file that is not
    YAML names none; its reader reports why it does not read."""
    return is_embedding_benchmark_document(_benchmark_document(data).document)


def parse_embedding_benchmark_file(path: str, data: bytes) -> DeployProfileEmbeddingBenchmark:
    """One of the profile's embeddings benchmark files, validated against its schema.
    Raises ``AiDeploySchemaError`` with every violation."""
    return _parsed_benchmark("embedding", path, data)


def benchmark_file_names_ocr_schema(data: bytes) -> bool:
    """Whether a benchmark file names an OCR benchmark schema. A file that is not YAML
    names none; its reader reports why it does not read."""
    return is_ocr_benchmark_document(_benchmark_document(data).document)


def parse_ocr_benchmark_file(path: str, data: bytes) -> DeployProfileOcrBenchmark:
    """One of the profile's OCR benchmark files, validated against its schema. Raises
    ``AiDeploySchemaError`` with every violation."""
    return _parsed_benchmark("ocr", path, data)


def benchmark_file_names_decision_schema(data: bytes) -> bool:
    """Whether a benchmark file names a decision benchmark schema. A file that is not YAML
    names none; its reader reports why it does not read."""
    return is_decision_benchmark_document(_benchmark_document(data).document)


def parse_decision_benchmark_file(path: str, data: bytes) -> DeployProfileDecisionBenchmark:
    """One of the profile's decision benchmark files, validated against its schema. Raises
    ``AiDeploySchemaError`` with every violation."""
    return _parsed_benchmark("decision", path, data)


def benchmark_file_names_agentic_schema(data: bytes) -> bool:
    """Whether a benchmark file names an agentic benchmark schema. A file that is not YAML
    names none; its reader reports why it does not read."""
    return is_agentic_benchmark_document(_benchmark_document(data).document)


def parse_agentic_benchmark_file(path: str, data: bytes) -> DeployProfileAgenticBenchmark:
    """One of the profile's agentic benchmark files, validated against its schema. Raises
    ``AiDeploySchemaError`` with every violation."""
    return _parsed_benchmark("agentic", path, data)


def deployment_profile_summary(
    deploy_profile_path: str,
    document: AiDeployProfileDocument,
    compose_document: dict[str, Any] | None,
    profile_file_sizes: dict[str, int] | None = None,
    shown_logo_path: str | None = None,
    profile_file_bytes: dict[str, bytes] | None = None,
) -> dict[str, Any]:
    """One ai-deploy profile's listing payload, in the shape the pages already render.

    ``profile_file_sizes`` are the profile's file sizes by profile-relative path: a
    multipart smoke test's file parts give their size from them. ``profile_file_bytes``
    are the profile's files by the same paths: its benchmark files are read from them. ``shown_logo_path`` is
    ``display.logo`` when its file can be shown (``deploy_profile_logos.logo_problem``
    finds nothing), else None: the caller holds the profile's bytes, the summary does not.

    The mapping, field by field:

    ================  ==========================================================
    Summary field     From the marker
    ================  ==========================================================
    ``display``       the marker's ``display`` block under its own keys:
                      ``name``, ``subtitle`` (or ``None``), ``logo`` (the
                      profile-relative path when the file can be shown, else
                      ``None``), ``short_description``, ``maturity`` and
                      ``author``
    ``tested_on``     every declared compute device's ``product``
    ``license``       ``model.license``'s ``expression``, ``name`` and ``url``,
                      or ``None`` when the profile states no license
    ``weight_format`` ``model.quantization``
    ``weights_disk_size_gib`` ``model.weights_disk_size_bytes`` in GiB
    ``gpu_count``    ``hardware.gpu.count`` when a GPU is declared, ``0``
                      when the profile declares none (never a fabricated 1)
    ``gpu_mig_profile`` ``hardware.gpu.nvidia.mig_profile``: the MIG slice the
                      model needs (``count`` then counts slices), ``None`` for
                      whole GPUs
    ``routing_model_id`` ``api.routing_model_id``
    ``gateway_path``  the first passthrough API's ``path_prefix`` with
                      ``{routing_model_id}`` filled in (the path the API gateway
                      routes), or ``None``
    ``passthrough_endpoints`` every endpoint the passthrough APIs declare, each
                      with its ``method`` and full API gateway ``path``
    ``passthrough_smoke_test`` the request the platform's smoke test sends to the
                      first passthrough API (the playground pre-fills it):
                      ``method`` of its one declared endpoint, ``path`` the full
                      API gateway path (the rendered ``path_prefix``, then the
                      endpoint), the request's ``headers``, its ``body`` or
                      its ``multipart`` parts (a file part with its path,
                      filename, media type and size, never its bytes), and
                      ``expected_status`` from ``expect.status``; ``None``
                      without a passthrough API, without a ``smoke_test``, or
                      without exactly one declared endpoint
    ``params_b``      ``model.parameter_count`` in billions
    ``active_params_b`` ``model.active_parameter_count`` in billions
    ``context_length`` ``model.capabilities.max_context_length``
    ``multimodal``    any input or output modality other than text
    ``image_input``   ``model.capabilities.input`` names ``image``: the model reads
                      page images, so an OCR benchmark can measure it
    ``image_output``  ``model.capabilities.output`` names ``image``: the model makes
                      images
    ``reasoning``     ``model.capabilities.reasoning``
    ``tool_use``      ``model.capabilities.tool_use``
    ``moe``           ``model.mixture_of_experts``
    ``embedding``     ``model.capabilities.embedding``
    ``decisions``     ``model.capabilities.decisions``
    ``input_modalities``, ``output_modalities``  what the deployment takes in and puts
                      out (``profile_input_modalities``, ``profile_output_modalities``)
    ``capabilities``  what the deployment offers, from what the profile
                      declares (``profile_capabilities``): the Models page's filter
    ``mtp``           ``model.speculative_decoding`` is ``mtp``
    ``speculative_decoding`` ``model.speculative_decoding``, the technique the
                         profile runs with (``mtp``, ``dflash``, ...), or ``None``
    ``benchmarks``    every benchmark file under ``benchmarks/`` that reads, newest
                      first, each with its ``path`` (``deploy_profile_benchmarks``)
    ``tps_decode``    the card's benchmark (the newest on the GPUs the profile is
                      qualified on): its ``peak_rates.single_user_decode``, the highest
                      tokens per second of one request alone over every workload;
                      ``None`` without one
    ``tps_prefill``   the card's benchmark: its ``peak_rates.single_user_prefill``;
                      ``None`` without one
    ``shown_benchmark_path`` the path of the card's benchmark file; ``None``
                      without one
    ``plateau_concurrency`` the card's benchmark: ``mixed-load``'s plateau
                      concurrency; ``None`` without one
    ``embedding_benchmarks`` every embeddings benchmark file that reads, newest
                      first, each with its ``path`` and ``peak_figures``
    ``shown_embedding_benchmark_path`` the embeddings benchmark the card shows (the
                      newest on the qualified GPUs); ``None`` without one
    ``embedding_query_latency_seconds`` the shown embeddings benchmark's
                      ``peak_figures.query_latency.seconds_p50``: how long one search
                      question waits alone; ``None`` without one
    ``embedding_indexing_inputs_per_second`` its
                      ``peak_figures.indexing_throughput.inputs_per_second``: the
                      document chunks one replica embeds per second; ``None`` without one
    ``ocr_benchmarks`` every OCR benchmark file that reads, newest first, each with
                      its ``path`` and ``peak_figures``
    ``shown_ocr_benchmark_path`` the OCR benchmark the card shows (the newest on the
                      qualified GPUs); ``None`` without one
    ``ocr_seconds_per_page`` the shown OCR benchmark's
                      ``peak_figures.single_page.seconds_p50``: how long one page waits
                      alone; ``None`` without one
    ``ocr_pages_per_minute`` its ``peak_figures.peak_throughput.pages_per_minute``:
                      the pages one replica reads per minute at its best; ``None``
                      without one
    ``ocr_accuracy_score`` its ``peak_figures.accuracy.score``: the olmOCR-Bench score
                      of its full pass (the mean of the checker's groups), from 0 to 1;
                      ``None`` without one
    ``decision_benchmarks`` every decision benchmark file that reads, newest first, each
                      with its ``path`` and ``peak_figures``
    ``shown_decision_benchmark_path`` the decision benchmark the card shows (the newest
                      on the qualified GPUs); ``None`` without one
    ``decision_seconds_per_decision`` the shown decision benchmark's
                      ``peak_figures.single_decision.seconds_p50``: how long one decision
                      waits alone; ``None`` without one
    ``decision_decisions_per_second`` its
                      ``peak_figures.peak_throughput.decisions_per_second``: the decisions
                      one replica answers per second at its best; ``None`` without one
    ``decision_accuracy_score`` its ``peak_figures.accuracy.score``: the share of the
                      cases its full pass answered with their gold answer, from 0 to 1;
                      ``None`` without one
    ``agentic_benchmarks`` every agentic benchmark file that reads, newest first,
                      each with its ``path`` and ``figures``: per benchmark the pass
                      rate and the pass rate of each task group, and the suite's
                      ``radar_axes``
    ``shown_agentic_results_by_suite`` the results the profile page shows for
                      each suite the profile has a file of: the newest result of each
                      benchmark (from the newest file on the qualified GPUs that holds
                      it), each with its ``benchmark`` id and file ``path``; empty
                      without one
    ``release_date``  ``model.released_at``
    ``runtime``       ``runtime.engine``
    ``sources``       the weights as model weight sources, by provider and id
    ``images``,       every image the compose file's services declare
    ``image_errors``
    ================  ==========================================================
    """
    if compose_document is None:
        images: list[CatalogModelImage] = []
        image_errors: list[str] = []
    else:
        images, image_errors = compose_file_images(
            compose_document, f"Deploy profile {deploy_profile_path!r} compose file"
        )
    # The weights a node can download; a weights entry it cannot is the checker's
    # finding (``model.weights-downloadable``) and is left out of the card.
    source_summaries = (
        [
            {
                "provider": source.provider,
                "model_weights_cache_key": model_weights_cache_key_for(source),
                "display": model_weight_display(source).model_dump(mode="json"),
            }
            for source in weights_sources(document)
        ]
        if not weights_problems(document)
        else []
    )

    modalities = set(document.model.capabilities.input) | set(
        document.model.capabilities.output
    )
    tested_on_products = [
        device.product
        for device in (
            document.hardware.gpu,
            document.hardware.tpu,
            document.hardware.npu,
        )
        if device is not None
    ]
    if not tested_on_products and document.hardware.cpu is not None:
        tested_on_products = [document.hardware.cpu.product or "cpu"]
    # A benchmark file that does not read is the checker's finding
    # (``benchmark.file-schema``); the card shows the ones that read.
    benchmarks, _unreadable = read_benchmark_files(profile_file_bytes or {})
    shown = card_benchmark(benchmarks, tested_on_products)
    shown_benchmark = shown[1] if shown is not None else None
    mixed_load = shown_benchmark.result("mixed-load") if shown_benchmark is not None else None
    # The card's two figures are the shown benchmark's single-user peak rates, the same
    # ones the profile's overview page shows (``peak_rates``).
    shown_peaks = peak_rates(shown_benchmark) if shown_benchmark is not None else None
    embedding_benchmarks, _unreadable_embeddings = read_embedding_benchmark_files(profile_file_bytes or {})
    shown_embedding = card_benchmark(embedding_benchmarks, tested_on_products)
    shown_figures = embedding_peak_figures(shown_embedding[1]) if shown_embedding is not None else None
    ocr_benchmarks, _unreadable_ocr = read_ocr_benchmark_files(profile_file_bytes or {})
    shown_ocr = card_benchmark(ocr_benchmarks, tested_on_products)
    shown_ocr_figures = ocr_peak_figures(shown_ocr[1]) if shown_ocr is not None else None
    decision_benchmarks, _unreadable_decisions = read_decision_benchmark_files(profile_file_bytes or {})
    shown_decision = card_benchmark(decision_benchmarks, tested_on_products)
    shown_decision_figures = decision_peak_figures(shown_decision[1]) if shown_decision is not None else None
    agentic_benchmarks, _unreadable_agentic = read_agentic_benchmark_files(profile_file_bytes or {})
    return {
        "display": {
            "name": document.display.name,
            "subtitle": document.display.subtitle,
            "logo": shown_logo_path,
            "short_description": document.display.short_description,
            "maturity": document.display.maturity,
            "author": document.display.author,
        },
        "issue_description": None,
        "tested_on": tested_on_products,
        # The model's license, as the profile states it in ``model.license``; None when
        # the profile states none.
        "license": (
            {
                "expression": document.model.license.expression,
                "name": document.model.license.name,
                "url": document.model.license.url,
            }
            if document.model.license is not None
            else None
        ),
        "weight_format": document.model.quantization,
        "weights_disk_size_gib": _in_gib(document.model.weights_disk_size_bytes),
        "speculative_decoding": document.model.speculative_decoding,
        "gpu_count": document.hardware.gpu.count if document.hardware.gpu else 0,
        "gpu_mig_profile": document.hardware.gpu.mig_profile if document.hardware.gpu else None,
        "routing_model_id": document.api.routing_model_id,
        "gateway_path": next(
            (
                render_path_prefix(passthrough.path_prefix, document.api.routing_model_id)
                for passthrough in document.api.passthrough_apis()
            ),
            None,
        ),
        "passthrough_endpoints": passthrough_endpoints(document),
        "passthrough_smoke_test": passthrough_smoke_test(document, profile_file_sizes),
        "params_b": _in_billions(document.model.parameter_count),
        "active_params_b": _in_billions(document.model.active_parameter_count),
        "context_length": document.model.capabilities.max_context_length,
        "multimodal": bool(modalities - {"text"}),
        # Whether the model takes page images: the models an OCR benchmark measures.
        "image_input": "image" in document.model.capabilities.input,
        # Whether the model makes images: the playground's image panel and the Image Gen
        # filter.
        "image_output": "image" in document.model.capabilities.output,
        "reasoning": document.model.capabilities.reasoning,
        "tool_use": document.model.capabilities.tool_use,
        "moe": document.model.mixture_of_experts,
        "embedding": document.model.capabilities.embedding,
        "decisions": bool(document.model.capabilities.decisions),
        "input_modalities": profile_input_modalities(document),
        "output_modalities": profile_output_modalities(document),
        "capabilities": profile_capabilities(document),
        "mtp": document.model.speculative_decoding == "mtp",
        "benchmarks": [
            benchmark_summary(path, benchmark)
            for path, benchmark in sorted(benchmarks, key=lambda entry: (entry[1].measured_on, entry[0]), reverse=True)
        ],
        "shown_benchmark_path": shown[0] if shown is not None else None,
        "tps_decode": (
            shown_peaks.single_user_decode.tokens_per_second
            if shown_peaks is not None and shown_peaks.single_user_decode is not None
            else None
        ),
        "tps_prefill": (
            shown_peaks.single_user_prefill.tokens_per_second
            if shown_peaks is not None and shown_peaks.single_user_prefill is not None
            else None
        ),
        "plateau_concurrency": mixed_load.plateau_concurrency if mixed_load is not None else None,
        "embedding_benchmarks": [
            embedding_benchmark_summary(path, benchmark)
            for path, benchmark in sorted(
                embedding_benchmarks, key=lambda entry: (entry[1].measured_on, entry[0]), reverse=True
            )
        ],
        "shown_embedding_benchmark_path": shown_embedding[0] if shown_embedding is not None else None,
        "embedding_query_latency_seconds": (
            shown_figures.query_latency.seconds_p50
            if shown_figures is not None and shown_figures.query_latency is not None
            else None
        ),
        "embedding_indexing_inputs_per_second": (
            shown_figures.indexing_throughput.inputs_per_second
            if shown_figures is not None and shown_figures.indexing_throughput is not None
            else None
        ),
        "ocr_benchmarks": [
            ocr_benchmark_summary(path, benchmark)
            for path, benchmark in sorted(ocr_benchmarks, key=lambda entry: (entry[1].measured_on, entry[0]), reverse=True)
        ],
        "shown_ocr_benchmark_path": shown_ocr[0] if shown_ocr is not None else None,
        **ocr_card_figures(shown_ocr_figures),
        "decision_benchmarks": [
            decision_benchmark_summary(path, benchmark)
            for path, benchmark in sorted(
                decision_benchmarks, key=lambda entry: (entry[1].measured_on, entry[0]), reverse=True
            )
        ],
        "shown_decision_benchmark_path": shown_decision[0] if shown_decision is not None else None,
        **decision_card_figures(shown_decision_figures),
        "agentic_benchmarks": [
            agentic_benchmark_summary(path, benchmark)
            for path, benchmark in sorted(
                agentic_benchmarks, key=lambda entry: (entry[1].measured_on, entry[0]), reverse=True
            )
        ],
        "shown_agentic_results_by_suite": shown_agentic_results_by_suite(
            agentic_benchmarks, tested_on_products
        ),
        "release_date": document.model.released_at,
        "runtime": document.runtime.engine,
        "sources": source_summaries,
        "images": [{"model_image_id": image.model_image_id} for image in images],
        "image_errors": image_errors,
    }


def _in_billions(parameter_count: int | None) -> float | int | None:
    """A parameter count in billions, as an int when it is whole (27, not 27.0)."""
    if parameter_count is None:
        return None
    in_billions = parameter_count / 1_000_000_000
    return int(in_billions) if in_billions.is_integer() else in_billions


def _in_gib(size_bytes: int | None) -> float | int | None:
    """An unpacked size in GiB, as an int when it is whole (24, not 24.0)."""
    if size_bytes is None:
        return None
    in_gib = size_bytes / (1 << 30)
    return int(in_gib) if in_gib.is_integer() else round(in_gib, 2)
