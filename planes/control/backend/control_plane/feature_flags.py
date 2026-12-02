"""The control plane's feature flags: which features this control plane shows.

One registry, here, and the control plane decides: every flag is resolved from the
deployment's facts and sent in ``GET /api/version`` (``features``), which the page and
agents already read. The page shows or hides a flagged feature by its flag and computes
nothing; showing an element only when its flag is on is the conditional UI the human
directing the UI asked for (2026-10-04), and this registry is where that request is
written down.

A flag says when it is on:

- ``DEVELOPMENT_CHECKOUT_ONLY``: only when the control plane runs from a development
  checkout (``CONTROL_PLANE_DEVELOPMENT_CHECKOUT``): work in progress that an installed
  control plane does not offer yet.
- ``BETA``: when an administrator switched it on under Configuration -> Beta features.
  Each beta feature has its own switch; the names that are on are the
  ``beta_features_enabled`` column of ``control_plane_settings``.

A flag gates the feature's endpoints too, not only its page: a route or a Socket.IO
command of a feature that is off refuses with ``feature_disabled_message``.
"""

from collections.abc import Awaitable, Callable
from enum import StrEnum
from typing import Annotated

from fastapi import Depends, HTTPException, status
from pydantic import BaseModel, ConfigDict
from sqlalchemy.ext.asyncio import AsyncSession

from control_plane.database import get_session

from control_plane.models import ControlPlaneSettingsRow

#: The settings row's key (``control_plane.settings_api``).
_SETTINGS_KEY = 1


class FeatureAvailability(StrEnum):
    """When a flagged feature is on."""

    #: Only on a control plane running from a development checkout.
    DEVELOPMENT_CHECKOUT_ONLY = "development_checkout_only"
    #: When an administrator switched it on under Configuration -> Beta features.
    BETA = "beta"


class FeatureFlag(BaseModel):
    """One flagged feature: its name in ``features``, and when it is on."""

    model_config = ConfigDict(strict=True, extra="forbid", frozen=True)

    name: str
    availability: FeatureAvailability
    #: The feature's name on the Configuration page.
    title: str
    #: What the feature is, for the Configuration page and whoever reads this registry.
    description: str


DEVOPS_AGENT = FeatureFlag(
    name="devops_agent",
    availability=FeatureAvailability.BETA,
    title="DevOps agent",
    description=(
        "An assistant that investigates this deployment with the control plane's own API: "
        "the DevOps Agent page, and the Investigate with agent actions that open it."
    ),
)
LOCATIONS = FeatureFlag(
    name="locations",
    availability=FeatureAvailability.BETA,
    title="Locations page",
    description="The Locations page: where inference nodes and their services are. Work in progress.",
)

#: Every flagged feature. A feature without an entry here is always on.
FEATURE_FLAGS: tuple[FeatureFlag, ...] = (DEVOPS_AGENT, LOCATIONS)

#: The beta features, in the order the Configuration page lists them.
BETA_FEATURES: tuple[FeatureFlag, ...] = tuple(
    flag for flag in FEATURE_FLAGS if flag.availability is FeatureAvailability.BETA
)

#: Where an administrator switches a beta feature on, in the words of the page.
BETA_FEATURES_LOCATION = "Configuration → Beta features"


def beta_feature_named(name: str) -> FeatureFlag | None:
    """The beta feature with this name, or None when the registry has none."""
    return next((flag for flag in BETA_FEATURES if flag.name == name), None)


async def enabled_beta_feature_names(database_session: AsyncSession) -> frozenset[str]:
    """The beta features switched on; none before the settings row exists."""
    row = await database_session.get(ControlPlaneSettingsRow, _SETTINGS_KEY)
    return frozenset(row.beta_features_enabled) if row is not None else frozenset()


async def feature_enabled(flag: FeatureFlag, database_session: AsyncSession) -> bool:
    """Whether a flagged feature is on for this control plane."""
    match flag.availability:
        case FeatureAvailability.DEVELOPMENT_CHECKOUT_ONLY:
            from control_plane.config import settings

            return settings.control_plane_development_checkout
        case FeatureAvailability.BETA:
            return flag.name in await enabled_beta_feature_names(database_session)


async def resolved_features(database_session: AsyncSession) -> dict[str, bool]:
    """Every flagged feature by name, on or off for this control plane."""
    return {flag.name: await feature_enabled(flag, database_session) for flag in FEATURE_FLAGS}


def feature_disabled_message(flag: FeatureFlag) -> str:
    """The refusal of an endpoint whose feature is off: what is off and where to switch
    it on."""
    if flag.availability is FeatureAvailability.BETA:
        return (
            f"The {flag.title} is a beta feature, and it is switched off on this control "
            f"plane. An administrator switches it on under {BETA_FEATURES_LOCATION}."
        )
    return (
        f"The {flag.title} is not available on this control plane: it is offered only "
        "when the control plane runs from a development checkout."
    )


def require_feature(flag: FeatureFlag) -> Callable[..., Awaitable[None]]:
    """A route dependency that refuses every request while ``flag`` is off: 403 with
    the reason and where to switch it on. Put it on the feature's router, so a route
    added later is gated as well."""

    async def feature_is_on(
        database_session: Annotated[AsyncSession, Depends(get_session)],
    ) -> None:
        if not await feature_enabled(flag, database_session):
            raise HTTPException(
                status_code=status.HTTP_403_FORBIDDEN,
                detail=feature_disabled_message(flag),
            )

    return feature_is_on
