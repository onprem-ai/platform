"""Rules about a profile's README: the sections the catalog's writing rule asks for
(deployment-catalog ``docs/writing-profile-texts.md``, "The README"), and the
checkpoint named at its revision.

Both are hints, never more: a README informs people and agents, and a profile deploys
without one. They exist because an agent reliably acts on a check, while a writing rule
in another repository is easily missed."""

from __future__ import annotations

import re
from typing import Any

from control_plane.deploy_profile_checks.profile_files import ProfileFiles, line_of
from control_plane.deploy_profile_checks.registry import (
    DeployContext,
    RuleNotApplicable,
    rule,
)
from control_plane.deploy_profile_checks.report import Problem, Severity

README = "README.md"

#: Where the rule is written; every finding names it.
WRITING_RULE_URL = (
    "https://github.com/onprem-ai/deployment-catalog/blob/main/docs/"
    "writing-profile-texts.md#the-readme"
)

#: The sections every README has, the short form of an older profile.
SHORT_FORM_SECTIONS: tuple[str, ...] = ("The model", "License")

#: The sections a measured profile's README has, in the writing rule's order. A heading
#: matches a section when it starts with the section's name ("Speed on one RTX PRO
#: 6000" is "Speed on").
MEASURED_SECTIONS: tuple[str, ...] = (
    "This profile",
    "The model",
    "Does it fit",
    "Speed on",
    "Settings that differ from the recipe",
    "How we deployed it",
    "License",
)

_HEADING = re.compile(r"^## +(.+?)\s*$", re.MULTILINE)


def _readme_text(profile: ProfileFiles) -> str | None:
    """The README's text; None when the profile has none. Raises when it exists but
    was not read (a catalog build reads only the files a rule reads by content)."""
    if README in profile.files:
        return profile.files[README].decode("utf-8", errors="replace")
    if README in profile.other_file_names:
        raise RuleNotApplicable(
            "the README was not read here; the profile check of one profile reads it"
        )
    if not profile.whole_profile:
        raise RuleNotApplicable("only the files a deploy sends were checked")
    return None


def _is_measured(profile: ProfileFiles) -> bool:
    return any(name.startswith("benchmarks/") for name in profile.all_file_names)


def _headings(text: str) -> list[str]:
    return [match.group(1) for match in _HEADING.finditer(text)]


def _section_index(headings: list[str], section: str) -> int | None:
    for index, heading in enumerate(headings):
        if heading.startswith(section):
            return index
    return None


@rule("readme.sections", "The README has the sections of the catalog's writing rule")
def readme_sections(profile: ProfileFiles, _context: DeployContext) -> list[Problem]:
    """Every README has the short form ("The model", "License"); once the profile has a
    benchmark file, also the sections that summarise its measurements and journal, in
    the writing rule's order. Other sections ("Image", one only this profile has) may
    stand between them."""
    measured = _is_measured(profile)
    text = _readme_text(profile)
    required = MEASURED_SECTIONS if measured else SHORT_FORM_SECTIONS
    if text is None:
        if not measured:
            raise RuleNotApplicable("the profile has no README and no benchmark file yet")
        return [
            Problem(
                rule_id="readme.sections",
                severity=Severity.HINT,
                file=README,
                line=None,
                message=(
                    "the profile has a benchmark file but no README, so the model page "
                    "has no story of the model and no summary of the measurement"
                ),
                next_step=(
                    f"write README.md with the sections {', '.join(required)}, in the form "
                    f"of {WRITING_RULE_URL}, from the journal and the benchmark file"
                ),
            )
        ]
    headings = _headings(text)
    missing = [section for section in required if _section_index(headings, section) is None]
    problems: list[Problem] = []
    if missing:
        why = (
            "the profile has a benchmark file, so its README summarises the measurement"
            if measured
            else "every README has the short form"
        )
        problems.append(
            Problem(
                rule_id="readme.sections",
                severity=Severity.HINT,
                file=README,
                line=None,
                message=(
                    f"the README has no section {', '.join(repr(s) for s in missing)}; {why}"
                ),
                next_step=(
                    f"add them in the form and order of {WRITING_RULE_URL}"
                    + (", from the journal and the benchmark file" if measured else "")
                    + "; read the rule itself, not a neighbouring profile's README"
                ),
            )
        )
        return problems
    positions = [_section_index(headings, section) for section in required]
    if positions != sorted(positions):  # type: ignore[type-var]
        order = [headings[p] for p in sorted(p for p in positions if p is not None)]
        problems.append(
            Problem(
                rule_id="readme.sections",
                severity=Severity.HINT,
                file=README,
                line=line_of(text, r"^## "),
                message=(
                    f"the README's sections stand as {', '.join(order)}; the writing rule's "
                    f"order is {', '.join(required)}"
                ),
                next_step=f"reorder them as {WRITING_RULE_URL} sets",
            )
        )
    return problems


def _pinned_weights(profile: ProfileFiles) -> list[tuple[str, str]]:
    """Every Hugging Face weights entry with a revision: (repository, revision)."""
    document: Any = profile.marker_document
    if not isinstance(document, dict):
        raise RuleNotApplicable("the marker did not parse")
    model = document.get("model")
    weights = model.get("weights") if isinstance(model, dict) else None
    if not isinstance(weights, dict):
        raise RuleNotApplicable("the profile downloads no weights")
    entries: list[tuple[str, str]] = []
    for entry in weights.values():
        if not isinstance(entry, dict) or entry.get("provider") != "huggingface":
            continue
        repository, revision = entry.get("repository"), entry.get("revision")
        if isinstance(repository, str) and isinstance(revision, str) and revision:
            entries.append((repository, revision))
    if not entries:
        raise RuleNotApplicable("the profile has no Hugging Face weights at a revision")
    return entries


@rule("readme.checkpoint-revision", "The README names the checkpoint at its revision")
def readme_checkpoint_revision(profile: ProfileFiles, _context: DeployContext) -> list[Problem]:
    """A README that links a weights repository names the revision the profile
    downloads (its first seven characters are enough): the model's story and the
    measurement belong to that revision, not to whatever the repository holds later."""
    entries = _pinned_weights(profile)
    text = _readme_text(profile)
    if text is None:
        raise RuleNotApplicable("the profile has no README")
    problems: list[Problem] = []
    for repository, revision in entries:
        if f"huggingface.co/{repository}" not in text or revision[:7] in text:
            continue
        problems.append(
            Problem(
                rule_id="readme.checkpoint-revision",
                severity=Severity.HINT,
                file=README,
                line=line_of(text, re.escape(f"huggingface.co/{repository}")),
                message=(
                    f"the README links {repository} but never names the revision the "
                    f"profile downloads, {revision[:7]}"
                ),
                next_step=(
                    f"link the checkpoint in the opening paragraph at its revision "
                    f"(https://huggingface.co/{repository}/tree/{revision}), as "
                    f"{WRITING_RULE_URL} asks"
                ),
            )
        )
    return problems
