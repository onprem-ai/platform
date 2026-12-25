"""The deploy profile reads: the list's short rows, one profile's record, and one
benchmark file in full per kind (docs/proposals/model-catalog-built-state.md, "The
reads").

Every answer comes from the catalog's built state, projected by
``control_plane.deploy_profile_rows``; none of them reads object storage, and the list
never waits for a build.
"""

from __future__ import annotations

from http import HTTPStatus

from fastapi import APIRouter, Depends, HTTPException, Query, Request, status
from pydantic import BaseModel, ConfigDict
from sqlalchemy.ext.asyncio import AsyncSession

from control_plane.admin_ui import admin_ui
from control_plane.agent_reads import agents_only, replaced_for_agents, shared_with_agents
from control_plane.ai_deploy_profiles import Capability
from control_plane.auth import require_permission
from control_plane.catalog import (
    DeployProfileFilterOptions,
    DeployProfileLoadError,
    _listed_deploy_profiles,
    deploy_profile_filter_options,
    usable_deploy_profile_and_state,
)
from control_plane.database import get_session
from control_plane.deploy_profile_rows import (
    BenchmarkKind,
    DeployProfileAgenticBenchmarkFile,
    DeployProfileDecisionBenchmarkFile,
    DeployProfileEmbeddingBenchmarkFile,
    DeployProfileListRow,
    DeployProfileOcrBenchmarkFile,
    DeployProfilePerformanceBenchmarkFile,
    DeployProfileRecord,
    deploy_profile_benchmark_file,
    deploy_profile_list_row,
    deploy_profile_record,
)
from control_plane.deploy_profile_search import (
    DEPLOY_PROFILE_SEARCH_DEFAULT_LIMIT,
    DEPLOY_PROFILE_SEARCH_MAXIMUM_LIMIT,
    DeployProfileSearchResponse,
    DeployProfileSortKey,
    Modality,
    UnknownFilterValueError,
    deploy_profile_search_row,
    matching_deploy_profiles,
)
from control_plane.model_catalog_built_state import ModelCatalogBuildStatus
from control_plane.permissions import Permission
from control_plane.schemas import User
from control_plane.short_rows import short_rows

router = APIRouter(prefix="/api/v1/model-catalog/deploy-profiles", tags=["model-catalog"])

#: The most rows one page of the list answers when a caller pages it.
DEPLOY_PROFILE_LIST_MAXIMUM_LIMIT = 500

_MODEL_CATALOG_ID_DESCRIPTION = (
    "Id of the model catalog that holds the deploy profile, as listed by GET "
    "/api/v1/model-catalog/catalogs/list (the model_catalog_id of a row of GET "
    "/api/v1/model-catalog/deploy-profiles/list). The catalog must be registered and enabled."
)
_DEPLOY_PROFILE_PATH_DESCRIPTION = (
    "The deploy profile's path in that model catalog: its directory's path from the "
    "repository's root, for example 'nvidia-rtx-pro-6000-blackwell/qwen3' (the "
    "deploy_profile_path of a row of GET /api/v1/model-catalog/deploy-profiles/list)."
)


class DeployProfileListResponse(BaseModel):
    model_config = ConfigDict(extra="forbid")

    deploy_profiles: list[DeployProfileListRow]
    #: How many profiles match the filters, on every page together.
    total: int
    #: The cursor of the next page (pass it as ``cursor``); null on the last page and
    #: when the list is not paged.
    next_cursor: str | None
    #: Per listed catalog, whether its rows are current.
    catalogs: list[ModelCatalogBuildStatus]
    #: Every profile that could not be parsed or validated, with the complete reason.
    errors: list[DeployProfileLoadError]
    filter_options: DeployProfileFilterOptions


def _cursor_of(row: DeployProfileListRow) -> str:
    """A row's place in the list: its catalog and path, the pair that names it."""
    return f"{row.model_catalog_id}:{row.deploy_profile_path}"


def _page_of(
    rows: list[DeployProfileListRow], cursor: str | None, limit: int | None
) -> tuple[list[DeployProfileListRow], str | None]:
    """The rows after ``cursor``, at most ``limit``, and the next page's cursor."""
    start = 0
    if cursor is not None:
        keys = [_cursor_of(row) for row in rows]
        if cursor not in keys:
            raise HTTPException(
                status_code=status.HTTP_422_UNPROCESSABLE_CONTENT,
                detail=(
                    f"The cursor {cursor!r} names no deploy profile of this list: pass the "
                    "next_cursor of the previous page with the same filters, or omit it for "
                    "the first page."
                ),
            )
        start = keys.index(cursor) + 1
    page = rows[start:] if limit is None else rows[start : start + limit]
    more = limit is not None and start + limit < len(rows)
    return page, _cursor_of(page[-1]) if more and page else None


@router.get(
    "/list", **admin_ui(short_rows(), replaced_for_agents("model_catalog.deploy_profiles_search"))
)
async def list_deploy_profiles(
    request: Request,
    hardware: str | None = Query(
        default=None,
        description=(
            "Optional hardware product id (a GPU product, for example nvidia-h200 or "
            "nvidia-rtx-pro-6000-blackwell) to filter by: only deploy profiles whose "
            "tested_on list names this product are answered. Omit for every hardware product."
        ),
    ),
    model_catalog_id: str | None = Query(
        default=None,
        description=(
            "Optional id of one model catalog, as listed by GET "
            "/api/v1/model-catalog/catalogs/list, to answer only its deploy profiles. "
            "Omit for the profiles of every enabled catalog; an unknown id is refused "
            "with 404 and a disabled catalog with 422."
        ),
    ),
    limit: int | None = Query(
        default=None,
        ge=1,
        le=DEPLOY_PROFILE_LIST_MAXIMUM_LIMIT,
        description=(
            f"Optional page size, 1 to {DEPLOY_PROFILE_LIST_MAXIMUM_LIMIT}: answer this many "
            "rows and the next page's cursor. Omit to answer every row (the pages do)."
        ),
    ),
    cursor: str | None = Query(
        default=None,
        description="The next_cursor of the previous page; omit for the first page.",
    ),
    _user: User = Depends(require_permission(Permission.MODEL_CATALOG_READ)),
    database_session: AsyncSession = Depends(get_session),
) -> DeployProfileListResponse:
    """Every deploy profile of every enabled model catalog, one short row each, as the
    control plane built it from each catalog's current revision. Reads only; never waits
    for a build.

    A row is what a card or a table line shows and what the pages filter and sort by:
    the profile's catalog and path (the pair every other deploy profile operation
    takes), its card's ``display`` (``logo_url`` answers the logo's image), its model
    facts, the card's benchmark figures and, for each benchmark kind, the file they come
    from (``shown_benchmark_file`` and its siblings), and how many errors and warnings
    the deploy profile checker reports (``check_errors``, ``check_warnings``). One
    profile's whole record, with the weights and images a download fetches, its
    benchmark files and its stored check result: GET
    /api/v1/model-catalog/deploy-profiles/get.

    ``catalogs`` says, per listed catalog, whether its rows are current: ``status`` is
    ``current`` (built from the catalog's current revision), ``updating`` (a newer state
    is being built; the rows are the previous state's, or none yet; ask again in a few
    seconds) or ``failed`` (the last build failed; the rows are the last good state's,
    and ``failure`` carries the reason and its error report id).
    ``rows_from_revision_id`` is null while the catalog has no rows yet: an empty list
    then means "not built yet", never "no profiles". Rows are replaced in one step when
    a build finishes, never half from one revision.

    ``errors`` carries every profile that could not be parsed or validated, with the
    complete reason. ``filter_options`` names what the listed profiles can be filtered
    by and, of those, what the registered inference nodes have; it only describes.
    Paged only when ``limit`` is given; ``total`` counts every match.
    """
    entries, errors, catalog_statuses = await _listed_deploy_profiles(
        request, database_session, hardware, model_catalog_id
    )
    filter_options = await deploy_profile_filter_options(database_session, entries)
    rows = [deploy_profile_list_row(entry) for entry in entries]
    page, next_cursor = _page_of(rows, cursor, limit)
    return DeployProfileListResponse(
        deploy_profiles=page,
        total=len(rows),
        next_cursor=next_cursor,
        catalogs=catalog_statuses,
        errors=errors,
        filter_options=filter_options,
    )


@router.get("/search", **agents_only(short_rows()))
async def search_deploy_profiles(
    request: Request,
    query: str | None = Query(
        default=None, description="Words of its name or capability, e.g. 'qwen4 35b'."
    ),
    gpu_product: str | None = Query(
        default=None, description="GPU it is tested on, e.g. 'RTX PRO 6000' or nvidia-h200."
    ),
    gpu_count: int | None = Query(default=None, ge=0, description="Exactly this many GPUs."),
    min_context_length: int | None = Query(default=None, ge=1, description="Tokens."),
    input_modalities: list[Modality] | None = Query(
        default=None, description="Takes in all of these; image = reads images."
    ),
    output_modalities: list[Modality] | None = Query(
        default=None, description="Puts out all of these; image = makes images."
    ),
    capabilities: list[Capability] | None = Query(
        default=None,
        description=(
            "Has all of these, as the Models page names them. tools = function calling, "
            "vision = reads images or video, image-gen = makes images, ocr = page images to "
            "text, transcription = speech to text, decisions = typed decisions (/v1/decisions)."
        ),
    ),
    license: str | None = Query(default=None, description="SPDX id, e.g. MIT."),
    sort_by: DeployProfileSortKey | None = Query(
        default=None,
        description=(
            "Best first (fastest, longest, newest model), unmeasured last. tps_decode = writing "
            "speed, tps_prefill = reading speed, tokens/s, one user."
        ),
    ),
    model_catalog_id: str | None = Query(default=None, description="Only this catalog."),
    limit: int = Query(
        default=DEPLOY_PROFILE_SEARCH_DEFAULT_LIMIT,
        ge=1,
        le=DEPLOY_PROFILE_SEARCH_MAXIMUM_LIMIT,
        description="Rows per page.",
    ),
    cursor: str | None = Query(default=None, description="next_cursor of the previous page."),
    _user: User = Depends(require_permission(Permission.MODEL_CATALOG_READ)),
    database_session: AsyncSession = Depends(get_session),
) -> DeployProfileSearchResponse:
    """Find, compare, rank deploy profiles by GPU, context, modality, capability,
    license, measured speed (embeddings, OCR too).

    No filter = all. total = all matches; more pages while next_cursor is set. figures:
    missing = not measured. unreadable_deploy_profile_paths: broken files, never in the
    results; deploy_profiles_check answers why.
    """
    entries, errors, catalog_statuses = await _listed_deploy_profiles(
        request, database_session, None, model_catalog_id
    )
    try:
        rows = matching_deploy_profiles(
            [deploy_profile_list_row(entry) for entry in entries],
            query=query,
            gpu_product=gpu_product,
            gpu_count=gpu_count,
            min_context_length=min_context_length,
            input_modalities=input_modalities,
            output_modalities=output_modalities,
            capabilities=capabilities,
            license=license,
            sort_by=sort_by,
        )
    except UnknownFilterValueError as error:
        raise HTTPException(
            status_code=status.HTTP_422_UNPROCESSABLE_CONTENT, detail=str(error)
        ) from error
    page, next_cursor = _page_of(rows, cursor, limit)
    return DeployProfileSearchResponse(
        deploy_profiles=[deploy_profile_search_row(row) for row in page],
        total=len(rows),
        next_cursor=next_cursor,
        catalogs_not_current={
            each.model_catalog_id: each.status
            for each in catalog_statuses
            if each.status != "current"
        },
        unreadable_deploy_profile_paths=sorted({error.deploy_profile_path for error in errors}),
    )


async def _built_entry(
    database_session: AsyncSession, model_catalog_id: str, deploy_profile_path: str
):
    """One usable profile of an enabled catalog, from its built state: the profile, its
    listing entry, and when its catalog's state was built."""
    profile, built = await usable_deploy_profile_and_state(
        database_session, model_catalog_id, deploy_profile_path
    )
    if profile.listing_entry is None or profile.stored_check_result is None:
        raise HTTPException(
            status_code=HTTPStatus.INTERNAL_SERVER_ERROR,
            detail=(
                f"Deploy profile {deploy_profile_path!r} of model catalog {model_catalog_id!r} "
                "reads, but its built record lacks its listing entry or its check result; "
                "this is a defect."
            ),
        )
    return profile, profile.listing_entry, built.built_at


@router.get("/get", **admin_ui(shared_with_agents()))
async def get_deploy_profile(
    model_catalog_id: str = Query(..., description=_MODEL_CATALOG_ID_DESCRIPTION),
    deploy_profile_path: str = Query(..., description=_DEPLOY_PROFILE_PATH_DESCRIPTION),
    _user: User = Depends(require_permission(Permission.MODEL_CATALOG_READ)),
    database_session: AsyncSession = Depends(get_session),
) -> DeployProfileRecord:
    """One deploy profile's record: the list row's fields, the weights (``sources``) and
    container images (``images``) a download of it fetches, every benchmark file in short
    (``benchmark_files``: kind, path relative to the profile, when and on which GPUs it
    was measured), the agentic results the profile page shows per suite, and
    ``stored_check_result``, everything the deploy profile checker found when the
    control plane built the catalog (at ``built_from_revision_id``, ``checked_at``).
    Read-only; answers from the built state.

    One benchmark file in full: GET /api/v1/model-catalog/deploy-profiles/<kind>-benchmarks/get
    with the file's ``kind`` and ``path``. The profile's own ai-deploy.yaml as written,
    its journal and its license names: GET .../deploy-profiles/document/get. Running the
    checker again now: POST .../deploy-profiles/check (writes nothing). 404 for a
    profile the catalog does not hold, 422 for one that does not read (its reason in
    the list's ``errors``), 503 for a catalog whose state could not be built.
    """
    profile, entry, checked_at = await _built_entry(database_session, model_catalog_id, deploy_profile_path)
    assert profile.stored_check_result is not None  # checked by _built_entry
    return deploy_profile_record(entry, profile.model_catalog_revision_id, profile.stored_check_result, checked_at)


async def _benchmark_file(
    database_session: AsyncSession,
    kind: BenchmarkKind,
    model_catalog_id: str,
    deploy_profile_path: str,
    path: str,
):
    profile, entry, _checked_at = await _built_entry(database_session, model_catalog_id, deploy_profile_path)
    answer = deploy_profile_benchmark_file(entry, kind, path, profile.model_catalog_revision_id)
    if answer is None:
        raise HTTPException(
            status_code=HTTPStatus.NOT_FOUND,
            detail=(
                f"Deploy profile {deploy_profile_path!r} of model catalog {model_catalog_id!r} "
                f"has no readable {kind} benchmark file {path!r}. GET "
                "/api/v1/model-catalog/deploy-profiles/get names each file under "
                "benchmark_files with its kind and path; a file that does not read is the "
                "checker's finding in its stored_check_result."
            ),
        )
    return answer


_BENCHMARK_PATH_DESCRIPTION = (
    "The benchmark file's path relative to the profile, exactly as GET "
    "/api/v1/model-catalog/deploy-profiles/get names it under benchmark_files."
)


@router.get("/performance-benchmarks/get", **admin_ui(shared_with_agents()))
async def get_performance_benchmark(
    model_catalog_id: str = Query(..., description=_MODEL_CATALOG_ID_DESCRIPTION),
    deploy_profile_path: str = Query(..., description=_DEPLOY_PROFILE_PATH_DESCRIPTION),
    path: str = Query(..., description=_BENCHMARK_PATH_DESCRIPTION),
    _user: User = Depends(require_permission(Permission.MODEL_CATALOG_READ)),
    database_session: AsyncSession = Depends(get_session),
) -> DeployProfilePerformanceBenchmarkFile:
    """One performance (text generation) benchmark file of a deploy profile in full:
    ``benchmark`` is the file as written (every workload and level), and
    ``computed_figures`` the peak rates the control plane computes from it. Exactly the
    file named, never "the newest". Read-only."""
    answer = await _benchmark_file(database_session, "performance", model_catalog_id, deploy_profile_path, path)
    assert isinstance(answer, DeployProfilePerformanceBenchmarkFile)
    return answer


@router.get("/embedding-benchmarks/get", **admin_ui(shared_with_agents()))
async def get_embedding_benchmark(
    model_catalog_id: str = Query(..., description=_MODEL_CATALOG_ID_DESCRIPTION),
    deploy_profile_path: str = Query(..., description=_DEPLOY_PROFILE_PATH_DESCRIPTION),
    path: str = Query(..., description=_BENCHMARK_PATH_DESCRIPTION),
    _user: User = Depends(require_permission(Permission.MODEL_CATALOG_READ)),
    database_session: AsyncSession = Depends(get_session),
) -> DeployProfileEmbeddingBenchmarkFile:
    """One embeddings benchmark file of a deploy profile in full: ``benchmark`` as
    written, ``computed_figures`` its peak figures. Exactly the file named. Read-only."""
    answer = await _benchmark_file(database_session, "embedding", model_catalog_id, deploy_profile_path, path)
    assert isinstance(answer, DeployProfileEmbeddingBenchmarkFile)
    return answer


@router.get("/ocr-benchmarks/get", **admin_ui(shared_with_agents()))
async def get_ocr_benchmark(
    model_catalog_id: str = Query(..., description=_MODEL_CATALOG_ID_DESCRIPTION),
    deploy_profile_path: str = Query(..., description=_DEPLOY_PROFILE_PATH_DESCRIPTION),
    path: str = Query(..., description=_BENCHMARK_PATH_DESCRIPTION),
    _user: User = Depends(require_permission(Permission.MODEL_CATALOG_READ)),
    database_session: AsyncSession = Depends(get_session),
) -> DeployProfileOcrBenchmarkFile:
    """One OCR benchmark file of a deploy profile in full: ``benchmark`` as written,
    ``computed_figures`` its peak figures. Exactly the file named. Read-only."""
    answer = await _benchmark_file(database_session, "ocr", model_catalog_id, deploy_profile_path, path)
    assert isinstance(answer, DeployProfileOcrBenchmarkFile)
    return answer


@router.get("/decision-benchmarks/get", **admin_ui(shared_with_agents()))
async def get_decision_benchmark(
    model_catalog_id: str = Query(..., description=_MODEL_CATALOG_ID_DESCRIPTION),
    deploy_profile_path: str = Query(..., description=_DEPLOY_PROFILE_PATH_DESCRIPTION),
    path: str = Query(..., description=_BENCHMARK_PATH_DESCRIPTION),
    _user: User = Depends(require_permission(Permission.MODEL_CATALOG_READ)),
    database_session: AsyncSession = Depends(get_session),
) -> DeployProfileDecisionBenchmarkFile:
    """One decision benchmark file of a deploy profile in full: ``benchmark`` as
    written, ``computed_figures`` its peak figures. Exactly the file named. Read-only."""
    answer = await _benchmark_file(database_session, "decision", model_catalog_id, deploy_profile_path, path)
    assert isinstance(answer, DeployProfileDecisionBenchmarkFile)
    return answer


@router.get("/agentic-benchmarks/get", **admin_ui(shared_with_agents()))
async def get_agentic_benchmark(
    model_catalog_id: str = Query(..., description=_MODEL_CATALOG_ID_DESCRIPTION),
    deploy_profile_path: str = Query(..., description=_DEPLOY_PROFILE_PATH_DESCRIPTION),
    path: str = Query(..., description=_BENCHMARK_PATH_DESCRIPTION),
    _user: User = Depends(require_permission(Permission.MODEL_CATALOG_READ)),
    database_session: AsyncSession = Depends(get_session),
) -> DeployProfileAgenticBenchmarkFile:
    """One agentic benchmark file of a deploy profile in full, with every task line:
    ``benchmark`` as written, ``computed_figures`` its figures. Exactly the file named.
    Read-only."""
    answer = await _benchmark_file(database_session, "agentic", model_catalog_id, deploy_profile_path, path)
    assert isinstance(answer, DeployProfileAgenticBenchmarkFile)
    return answer


__all__ = ["router"]
