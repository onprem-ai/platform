"""Configuration → Providers: the parties model weights are downloaded from, and what an
operator sets for each.

A model weight provider (``control_plane.model_weight_providers``: ``onprem-ai``,
``huggingface``) is where the inference nodes download model weights from. Each has one
row in ``model_weight_providers`` with the signing policy for its weights. OnPrem AI
model storage signs its weights, so the inference nodes verify them with that
provider's policy (``DesiredState.model_storage``); Hugging Face publishes no signatures,
so its policy is shown but never applied. The access a provider needs: OnPrem AI model
storage takes the license key (``/api/config/license-key``); Hugging Face takes an
optional access token, stored here, which the inference nodes download gated and
private repositories with (``control_plane.model_weight_provider_access_tokens``).

    GET  /api/v1/settings/model-weight-providers/list
    POST /api/v1/settings/model-weight-providers/update-signing-policy
    POST /api/v1/settings/model-weight-providers/set-access-token
    POST /api/v1/settings/model-weight-providers/clear-access-token
"""

from datetime import UTC, datetime
from typing import Literal

from fastapi import APIRouter, Depends, HTTPException, Request, status
from pydantic import BaseModel, ConfigDict, Field
from sqlalchemy import func, select
from sqlalchemy.ext.asyncio import AsyncSession

from control_plane.agent_reads import shared_with_agents
from control_plane.admin_ui import admin_ui
from control_plane.atomicity import insert_if_absent
from control_plane.audit import AuditTarget, AuditTrigger, UserActor, record_audit
from control_plane.audit_refusals import audited
from control_plane.auth import require_permission
from control_plane.config import settings
from control_plane.database import get_session
from control_plane.model_signing_trust import ModelSigningTrust, model_signing_trust
from control_plane.model_weight_provider_access_tokens import (
    ACCESS_TOKEN_PROVIDERS,
    MalformedAccessTokenError,
    checked_access_token,
    clear_huggingface_access_token,
    huggingface_access_token_is_configured,
    store_huggingface_access_token,
)
from control_plane.model_weight_providers import provider_names
from control_plane.models import (
    DesiredInferenceNodeCachedFileSetRow,
    InferenceNodeRow,
    CachedFileSetProviderSigningPolicyRow,
)
from control_plane.permissions import Permission
from control_plane.schemas import User

router = APIRouter(prefix="/api/v1/settings/model-weight-providers", tags=["settings"])

#: How each provider is named to people, and whether it signs its model weights.
_PROVIDER_LABELS: dict[str, str] = {
    "onprem-ai": "OnPrem AI model storage",
    "huggingface": "Hugging Face",
}
#: The providers whose weights the inference nodes verify. Hugging Face publishes no
#: signatures, so its policy is never applied.
_SIGNING_PROVIDERS = frozenset({"onprem-ai"})
_UNSIGNED_REASON = (
    "Hugging Face publishes no signatures for its model weights, so the inference nodes "
    "cannot verify them; they check each file's SHA-256 against the repository."
)


class ModelWeightProviderView(BaseModel):
    """One model weight provider with its settings and how much the nodes hold of it."""

    model_config = ConfigDict(extra="forbid", strict=True)

    provider: str = Field(description="The provider's name, as deploy profiles' weight sources name it.")
    label: str = Field(description="How the provider is named to people.")
    access: Literal["license-key", "access-token", "none"] = Field(
        description=(
            "What the provider downloads with: 'license-key', the OnPrem AI license key "
            "(GET /api/config/license-key); 'access-token', an optional access token stored "
            "with set-access-token, needed only for gated and private repositories; 'none', "
            "nothing."
        )
    )
    access_token_configured: bool | None = Field(
        description=(
            "Whether an access token is stored for the provider: true or false when its "
            "access is 'access-token', null for every other provider. The token itself is "
            "never returned."
        )
    )
    access_token_unavailable_reason: str | None = Field(
        description=(
            "Why the provider takes no access token; null for a provider that takes one."
        )
    )
    signs_model_weights: bool = Field(
        description="Whether the provider signs its model weights, so the policy below applies."
    )
    signing_unavailable_reason: str | None = Field(
        description="Why the signing policy does not apply to this provider; null when it does."
    )
    verify_signatures: bool
    sigstore_identity: str | None
    sigstore_issuer: str | None
    model_weight_count: int = Field(
        description="How many model weights the inference nodes are asked to hold from it."
    )
    updated_at: datetime


class ModelWeightProviderList(BaseModel):
    model_config = ConfigDict(extra="forbid", strict=True)

    model_weight_providers: list[ModelWeightProviderView]


class SetAccessTokenRequest(BaseModel):
    """The access token the inference nodes download a provider's gated and private
    repositories with."""

    model_config = ConfigDict(extra="forbid", strict=True)

    provider: str = Field(
        min_length=1,
        max_length=64,
        description="The provider, as listed. Only a provider whose access is 'access-token' takes one.",
    )
    # No length or pattern here on purpose: a validation refusal repeats the value it
    # refuses, and this value is a secret. The route checks it and answers with the
    # reason alone.
    access_token: str = Field(
        description=(
            "The access token as the provider shows it (for Hugging Face: a token with read "
            "access, from an account that accepted the terms of the gated repositories to "
            "download), at most 512 characters on one line; surrounding whitespace is "
            "stripped. It is stored encrypted, replaces any stored token, is sent to every "
            "inference node, and is never returned by any operation."
        ),
    )


class ClearAccessTokenRequest(BaseModel):
    """The provider whose stored access token is removed."""

    model_config = ConfigDict(extra="forbid", strict=True)

    provider: str = Field(min_length=1, max_length=64, description="The provider, as listed.")


class UpdateSigningPolicyRequest(BaseModel):
    """One provider's signing policy. The whole policy is one statement: every field is
    part of every update, so a change cannot leave half a policy behind."""

    model_config = ConfigDict(extra="forbid", strict=True)

    provider: str = Field(min_length=1, max_length=64, description="The provider, as listed.")
    verify_signatures: bool = Field(
        description=(
            "Whether inference nodes verify the Sigstore signatures of the provider's model "
            "weights before using them: true to verify, false to download without verification."
        )
    )
    sigstore_identity: str | None = Field(
        default=None,
        max_length=255,
        description=(
            "The signer identity the signatures must carry: the exact subject alternative "
            "name of the signing certificate (a URI such as "
            "https://onprem.ai/signing/model-weights, an email, or a workflow URL). Blank "
            "means not set; with verification on and no identity, the inference nodes "
            "report the missing setting instead of downloading."
        ),
    )
    sigstore_issuer: str | None = Field(
        default=None,
        max_length=255,
        description=(
            "Optional OIDC issuer URL the signing certificate must carry, for signatures made "
            "with an online sign-in. Blank means not checked: OnPrem AI's certificates carry "
            "no issuer, and an issuer set for them makes every download fail."
        ),
    )


def _blank_is_none(value: str | None) -> str | None:
    if value is None:
        return None
    stripped = value.strip()
    return stripped or None


async def ensure_model_weight_provider_rows(database_session: AsyncSession) -> None:
    """Give every provider its row, with the installation's signing policy settings
    (MODEL_STORAGE_VERIFY_SIGNATURES, MODEL_STORAGE_SIGSTORE_IDENTITY,
    MODEL_STORAGE_SIGSTORE_ISSUER) as its first policy. A row that exists keeps its
    policy: these settings seed a row once, at its creation."""
    existing = set((await database_session.scalars(select(CachedFileSetProviderSigningPolicyRow.provider))).all())
    missing = [name for name in provider_names() if name not in existing]
    for name in missing:
        # An upsert: two control-plane backend instances starting at once both
        # proceed, and the row exists exactly once.
        await insert_if_absent(
            database_session,
            CachedFileSetProviderSigningPolicyRow,
            {
                "provider": name,
                "verify_signatures": settings.model_storage_verify_signatures,
                "sigstore_identity": _blank_is_none(settings.model_storage_sigstore_identity),
                "sigstore_issuer": _blank_is_none(settings.model_storage_sigstore_issuer),
                "updated_at": datetime.now(UTC),
            },
        )
    if missing:
        await database_session.commit()


def _access_of(provider: str) -> Literal["license-key", "access-token", "none"]:
    if provider == "onprem-ai":
        return "license-key"
    if provider in ACCESS_TOKEN_PROVIDERS:
        return "access-token"
    return "none"


def _no_access_token_reason(provider: str) -> str:
    """Why a provider takes no access token, in the words the page and a refusal show."""
    label = _PROVIDER_LABELS.get(provider, provider)
    if _access_of(provider) == "license-key":
        return (
            f"{label} takes no access token: its downloads use the license key. Set it "
            "under Configuration → General → License Key."
        )
    return f"{label} takes no access token: its model weights download without one."


def _refuse_a_provider_without_an_access_token(provider: str) -> None:
    """404 for a provider that does not exist, 409 for one that takes no access token."""
    if provider not in provider_names():
        raise HTTPException(
            status_code=status.HTTP_404_NOT_FOUND,
            detail=(
                f"No model weight provider is named {provider!r}. The providers "
                f"are: {', '.join(provider_names())}."
            ),
        )
    if provider not in ACCESS_TOKEN_PROVIDERS:
        raise HTTPException(
            status_code=status.HTTP_409_CONFLICT, detail=_no_access_token_reason(provider)
        )


async def _views(database_session: AsyncSession) -> list[ModelWeightProviderView]:
    await ensure_model_weight_provider_rows(database_session)
    rows = {row.provider: row for row in (await database_session.scalars(select(CachedFileSetProviderSigningPolicyRow))).all()}
    counts: dict[str, int] = {
        provider: int(count)
        for provider, count in (
            await database_session.execute(
                select(DesiredInferenceNodeCachedFileSetRow.provider, func.count()).group_by(
                    DesiredInferenceNodeCachedFileSetRow.provider
                )
            )
        ).tuples()
    }
    access_token_configured = await huggingface_access_token_is_configured(database_session)
    views = []
    for name in provider_names():
        row = rows[name]
        signs = name in _SIGNING_PROVIDERS
        views.append(
            ModelWeightProviderView(
                provider=name,
                label=_PROVIDER_LABELS.get(name, name),
                access=_access_of(name),
                access_token_configured=(
                    access_token_configured if name in ACCESS_TOKEN_PROVIDERS else None
                ),
                access_token_unavailable_reason=(
                    None if name in ACCESS_TOKEN_PROVIDERS else _no_access_token_reason(name)
                ),
                signs_model_weights=signs,
                signing_unavailable_reason=None if signs else _UNSIGNED_REASON,
                verify_signatures=row.verify_signatures,
                sigstore_identity=row.sigstore_identity,
                sigstore_issuer=row.sigstore_issuer,
                model_weight_count=counts.get(name, 0),
                updated_at=row.updated_at if row.updated_at.tzinfo else row.updated_at.replace(tzinfo=UTC),
            )
        )
    return views


@router.get("/list", **admin_ui(shared_with_agents()))
async def list_model_weight_providers(
    _user: User = Depends(require_permission(Permission.SETTINGS_READ)),
    database_session: AsyncSession = Depends(get_session),
) -> ModelWeightProviderList:
    """Every model weight provider with its signing policy, for Configuration → Providers."""
    return ModelWeightProviderList(model_weight_providers=await _views(database_session))


@router.get("/model-signing-trust", **admin_ui(shared_with_agents()))
async def get_model_signing_trust(
    _user: User = Depends(require_permission(Permission.SETTINGS_READ)),
) -> ModelSigningTrust:
    """The certificate authorities every inference node checks model weight signatures
    against: built into the inference node's release. Read only; a provider's signing
    policy (signer identity, optional issuer) narrows which certificates from these
    authorities it accepts."""
    try:
        return model_signing_trust()
    except ValueError as error:
        raise HTTPException(status_code=status.HTTP_500_INTERNAL_SERVER_ERROR, detail=str(error)) from error


@router.post("/update-signing-policy", **admin_ui(audited("model-weight-provider.update-signing-policy")))
async def update_signing_policy(
    update_request: UpdateSigningPolicyRequest,
    request: Request,
    user: User = Depends(require_permission(Permission.SETTINGS_WRITE)),
    database_session: AsyncSession = Depends(get_session),
) -> ModelWeightProviderList:
    """Set a model weight provider's signing policy. The inference nodes receive the
    OnPrem AI provider's policy in their next desired state, so each registered node is
    told at once; a Hugging Face policy is refused, as its weights carry no signatures."""
    await ensure_model_weight_provider_rows(database_session)
    row = await database_session.get(CachedFileSetProviderSigningPolicyRow, update_request.provider, with_for_update=True)
    if row is None:
        raise HTTPException(
            status_code=status.HTTP_404_NOT_FOUND,
            detail=(
                f"No model weight provider is named {update_request.provider!r}. The providers "
                f"are: {', '.join(provider_names())}."
            ),
        )
    if row.provider not in _SIGNING_PROVIDERS:
        raise HTTPException(status_code=status.HTTP_409_CONFLICT, detail=_UNSIGNED_REASON)
    row.verify_signatures = update_request.verify_signatures
    row.sigstore_identity = _blank_is_none(update_request.sigstore_identity)
    row.sigstore_issuer = _blank_is_none(update_request.sigstore_issuer)
    row.updated_at = datetime.now(UTC)
    await record_audit(
        database_session,
        action="model-weight-provider.update-signing-policy",
        trigger=AuditTrigger(
            kind="api",
            context={"method": "POST", "route": "/api/v1/settings/model-weight-providers/update-signing-policy"},
        ),
        actor=UserActor(actor_user_id=user.user_id, actor_username=user.username),
        targets=[AuditTarget(kind="model-weight-provider", id=row.provider)],
        parameters={
            "provider": row.provider,
            "verify_signatures": row.verify_signatures,
            "sigstore_identity": row.sigstore_identity,
            "sigstore_issuer": row.sigstore_issuer,
        },
        outcome="succeeded",
    )
    await database_session.commit()
    await _tell_every_inference_node(request, database_session)
    return ModelWeightProviderList(model_weight_providers=await _views(database_session))


async def _tell_every_inference_node(request: Request, database_session: AsyncSession) -> None:
    """Each registered node is sent a new desired state, which carries the change."""
    from control_plane.model_weights import announce_desired_state_change

    for inference_node_id in (await database_session.scalars(select(InferenceNodeRow.inference_node_id))).all():
        await announce_desired_state_change(request, inference_node_id)


@router.post("/set-access-token", **admin_ui(audited("model-weight-provider.set-access-token")))
async def set_access_token(
    set_request: SetAccessTokenRequest,
    request: Request,
    user: User = Depends(require_permission(Permission.MODEL_WEIGHT_PROVIDER_ACCESS_TOKENS_WRITE)),
    database_session: AsyncSession = Depends(get_session),
) -> ModelWeightProviderList:
    """Store the access token the inference nodes download a provider's gated and private
    repositories with, replacing any stored token; the answer is the provider list, which
    reports only that a token is configured.

    Hugging Face is the provider that takes one: public repositories download without
    it, and a gated repository downloads only with the token of an account that accepted
    its terms on huggingface.co. The token is stored encrypted and sent to every
    registered inference node at once, in its next desired state; the node sends it to
    Hugging Face and to no other host. It is not checked against Hugging Face here: a
    token Hugging Face refuses shows as the reason of the download that needed it.
    Refused with 409 for a provider that takes no access token, 404 for an unknown
    provider, and 422 with the reason for a token that is empty, longer than 512
    characters, or not on one line of plain characters; nothing is stored then. Remove
    the token with clear-access-token.
    """
    _refuse_a_provider_without_an_access_token(set_request.provider)
    try:
        secret_access_token = checked_access_token(set_request.access_token)
    except MalformedAccessTokenError as error:
        raise HTTPException(
            status_code=status.HTTP_422_UNPROCESSABLE_ENTITY, detail=str(error)
        ) from error
    await store_huggingface_access_token(database_session, secret_access_token)
    await record_audit(
        database_session,
        action="model-weight-provider.set-access-token",
        trigger=AuditTrigger(
            kind="api",
            context={"method": "POST", "route": "/api/v1/settings/model-weight-providers/set-access-token"},
        ),
        actor=UserActor(actor_user_id=user.user_id, actor_username=user.username),
        targets=[AuditTarget(kind="model-weight-provider", id=set_request.provider)],
        parameters={"provider": set_request.provider},
        outcome="succeeded",
    )
    await database_session.commit()
    await _tell_every_inference_node(request, database_session)
    return ModelWeightProviderList(model_weight_providers=await _views(database_session))


@router.post("/clear-access-token", **admin_ui(audited("model-weight-provider.clear-access-token")))
async def clear_access_token(
    clear_request: ClearAccessTokenRequest,
    request: Request,
    user: User = Depends(require_permission(Permission.MODEL_WEIGHT_PROVIDER_ACCESS_TOKENS_WRITE)),
    database_session: AsyncSession = Depends(get_session),
) -> ModelWeightProviderList:
    """Remove a provider's stored access token; the answer is the provider list.

    Every registered inference node is told at once and downloads without a token from
    then on, so only public repositories download; model weights already on a node stay.
    Clearing when no token is stored changes nothing and succeeds. Refused with 409 for
    a provider that takes no access token and 404 for an unknown provider. Store a token
    with set-access-token.
    """
    _refuse_a_provider_without_an_access_token(clear_request.provider)
    removed = await clear_huggingface_access_token(database_session)
    await record_audit(
        database_session,
        action="model-weight-provider.clear-access-token",
        trigger=AuditTrigger(
            kind="api",
            context={"method": "POST", "route": "/api/v1/settings/model-weight-providers/clear-access-token"},
        ),
        actor=UserActor(actor_user_id=user.user_id, actor_username=user.username),
        targets=[AuditTarget(kind="model-weight-provider", id=clear_request.provider)],
        parameters={"provider": clear_request.provider},
        outcome="succeeded",
    )
    await database_session.commit()
    if removed:
        await _tell_every_inference_node(request, database_session)
    return ModelWeightProviderList(model_weight_providers=await _views(database_session))
