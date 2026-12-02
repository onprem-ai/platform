"""The check report: what the deploy profile checker found about one profile.

A report never decides anything on its own. It is information for the people and the
programs that read a profile -- the catalog import, the model listing, the deploy
page, an agent through MCP -- and nothing the checker finds blocks a deploy: the
operator is in the driver's seat, and a checker can be wrong. What a finding was right
about shows where it happens (a replica the inference node cannot start says why).

Severity is about what the profile will do, not about what anyone may do with it:

- ``error``: a deploy of the profile as written cannot work (an image the node cannot
  pull by digest, a compose file the node would refuse);
- ``warning``: it deploys, and something will likely misbehave or a fact could not be
  confirmed (prefix caching left to the engine's default);
- ``hint``: a suggestion.

The report is computed whenever it is needed, from the profile's files and the rules of
this release; it is never stored (#186).
"""

from enum import StrEnum

from pydantic import BaseModel, ConfigDict

_STRICT = ConfigDict(extra="forbid", strict=True, frozen=True)


class Severity(StrEnum):
    # A model catalog is read by control planes of many releases. Content this release does
    # not know (a file format, a field, a label's value, a GPU product) is most likely
    # correct content of a later release: report it as a HINT that names the update, never
    # as a WARNING or an ERROR, and never with a next step that tells to change the file.
    # ERROR: the profile cannot be deployed here.
    ERROR = "error"
    # WARNING: something in the profile is wrong or dangerous, and its author must change it.
    WARNING = "warning"
    # HINT: nothing is wrong and nothing must change; the reader learns something useful.
    HINT = "hint"


class Problem(BaseModel):
    """One finding: which rule, how serious, where, what, and what to change."""

    model_config = _STRICT

    rule_id: str
    severity: Severity
    #: The file the finding is about, relative to the profile directory
    #: (``ai-deploy.yaml``, ``compose.yaml``); None for a finding about the profile as a
    #: whole.
    file: str | None
    #: The line in that file, when the rule can name it; None when it cannot.
    line: int | None
    message: str
    #: What the author changes; None when the message already says it.
    next_step: str | None


class RuleResult(BaseModel):
    """A rule that ran and found nothing, or could not run (with the reason)."""

    model_config = _STRICT

    rule_id: str
    title: str
    #: Set when the rule could not run: why, in the author's words.
    reason: str | None = None


class CheckReport(BaseModel):
    """Everything the checker found about one profile, and everything it verified."""

    model_config = _STRICT

    #: The profile's deploy profile path in its catalog, when known (a check of loose files has none).
    deploy_profile_path: str | None
    #: The catalog revision the files were read from; None for files sent to be checked.
    model_catalog_revision_id: str | None = None
    problems: list[Problem]
    passed: list[RuleResult]
    not_checked: list[RuleResult]
    #: The id of the error report written when a rule itself failed (a defect of the
    #: checker, never of the profile) -- the one thing a check ever writes; None when
    #: every rule ran.
    error_report_id: str | None = None

    @property
    def errors(self) -> list[Problem]:
        return [problem for problem in self.problems if problem.severity is Severity.ERROR]

    @property
    def warnings(self) -> list[Problem]:
        return [problem for problem in self.problems if problem.severity is Severity.WARNING]


__all__ = ["CheckReport", "Problem", "RuleResult", "Severity"]
