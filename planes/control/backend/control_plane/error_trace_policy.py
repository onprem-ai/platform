"""The error trace policy: which traces a failed request leaves.

``docs/architecture/error-trace-policy.md`` is the design. A failed request is
described by four facts -- its caller, its authentication, its HTTP status and its
path -- and the policy is an ordered list of rules over those facts: the
administrator's stored rules first (``error_trace_rules``), then the shipped defaults
below, which are code and never rows, so a release can improve them. The first rule
that matches decides the traces: an error report, an audit event, a log line at a
level, and a count in the refused-request series.

Everything here is pure: parsing a rule's fields, deciding a request's traces
(``decide_error_traces``), refusing a rule that can never match, and the warnings that
name the cost of a rule that gives up something the defaults protect. The storage and
the cache are ``error_trace_policy_store``; where a failure meets the policy is
``error_reports.http``.
"""

import re
from typing import Literal

from pydantic import BaseModel, ConfigDict

#: Who sent the request: a signed-in browser session (``ui``), a control plane API key
#: on ``/api/`` (``api``), a control plane API key on ``/mcp`` or a tool call made
#: through it (``mcp``). An unauthenticated or rejected request's caller is the one its
#: path belongs to.
Caller = Literal["ui", "api", "mcp"]
#: Whether the request was authenticated: ``unauthenticated`` carried no credential,
#: ``rejected`` carried one that does not verify (unknown, expired, revoked).
Authentication = Literal["authenticated", "unauthenticated", "rejected"]
CallerPattern = Literal["ui", "api", "mcp", "*"]
AuthenticationPattern = Literal["authenticated", "unauthenticated", "rejected", "*"]
LogLevel = Literal["off", "info", "warning", "error"]
RuleSource = Literal["stored", "shipped_default"]

CALLER_PATTERNS: tuple[str, ...] = ("ui", "api", "mcp", "*")
AUTHENTICATION_PATTERNS: tuple[str, ...] = ("authenticated", "unauthenticated", "rejected", "*")
LOG_LEVELS: tuple[str, ...] = ("off", "info", "warning", "error")

#: Only a failed request is traced: every status a rule can match is in this range.
_FAILURE_STATUSES = frozenset(range(400, 600))
_ALL_STATUSES = frozenset(range(100, 600))

#: The most rules an administrator may store: enough for any refinement, and a bound on
#: the list every failed request is matched against.
MAXIMUM_STORED_RULES = 100
#: The longest status and path a rule may hold (the column sizes).
MAXIMUM_STATUS_CHARACTERS = 255
MAXIMUM_PATH_CHARACTERS = 1024

_STRICT = ConfigDict(extra="forbid", strict=True, frozen=True)


class ErrorTraceRule(BaseModel):
    """One rule: the four match fields and the four actions."""

    model_config = _STRICT

    caller: CallerPattern
    authentication: AuthenticationPattern
    status: str
    path: str
    error_report: bool
    audit: bool
    metric: bool
    log_level: LogLevel


class ErrorTraceDecision(BaseModel):
    """What a failed request leaves, and which rule decided it."""

    model_config = _STRICT

    error_report: bool
    audit: bool
    metric: bool
    log_level: LogLevel
    #: 1-based position of the deciding rule in the whole ordered list.
    position: int
    source: RuleSource


#: The shipped defaults, exactly as the design document's Defaults table, applied after
#: every stored rule. A change to one needs the human's approval (CLAUDE.md, "Think from
#: the support email").
SHIPPED_DEFAULT_RULES: tuple[ErrorTraceRule, ...] = (
    ErrorTraceRule(
        caller="*", authentication="unauthenticated", status="*", path="*",
        error_report=False, audit=True, metric=True, log_level="info",
    ),
    ErrorTraceRule(
        caller="*", authentication="rejected", status="*", path="*",
        error_report=False, audit=True, metric=True, log_level="warning",
    ),
    ErrorTraceRule(
        caller="mcp", authentication="authenticated", status="4xx", path="*",
        error_report=False, audit=True, metric=True, log_level="info",
    ),
    ErrorTraceRule(
        caller="*", authentication="authenticated", status="*", path="*",
        error_report=True, audit=True, metric=True, log_level="warning",
    ),
)

#: The four warnings, in the design document's words.
WARNING_REPORTS_FOR_ANYONE = (
    "This rule writes an error report for requests from anyone who can reach the "
    "control plane. Anyone on the network can then create error reports."
)
WARNING_NO_REPORT_FOR_FAILURES = (
    "This rule writes no error report when the control plane fails. A customer who "
    "meets the failure has no report to send to support."
)
WARNING_NO_REPORT_FOR_PAGES = (
    "The control plane's own pages only send what they were built to send. A failure "
    "there is a defect the operator will meet again; without a report, support cannot "
    "see it."
)
WARNING_NO_AUDIT_FOR_REJECTED = (
    "Attempts with a revoked or unknown credential leave no trace."
)

_STATUS_CLASS = re.compile(r"^([1-5])xx$", re.IGNORECASE)
_STATUS_CODE = re.compile(r"^[1-5][0-9][0-9]$")
_PATH_CHARACTERS = re.compile(r"^/[!-~]*$")


class StatusParseError(ValueError):
    """A status field that is not a code, a list of codes, a class or ``*``."""


class PathParseError(ValueError):
    """A path field that is not ``*`` or a glob starting with ``/``."""


def status_codes_of(status: str) -> frozenset[int]:
    """Every status code a status field matches; raises ``StatusParseError``."""
    text = status.strip()
    if text == "*":
        return _ALL_STATUSES
    class_match = _STATUS_CLASS.match(text)
    if class_match is not None:
        first = int(class_match.group(1)) * 100
        return frozenset(range(first, first + 100))
    parts = [part.strip() for part in text.split(",")]
    if not parts or any(not _STATUS_CODE.match(part) for part in parts):
        raise StatusParseError(
            f"The status {status!r} is not a status a rule can match. Write an HTTP "
            "status code (403), several separated by commas (401,403), a class (4xx or "
            "5xx), or * for every status."
        )
    return frozenset(int(part) for part in parts)


def path_pattern_of(path: str) -> re.Pattern[str]:
    """The compiled glob of a path field; raises ``PathParseError``.

    ``*`` stands for any characters (slashes included) and ``?`` for one; everything
    else matches itself. Brackets are refused rather than read as a character class,
    so a pattern means what it shows.
    """
    text = path.strip()
    if text == "*":
        return re.compile(r".*", re.DOTALL)
    if not _PATH_CHARACTERS.match(text) or "[" in text or "]" in text:
        raise PathParseError(
            f"The path {path!r} is not a pattern a rule can match. Write a path starting "
            "with / in which * stands for any characters (/api/v1/inference-nodes/*), "
            "or * for every path."
        )
    expression = "".join(
        ".*" if character == "*" else "." if character == "?" else re.escape(character)
        for character in text
    )
    return re.compile(f"^{expression}$", re.DOTALL)


def _matches(rule: ErrorTraceRule, caller: Caller, authentication: Authentication,
             status_code: int, path: str) -> bool:
    if rule.caller not in ("*", caller):
        return False
    if rule.authentication not in ("*", authentication):
        return False
    if status_code not in status_codes_of(rule.status):
        return False
    return path_pattern_of(rule.path).match(path) is not None


def decide_error_traces(
    stored_rules: list[ErrorTraceRule],
    *,
    caller: Caller,
    authentication: Authentication,
    status_code: int,
    path: str,
) -> ErrorTraceDecision:
    """The traces a failed request leaves: the first matching rule, stored rules first,
    then the shipped defaults.

    The defaults cover every authentication state, so a decision always exists. A
    stored rule is validated before it is stored; one that no longer parses (written by
    hand into the database) is skipped rather than deciding anything.
    """
    ordered = [(rule, "stored") for rule in stored_rules] + [
        (rule, "shipped_default") for rule in SHIPPED_DEFAULT_RULES
    ]
    for index, (rule, source) in enumerate(ordered):
        try:
            matched = _matches(rule, caller, authentication, status_code, path)
        except (StatusParseError, PathParseError):
            continue
        if matched:
            return ErrorTraceDecision(
                error_report=rule.error_report,
                audit=rule.audit,
                metric=rule.metric,
                log_level=rule.log_level,
                position=index + 1,
                source="stored" if source == "stored" else "shipped_default",
            )
    raise AssertionError(
        "the shipped error trace defaults match every authentication state, so no "
        f"request can be left undecided ({caller}, {authentication}, {status_code}, {path})"
    )


def warnings_of(rule: ErrorTraceRule) -> list[str]:
    """The cost of a rule that gives up something the defaults protect, in the
    operator's words; empty when it gives up nothing."""
    try:
        failure_statuses = status_codes_of(rule.status) & _FAILURE_STATUSES
    except StatusParseError:
        failure_statuses = frozenset()
    reaches_anonymous = rule.authentication in ("unauthenticated", "rejected", "*")
    reaches_authenticated = rule.authentication in ("authenticated", "*")
    warnings: list[str] = []
    if rule.error_report and reaches_anonymous:
        warnings.append(WARNING_REPORTS_FOR_ANYONE)
    if (
        not rule.error_report
        and reaches_authenticated
        and any(code >= 500 for code in failure_statuses)
    ):
        warnings.append(WARNING_NO_REPORT_FOR_FAILURES)
    if not rule.error_report and reaches_authenticated and rule.caller in ("ui", "*"):
        warnings.append(WARNING_NO_REPORT_FOR_PAGES)
    if not rule.audit and rule.authentication in ("rejected", "*"):
        warnings.append(WARNING_NO_AUDIT_FOR_REJECTED)
    return warnings


class RuleProblem(BaseModel):
    """Why a rule cannot be stored: its 0-based index (None for the list as a whole),
    the field at fault (None for the rule as a whole) and the sentence."""

    model_config = _STRICT

    index: int | None
    field: str | None
    message: str


def _path_covers(earlier: str, later: str) -> bool:
    """Whether every path ``later`` matches, ``earlier`` matches too. Decided only where
    it is certain: ``*``, the same pattern, or a prefix ending in ``*`` that the later
    pattern's fixed beginning already starts with."""
    earlier = earlier.strip()
    later = later.strip()
    if earlier == "*" or earlier == later:
        return True
    if later == "*":
        return False
    if earlier.endswith("*") and "*" not in earlier[:-1] and "?" not in earlier:
        prefix = earlier[:-1]
        later_fixed = re.split(r"[*?]", later, maxsplit=1)[0]
        return later_fixed.startswith(prefix)
    return False


def _covers(earlier: ErrorTraceRule, later: ErrorTraceRule) -> bool:
    if earlier.caller not in ("*", later.caller):
        return False
    if earlier.authentication not in ("*", later.authentication):
        return False
    earlier_statuses = status_codes_of(earlier.status) & _FAILURE_STATUSES
    later_statuses = status_codes_of(later.status) & _FAILURE_STATUSES
    if not later_statuses <= earlier_statuses:
        return False
    return _path_covers(earlier.path, later.path)


def rule_problems(rules: list[ErrorTraceRule]) -> list[RuleProblem]:
    """Every reason the list cannot be stored: a field that does not parse, a status
    that is no failure, a rule an earlier rule already covers completely."""
    problems: list[RuleProblem] = []
    if len(rules) > MAXIMUM_STORED_RULES:
        problems.append(
            RuleProblem(
                index=None,
                field=None,
                message=(
                    f"The policy holds {len(rules)} rules; at most {MAXIMUM_STORED_RULES} "
                    "can be stored. Combine rules with a status class or a path pattern."
                ),
            )
        )
    parsed: list[bool] = []
    for index, rule in enumerate(rules):
        rule_parses = True
        if len(rule.status) > MAXIMUM_STATUS_CHARACTERS:
            problems.append(RuleProblem(
                index=index, field="status",
                message=f"The status is longer than {MAXIMUM_STATUS_CHARACTERS} characters.",
            ))
            rule_parses = False
        else:
            try:
                codes = status_codes_of(rule.status)
            except StatusParseError as error:
                problems.append(RuleProblem(index=index, field="status", message=str(error)))
                rule_parses = False
            else:
                not_failures = sorted(code for code in codes if code < 400)
                if rule.status.strip() != "*" and not_failures:
                    named = ", ".join(str(code) for code in not_failures[:5])
                    if len(not_failures) > 5:
                        named += ", ..."
                    problems.append(RuleProblem(
                        index=index, field="status",
                        message=(
                            f"The status {rule.status!r} names {named}, which is not a "
                            "failure, so this rule could never match it. Only failed "
                            "requests (4xx and 5xx) leave traces."
                        ),
                    ))
                    rule_parses = False
        if len(rule.path) > MAXIMUM_PATH_CHARACTERS:
            problems.append(RuleProblem(
                index=index, field="path",
                message=f"The path is longer than {MAXIMUM_PATH_CHARACTERS} characters.",
            ))
            rule_parses = False
        else:
            try:
                path_pattern_of(rule.path)
            except PathParseError as error:
                problems.append(RuleProblem(index=index, field="path", message=str(error)))
                rule_parses = False
        parsed.append(rule_parses)
    for index, rule in enumerate(rules):
        if not parsed[index]:
            continue
        for earlier_index in range(index):
            if parsed[earlier_index] and _covers(rules[earlier_index], rule):
                problems.append(RuleProblem(
                    index=index, field=None,
                    message=(
                        f"Rule {index + 1} can never match: rule {earlier_index + 1} above "
                        "it already matches every failed request it would. Remove it, or "
                        f"move it above rule {earlier_index + 1}."
                    ),
                ))
                break
    return problems


def caller_of_path(path: str) -> Caller:
    """The caller a request belongs to by its path alone: ``/mcp`` paths are ``mcp``,
    ``/api/`` paths are ``api``, everything else ``ui``."""
    if path == "/mcp" or path.startswith("/mcp/"):
        return "mcp"
    if path.startswith("/api/"):
        return "api"
    return "ui"
