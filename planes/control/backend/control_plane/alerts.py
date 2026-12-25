"""The alerts API: the control plane's relay of the central alert evaluation.

The Alerts page reads this. Alert rules are evaluated by the control plane's
vmalert service against the central VictoriaMetrics -- the observability
principle: the inference node produces signals; the control plane judges,
records, and notifies. This module is the read side of that judgement: it
relays vmalert's rule catalog and active-alert state, and reports whether
notification receivers are configured. It stores nothing. vmalert writes the
ALERTS series into VictoriaMetrics, which is the durable alert history.

The write side is acknowledging and silencing an active alert instance, through
Alertmanager's silences (control_plane.alert_silences): the reads join the active
silences into the instances, so the page shows which are held, and the navigation
count leaves a held instance out.

Fail-loudly is the contract for both reads: an unreachable evaluation service
raises 502 with the complete reason, because an empty answer must never read
as "no open alerts" (the previous platform's 2026-07-07 incident: partial
alert data hid 8 firing alerts). A deployment that named no evaluation
service is a different, earlier failure: 503 "not configured", so an operator
can tell a missing deployment setting from a broken one.
"""

import logging
import uuid
from datetime import UTC, datetime, timedelta
from typing import Annotated, Any, Literal

import httpx
import yaml
from fastapi import APIRouter, Depends, HTTPException, Query, Request, status
from pydantic import BaseModel, ConfigDict, Field
from sqlalchemy import select
from sqlalchemy.exc import SQLAlchemyError
from sqlalchemy.ext.asyncio import AsyncSession

from control_plane.agent_reads import agents_only, replaced_for_agents, shared_with_agents
from control_plane.alert_silences import (
    ACKNOWLEDGEMENT_WINDOW,
    MAXIMUM_SILENCE_MINUTES,
    AlertSilence,
    acknowledgements_to_extend,
    alert_silence_of,
    comment_of,
    is_active,
    isoformat_z,
    matchers_of,
    silence_holding,
)
from control_plane.audit import AuditTarget, AuditTrigger, UserActor, record_audit
from control_plane.audit_refusals import audited
from control_plane.auth import require_permission, User
from control_plane.permissions import Permission
from control_plane.database import get_session
from control_plane.models import InferenceNodeRow
from control_plane.outbound_http import AsyncHttpClient
from control_plane.admin_ui import admin_ui
from control_plane.request_identity import source_address_of

logger = logging.getLogger("uvicorn.error")

router = APIRouter(prefix="/api/v1/alerts", tags=["alerts"])

#: The label this relay adds so the Alerts page can show and filter by the
#: node's NAME beside its id: the series labels and vmalert's rendered
#: annotations carry the node's UUID only, and an operator reads a name
#: faster. The UUID label stays -- it is the join key for everything else.
INFERENCE_NODE_LABEL = "inference_node"

# Severity values that mark a rule as EXPECTED to fire (heartbeats like the
# Watchdog, informational conditions). Expected rules are shown but must not
# be presented or counted as errors. Only an EXPLICIT label opts a rule in:
# a rule with no severity label has no severity (None, never a word standing in
# for one) and stays in the error tier, so an unlabeled real alert can never be
# silently downgraded.
EXPECTED_SEVERITIES = ("info", "none")

_STRICT = ConfigDict(extra="forbid")


def _declared_severity(labels: dict[str, str]) -> str | None:
    """The severity a rule's labels declare, or None when they declare none."""
    severity = labels.get("severity")
    return None if severity is None else str(severity)


def classify_severity_as_expected(labels: dict[str, str]) -> bool:
    """True when the rule's labels EXPLICITLY declare severity info or none."""
    return labels.get("severity") in EXPECTED_SEVERITIES


class ActiveAlert(BaseModel):
    """One active instance of a rule. A rule fires once per unique label set,
    so labels are what distinguish otherwise identical-looking instances."""

    model_config = _STRICT

    labels: dict[str, str]
    value: str
    active_at: str
    # firing or pending -- the rule-level state only says "worst instance"
    state: str
    # Template-rendered per instance ({{ $labels.x }} substituted), unlike the
    # rule-level description which is the raw template
    annotations: dict[str, str]
    # The silence that holds this instance's notifications (acknowledged or
    # silenced); None when none does.
    silence: AlertSilence | None = None


class AlertRule(BaseModel):
    """One alert rule and its current state, as the Alerts page renders it."""

    model_config = _STRICT

    name: str
    state: str
    for_duration: str
    # The rule's severity label as its author wrote it; None when the rule declares
    # none. A rule without one is never expected: it counts as an error.
    severity: str | None
    # Expected rules (explicit severity info/none) may fire without being an
    # error -- e.g. the Watchdog heartbeat. The page renders them muted and
    # excludes them from error counts.
    is_expected: bool
    summary: str
    active_alerts: list[ActiveAlert]
    # Definition fields are None unless include_definitions=true: together
    # they roughly double the response bytes and only the rule-inspection
    # view needs them.
    expression: str | None = None
    description: str | None = None


class AlertRuleGroup(BaseModel):
    """One named rule group: the files in planes/control/alert-rules/."""

    model_config = _STRICT

    name: str
    rules: list[AlertRule]


class AlertRulesResponse(BaseModel):
    """The rule catalog read: every group, and the notification answer."""

    model_config = _STRICT

    groups: list[AlertRuleGroup]
    notification_configured: bool
    # Why the silences could not be read; None when they could. The instances are
    # then shown as not held, the side that hides nothing.
    silence_state_error: str | None = None


class ActiveAlertInstance(BaseModel):
    """One currently active (firing or pending) alert instance."""

    model_config = _STRICT

    name: str
    state: str
    # See AlertRule.severity: None when the alert's rule declares none.
    severity: str | None
    # See AlertRule.is_expected: explicit severity info/none = not an error
    is_expected: bool
    summary: str
    labels: dict[str, str]
    active_at: str
    value: str
    # See ActiveAlert.silence.
    silence: AlertSilence | None = None


class ActiveAlertsResponse(BaseModel):
    """The active read: only firing or pending alert instances."""

    model_config = _STRICT

    alerts: list[ActiveAlertInstance]
    # See AlertRulesResponse.silence_state_error.
    silence_state_error: str | None = None


class AlertCountSummary(BaseModel):
    """The live alert count the navigation bar streams to every page.

    Counts are alert RULES with at least one active error instance -- firing
    or pending, with the expected severities (info/none, the Watchdog
    heartbeat) and the acknowledged or silenced instances excluded, so a
    healthy pipeline never shows a number. A rule
    firing for three inference nodes counts once, as the Alerts page counts
    it: the badge and the page say the same number. ``evaluation_reachable`` false
    means the evaluation service could not be asked: the counts are the last
    known ones and ``updated_at`` names their age -- a stale count shown as
    current would read as "all quiet" exactly when nobody can know.
    """

    model_config = _STRICT

    total: int
    critical: int
    warning: int
    updated_at: datetime
    evaluation_reachable: bool


def count_active_error_alerts(
    alerts: list[ActiveAlertInstance],
    *,
    updated_at: datetime,
    evaluation_reachable: bool,
    previous: AlertCountSummary | None = None,
) -> AlertCountSummary:
    """Summarize active instances into the navigation-bar count: one per alert
    rule, whatever the number of its instances, by the rule's severity.

    ``previous`` is the fall-back when the evaluation service could not be
    asked: the last known counts, kept rather than zeroed -- zero would say
    "all quiet" at the exact moment nobody can know.
    """
    if not evaluation_reachable and previous is not None:
        return AlertCountSummary(
            total=previous.total,
            critical=previous.critical,
            warning=previous.warning,
            updated_at=previous.updated_at,
            evaluation_reachable=False,
        )
    # One entry per rule: a rule's instances share its name and its severity.
    error_rules = {
        alert.name: alert.severity
        for alert in alerts
        if not alert.is_expected and alert.silence is None
    }
    critical = sum(1 for severity in error_rules.values() if severity == "critical")
    warning = sum(1 for severity in error_rules.values() if severity == "warning")
    return AlertCountSummary(
        total=len(error_rules),
        critical=critical,
        warning=warning,
        updated_at=updated_at,
        evaluation_reachable=evaluation_reachable,
    )


def _format_duration(value: int | float | str) -> str:
    """Convert a duration (seconds as int/float, or already a string) to a
    compact human-readable form; vmalert reports `for` in both shapes."""
    if isinstance(value, str):
        return value
    total_seconds = int(value)
    if total_seconds == 0:
        return "0s"
    minutes, seconds = divmod(total_seconds, 60)
    hours, minutes = divmod(minutes, 60)
    parts = []
    if hours:
        parts.append(f"{hours}h")
    if minutes:
        parts.append(f"{minutes}m")
    if seconds:
        parts.append(f"{seconds}s")
    return "".join(parts)


class _NotificationServiceError(RuntimeError):
    """Alertmanager could not be asked for, or refused, a silence read or write.

    Carries the status and bounded body verbatim, as _EvaluationServiceError does.
    """


class _EvaluationServiceError(RuntimeError):
    """vmalert answered an error status, or the request itself failed.

    The message carries the status and bounded body verbatim, because
    "no data" and "could not ask" are states an operator can tell apart only
    if the difference survives the trip.
    """


class AlertsRelay:
    """The relay onto vmalert's and Alertmanager's HTTP APIs, over one pool.

    Built in the backend's lifespan when VMALERT_URL is set, closed with it.
    Every method raises rather than answering empty (see the module docstring
    for the two failure classes), except notification_configured, whose
    unreachable-Alertmanager case reads as not configured with a loud log:
    the rule catalog must stay readable when only the notification side is
    broken, and the flag's meaning ("receivers exist") is not "the router is
    up".
    """

    def __init__(self, *, vmalert_url: str, alertmanager_url: str, client: AsyncHttpClient):
        self._vmalert_url = vmalert_url.rstrip("/")
        self._alertmanager_url = alertmanager_url.rstrip("/")
        self._client = client
        # The navigation count's last silence-read failure, so the stream logs the
        # transition and not every tick.
        self._count_silence_failure: str | None = None

    @property
    def silences_available(self) -> bool:
        """Whether the deployment named a notification service to hold silences."""
        return bool(self._alertmanager_url)

    async def _alertmanager_call(
        self, method: str, path: str, *, json_body: dict[str, Any] | None = None
    ) -> httpx.Response:
        if not self._alertmanager_url:
            raise _NotificationServiceError(
                "the deployment names no notification service (ALERTMANAGER_URL is empty)"
            )
        try:
            response = await self._client.request(
                method, f"{self._alertmanager_url}{path}", json=json_body
            )
        except httpx.HTTPError as exc:
            raise _NotificationServiceError(
                f"the notification service is unreachable ({type(exc).__name__}): {exc}"
            ) from exc
        if not response.is_success:
            detail = response.text[:500]
            raise _NotificationServiceError(
                f"the notification service answered HTTP {response.status_code} to "
                f"{method} {path}: {detail or '<empty response body>'}"
            )
        return response

    async def fetch_active_silences(self) -> list[dict[str, Any]]:
        """Alertmanager's silences that hold now (state active)."""
        response = await self._alertmanager_call("GET", "/api/v2/silences")
        body = response.json()
        if not isinstance(body, list):
            raise _NotificationServiceError(
                f"the notification service answered its silence list with a "
                f"{type(body).__name__}, not a list"
            )
        return [silence for silence in body if isinstance(silence, dict) and is_active(silence)]

    async def put_silence(self, silence: dict[str, Any]) -> str:
        """Create a silence, or update the one its id names; answers its id."""
        response = await self._alertmanager_call("POST", "/api/v2/silences", json_body=silence)
        silence_id = response.json().get("silenceID")
        if not silence_id:
            raise _NotificationServiceError(
                f"the notification service answered a silence write without its id: "
                f"{response.text[:500]}"
            )
        return str(silence_id)

    async def fetch_silence(self, silence_id: str) -> dict[str, Any]:
        response = await self._alertmanager_call("GET", f"/api/v2/silence/{silence_id}")
        return response.json()

    async def expire_silence(self, silence_id: str) -> None:
        await self._alertmanager_call("DELETE", f"/api/v2/silence/{silence_id}")

    async def silence_state_of(
        self, label_sets: list[dict[str, str]]
    ) -> tuple[list[AlertSilence | None], str | None]:
        """The silence holding each label set, and why the silences could not be read
        (None when they could; every entry is then None too)."""
        if not self._alertmanager_url:
            return [None] * len(label_sets), None
        try:
            silences = await self.fetch_active_silences()
        except _NotificationServiceError as exc:
            return [None] * len(label_sets), str(exc)
        return [silence_holding(labels, silences) for labels in label_sets], None

    async def extend_acknowledgements(self) -> int:
        """One keep-alive round: extend the acknowledgements whose alert is still
        active (control_plane.alert_silences). Answers how many it extended."""
        if not self._alertmanager_url:
            return 0
        silences = await self.fetch_active_silences()
        if not silences:
            return 0
        alerts = await self.fetch_active_alerts()
        extensions = acknowledgements_to_extend(
            silences, [alert.labels for alert in alerts], datetime.now(UTC)
        )
        for extension in extensions:
            await self.put_silence(extension)
        return len(extensions)

    async def _vmalert_get(self, path: str) -> dict:
        try:
            response = await self._client.get(f"{self._vmalert_url}{path}")
        except httpx.HTTPError as exc:
            raise _EvaluationServiceError(
                f"the alert evaluation service is unreachable ({type(exc).__name__}): {exc}"
            ) from exc
        if not response.is_success:
            detail = response.text[:500]
            raise _EvaluationServiceError(
                f"the alert evaluation service answered HTTP {response.status_code} "
                f"to {path}: {detail or '<empty response body>'}"
            )
        return response.json()

    async def fetch_rule_groups(self, *, include_definitions: bool) -> list[AlertRuleGroup]:
        """The full rule catalog from vmalert's /api/v1/rules, alerting rules only."""
        body = await self._vmalert_get("/api/v1/rules")
        raw_groups = body.get("data", {}).get("groups", [])

        groups: list[AlertRuleGroup] = []
        for raw_group in raw_groups:
            rules: list[AlertRule] = []
            for raw_rule in raw_group.get("rules", []):
                if raw_rule.get("type") != "alerting":
                    continue
                annotations = raw_rule.get("annotations", {})
                labels = raw_rule.get("labels", {})
                active_alerts = [
                    ActiveAlert(
                        labels=alert.get("labels", {}),
                        value=str(alert.get("value", "")),
                        active_at=str(alert.get("activeAt", "")),
                        state=str(alert.get("state", "")),
                        annotations=alert.get("annotations", {}),
                    )
                    for alert in raw_rule.get("alerts", [])
                ]
                rules.append(
                    AlertRule(
                        name=str(raw_rule.get("name", "")),
                        state=str(raw_rule.get("state", "inactive")),
                        for_duration=_format_duration(raw_rule.get("duration", 0)),
                        severity=_declared_severity(labels),
                        is_expected=classify_severity_as_expected(labels),
                        summary=str(annotations.get("summary", "")),
                        active_alerts=active_alerts,
                        expression=(
                            str(raw_rule.get("query", "")) if include_definitions else None
                        ),
                        description=(
                            str(annotations.get("description", "")) if include_definitions else None
                        ),
                    )
                )
            if rules:
                groups.append(AlertRuleGroup(name=str(raw_group.get("name", "")), rules=rules))
        return groups

    async def fetch_active_alerts(self) -> list[ActiveAlertInstance]:
        """Only the currently active (firing or pending) instances."""
        body = await self._vmalert_get("/api/v1/alerts")
        raw_alerts = body.get("data", {}).get("alerts", [])
        return [
            ActiveAlertInstance(
                name=str(raw_alert.get("name", "")),
                state=str(raw_alert.get("state", "")),
                severity=_declared_severity(raw_alert.get("labels", {})),
                is_expected=classify_severity_as_expected(raw_alert.get("labels", {})),
                summary=str(raw_alert.get("annotations", {}).get("summary", "")),
                labels=raw_alert.get("labels", {}),
                active_at=str(raw_alert.get("activeAt", "")),
                value=str(raw_alert.get("value", "")),
            )
            for raw_alert in raw_alerts
        ]

    async def notification_configured(self) -> bool:
        """True when Alertmanager holds at least one non-blackhole receiver.

        An unreachable Alertmanager logs its complete reason and reads as not
        configured: the catalog read must not fail because the notification
        side is broken, and this flag answers "do receivers exist", which an
        unreachable router cannot vouch for either way.
        """
        if not self._alertmanager_url:
            return False
        try:
            response = await self._client.get(f"{self._alertmanager_url}/api/v2/status")
        except httpx.HTTPError as exc:
            logger.warning(
                "Could not reach the notification router for the alerts page "
                "(%s): %s; notification_configured reads as false",
                type(exc).__name__,
                exc,
            )
            return False
        if not response.is_success:
            logger.warning(
                "The notification router answered HTTP %d to its status read: %s; "
                "notification_configured reads as false",
                response.status_code,
                response.text[:200] or "<empty response body>",
            )
            return False
        body = response.json()
        # The status carries the effective configuration as YAML text
        # (config.original); some versions add a structured receivers array
        # beside it. Read whichever is there: a real receiver is any name
        # other than the built-in null and this platform's own default
        # (blackhole, control_plane/alertmanager_default.yaml).
        config = body.get("config", {})
        receivers = config.get("receivers")
        if receivers is None:
            original = str(config.get("original", ""))
            if not original:
                return False
            try:
                parsed = yaml.safe_load(original) or {}
            except yaml.YAMLError:
                logger.warning(
                    "The notification router's configuration could not be parsed "
                    "as YAML; notification_configured reads as false"
                )
                return False
            receivers = parsed.get("receivers", [])
        for receiver in receivers:
            if not isinstance(receiver, dict):
                continue
            name = receiver.get("name", "")
            if name not in ("", "null", "blackhole"):
                return True
        return False

    async def fetch_count_summary(
        self, previous: AlertCountSummary | None
    ) -> tuple[AlertCountSummary, str | None]:
        """One navigation-bar count: the alert rules with an active instance.

        Returns the summary and, when the evaluation service could not be
        asked, the complete reason (None when it could). Raises nothing --
        this feeds the always-running stream, where a failure is a payload
        state (the previous count, marked unreachable) and the caller logs
        the reachability transition, not every tick.
        """
        try:
            alerts = await self.fetch_active_alerts()
        except _EvaluationServiceError as exc:
            return (
                count_active_error_alerts(
                    [],
                    updated_at=datetime.now(UTC),
                    evaluation_reachable=False,
                    previous=previous,
                ),
                str(exc),
            )
        silences, silence_failure = await self.silence_state_of([alert.labels for alert in alerts])
        if silence_failure != self._count_silence_failure:
            if silence_failure is not None:
                logger.warning(
                    "The alert silences could not be read for the navigation count: %s; "
                    "acknowledged and silenced alerts are counted until they can",
                    silence_failure,
                )
            else:
                logger.info("The alert silences can be read again for the navigation count")
            self._count_silence_failure = silence_failure
        for alert, silence in zip(alerts, silences, strict=True):
            alert.silence = silence
        return (
            count_active_error_alerts(
                alerts, updated_at=datetime.now(UTC), evaluation_reachable=True
            ),
            None,
        )

    async def aclose(self) -> None:
        await self._client.aclose()


def alerts_relay_of(request: Request) -> AlertsRelay | None:
    """The process's relay, or None when the deployment named no evaluation
    service. None rather than an error is wrong here, so the endpoints turn
    it into an explicit 503: a deployment without alert evaluation is a
    configuration state an operator can act on, not a transient failure."""
    return getattr(request.app.state, "alerts_relay", None)


async def _inference_node_names(database_session: AsyncSession) -> dict[str, str]:
    """Every known inference node's id to its name: the nickname the operator
    gave the node, or its hostname when it has none."""
    rows = (
        await database_session.execute(
            select(InferenceNodeRow.inference_node_id, InferenceNodeRow.display_name)
        )
    ).tuples().all()
    return {str(node_id): display_name for node_id, display_name in rows}


async def attach_inference_node_labels(
    database_session: AsyncSession, label_sets: list[dict[str, str]]
) -> None:
    """Add the inference_node name label to every label set that carries a
    known inference_node_id, in place.

    A database failure logs its complete reason and leaves the label sets
    unchanged: the alert state is served without names rather than not
    served. The UUID label still identifies the node, so the read must not
    fail because the naming lookup did -- the alert state is the operator's
    urgent answer, the name is the convenience.
    """
    try:
        names = await _inference_node_names(database_session)
    except SQLAlchemyError as exc:
        logger.warning(
            "The inference-node names could not be read for the alerts page "
            "(%s): %s; the alerts are served with node ids only",
            type(exc).__name__,
            exc,
        )
        return
    for labels in label_sets:
        node_id = labels.get("inference_node_id")
        if node_id is not None and node_id in names:
            labels.setdefault(INFERENCE_NODE_LABEL, names[node_id])


def filter_rule_groups_by_state(
    groups: list[AlertRuleGroup], state: str | None
) -> list[AlertRuleGroup]:
    """Keep only rules in the given state; drop groups left empty. None keeps all."""
    if state is None:
        return groups
    filtered_groups = []
    for group in groups:
        matching_rules = [rule for rule in group.rules if rule.state == state]
        if matching_rules:
            filtered_groups.append(AlertRuleGroup(name=group.name, rules=matching_rules))
    return filtered_groups


_NOT_CONFIGURED_DETAIL = (
    "Alert rule evaluation is not configured for this control plane. The deployment "
    "must set VMALERT_URL before the Alerts page can show rule state."
)


@router.get(
    "/rules",
    response_model_exclude_none=True,
    **admin_ui(replaced_for_agents("alerts.rules_search")),
)
async def get_alert_rules(
    request: Request,
    _user: Annotated[User, Depends(require_permission(Permission.ALERTS_READ))],
    database_session: Annotated[AsyncSession, Depends(get_session)],
    include_definitions: Annotated[
        bool,
        Query(description="Include each rule's expression and description (~doubles the size)"),
    ] = False,
    state: Annotated[
        Literal["firing", "pending", "inactive"] | None,
        Query(description="Return only rules in this state; groups left empty are dropped"),
    ] = None,
) -> AlertRulesResponse:
    """The alert rule catalog and the notification answer.

    Compact by default: name, state, severity, summary, and active instances
    for every rule. include_definitions=true adds the expression and
    description, which only the rule-inspection view needs. state=firing
    narrows to open alerts; /api/v1/alerts/active stays the smallest answer
    to "are there any open alerts?".
    """
    relay = alerts_relay_of(request)
    if relay is None:
        raise HTTPException(status_code=503, detail=_NOT_CONFIGURED_DETAIL)
    try:
        groups = await relay.fetch_rule_groups(include_definitions=include_definitions)
    except _EvaluationServiceError as exc:
        raise HTTPException(status_code=502, detail=str(exc)) from exc
    instances = [alert for group in groups for rule in group.rules for alert in rule.active_alerts]
    silences, silence_state_error = await relay.silence_state_of(
        [alert.labels for alert in instances]
    )
    for alert, silence in zip(instances, silences, strict=True):
        alert.silence = silence
    await attach_inference_node_labels(database_session, [alert.labels for alert in instances])
    notification_configured = await relay.notification_configured()
    return AlertRulesResponse(
        groups=filter_rule_groups_by_state(groups, state),
        notification_configured=notification_configured,
        silence_state_error=silence_state_error,
    )


class AlertRuleRow(BaseModel):
    """One alert rule as the search answers it."""

    model_config = _STRICT

    name: str
    group: str
    state: str
    severity: str | None
    #: How long the condition holds before the rule fires.
    for_duration: str
    summary: str
    active_alert_count: int


class AlertRuleDefinition(AlertRuleRow):
    """The row with what the rule measures, answered when few rules match."""

    expression: str | None
    description: str | None


class AlertRulesSearchResponse(BaseModel):
    model_config = _STRICT

    rules: list[AlertRuleDefinition | AlertRuleRow]
    total: int
    notification_configured: bool


#: Up to this many matches carry their expression and description.
RULES_SEARCH_DEFINITIONS = 5
RULES_SEARCH_DEFAULT_LIMIT = 30


def search_alert_rules(
    groups: list[AlertRuleGroup],
    notification_configured: bool,
    query: str | None,
    limit: int,
) -> AlertRulesSearchResponse:
    """The rules whose name, group, summary, description or expression hold every word."""
    words = (query or "").casefold().split()
    found = [
        AlertRuleDefinition(
            name=rule.name,
            group=group.name,
            state=rule.state,
            severity=rule.severity,
            for_duration=rule.for_duration,
            summary=rule.summary,
            active_alert_count=len(rule.active_alerts),
            expression=rule.expression,
            description=rule.description,
        )
        for group in groups
        for rule in group.rules
        if all(
            word
            in " ".join(
                (rule.name, group.name, rule.summary, rule.description or "", rule.expression or "")
            ).casefold()
            for word in words
        )
    ]
    row_fields = set(AlertRuleRow.model_fields)
    return AlertRulesSearchResponse(
        rules=(
            list(found[:limit])
            if len(found) <= RULES_SEARCH_DEFINITIONS
            else [AlertRuleRow(**rule.model_dump(include=row_fields)) for rule in found[:limit]]
        ),
        total=len(found),
        notification_configured=notification_configured,
    )


@router.get("/rules/search", **agents_only())
async def search_alert_rules_route(
    request: Request,
    _user: Annotated[User, Depends(require_permission(Permission.ALERTS_READ))],
    query: Annotated[
        str | None,
        Query(max_length=200, description="Words in a rule, for example 'gpu temperature'."),
    ] = None,
    state: Annotated[
        Literal["firing", "pending", "inactive"] | None,
        Query(description="pending: the condition holds, not yet for for_duration."),
    ] = None,
    limit: Annotated[
        int, Query(ge=1, le=200, description="Rules to answer; total counts all.")
    ] = RULES_SEARCH_DEFAULT_LIMIT,
) -> AlertRulesSearchResponse:
    """The alert rules: what each watches, how long until it fires, its severity and state.
    With at most 5 matches, also each rule's expression and description.

    Alerts open now: active.
    """
    relay = alerts_relay_of(request)
    if relay is None:
        raise HTTPException(status_code=503, detail=_NOT_CONFIGURED_DETAIL)
    try:
        groups = await relay.fetch_rule_groups(include_definitions=True)
    except _EvaluationServiceError as exc:
        raise HTTPException(status_code=502, detail=str(exc)) from exc
    return search_alert_rules(
        filter_rule_groups_by_state(groups, state),
        await relay.notification_configured(),
        query,
        limit,
    )


@router.get("/active", **shared_with_agents())
async def get_active_alerts(
    request: Request,
    _user: Annotated[User, Depends(require_permission(Permission.ALERTS_READ))],
    database_session: Annotated[AsyncSession, Depends(get_session)],
) -> ActiveAlertsResponse:
    """Only the currently active (firing or pending) alert instances.

    The compact answer to "are there any open alerts?". The Watchdog alert
    fires always by design (the alerting pipeline heartbeat); it carries
    severity info and is_expected=true, so clients exclude it from error
    counts rather than reporting it as a problem.
    """
    relay = alerts_relay_of(request)
    if relay is None:
        raise HTTPException(status_code=503, detail=_NOT_CONFIGURED_DETAIL)
    try:
        alerts = await relay.fetch_active_alerts()
    except _EvaluationServiceError as exc:
        raise HTTPException(status_code=502, detail=str(exc)) from exc
    silences, silence_state_error = await relay.silence_state_of([alert.labels for alert in alerts])
    for alert, silence in zip(alerts, silences, strict=True):
        alert.silence = silence
    await attach_inference_node_labels(database_session, [alert.labels for alert in alerts])
    return ActiveAlertsResponse(alerts=alerts, silence_state_error=silence_state_error)


# --- Acknowledging and silencing (control_plane.alert_silences) -------------------------

#: The longest note kept with an acknowledgement or a silence; a longer one is cropped.
_MAXIMUM_NOTE_CHARACTERS = 1000

_ROUTE_PREFIX = "/api/v1/alerts"


class _AlertInstanceRequest(BaseModel):
    model_config = _STRICT

    labels: dict[str, str] = Field(
        min_length=1,
        description="The complete label set of one active alert instance, exactly as the "
        "alerts reads answer it (the inference_node name label they add may stay in). "
        "Names that one instance only: a part of its labels is refused with 404.",
    )
    comment: str = Field(
        default="",
        description="A note for the others: what is known, who works on it. Cropped at "
        f"{_MAXIMUM_NOTE_CHARACTERS} characters.",
    )


class AcknowledgeAlertRequest(_AlertInstanceRequest):
    """Acknowledge one active alert instance."""


class SilenceAlertRequest(_AlertInstanceRequest):
    """Silence one active alert instance for a fixed time."""

    duration_minutes: int = Field(
        ge=1,
        le=MAXIMUM_SILENCE_MINUTES,
        description="How long the silence holds, in minutes (at most one week), whatever "
        "the alert does meanwhile.",
    )


class EndSilenceRequest(BaseModel):
    """End an acknowledgement or a silence now."""

    model_config = _STRICT

    silence_id: uuid.UUID = Field(
        description="The silence_id of the alert instance's silence, as the alerts reads "
        "answer it."
    )


def _api_trigger(route: str) -> AuditTrigger:
    return AuditTrigger(
        kind="api",
        context={"method": "POST", "route": route, "request_id": str(uuid.uuid4())},
    )


def _cropped_note(comment: str) -> str:
    comment = comment.strip()
    if len(comment) <= _MAXIMUM_NOTE_CHARACTERS:
        return comment
    return comment[: _MAXIMUM_NOTE_CHARACTERS - 12] + " [shortened]"


def _relay_for_silences(request: Request, what: str) -> AlertsRelay:
    relay = alerts_relay_of(request)
    if relay is None:
        raise HTTPException(status_code=503, detail=_NOT_CONFIGURED_DETAIL)
    if not relay.silences_available:
        raise HTTPException(
            status_code=status.HTTP_409_CONFLICT,
            detail=(
                f"The alert was not {what}.\n"
                "Cause: no notification service runs with this control plane, and it "
                "holds the acknowledgements and silences.\n"
                "Fix: 1. Deploy the control plane with its alerting services."
            ),
        )
    return relay


def _notification_service_failed(what: str, exc: Exception) -> HTTPException:
    return HTTPException(
        status_code=502,
        detail=(
            f"The alert was not {what}.\n"
            f"Cause: {exc}.\n"
            "Fix: 1. Check the alerting services on the Status page. 2. Try again."
        ),
    )


def _is_the_instance(raw_labels: dict[str, str], given: dict[str, str]) -> bool:
    """The given labels name this instance: every label it has, with the same value,
    and nothing more than the name label the reads add."""
    if any(given.get(name) != value for name, value in raw_labels.items()):
        return False
    return set(given) - set(raw_labels) <= {INFERENCE_NODE_LABEL}


async def _active_instance(
    relay: AlertsRelay, labels: dict[str, str], what: str
) -> ActiveAlertInstance:
    """The active instance the labels name; refused when none is active or it is an
    expected alert, whose notifications prove the alerting works."""
    try:
        alerts = await relay.fetch_active_alerts()
    except _EvaluationServiceError as exc:
        raise HTTPException(status_code=502, detail=str(exc)) from exc
    instance = next((alert for alert in alerts if _is_the_instance(alert.labels, labels)), None)
    if instance is None:
        raise HTTPException(
            status_code=status.HTTP_404_NOT_FOUND,
            detail=(
                f"The alert was not {what}.\n"
                "Cause: no firing or pending alert has these labels; it resolved, or its "
                "labels changed.\n"
                "Fix: 1. Reload the Alerts page and pick the alert again."
            ),
        )
    if instance.is_expected:
        raise HTTPException(
            status_code=status.HTTP_422_UNPROCESSABLE_CONTENT,
            detail=(
                f"The alert was not {what}.\n"
                f"Cause: {instance.name} is an expected alert (severity "
                f"{instance.severity}); it fires on purpose, and its notifications show "
                "that alerting works.\n"
                "Fix: 1. Leave it as it is."
            ),
        )
    return instance


async def _hold_instance(
    *,
    http_request: Request,
    user: User,
    database_session: AsyncSession,
    body: _AlertInstanceRequest,
    kind: Literal["acknowledged", "silenced"],
    duration: timedelta,
    action: str,
    route: str,
    parameters: dict[str, Any],
) -> AlertSilence:
    relay = _relay_for_silences(http_request, kind)
    instance = await _active_instance(relay, body.labels, kind)
    now = datetime.now(UTC)
    silence = {
        "matchers": matchers_of(instance.labels),
        "startsAt": isoformat_z(now),
        "endsAt": isoformat_z(now + duration),
        "createdBy": user.username,
        "comment": comment_of(kind, _cropped_note(body.comment)),
    }
    try:
        silence_id = await relay.put_silence(silence)
    except _NotificationServiceError as exc:
        raise _notification_service_failed(kind, exc) from exc
    await record_audit(
        database_session,
        action=action,
        trigger=_api_trigger(f"{_ROUTE_PREFIX}/{route}"),
        actor=UserActor.of(user),
        client_ip=source_address_of(http_request),
        targets=[AuditTarget(kind="alert-silence", id=silence_id)],
        parameters={"alert_name": instance.name, "labels": instance.labels, **parameters},
        outcome="succeeded",
    )
    await database_session.commit()
    return alert_silence_of({**silence, "id": silence_id})


@router.post("/acknowledge", **admin_ui(audited("alerts.acknowledge")))
async def acknowledge_alert(
    body: AcknowledgeAlertRequest,
    http_request: Request,
    user: Annotated[User, Depends(require_permission(Permission.ALERTS_WRITE))],
    database_session: Annotated[AsyncSession, Depends(get_session)],
) -> AlertSilence:
    """Acknowledge one active alert instance: "known, someone is on it".

    Holds the instance's notifications and marks it acknowledged on the Alerts page,
    with the account and the note; the navigation count leaves it out. It lasts while
    the instance is active and ends about 15 minutes after it resolves, so a new
    occurrence after that shows as new. Refused with 404 when no active instance has
    these labels, 422 for an expected alert (the Watchdog). end-silence takes it back.
    """
    return await _hold_instance(
        http_request=http_request,
        user=user,
        database_session=database_session,
        body=body,
        kind="acknowledged",
        duration=ACKNOWLEDGEMENT_WINDOW,
        action="alerts.acknowledge",
        route="acknowledge",
        parameters={"comment": _cropped_note(body.comment)},
    )


@router.post("/silence", **admin_ui(audited("alerts.silence")))
async def silence_alert(
    body: SilenceAlertRequest,
    http_request: Request,
    user: Annotated[User, Depends(require_permission(Permission.ALERTS_WRITE))],
    database_session: Annotated[AsyncSession, Depends(get_session)],
) -> AlertSilence:
    """Silence one active alert instance for a fixed time (at most one week).

    Holds the instance's notifications until the time ends, also when it resolves and
    fires again meanwhile, and marks it silenced on the Alerts page; the navigation
    count leaves it out. Refused with 404 when no active instance has these labels,
    422 for an expected alert (the Watchdog). end-silence takes it back.
    """
    return await _hold_instance(
        http_request=http_request,
        user=user,
        database_session=database_session,
        body=body,
        kind="silenced",
        duration=timedelta(minutes=body.duration_minutes),
        action="alerts.silence",
        route="silence",
        parameters={
            "comment": _cropped_note(body.comment),
            "duration_minutes": body.duration_minutes,
        },
    )


@router.post("/end-silence", **admin_ui(audited("alerts.end-silence")))
async def end_alert_silence(
    body: EndSilenceRequest,
    http_request: Request,
    user: Annotated[User, Depends(require_permission(Permission.ALERTS_WRITE))],
    database_session: Annotated[AsyncSession, Depends(get_session)],
) -> AlertSilence:
    """End an acknowledgement or a silence now: the alert shows and notifies again.

    Answers the silence as it was. Refused with 404 when no silence has this id.
    """
    relay = _relay_for_silences(http_request, "taken back")
    silence_id = str(body.silence_id)
    try:
        silence = await relay.fetch_silence(silence_id)
    except _NotificationServiceError as exc:
        if "HTTP 404" in str(exc):
            raise HTTPException(
                status_code=status.HTTP_404_NOT_FOUND,
                detail=(
                    "The silence was not ended.\n"
                    f"Cause: no silence has the id {silence_id}.\n"
                    "Fix: 1. Reload the Alerts page and pick the alert again."
                ),
            ) from exc
        raise _notification_service_failed("taken back", exc) from exc
    if is_active(silence):
        try:
            await relay.expire_silence(silence_id)
        except _NotificationServiceError as exc:
            raise _notification_service_failed("taken back", exc) from exc
    await record_audit(
        database_session,
        action="alerts.end-silence",
        trigger=_api_trigger(f"{_ROUTE_PREFIX}/end-silence"),
        actor=UserActor.of(user),
        client_ip=source_address_of(http_request),
        targets=[AuditTarget(kind="alert-silence", id=silence_id)],
        parameters={"comment": str(silence.get("comment", ""))},
        outcome="succeeded",
    )
    await database_session.commit()
    return alert_silence_of(silence)
