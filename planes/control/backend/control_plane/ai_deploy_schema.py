"""The ai-deploy profile JSON Schema: the one definition of a valid profile.

Every profile document names the schema it is written against in ``$schema``, by ID. The
schemas ship inside this package under ``json_schemas/``, at the path the ID names below
``https://schemas.onprem.ai/`` -- so the control plane never fetches a schema over the
network, and the directory can be published as-is once that host exists.

The format is versioned by semantic version in the ID
(``.../ai-deploy-profiles/v1.1.0/ai-deploy.schema.json``; the ID ``.../v1/...`` is
1.0.0, the version released before the IDs carried one). A minor version only adds
optional fields. A control plane reads a profile of its own major version whatever its
minor version: a field it does not know is left out of what it reads, never a reason to
refuse the profile, so a catalog that gains a field stays deployable on control planes
released before it. A profile of a newer major version is refused. The deploy profile
checker tells the author both: an unknown field is a warning, a newer minor version a
hint, a newer major version an error
(https://github.com/onprem-ai/deployment-catalog/blob/main/spec/docs/versioning.md).

What the schema cannot express stays in code, after this check and never instead of
it: a rule that looks beyond the one document (the compose file agreeing with the
marker, referenced files existing) or a capability the control plane lacks yet
(acquiring OCI weights, running process profiles, alternatives).

Operator wording lives in the schema, next to the rule it explains: a rule with an
``errorMessage`` reports that text, and one without reports the validator's own. An
``errorMessage`` written as an object holds one text per keyword (``required``,
``anyOf``, ...); a violation of a keyword it does not name reports the
validator's own text.
Defaults live in the schema too: a field left out (or written as null) means its
``default``, filled in here after validation so the models read the complete document.
"""

import copy
import json
import re
from collections.abc import Iterator
from functools import cache
from importlib import resources
from typing import Any

import yaml
from jsonschema import Draft202012Validator, ValidationError
from pydantic import BaseModel, ConfigDict
from referencing import Registry, Resource
from referencing.jsonschema import DRAFT202012

#: Where the IDs of the ai-deploy schemas live; the rest of an ID is the path of the
#: schema file inside this package's ``json_schemas`` directory.
SCHEMA_ID_PREFIX = "https://schemas.onprem.ai/"
# The format version before v1. Profiles that still name it are refused with the exact
# changes that make them v1 profiles, since operator catalogs may still hold them.
_V1ALPHA3_SCHEMA_ID = "https://schemas.onprem.ai/ai-deploy-profiles/v1alpha3/ai-deploy.schema.json"
#: The schema a new profile is written against: the newest version this control plane
#: ships.
AI_DEPLOY_SCHEMA_ID = (
    "https://schemas.onprem.ai/ai-deploy-profiles/v1.2.0/ai-deploy.schema.json"
)
#: Every schema version this control plane ships, by ID. ``.../v1/...`` is 1.0.0.
AI_DEPLOY_SCHEMA_IDS_BY_VERSION: dict[tuple[int, int, int], str] = {
    (1, 0, 0): "https://schemas.onprem.ai/ai-deploy-profiles/v1/ai-deploy.schema.json",
    (1, 1, 0): "https://schemas.onprem.ai/ai-deploy-profiles/v1.1.0/ai-deploy.schema.json",
    (1, 2, 0): AI_DEPLOY_SCHEMA_ID,
}
_AI_DEPLOY_SCHEMA_ID_PATTERN = re.compile(
    r"^https://schemas\.onprem\.ai/ai-deploy-profiles/v(?P<version>[0-9][0-9.]*)/ai-deploy\.schema\.json$"
)
_SCHEMA_PACKAGE_DIRECTORY = "json_schemas"
#: How many schema violations one refusal lists before summarising the rest; a
#: profile broken in fifty places gets the first ones and a count, not a wall.
MAX_REPORTED_VIOLATIONS = 10


class AiDeploySchemaError(Exception):
    """A profile document violates its schema; the message lists every violation."""


class _DuplicateKeyRefusingLoader(yaml.CSafeLoader):
    """A safe YAML loader that refuses a mapping key written twice.

    It parses with libyaml (``CSafeLoader``), about six times faster than PyYAML's
    pure-Python parser on benchmark files; the profile format uses no YAML feature
    libyaml lacks.

    PyYAML keeps the last of two identical keys silently, which would let a profile
    declare the same weights role twice and have one quietly win.
    """


def _construct_mapping_refusing_duplicates(
    loader: _DuplicateKeyRefusingLoader, node: yaml.MappingNode, deep: bool = False
) -> dict[Any, Any]:
    loader.flatten_mapping(node)
    mapping: dict[Any, Any] = {}
    for key_node, value_node in node.value:
        key = loader.construct_object(key_node, deep=deep)
        if key in mapping:
            raise yaml.constructor.ConstructorError(
                "while reading a mapping",
                node.start_mark,
                f"the key {key!r} is written more than once; each key names one thing, "
                "so remove or rename the repeated one",
                key_node.start_mark,
            )
        mapping[key] = loader.construct_object(value_node, deep=deep)
    return mapping


_DuplicateKeyRefusingLoader.add_constructor(
    yaml.resolver.BaseResolver.DEFAULT_MAPPING_TAG,
    _construct_mapping_refusing_duplicates,
)


def load_profile_yaml(data: bytes | str) -> Any:
    """One profile file's YAML document, refusing duplicate mapping keys.

    Raises ``yaml.YAMLError`` (with the line of the problem) like ``yaml.safe_load``.
    """
    return yaml.load(data, Loader=_DuplicateKeyRefusingLoader)  # noqa: S506 -- a CSafeLoader subclass


def _schema_path_for(schema_id: str) -> str | None:
    if not schema_id.startswith(SCHEMA_ID_PREFIX):
        return None
    relative = schema_id[len(SCHEMA_ID_PREFIX) :]
    parts = relative.split("/")
    if not relative or any(part in {"", ".", ".."} for part in parts):
        return None
    return relative


@cache
def bundled_schema(schema_id: str) -> dict[str, Any] | None:
    """The schema this control plane ships under ``schema_id``, or None."""
    relative = _schema_path_for(schema_id)
    if relative is None:
        return None
    resource = resources.files("control_plane").joinpath(
        _SCHEMA_PACKAGE_DIRECTORY, *relative.split("/")
    )
    if not resource.is_file():
        return None
    schema = json.loads(resource.read_text(encoding="utf-8"))
    if schema.get("$id") != schema_id:
        raise RuntimeError(
            f"The bundled schema file for {schema_id!r} declares the ID "
            f"{schema.get('$id')!r}; a schema file's path and its ID must agree"
        )
    return schema


def _retrieve_bundled(uri: str) -> Resource[Any]:
    schema = bundled_schema(uri)
    if schema is None:
        raise LookupError(f"no bundled schema has the ID {uri!r}")
    return DRAFT202012.create_resource(schema)


@cache
def _validator(schema_id: str) -> Draft202012Validator:
    schema = bundled_schema(schema_id)
    if schema is None:
        raise LookupError(f"no bundled schema has the ID {schema_id!r}")
    Draft202012Validator.check_schema(schema)
    return Draft202012Validator(
        schema,
        registry=Registry(retrieve=_retrieve_bundled),  # type: ignore[call-arg]
        format_checker=Draft202012Validator.FORMAT_CHECKER,
    )


def _field_path(error: ValidationError) -> str:
    path = ""
    for part in error.absolute_path:
        path += f"[{part}]" if isinstance(part, int) else (f".{part}" if path else str(part))
    return path or "the profile"


def _leaf_errors(error: ValidationError) -> Iterator[ValidationError]:
    """The violations that explain ``error``.

    A rule with an operator message explains itself. A combination (anyOf, oneOf)
    without one explains itself through the branches that come closest: those that
    got deepest into the document, which are the branches the author meant.
    """
    if _operator_message(error) is not None:
        yield error
        return
    if not error.context:
        yield error
        return
    # An optional field is "<its schema> or null"; the null branch never explains a
    # value that is present, so it is not a candidate.
    candidates = [
        child
        for child in error.context
        if not (child.validator == "type" and child.validator_value == "null")
    ] or list(error.context)
    deepest = max(len(child.absolute_path) for child in candidates)
    for child in candidates:
        if len(child.absolute_path) == deepest:
            yield from _leaf_errors(child)


def _operator_message(error: ValidationError) -> str | None:
    """The schema's operator wording for this violation, or None when it has none: the
    text itself, or from an object of texts the one for the violated keyword."""
    message = error.schema.get("errorMessage") if isinstance(error.schema, dict) else None
    if isinstance(message, dict):
        keyed = message.get(str(error.validator))
        return keyed if isinstance(keyed, str) else None
    return message if isinstance(message, str) else None


def _describe(error: ValidationError) -> str:
    message = _operator_message(error)
    where = _field_path(error)
    if message is None:
        return f"{where}: {error.message}"
    if error.validator in {
        "required",
        "dependentRequired",
        "additionalProperties",
        "not",
        "anyOf",
        "oneOf",
    } and (
        error.validator != "not" or not isinstance(error.instance, (str, int, float))
    ):
        return f"{where} {message}"
    return f"{where}: {error.instance!r} {message}"


def _violations(
    schema_id: str, document: Any, values_read_as_none: frozenset[tuple[str | int, ...]] = frozenset()
) -> list[str]:
    """Every violation of ``document`` against the schema ``schema_id``, described.
    ``values_read_as_none`` names the fields whose value is one of a later release
    (``unknown_profile_values``): that value not being in the field's list is not a
    violation, the caller reads the field as having no value."""
    validator = _validator(schema_id)
    described: list[str] = []
    for error in sorted(validator.iter_errors(document), key=lambda e: list(map(str, e.absolute_path))):
        for leaf in _leaf_errors(error):
            if leaf.validator == "enum" and tuple(leaf.absolute_path) in values_read_as_none:
                continue
            text = _describe(leaf)
            if text not in described:
                described.append(text)
    return described


class AiDeploySchemaVersion(BaseModel):
    """What a profile's ``$schema`` says about its version, against the versions this
    control plane ships."""

    model_config = ConfigDict(extra="forbid", strict=True, frozen=True)

    #: The ID the profile names.
    declared_schema_id: str
    #: Its semantic version, ``(major, minor, patch)``.
    declared_version: tuple[int, int, int]
    #: The schema this control plane validates the profile against: the profile's own
    #: version when it ships it, else the newest one of the same major version.
    validated_schema_id: str
    validated_version: tuple[int, int, int]


class AiDeployUnknownField(BaseModel):
    """A field of a profile the schema it is validated against does not define."""

    model_config = ConfigDict(extra="forbid", strict=True, frozen=True)

    #: Where it is, as the refusals name a field (``runtime.speed``).
    path: str
    #: The path's parts, for finding the field's line.
    parts: tuple[str | int, ...]


class AiDeployUnknownValue(BaseModel):
    """A field of a profile whose value the schema it is validated against does not
    list, in a field that gates nothing: the control plane reads it as having no value."""

    model_config = ConfigDict(extra="forbid", strict=True, frozen=True)

    #: Where it is, as the refusals name a field (``display.maturity``).
    path: str
    #: The path's parts, for finding the field's line.
    parts: tuple[str | int, ...]
    #: The value the profile gives it.
    value: str


#: The fields with a closed list of values whose value gates nothing: a label for people.
#: A catalog is read by control planes of many releases, so a value a later release added
#: must not make an older control plane refuse the profile. It reads the field as having
#: no value, deploys the profile, and the checker says so.
#:
#: Only a field that changes nothing about what is deployed belongs here. A value the
#: control plane must act on (a weights provider it cannot download from, an engine event
#: it cannot listen to) stays a refusal: there is nothing it could leave out.
VALUES_READ_AS_NONE_WHEN_UNKNOWN: tuple[tuple[str, ...], ...] = (("display", "maturity"),)


def version_words(version: tuple[int, int, int]) -> str:
    return ".".join(str(number) for number in version)


def _newest_shipped(major: int) -> tuple[int, int, int] | None:
    versions = [version for version in AI_DEPLOY_SCHEMA_IDS_BY_VERSION if version[0] == major]
    return max(versions) if versions else None


def read_schema_version(document: Any) -> AiDeploySchemaVersion:
    """The profile's schema version and the schema this control plane reads it with.

    Raises ``AiDeploySchemaError`` when the profile names no schema, an ID that is not
    an ai-deploy profile schema, a retired version, or a major version this control
    plane does not read (an older one, or a newer one: update the control plane).
    """
    if not isinstance(document, dict):
        raise AiDeploySchemaError(
            f"the profile must be a YAML object of fields, found {type(document).__name__}"
        )
    schema_id = document.get("$schema")
    if not isinstance(schema_id, str) or not schema_id:
        raise AiDeploySchemaError(
            "the profile does not name its schema: add '$schema: "
            f"{AI_DEPLOY_SCHEMA_ID}' as its first line"
        )
    if schema_id == _V1ALPHA3_SCHEMA_ID:
        raise AiDeploySchemaError(
            f"the profile is written for {schema_id}, which this control plane no longer "
            f"reads. Change it to {AI_DEPLOY_SCHEMA_ID}: set '$schema' to that address, "
            "rename 'model_dir_name' to 'repository' in every onprem-ai weights entry, and "
            "move 'maturity' and 'author' into 'display'. A weights entry without 'files' "
            "downloads every file of the repository; 'files: []' downloads none"
        )
    declared = _declared_version(schema_id)
    if declared is None:
        raise AiDeploySchemaError(
            f"the profile's $schema {schema_id!r} is not an ai-deploy profile schema; "
            f"name one by its ID, such as {AI_DEPLOY_SCHEMA_ID}"
        )
    newest = _newest_shipped(declared[0])
    if newest is None:
        newest_overall = max(AI_DEPLOY_SCHEMA_IDS_BY_VERSION)
        if declared[0] > newest_overall[0]:
            raise AiDeploySchemaError(
                f"the profile is written for version {version_words(declared)} of the "
                f"deploy profile format, a newer major version than this control plane "
                f"reads (up to {version_words(newest_overall)}). Update the control plane "
                "to deploy it"
            )
        raise AiDeploySchemaError(
            f"the profile is written for version {version_words(declared)} of the deploy "
            "profile format, which this control plane no longer reads; write it for "
            f"{AI_DEPLOY_SCHEMA_ID}"
        )
    if declared in AI_DEPLOY_SCHEMA_IDS_BY_VERSION:
        validated = declared
    elif declared > newest:
        # A newer minor or patch version: the newest one shipped reads it, the fields
        # it adds left out.
        validated = newest
    else:
        # A version between two shipped ones (a patch never shipped here): the next one
        # up reads it, since a minor or patch version only adds.
        validated = min(
            version
            for version in AI_DEPLOY_SCHEMA_IDS_BY_VERSION
            if version[0] == declared[0] and version > declared
        )
    return AiDeploySchemaVersion(
        declared_schema_id=schema_id,
        declared_version=declared,
        validated_schema_id=AI_DEPLOY_SCHEMA_IDS_BY_VERSION[validated],
        validated_version=validated,
    )


def _declared_version(schema_id: str) -> tuple[int, int, int] | None:
    found = _AI_DEPLOY_SCHEMA_ID_PATTERN.match(schema_id)
    if found is None:
        return None
    text = found.group("version")
    if text == "1":
        return (1, 0, 0)
    parts = text.split(".")
    if len(parts) != 3 or not all(part.isdigit() for part in parts):
        return None
    if any(len(part) > 1 and part.startswith("0") for part in parts):
        return None
    major, minor, patch = (int(part) for part in parts)
    return (major, minor, patch)


def _unknown_fields(
    instance: Any, schema: dict[str, Any], root: dict[str, Any], parts: tuple[str | int, ...]
) -> Iterator[tuple[str | int, ...]]:
    if isinstance(instance, dict):
        branches = list(_branches(schema, root, instance))
        closed = [branch for branch in branches if branch.get("additionalProperties") is False]
        known: set[str] = set()
        for branch in branches:
            known |= set(branch.get("properties", {}))
        for name, value in instance.items():
            if closed and name not in known:
                yield (*parts, name)
                continue
            for branch in branches:
                child = branch.get("properties", {}).get(name)
                if child is not None:
                    yield from _unknown_fields(value, child, root, (*parts, name))
                    break
                extra = branch.get("additionalProperties")
                if isinstance(extra, dict):
                    yield from _unknown_fields(value, extra, root, (*parts, name))
                    break
    elif isinstance(instance, list):
        for branch in _branches(schema, root, instance):
            items = branch.get("items")
            if isinstance(items, dict):
                for index, item in enumerate(instance):
                    yield from _unknown_fields(item, items, root, (*parts, index))
                break


def _path_words(parts: tuple[str | int, ...]) -> str:
    path = ""
    for part in parts:
        path += f"[{part}]" if isinstance(part, int) else (f".{part}" if path else str(part))
    return path


def unknown_profile_fields(document: Any, schema_id: str) -> list[AiDeployUnknownField]:
    """Every field of ``document`` the schema ``schema_id`` does not define, outermost
    first: a field inside an unknown field is not listed again."""
    schema = bundled_schema(schema_id)
    if schema is None:
        raise LookupError(f"no bundled schema has the ID {schema_id!r}")
    return [
        AiDeployUnknownField(path=_path_words(parts), parts=parts)
        for parts in _unknown_fields(document, schema, schema, ())
        if parts != ("$schema",)
    ]


def _listed_values(schema: Any, parts: tuple[str, ...]) -> list[Any] | None:
    """The closed list of values the schema gives the field at ``parts``; None when the
    schema does not define the field with one."""
    node = schema
    for part in parts:
        if not isinstance(node, dict):
            return None
        node = (node.get("properties") or {}).get(part)
    return node.get("enum") if isinstance(node, dict) else None


def unknown_profile_values(document: Any, schema_id: str) -> list[AiDeployUnknownValue]:
    """Every field of ``VALUES_READ_AS_NONE_WHEN_UNKNOWN`` whose value in ``document`` is
    text the schema ``schema_id`` does not list: a value of a later release, or a
    misspelt one. A value that is not text is a violation like any other."""
    schema = bundled_schema(schema_id)
    if schema is None:
        raise LookupError(f"no bundled schema has the ID {schema_id!r}")
    unknown: list[AiDeployUnknownValue] = []
    for parts in VALUES_READ_AS_NONE_WHEN_UNKNOWN:
        node: Any = document
        for part in parts:
            node = node.get(part) if isinstance(node, dict) else None
        listed = _listed_values(schema, parts)
        if isinstance(node, str) and listed is not None and node not in listed:
            unknown.append(AiDeployUnknownValue(path=_path_words(parts), parts=parts, value=node))
    return unknown


def _without_fields(document: Any, unknown: list[AiDeployUnknownField]) -> Any:
    """``document`` without the listed fields: a copy, the original is untouched."""
    pruned = copy.deepcopy(document)
    for field in unknown:
        node: Any = pruned
        for part in field.parts[:-1]:
            node = node[part]
        del node[field.parts[-1]]
    return pruned


def readable_profile_document(document: Any) -> tuple[dict[str, Any], AiDeploySchemaVersion]:
    """``document`` as this control plane reads it: without the fields its schema does
    not define, validated, with the schema version it was read with.

    A field the control plane does not know is left out, never a reason to refuse the
    profile: it may be a field of a newer minor version, which an older control plane
    deploys without (the checker names each one). A label whose value it does not know
    (``VALUES_READ_AS_NONE_WHEN_UNKNOWN``) is left out the same way: the field then has
    no value. Raises ``AiDeploySchemaError`` naming
    every violation of what remains (the first ``MAX_REPORTED_VIOLATIONS`` of them, and
    how many more there are), and for a schema it cannot read at all.
    """
    version = read_schema_version(document)
    unknown = unknown_profile_fields(document, version.validated_schema_id)
    readable = _without_fields(document, unknown)
    # The profile is validated as the version that reads it; its own $schema may name a
    # newer minor version than this control plane ships.
    readable["$schema"] = version.validated_schema_id
    unknown_values = unknown_profile_values(readable, version.validated_schema_id)
    violations = _violations(
        version.validated_schema_id, readable, frozenset(value.parts for value in unknown_values)
    )
    if violations:
        shown = violations[:MAX_REPORTED_VIOLATIONS]
        more = len(violations) - len(shown)
        summary = "; ".join(shown) + (f"; and {more} more" if more else "")
        raise AiDeploySchemaError(f"the profile does not match its schema: {summary}")
    # No value is written in its place: the field has none.
    for value in unknown_values:
        node: Any = readable
        for part in value.parts[:-1]:
            node = node[part]
        del node[value.parts[-1]]
    return readable, version


def validate_profile_document(document: Any) -> str:
    """Validate one profile document as written, unknown fields included, against the
    schema that reads it; returns that schema's ID. This is the author's strict view
    (the schema an editor shows); the control plane reads profiles with
    ``readable_profile_document``.

    Raises `AiDeploySchemaError` naming every violation.
    """
    version = read_schema_version(document)
    checked = dict(document)
    checked["$schema"] = version.validated_schema_id
    violations = _violations(version.validated_schema_id, checked)
    if violations:
        shown = violations[:MAX_REPORTED_VIOLATIONS]
        more = len(violations) - len(shown)
        summary = "; ".join(shown) + (f"; and {more} more" if more else "")
        raise AiDeploySchemaError(f"the profile does not match its schema: {summary}")
    return version.validated_schema_id


#: The schema a new benchmark file (``benchmarks/*.yaml``) is written against: the newest
#: version this control plane ships.
BENCHMARK_SCHEMA_ID = "https://schemas.onprem.ai/ai-deploy-profiles/v1.1.0/benchmark.schema.json"
#: Every benchmark file schema version this control plane reads, by ID. ``.../v1/...`` is
#: 1.0.0, whose ``measured_on`` is a day; 1.1.0 also takes the UTC time the run started.
BENCHMARK_SCHEMA_IDS_BY_VERSION: dict[tuple[int, int, int], str] = {
    (1, 0, 0): "https://schemas.onprem.ai/ai-deploy-profiles/v1/benchmark.schema.json",
    (1, 1, 0): BENCHMARK_SCHEMA_ID,
}


#: The schema a new embeddings benchmark file (``benchmarks/*-embedperfbench.yaml``) is
#: written against: the newest version this control plane ships.
EMBEDDING_BENCHMARK_SCHEMA_ID = "https://schemas.onprem.ai/ai-deploy-profiles/v1.0.0/embedding-benchmark.schema.json"
#: Every embeddings benchmark file schema version this control plane reads, by ID.
EMBEDDING_BENCHMARK_SCHEMA_IDS_BY_VERSION: dict[tuple[int, int, int], str] = {
    (1, 0, 0): EMBEDDING_BENCHMARK_SCHEMA_ID,
}


#: The schema a new OCR benchmark file (``benchmarks/*-ocrperfbench.yaml``) is written
#: against: the newest version this control plane ships.
OCR_BENCHMARK_SCHEMA_ID = "https://schemas.onprem.ai/ai-deploy-profiles/v1.1.0/ocr-benchmark.schema.json"
#: Every OCR benchmark file schema version this control plane reads, by ID. 1.1.0 adds a
#: result's ``full_pass`` with its accuracy; a 1.0.0 file has none.
OCR_BENCHMARK_SCHEMA_IDS_BY_VERSION: dict[tuple[int, int, int], str] = {
    (1, 0, 0): "https://schemas.onprem.ai/ai-deploy-profiles/v1.0.0/ocr-benchmark.schema.json",
    (1, 1, 0): OCR_BENCHMARK_SCHEMA_ID,
}


#: The schema a new decision benchmark file (``benchmarks/*-decisionperfbench.yaml``) is
#: written against: the newest version this control plane ships.
DECISION_BENCHMARK_SCHEMA_ID = "https://schemas.onprem.ai/ai-deploy-profiles/v1.0.0/decision-benchmark.schema.json"
#: Every decision benchmark file schema version this control plane reads, by ID.
DECISION_BENCHMARK_SCHEMA_IDS_BY_VERSION: dict[tuple[int, int, int], str] = {
    (1, 0, 0): DECISION_BENCHMARK_SCHEMA_ID,
}


#: The schema a new agentic benchmark file (``benchmarks/*-agentbench-<suite>.yaml``) is
#: written against: the newest version this control plane ships.
AGENTIC_BENCHMARK_SCHEMA_ID = "https://schemas.onprem.ai/ai-deploy-profiles/v1.0.0/agentic-benchmark.schema.json"
#: Every agentic benchmark file schema version this control plane reads, by ID.
AGENTIC_BENCHMARK_SCHEMA_IDS_BY_VERSION: dict[tuple[int, int, int], str] = {
    (1, 0, 0): AGENTIC_BENCHMARK_SCHEMA_ID,
}


#: A benchmark file schema ID of this format, of any kind and any version: the ones this
#: control plane reads, and the ones a later release adds. Its groups: the major version,
#: the minor and the patch (absent in ``.../v1/...``, which is 1.0.0), and the kind.
_BENCHMARK_SCHEMA_ID_PATTERN = re.compile(
    r"^https://schemas\.onprem\.ai/ai-deploy-profiles/v(\d+)(?:\.(\d+)\.(\d+))?/((?:[a-z0-9]+-)*benchmark)\.schema\.json$"
)

#: Every benchmark file kind this control plane reads, by the kind's name in its schema
#: ID, with the versions of it this control plane ships.
BENCHMARK_SCHEMA_IDS_BY_KIND: dict[str, dict[tuple[int, int, int], str]] = {
    "benchmark": BENCHMARK_SCHEMA_IDS_BY_VERSION,
    "embedding-benchmark": EMBEDDING_BENCHMARK_SCHEMA_IDS_BY_VERSION,
    "ocr-benchmark": OCR_BENCHMARK_SCHEMA_IDS_BY_VERSION,
    "decision-benchmark": DECISION_BENCHMARK_SCHEMA_IDS_BY_VERSION,
    "agentic-benchmark": AGENTIC_BENCHMARK_SCHEMA_IDS_BY_VERSION,
}


class BenchmarkReadAsShippedVersion(BaseModel):
    """A benchmark file of a newer minor or patch version than this control plane ships,
    and how it was read: with the newest version of its major, without the fields that
    version does not define."""

    model_config = ConfigDict(extra="forbid", strict=True, frozen=True)

    #: The schema the file names, and its version.
    declared_schema_id: str
    declared_version: tuple[int, int, int]
    #: The schema it was read with, and its version.
    validated_schema_id: str
    validated_version: tuple[int, int, int]
    #: The fields left out, as the refusals name a field (``results[0].full_pass.energy``).
    fields_left_out: tuple[str, ...]


def benchmark_document_as_read_here(document: Any) -> tuple[Any, BenchmarkReadAsShippedVersion | None]:
    """``document`` as this control plane reads it, and how, when it is not as written.

    A catalog is read by control planes of many releases. A benchmark file of a newer
    minor or patch version of a kind and a major version this control plane ships is read
    the way a profile of a newer minor version is: with the newest version of that major
    it ships, without the fields that version does not define, so the card shows the
    figures this control plane knows. That holds only when what remains matches that
    version; a file that needs more (a value this version refuses) is left unchanged, and
    ``benchmark_schema_of_a_later_release`` names it.

    Every other document comes back unchanged with None: one this control plane reads as
    written, one of a kind or a major version it does not ship, and one that names no
    benchmark file schema."""
    if not isinstance(document, dict):
        return document, None
    declared = document.get("$schema")
    match = _BENCHMARK_SCHEMA_ID_PATTERN.match(declared) if isinstance(declared, str) else None
    if match is None or not isinstance(declared, str):
        return document, None
    major, minor, patch, kind = match.groups()
    declared_version = (int(major), int(minor or 0), int(patch or 0))
    shipped = BENCHMARK_SCHEMA_IDS_BY_KIND.get(kind)
    if shipped is None or declared in shipped.values():
        return document, None
    same_major = [version for version in shipped if version[0] == declared_version[0]]
    if not same_major or declared_version <= max(same_major):
        return document, None
    validated_version = max(same_major)
    validated_schema_id = shipped[validated_version]
    unknown = unknown_profile_fields(document, validated_schema_id)
    readable = _without_fields(document, unknown)
    readable["$schema"] = validated_schema_id
    if _violations(validated_schema_id, readable):
        return document, None
    return readable, BenchmarkReadAsShippedVersion(
        declared_schema_id=declared,
        declared_version=declared_version,
        validated_schema_id=validated_schema_id,
        validated_version=validated_version,
        fields_left_out=tuple(field.path for field in unknown),
    )


def benchmark_schema_of_a_later_release(document: Any) -> str | None:
    """The benchmark file schema ``document`` names, when it is a benchmark file schema of
    this format that this control plane ships no reader for: a kind or a version a later
    release added, and that it cannot read with a version it ships
    (``benchmark_document_as_read_here``). None for a schema this control plane reads,
    and for a file that names no benchmark file schema of this format (that file is
    broken, and its reader says why).

    A catalog is read by control planes of many releases, so a card may hold a benchmark
    file this one cannot read. Nothing is wrong with that file: the control plane leaves
    it off the card and says so in a hint, never in a warning."""
    if not isinstance(document, dict):
        return None
    document, _read_as = benchmark_document_as_read_here(document)
    declared = document.get("$schema")
    if not isinstance(declared, str) or not _BENCHMARK_SCHEMA_ID_PATTERN.match(declared):
        return None
    # Every kind this control plane reads, from the one table of them: a kind added to
    # it is never reported as one of a later release.
    read_here = {schema_id for versions in BENCHMARK_SCHEMA_IDS_BY_KIND.values() for schema_id in versions.values()}
    return None if declared in read_here else declared


def is_decision_benchmark_document(document: Any) -> bool:
    """Whether a benchmark file names a decision benchmark schema this control plane
    reads: its ``$schema`` decides its kind, never its file name."""
    return isinstance(document, dict) and document.get("$schema") in DECISION_BENCHMARK_SCHEMA_IDS_BY_VERSION.values()


def validate_decision_benchmark_document(document: Any, *, what: str) -> None:
    """Validate a decision benchmark file against the schema version it names, one of
    ``DECISION_BENCHMARK_SCHEMA_IDS_BY_VERSION``. Raises ``AiDeploySchemaError`` naming
    every violation."""
    if not is_decision_benchmark_document(document):
        readable = ", ".join(
            f"{version_words(version)} ({schema_id})"
            for version, schema_id in sorted(DECISION_BENCHMARK_SCHEMA_IDS_BY_VERSION.items())
        )
        raise AiDeploySchemaError(
            f"{what} must name a decision benchmark schema in its first line, such as "
            f"'$schema: {DECISION_BENCHMARK_SCHEMA_ID}'; this control plane reads the versions {readable}"
        )
    violations = _violations(str(document["$schema"]), document)
    if violations:
        shown = violations[:MAX_REPORTED_VIOLATIONS]
        more = len(violations) - len(shown)
        raise AiDeploySchemaError(
            "it does not match its schema: " + "; ".join(shown) + (f"; and {more} more" if more else "")
        )


def is_agentic_benchmark_document(document: Any) -> bool:
    """Whether a benchmark file names an agentic benchmark schema this control plane
    reads: its ``$schema`` decides its kind, never its file name."""
    return isinstance(document, dict) and document.get("$schema") in AGENTIC_BENCHMARK_SCHEMA_IDS_BY_VERSION.values()


def validate_agentic_benchmark_document(document: Any, *, what: str) -> None:
    """Validate an agentic benchmark file against the schema version it names, one of
    ``AGENTIC_BENCHMARK_SCHEMA_IDS_BY_VERSION``. Raises ``AiDeploySchemaError`` naming
    every violation."""
    if not is_agentic_benchmark_document(document):
        readable = ", ".join(
            f"{version_words(version)} ({schema_id})"
            for version, schema_id in sorted(AGENTIC_BENCHMARK_SCHEMA_IDS_BY_VERSION.items())
        )
        raise AiDeploySchemaError(
            f"{what} must name an agentic benchmark schema in its first line, such as "
            f"'$schema: {AGENTIC_BENCHMARK_SCHEMA_ID}'; this control plane reads the versions {readable}"
        )
    violations = _violations(str(document["$schema"]), document)
    if violations:
        shown = violations[:MAX_REPORTED_VIOLATIONS]
        more = len(violations) - len(shown)
        raise AiDeploySchemaError(
            "it does not match its schema: " + "; ".join(shown) + (f"; and {more} more" if more else "")
        )


def is_ocr_benchmark_document(document: Any) -> bool:
    """Whether a benchmark file names an OCR benchmark schema this control plane reads:
    its ``$schema`` decides its kind, never its file name."""
    return isinstance(document, dict) and document.get("$schema") in OCR_BENCHMARK_SCHEMA_IDS_BY_VERSION.values()


def validate_ocr_benchmark_document(document: Any, *, what: str) -> None:
    """Validate an OCR benchmark file against the schema version it names, one of
    ``OCR_BENCHMARK_SCHEMA_IDS_BY_VERSION``. Raises ``AiDeploySchemaError`` naming every
    violation."""
    if not is_ocr_benchmark_document(document):
        readable = ", ".join(
            f"{version_words(version)} ({schema_id})"
            for version, schema_id in sorted(OCR_BENCHMARK_SCHEMA_IDS_BY_VERSION.items())
        )
        raise AiDeploySchemaError(
            f"{what} must name an OCR benchmark schema in its first line, such as "
            f"'$schema: {OCR_BENCHMARK_SCHEMA_ID}'; this control plane reads the versions {readable}"
        )
    violations = _violations(str(document["$schema"]), document)
    if violations:
        shown = violations[:MAX_REPORTED_VIOLATIONS]
        more = len(violations) - len(shown)
        raise AiDeploySchemaError(
            "it does not match its schema: " + "; ".join(shown) + (f"; and {more} more" if more else "")
        )


def is_embedding_benchmark_document(document: Any) -> bool:
    """Whether a benchmark file names an embeddings benchmark schema this control plane
    reads: its ``$schema`` decides its kind, never its file name."""
    return isinstance(document, dict) and document.get("$schema") in EMBEDDING_BENCHMARK_SCHEMA_IDS_BY_VERSION.values()


def validate_embedding_benchmark_document(document: Any, *, what: str) -> None:
    """Validate an embeddings benchmark file against the schema version it names, one of
    ``EMBEDDING_BENCHMARK_SCHEMA_IDS_BY_VERSION``. Raises ``AiDeploySchemaError`` naming
    every violation."""
    if not is_embedding_benchmark_document(document):
        readable = ", ".join(
            f"{version_words(version)} ({schema_id})"
            for version, schema_id in sorted(EMBEDDING_BENCHMARK_SCHEMA_IDS_BY_VERSION.items())
        )
        raise AiDeploySchemaError(
            f"{what} must name an embeddings benchmark schema in its first line, such as "
            f"'$schema: {EMBEDDING_BENCHMARK_SCHEMA_ID}'; this control plane reads the versions {readable}"
        )
    violations = _violations(str(document["$schema"]), document)
    if violations:
        shown = violations[:MAX_REPORTED_VIOLATIONS]
        more = len(violations) - len(shown)
        raise AiDeploySchemaError(
            "it does not match its schema: " + "; ".join(shown) + (f"; and {more} more" if more else "")
        )


def validate_benchmark_document(document: Any, *, what: str) -> None:
    """Validate a benchmark file against the schema version it names, one of
    ``BENCHMARK_SCHEMA_IDS_BY_VERSION``. Raises ``AiDeploySchemaError`` naming every
    violation, or the versions it reads when the file names another."""
    if not isinstance(document, dict):
        raise AiDeploySchemaError(f"{what} must be a YAML object of fields, found {type(document).__name__}")
    declared = document.get("$schema")
    if declared not in BENCHMARK_SCHEMA_IDS_BY_VERSION.values():
        readable = ", ".join(
            f"{version_words(version)} ({schema_id})" for version, schema_id in sorted(BENCHMARK_SCHEMA_IDS_BY_VERSION.items())
        )
        embeddings = ", ".join(sorted(EMBEDDING_BENCHMARK_SCHEMA_IDS_BY_VERSION.values()))
        ocr = ", ".join(sorted(OCR_BENCHMARK_SCHEMA_IDS_BY_VERSION.values()))
        decisions = ", ".join(sorted(DECISION_BENCHMARK_SCHEMA_IDS_BY_VERSION.values()))
        agentic = ", ".join(sorted(AGENTIC_BENCHMARK_SCHEMA_IDS_BY_VERSION.values()))
        raise AiDeploySchemaError(
            f"{what} must name its schema in its first line, such as '$schema: {BENCHMARK_SCHEMA_ID}'; "
            f"it names {declared!r}, and this control plane reads the benchmark file versions {readable}, "
            f"the embeddings benchmark file versions {embeddings}, the OCR benchmark file versions {ocr}, "
            f"the decision benchmark file versions {decisions}, and the agentic benchmark file versions {agentic}"
        )
    violations = _violations(str(declared), document)
    if violations:
        shown = violations[:MAX_REPORTED_VIOLATIONS]
        more = len(violations) - len(shown)
        raise AiDeploySchemaError(
            "it does not match its schema: " + "; ".join(shown) + (f"; and {more} more" if more else "")
        )


# --------------------------------------------------------------------------------------
# Defaults: what a left-out field means, as the schema declares it
# --------------------------------------------------------------------------------------


def _resolve(schema: dict[str, Any], root: dict[str, Any]) -> dict[str, Any]:
    """The schema a ``$ref`` points to: a part of ``root`` (``#/...``), or a part of
    another bundled schema (``<its $id>#/...``, as the agentic benchmark schema takes
    ``subject`` from the benchmark schema). A part taken from another schema must hold no
    reference of its own: the walk resolves references against ``root`` only."""
    while "$ref" in schema:
        reference = schema["$ref"]
        target, _hash, pointer = reference.partition("#")
        if target:
            source = bundled_schema(target)
            if source is None or not pointer.startswith("/"):
                raise RuntimeError(f"the defaults walk follows bundled schemas only, not {reference!r}")
        else:
            source = root
            if not pointer.startswith("/"):
                raise RuntimeError(f"the defaults walk follows local references only, not {reference!r}")
        node: Any = source
        for part in pointer[1:].split("/"):
            node = node[part]
        if target and "$ref" in json.dumps(node):
            raise RuntimeError(f"{reference!r} holds references of its own, which the defaults walk cannot follow")
        schema = node
    return schema


def _branches(schema: dict[str, Any], root: dict[str, Any], instance: Any) -> Iterator[dict[str, Any]]:
    """The object schemas that apply to ``instance``: the schema itself, the members
    of its allOf, the ``then`` of every if/then whose ``if`` the instance matches, and
    the non-null member of an optional field's anyOf."""
    schema = _resolve(schema, root)
    yield schema
    for member in schema.get("allOf", []):
        member = _resolve(member, root)
        if "if" in member:
            condition = Draft202012Validator(
                {**member["if"], "$defs": root.get("$defs", {})}
            )
            if condition.is_valid(instance) and "then" in member:
                yield from _branches(member["then"], root, instance)
        else:
            yield from _branches(member, root, instance)
    for member in schema.get("anyOf", []):
        member = _resolve(member, root)
        if member.get("type") != "null":
            yield from _branches(member, root, instance)


def _fill(instance: Any, schema: dict[str, Any], root: dict[str, Any]) -> Any:
    if isinstance(instance, dict):
        filled = dict(instance)
        for branch in _branches(schema, root, instance):
            for name, field_schema in branch.get("properties", {}).items():
                resolved = _resolve(field_schema, root)
                if filled.get(name) is None and "default" in resolved:
                    filled[name] = copy.deepcopy(resolved["default"])
                elif name in filled and filled[name] is not None:
                    filled[name] = _fill(filled[name], field_schema, root)
            extra = branch.get("additionalProperties")
            if isinstance(extra, dict):
                known = set(branch.get("properties", {}))
                for name, value in filled.items():
                    if name not in known and value is not None:
                        filled[name] = _fill(value, extra, root)
        return filled
    if isinstance(instance, list):
        for branch in _branches(schema, root, instance):
            items = branch.get("items")
            if isinstance(items, dict):
                return [_fill(item, items, root) for item in instance]
    return instance


def with_schema_defaults(document: dict[str, Any], schema_id: str) -> dict[str, Any]:
    """``document`` with every left-out (or null) field that has a schema ``default``
    set to it. Call it on a document the schema already accepted."""
    schema = bundled_schema(schema_id)
    if schema is None:
        raise LookupError(f"no bundled schema has the ID {schema_id!r}")
    return _fill(document, schema, schema)
