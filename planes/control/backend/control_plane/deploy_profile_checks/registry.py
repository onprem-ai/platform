"""The checker's rules, in one ordered registry, and the one function that runs them.

A rule is a function of the profile's files (``ProfileFiles``) and, for the rules that
need what a deploy decides, a ``DeployContext``. It returns the problems it found (an
empty list is a pass) or raises ``RuleNotApplicable`` with the reason it could not run.
Every caller -- catalog import and push, the model listing, the deploy, the check route
-- runs this one registry, so a rule exists once.

A rule that raises anything else is a defect of the checker, not of the profile: the
failure is reported (one error report, its id on the report) and the other rules still
run.
"""

from __future__ import annotations

from collections.abc import Callable
from enum import StrEnum

from pydantic import BaseModel, ConfigDict

from control_plane.hardware_catalog import HardwareCatalog

from control_plane.deploy_profile_checks.profile_files import ProfileFiles, read_profile
from control_plane.deploy_profile_checks.report import CheckReport, Problem, RuleResult


class RuleNotApplicable(Exception):
    """The rule could not run for this profile; the message says why (a file it needs
    did not parse, the profile does not use what the rule judges)."""


class DeployContext(BaseModel):
    """What a deploy decides, for the rules that judge it: the GPUs chosen for one
    replica, their memory, and the env files attached to it, with the hardware catalog
    the profile's GPU product is looked up in. At push, import and listing time the
    rules run against placeholders (the profile's own GPU count, no env files)."""

    model_config = ConfigDict(extra="forbid", strict=True, frozen=True)

    gpu_uuids: tuple[str, ...]
    env_file_names_as_rendered: tuple[str, ...] = ()
    #: True when the GPUs are placeholders, not a deploy's real choice.
    placeholder: bool = True
    #: Each chosen GPU's total memory as its inference node reports it; None for a GPU
    #: that reported none. Empty for placeholder GPUs.
    gpu_total_memory_bytes_by_uuid: dict[str, int | None] = {}
    #: The hardware catalog as it is now; None when the caller has none (a rule that
    #: needs it does not run, and says so).
    hardware_catalog: HardwareCatalog | None = None


class RuleScope(StrEnum):
    """What a rule judges. ``profile``: the profile's files alone, once per profile.
    ``replica``: the profile against the GPUs one replica runs on -- judged on
    placeholder GPUs where no deploy has chosen any, and once per replica where one has.
    """

    PROFILE = "profile"
    REPLICA = "replica"


#: Every scope: what a check outside a deploy runs.
ALL_SCOPES = frozenset(RuleScope)

#: Why a rule is left out of a check that runs only some scopes.
NOT_IN_SCOPE_REASONS = {
    "replica": "judged for each replica, on the GPUs it runs on",
    "profile": "judged once for the whole profile",
}


RuleFunction = Callable[[ProfileFiles, DeployContext], list[Problem]]


class Rule(BaseModel):
    model_config = ConfigDict(extra="forbid", frozen=True, arbitrary_types_allowed=True)

    rule_id: str
    title: str
    scope: RuleScope
    check: RuleFunction


_RULES: list[Rule] = []


def rule(
    rule_id: str, title: str, scope: RuleScope = RuleScope.PROFILE
) -> Callable[[RuleFunction], RuleFunction]:
    """Register a rule. Registration order is the order findings are reported in."""

    def register(function: RuleFunction) -> RuleFunction:
        if any(existing.rule_id == rule_id for existing in _RULES):
            raise ValueError(f"the rule id {rule_id!r} is registered twice")
        _RULES.append(Rule(rule_id=rule_id, title=title, scope=scope, check=function))
        return function

    return register


def registered_rules() -> list[Rule]:
    _load_rules()
    return list(_RULES)


def _load_rules() -> None:
    # The rule modules register themselves on import.
    from control_plane.deploy_profile_checks.rules import (  # noqa: F401
        catalog_paths,
        compose,
        engine,
        hardware,
        marker,
        readme,
    )


def placeholder_context(
    profile: ProfileFiles, hardware_catalog: HardwareCatalog | None = None
) -> DeployContext:
    """The deploy a profile is judged against before anyone deploys it: as many GPUs as
    it is qualified on, no env files."""
    gpu = profile.document.hardware.gpu if profile.document is not None else None
    count = gpu.count if gpu is not None else 0
    return DeployContext(
        gpu_uuids=tuple(f"GPU-00000000-0000-4000-8000-{index:012d}" for index in range(count)),
        hardware_catalog=hardware_catalog,
    )


async def check_profile(
    files: dict[str, bytes],
    *,
    deploy_profile_path: str | None = None,
    context: DeployContext | None = None,
    whole_profile: bool = True,
    hardware_catalog: HardwareCatalog | None = None,
    scopes: frozenset[RuleScope] = ALL_SCOPES,
    catalog_directory: str | None = None,
    other_file_names: frozenset[str] = frozenset(),
) -> CheckReport:
    """Run the rules of ``scopes`` against one profile's files; never raises for the
    profile.

    Without a ``context`` the rules judge placeholder GPUs looked up in
    ``hardware_catalog``. A deploy runs the profile rules once
    (``scopes={RuleScope.PROFILE}``) and the replica rules once per replica, with the
    replica's real GPUs in ``context``.

    The rules are synchronous, bounded, in-memory work (parsing a few small files and a
    dry render), run inline. A rule that fails is a defect of the checker: one error
    report is written (coalesced per rule), and the report names it.
    """
    report, failures = run_rules(
        files,
        deploy_profile_path=deploy_profile_path,
        context=context,
        whole_profile=whole_profile,
        hardware_catalog=hardware_catalog,
        scopes=scopes,
        catalog_directory=catalog_directory,
        other_file_names=other_file_names,
    )
    return await report_rule_failures(report, failures, deploy_profile_path)


async def report_rule_failures(
    report: CheckReport, failures: list[tuple[str, Exception]], deploy_profile_path: str | None
) -> CheckReport:
    """``report`` with the rules that failed inside the checker reported: one error
    report per failure (coalesced per rule), and its id in the report and on each failed
    rule's reason. ``report`` unchanged when every rule ran. ``run_rules`` returns the
    failures beside the report, so a caller that runs the rules in a worker thread
    reports them here, on the event loop."""
    if not failures:
        return report
    from control_plane.error_detail import ErrorDetailView
    from control_plane.error_reports.domain import UNEXPECTED_EXCEPTION_CODE
    from control_plane.error_reports.seed import record_error_report

    error_report_id: str | None = None
    for rule_id, error in failures:
        message = (
            f"The deploy profile checker's rule {rule_id!r} failed on deploy profile "
            f"{deploy_profile_path!r} ({type(error).__name__}): {error}"
        )
        error_report_id = await record_error_report(
            domain="deploy-profile-check",
            operation=f"check rule {rule_id}",
            error=ErrorDetailView(
                code=UNEXPECTED_EXCEPTION_CODE, message=message, retryable=False, context={}
            ),
            exception=error,
            involved_object_ids={"deploy_profile_path": deploy_profile_path or ""},
            request_capture=None,
            authenticated_user_id=None,
            client_ip=None,
        )
    return report.model_copy(
        update={
            "error_report_id": error_report_id,
            "not_checked": [
                result.model_copy(
                    update={"reason": f"{result.reason}; error report {error_report_id}"}
                )
                if result.rule_id in {rule_id for rule_id, _ in failures}
                else result
                for result in report.not_checked
            ],
        }
    )


def run_rules(
    files: dict[str, bytes],
    *,
    deploy_profile_path: str | None = None,
    context: DeployContext | None = None,
    whole_profile: bool = True,
    hardware_catalog: HardwareCatalog | None = None,
    scopes: frozenset[RuleScope] = ALL_SCOPES,
    catalog_directory: str | None = None,
    other_file_names: frozenset[str] = frozenset(),
) -> tuple[CheckReport, list[tuple[str, Exception]]]:
    """The rules, run; the rules that failed inside the checker come back beside the
    report for ``check_profile`` to report. Pure: no I/O."""
    profile = read_profile(
        files,
        deploy_profile_path,
        whole_profile=whole_profile,
        catalog_directory=catalog_directory,
        other_file_names=other_file_names,
    )
    deploy_context = (
        context if context is not None else placeholder_context(profile, hardware_catalog)
    )
    problems: list[Problem] = []
    passed: list[RuleResult] = []
    not_checked: list[RuleResult] = []
    failures: list[tuple[str, Exception]] = []
    for registered in registered_rules():
        if registered.scope not in scopes:
            not_checked.append(
                RuleResult(
                    rule_id=registered.rule_id,
                    title=registered.title,
                    reason=NOT_IN_SCOPE_REASONS[registered.scope.value],
                )
            )
            continue
        try:
            found = registered.check(profile, deploy_context)
        except RuleNotApplicable as reason:
            not_checked.append(
                RuleResult(rule_id=registered.rule_id, title=registered.title, reason=str(reason))
            )
            continue
        except Exception as error:  # noqa: BLE001 -- a defect of the checker: reported by check_profile, and the other rules still run
            failures.append((registered.rule_id, error))
            not_checked.append(
                RuleResult(
                    rule_id=registered.rule_id,
                    title=registered.title,
                    reason=(
                        "this rule failed inside the checker -- a defect, not a problem "
                        f"of the profile ({type(error).__name__}: {error})"
                    ),
                )
            )
            continue
        if found:
            problems.extend(found)
        else:
            passed.append(RuleResult(rule_id=registered.rule_id, title=registered.title))
    report = CheckReport(
        deploy_profile_path=deploy_profile_path,
        problems=problems,
        passed=passed,
        not_checked=not_checked,
    )
    return report, failures


__all__ = [
    "ALL_SCOPES",
    "NOT_IN_SCOPE_REASONS",
    "DeployContext",
    "Rule",
    "RuleNotApplicable",
    "RuleScope",
    "check_profile",
    "placeholder_context",
    "registered_rules",
    "report_rule_failures",
    "rule",
    "run_rules",
]
