"""Rules about the marker (``ai-deploy.yaml``) and the files it references."""

from __future__ import annotations

import posixpath
import re

import yaml

from control_plane.ai_deploy_profiles import (
    AiDeployHuggingFaceWeights,
    AiDeployOnpremAiWeights,
    benchmark_file_read_as_shipped_version,
    decision_capability_mismatch,
    weights_problems,
    local_openapi_paths,
    smoke_test_file_references,
)
from control_plane.ai_deploy_schema import (
    AI_DEPLOY_SCHEMA_IDS_BY_VERSION,
    AiDeploySchemaError,
    AiDeploySchemaVersion,
    read_schema_version,
    unknown_profile_fields,
    unknown_profile_values,
    version_words,
)
from control_plane.deploy_profile_checks.profile_files import ProfileFiles, line_of
from control_plane.deploy_profile_checks.registry import (
    DeployContext,
    RuleNotApplicable,
    rule,
)
from control_plane.deploy_profile_checks.report import Problem, Severity
from control_plane.catalog import MAX_CONTAINER_FILE_BYTES
from control_plane.deploy_profile_logos import MAX_LOGO_BYTES, logo_problem
from control_plane.deploy_profile_benchmarks import (
    benchmark_file_paths,
    read_benchmark_files,
    agentic_benchmark_problems,
    read_agentic_benchmark_files,
    read_decision_benchmark_files,
    read_embedding_benchmark_files,
    read_ocr_benchmark_files,
)


def _marker_file(profile: ProfileFiles) -> str:
    return profile.marker_path or "ai-deploy.yaml"


@rule("marker.schema", "The marker matches the schema it declares")
def marker_matches_schema(profile: ProfileFiles, _context: DeployContext) -> list[Problem]:
    if profile.marker_error is None:
        return []
    return [
        Problem(
            rule_id="marker.schema",
            severity=Severity.ERROR,
            file=profile.marker_path,
            line=None,
            message=profile.marker_error,
            next_step=None,
        )
    ]


@rule("marker.decisions", "The decisions capability and the decision endpoints agree")
def decisions_agree(profile: ProfileFiles, _context: DeployContext) -> list[Problem]:
    if profile.document is None:
        raise RuleNotApplicable("the marker did not parse")
    mismatch = decision_capability_mismatch(profile.document)
    if mismatch is None:
        return []
    return [
        Problem(
            rule_id="marker.decisions",
            severity=Severity.ERROR,
            file=_marker_file(profile),
            line=None,
            message=mismatch,
            next_step=None,
        )
    ]


@rule("model.weights-downloadable", "Every weights entry is one an inference node can download")
def weights_downloadable(profile: ProfileFiles, _context: DeployContext) -> list[Problem]:
    if profile.document is None:
        raise RuleNotApplicable("the marker did not parse")
    return [
        Problem(
            rule_id="model.weights-downloadable",
            severity=Severity.ERROR,
            file=_marker_file(profile),
            line=line_of(profile.marker_text, r"^\s*weights:"),
            message=message,
            next_step=None,
        )
        for message in weights_problems(profile.document)
    ]


@rule("model.weights-file-list", "Every weights entry lists the files it downloads")
def weights_file_list(profile: ProfileFiles, _context: DeployContext) -> list[Problem]:
    """A Hugging Face or OnPrem AI entry without ``files`` downloads every file of the
    repository. That works, and stays allowed for convenience, but the profile then runs
    whatever the repository holds: extra pickle files (which run code when loaded),
    custom Python modules, scripts and files nobody reviewed. A list names exactly what
    reaches the inference node. An empty list selects no files at all, which is almost
    certainly a mistake: the model then has no weights to load."""
    if profile.document is None:
        raise RuleNotApplicable("the marker did not parse")
    listable_weights = {
        role: weight
        for role, weight in profile.document.model.weights.items()
        if isinstance(weight, AiDeployHuggingFaceWeights | AiDeployOnpremAiWeights)
    }
    if not listable_weights:
        raise RuleNotApplicable("the profile has no Hugging Face or OnPrem AI weights")
    problems: list[Problem] = []
    for role, weight in listable_weights.items():
        if weight.files is None:
            message = (
                f"the {role!r} weights ({_weights_source_words(weight)}) list no files, so "
                "every file of it is downloaded; it works, but the inference node then "
                "holds and may load files nobody reviewed, such as pickle weights that run "
                "code when loaded or custom Python modules"
            )
        elif not weight.files:
            message = (
                f"the {role!r} weights ({_weights_source_words(weight)}) have an empty files "
                "list, so no file is downloaded and the engine finds no weights to load; "
                "leave the field out to download every file"
            )
        else:
            continue
        problems.append(
            Problem(
                rule_id="model.weights-file-list",
                severity=Severity.WARNING,
                file=_marker_file(profile),
                line=_weights_role_line(profile.marker_text, role),
                message=message,
                next_step=(
                    f"list in the {role!r} weights exactly the files the engine needs "
                    "(weights, config, tokenizer and the like)"
                ),
            )
        )
    return problems


#: File extensions of weights files that run code, with what each is, in the words the
#: warning uses. Python modules run when an engine started with ``--trust-remote-code``
#: imports them; native libraries, scripts and executables run when anything loads or
#: starts them; pickle files run code when they are loaded, whatever loads them.
EXECUTABLE_WEIGHTS_FILE_KINDS: dict[str, str] = {
    ".py": "Python code",
    ".pyc": "compiled Python code",
    ".pyo": "compiled Python code",
    ".pyd": "a native Python extension",
    ".so": "a native library",
    ".dll": "a native library",
    ".dylib": "a native library",
    ".exe": "an executable",
    ".sh": "a shell script",
    ".bash": "a shell script",
    ".bat": "a Windows script",
    ".cmd": "a Windows script",
    ".ps1": "a PowerShell script",
    ".js": "JavaScript code",
    ".mjs": "JavaScript code",
    ".jar": "Java code",
    ".whl": "a Python package",
    ".pkl": "a pickle file, which runs code when it is loaded",
    ".pickle": "a pickle file, which runs code when it is loaded",
    ".pt": "a PyTorch pickle file, which runs code when it is loaded",
    ".pth": "a PyTorch pickle file, which runs code when it is loaded",
    ".bin": "a PyTorch pickle file, which runs code when it is loaded",
    ".ckpt": "a pickle checkpoint, which runs code when it is loaded",
}


def executable_weights_files(files: list[str]) -> list[tuple[str, str]]:
    """The listed paths whose extension marks a file that runs code, each with what it
    is, in the list's order. The extension is compared without regard to case."""
    found: list[tuple[str, str]] = []
    for path in files:
        extension = posixpath.splitext(path)[1].lower()
        kind = EXECUTABLE_WEIGHTS_FILE_KINDS.get(extension)
        if kind is not None:
            found.append((path, kind))
    return found


@rule(
    "model.weights-executable-files",
    "No weights entry downloads files that run code",
)
def weights_executable_files(profile: ProfileFiles, _context: DeployContext) -> list[Problem]:
    """A weights entry's ``files`` names what reaches the inference node. Model weights,
    configuration and tokenizer files are data; a Python module, a native library, a
    script or a pickle file is code. The engine runs Python modules when it is started
    with ``--trust-remote-code`` and the configuration names them; a pickle file runs
    code as soon as it is loaded. A model the engine supports needs none of them, so each
    one is a file somebody has to review, or leave out. One warning per weights entry,
    naming every such file. An entry without a list is ``model.weights-file-list``'s
    finding: what it downloads is not known here."""
    if profile.document is None:
        raise RuleNotApplicable("the marker did not parse")
    listed_weights = {
        role: weight
        for role, weight in profile.document.model.weights.items()
        if isinstance(weight, AiDeployHuggingFaceWeights | AiDeployOnpremAiWeights) and weight.files
    }
    if not listed_weights:
        raise RuleNotApplicable(
            "the profile has no Hugging Face or OnPrem AI weights with a file list"
        )
    problems: list[Problem] = []
    for role, weight in listed_weights.items():
        found = executable_weights_files(weight.files or [])
        if not found:
            continue
        named = "; ".join(f"{path} ({kind})" for path, kind in found)
        problems.append(
            Problem(
                rule_id="model.weights-executable-files",
                severity=Severity.WARNING,
                file=_marker_file(profile),
                line=_weights_role_line(profile.marker_text, role),
                message=(
                    f"the {role!r} weights ({_weights_source_words(weight)}) download "
                    f"{len(found)} file{'s' if len(found) != 1 else ''} that can run code on "
                    f"the inference node: {named}"
                ),
                next_step=(
                    f"remove from the {role!r} weights' files every one the engine does not "
                    "need (an engine that supports the model's architecture needs no Python "
                    "file and runs without --trust-remote-code); review each one that stays"
                ),
            )
        )
    return problems


def _weights_source_words(weight: AiDeployHuggingFaceWeights | AiDeployOnpremAiWeights) -> str:
    if isinstance(weight, AiDeployHuggingFaceWeights):
        return f"Hugging Face repository {weight.repository} at the pinned revision"
    return f"OnPrem AI repository {weight.repository}"


def _weights_role_line(marker_text: str | None, role: str) -> int | None:
    """The line of ``<role>:`` under ``weights:``, or of ``weights:`` when not found."""
    weights_line = line_of(marker_text, r"^\s*weights:")
    if marker_text is None or weights_line is None:
        return weights_line
    lines = marker_text.splitlines()
    role_pattern = re.compile(rf"^[ \t]+{re.escape(role)}:[ \t]*$")
    for index in range(weights_line, len(lines)):
        if role_pattern.match(lines[index]):
            return index + 1
    return weights_line


@rule("marker.openapi-files", "Every local OpenAPI document the API names is in the profile")
def openapi_files_exist(profile: ProfileFiles, _context: DeployContext) -> list[Problem]:
    if profile.document is None:
        raise RuleNotApplicable("the marker did not parse")
    if not profile.whole_profile:
        raise RuleNotApplicable(
            "only the files a deploy sends were checked; the OpenAPI documents are not "
            "among them"
        )
    return [
        Problem(
            rule_id="marker.openapi-files",
            severity=Severity.ERROR,
            file=_marker_file(profile),
            line=None,
            message=(
                f"the API's openapi reference {path!r} names a file that is not "
                "part of the profile's content; a local OpenAPI document ships under "
                "the profile's api/ directory"
            ),
            next_step=None,
        )
        for path in local_openapi_paths(profile.document)
        if posixpath.normpath(path) not in profile.files
    ]


@rule(
    "marker.smoke-test-files",
    "Every file a smoke test's multipart form sends is in the profile and small enough",
)
def smoke_test_files_exist_and_fit(
    profile: ProfileFiles, _context: DeployContext
) -> list[Problem]:
    if profile.document is None:
        raise RuleNotApplicable("the marker did not parse")
    if not profile.whole_profile:
        raise RuleNotApplicable(
            "only the files a deploy sends were checked; the smoke test's files are not "
            "among them"
        )
    problems: list[Problem] = []
    for reference in smoke_test_file_references(profile.document):
        line = line_of(
            profile.marker_text,
            rf"^\s*-?\s*file:\s*[\"']?{re.escape(reference.path)}[\"']?\s*$",
        )
        content = profile.files.get(posixpath.normpath(reference.path))
        if content is None:
            problems.append(
                Problem(
                    rule_id="marker.smoke-test-files",
                    severity=Severity.ERROR,
                    file=_marker_file(profile),
                    line=line,
                    message=(
                        f"{reference.location} names the file {reference.path!r}, which "
                        "is not part of the profile's content; a file the smoke test "
                        "sends ships in the profile directory"
                    ),
                    next_step=None,
                )
            )
        elif len(content) > MAX_CONTAINER_FILE_BYTES:
            problems.append(
                Problem(
                    rule_id="marker.smoke-test-files",
                    severity=Severity.ERROR,
                    file=_marker_file(profile),
                    line=line,
                    message=(
                        f"{reference.location} names the file {reference.path!r} of "
                        f"{len(content)} bytes, more than the {MAX_CONTAINER_FILE_BYTES} a "
                        "smoke test sends; use a shorter sample"
                    ),
                    next_step=None,
                )
            )
    return problems


@rule("marker.logo-file", "The logo display.logo names is in the profile and can be shown")
def logo_file_can_be_shown(profile: ProfileFiles, _context: DeployContext) -> list[Problem]:
    """The card draws the logo from the profile's own file. A logo that cannot be shown
    is a warning, never an error: the model runs the same, and the card shows its
    empty tile instead."""
    if profile.document is None:
        raise RuleNotApplicable("the marker did not parse")
    logo_path = profile.document.display.logo
    if logo_path is None:
        raise RuleNotApplicable("the profile names no logo")
    if not profile.whole_profile:
        raise RuleNotApplicable(
            "only the files a deploy sends were checked; the logo is not among them"
        )
    problem = logo_problem(logo_path, profile.files.get(logo_path))
    if problem is None:
        return []
    return [
        Problem(
            rule_id="marker.logo-file",
            severity=Severity.WARNING,
            file=_marker_file(profile),
            line=line_of(profile.marker_text, r"^\s*logo:"),
            message=problem,
            next_step=(
                f"put an SVG, PNG or WebP image of at most {MAX_LOGO_BYTES // 1024} KiB at "
                f"{logo_path!r} in the profile directory (by convention assets/logo.svg), "
                "or leave display.logo out"
            ),
        )
    ]


#: The marker's sections that start on a blank line, so each reads as its own block:
#: the schema line on its own, the header (display), and then one
#: section per concern.
SPACED_SECTIONS = ("hardware", "runtime", "api", "model")
SCHEMA_KEY = "$schema"


@rule("marker.section-spacing", "Each section of the marker starts after a blank line")
def sections_start_after_a_blank_line(
    profile: ProfileFiles, _context: DeployContext
) -> list[Problem]:
    """A readability convention, not a rule of YAML: a blank line after the `$schema`
    line, and one before each top-level section. A comment block directly above a
    section belongs to it, so the blank line goes above the comment."""
    if profile.marker_text is None:
        raise RuleNotApplicable("the marker could not be read")
    lines = profile.marker_text.splitlines()
    problems: list[Problem] = []
    for index, text in enumerate(lines):
        if text[:1].isspace() or ":" not in text:
            continue
        key = text.split(":", 1)[0]
        if key == SCHEMA_KEY:
            following = index + 1
            if following < len(lines) and lines[following].strip() != "":
                problems.append(
                    Problem(
                        rule_id="marker.section-spacing",
                        severity=Severity.HINT,
                        file=_marker_file(profile),
                        line=index + 1,
                        message="the line after `$schema` is not a blank line",
                        next_step=(
                            "add a blank line after the `$schema` line, so the schema "
                            "stands apart from the profile's header"
                        ),
                    )
                )
            continue
        if key not in SPACED_SECTIONS:
            continue
        above = index - 1
        while above >= 0 and lines[above].startswith("#"):
            above -= 1
        if above < 0 or lines[above].strip() == "":
            continue
        problems.append(
            Problem(
                rule_id="marker.section-spacing",
                severity=Severity.HINT,
                file=_marker_file(profile),
                line=above + 2,
                message=f"the {key} section starts directly after the line above it",
                next_step=(
                    f"add a blank line before `{key}:` (above its comment, if it has "
                    "one), so each section of the profile starts visibly"
                ),
            )
        )
    return problems


def _schema_line(profile: ProfileFiles) -> int | None:
    return line_of(profile.marker_text, r"^\$schema:")


def _version_of(profile: ProfileFiles) -> AiDeploySchemaVersion | None:
    """The marker's schema version, or None when its $schema cannot be read (the
    ``marker.schema`` rule reports why)."""
    try:
        return read_schema_version(profile.marker_document)
    except AiDeploySchemaError:
        return None


def _field_line(text: str | None, parts: tuple[str | int, ...]) -> int | None:
    """The 1-based line of the key at ``parts`` in the marker's YAML, or None."""
    if text is None:
        return None
    try:
        node = yaml.compose(text, Loader=yaml.SafeLoader)
    except yaml.YAMLError:
        return None
    line: int | None = None
    for part in parts:
        if isinstance(part, int) and isinstance(node, yaml.SequenceNode) and part < len(node.value):
            node = node.value[part]
            line = node.start_mark.line + 1
            continue
        if not isinstance(node, yaml.MappingNode):
            return line
        for key_node, value_node in node.value:
            if isinstance(key_node, yaml.ScalarNode) and key_node.value == part:
                line = key_node.start_mark.line + 1
                node = value_node
                break
        else:
            return line
    return line


@rule("marker.schema-major", "The control plane reads the profile's format version")
def schema_major(profile: ProfileFiles, _context: DeployContext) -> list[Problem]:
    """An error: a profile of a newer major version is refused (``marker.schema`` says
    so too, with the reason); this rule names the next step."""
    if profile.marker_document is None:
        raise RuleNotApplicable("the marker did not parse")
    try:
        read_schema_version(profile.marker_document)
    except AiDeploySchemaError as error:
        declared = profile.marker_document.get("$schema")
        newest = max(AI_DEPLOY_SCHEMA_IDS_BY_VERSION)
        if "newer major version" not in str(error):
            raise RuleNotApplicable(
                "the profile does not name a format version this rule can compare "
                "(marker.schema says why)"
            ) from error
        return [
            Problem(
                rule_id="marker.schema-major",
                severity=Severity.ERROR,
                file=_marker_file(profile),
                line=_schema_line(profile),
                message=(
                    f"the profile is written for {declared}, a newer major version of the "
                    "deploy profile format than this control plane reads (up to "
                    f"{version_words(newest)}), so it cannot be deployed here"
                ),
                next_step=(
                    "update the control plane on the Updates page, or deploy a "
                    "version of the profile written for this control plane's format"
                ),
            )
        ]
    return []


@rule("marker.schema-minor", "The profile's format version is one this control plane ships")
def schema_minor(profile: ProfileFiles, _context: DeployContext) -> list[Problem]:
    """A hint: a newer minor version deploys, without the fields this control plane
    does not know yet (``marker.unknown-fields`` is not raised for them)."""
    if profile.marker_document is None:
        raise RuleNotApplicable("the marker did not parse")
    version = _version_of(profile)
    if version is None:
        raise RuleNotApplicable("the profile's format version cannot be read (marker.schema says why)")
    if version.declared_version <= version.validated_version:
        return []
    unknown = unknown_profile_fields(profile.marker_document, version.validated_schema_id)
    unknown_values = unknown_profile_values(profile.marker_document, version.validated_schema_id)
    left_out = (
        "it deploys without what those fields do: " + ", ".join(field.path for field in unknown)
        if unknown
        else "it uses no field this control plane does not know, so it deploys in full"
    )
    if unknown_values:
        left_out += "; it reads as having no value: " + ", ".join(
            f"{value.path} ({value.value!r}, a value this control plane does not know)" for value in unknown_values
        )
    return [
        Problem(
            rule_id="marker.schema-minor",
            # A hint, not a warning: a profile of a later release is correct, and the fix is the update.
            severity=Severity.HINT,
            file=_marker_file(profile),
            line=_schema_line(profile),
            message=(
                f"the profile is written for version {version_words(version.declared_version)} "
                "of the deploy profile format, newer than the "
                f"{version_words(version.validated_version)} this control plane reads; "
                f"{left_out}"
            ),
            next_step="update the control plane on the Updates page to read the whole profile",
        )
    ]


@rule("marker.unknown-fields", "Every field of the profile is one its format version defines")
def unknown_fields(profile: ProfileFiles, _context: DeployContext) -> list[Problem]:
    """A warning, never an error: the control plane leaves an unknown field out and
    deploys the rest. In a profile of a version this control plane reads, an unknown
    field is likely a typo; in a profile of a newer minor version, it is likely a field
    of that version, which ``marker.schema-minor`` reports instead."""
    if profile.marker_document is None:
        raise RuleNotApplicable("the marker did not parse")
    version = _version_of(profile)
    if version is None:
        raise RuleNotApplicable("the profile's format version cannot be read (marker.schema says why)")
    if version.declared_version > version.validated_version:
        raise RuleNotApplicable(
            "the profile is written for a newer format version; marker.schema-minor names "
            "the fields this control plane does not know"
        )
    # Each unknown field's oldest version that defines it: the version the profile
    # names (a profile names the oldest version that defines every field it uses).
    later_versions = sorted(
        candidate
        for candidate in AI_DEPLOY_SCHEMA_IDS_BY_VERSION
        if candidate[0] == version.validated_version[0] and candidate > version.validated_version
    )
    unknown_by_version = {
        candidate: {
            field.parts
            for field in unknown_profile_fields(
                profile.marker_document, AI_DEPLOY_SCHEMA_IDS_BY_VERSION[candidate]
            )
        }
        for candidate in later_versions
    }
    problems: list[Problem] = []
    for field in unknown_profile_fields(profile.marker_document, version.validated_schema_id):
        defining = next(
            (candidate for candidate in later_versions if field.parts not in unknown_by_version[candidate]),
            None,
        )
        if defining is not None:
            next_step = (
                f"{field.path} is a field of a newer version of the format: set $schema to "
                f"{AI_DEPLOY_SCHEMA_IDS_BY_VERSION[defining]}, after checking that every "
                "control plane that reads this catalog reads that version"
            )
        else:
            next_step = (
                "correct its name if it is misspelled (the schema's fields are listed in "
                "the format's documentation), or remove it"
            )
        problems.append(
            Problem(
                rule_id="marker.unknown-fields",
                severity=Severity.WARNING,
                file=_marker_file(profile),
                line=_field_line(profile.marker_text, field.parts),
                message=(
                    f"{field.path} is not a field of version "
                    f"{version_words(version.validated_version)} of the deploy profile "
                    "format, so the control plane leaves it out and it has no effect"
                ),
                next_step=next_step,
            )
        )
    return problems


@rule("marker.unknown-values", "Every label of the profile has a value its format version lists")
def unknown_values(profile: ProfileFiles, _context: DeployContext) -> list[Problem]:
    """A label that gates nothing (``display.maturity``) with a value its format version
    does not list is read as having no value, and the profile deploys: never an error.
    In a profile of a version this control plane reads, the value is likely misspelt, so
    its author gets a warning; in a profile of a newer minor version, it is likely a
    value of that version, which ``marker.schema-minor`` reports instead, as a hint."""
    if profile.marker_document is None:
        raise RuleNotApplicable("the marker did not parse")
    version = _version_of(profile)
    if version is None:
        raise RuleNotApplicable("the profile's format version cannot be read (marker.schema says why)")
    if version.declared_version > version.validated_version:
        raise RuleNotApplicable(
            "the profile is written for a newer format version; marker.schema-minor names "
            "the values this control plane does not know"
        )
    return [
        Problem(
            rule_id="marker.unknown-values",
            # A warning only here, in a profile of a version this release ships: the value is misspelt.
            # A value of a later release is marker.schema-minor's hint (see RuleNotApplicable above).
            severity=Severity.WARNING,
            file=_marker_file(profile),
            line=_field_line(profile.marker_text, value.parts),
            message=(
                f"{value.path} is {value.value!r}, which version "
                f"{version_words(version.validated_version)} of the deploy profile format does not "
                "list, so the control plane reads the profile as having none; the profile deploys the same"
            ),
            next_step=(
                "correct the value if it is misspelt (the format's documentation lists the values); if "
                "it is a value of a newer version of the format, set $schema to that version"
            ),
        )
        for value in unknown_profile_values(profile.marker_document, version.validated_schema_id)
    ]


@rule("benchmark.file-schema", "Every benchmark file under benchmarks/ matches its schema")
def benchmark_files_match_their_schema(profile: ProfileFiles, _context: DeployContext) -> list[Problem]:
    """A benchmark file that does not read is left off the card. It is a warning, never
    an error: the model runs the same; only its figures are missing."""
    if not profile.whole_profile:
        raise RuleNotApplicable(
            "only the files a deploy sends were checked; the benchmark files are not among them"
        )
    _benchmarks, unreadable = read_benchmark_files(profile.files)
    _embedding_benchmarks, unreadable_embeddings = read_embedding_benchmark_files(profile.files)
    _ocr_benchmarks, unreadable_ocr = read_ocr_benchmark_files(profile.files)
    _decision_benchmarks, unreadable_decisions = read_decision_benchmark_files(profile.files)
    _agentic_benchmarks, unreadable_agentic = read_agentic_benchmark_files(profile.files)
    # A file in a format of a later release is not broken: benchmark.file-of-a-later-release
    # reports it, as a hint.
    unreadable = [problem for problem in unreadable if problem.schema_of_a_later_release is None]
    return [
        Problem(
            rule_id="benchmark.file-schema",
            # A warning only for a broken file; a file of a later release is filtered out above (a hint).
            severity=Severity.WARNING,
            file=problem.path,
            line=None,
            message=problem.reason,
            next_step=(
                "correct the file against the schema it names (https://schemas.onprem.ai/"
                "ai-deploy-profiles/v1.1.0/benchmark.schema.json for text generation, .../v1.0.0/"
                "embedding-benchmark.schema.json for embeddings, .../v1.1.0/ocr-benchmark.schema.json for "
                "OCR, .../v1.0.0/decision-benchmark.schema.json for decisions, .../v1.0.0/agentic-benchmark.schema.json "
                "for agentic benchmarks), or copy a text generation, embeddings, OCR or decision benchmark file "
                "from a replica benchmark (POST /api/v1/inference-services/replicas/benchmark/get) as it is; "
                "an agentic benchmark file comes from its agentic benchmark run, never from a replica benchmark"
            ),
        )
        for problem in [*unreadable, *unreadable_embeddings, *unreadable_ocr, *unreadable_decisions, *unreadable_agentic]
    ]


@rule("benchmark.file-of-a-later-release", "A benchmark file of a later release is read as far as this control plane can")
def benchmark_files_of_a_later_release(profile: ProfileFiles, _context: DeployContext) -> list[Problem]:
    """A catalog is read by control planes of many releases, so a card may hold a
    benchmark file whose format a later release added. Nothing is wrong with that file
    and nobody has to change it: a hint, never a warning, and the next step is the
    update, never the file.

    A newer minor version of a kind this control plane ships is read with the newest
    version it ships, without the fields that version does not define: the card shows
    its figures, and the hint names what was left out. A kind or a major version this
    control plane does not ship cannot be read: the card leaves the file out."""
    if not profile.whole_profile:
        raise RuleNotApplicable(
            "only the files a deploy sends were checked; the benchmark files are not among them"
        )
    _benchmarks, unreadable = read_benchmark_files(profile.files)
    problems = [
        Problem(
            rule_id="benchmark.file-of-a-later-release",
            # A hint, not a warning: the file is correct, an older release only cannot read it yet.
            severity=Severity.HINT,
            file=problem.path,
            line=None,
            message=(
                f"{problem.reason}. Nothing is wrong with the file. The model deploys and runs the "
                "same; only this file's figures are not shown here"
            ),
            next_step="update the control plane on the Updates page to show this file's figures; do not change the file",
        )
        for problem in unreadable
        if problem.schema_of_a_later_release is not None
    ]
    for path in benchmark_file_paths(profile.files):
        read_as = benchmark_file_read_as_shipped_version(profile.files[path])
        if read_as is None:
            continue
        left_out = (
            "its figures are shown without what this control plane does not know: "
            + ", ".join(read_as.fields_left_out)
            if read_as.fields_left_out
            else "it uses no field this control plane does not know, so all its figures are shown"
        )
        problems.append(
            Problem(
                rule_id="benchmark.file-of-a-later-release",
                # A hint, not a warning: the file is correct and it is read; only newer fields are left out.
                severity=Severity.HINT,
                file=path,
                line=None,
                message=(
                    f"{path} is written for version {version_words(read_as.declared_version)} of its "
                    f"benchmark file format, newer than the {version_words(read_as.validated_version)} "
                    f"this control plane reads. Nothing is wrong with the file; {left_out}"
                ),
                next_step="update the control plane on the Updates page to show all of this file; do not change the file",
            )
        )
    return problems


@rule("benchmark.ocr-answer-converter", "The OCR answer converter can be handed to the checker")
def ocr_answer_converter_can_be_used(profile: ProfileFiles, _context: DeployContext) -> list[Problem]:
    """A profile may hold benchmarks/ocr-answer-to-markdown.py, which an OCR benchmark's
    checker runs on every page's answer. A file that is too large, not UTF-8, not Python,
    or without the function the checker calls refuses the benchmark's start or leaves
    its full pass without accuracy. A warning, never an error: the model runs the same."""
    import ast

    from control_plane.replica_benchmarks.domain import (
        OCR_ANSWER_CONVERTER_PATH,
        OcrAnswerConverterProblem,
        ocr_answer_converter_of,
    )

    if not profile.whole_profile:
        raise RuleNotApplicable(
            "only the files a deploy sends were checked; the benchmark files are not among them"
        )
    if OCR_ANSWER_CONVERTER_PATH not in profile.files:
        raise RuleNotApplicable(f"the profile has no {OCR_ANSWER_CONVERTER_PATH}")
    next_step = (
        f"make {OCR_ANSWER_CONVERTER_PATH} a UTF-8 Python file of at most 64 KiB that defines "
        "to_markdown(answer: str) -> str at its top level, or remove the file to score the model's "
        "answers as they are"
    )

    def problem(message: str, line: int | None = None) -> list[Problem]:
        return [
            Problem(
                rule_id="benchmark.ocr-answer-converter",
                severity=Severity.WARNING,
                file=OCR_ANSWER_CONVERTER_PATH,
                line=line,
                message=message,
                next_step=next_step,
            )
        ]

    try:
        source = ocr_answer_converter_of(profile.files)
    except OcrAnswerConverterProblem as unusable:
        return problem(str(unusable))
    try:
        tree = ast.parse(source or "")
    except SyntaxError as error:
        return problem(f"the file is not Python a checker can load: {error.msg}", error.lineno)
    defined = [node for node in tree.body if isinstance(node, ast.FunctionDef) and node.name == "to_markdown"]
    if not defined:
        return problem("the file defines no function to_markdown at its top level, the one the checker calls")
    if len(defined[0].args.args) + len(defined[0].args.posonlyargs) < 1:
        return problem("to_markdown takes no argument; the checker calls it with one page's answer", defined[0].lineno)
    return []


@rule("benchmark.ocr-prompt", "The OCR prompt can be sent with every page")
def ocr_prompt_can_be_used(profile: ProfileFiles, _context: DeployContext) -> list[Problem]:
    """A profile may hold benchmarks/ocr-prompt.txt, the text an OCR benchmark sends after
    every page image. A file that is too long, not UTF-8 or empty refuses the benchmark's
    start. A warning, never an error: the model runs the same."""
    from control_plane.replica_benchmarks.domain import OCR_PROMPT_PATH, OcrPromptProblem, ocr_prompt_of

    if not profile.whole_profile:
        raise RuleNotApplicable(
            "only the files a deploy sends were checked; the benchmark files are not among them"
        )
    if OCR_PROMPT_PATH not in profile.files:
        raise RuleNotApplicable(f"the profile has no {OCR_PROMPT_PATH}")
    try:
        ocr_prompt_of(profile.files)
    except OcrPromptProblem as unusable:
        return [
            Problem(
                rule_id="benchmark.ocr-prompt",
                # A warning: the file is the profile author's own and it is wrong, so a benchmark cannot start.
                severity=Severity.WARNING,
                file=OCR_PROMPT_PATH,
                line=None,
                message=str(unusable),
                next_step=(
                    f"make {OCR_PROMPT_PATH} a UTF-8 text file of at most 4 KiB with the text the model needs "
                    "after a page image, or remove the file to send the page image alone"
                ),
            )
        ]
    return []


@rule("benchmark.agentic-task-lines", "Every agentic benchmark result has one task line per attempt of each task")
def agentic_benchmark_results_have_one_line_per_attempt(profile: ProfileFiles, _context: DeployContext) -> list[Problem]:
    """An agentic benchmark's figures are computed from its task lines, and its pass rate
    is taken over tasks_total x attempts_per_task: a missing line counts as a failed
    attempt, an extra one is counted too. A warning, never an error: the model runs the
    same. The catalog listing carries the same problems beside the file's figures."""
    return _agentic_benchmark_problems(profile, "benchmark.agentic-task-lines")


@rule("benchmark.agentic-task-groups", "Every task group of an agentic benchmark is in one of its radar groups")
def agentic_task_groups_are_in_a_radar_group(profile: ProfileFiles, _context: DeployContext) -> list[Problem]:
    """A benchmark with radar groups (Terminal-Bench's five topic groups) takes every task
    category into one of them. A category the table does not name is drawn as an axis of
    its own and named here, never dropped. A warning, never an error: the model runs the
    same. The catalog listing carries the same problems beside the file's figures."""
    return _agentic_benchmark_problems(profile, "benchmark.agentic-task-groups")


def _agentic_benchmark_problems(profile: ProfileFiles, rule_id: str) -> list[Problem]:
    """The problems of one rule in the profile's agentic benchmark files, as
    ``agentic_benchmark_problems`` words them."""
    if not profile.whole_profile:
        raise RuleNotApplicable(
            "only the files a deploy sends were checked; the benchmark files are not among them"
        )
    agentic_benchmarks, _unreadable = read_agentic_benchmark_files(profile.files)
    return [
        Problem(
            rule_id=problem.rule_id,
            severity=Severity.WARNING,
            file=path,
            line=None,
            message=problem.message,
            next_step=problem.next_step,
        )
        for path, benchmark in agentic_benchmarks
        for problem in agentic_benchmark_problems(benchmark)
        if problem.rule_id == rule_id
    ]


@rule("benchmark.series-length", "Every series of a benchmark result has one value per level")
def benchmark_series_have_one_value_per_level(profile: ProfileFiles, _context: DeployContext) -> list[Problem]:
    """A series shorter or longer than the levels puts values at the wrong concurrency in
    a chart. A warning, never an error: the model runs the same."""
    if not profile.whole_profile:
        raise RuleNotApplicable(
            "only the files a deploy sends were checked; the benchmark files are not among them"
        )
    benchmarks, _unreadable = read_benchmark_files(profile.files)
    embedding_benchmarks, _unreadable_embeddings = read_embedding_benchmark_files(profile.files)
    ocr_benchmarks, _unreadable_ocr = read_ocr_benchmark_files(profile.files)
    decision_benchmarks, _unreadable_decisions = read_decision_benchmark_files(profile.files)
    results = (
        [(path, result) for path, benchmark in benchmarks for result in benchmark.results]
        + [(path, result) for path, benchmark in embedding_benchmarks for result in benchmark.results]
        + [(path, result) for path, benchmark in ocr_benchmarks for result in benchmark.results]
        + [(path, result) for path, benchmark in decision_benchmarks for result in benchmark.results]
    )
    problems: list[Problem] = []
    for path, result in results:
        for series in result.levels.series_of_other_length():
            problems.append(
                Problem(
                    rule_id="benchmark.series-length",
                    severity=Severity.WARNING,
                    file=path,
                    line=None,
                    message=(
                        f"{result.workload}: {series} has {len(getattr(result.levels, series))} "
                        f"values for {len(result.levels.concurrency)} levels"
                    ),
                    next_step="give the series one value per level, in the order of concurrency, with null where a level measured none",
                )
            )
    return problems
