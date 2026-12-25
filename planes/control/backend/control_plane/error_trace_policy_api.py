"""The error trace policy's commands: read and replace the stored rules.

``POST /api/v1/settings/error-trace-policy/get`` answers the whole ordered list the
control plane applies -- the stored rules, then the shipped defaults -- each with its
warnings. ``.../update`` replaces the stored rules (an administrator only), refusing a
rule that does not parse or that an earlier rule already covers with a 422 naming each
problem, and records ``settings.error-trace-policy.update`` with the rules before and
after. The MCP endpoint offers both, as it offers every command route.
"""

import uuid
from typing import Annotated

from fastapi import APIRouter, Depends, HTTPException, status
from pydantic import BaseModel, ConfigDict, Field
from sqlalchemy.ext.asyncio import AsyncSession

from control_plane.agent_reads import shared_with_agents
from control_plane.admin_ui import admin_ui
from control_plane.audit import AuditTrigger, UserActor, record_audit
from control_plane.audit_refusals import audited
from control_plane.auth import require_permission
from control_plane.permissions import Permission
from control_plane.database import get_session
from control_plane.error_trace_policy import (
    MAXIMUM_PATH_CHARACTERS,
    MAXIMUM_STATUS_CHARACTERS,
    SHIPPED_DEFAULT_RULES,
    AuthenticationPattern,
    CallerPattern,
    ErrorTraceRule,
    LogLevel,
    RuleSource,
    rule_problems,
    warnings_of,
)
from control_plane.error_trace_policy_store import (
    error_trace_policy_cache,
    read_stored_rules,
    replace_stored_rules,
)
from control_plane.schemas import User

router = APIRouter(prefix="/api/v1/settings/error-trace-policy", tags=["settings"])

_STRICT = ConfigDict(extra="forbid", strict=True)


class ErrorTraceRuleInput(BaseModel):
    """One rule as an administrator writes it."""

    model_config = _STRICT

    caller: CallerPattern = Field(
        description=(
            "Who sent the request: 'ui' (a signed-in browser session), 'api' (a control "
            "plane API key on /api/), 'mcp' (a control plane API key on /mcp, including "
            "every tool call), or '*' for any caller. An unauthenticated or rejected "
            "request's caller is the one its path belongs to."
        )
    )
    authentication: AuthenticationPattern = Field(
        description=(
            "Whether the request authenticated: 'authenticated', 'unauthenticated' (no "
            "credential), 'rejected' (a credential that does not verify: unknown, expired "
            "or revoked), or '*'."
        )
    )
    status: str = Field(
        max_length=MAXIMUM_STATUS_CHARACTERS,
        description=(
            "The answer's HTTP status: an exact code ('403'), a comma-separated list "
            "('401,403'), a class ('4xx', '5xx'), or '*'."
        ),
    )
    path: str = Field(
        max_length=MAXIMUM_PATH_CHARACTERS,
        description=(
            "The request path as a glob in which * stands for any characters "
            "('/api/v1/inference-nodes/*'), or '*'. For an MCP tool call, the path of "
            "the route the tool calls."
        ),
    )
    error_report: bool = Field(
        description="true to write an error report for a matching failure (repeats coalesce)."
    )
    audit: bool = Field(description="true to write an audit event for a matching failure.")
    metric: bool = Field(
        description=(
            "true to count a matching failure in the onprem_ai_control_plane_requests_refused_total "
            "series the alert rules read."
        )
    )
    log_level: LogLevel = Field(
        description="The level of the log line a matching failure writes: off, info, warning or error."
    )

    def rule(self) -> ErrorTraceRule:
        return ErrorTraceRule.model_validate(self.model_dump())


class ErrorTraceRuleView(BaseModel):
    """One rule of the list the control plane applies, with what it costs."""

    model_config = _STRICT

    position: int = Field(description="1-based; the first rule that matches decides.")
    source: RuleSource = Field(
        description=(
            "'stored' for a rule an administrator stored, 'shipped_default' for one of "
            "the control plane's own defaults, which apply after every stored rule."
        )
    )
    caller: CallerPattern
    authentication: AuthenticationPattern
    status: str
    path: str
    error_report: bool
    audit: bool
    metric: bool
    log_level: LogLevel
    warnings: list[str] = Field(
        description=(
            "What this rule gives up that the defaults protect, one sentence each; empty "
            "when it gives up nothing."
        )
    )


class ErrorTracePolicyView(BaseModel):
    model_config = _STRICT

    rules: list[ErrorTraceRuleView]


class GetErrorTracePolicyRequest(BaseModel):
    model_config = _STRICT


class UpdateErrorTracePolicyRequest(BaseModel):
    model_config = _STRICT

    rules: list[ErrorTraceRuleInput] = Field(
        description=(
            "The complete ordered list of stored rules; it replaces the stored list. The "
            "shipped defaults are not part of it: they always apply after these. An empty "
            "list leaves the shipped defaults alone."
        )
    )


def policy_view(stored_rules: list[ErrorTraceRule]) -> ErrorTracePolicyView:
    """The whole ordered list: stored rules, then the shipped defaults, with warnings."""
    ordered: list[tuple[ErrorTraceRule, RuleSource]] = []
    ordered.extend((rule, "stored") for rule in stored_rules)
    ordered.extend((rule, "shipped_default") for rule in SHIPPED_DEFAULT_RULES)
    return ErrorTracePolicyView(
        rules=[
            ErrorTraceRuleView(
                position=index,
                source=source,
                **rule.model_dump(),
                warnings=warnings_of(rule),
            )
            for index, (rule, source) in enumerate(ordered, start=1)
        ]
    )


@router.post("/get", **admin_ui(shared_with_agents()))
async def get_error_trace_policy(
    _request: GetErrorTracePolicyRequest,
    _user: Annotated[User, Depends(require_permission(Permission.SETTINGS_READ))],
    session: Annotated[AsyncSession, Depends(get_session)],
) -> ErrorTracePolicyView:
    """Read the error trace policy: which traces a failed request leaves (an error
    report, an audit event, a log line, a count in the refused-request series), decided
    by the first rule matching its caller, authentication, status and path.

    Read only; any signed-in user may call it. Answers the stored rules first, then the
    control plane's shipped defaults, each with the warnings that name what the rule
    gives up. Change the stored rules with POST /api/v1/settings/error-trace-policy/update.
    """
    return policy_view(await read_stored_rules(session))


@router.post(
    "/update", **admin_ui(audited("settings.error-trace-policy.update"))
)
async def update_error_trace_policy(
    body: UpdateErrorTracePolicyRequest,
    user: Annotated[User, Depends(require_permission(Permission.SETTINGS_WRITE))],
    session: Annotated[AsyncSession, Depends(get_session)],
) -> ErrorTracePolicyView:
    """Replace the stored rules of the error trace policy with the complete ordered
    list given; the shipped defaults always apply after them. Administrators only.

    Refused with 422, naming each problem and its rule, when a status or path does not
    parse, a status names no failure, or a rule can never match because an earlier one
    already covers it. A rule that gives up something the defaults protect is stored,
    and its warnings are in the answer. Every change is recorded in the audit log with
    the rules before and after. Every control-plane backend instance applies the change
    within seconds.
    """
    rules = [rule_input.rule() for rule_input in body.rules]
    problems = rule_problems(rules)
    if problems:
        raise HTTPException(
            status_code=status.HTTP_422_UNPROCESSABLE_CONTENT,
            detail=[
                {
                    "loc": ["body", "rules"]
                    + ([problem.index] if problem.index is not None else [])
                    + ([problem.field] if problem.field is not None else []),
                    "msg": problem.message,
                    "type": "error_trace_rule",
                }
                for problem in problems
            ],
        )
    before = await read_stored_rules(session)
    await record_audit(
        session,
        action="settings.error-trace-policy.update",
        trigger=AuditTrigger(
            kind="api",
            context={
                "method": "POST",
                "route": "/api/v1/settings/error-trace-policy/update",
                "request_id": str(uuid.uuid4()),
            },
        ),
        actor=UserActor.of(user),
        parameters={
            "rules_before": [rule.model_dump() for rule in before],
            "rules_after": [rule.model_dump() for rule in rules],
        },
        outcome="succeeded",
    )
    await replace_stored_rules(session, rules)
    await session.commit()
    error_trace_policy_cache.invalidate()
    return policy_view(rules)
