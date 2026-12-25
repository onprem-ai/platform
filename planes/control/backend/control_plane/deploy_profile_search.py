"""What ``GET .../deploy-profiles/search`` answers agents: the deploy profiles that match,
one short row each, best first when asked (docs/proposals/mcp-and-api-reads.md, R3).

The pages read ``.../deploy-profiles/list``. Both start from the same built entries and a
row here is projected from the list's row, so the two never state different facts.
"""

import re
from collections.abc import Callable, Iterable
from typing import Literal, get_args

from pydantic import BaseModel, ConfigDict

from control_plane.ai_deploy_profiles import Capability
from control_plane.deploy_profile_rows import DeployProfileListRow

#: The rows one answer holds unless the caller asks for more.
DEPLOY_PROFILE_SEARCH_DEFAULT_LIMIT = 18
DEPLOY_PROFILE_SEARCH_MAXIMUM_LIMIT = 100

DeployProfileFigure = Literal[
    "tps_decode",
    "tps_prefill",
    "embedding_query_latency_seconds",
    "embedding_indexing_inputs_per_second",
    "ocr_seconds_per_page",
    "ocr_accuracy_score",
    "decision_seconds_per_decision",
    "decision_accuracy_score",
]
DeployProfileSortKey = DeployProfileFigure | Literal["context_length", "release_date"]

Modality = Literal["text", "image", "audio", "video"]

#: The sort keys whose smallest value is the best; the largest is for every other one.
_SMALLEST_IS_BEST = frozenset(
    {
        "embedding_query_latency_seconds",
        "ocr_seconds_per_page",
        "decision_seconds_per_decision",
    }
)


class DeployProfileSearchRow(BaseModel):
    """One matching profile: the fields of the list's row an agent chooses by, under
    their own names (``display_name`` is ``display.name``)."""

    model_config = ConfigDict(extra="forbid", strict=True)

    model_catalog_id: str
    deploy_profile_path: str
    display_name: str | None
    display_maturity: str | None
    tested_on: list[str]
    gpu_count: int
    context_length: int | None
    input_modalities: list[str]
    output_modalities: list[str]
    capabilities: list[Capability]
    license_expression: str | None
    release_date: str | None
    #: The measured speeds and scores; one that is not there was not measured.
    figures: dict[DeployProfileFigure, int | float]


class DeployProfileSearchResponse(BaseModel):
    model_config = ConfigDict(extra="forbid", strict=True)

    deploy_profiles: list[DeployProfileSearchRow]
    #: How many profiles match, on every page together.
    total: int
    next_cursor: str | None
    #: The catalogs whose rows are not of their current revision: a newer state is
    #: being built, or its build failed.
    catalogs_not_current: dict[str, Literal["updating", "failed"]]
    #: Profiles that do not read, so no search finds them.
    unreadable_deploy_profile_paths: list[str]


class UnknownFilterValueError(ValueError):
    """A filter names a GPU product or a license no profile has."""


def deploy_profile_search_row(row: DeployProfileListRow) -> DeployProfileSearchRow:
    figures = {name: getattr(row, name) for name in get_args(DeployProfileFigure)}
    return DeployProfileSearchRow(
        model_catalog_id=row.model_catalog_id,
        deploy_profile_path=row.deploy_profile_path,
        display_name=row.display.name,
        display_maturity=row.display.maturity,
        tested_on=row.tested_on,
        gpu_count=row.gpu_count,
        context_length=row.context_length,
        input_modalities=row.input_modalities,
        output_modalities=row.output_modalities,
        capabilities=row.capabilities,
        license_expression=row.license.expression if row.license is not None else None,
        release_date=row.release_date,
        figures={name: value for name, value in figures.items() if value is not None},
    )


def _words(text: str) -> list[str]:
    return re.findall(r"[a-z0-9]+", text.lower())


def _squeezed(text: str) -> str:
    return "".join(_words(text))


def _has_every_word(words: list[str], text: str) -> bool:
    squeezed = _squeezed(text)
    return all(word in squeezed for word in words)


def _names_of(row: DeployProfileListRow) -> str:
    """What a query's words are looked up in: the profile's names and what it can do, so
    "embedding" finds every embedding model, not only the ones named so."""
    names = (
        row.deploy_profile_path,
        row.routing_model_id,
        row.display.name,
        row.display.subtitle,
        *row.capabilities,
    )
    return " ".join(name for name in names if name)


def _license_names(row: DeployProfileListRow) -> set[str]:
    """Every license of the profile's expression, and the license's own name."""
    if row.license is None:
        return set()
    expression = re.split(r"\s+(?:AND|OR)\s+", (row.license.expression or "").replace("(", " ").replace(")", " "))
    return {_squeezed(name) for name in (*expression, row.license.name or "") if name.strip()}


def _known(
    rows: Iterable[DeployProfileListRow],
    matches: Callable[[DeployProfileListRow], bool],
    argument: str,
    value: str,
    known_values: set[str],
) -> list[DeployProfileListRow]:
    found = [row for row in rows if matches(row)]
    if not found:
        raise UnknownFilterValueError(
            f"No deploy profile has {argument} {value!r}. Known: {', '.join(sorted(known_values))}."
        )
    return found


def _sort_value(row: DeployProfileListRow, sort_by: DeployProfileSortKey) -> str | int | float | None:
    value: str | int | float | None = getattr(row, sort_by)
    return value


def matching_deploy_profiles(
    every_row: list[DeployProfileListRow],
    *,
    query: str | None = None,
    gpu_product: str | None = None,
    gpu_count: int | None = None,
    min_context_length: int | None = None,
    input_modalities: list[Modality] | None = None,
    output_modalities: list[Modality] | None = None,
    capabilities: list[Capability] | None = None,
    license: str | None = None,
    sort_by: DeployProfileSortKey | None = None,
) -> list[DeployProfileListRow]:
    """The rows every given filter accepts, in the list's order; with ``sort_by`` the
    best first and the rows without that value last."""
    rows = every_row
    if gpu_product is not None:
        product_words = _words(gpu_product)
        rows = _known(
            rows,
            lambda row: any(_has_every_word(product_words, product) for product in row.tested_on),
            "gpu_product",
            gpu_product,
            {product for row in every_row for product in row.tested_on},
        )
    if license is not None:
        wanted = _squeezed(license)
        # Known in the whole catalog: a license no profile on this GPU has is an answer.
        licensed = _known(
            every_row,
            lambda row: wanted in _license_names(row),
            "license",
            license,
            {row.license.expression for row in every_row if row.license and row.license.expression},
        )
        paths = {(row.model_catalog_id, row.deploy_profile_path) for row in licensed}
        rows = [row for row in rows if (row.model_catalog_id, row.deploy_profile_path) in paths]
    query_words = _words(query or "")
    rows = [
        row
        for row in rows
        if (gpu_count is None or row.gpu_count == gpu_count)
        and (min_context_length is None or (row.context_length or 0) >= min_context_length)
        and set(input_modalities or []) <= set(row.input_modalities)
        and set(output_modalities or []) <= set(row.output_modalities)
        and set(capabilities or []) <= set(row.capabilities)
        and _has_every_word(query_words, _names_of(row))
    ]
    if sort_by is None:
        return rows
    with_value = [row for row in rows if _sort_value(row, sort_by) is not None]
    without_value = [row for row in rows if _sort_value(row, sort_by) is None]
    return [
        *sorted(
            with_value,
            key=lambda row: _sort_value(row, sort_by),  # type: ignore[arg-type, return-value]
            reverse=sort_by not in _SMALLEST_IS_BEST,
        ),
        *without_value,
    ]


__all__ = [
    "DEPLOY_PROFILE_SEARCH_DEFAULT_LIMIT",
    "DEPLOY_PROFILE_SEARCH_MAXIMUM_LIMIT",
    "DeployProfileFigure",
    "DeployProfileSearchResponse",
    "DeployProfileSearchRow",
    "DeployProfileSortKey",
    "Modality",
    "UnknownFilterValueError",
    "deploy_profile_search_row",
    "matching_deploy_profiles",
]
