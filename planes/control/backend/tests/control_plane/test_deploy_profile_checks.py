"""The deploy profile checker: one registry of rules, errors, warnings and hints
for a profile's files, the rules that passed and the ones that could not run. Nothing it
finds blocks anything; these tests pin what it says and where."""

from __future__ import annotations

from pathlib import Path

import pytest

from control_plane.deploy_profile_checks import (
    CheckReport,
    Severity,
    check_catalog,
    check_profile,
    registered_rules,
)
from control_plane.deploy_profile_checks.registry import (
    _RULES,
    DeployContext,
    RuleScope,
    rule,
)
from control_plane.hardware_catalog import (
    HardwareCatalog,
    hardware_catalog_of,
    parse_hardware_catalog,
)
from tests.control_plane.test_deployment_plans import CHAT_TEMPLATE, PAIR_COMPOSE, PAIR_MARKER
from tests.control_plane.catalog_test_support import DEPLOY_PROFILE_FIXTURES

CATALOG_DIRECTORY = DEPLOY_PROFILE_FIXTURES
HARDWARE_CATALOG_DIRECTORY = Path(__file__).resolve().parents[2] / "hardware-catalog"
GIB = 1 << 30


def _hardware_catalog_from(directory: Path) -> HardwareCatalog:
    return hardware_catalog_of(
        parse_hardware_catalog(
            {
                path.relative_to(directory).as_posix(): path.read_bytes()
                for path in directory.rglob("*")
                if path.is_file()
            }
        )
    )


#: The hardware catalog this release ships: the GPU rules look products up in it.
SHIPPED_HARDWARE_CATALOG = _hardware_catalog_from(HARDWARE_CATALOG_DIRECTORY)


def _pair(**overrides: bytes) -> dict[str, bytes]:
    files = {
        "ai-deploy.yaml": PAIR_MARKER.encode(),
        "compose.yaml": PAIR_COMPOSE.encode(),
        "container-files/chat_template.jinja": CHAT_TEMPLATE,
    }
    files.update(overrides)
    return files


def _rule_ids(report: CheckReport, severity: Severity | None = None) -> set[str]:
    return {
        problem.rule_id
        for problem in report.problems
        if severity is None or problem.severity is severity
    }


async def test_a_sound_profile_passes_every_rule_that_applies() -> None:
    report = await check_profile(_pair(), deploy_profile_path="rtx6k/pair")

    assert report.errors == []
    passed = {result.rule_id for result in report.passed}
    assert {"marker.schema", "compose.subset", "api.gateway-upstreams", "compose.services",
            "compose.weights-roles", "compose.images-pinned", "compose.gpu-count"} <= passed
    # Every rule is accounted for: it found something, passed, or says why it did not run.
    accounted = passed | {result.rule_id for result in report.not_checked} | _rule_ids(report)
    assert accounted == {registered.rule_id for registered in registered_rules()}
    for result in report.not_checked:
        assert result.reason, result.rule_id


async def test_a_tag_only_image_is_an_error_on_a_stable_profile_with_its_line() -> None:
    compose = PAIR_COMPOSE.replace('image: "', 'image: "unpinned/engine:latest" #', 1)
    report = await check_profile(_pair(**{"compose.yaml": compose.encode()}))

    (problem,) = [p for p in report.errors if p.rule_id == "compose.images-pinned"]
    assert problem.file == "compose.yaml"
    assert problem.line is not None
    assert compose.splitlines()[problem.line - 1].strip().startswith("image:")
    assert "has no digest" in problem.message and "stable profile" in problem.message
    assert problem.next_step is not None and "@sha256" in problem.next_step


async def test_a_tag_only_image_is_a_warning_on_a_profile_that_is_not_stable() -> None:
    compose = PAIR_COMPOSE.replace('image: "', 'image: "unpinned/engine:latest" #', 1)
    marker = PAIR_MARKER.replace("maturity: stable", "maturity: experimental")
    report = await check_profile(
        _pair(**{"compose.yaml": compose.encode(), "ai-deploy.yaml": marker.encode()})
    )
    (problem,) = [p for p in report.problems if p.rule_id == "compose.images-pinned"]
    assert problem.severity is Severity.WARNING
    assert "may run different images" in problem.message


async def test_an_unexposed_upstream_and_a_missing_role_are_errors_not_refusals() -> None:
    """The checks a deploy refused on run here as findings; nothing raises."""
    marker = PAIR_MARKER.replace(
        "    container: engine\n    port: 8080",
        "    container: engine\n    port: 9999",
    )
    compose = PAIR_COMPOSE.replace("      weights: model\n", "      weights: draft\n")
    report = await check_profile(
        _pair(**{"compose.yaml": compose.encode(), "ai-deploy.yaml": marker.encode()})
    )

    assert {"api.gateway-upstreams", "compose.weights-roles"} <= _rule_ids(report, Severity.ERROR)
    (problem,) = [p for p in report.problems if p.rule_id == "api.gateway-upstreams"]
    assert "port 9999 of 'engine', which that service does not list in 'expose'" in problem.message


_MULTIPART_SMOKE_TEST = (
    "    smoke_test:\n"
    "      request:\n"
    "        multipart:\n"
    "        - name: file\n"
    "          file: smoke-test/hello.wav\n"
    "          content_type: audio/wav\n"
    "        - name: language\n"
    "          value: en\n"
    "      expect:\n"
    "        status: 200\n"
)


def _multipart_marker() -> str:
    return PAIR_MARKER.replace(
        "  openai:\n    container: engine\n    port: 8080\n",
        "  openai:\n    container: engine\n    port: 8080\n" + _MULTIPART_SMOKE_TEST,
    )


async def test_a_smoke_test_file_in_the_profile_and_small_enough_passes() -> None:
    report = await check_profile(
        _pair(
            **{
                "ai-deploy.yaml": _multipart_marker().encode(),
                "smoke-test/hello.wav": b"RIFF___probe___",
            }
        )
    )
    assert "marker.smoke-test-files" in {result.rule_id for result in report.passed}


async def test_a_smoke_test_file_missing_from_the_profile_is_an_error_with_its_line() -> None:
    marker = _multipart_marker()
    report = await check_profile(_pair(**{"ai-deploy.yaml": marker.encode()}))

    (problem,) = [p for p in report.errors if p.rule_id == "marker.smoke-test-files"]
    assert problem.file == "ai-deploy.yaml"
    assert problem.line is not None
    assert marker.splitlines()[problem.line - 1].strip() == "file: smoke-test/hello.wav"
    assert (
        "api.openai.smoke_test.request.multipart[0].file names the file "
        "'smoke-test/hello.wav', which is not part of the profile's content"
    ) in problem.message


async def test_a_smoke_test_file_over_the_limit_is_an_error_with_its_size() -> None:
    from control_plane.catalog import MAX_CONTAINER_FILE_BYTES

    report = await check_profile(
        _pair(
            **{
                "ai-deploy.yaml": _multipart_marker().encode(),
                "smoke-test/hello.wav": b"x" * (MAX_CONTAINER_FILE_BYTES + 1),
            }
        )
    )
    (problem,) = [p for p in report.errors if p.rule_id == "marker.smoke-test-files"]
    assert problem.line is not None
    assert f"of {MAX_CONTAINER_FILE_BYTES + 1} bytes, more than the {MAX_CONTAINER_FILE_BYTES}" in (
        problem.message
    )


def _marker_with_logo(path: str = "assets/logo.svg") -> bytes:
    return PAIR_MARKER.replace("display:\n", f"display:\n  logo: {path}\n", 1).encode()


_LOGO_SVG = b'<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 1 1"/>\n'


async def test_a_logo_file_in_the_profile_passes() -> None:
    report = await check_profile(
        _pair(**{"ai-deploy.yaml": _marker_with_logo(), "assets/logo.svg": _LOGO_SVG})
    )
    assert "marker.logo-file" in {result.rule_id for result in report.passed}


async def test_a_profile_without_a_logo_does_not_judge_one() -> None:
    report = await check_profile(_pair())
    reasons = {result.rule_id: result.reason for result in report.not_checked}
    assert reasons["marker.logo-file"] == "the profile names no logo"


@pytest.mark.parametrize(
    ("logo_file", "expected"),
    [
        (None, "which is not part of the profile"),
        (b"<html><script>alert(1)</script></html>", "not an SVG, PNG or WebP image"),
        (b"x" * (256 * 1024 + 1), f"of {256 * 1024 + 1} bytes, more than the {256 * 1024}"),
    ],
)
async def test_a_logo_the_card_cannot_show_is_a_warning_with_its_line_and_next_step(
    logo_file: bytes | None, expected: str
) -> None:
    marker = _marker_with_logo()
    files = _pair(**{"ai-deploy.yaml": marker})
    if logo_file is not None:
        files["assets/logo.svg"] = logo_file
    report = await check_profile(files)

    # A logo never makes a profile wrong: a warning, never an error.
    assert "marker.logo-file" not in _rule_ids(report, Severity.ERROR)
    (problem,) = [p for p in report.warnings if p.rule_id == "marker.logo-file"]
    assert problem.file == "ai-deploy.yaml"
    assert problem.line is not None
    assert marker.decode().splitlines()[problem.line - 1].strip() == "logo: assets/logo.svg"
    assert "'assets/logo.svg'" in problem.message and expected in problem.message
    assert problem.next_step is not None and "assets/logo.svg" in problem.next_step


async def test_a_logo_is_not_judged_on_the_files_a_deploy_sends() -> None:
    report = await check_profile(_pair(**{"ai-deploy.yaml": _marker_with_logo()}), whole_profile=False)
    assert "marker.logo-file" in {result.rule_id for result in report.not_checked}


async def test_a_marker_that_does_not_parse_says_so_and_the_rules_that_need_it_do_not_run() -> None:
    report = await check_profile(_pair(**{"ai-deploy.yaml": b"display_name: [unclosed\n"}))

    assert "marker.schema" in _rule_ids(report, Severity.ERROR)
    not_run = {result.rule_id: result.reason for result in report.not_checked}
    assert not_run["api.gateway-upstreams"] == "the marker did not parse"


async def test_a_vllm_chat_profile_without_a_prefix_caching_statement_is_warned_about() -> None:
    marker = PAIR_MARKER.replace(
        "  openai:\n    container: engine\n    port: 8080\n",
        "  openai:\n    container: engine\n    port: 8080\n"
        "    endpoints:\n    - POST /v1/chat/completions\n",
    )
    report = await check_profile(_pair(**{"ai-deploy.yaml": marker.encode()}))

    (warning,) = [p for p in report.warnings if p.rule_id == "engine.prefix-caching"]
    assert "--enable-prefix-caching" in (warning.next_step or "")

    stated = PAIR_COMPOSE.replace("--tensor-parallel-size 2", "--tensor-parallel-size 2 \\\n          --enable-prefix-caching")
    report = await check_profile(
        _pair(**{"ai-deploy.yaml": marker.encode(), "compose.yaml": stated.encode()})
    )
    assert "engine.prefix-caching" not in _rule_ids(report)


async def test_a_rule_that_fails_is_a_defect_of_the_checker_reported_once_and_the_others_still_run(
    monkeypatch: pytest.MonkeyPatch,
) -> None:
    recorded: list[dict] = []

    async def record(**fields):  # type: ignore[no-untyped-def]
        recorded.append(fields)
        return "01a00000-0000-7000-8000-___probe___"

    monkeypatch.setattr(
        "control_plane.error_reports.seed.record_error_report", record
    )
    registered_rules()  # loads the real rules first

    @rule("___probe___.broken", "A rule that fails")
    def broken(_profile, _context: DeployContext):  # type: ignore[no-untyped-def]
        raise KeyError("___probe___ missing key")

    try:
        report = await check_profile(_pair(), deploy_profile_path="rtx6k/pair")
    finally:
        _RULES[:] = [registered for registered in _RULES if registered.rule_id != "___probe___.broken"]

    assert report.error_report_id == "01a00000-0000-7000-8000-___probe___"
    (failed,) = [result for result in report.not_checked if result.rule_id == "___probe___.broken"]
    assert "defect" in (failed.reason or "") and "___probe___ missing key" in (failed.reason or "")
    assert "01a00000-0000-7000-8000-___probe___" in (failed.reason or "")
    assert recorded[0]["domain"] == "deploy-profile-check"
    assert "compose.subset" in {result.rule_id for result in report.passed}


def _passthrough_marker(path_prefix: str) -> str:
    """The pair's marker with one passthrough API under ``path_prefix`` beside its
    OpenAI API."""
    marker = PAIR_MARKER.replace(
        "  openai:\n    container: engine\n    port: 8080\n",
        "  openai:\n    container: engine\n    port: 8080\n"
        "  passthrough:\n"
        f"  - path_prefix: {path_prefix}\n"
        "    container: engine\n    port: 8080\n",
    )
    assert marker != PAIR_MARKER
    return marker


async def test_a_passthrough_path_prefix_without_the_variable_is_warned_about_with_its_line() -> None:
    marker = _passthrough_marker("/shared-ocr")
    report = await check_profile(_pair(**{"ai-deploy.yaml": marker.encode()}))

    (warning,) = [p for p in report.problems if p.rule_id == "api.passthrough-path-variable"]
    assert warning.severity is Severity.WARNING
    assert "the passthrough path_prefix '/shared-ocr' does not name the routing model id" in (
        warning.message
    )
    assert warning.next_step == "start the path_prefix with /{routing_model_id}"
    assert warning.line is not None
    assert marker.splitlines()[warning.line - 1].strip() == "- path_prefix: /shared-ocr"

    named = _passthrough_marker("/{routing_model_id}/ocr")
    report = await check_profile(_pair(**{"ai-deploy.yaml": named.encode()}))
    assert "api.passthrough-path-variable" not in _rule_ids(report)
    assert "api.passthrough-path-variable" in {result.rule_id for result in report.passed}


async def test_a_profile_without_a_passthrough_api_does_not_judge_its_path_prefix() -> None:
    report = await check_profile(_pair())
    reasons = {result.rule_id: result.reason for result in report.not_checked}
    assert reasons["api.passthrough-path-variable"] == "the profile has no passthrough API"


async def test_a_passthrough_path_prefix_under_the_gateways_own_paths_is_an_error() -> None:
    marker = _passthrough_marker("/v1/ocr")
    report = await check_profile(_pair(**{"ai-deploy.yaml": marker.encode()}))
    (problem,) = [p for p in report.errors if p.rule_id == "api.gateway-upstreams"]
    assert "api.passthrough[0] path_prefix '/v1/ocr' starts with '/v1'" in problem.message


async def test_a_container_file_over_the_limit_is_an_error_naming_the_file() -> None:
    from control_plane.catalog import MAX_CONTAINER_FILE_BYTES

    report = await check_profile(
        _pair(**{"container-files/screenshot.png": b"x" * (MAX_CONTAINER_FILE_BYTES + 1)})
    )
    (problem,) = [p for p in report.errors if p.rule_id == "compose.container-files"]
    assert problem.file == "container-files/screenshot.png"
    assert "every file under container-files/ is sent to the inference node" in problem.message


async def test_container_files_are_not_judged_when_the_compose_file_does_not_mount_them() -> None:
    from control_plane.catalog import MAX_CONTAINER_FILE_BYTES

    compose = PAIR_COMPOSE.replace("      - ./container-files:/opt/profile-files:ro\n", "")
    report = await check_profile(
        _pair(
            **{
                "compose.yaml": compose.encode(),
                "container-files/large.bin": b"x" * (MAX_CONTAINER_FILE_BYTES + 1),
            }
        )
    )
    assert "compose.container-files" not in _rule_ids(report)
    assert "compose.container-files" in {result.rule_id for result in report.not_checked}


async def test_a_file_path_too_long_for_object_storage_is_an_error_naming_the_file() -> None:
    """The budget is what is left of an object key's 1024 bytes after the longest
    catalog id and revision id: a file within it always fits, whatever the catalog."""
    from control_plane.document_object_store import (
        CATALOG_FILE_PATH_MAX_BYTES,
        model_catalog_object_key,
    )

    assert CATALOG_FILE_PATH_MAX_BYTES == 864
    longest_key = model_catalog_object_key("a" * 64, "tree-" + "0" * 64, "p" * 864)
    assert len(longest_key.encode()) == 1024

    # The longest file is container-files/chat_template.jinja (35 bytes): a directory
    # that leaves it exactly the budget passes, one byte more fails for it alone.
    longest = "container-files/chat_template.jinja"
    exact = "profiles/" + "d" * (CATALOG_FILE_PATH_MAX_BYTES - len("profiles/") - 1 - len(longest))
    (check,) = await check_catalog(
        {f"{exact}/{name}": data for name, data in _pair().items()}, SHIPPED_HARDWARE_CATALOG
    )
    assert len(f"{exact}/{longest}".encode()) == CATALOG_FILE_PATH_MAX_BYTES
    assert "catalog.path-length" in {result.rule_id for result in check.report.passed}

    (check,) = await check_catalog(
        {f"{exact}d/{name}": data for name, data in _pair().items()}, SHIPPED_HARDWARE_CATALOG
    )
    (problem,) = [p for p in check.report.errors if p.rule_id == "catalog.path-length"]
    assert problem.file == longest
    assert f"more than the {CATALOG_FILE_PATH_MAX_BYTES}" in problem.message
    assert "Shorten" in (problem.next_step or "")


async def test_a_profile_not_read_from_a_catalog_does_not_judge_its_paths() -> None:
    report = await check_profile(_pair())
    reasons = {result.rule_id: result.reason for result in report.not_checked}
    assert "not read from a catalog" in (reasons["catalog.path-length"] or "")


def test_a_rule_id_is_registered_once() -> None:
    registered_rules()
    with pytest.raises(ValueError, match="registered twice"):
        rule("compose.subset", "again")(lambda _profile, _context: [])


async def test_a_deploy_time_check_names_what_it_could_not_see() -> None:
    """A deploy sends the marker, the compose file and the container files, not the
    whole profile: a rule about other files says it did not run, never that it failed."""
    marker = PAIR_MARKER.replace(
        "  openai:\n    container: engine\n    port: 8080\n",
        "  openai:\n    container: engine\n    port: 8080\n"
        "    openapi: api/openai.yaml\n",
    )
    files = _pair(**{"ai-deploy.yaml": marker.encode()})
    whole = await check_profile(files)
    assert "marker.openapi-files" in _rule_ids(whole, Severity.ERROR)

    sent = await check_profile(files, whole_profile=False)
    assert "marker.openapi-files" not in _rule_ids(sent)
    assert "marker.openapi-files" in {result.rule_id for result in sent.not_checked}


def _shipped_catalog_files() -> dict[str, bytes]:
    return {
        path.relative_to(CATALOG_DIRECTORY).as_posix(): path.read_bytes()
        for path in CATALOG_DIRECTORY.rglob("*")
        if path.is_file()
    }


#: Every error the checker reports on the deploy profile fixtures, by profile.
async def test_a_vllm_profile_without_a_start_timeout_is_warned_about_and_stays_deployable() -> None:
    report = await check_profile(_pair())
    (warning,) = [p for p in report.warnings if p.rule_id == "engine.start-timeout"]
    assert "600 s" in warning.message
    assert "VLLM_ENGINE_READY_TIMEOUT_S" in (warning.next_step or "")
    assert report.errors == []

    unreadable = PAIR_COMPOSE.replace(
        "      HELPER_ENDPOINT: http://helper:8090\n",
        '      HELPER_ENDPOINT: http://helper:8090\n      VLLM_ENGINE_READY_TIMEOUT_S: "an hour"\n',
    )
    report = await check_profile(_pair(**{"compose.yaml": unreadable.encode()}))
    (warning,) = [p for p in report.warnings if p.rule_id == "engine.start-timeout"]
    assert "'an hour'" in warning.message

    stated = unreadable.replace('"an hour"', '"3600"')
    report = await check_profile(_pair(**{"compose.yaml": stated.encode()}))
    assert "engine.start-timeout" not in _rule_ids(report)
    assert "engine.start-timeout" in {result.rule_id for result in report.passed}


SHIPPED_ERRORS: dict[str, set[str]] = {}


async def test_the_shipped_catalog_holds_no_error_the_list_does_not_name() -> None:
    """The sweep the external catalog repository runs as `catalog push --dry-run
    --fail-on-error`, here over the files as they are checked in."""
    checks = await check_catalog(_shipped_catalog_files(), SHIPPED_HARDWARE_CATALOG)
    assert len(checks) >= 60
    found = {
        check.deploy_profile_path: _rule_ids(check.report, Severity.ERROR)
        for check in checks
        if check.report.errors
    }
    assert found == SHIPPED_ERRORS, found
    for check in checks:
        assert check.report.error_report_id is None, check.deploy_profile_path


async def test_every_shipped_vllm_chat_profile_states_prefix_caching() -> None:
    """The checker must not warn about missing prefix caching settings."""
    checks = await check_catalog(_shipped_catalog_files(), SHIPPED_HARDWARE_CATALOG)
    warned = [
        check.deploy_profile_path
        for check in checks
        if "engine.prefix-caching" in _rule_ids(check.report, Severity.WARNING)
    ]
    assert warned == []
    checked = [
        check.deploy_profile_path
        for check in checks
        if "engine.prefix-caching" in {result.rule_id for result in check.report.passed}
    ]
    assert len(checked) >= 20



async def test_a_missing_memory_limit_is_judged_only_where_the_engine_can_be_capped() -> None:
    """vLLM can be held to a share of the GPU, so leaving its flag out is a warning;
    llama.cpp has no such setting, so the rule does not judge it and says why."""
    report = await check_profile(_pair())  # the pair's vLLM command names no memory flag
    (finding,) = [p for p in report.problems if p.rule_id == "engine.gpu-memory-limit"]
    assert finding.severity is Severity.WARNING
    assert "--gpu-memory-utilization" in (finding.next_step or "")

    llama = PAIR_MARKER.replace("engine: vllm", "engine: llama.cpp")
    report = await check_profile(_pair(**{"ai-deploy.yaml": llama.encode()}))
    assert "engine.gpu-memory-limit" not in _rule_ids(report)
    reasons = {result.rule_id: result.reason for result in report.not_checked}
    assert "no setting that caps" in (reasons["engine.gpu-memory-limit"] or "")


async def test_a_pytorch_engine_is_held_by_its_allocator_setting() -> None:
    diffusers = PAIR_MARKER.replace("engine: vllm", "engine: diffusers")
    report = await check_profile(_pair(**{"ai-deploy.yaml": diffusers.encode()}))
    (finding,) = [p for p in report.problems if p.rule_id == "engine.gpu-memory-limit"]
    assert "per_process_memory_fraction" in (finding.next_step or "")

    held = PAIR_COMPOSE.replace(
        "      HELPER_ENDPOINT: http://helper:8090\n",
        "      HELPER_ENDPOINT: http://helper:8090\n"
        '      PYTORCH_CUDA_ALLOC_CONF: "expandable_segments:True,per_process_memory_fraction:0.85"\n',
    )
    assert held != PAIR_COMPOSE
    report = await check_profile(
        _pair(**{"ai-deploy.yaml": diffusers.encode(), "compose.yaml": held.encode()})
    )
    assert "engine.gpu-memory-limit" in {result.rule_id for result in report.passed}


async def test_the_shipped_catalog_warns_about_memory_only_where_a_setting_could_fix_it() -> None:
    checks = await check_catalog(_shipped_catalog_files(), SHIPPED_HARDWARE_CATALOG)
    warned = sorted(
        check.deploy_profile_path
        for check in checks
        for problem in check.report.warnings
        if problem.rule_id == "engine.gpu-memory-limit"
    )
    # glm-5-2's launch command is still a placeholder; the PyTorch pipelines set no
    # per_process_memory_fraction yet.
    assert warned == [
        "rtx6k/flux2-dev-bnb4bit",
        "rtx6k/glm-5-2",
        "rtx6k/ltx-2.3",
        "rtx6k/minimax-h3-fp8",
        "rtx6k/z-image-turbo",
    ]


#: The pair's engine with its shell back in the command and no entrypoint.
_SHELL_IN_COMMAND = PAIR_COMPOSE.replace(
    "    entrypoint: [bash, -c]\n    command:\n",
    "    command:\n      - /bin/sh\n      - -c\n",
)


async def test_a_shell_in_the_command_without_an_entrypoint_is_a_warning_with_its_line() -> None:
    assert _SHELL_IN_COMMAND != PAIR_COMPOSE
    report = await check_profile(_pair(**{"compose.yaml": _SHELL_IN_COMMAND.encode()}))

    (problem,) = [p for p in report.problems if p.rule_id == "compose.shell-in-command"]
    assert problem.severity is Severity.WARNING
    assert problem.file == "compose.yaml"
    assert problem.line is not None
    assert _SHELL_IN_COMMAND.splitlines()[problem.line - 1].strip() == "engine:"
    assert "'engine'" in problem.message and "'/bin/sh'" in problem.message
    assert "image's own entrypoint" in problem.message and "vllm serve" in problem.message
    assert problem.next_step is not None
    assert "entrypoint: [/bin/sh, -c]" in problem.next_step


async def test_a_shell_command_with_an_entrypoint_and_a_program_command_are_not_warned() -> None:
    """The pair's engine sets 'entrypoint: [bash, -c]'; its helper's command is a
    program with arguments, which Compose hands to the image's own entrypoint."""
    report = await check_profile(_pair())

    assert "compose.shell-in-command" not in _rule_ids(report)
    assert "compose.shell-in-command" in {result.rule_id for result in report.passed}


async def test_no_shipped_profile_starts_its_command_with_a_shell() -> None:
    checks = await check_catalog(_shipped_catalog_files(), SHIPPED_HARDWARE_CATALOG)
    warned = [
        check.deploy_profile_path
        for check in checks
        if "compose.shell-in-command" in _rule_ids(check.report)
    ]
    assert warned == []


async def test_a_section_without_a_blank_line_before_it_is_a_hint_with_its_line() -> None:
    marker = PAIR_MARKER.replace("\n\napi:", "\napi:")
    report = await check_profile(_pair(**{"ai-deploy.yaml": marker.encode()}))

    (problem,) = [p for p in report.problems if p.rule_id == "marker.section-spacing"]
    assert problem.severity is Severity.HINT
    assert problem.file == "ai-deploy.yaml"
    assert marker.splitlines()[problem.line - 1] == "api:"
    assert "api" in problem.message
    assert problem.next_step is not None and "blank line before `api:`" in problem.next_step
    # A hint only: the rule adds no error and no warning.
    assert "marker.section-spacing" not in _rule_ids(report, Severity.ERROR)
    assert "marker.section-spacing" not in _rule_ids(report, Severity.WARNING)


async def test_the_schema_line_stands_apart_from_the_header() -> None:
    glued = PAIR_MARKER.replace("ai-deploy.schema.json\n\ndisplay:", "ai-deploy.schema.json\ndisplay:")
    assert glued != PAIR_MARKER
    report = await check_profile(_pair(**{"ai-deploy.yaml": glued.encode()}))

    (problem,) = [p for p in report.problems if p.rule_id == "marker.section-spacing"]
    assert problem.severity is Severity.HINT
    assert glued.splitlines()[problem.line - 1].startswith("$schema:")
    assert problem.next_step is not None and "after the `$schema` line" in problem.next_step


async def test_a_comment_directly_above_a_section_belongs_to_it() -> None:
    commented = PAIR_MARKER.replace("\n\napi:", "\n\n# What the gateway serves.\napi:")
    report = await check_profile(_pair(**{"ai-deploy.yaml": commented.encode()}))
    assert "marker.section-spacing" not in _rule_ids(report)

    glued = PAIR_MARKER.replace("\n\napi:", "\n# What the gateway serves.\napi:")
    report = await check_profile(_pair(**{"ai-deploy.yaml": glued.encode()}))
    (problem,) = [p for p in report.problems if p.rule_id == "marker.section-spacing"]
    # The blank line goes above the comment, so the line named is the comment's.
    assert glued.splitlines()[problem.line - 1] == "# What the gateway serves."


async def test_a_nested_key_named_like_a_section_needs_no_blank_line() -> None:
    """`model:` under `weights:` is a key of the weights, not the model section."""
    report = await check_profile(_pair(), deploy_profile_path="rtx6k/pair")
    assert "marker.section-spacing" in {result.rule_id for result in report.passed}


async def test_every_shipped_profile_starts_each_section_after_a_blank_line() -> None:
    checks = await check_catalog(_shipped_catalog_files(), SHIPPED_HARDWARE_CATALOG)
    unspaced = {
        check.deploy_profile_path: sorted(
            problem.line for problem in check.report.problems
            if problem.rule_id == "marker.section-spacing"
        )
        for check in checks
        if "marker.section-spacing" in _rule_ids(check.report)
    }
    assert unspaced == {}, unspaced


# -- the GPU rules: the profile against the hardware catalog and the chosen GPUs -------

#: The pair's vLLM engine held to a share of each GPU.
def _held_to(fraction: str) -> bytes:
    """The pair's engine held to ``fraction`` by SGLang's share, which the deploy runs as
    written, so ``replica.engine-gpu-memory`` judges it (vLLM's share is written at
    deploy from the booking, and not judged)."""
    held = PAIR_COMPOSE.replace(
        "--tensor-parallel-size 2", f"--tensor-parallel-size 2 --mem-fraction-static {fraction}"
    )
    assert held != PAIR_COMPOSE
    return held.encode()


def _problems(report: CheckReport, rule_id: str) -> list:
    return [problem for problem in report.problems if problem.rule_id == rule_id]


async def test_an_engine_taking_what_the_profile_allocates_passes_on_the_catalog_gpu() -> None:
    # 80 GiB of the RTX PRO 6000's 95.6 GiB is 0.837.
    report = await check_profile(
        _pair(**{"compose.yaml": _held_to("0.84")}), hardware_catalog=SHIPPED_HARDWARE_CATALOG
    )
    assert "replica.engine-gpu-memory" in {result.rule_id for result in report.passed}
    assert "hardware.gpu-product" in {result.rule_id for result in report.passed}


async def test_an_engine_taking_other_memory_than_the_profile_allocates_is_a_warning() -> None:
    """The finding the model list counts on the card, in the checker's own report."""
    report = await check_profile(
        _pair(**{"compose.yaml": _held_to("0.95")}), hardware_catalog=SHIPPED_HARDWARE_CATALOG
    )
    (finding,) = _problems(report, "replica.engine-gpu-memory")
    assert finding.severity is Severity.WARNING
    assert finding.file == "compose.yaml"
    assert "take 90.8 GiB of each NVIDIA RTX PRO 6000 Blackwell" in finding.message
    assert "(0.95 of its 95.6 GiB)" in finding.message
    assert "books 80 GiB for the engine on each GPU (hardware.gpu.memory_bytes_per_device)" in (
        finding.message
    )
    assert "crowd out other replicas" in finding.message
    assert "memory_bytes_per_device" in (finding.next_step or "")

    taking_less = await check_profile(
        _pair(**{"compose.yaml": _held_to("0.50")}), hardware_catalog=SHIPPED_HARDWARE_CATALOG
    )
    (finding,) = _problems(taking_less, "replica.engine-gpu-memory")
    assert "stays unused" in finding.message


def _at_1_1_0(marker: str) -> str:
    """A marker written for version 1.1.0 of the format, which defines the two bookings
    and the measured GPU memory."""
    written = marker.replace(
        "https://schemas.onprem.ai/ai-deploy-profiles/v1/ai-deploy.schema.json",
        "https://schemas.onprem.ai/ai-deploy-profiles/v1.1.0/ai-deploy.schema.json",
    )
    assert written != marker
    return written


async def test_an_engine_booking_is_what_the_engine_s_share_is_held_to() -> None:
    """A profile with two bookings: the engine is told 76 GiB (0.795 of the 95.6 GiB GPU),
    the replica holds 80 GiB. The share is judged against the engine booking, so 0.84
    (the hardware booking's share) is now the warning, and 0.795 passes."""
    marker = _at_1_1_0(PAIR_MARKER).replace(
        "  compose: compose.yaml\n",
        f"  compose: compose.yaml\n  engine_memory_booking_bytes_per_device: {76 * GIB}\n",
    ).encode()
    held = await check_profile(
        _pair(**{"ai-deploy.yaml": marker, "compose.yaml": _held_to("0.795")}),
        hardware_catalog=SHIPPED_HARDWARE_CATALOG,
    )
    assert "replica.engine-gpu-memory" in {result.rule_id for result in held.passed}
    at_the_hardware_booking = await check_profile(
        _pair(**{"ai-deploy.yaml": marker, "compose.yaml": _held_to("0.84")}),
        hardware_catalog=SHIPPED_HARDWARE_CATALOG,
    )
    (finding,) = _problems(at_the_hardware_booking, "replica.engine-gpu-memory")
    assert "books 76 GiB for the engine on each GPU" in finding.message
    assert "runtime.engine_memory_booking_bytes_per_device" in finding.message
    assert "runtime.engine_memory_booking_bytes_per_device" in (finding.next_step or "")


async def test_an_engine_booking_not_below_the_hardware_booking_is_a_warning_with_its_line() -> None:
    """The engine takes more than it is told: the replica needs room above the engine
    booking, so the two equal leave none."""
    marker = _at_1_1_0(PAIR_MARKER).replace(
        "  compose: compose.yaml\n",
        f"  compose: compose.yaml\n  engine_memory_booking_bytes_per_device: {80 * GIB}\n",
    )
    report = await check_profile(_pair(**{"ai-deploy.yaml": marker.encode()}))
    (problem,) = [p for p in report.problems if p.rule_id == "runtime.engine-memory-booking"]
    assert problem.severity is Severity.WARNING
    assert problem.line is not None
    assert marker.splitlines()[problem.line - 1].strip().startswith(
        "engine_memory_booking_bytes_per_device:"
    )
    assert "engine booking of 80 GiB" in problem.message
    assert "hardware booking of 80 GiB" in problem.message
    below = marker.replace(
        f"engine_memory_booking_bytes_per_device: {80 * GIB}",
        f"engine_memory_booking_bytes_per_device: {76 * GIB}",
    )
    assert below != marker
    passed = await check_profile(_pair(**{"ai-deploy.yaml": below.encode()}))
    assert "runtime.engine-memory-booking" in {result.rule_id for result in passed.passed}
    without = await check_profile(_pair())
    assert "runtime.engine-memory-booking" in {result.rule_id for result in without.not_checked}


async def test_without_the_hardware_catalog_the_gpu_rules_say_they_did_not_run() -> None:
    report = await check_profile(_pair(**{"compose.yaml": _held_to("0.95")}))
    reasons = {result.rule_id: result.reason for result in report.not_checked}
    assert "without the hardware catalog" in (reasons["hardware.gpu-product"] or "")
    assert "without the hardware catalog" in (reasons["replica.engine-gpu-memory"] or "")


async def test_an_engine_held_to_no_share_is_left_to_the_memory_limit_rule() -> None:
    report = await check_profile(_pair(), hardware_catalog=SHIPPED_HARDWARE_CATALOG)
    reasons = {result.rule_id: result.reason for result in report.not_checked}
    assert "engine.gpu-memory-limit judges that" in (reasons["replica.engine-gpu-memory"] or "")


async def test_a_product_the_hardware_catalog_does_not_list_is_a_hint_that_names_the_update() -> None:
    """The hardware catalog is this release's own, and a model catalog is read by control
    planes of many releases: a profile for a GPU a later release added is correct here.
    A hint, never a warning, and the next step never tells only to change the profile."""
    unlisted = PAIR_MARKER.replace(
        "product: nvidia-rtx-pro-6000-blackwell", "product: nvidia-___probe___"
    )
    report = await check_profile(
        _pair(**{"ai-deploy.yaml": unlisted.encode(), "compose.yaml": _held_to("0.95")}),
        hardware_catalog=SHIPPED_HARDWARE_CATALOG,
    )
    (finding,) = _problems(report, "hardware.gpu-product")
    assert finding.severity == "hint"
    assert "'nvidia-___probe___', a hardware product the hardware catalog of this control plane does not list" in (
        finding.message
    )
    assert "a later release may have added it" in finding.message
    assert "update the control plane" in (finding.next_step or "")
    assert finding.line is not None
    # The memory rule cannot take a share of an unlisted GPU, and says where to look.
    reasons = {result.rule_id: result.reason for result in report.not_checked}
    assert "hardware.gpu-product says why" in (reasons["replica.engine-gpu-memory"] or "")


_MIG_CATALOG = hardware_catalog_of(
    parse_hardware_catalog(
        {
            "nvidia.yaml": (
                "hardware_products:\n"
                "  - hardware_product_id: nvidia-rtx-pro-6000-blackwell\n"
                "    kind: gpu\n"
                "    vendor: nvidia\n"
                "    display_name: ___probe___ GPU\n"
                '    driver_names: ["___probe___ GPU"]\n'
                f"    memory_bytes: {96 * GIB}\n"
                "    nvidia:\n"
                '      cuda_compute_capabilities: ["12.0"]\n'
                "      mig_profiles:\n"
                f"        - {{name: 1g.24gb, memory_bytes: {22 * GIB + 123}, compute_slices: 1, maximum_per_gpu: 4}}\n"
                f"        - {{name: 2g.48gb, memory_bytes: {44 * GIB + 246}, compute_slices: 2, maximum_per_gpu: 2}}\n"
            ).encode()
        }
    )
)


def _on_slice(mig_profile: str) -> bytes:
    # A model on a MIG slice runs on one slice: the schema holds count to 1.
    marker = PAIR_MARKER.replace(
        "    count: 2\n    memory_bytes_per_device: 85899345920\n",
        "    count: 1\n    memory_bytes_per_device: 85899345920\n"
        f"    nvidia:\n      mig_profile: {mig_profile}\n",
    )
    assert marker != PAIR_MARKER
    return marker.encode()


async def test_a_mig_slice_the_product_lists_passes() -> None:
    report = await check_profile(
        _pair(**{"ai-deploy.yaml": _on_slice("1g.24gb")}), hardware_catalog=_MIG_CATALOG
    )
    assert _problems(report, "hardware.gpu-product") == []


async def test_a_mig_slice_the_product_does_not_list_is_a_warning_naming_the_listed_ones() -> None:
    report = await check_profile(
        _pair(**{"ai-deploy.yaml": _on_slice("7g.141gb")}), hardware_catalog=_MIG_CATALOG
    )
    (finding,) = _problems(report, "hardware.gpu-product")
    assert "7g.141gb MIG slice" in finding.message
    assert "it lists: 1g.24gb, 2g.48gb" in finding.message


async def test_the_gpu_count_is_judged_only_on_gpus_a_deploy_chose() -> None:
    report = await check_profile(_pair(), hardware_catalog=SHIPPED_HARDWARE_CATALOG)
    reasons = {result.rule_id: result.reason for result in report.not_checked}
    assert "judged when a replica is deployed" in (reasons["replica.gpu-count"] or "")

    one_gpu = await check_profile(
        _pair(),
        context=DeployContext(gpu_uuids=("GPU-a",), placeholder=False),
        scopes=frozenset({RuleScope.REPLICA}),
    )
    (finding,) = _problems(one_gpu, "replica.gpu-count")
    assert "qualified on 2 nvidia-rtx-pro-6000-blackwell GPU(s)" in finding.message
    assert "but 1 were selected" in finding.message
    assert "exactly 2 GPU(s)" in (finding.next_step or "")

    no_gpu = await check_profile(
        _pair(),
        context=DeployContext(gpu_uuids=(), placeholder=False),
        scopes=frozenset({RuleScope.REPLICA}),
    )
    (finding,) = _problems(no_gpu, "replica.gpu-count")
    assert "no GPU was selected" in finding.message
    assert "compose file has no GPU reservation" in finding.message
    assert finding.next_step == "select 2 GPU(s) for this replica"


async def test_on_chosen_gpus_the_engine_share_is_taken_of_each_gpu_s_own_memory() -> None:
    report = await check_profile(
        _pair(**{"compose.yaml": _held_to("0.84")}),
        context=DeployContext(
            gpu_uuids=("GPU-a", "GPU-b"),
            placeholder=False,
            gpu_total_memory_bytes_by_uuid={"GPU-a": 96 * GIB, "GPU-b": 141 * GIB},
        ),
        scopes=frozenset({RuleScope.REPLICA}),
    )
    (finding,) = _problems(report, "replica.engine-gpu-memory")
    assert "of GPU GPU-b (0.84 of its 141 GiB)" in finding.message


async def test_a_check_of_some_scopes_says_which_rules_it_left_out() -> None:
    report = await check_profile(_pair(), scopes=frozenset({RuleScope.PROFILE}))
    reasons = {result.rule_id: result.reason for result in report.not_checked}
    assert reasons["replica.gpu-count"] == "judged for each replica, on the GPUs it runs on"
    assert reasons["replica.engine-gpu-memory"] == (
        "judged for each replica, on the GPUs it runs on"
    )


async def test_every_shipped_profile_s_engine_takes_what_it_allocates() -> None:
    checks = await check_catalog(_shipped_catalog_files(), SHIPPED_HARDWARE_CATALOG)
    disagreeing = {
        check.deploy_profile_path: [problem.message for problem in check.report.problems]
        for check in checks
        if _problems(check.report, "replica.engine-gpu-memory")
        or _problems(check.report, "hardware.gpu-product")
    }
    assert disagreeing == {}, disagreeing


# -- weights an inference node cannot download --------------------------------------


_PAIR_ONPREM_WEIGHTS = '    model:\n      provider: onprem-ai\n      repository: "org--Pair-Model--model"'
_PAIR_HUGGINGFACE_WEIGHTS = (
    "    model:\n      provider: huggingface\n      repository: org/Pair-Model\n"
    '      revision: "e9b17a517caa151279eeaf05fc973b3a11d9e0f9"'
)


async def test_hugging_face_weights_without_a_file_list_are_a_warning_with_the_next_step() -> None:
    whole_repository = PAIR_MARKER.replace(_PAIR_ONPREM_WEIGHTS, _PAIR_HUGGINGFACE_WEIGHTS)
    assert whole_repository != PAIR_MARKER
    report = await check_profile(_pair(**{"ai-deploy.yaml": whole_repository.encode()}))

    (warning,) = [p for p in report.problems if p.rule_id == "model.weights-file-list"]
    assert warning.severity is Severity.WARNING
    assert (
        "'model' weights (Hugging Face repository org/Pair-Model at the pinned revision) "
        "list no files" in warning.message
    )
    assert "pickle" in warning.message
    assert "list in the 'model' weights exactly the files the engine needs" in (
        warning.next_step or ""
    )
    assert warning.line is not None
    assert whole_repository.splitlines()[warning.line - 1].strip() == "model:"
    # A warning only: the profile still deploys.
    assert report.errors == []


async def test_weights_with_a_file_list_pass_and_without_one_warn_for_both_providers() -> None:
    listed = PAIR_MARKER.replace(
        _PAIR_ONPREM_WEIGHTS,
        _PAIR_HUGGINGFACE_WEIGHTS + "\n      files:\n      - model.safetensors\n      - config.json",
    )
    report = await check_profile(_pair(**{"ai-deploy.yaml": listed.encode()}))
    assert "model.weights-file-list" in {result.rule_id for result in report.passed}

    onprem = await check_profile(_pair())
    (warning,) = [p for p in onprem.problems if p.rule_id == "model.weights-file-list"]
    assert "(OnPrem AI repository org--Pair-Model--model) list no files" in warning.message
    onprem_listed = PAIR_MARKER.replace(
        _PAIR_ONPREM_WEIGHTS,
        _PAIR_ONPREM_WEIGHTS + "\n      files:\n      - model.safetensors\n      - config.json",
    )
    report = await check_profile(_pair(**{"ai-deploy.yaml": onprem_listed.encode()}))
    assert "model.weights-file-list" in {result.rule_id for result in report.passed}

    oci = PAIR_MARKER.replace(
        _PAIR_ONPREM_WEIGHTS,
        '    model:\n      provider: oci\n'
        f'      reference: "registry.example.invalid/___probe___@sha256:{"a" * 64}"',
    )
    report = await check_profile(_pair(**{"ai-deploy.yaml": oci.encode()}))
    reasons = {result.rule_id: result.reason for result in report.not_checked}
    assert reasons["model.weights-file-list"] == (
        "the profile has no Hugging Face or OnPrem AI weights"
    )



async def test_an_empty_file_list_is_a_warning_that_nothing_is_downloaded() -> None:
    empty = PAIR_MARKER.replace(_PAIR_ONPREM_WEIGHTS, _PAIR_ONPREM_WEIGHTS + "\n      files: []")
    assert empty != PAIR_MARKER
    report = await check_profile(_pair(**{"ai-deploy.yaml": empty.encode()}))

    (warning,) = [p for p in report.problems if p.rule_id == "model.weights-file-list"]
    assert warning.severity is Severity.WARNING
    assert (
        "the 'model' weights (OnPrem AI repository org--Pair-Model--model) have an empty "
        "files list, so no file is downloaded" in warning.message
    )
    assert "leave the field out to download every file" in warning.message
    assert warning.line is not None
    assert empty.splitlines()[warning.line - 1].strip() == "model:"
    assert report.errors == []


#: Profiles whose OnPrem AI repository lists as empty in model storage, so no file
#: list can be read from it yet. Each one leaves this list when its directory is
#: published and its profile gets a file list.
SHIPPED_PROFILES_WITHOUT_A_FILE_LIST = [
    "rtx6k/apertus-v1p5-70b-fp8",
    "rtx6k/apertus-v1p5-8b-fp8",
    "rtx6k/gemma-4-26b-a4b-it",
    "rtx6k/gemma-4-26b-a4b-it-bf16",
    "rtx6k/gemma-4-26b-a4b-it-mtp",
    "rtx6k/gemma-4-31b-it-nvfp4-turbo",
    "rtx6k/gemma-4-31b-it-turbo-spec",
    "rtx6k/glm-5-2",
    "rtx6k/glm-5-3-flash-exl3-4bpw",
    "rtx6k/ltx-2.3",
    "rtx6k/qwen3-coder-next-nvfp4",
    "rtx6k/qwen3-coder-next-q6kxl",
    "rtx6k/qwen3-coder-next-q8",
    "rtx6k/qwen35-122b-a10b-mxfp4",
    "rtx6k/qwen35-122b-a10b-q4km",
]


async def test_weights_files_that_run_code_are_one_warning_naming_each_file() -> None:
    listed = PAIR_MARKER.replace(
        _PAIR_ONPREM_WEIGHTS,
        _PAIR_ONPREM_WEIGHTS
        + "\n      files:\n      - model.safetensors\n      - config.json"
        + "\n      - modeling_pair.py\n      - encoding/__pycache__/encoding.cpython-312.pyc"
        + "\n      - training_args.BIN\n      - tokenizer.json",
    )
    assert listed != PAIR_MARKER
    report = await check_profile(_pair(**{"ai-deploy.yaml": listed.encode()}))

    (warning,) = [p for p in report.problems if p.rule_id == "model.weights-executable-files"]
    assert warning.severity is Severity.WARNING
    assert warning.message == (
        "the 'model' weights (OnPrem AI repository org--Pair-Model--model) download 3 files "
        "that can run code on the inference node: modeling_pair.py (Python code); "
        "encoding/__pycache__/encoding.cpython-312.pyc (compiled Python code); "
        "training_args.BIN (a PyTorch pickle file, which runs code when it is loaded)"
    )
    assert "--trust-remote-code" in (warning.next_step or "")
    assert warning.line is not None
    assert listed.splitlines()[warning.line - 1].strip() == "model:"
    # A warning only: the profile still deploys.
    assert report.errors == []


async def test_weights_files_that_are_only_data_pass_the_executable_files_rule() -> None:
    listed = PAIR_MARKER.replace(
        _PAIR_ONPREM_WEIGHTS,
        _PAIR_ONPREM_WEIGHTS
        + "\n      files:\n      - model.safetensors\n      - config.json"
        + "\n      - chat_template.jinja\n      - tokenizer.json\n      - model.gguf",
    )
    report = await check_profile(_pair(**{"ai-deploy.yaml": listed.encode()}))
    assert "model.weights-executable-files" in {result.rule_id for result in report.passed}


async def test_weights_without_a_file_list_are_left_to_the_file_list_rule() -> None:
    report = await check_profile(_pair())
    reasons = {result.rule_id: result.reason for result in report.not_checked}
    assert reasons["model.weights-executable-files"] == (
        "the profile has no Hugging Face or OnPrem AI weights with a file list"
    )
    assert "model.weights-file-list" in _rule_ids(report, Severity.WARNING)


#: Shipped profiles whose weights download files that run code. Each one leaves this
#: list when its file list no longer names them.
SHIPPED_PROFILES_WITH_EXECUTABLE_WEIGHTS_FILES = [
    "h200/nemotron-3-5-super-vl-120b-a12b-nvfp4",
    "rtx6k/cohere-transcribe-03-2026",
    "rtx6k/deepseek-v4-flash-0731-abl",
    "rtx6k/deepseek-v4-flash-dspark",
    "rtx6k/deepseek-v4-flash-dspark-0731",
    "rtx6k/gpt-oss-puzzle-88b",
    "rtx6k/minimax-m25-reap-139b-a10b-nvfp4",
    "rtx6k/nemotron-3-5-super-vl-120b-a12b-nvfp4",
    "rtx6k/nemotron-3-super-120b-a12b-nvfp4",
    "rtx6k/paddleocr-vl",
    "rtx6k/paddleocr-vl-1p6",
]


async def test_the_shipped_profiles_that_download_code_are_the_listed_ones() -> None:
    checks = await check_catalog(_shipped_catalog_files(), SHIPPED_HARDWARE_CATALOG)
    warned = sorted(
        check.deploy_profile_path
        for check in checks
        if "model.weights-executable-files" in _rule_ids(check.report, Severity.WARNING)
    )
    assert warned == SHIPPED_PROFILES_WITH_EXECUTABLE_WEIGHTS_FILES


async def test_every_shipped_weights_entry_lists_its_files() -> None:
    checks = await check_catalog(_shipped_catalog_files(), SHIPPED_HARDWARE_CATALOG)
    warned = sorted(
        check.deploy_profile_path
        for check in checks
        if "model.weights-file-list" in _rule_ids(check.report, Severity.WARNING)
    )
    assert warned == SHIPPED_PROFILES_WITHOUT_A_FILE_LIST


async def test_weights_a_node_cannot_download_are_a_finding_and_the_profile_stays_readable() -> None:
    """OCI weights are defined by the format but not acquirable yet: the checker says
    so, the profile can still be read, and its card lists no weights to download."""
    from control_plane.ai_deploy_profiles import deployment_profile_summary
    from control_plane.deploy_profile_checks import readable_profile

    oci = PAIR_MARKER.replace(
        '    model:\n      provider: onprem-ai\n      repository: "org--Pair-Model--model"',
        '    model:\n      provider: oci\n'
        f'      reference: "registry.example.invalid/___probe___@sha256:{"a" * 64}"',
    )
    assert oci != PAIR_MARKER
    files = _pair(**{"ai-deploy.yaml": oci.encode()})

    report = await check_profile(files)
    (finding,) = [p for p in report.problems if p.rule_id == "model.weights-downloadable"]
    assert finding.severity is Severity.ERROR
    assert "provider 'oci'" in finding.message
    assert "compose.weights-roles" in {result.rule_id for result in report.passed}

    readable = readable_profile(files)
    summary = deployment_profile_summary(
        "rtx6k/pair", readable.document, readable.compose_document, {}
    )
    assert summary["sources"] == []


@pytest.mark.parametrize(
    ("total_gib", "share", "warned"),
    [
        # The pair books 80 GiB per GPU. On a 141 GiB H200 one hundredth is 1.41 GiB:
        # 0.57 of it is 80.37 GiB, 0.37 GiB off -- rounding.
        (141, "0.57", False),
        # 0.58 is 81.78 GiB, 1.78 GiB off -- over the hundredth.
        (141, "0.58", True),
        # 1.78 GiB off was within the old fixed 2 GiB; on a 96 GiB GPU one hundredth is
        # 0.96 GiB, so 0.85 (81.6 GiB, 1.6 GiB off) is a defect.
        (96, "0.85", True),
        # 0.83 of 96 GiB is 79.68 GiB, 0.32 GiB off -- rounding.
        (96, "0.83", False),
    ],
)
async def test_the_engine_memory_tolerance_is_one_hundredth_of_the_gpu(
    total_gib: int, share: str, warned: bool
) -> None:
    report = await check_profile(
        _pair(**{"compose.yaml": _held_to(share)}),
        context=DeployContext(
            gpu_uuids=("GPU-a", "GPU-b"),
            placeholder=False,
            gpu_total_memory_bytes_by_uuid={"GPU-a": total_gib * GIB, "GPU-b": total_gib * GIB},
        ),
        scopes=frozenset({RuleScope.REPLICA}),
    )
    assert bool(_problems(report, "replica.engine-gpu-memory")) is warned


def _measured_marker(breakdown: str, tokens: str = "  measured_kv_cache_tokens_per_replica: 1080000\n") -> str:
    """The pair profile (an 80 GiB hardware booking on each GPU) with a measured peak."""
    return _at_1_1_0(PAIR_MARKER).replace(
        "  compose: compose.yaml\n",
        "  compose: compose.yaml\n  measured_gpu_memory_bytes_per_device:\n" + breakdown + tokens,
    )


#: A peak of 75 GiB: 5 GiB of headroom below the 80 GiB hardware booking.
_PEAK_75_GIB = (
    f"    model_weights: {40 * GIB}\n"
    f"    cuda_graphs: {1 * GIB}\n"
    f"    runtime_overhead: {3 * GIB}\n"
    f"    kv_cache: {31 * GIB}\n"
)


async def test_a_gpu_profile_without_measured_gpu_memory_gets_a_hint_naming_the_skill() -> None:
    report = await check_profile(_pair())
    (problem,) = [
        p for p in report.problems if p.rule_id == "runtime.measured-gpu-memory-missing"
    ]
    assert problem.severity is Severity.HINT
    assert problem.next_step is not None and "measure-gpu-memory" in problem.next_step
    assert "runtime.measured-gpu-memory-sum" in {
        result.rule_id for result in report.not_checked
    }


async def test_a_peak_within_the_hardware_booking_passes() -> None:
    """The parts add up to the peak; headroom below the booking is expected, not a gap."""
    report = await check_profile(
        _pair(**{"ai-deploy.yaml": _measured_marker(_PEAK_75_GIB).encode()})
    )
    passed = {result.rule_id for result in report.passed}
    assert {"runtime.measured-gpu-memory-sum", "runtime.measured-gpu-memory-missing"} <= passed


async def test_a_peak_exactly_at_the_hardware_booking_passes() -> None:
    marker = _measured_marker(
        _PEAK_75_GIB.replace(f"runtime_overhead: {3 * GIB}", f"runtime_overhead: {8 * GIB}")
    )
    report = await check_profile(_pair(**{"ai-deploy.yaml": marker.encode()}))
    assert "runtime.measured-gpu-memory-sum" in {result.rule_id for result in report.passed}


async def test_a_peak_above_the_hardware_booking_is_a_warning_with_its_line_and_the_excess() -> None:
    """A warning, never an error: the deploy books memory_bytes_per_device either way."""
    marker = _measured_marker(
        _PEAK_75_GIB.replace(f"runtime_overhead: {3 * GIB}", f"runtime_overhead: {10 * GIB}")
    )
    report = await check_profile(_pair(**{"ai-deploy.yaml": marker.encode()}))
    (problem,) = [p for p in report.problems if p.rule_id == "runtime.measured-gpu-memory-sum"]
    assert problem.severity is Severity.WARNING
    assert problem.line is not None
    assert marker.splitlines()[problem.line - 1].strip() == "measured_gpu_memory_bytes_per_device:"
    assert "82 GiB" in problem.message and "80 GiB" in problem.message
    assert f"{2 * GIB} bytes more than the hardware booking" in problem.message
    assert problem.next_step is not None
    assert "raise hardware.gpu.memory_bytes_per_device" in problem.next_step


async def test_measured_gpu_memory_on_a_profile_without_a_gpu_is_a_warning() -> None:
    marker = _measured_marker(_PEAK_75_GIB).replace(
        "hardware:\n  gpu:\n    product: nvidia-rtx-pro-6000-blackwell\n    count: 2\n"
        "    memory_bytes_per_device: 85899345920\n",
        "hardware:\n  cpu:\n    architecture: amd64\n",
    )
    report = await check_profile(_pair(**{"ai-deploy.yaml": marker.encode()}))
    (problem,) = [p for p in report.problems if p.rule_id == "runtime.measured-gpu-memory-sum"]
    assert problem.severity is Severity.WARNING
    assert "names no GPU" in problem.message


# -- the format version: newer major, newer minor, unknown fields -----------------------


def _at_version(marker: str, version: str) -> str:
    return marker.replace(
        "https://schemas.onprem.ai/ai-deploy-profiles/v1/ai-deploy.schema.json",
        f"https://schemas.onprem.ai/ai-deploy-profiles/v{version}/ai-deploy.schema.json",
    )


async def test_a_profile_of_a_shipped_version_passes_the_version_rules() -> None:
    report = await check_profile(_pair())
    passed = {result.rule_id for result in report.passed}
    assert {"marker.schema-major", "marker.schema-minor", "marker.unknown-fields"} <= passed


async def test_a_newer_major_version_is_an_error_naming_the_update() -> None:
    marker = _at_version(PAIR_MARKER, "2.0.0")
    report = await check_profile(_pair(**{"ai-deploy.yaml": marker.encode()}))
    (problem,) = [p for p in report.problems if p.rule_id == "marker.schema-major"]
    assert problem.severity is Severity.ERROR
    assert problem.line is not None
    assert marker.splitlines()[problem.line - 1].startswith("$schema:")
    assert "newer major version" in problem.message and "up to 1.2.0" in problem.message
    assert problem.next_step is not None and "Updates page" in problem.next_step


async def test_a_newer_minor_version_is_a_hint_naming_what_it_deploys_without() -> None:
    """It deploys: the fields this control plane does not know are left out, and the
    unknown-fields warning is not raised for them a second time."""
    marker = _at_version(PAIR_MARKER, "1.3.0").replace(
        "  compose: compose.yaml\n", "  compose: compose.yaml\n  warmup_requests: 8\n"
    )
    report = await check_profile(_pair(**{"ai-deploy.yaml": marker.encode()}))
    assert report.errors == []
    (problem,) = [p for p in report.problems if p.rule_id == "marker.schema-minor"]
    assert problem.severity is Severity.HINT
    assert "version 1.3.0" in problem.message and "the 1.2.0 this control plane reads" in problem.message
    assert "runtime.warmup_requests" in problem.message
    assert "marker.unknown-fields" in {result.rule_id for result in report.not_checked}
    assert not [p for p in report.problems if p.rule_id == "marker.unknown-fields"]


async def test_an_unknown_field_of_a_shipped_version_is_a_warning_with_its_line() -> None:
    """Likely a typo: the control plane leaves it out, so the setting has no effect."""
    marker = PAIR_MARKER.replace("  engine: vllm\n", "  engine: vllm\n  enigne_args: --x\n")
    report = await check_profile(_pair(**{"ai-deploy.yaml": marker.encode()}))
    assert "marker.schema" in {result.rule_id for result in report.passed}
    (problem,) = [p for p in report.problems if p.rule_id == "marker.unknown-fields"]
    assert problem.severity is Severity.WARNING
    assert problem.line is not None
    assert marker.splitlines()[problem.line - 1].strip().startswith("enigne_args:")
    assert "runtime.enigne_args is not a field of version 1.0.0" in problem.message
    assert problem.next_step is not None and "misspelled" in problem.next_step


async def test_a_1_1_0_field_in_a_1_0_0_profile_is_an_unknown_field() -> None:
    """The profile names the released version, so the field is not one of its fields:
    the author raises $schema to the version that defines it."""
    marker = PAIR_MARKER.replace(
        "  compose: compose.yaml\n",
        f"  compose: compose.yaml\n  engine_memory_booking_bytes_per_device: {76 * GIB}\n",
    )
    report = await check_profile(_pair(**{"ai-deploy.yaml": marker.encode()}))
    (problem,) = [p for p in report.problems if p.rule_id == "marker.unknown-fields"]
    assert "runtime.engine_memory_booking_bytes_per_device" in problem.message
    assert problem.next_step is not None
    assert "set $schema to https://schemas.onprem.ai/ai-deploy-profiles/v1.1.0/" in problem.next_step


async def test_an_unknown_field_names_the_oldest_version_that_defines_it() -> None:
    """A profile names the oldest version that defines every field it uses: a 1.0.0
    profile that declares ``ocr`` is told 1.2.0, the version that added it."""
    marker = PAIR_MARKER.replace("  capabilities:\n", "  capabilities:\n    ocr: true\n")
    assert marker != PAIR_MARKER
    report = await check_profile(_pair(**{"ai-deploy.yaml": marker.encode()}))
    (problem,) = [p for p in report.problems if p.rule_id == "marker.unknown-fields"]
    assert "model.capabilities.ocr" in problem.message
    assert problem.next_step is not None
    assert "set $schema to https://schemas.onprem.ai/ai-deploy-profiles/v1.2.0/" in problem.next_step


def _vllm_held_to(fraction: str) -> bytes:
    """The pair's vLLM engine with --gpu-memory-utilization, which the deploy writes."""
    held = PAIR_COMPOSE.replace(
        "--tensor-parallel-size 2", f"--tensor-parallel-size 2 --gpu-memory-utilization {fraction}"
    )
    assert held != PAIR_COMPOSE
    return held.encode()


async def test_a_share_the_deploy_writes_differently_is_a_hint_and_not_judged() -> None:
    """vLLM's share is replaced at deploy from the booking: where the written value is
    another amount, the hint says so and names the value to keep there;
    replica.engine-gpu-memory does not judge the written value."""
    held = _vllm_held_to("0.95")
    report = await check_profile(
        _pair(**{"compose.yaml": held}), hardware_catalog=SHIPPED_HARDWARE_CATALOG
    )

    (hint,) = _problems(report, "engine.gpu-memory-share-written")
    assert hint.severity is Severity.HINT
    assert "--gpu-memory-utilization is replaced at deploy" in hint.message
    assert "hardware.gpu.memory_bytes_per_device" in hint.message
    assert hint.line is not None and "--gpu-memory-utilization" in held.decode().splitlines()[hint.line - 1]
    # 80 GiB of the RTX PRO 6000's 95.6 GiB, rounded down: the value to keep there.
    assert "keep --gpu-memory-utilization in the compose file and set it to 0.83" in (
        hint.next_step or ""
    )
    assert "Do not remove it" in (hint.next_step or "")
    assert not _problems(report, "replica.engine-gpu-memory")


async def test_a_written_share_that_already_says_the_booking_is_not_a_hint() -> None:
    """The compose file says what the engine runs with: nothing to change, so the hint
    does not fire, and removing the flag (which brings engine.gpu-memory-limit) is never
    suggested by a finding that cannot be cleared."""
    report = await check_profile(
        _pair(**{"compose.yaml": _vllm_held_to("0.83")}), hardware_catalog=SHIPPED_HARDWARE_CATALOG
    )
    assert not _problems(report, "engine.gpu-memory-share-written")
    assert "engine.gpu-memory-share-written" in {result.rule_id for result in report.passed}
    assert not _problems(report, "engine.gpu-memory-limit")


async def test_the_written_share_is_compared_with_the_engine_booking_when_the_profile_states_one() -> None:
    """76 GiB of 95.6 GiB is 0.79: the hardware booking's 0.83 is now the hint."""
    marker = _at_1_1_0(PAIR_MARKER).replace(
        "  compose: compose.yaml\n",
        f"  compose: compose.yaml\n  engine_memory_booking_bytes_per_device: {76 * GIB}\n",
    ).encode()
    at_hardware = await check_profile(
        _pair(**{"ai-deploy.yaml": marker, "compose.yaml": _vllm_held_to("0.83")}),
        hardware_catalog=SHIPPED_HARDWARE_CATALOG,
    )
    (hint,) = _problems(at_hardware, "engine.gpu-memory-share-written")
    assert "the engine booking (runtime.engine_memory_booking_bytes_per_device)" in hint.message
    assert "set it to 0.79" in (hint.next_step or "")
    at_engine = await check_profile(
        _pair(**{"ai-deploy.yaml": marker, "compose.yaml": _vllm_held_to("0.79")}),
        hardware_catalog=SHIPPED_HARDWARE_CATALOG,
    )
    assert not _problems(at_engine, "engine.gpu-memory-share-written")


async def test_without_the_hardware_catalog_the_hint_names_the_amounts_not_a_number() -> None:
    report = await check_profile(_pair(**{"compose.yaml": _vllm_held_to("0.83")}))
    (hint,) = _problems(report, "engine.gpu-memory-share-written")
    assert "set it to that amount over the GPU's memory" in (hint.next_step or "")


#: The GPU memory rules whose next step changes the profile, and the change each next
#: step asks for, applied to the pair. Following a next step must clear its finding and
#: raise no other finding of these rules: a pair of rules pulling in opposite directions
#: leaves an author, or an agent, with a finding no profile can clear.
_GPU_MEMORY_RULES = (
    "engine.gpu-memory-limit",
    "engine.gpu-memory-share-written",
    "engine.gpu-memory-share-computed",
    "engine.kv-cache-size-fixed",
    "replica.engine-gpu-memory",
    "runtime.engine-memory-booking",
)


def _suggested_value(next_step: str) -> str:
    import re

    match = re.search(r"set it to (\d+\.\d+)|: (\d+\.\d+) on each", next_step)
    assert match is not None, next_step
    return match.group(1) or match.group(2)


@pytest.mark.parametrize(
    ("finding_rule", "compose"),
    [
        ("engine.gpu-memory-limit", PAIR_COMPOSE.encode()),
        ("engine.gpu-memory-share-written", _vllm_held_to("0.95")),
        ("engine.gpu-memory-share-written", _vllm_held_to("0.50")),
    ],
    ids=["no-flag", "flag-above-booking", "flag-below-booking"],
)
async def test_following_a_gpu_memory_next_step_clears_it_and_raises_no_other(
    finding_rule: str, compose: bytes
) -> None:
    before = await check_profile(
        _pair(**{"compose.yaml": compose}), hardware_catalog=SHIPPED_HARDWARE_CATALOG
    )
    (finding,) = _problems(before, finding_rule)
    value = _suggested_value(finding.next_step or "")

    followed = await check_profile(
        _pair(**{"compose.yaml": _vllm_held_to(value)}), hardware_catalog=SHIPPED_HARDWARE_CATALOG
    )

    raised = {problem.rule_id for problem in followed.problems} & set(_GPU_MEMORY_RULES)
    assert raised == set(), (finding_rule, value, followed.problems)


async def test_removing_a_written_share_is_a_warning_so_no_next_step_asks_for_it() -> None:
    """The deploy replaces only a setting that is there: without the flag the engine is
    held to nothing. No GPU memory next step may read as "remove the flag"."""
    removed = await check_profile(_pair(), hardware_catalog=SHIPPED_HARDWARE_CATALOG)
    assert _problems(removed, "engine.gpu-memory-limit")
    for compose in (_vllm_held_to("0.95"), _vllm_held_to("0.50")):
        report = await check_profile(
            _pair(**{"compose.yaml": compose}), hardware_catalog=SHIPPED_HARDWARE_CATALOG
        )
        for problem in report.problems:
            if problem.rule_id in _GPU_MEMORY_RULES:
                assert "not in the compose file" not in (problem.next_step or ""), problem


async def test_a_kv_cache_size_fixed_apart_from_the_booking_is_a_warning() -> None:
    for option, words in (
        ("--max-total-tokens 32768", "booked for the model stays unused"),
        ("--kv-cache-memory-bytes 21474836480", "ignore --gpu-memory-utilization"),
    ):
        fixed = PAIR_COMPOSE.replace(
            "--tensor-parallel-size 2", f"--tensor-parallel-size 2 {option}"
        ).encode()
        report = await check_profile(_pair(**{"compose.yaml": fixed}))

        (warning,) = _problems(report, "engine.kv-cache-size-fixed")
        assert warning.severity is Severity.WARNING
        assert words in warning.message
        assert "runtime.engine_memory_booking_bytes_per_device" in (warning.next_step or "")


def _with_engine(engine: str, options: str) -> dict[str, bytes]:
    """The pair as a chat profile of ``engine``, with ``options`` in its command."""
    marker = PAIR_MARKER.replace("engine: vllm", f"engine: {engine}").replace(
        "  openai:\n    container: engine\n    port: 8080\n",
        "  openai:\n    container: engine\n    port: 8080\n"
        "    endpoints:\n    - POST /v1/chat/completions\n",
    )
    compose = PAIR_COMPOSE.replace(
        "--tensor-parallel-size 2", f"--tensor-parallel-size 2 {options}".rstrip()
    )
    return {"ai-deploy.yaml": marker.encode(), "compose.yaml": compose.encode()}


@pytest.mark.parametrize(
    ("engine", "options", "words"),
    [
        ("sglang", "", "add --enable-metrics"),
        ("vllm", "--disable-log-stats", "remove --disable-log-stats"),
    ],
)
async def test_an_engine_started_without_metrics_is_warned_about(
    engine: str, options: str, words: str
) -> None:
    report = await check_profile(_pair(**_with_engine(engine, options)))

    (warning,) = _problems(report, "engine.metrics")
    assert warning.severity is Severity.WARNING
    assert "prefix cache" in warning.message
    assert words in (warning.next_step or "")


@pytest.mark.parametrize(("engine", "options"), [("sglang", "--enable-metrics"), ("vllm", "")])
async def test_an_engine_started_with_metrics_passes(engine: str, options: str) -> None:
    report = await check_profile(_pair(**_with_engine(engine, options)))
    assert "engine.metrics" in {result.rule_id for result in report.passed}


@pytest.mark.parametrize(
    ("engine", "flag"),
    [("sglang", "--enable-cache-report"), ("vllm", "--enable-prompt-tokens-details")],
)
async def test_an_engine_whose_answers_state_no_cached_tokens_is_a_hint(
    engine: str, flag: str
) -> None:
    report = await check_profile(_pair(**_with_engine(engine, "")))
    (hint,) = _problems(report, "engine.cached-tokens-reported")
    assert hint.severity is Severity.HINT
    assert f"add {flag}" in (hint.next_step or "")

    report = await check_profile(_pair(**_with_engine(engine, flag)))
    assert not _problems(report, "engine.cached-tokens-reported")


async def test_an_engine_without_these_options_is_not_judged_on_its_metrics() -> None:
    report = await check_profile(_pair(**_with_engine("llama.cpp", "")))
    reasons = {result.rule_id: result.reason for result in report.not_checked}
    assert {"engine.metrics", "engine.cached-tokens-reported"} <= set(reasons)


async def test_a_command_without_a_kv_cache_dtype_is_a_hint_naming_the_engines_value() -> None:
    report = await check_profile(_pair())  # the pair's vLLM command names no KV cache type

    (hint,) = _problems(report, "engine.kv-cache-dtype")
    assert hint.severity is Severity.HINT
    assert hint.file == "compose.yaml"
    assert PAIR_COMPOSE.splitlines()[(hint.line or 0) - 1].strip() == "command:"
    assert "does not name the KV cache's type, so the engine chooses it" in hint.message
    assert "write --kv-cache-dtype fp8;" in (hint.next_step or "")
    assert "Never write auto and never leave the option out" in (hint.next_step or "")

    sglang = PAIR_MARKER.replace("engine: vllm", "engine: sglang")
    report = await check_profile(_pair(**{"ai-deploy.yaml": sglang.encode()}))
    (hint,) = _problems(report, "engine.kv-cache-dtype")
    assert "write --kv-cache-dtype fp8_e4m3;" in (hint.next_step or "")


@pytest.mark.parametrize(
    "option",
    [
        "--kv-cache-dtype fp8",
        "--kv-cache-dtype=fp8_e4m3",
        "--kv-cache-dtype fp8_ds_mla",
        "--kv-cache-dtype bfloat16",
        "--kv-cache-dtype=float16",
        "--kv-cache-dtype 'bf16'",
    ],
)
async def test_a_named_kv_cache_dtype_passes_whatever_its_width(option: str) -> None:
    stated = PAIR_COMPOSE.replace(
        "--tensor-parallel-size 2", f"--tensor-parallel-size 2 {option}"
    ).encode()
    report = await check_profile(_pair(**{"compose.yaml": stated}))

    assert "engine.kv-cache-dtype" in {result.rule_id for result in report.passed}


@pytest.mark.parametrize(
    "option", ["--kv-cache-dtype auto", "--kv-cache-dtype=auto", "--kv-cache-dtype 'AUTO'"]
)
async def test_a_kv_cache_dtype_left_to_the_engine_is_a_hint_that_asks_for_a_named_type(
    option: str,
) -> None:
    stated = PAIR_COMPOSE.replace(
        "--tensor-parallel-size 2", f"--tensor-parallel-size 2 {option}"
    ).encode()
    report = await check_profile(_pair(**{"compose.yaml": stated}))

    (hint,) = _problems(report, "engine.kv-cache-dtype")
    assert hint.severity is Severity.HINT
    assert "sets the KV cache's type to auto, so the engine chooses it" in hint.message
    assert "write --kv-cache-dtype fp8;" in (hint.next_step or "")
    assert "name the 16-bit type itself (--kv-cache-dtype bfloat16)" in (hint.next_step or "")
    assert "Never write auto and never leave the option out" in (hint.next_step or "")
    assert "--kv-cache-dtype" in stated.decode().splitlines()[(hint.line or 0) - 1]

    sglang = PAIR_MARKER.replace("engine: vllm", "engine: sglang")
    report = await check_profile(
        _pair(**{"ai-deploy.yaml": sglang.encode(), "compose.yaml": stated})
    )
    (hint,) = _problems(report, "engine.kv-cache-dtype")
    assert "write --kv-cache-dtype fp8_e4m3;" in (hint.next_step or "")


async def test_a_kv_cache_dtype_of_auto_in_a_comment_is_not_counted() -> None:
    commented = PAIR_COMPOSE.replace(
        "--tensor-parallel-size 2",
        "--tensor-parallel-size 2 --kv-cache-dtype bfloat16\n        # --kv-cache-dtype auto",
    ).encode()
    report = await check_profile(_pair(**{"compose.yaml": commented}))

    assert "engine.kv-cache-dtype" in {result.rule_id for result in report.passed}


async def test_a_kv_cache_dtype_in_a_comment_or_an_engine_without_it_is_not_counted() -> None:
    commented = PAIR_COMPOSE.replace(
        "--tensor-parallel-size 2", "--tensor-parallel-size 2\n        # --kv-cache-dtype fp8"
    ).encode()
    report = await check_profile(_pair(**{"compose.yaml": commented}))
    assert _problems(report, "engine.kv-cache-dtype")

    llama = PAIR_MARKER.replace("engine: vllm", "engine: llama.cpp")
    report = await check_profile(_pair(**{"ai-deploy.yaml": llama.encode()}))
    reasons = {result.rule_id: result.reason for result in report.not_checked}
    assert reasons["engine.kv-cache-dtype"] == "the llama.cpp engine has no --kv-cache-dtype option"


async def test_a_kv_cache_option_in_a_comment_is_not_warned() -> None:
    commented = PAIR_COMPOSE.replace(
        "--tensor-parallel-size 2", "--tensor-parallel-size 2\n        # --max-total-tokens 32768"
    ).encode()
    report = await check_profile(_pair(**{"compose.yaml": commented}))

    assert not _problems(report, "engine.kv-cache-size-fixed")


async def test_every_shipped_vllm_share_is_written_and_reads_back_as_written() -> None:
    """The writer replaces exactly what the reader reads: written into each shipped
    profile that the deploy writes, the share reads back unchanged."""
    import yaml

    from control_plane.ai_deploy_compose import parse_compose_profile
    from control_plane.gpu_memory_allocation import (
        deploy_writes_engine_memory_share,
        engine_gpu_memory_fraction,
        write_engine_memory_share,
    )

    written = 0
    for path in sorted(CATALOG_DIRECTORY.glob("*/*/compose.yaml")):
        compose = yaml.safe_load(path.read_bytes())
        if not deploy_writes_engine_memory_share(compose):
            continue
        written += 1
        assert write_engine_memory_share(compose, 0.1234)
        reread = parse_compose_profile(yaml.safe_dump(compose).encode(), str(path))
        assert engine_gpu_memory_fraction(reread) == pytest.approx(0.1234), path
    assert written >= 40


async def test_a_share_computed_by_an_expression_is_a_warning() -> None:
    computed = PAIR_COMPOSE.replace(
        "vllm serve /models/model \\",
        "python3 -c \"LLM('/m', gpu_memory_utilization=float(os.environ['U']))\" \\",
    ).encode()
    assert computed != PAIR_COMPOSE.encode()
    report = await check_profile(_pair(**{"compose.yaml": computed}))

    (warning,) = _problems(report, "engine.gpu-memory-share-computed")
    assert warning.severity is Severity.WARNING
    assert "gpu_memory_utilization=" in warning.message


# -- a label's value of a later release: read as no value, never a refusal ---------------


async def test_a_maturity_of_a_later_release_deploys_and_is_a_hint_naming_the_update() -> None:
    """A model catalog is read by control planes of many releases. ``display.maturity`` is
    a label that gates nothing, so a value a later release added must not make an older
    control plane refuse the profile: it reads the profile without the label."""
    import yaml

    from control_plane.ai_deploy_profiles import parse_ai_deploy_profile

    marker = _at_version(PAIR_MARKER, "1.3.0").replace("maturity: stable", "maturity: certified")
    document = parse_ai_deploy_profile(yaml.safe_load(marker))
    assert document.display.maturity is None

    report = await check_profile(_pair(**{"ai-deploy.yaml": marker.encode()}))
    assert report.errors == []
    assert "marker.schema" in {result.rule_id for result in report.passed}
    (problem,) = [p for p in report.problems if p.rule_id == "marker.schema-minor"]
    assert problem.severity is Severity.HINT
    assert "display.maturity ('certified', a value this control plane does not know)" in problem.message
    assert problem.next_step is not None and "update the control plane" in problem.next_step
    # The warning for a misspelt value is not raised for a profile of a newer version.
    assert "marker.unknown-values" in {result.rule_id for result in report.not_checked}
    assert not [p for p in report.problems if p.rule_id == "marker.unknown-values"]


async def test_a_maturity_its_own_version_does_not_list_deploys_with_a_warning_at_its_line() -> None:
    """Likely misspelt: the profile still deploys, read without the label, and its author
    is told where."""
    marker = PAIR_MARKER.replace("maturity: stable", "maturity: stabel")
    report = await check_profile(_pair(**{"ai-deploy.yaml": marker.encode()}))
    assert report.errors == []
    (problem,) = [p for p in report.problems if p.rule_id == "marker.unknown-values"]
    assert problem.severity is Severity.WARNING
    assert problem.line is not None
    assert marker.splitlines()[problem.line - 1].strip() == "maturity: stabel"
    assert "display.maturity is 'stabel'" in problem.message and "deploys the same" in problem.message
    assert problem.next_step is not None and "misspelt" in problem.next_step


async def test_a_maturity_that_is_not_text_and_a_value_the_control_plane_must_act_on_stay_refused() -> None:
    """Only a label that gates nothing is read as no value. A weights provider the control
    plane cannot download from has nothing it could leave out: it stays a refusal."""
    not_text = PAIR_MARKER.replace("maturity: stable", "maturity: 3")
    report = await check_profile(_pair(**{"ai-deploy.yaml": not_text.encode()}))
    assert [p.rule_id for p in report.errors] == ["marker.schema"]

    assert "provider: huggingface" in PAIR_MARKER or "provider: onprem-ai" in PAIR_MARKER
    other_provider = PAIR_MARKER.replace("provider: huggingface", "provider: torrent").replace(
        "provider: onprem-ai", "provider: torrent"
    )
    report = await check_profile(_pair(**{"ai-deploy.yaml": other_provider.encode()}))
    assert "marker.schema" in {p.rule_id for p in report.errors}
