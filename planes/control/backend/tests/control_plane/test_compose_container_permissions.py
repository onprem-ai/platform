"""What a compose service may ask for beyond a replica container's usual permissions:
a seccomp filter that allows the io_uring system calls (``security_opt`` naming a file
among the profile's container files) and a locked-memory limit (``ulimits.memlock``).

An engine that reads large tables from disk with io_uring needs both, and cannot start
without them. The profile ships the filter as Compose reads it, so the same files run
under plain Docker; the platform runs a container under the file only when it is one of
the filters it admits, byte for byte. A plan that carries either field is deployment
plan format 8, so a node whose software does not know the fields is named before the
deploy and never sent a plan it refuses.
"""

import hashlib
from pathlib import Path

import pytest
import yaml

from control_plane.ai_deploy_compose import (
    ADMITTED_SECCOMP_FILTER_SHA256S,
    AiDeployComposeError,
    parse_compose_profile,
    seccomp_filter_path,
    seccomp_filter_problems,
    uses_container_files,
)
from control_plane.catalog import (
    DeployProfileError,
    DeployProfileReference,
    loaded_profile_from_files,
)
from control_plane.deploy_profile_checks import Severity, check_profile
from control_plane.inference_services import _plan_file_view
from control_plane.deployment_plans import (
    BASE_DEPLOYMENT_PLAN_FORMAT_VERSION,
    DEPLOYMENT_PLAN_FORMAT_VERSION,
    ENV_FILES_DEPLOYMENT_PLAN_FORMAT_VERSION,
    PlanEnvFile,
    deployment_plan_format_version_for,
    what_needs_deployment_plan_format,
)
from tests.control_plane.test_deploy_profile_checks import _pair
from tests.control_plane.test_deployment_plans import (
    GPU_A,
    GPU_B,
    PAIR_COMPOSE,
    WHERE,
    _loaded,
    catalog,  # noqa: F401  (the fixture the render test asks for)
    render_deployment_plan,
)

COMPOSE = """services:
  engine:
    image: ___probe___/engine@sha256:0000000000000000000000000000000000000000000000000000000000000000
{fields}
  helper:
    image: ___probe___/helper@sha256:0000000000000000000000000000000000000000000000000000000000000000
"""

FILTER_PATH = "container-files/seccomp-io-uring.json"
ASKING = f"    security_opt:\n      - seccomp=./{FILTER_PATH}\n    ulimits:\n      memlock: -1\n"

#: The filter files an inference node carries and admits: the control plane's digests
#: name exactly these.
NODE_FILTERS_DIRECTORY = (
    Path(__file__).resolve().parents[5]
    / "planes/inference/container-admission-control/iouringseccomp/filters"
)
ADMITTED_FILTER = (NODE_FILTERS_DIRECTORY / "docker-0.3.0-io-uring.json").read_bytes()


def _parse(fields: str):
    return parse_compose_profile(
        COMPOSE.format(fields=fields).encode(), "compose.yaml of ___probe___"
    )


def test_only_the_service_that_states_a_field_carries_it() -> None:
    compose = _parse(ASKING)

    engine, helper = compose.services["engine"], compose.services["helper"]
    assert engine.ulimits.memlock == -1
    assert seccomp_filter_path(engine) == FILTER_PATH
    assert helper.ulimits is None and seccomp_filter_path(helper) is None
    # The filter file travels to the node with the container files, mounted or not.
    assert uses_container_files(compose) and not uses_container_files(_parse(""))
    in_a_folder = _parse('    security_opt: ["seccomp=./container-files/security/io-uring.json"]\n')
    assert seccomp_filter_path(in_a_folder.services["engine"]) == "container-files/security/io-uring.json"


def test_the_control_plane_admits_exactly_the_filters_an_inference_node_carries() -> None:
    carried = {
        hashlib.sha256(path.read_bytes()).hexdigest()
        for path in NODE_FILTERS_DIRECTORY.glob("*.json")
    }

    assert carried and carried == ADMITTED_SECCOMP_FILTER_SHA256S


@pytest.mark.parametrize("memlock", ["-1", "1", "68719476736"])
def test_a_locked_memory_limit_is_no_limit_or_bytes_above_zero(memlock: str) -> None:
    compose = _parse(f"    ulimits:\n      memlock: {memlock}\n")

    assert compose.services["engine"].ulimits.memlock == int(memlock)


@pytest.mark.parametrize(
    ("fields", "names"),
    [
        ("    ulimits:\n      memlock: 0\n", "memlock"),
        ("    ulimits:\n      memlock: -2\n", "memlock"),
        ('    ulimits:\n      memlock: "8G"\n', "memlock"),
        ("    ulimits:\n      memlock: {soft: 1024, hard: -1}\n", "memlock"),
        ("    ulimits:\n      nofile: 1048576\n", "nofile"),
        ("    ulimits:\n      memlock: -1\n      nproc: 65535\n", "nproc"),
        # security_opt is Compose's switch for all of a container's confinement: one
        # entry of one form is read, and no value that switches a protection off.
        ('    security_opt: ["seccomp=unconfined"]\n', "security_opt"),
        ('    security_opt: ["apparmor=unconfined"]\n', "security_opt"),
        ('    security_opt: ["label=disable"]\n', "security_opt"),
        ('    security_opt: ["no-new-privileges:false"]\n', "security_opt"),
        ('    security_opt: ["seccomp=/etc/docker/seccomp.json"]\n', "security_opt"),
        ('    security_opt: ["seccomp=./seccomp.json"]\n', "security_opt"),
        ('    security_opt: ["seccomp=./container-files/../seccomp.json"]\n', "security_opt"),
        ('    security_opt: ["seccomp=./container-files/./seccomp.json"]\n', "security_opt"),
        ('    security_opt: ["seccomp=./container-files/"]\n', "security_opt"),
        ('    security_opt: ["seccomp:./container-files/seccomp-io-uring.json"]\n', "security_opt"),
        (
            '    security_opt: ["seccomp=./container-files/seccomp-io-uring.json", "label=disable"]\n',
            "security_opt",
        ),
        ("    security_opt: []\n", "security_opt"),
        ("    security_opt: seccomp=./container-files/seccomp-io-uring.json\n", "security_opt"),
        # The platform's own field for it is gone: Compose's is the one way.
        ("    x-ai-deploy:\n      io_uring: true\n", "io_uring"),
        ("    cap_add: [IPC_LOCK]\n", "cap_add"),
    ],
)
def test_everything_else_of_the_same_kind_is_refused_naming_it(fields: str, names: str) -> None:
    with pytest.raises(AiDeployComposeError) as refused:
        _parse(fields)
    assert names in str(refused.value)


def test_a_compose_file_that_states_either_field_needs_the_newest_plan_format() -> None:
    mounted = (PlanEnvFile(env_file_name_as_rendered="token.txt", container_path="/run/token"),)

    assert deployment_plan_format_version_for((), _parse("")) == BASE_DEPLOYMENT_PLAN_FORMAT_VERSION
    assert (
        deployment_plan_format_version_for(mounted, _parse(""))
        == ENV_FILES_DEPLOYMENT_PLAN_FORMAT_VERSION
    )
    for fields in (
        ASKING,
        "    ulimits:\n      memlock: 1024\n",
        f"    security_opt:\n      - seccomp=./{FILTER_PATH}\n",
    ):
        assert (
            deployment_plan_format_version_for((), _parse(fields))
            == DEPLOYMENT_PLAN_FORMAT_VERSION
        ), fields
        assert (
            deployment_plan_format_version_for(mounted, _parse(fields))
            == DEPLOYMENT_PLAN_FORMAT_VERSION
        ), fields


def test_a_node_that_is_too_old_is_told_what_of_the_deploy_it_cannot_run() -> None:
    newest = what_needs_deployment_plan_format(DEPLOYMENT_PLAN_FORMAT_VERSION, "replica 1")
    env_files = what_needs_deployment_plan_format(
        ENV_FILES_DEPLOYMENT_PLAN_FORMAT_VERSION, "replica 1"
    )

    assert "deploy profile of replica 1" in newest and "security_opt" in newest and "ulimits" in newest
    assert "env files attached to replica 1" in env_files and "security_opt" not in env_files


def test_a_dry_run_names_an_admitted_filter_file_without_its_text() -> None:
    """The filter is a published file of about 18,000 characters: a dry run's answer
    identifies it by its digest, and still shows every other file's text, a filter the
    platform does not admit included."""
    admitted = _plan_file_view(FILTER_PATH, ADMITTED_FILTER)
    changed = _plan_file_view(FILTER_PATH, ADMITTED_FILTER + b" ")

    assert admitted.content is None
    assert admitted.size_bytes == len(ADMITTED_FILTER)
    assert admitted.sha256 == hashlib.sha256(ADMITTED_FILTER).hexdigest()
    assert changed.content == (ADMITTED_FILTER + b" ").decode()
    assert _plan_file_view("compose.yaml", b"services: {}\n").content == "services: {}\n"


def test_a_filter_file_is_admitted_only_byte_for_byte() -> None:
    compose = _parse(ASKING)

    assert seccomp_filter_problems(compose, {FILTER_PATH: ADMITTED_FILTER}) == []
    assert seccomp_filter_problems(_parse(""), {}) == []
    for name, content in {
        "a filter that allows every call": b'{"defaultAction":"SCMP_ACT_ALLOW"}',
        "the admitted filter and one call": ADMITTED_FILTER.replace(
            b'"io_uring_setup"', b'"io_uring_setup", "bpf"'
        ),
        "a trailing space": ADMITTED_FILTER + b" ",
        "an empty file": b"",
    }.items():
        (problem,) = seccomp_filter_problems(compose, {FILTER_PATH: content})
        assert "'engine'" in problem and FILTER_PATH in problem and "not a filter" in problem, name
        assert len(problem) < 700, name
    (missing,) = seccomp_filter_problems(compose, {"container-files/other.json": ADMITTED_FILTER})
    assert "does not have" in missing and FILTER_PATH in missing


_PAIR_ASKING = PAIR_COMPOSE.replace(
    '    expose: ["8080"]\n',
    f'    expose: ["8080"]\n    security_opt:\n      - seccomp=./{FILTER_PATH}\n'
    "    ulimits:\n      memlock: -1\n",
    1,
)


async def test_a_rendered_plan_carries_both_fields_as_the_profile_states_them(catalog) -> None:  # noqa: F811
    assert _PAIR_ASKING != PAIR_COMPOSE
    loaded = await _loaded(catalog, "rtx6k/pair")
    loaded = loaded.model_copy(
        update={
            "compose_bytes": _PAIR_ASKING.encode(),
            "compose_profile": parse_compose_profile(_PAIR_ASKING.encode(), WHERE),
        }
    )

    plan = render_deployment_plan(loaded, (GPU_A, GPU_B), (), WHERE)

    assert plan.deployment_plan_format_version == DEPLOYMENT_PLAN_FORMAT_VERSION
    rendered = yaml.safe_load(plan.files["compose.yaml"])
    assert rendered["services"]["engine"]["ulimits"] == {"memlock": -1}
    assert rendered["services"]["engine"]["security_opt"] == [f"seccomp=./{FILTER_PATH}"]
    assert "ulimits" not in rendered["services"]["helper"]
    assert "security_opt" not in rendered["services"]["helper"]


def _pair_files(filter_content: bytes | None) -> dict[str, bytes]:
    files = {"compose.yaml": _PAIR_ASKING.encode()}
    if filter_content is not None:
        files[FILTER_PATH] = filter_content
    return files


async def test_the_checker_names_each_permission_as_a_hint_with_its_line() -> None:
    report = await check_profile(_pair(**_pair_files(ADMITTED_FILTER)))

    hints = [p for p in report.problems if p.rule_id == "compose.container-permissions"]
    assert {hint.severity for hint in hints} == {Severity.HINT}
    lines = _PAIR_ASKING.splitlines()
    by_field = {lines[hint.line - 1].strip().split(":")[0]: hint for hint in hints}
    assert set(by_field) == {"security_opt", "memlock"}
    assert "'engine'" in by_field["security_opt"].message
    assert "kernel.io_uring_disabled = 0" in by_field["security_opt"].next_step
    assert "any amount of memory" in by_field["memlock"].message
    # A hint changes nothing about whether the profile can be deployed.
    assert "compose.subset" not in {p.rule_id for p in report.problems}


@pytest.mark.parametrize("filter_content", [None, b'{"defaultAction":"SCMP_ACT_ALLOW"}'])
async def test_a_filter_file_a_node_would_refuse_is_an_error_of_the_checker(
    filter_content: bytes | None,
) -> None:
    report = await check_profile(_pair(**_pair_files(filter_content)))

    errors = [
        p
        for p in report.problems
        if p.rule_id == "compose.container-permissions" and p.severity == Severity.ERROR
    ]
    assert len(errors) == 1
    assert FILTER_PATH in errors[0].message
    assert "spec/seccomp" in errors[0].next_step
    assert _PAIR_ASKING.splitlines()[errors[0].line - 1].strip() == "security_opt:"


def _load(files: dict[str, bytes]):
    return loaded_profile_from_files(
        files,
        where=WHERE,
        reference=DeployProfileReference(
            model_catalog_id=None,
            deploy_profile_path="rtx6k/pair",
            model_catalog_revision_id=None,
            deploy_profile_digest="tree-___probe___",
            deploy_profile_display_name=None,
            deploy_profile_display_subtitle=None,
            deploy_profile_display_logo_url=None,
        ),
        model_catalog_revision_id=None,
        profile_directory="rtx6k/pair",
    )


def test_a_profile_with_a_filter_file_a_node_would_refuse_is_not_loaded_for_a_deploy() -> None:
    files = _pair(**_pair_files(b'{"defaultAction":"SCMP_ACT_ALLOW"}'))

    with pytest.raises(DeployProfileError) as refused:
        _load(files)
    assert FILTER_PATH in str(refused.value) and "not a filter" in str(refused.value)

    files[FILTER_PATH] = ADMITTED_FILTER
    loaded = _load(files)
    # Sent to the node although no service mounts the container files.
    assert loaded.container_files[FILTER_PATH] == ADMITTED_FILTER


async def test_a_profile_that_asks_for_nothing_passes_the_rule() -> None:
    report = await check_profile(_pair())

    assert "compose.container-permissions" not in {p.rule_id for p in report.problems}
    assert "compose.container-permissions" in {result.rule_id for result in report.passed}
