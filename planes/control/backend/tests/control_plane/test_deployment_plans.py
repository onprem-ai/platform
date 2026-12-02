"""Rendering a deploy profile into a deployment plan, and storing the plan.

The plan is what the inference node runs as written, so these tests assert the files
themselves: the compose file carries the chosen GPUs and the resolved weight directories
and nothing else changed; the marker and the container files are verbatim; the digest is the tree
digest over exactly those files. Every refusal names the next step.
"""

import hashlib
from datetime import UTC, datetime
from pathlib import Path
from types import SimpleNamespace

import pytest
import yaml

from control_plane.catalog import (
    IMAGE_TAG_REFERENCE_PATTERN,
    LoadedAiDeployProfile,
    load_ai_deploy_profile,
)
from control_plane.config import settings
from control_plane.deploy_profile_checks import Severity, check_profile, files_of_loaded_profile
from control_plane.deployment_plans import (
    BASE_DEPLOYMENT_PLAN_FORMAT_VERSION,
    DEPLOYMENT_PLAN_FORMAT_VERSION,
    DeploymentPlanError,
    PlanEnvFile,
    deployment_plan_object_key,
    render_deployment_plan as render_with_gpu_sizes,
    store_deployment_plan,
    validate_deployment_plan_compose,
)
from control_plane.document_object_store import MemoryDocumentObjectStore
from control_plane.models import ModelCatalogDeployProfileRow, ModelCatalogRow
from control_plane.tree_digest import tree_digest
from sqlalchemy import select

from tests.control_plane.catalog_test_support import (
    DEPLOY_PROFILE_FIXTURES,
    TEST_MODEL_CATALOG_ID,
    CatalogDirectoryForTests,
    import_test_catalog,
    catalog_directory_for_tests,
    PINNED_TEST_IMAGE,
    test_profile_compose,
    test_profile_marker,
)
from tests.control_plane.sqlite_test_engine import create_sqlite_sessions

def render_deployment_plan(loaded, gpu_uuids, plan_env_files, where, total_vram_bytes_by_gpu_uuid=None):
    """The renderer with no GPU memory sizes unless a test gives them: without a size,
    the plan runs the profile's own memory share, which the tests about other parts of
    the plan rely on."""
    return render_with_gpu_sizes(
        loaded, gpu_uuids, plan_env_files, where, total_vram_bytes_by_gpu_uuid or {}
    )


# GPU_A sorts before GPU_B, the order a plan names them in.
GPU_A = "GPU-3c1f07e2-0000-4000-8000-000000000001"
GPU_B = "GPU-881a2a35-0000-4000-8000-000000000002"
WHERE = "Deploy profile 'test' of model catalog 'default'"

PAIR_MARKER = """
$schema: https://schemas.onprem.ai/ai-deploy-profiles/v1/ai-deploy.schema.json

display:
  name: Pair Model
  short_description: Two services, two GPUs, one container file.
  maturity: stable
  author: onprem-ai

hardware:
  gpu:
    product: nvidia-rtx-pro-6000-blackwell
    count: 2
    memory_bytes_per_device: 85899345920

runtime:
  engine: vllm
  compose: compose.yaml

api:
  routing_model_id: pair-model
  openai:
    container: engine
    port: 8080

model:
  format: safetensors
  quantization: fp8
  capabilities:
    input: [text]
    output: [text]
    max_context_length: 131072
  weights:
    model:
      provider: onprem-ai
      repository: "org--Pair-Model--model"
"""

# Comments and a multi-line command: the rendering keeps every stated field and the
# block style of the command; only the comments are lost.
PAIR_COMPOSE = f"""
services:
  engine:
    image: "{PINNED_TEST_IMAGE}"
    # The launch command, verbatim in the plan.
    entrypoint: [bash, -c]
    command:
      - |-
        vllm serve /models/model \\
          --served-model-name pair-model \\
          --chat-template /opt/profile-files/chat_template.jinja \\
          --tensor-parallel-size 2
    environment:
      HELPER_ENDPOINT: http://helper:8090
    volumes:
      - model:/models/model:ro
      - ./container-files:/opt/profile-files:ro
    expose: ["8080"]
    healthcheck:
      test: ["CMD", "curl", "--fail", "http://127.0.0.1:8080/health"]
    deploy:
      resources:
        reservations:
          cpus: '1'
          devices:
            - driver: nvidia
              count: 2
              capabilities: [gpu]
  helper:
    image: "{PINNED_TEST_IMAGE}"
    command: ["helper", "--port", "8090"]
    expose: ["8090"]
    healthcheck:
      test: ["CMD", "curl", "--fail", "http://127.0.0.1:8090/health"]
volumes:
  model:
    x-ai-deploy:
      weights: model
"""

#: The pair's compose file as it might also run under plain Docker Compose: every field
#: the inference node ignores, at each level it may appear.
ELSEWHERE_COMPOSE = (
    "name: pair-elsewhere\nversion: '3.9'\nx-common: {retries: 3}\n"
    + PAIR_COMPOSE.replace(
        "  engine:\n",
        "  engine:\n    container_name: pair-engine\n    restart: unless-stopped\n"
        "    labels: {team: inference}\n    logging: {driver: json-file}\n"
        "    ports: [\"8080:8080\"]\n    networks: [default]\n",
        1,
    ).replace("    x-ai-deploy:\n", "    x-other-tool: {cache: true}\n    x-ai-deploy:\n", 1)
)
#: Where each of them is, as the checker names it.
ELSEWHERE_IGNORED = [
    "name", "version", "x-common",
    "services.engine.container_name", "services.engine.restart", "services.engine.labels",
    "services.engine.logging", "services.engine.ports", "services.engine.networks",
    "volumes.model.x-other-tool",
]

#: A vLLM profile with both GPU memory bookings: 88 GiB the replica holds, 84 GiB the
#: engine is told; its compose file holds a share written for some other GPU.
BOOKED_MARKER = (
    test_profile_marker("booked-model")
    .replace("ai-deploy-profiles/v1/ai-deploy", "ai-deploy-profiles/v1.1.0/ai-deploy")
    .replace("memory_bytes_per_device: 8589934592", "memory_bytes_per_device: 94489280512")
    .replace(
        "runtime:\n  engine: vllm\n  compose: compose.yaml\n",
        "runtime:\n  engine: vllm\n  compose: compose.yaml\n"
        "  engine_memory_booking_bytes_per_device: 90194313216\n",
    )
)
BOOKED_COMPOSE = test_profile_compose().replace(
    '"--gpu-memory-utilization", "0.08"', '"--gpu-memory-utilization", "0.5"'
)
#: An RTX PRO 6000 Blackwell as its driver reports it, and a smaller GPU.
LARGE_GPU_BYTES = 102_641_958_912
SMALL_GPU_BYTES = 51_320_979_456

CHAT_TEMPLATE = b"{% for message in messages %}{{ message.content }}{% endfor %}\n"
TOOL_PARSER = b"# a tool parser the engine loads\n"

PROFILES: dict[str, dict[str, bytes]] = {
    "rtx6k/single": {
        "ai-deploy.yaml": test_profile_marker("single-model").encode(),
        "compose.yaml": test_profile_compose().encode(),
    },
    "rtx6k/pair": {
        "ai-deploy.yaml": PAIR_MARKER.encode(),
        "compose.yaml": PAIR_COMPOSE.encode(),
        "container-files/chat_template.jinja": CHAT_TEMPLATE,
        "container-files/plugins/tool_parser.py": TOOL_PARSER,
        # A file elsewhere in the profile is never sent to the inference node.
        "journal/notes.md": b"# Notes\n",
    },
    # The pair's compose file with the fields only another tool reads.
    "rtx6k/elsewhere": {
        "ai-deploy.yaml": PAIR_MARKER.replace(
            "routing_model_id: pair-model", "routing_model_id: elsewhere-model"
        ).encode(),
        "compose.yaml": ELSEWHERE_COMPOSE.encode(),
        "container-files/chat_template.jinja": CHAT_TEMPLATE,
    },
    "rtx6k/booked": {
        "ai-deploy.yaml": BOOKED_MARKER.encode(),
        "compose.yaml": BOOKED_COMPOSE.encode(),
    },
    # The same without an engine booking: the engine is told the hardware booking.
    "rtx6k/hardware-only": {
        "ai-deploy.yaml": BOOKED_MARKER.replace(
            "  engine_memory_booking_bytes_per_device: 90194313216\n", ""
        ).replace("booked-model", "hardware-only-model").encode(),
        "compose.yaml": BOOKED_COMPOSE.encode(),
    },
    # Container files the compose file does not mount: nothing is sent.
    "rtx6k/unmounted": {
        "ai-deploy.yaml": test_profile_marker("unmounted-model").encode(),
        "compose.yaml": test_profile_compose().encode(),
        "container-files/chat_template.jinja": CHAT_TEMPLATE,
    },
}


@pytest.fixture
async def catalog(tmp_path: Path, monkeypatch: pytest.MonkeyPatch):
    """The fixture profiles, imported as the default model catalog, as a deploy reads them."""
    catalog_dir = tmp_path / "catalog"
    for deploy_profile_path, files in PROFILES.items():
        directory = catalog_dir.joinpath(*deploy_profile_path.split("/"))
        for relative_path, content in files.items():
            (directory / relative_path).parent.mkdir(parents=True, exist_ok=True)
            (directory / relative_path).write_bytes(content)
    monkeypatch.setattr(CatalogDirectoryForTests, "path", catalog_dir)
    engine, sessions = await create_sqlite_sessions(tmp_path / "catalog.sqlite")
    object_store = MemoryDocumentObjectStore()
    try:
        await import_test_catalog(sessions, object_store, catalog_directory_for_tests(), TEST_MODEL_CATALOG_ID)
        async with sessions() as database_session:
            invalid = (
                (
                    await database_session.execute(
                        select(ModelCatalogDeployProfileRow).where(
                            ModelCatalogDeployProfileRow.valid.is_(False)
                        )
                    )
                )
                .scalars()
                .all()
            )
            assert not invalid, [(row.deploy_profile_path, row.error) for row in invalid]
        yield SimpleNamespace(sessions=sessions, object_store=object_store)
    finally:
        await engine.dispose()


async def _loaded(catalog, deploy_profile_path: str) -> LoadedAiDeployProfile:
    async with catalog.sessions() as database_session:
        return await load_ai_deploy_profile(
            database_session, catalog.object_store, TEST_MODEL_CATALOG_ID, deploy_profile_path
        )


async def test_a_plan_writes_the_chosen_gpus_and_weight_directory_into_the_compose_file(
    catalog,
) -> None:
    loaded = await _loaded(catalog, "rtx6k/pair")

    plan = render_deployment_plan(loaded, (GPU_B, GPU_A), (), WHERE)

    rendered = yaml.safe_load(plan.files["compose.yaml"])
    (device_request,) = rendered["services"]["engine"]["deploy"]["resources"]["reservations"][
        "devices"
    ]
    # `count` is replaced, never kept beside `device_ids`: Compose refuses both.
    assert device_request == {
        "driver": "nvidia",
        "capabilities": ["gpu"],
        "device_ids": [GPU_A, GPU_B],
    }
    assert rendered["volumes"]["model"]["x-ai-deploy"] == {
        "weights": "model",
        "model_weight_directory": "onprem-ai/org--Pair-Model--model",
    }
    # Everything else is the profile's own parse, field for field.
    original = yaml.safe_load(PAIR_COMPOSE)
    del original["services"]["engine"]["deploy"]["resources"]["reservations"]["devices"]
    del rendered["services"]["engine"]["deploy"]["resources"]["reservations"]["devices"]
    del original["volumes"]["model"]
    del rendered["volumes"]["model"]
    assert rendered == original
    # The launch command stays a readable block, as the profile wrote it.
    assert b"- |-\n" in plan.files["compose.yaml"]


async def test_a_plan_leaves_out_every_field_the_inference_node_ignores(catalog) -> None:
    """A compose file that also runs elsewhere imports, and its plan is the one the
    node would run from the file without those fields."""
    gpus = (GPU_A, GPU_B)
    elsewhere = render_deployment_plan(await _loaded(catalog, "rtx6k/elsewhere"), gpus, (), WHERE)
    pair = render_deployment_plan(await _loaded(catalog, "rtx6k/pair"), gpus, (), WHERE)

    assert elsewhere.files["compose.yaml"] == pair.files["compose.yaml"]
    validate_deployment_plan_compose(
        elsewhere.files["compose.yaml"],
        gpus,
        elsewhere.model_weight_directories,
        (),
        WHERE,
    )


async def test_the_checker_names_each_ignored_field_in_a_hint_on_its_line() -> None:
    files = {
        "ai-deploy.yaml": PAIR_MARKER.encode(),
        "compose.yaml": ELSEWHERE_COMPOSE.encode(),
        "container-files/chat_template.jinja": CHAT_TEMPLATE,
    }
    report = await check_profile(files)

    hints = [p for p in report.problems if p.rule_id == "compose.ignored-fields"]
    assert [hint.message.split("`")[1] for hint in hints] == ELSEWHERE_IGNORED
    lines = ELSEWHERE_COMPOSE.splitlines()
    for hint in hints:
        assert hint.severity is Severity.HINT
        assert hint.file == "compose.yaml"
        assert hint.line is not None
        key = hint.message.split("`")[1].rsplit(".", 1)[-1]
        assert lines[hint.line - 1].strip().startswith(f"{key}:"), (hint.message, hint.line)
        assert hint.next_step is not None and f"remove `{key}`" in hint.next_step
    ports = next(hint for hint in hints if hint.message.startswith("`services.engine.ports`"))
    assert "API gateway" in ports.message
    # Ignored is not wrong: nothing else in the report is about them.
    assert report.errors == [] and "compose.subset" not in {p.rule_id for p in report.problems}


@pytest.mark.parametrize(
    ("field", "edit"),
    [
        ("depends_on", ("  engine:\n", "  engine:\n    depends_on: [helper]\n")),
        ("networks", ("  engine:\n", "  engine:\n    networks: [backend]\n")),
        ("enviroment", ("    environment:\n", "    enviroment:\n")),
        ("privileged", ("  engine:\n", "  engine:\n    privileged: true\n")),
    ],
)
async def test_a_field_that_changes_what_a_container_does_is_still_refused(
    field: str, edit: tuple[str, str]
) -> None:
    compose = PAIR_COMPOSE.replace(*edit, 1)
    assert compose != PAIR_COMPOSE
    report = await check_profile({
        "ai-deploy.yaml": PAIR_MARKER.encode(),
        "compose.yaml": compose.encode(),
        "container-files/chat_template.jinja": CHAT_TEMPLATE,
    })
    (subset,) = [p for p in report.errors if p.rule_id == "compose.subset"]
    assert field in subset.message
    assert "compose.ignored-fields" not in {p.rule_id for p in report.problems}


def _variables(env_file_name: str) -> PlanEnvFile:
    return PlanEnvFile(env_file_name_as_rendered=env_file_name)


def _mounted(env_file_name: str, container_path: str) -> PlanEnvFile:
    return PlanEnvFile(env_file_name_as_rendered=env_file_name, container_path=container_path)


async def test_a_mounted_env_file_is_in_no_env_file_list_and_needs_format_5(catalog) -> None:
    loaded = await _loaded(catalog, "rtx6k/pair")

    plan = render_deployment_plan(
        loaded,
        (GPU_A, GPU_B),
        (_variables("shared.env"), _mounted("hf-token.txt", "/run/secrets/hf-token.txt")),
        WHERE,
    )

    rendered = yaml.safe_load(plan.files["compose.yaml"])
    for service in rendered["services"].values():
        assert service["env_file"] == ["shared.env"]
    assert plan.deployment_plan_format_version == DEPLOYMENT_PLAN_FORMAT_VERSION


@pytest.mark.parametrize("env_file_name", ["engine.conf", "Engine.env", ".env", "a.b.env"])
async def test_a_filename_other_than_name_dot_env_needs_format_5(
    catalog, env_file_name: str
) -> None:
    loaded = await _loaded(catalog, "rtx6k/pair")

    plan = render_deployment_plan(loaded, (GPU_A, GPU_B), (_variables(env_file_name),), WHERE)

    assert plan.deployment_plan_format_version == DEPLOYMENT_PLAN_FORMAT_VERSION
    rendered = yaml.safe_load(plan.files["compose.yaml"])
    validate_deployment_plan_compose(
        plan.files["compose.yaml"],
        plan.gpu_uuids,
        plan.model_weight_directories,
        (env_file_name,),
        WHERE,
    )
    assert rendered["services"]["engine"]["env_file"] == [env_file_name]


async def test_a_mount_over_a_path_the_profile_mounts_is_refused_naming_both(catalog) -> None:
    loaded = await _loaded(catalog, "rtx6k/pair")
    profile_path = next(
        str(entry).split(":")[1]
        for service in loaded.compose_profile.services.values()
        for entry in service.volumes or []
    )

    with pytest.raises(DeploymentPlanError) as refusal:
        render_deployment_plan(
            loaded,
            (GPU_A, GPU_B),
            (_mounted("token.txt", profile_path.rstrip("/") + "/token.txt"),),
            WHERE,
        )

    assert "token.txt" in str(refusal.value)
    assert profile_path in str(refusal.value)
    assert "Choose a container path" in str(refusal.value)


async def test_an_image_that_is_not_a_reference_refuses_the_deploy_naming_it(catalog) -> None:
    """An image the control plane cannot read is never skipped: skipping it once left it out
    of the node's desired images, and the node refused the replica blaming the control plane
    instead of the image name."""
    loaded = await _loaded(catalog, "rtx6k/pair")
    compose_profile = loaded.compose_profile.model_copy(deep=True)
    service = next(iter(compose_profile.services.values()))
    service.image = "docker.io/library/_Bad__Name:v1"
    broken = loaded.model_copy(update={"compose_profile": compose_profile})

    with pytest.raises(DeploymentPlanError) as refusal:
        render_deployment_plan(broken, (GPU_A, GPU_B), (), WHERE)

    assert "docker.io/library/_Bad__Name:v1" in str(refusal.value)
    assert "cannot be deployed" in str(refusal.value)


@pytest.mark.parametrize(
    "reference",
    [
        "registry.example.com:5000/team/model__engine:v1",
        "ghcr.io/org/my--image:2026.11",
        "nvcr.io/nvidia/vllm:26.02-py3",
    ],
)
def test_an_image_name_docker_accepts_is_accepted(reference: str) -> None:
    """Docker's separators between name parts: one "." or "_", "__", or one or more "-"."""
    assert IMAGE_TAG_REFERENCE_PATTERN.match(reference)


async def test_two_env_files_mounted_at_one_path_are_refused(catalog) -> None:
    loaded = await _loaded(catalog, "rtx6k/pair")

    with pytest.raises(DeploymentPlanError, match="both mounted at '/run/secrets/token'"):
        render_deployment_plan(
            loaded,
            (GPU_A, GPU_B),
            (_mounted("a.txt", "/run/secrets/token"), _mounted("b.txt", "/run/secrets/token")),
            WHERE,
        )


async def test_every_service_of_a_plan_names_the_pinned_env_files_in_order(catalog) -> None:
    loaded = await _loaded(catalog, "rtx6k/pair")
    without = render_deployment_plan(loaded, (GPU_A, GPU_B), (), WHERE)

    plan = render_deployment_plan(
        loaded, (GPU_A, GPU_B), (_variables("shared.env"), _variables("own.env")), WHERE
    )

    rendered = yaml.safe_load(plan.files["compose.yaml"])
    for service in rendered["services"].values():
        assert service["env_file"] == ["shared.env", "own.env"]
    assert plan.plan_env_files == (_variables("shared.env"), _variables("own.env"))
    assert plan.deployment_plan_format_version == BASE_DEPLOYMENT_PLAN_FORMAT_VERSION
    # The names are part of the plan; the bytes never are.
    assert plan.deployment_plan_digest != without.deployment_plan_digest
    assert "env_file" not in yaml.safe_load(without.files["compose.yaml"])["services"]["engine"]


@pytest.mark.parametrize(
    ("env_file_entry", "refusal"),
    [
        ("../escape.env", "not an env file's filename"),
        ("sub/dir.env", "not an env file's filename"),
        ("/etc/secrets.env", "not an env file's filename"),
        ("..", "not an env file's filename"),
        ("unpinned.env", "not among the replica's pinned env files"),
    ],
)
async def test_a_plan_env_file_entry_outside_the_pinned_names_is_refused(
    catalog, env_file_entry: str, refusal: str
) -> None:
    loaded = await _loaded(catalog, "rtx6k/pair")
    plan = render_deployment_plan(loaded, (GPU_A, GPU_B), (_variables("shared.env"),), WHERE)
    compose = yaml.safe_load(plan.files["compose.yaml"])
    compose["services"]["engine"]["env_file"] = [env_file_entry]

    with pytest.raises(DeploymentPlanError, match=refusal):
        validate_deployment_plan_compose(
            yaml.safe_dump(compose).encode(),
            plan.gpu_uuids,
            plan.model_weight_directories,
            ("shared.env",),
            WHERE,
        )


async def test_a_plan_naming_one_env_file_twice_is_refused(catalog) -> None:
    loaded = await _loaded(catalog, "rtx6k/pair")
    plan = render_deployment_plan(loaded, (GPU_A, GPU_B), (_variables("shared.env"),), WHERE)
    compose = yaml.safe_load(plan.files["compose.yaml"])
    compose["services"]["engine"]["env_file"] = ["shared.env", "shared.env"]

    with pytest.raises(DeploymentPlanError, match="twice"):
        validate_deployment_plan_compose(
            yaml.safe_dump(compose).encode(),
            plan.gpu_uuids,
            plan.model_weight_directories,
            ("shared.env",),
            WHERE,
        )


async def test_a_plan_carries_the_marker_and_container_files_verbatim_under_its_tree_digest(
    catalog,
) -> None:
    loaded = await _loaded(catalog, "rtx6k/pair")

    plan = render_deployment_plan(loaded, (GPU_A, GPU_B), (), WHERE)

    # Every file under container-files/, at its profile-relative path; nothing else of
    # the profile.
    assert sorted(plan.files) == [
        "ai-deploy.yaml",
        "compose.yaml",
        "container-files/chat_template.jinja",
        "container-files/plugins/tool_parser.py",
    ]
    assert plan.files["ai-deploy.yaml"] == PAIR_MARKER.encode()
    assert plan.files["container-files/chat_template.jinja"] == CHAT_TEMPLATE
    assert plan.files["container-files/plugins/tool_parser.py"] == TOOL_PARSER
    assert plan.deployment_plan_digest == tree_digest(plan.files)
    assert plan.deployment_plan_format_version == BASE_DEPLOYMENT_PLAN_FORMAT_VERSION
    reference = plan.reference()
    assert reference.deployment_plan_digest == plan.deployment_plan_digest
    assert [
        (file.relative_path, file.size_bytes, file.sha256) for file in reference.files
    ] == [
        (path, len(content), hashlib.sha256(content).hexdigest())
        for path, content in sorted(plan.files.items())
    ]


async def test_a_compose_file_that_does_not_mount_the_container_files_sends_none(
    catalog,
) -> None:
    loaded = await _loaded(catalog, "rtx6k/unmounted")

    assert loaded.container_files == {}
    plan = render_deployment_plan(loaded, (GPU_A,), (), WHERE)
    assert sorted(plan.files) == ["ai-deploy.yaml", "compose.yaml"]


async def test_a_container_file_over_the_limit_stored_under_the_import_is_refused_naming_it(
    catalog,
) -> None:
    """The import refuses an oversized container file; one that reaches object storage
    anyway (content changed under the import) is refused at load with the same reason,
    never truncated."""
    from control_plane.catalog import MAX_CONTAINER_FILE_BYTES, DeployProfileError
    from control_plane.document_object_store import model_catalog_object_key

    loaded = await _loaded(catalog, "rtx6k/pair")
    await catalog.object_store.write_object(
        model_catalog_object_key(
            TEST_MODEL_CATALOG_ID,
            loaded.model_catalog_revision_id,
            "rtx6k/pair/container-files/plugins/tool_parser.py",
        ),
        b"x" * (MAX_CONTAINER_FILE_BYTES + 1),
    )
    with pytest.raises(DeployProfileError) as refusal:
        await _loaded(catalog, "rtx6k/pair")
    message = str(refusal.value)
    assert "'container-files/plugins/tool_parser.py'" in message
    assert "every file under container-files/ is sent to the inference node" in message


async def test_a_plan_indexes_what_the_records_keep(catalog) -> None:
    loaded = await _loaded(catalog, "rtx6k/pair")

    plan = render_deployment_plan(loaded, (GPU_B, GPU_A), (), WHERE)

    assert plan.routing_model_id == "pair-model"
    assert plan.gpu_uuids == (GPU_A, GPU_B)
    assert plan.model_weight_directories == ("onprem-ai/org--Pair-Model--model",)
    # Two services on one pinned image: one image to pull.
    assert [image.model_image_id for image in plan.model_images] == [
        PINNED_TEST_IMAGE.partition("@")[0]
    ]


async def test_the_same_profile_on_the_same_gpus_renders_the_same_plan(catalog) -> None:
    loaded = await _loaded(catalog, "rtx6k/pair")

    first = render_deployment_plan(loaded, (GPU_A, GPU_B), (), WHERE)
    reordered = render_deployment_plan(loaded, (GPU_B, GPU_A), (), WHERE)

    assert reordered.deployment_plan_digest == first.deployment_plan_digest
    assert reordered.files == first.files


async def test_other_gpus_render_another_plan(catalog) -> None:
    loaded = await _loaded(catalog, "rtx6k/single")

    on_a = render_deployment_plan(loaded, (GPU_A,), (), WHERE)
    on_b = render_deployment_plan(loaded, (GPU_B,), (), WHERE)

    assert on_a.deployment_plan_digest != on_b.deployment_plan_digest


@pytest.mark.parametrize("gpu_uuids", [(), (GPU_A,)])
async def test_a_gpu_count_other_than_the_qualified_one_renders_on_the_chosen_gpus(
    catalog, gpu_uuids: tuple[str, ...]
) -> None:
    """The count is the checker's to judge (``replica.gpu-count``); the plan names
    exactly the GPUs chosen, however many."""
    loaded = await _loaded(catalog, "rtx6k/pair")

    plan = render_deployment_plan(loaded, gpu_uuids, (), WHERE)

    assert plan.gpu_uuids == gpu_uuids
    compose = yaml.safe_load(plan.files["compose.yaml"])
    reservations = compose["services"]["engine"]["deploy"]["resources"]["reservations"]
    if gpu_uuids:
        (device_request,) = reservations["devices"]
        assert device_request["device_ids"] == list(gpu_uuids)
        assert "count" not in device_request
    else:
        # A device request naming no GPU would reserve every GPU on the node.
        assert "devices" not in reservations


async def test_storing_a_plan_writes_every_file_under_its_digest(catalog) -> None:
    loaded = await _loaded(catalog, "rtx6k/pair")
    plan = render_deployment_plan(loaded, (GPU_A, GPU_B), (), WHERE)
    object_store = MemoryDocumentObjectStore()

    await store_deployment_plan(object_store, plan)

    for relative_path, content in plan.files.items():
        key = deployment_plan_object_key(plan.deployment_plan_digest, relative_path)
        assert key == f"deployment-plans/{plan.deployment_plan_digest}/{relative_path}"
        assert await object_store.read_object(key) == content


async def test_storing_a_held_plan_again_writes_nothing(catalog) -> None:
    loaded = await _loaded(catalog, "rtx6k/pair")
    plan = render_deployment_plan(loaded, (GPU_A, GPU_B), (), WHERE)
    object_store = MemoryDocumentObjectStore()
    await store_deployment_plan(object_store, plan)
    writes: list[str] = []
    original_write = object_store.write_object

    async def recording_write(key: str, data: bytes) -> None:
        writes.append(key)
        await original_write(key, data)

    object_store.write_object = recording_write  # type: ignore[method-assign]

    await store_deployment_plan(object_store, plan)

    assert writes == []


# Shipped deploy profiles the renderer is expected to refuse, mapped to a substring the
# refusal must contain, so a change that starts refusing a good profile, silently starts
# accepting a bad one, or degrades a refusal to a message that names nothing fails here.
# Update deliberately when a catalog profile or a render rule changes.
#: Every error the deploy profile checker reports for a shipped profile, by the rule
#: that reports it, with its reason. A shipped profile renders and deploys whatever the
#: checker finds (#186); the fixtures hold no error the list does not name.
EXPECTED_SHIPPED_ERRORS: dict[str, set[str]] = {}


def _qualified_gpu_uuids(loaded: LoadedAiDeployProfile) -> tuple[str, ...]:
    """As many GPU UUIDs as the profile is qualified on; none for a GPU-less profile."""
    gpu = loaded.document.hardware.gpu
    count = gpu.count if gpu is not None else 0
    return tuple(f"GPU-00000000-0000-4000-8000-{index:012d}" for index in range(count))


async def test_every_shipped_deploy_profile_renders_a_plan_or_is_refused_by_name(
    tmp_path: Path, monkeypatch: pytest.MonkeyPatch
) -> None:
    """Every deploy profile fixture in this repository, through the path a deploy takes.

    The fixtures are imported the way startup does, every profile is loaded from
    the index and the object store, rendered onto the GPU count it is qualified on, and
    stored: every one becomes a stored plan whose compose file names those GPUs, since
    nothing the checker finds stops a render (#186). The checker's errors are pinned:
    a shipped profile has exactly the errors ``EXPECTED_SHIPPED_ERRORS`` names.
    """
    from control_plane.catalog import DeployProfileError, DeployProfileNotFoundError

    shipped_catalog_dir = DEPLOY_PROFILE_FIXTURES
    if not shipped_catalog_dir.is_dir():
        pytest.skip("the deploy profile fixtures are not present")
    monkeypatch.setattr(CatalogDirectoryForTests, "path", shipped_catalog_dir)
    engine, sessions = await create_sqlite_sessions(tmp_path / "shipped.sqlite")
    object_store = MemoryDocumentObjectStore()
    unexpected_refusals: list[str] = []
    unexpected_errors: list[str] = []
    try:
        await import_test_catalog(sessions, object_store, catalog_directory_for_tests(), TEST_MODEL_CATALOG_ID)
        async with sessions() as database_session:
            deploy_profile_paths = sorted(
                (
                    await database_session.scalars(
                        select(ModelCatalogDeployProfileRow.deploy_profile_path).where(
                            ModelCatalogDeployProfileRow.model_catalog_id
                            == TEST_MODEL_CATALOG_ID
                        )
                    )
                ).all()
            )
        assert len(deploy_profile_paths) >= 60, (
            "the deploy profile fixtures should hold most profiles"
        )

        for deploy_profile_path in deploy_profile_paths:
            try:
                async with sessions() as database_session:
                    loaded = await load_ai_deploy_profile(
                        database_session,
                        object_store,
                        TEST_MODEL_CATALOG_ID,
                        deploy_profile_path,
                    )
                gpu_uuids = _qualified_gpu_uuids(loaded)
                plan = render_deployment_plan(loaded, gpu_uuids, (), deploy_profile_path)
                await store_deployment_plan(object_store, plan)
            except (DeploymentPlanError, DeployProfileError, DeployProfileNotFoundError) as error:
                unexpected_refusals.append(f"{deploy_profile_path}: {error}")
                continue
            report = await check_profile(
                files_of_loaded_profile(loaded),
        whole_profile=False,
        deploy_profile_path=deploy_profile_path
            )
            found_errors = {problem.rule_id for problem in report.errors}
            if found_errors != EXPECTED_SHIPPED_ERRORS.get(deploy_profile_path, set()):
                unexpected_errors.append(
                    f"{deploy_profile_path}: "
                    + "; ".join(f"{p.rule_id}: {p.message}" for p in report.errors)
                    if report.errors
                    else f"{deploy_profile_path}: no error, but the list names one"
                )
            stored_compose = await object_store.read_object(
                deployment_plan_object_key(plan.deployment_plan_digest, "compose.yaml")
            )
            assert plan.gpu_uuids == gpu_uuids, deploy_profile_path
            for gpu_uuid in gpu_uuids:
                assert gpu_uuid.encode() in stored_compose, deploy_profile_path
    finally:
        await engine.dispose()

    # Nothing the checker finds stops a render; only a plan that cannot be built does.
    assert not unexpected_refusals, "unexpectedly refused:\n" + "\n".join(unexpected_refusals)
    assert not unexpected_errors, (
        "the checker's errors differ from EXPECTED_SHIPPED_ERRORS:\n" + "\n".join(unexpected_errors)
    )


# -- the engine's memory share (#101) ----------------------------------------------------


def _engine_command(plan) -> list[str]:
    compose = yaml.safe_load(plan.files["compose.yaml"])
    (service,) = compose["services"].values()
    return [str(item) for item in service["command"]]


def _written_share(plan) -> str:
    command = _engine_command(plan)
    return command[command.index("--gpu-memory-utilization") + 1]


async def test_the_plan_tells_the_engine_its_engine_booking_of_the_chosen_gpu(catalog) -> None:
    """84 GiB of a 95.6 GiB GPU, whatever share the compose file wrote: the hardware
    booking (88 GiB) stays what the replica books, for the engine's overshoot."""
    loaded = await _loaded(catalog, "rtx6k/booked")

    plan = render_deployment_plan(loaded, (GPU_A,), (), WHERE, {GPU_A: LARGE_GPU_BYTES})

    assert _written_share(plan) == "0.8787"
    assert plan.engine_memory_share_written is True
    assert plan.engine_gpu_memory_fraction == pytest.approx(0.8787)
    assert plan.vram_allocated_bytes == loaded.document.hardware.gpu.memory_bytes_per_device
    assert plan.engine_gpu_memory_fraction * LARGE_GPU_BYTES <= 90194313216


async def test_without_an_engine_booking_the_engine_is_told_the_hardware_booking(catalog) -> None:
    loaded = await _loaded(catalog, "rtx6k/hardware-only")
    hardware_booking = loaded.document.hardware.gpu.memory_bytes_per_device

    plan = render_deployment_plan(loaded, (GPU_A,), (), WHERE, {GPU_A: LARGE_GPU_BYTES})

    assert float(_written_share(plan)) * LARGE_GPU_BYTES <= hardware_booking
    assert hardware_booking - float(_written_share(plan)) * LARGE_GPU_BYTES < LARGE_GPU_BYTES / 10_000


async def test_on_gpus_of_different_sizes_the_smallest_decides(catalog) -> None:
    """One engine takes one share: the smallest GPU's, so no GPU gets more than the
    booking."""
    loaded = await _loaded(catalog, "rtx6k/booked")
    sizes = {GPU_A: LARGE_GPU_BYTES, GPU_B: SMALL_GPU_BYTES}

    plan = render_deployment_plan(loaded, (GPU_A, GPU_B), (), WHERE, sizes)

    # 84 GiB of a 47.8 GiB GPU is more than the GPU: the share says so as written (the
    # checker and the free-memory warnings judge the placement), and is the smallest
    # GPU's, never the large one's 0.8787.
    assert float(_written_share(plan)) * SMALL_GPU_BYTES <= 90194313216 + SMALL_GPU_BYTES / 10_000
    assert _written_share(plan) != "0.8787"


async def test_a_gpu_without_a_reported_size_keeps_the_profiles_share(catalog) -> None:
    loaded = await _loaded(catalog, "rtx6k/booked")

    plan = render_deployment_plan(loaded, (GPU_A,), (), WHERE, {GPU_A: None})

    assert _written_share(plan) == "0.5"
    assert plan.engine_memory_share_written is False
    assert plan.engine_gpu_memory_fraction == 0.5


async def test_the_same_profile_on_gpus_of_another_size_renders_another_plan(catalog) -> None:
    loaded = await _loaded(catalog, "rtx6k/booked")

    large = render_deployment_plan(loaded, (GPU_A,), (), WHERE, {GPU_A: LARGE_GPU_BYTES})
    small = render_deployment_plan(loaded, (GPU_A,), (), WHERE, {GPU_A: SMALL_GPU_BYTES})

    assert large.deployment_plan_digest != small.deployment_plan_digest


async def test_a_share_that_does_not_read_back_stops_the_render(
    catalog, monkeypatch: pytest.MonkeyPatch
) -> None:
    """A writer that missed a spelling would start the engine with an amount nobody
    chose: the render reads the share back and stops instead."""
    import control_plane.deployment_plans as deployment_plans

    loaded = await _loaded(catalog, "rtx6k/booked")
    monkeypatch.setattr(deployment_plans, "write_engine_memory_share", lambda _compose, _share: True)

    with pytest.raises(deployment_plans.EngineMemoryShareNotWrittenError, match="the plan reads 0.5"):
        render_deployment_plan(loaded, (GPU_A,), (), WHERE, {GPU_A: LARGE_GPU_BYTES})
