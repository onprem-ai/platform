"""A deploy profile's revisions: the commits of its catalog that changed its directory.

Read on demand from the control plane's own catalog git server, which holds every
catalog's repository with its history: one fetch of the branch without file contents,
one ``git log`` over it. Nothing is stored; one instance keeps the last few answers in
memory, keyed by what decides them (the repository, its branch head, the catalog's
current revision), and an instance without the answer reads it again.

A commit is **applied** when it is the catalog's current revision or an ancestor of it,
and **available** otherwise: the branch has it (the catalog git server follows the
upstream), the catalog has not been updated to it yet.

Design: docs/proposals/deploy-profile-revisions.md.
"""

import asyncio
import re
from datetime import datetime

from pydantic import BaseModel, ConfigDict

from control_plane.catalog_git import GitCatalogError, repository_catalog_id
from control_plane.catalog_repository_files import _Scratch, current_branch_commit
from control_plane.models import ModelCatalogRow

#: The Conventional Commits prefix of a subject: type, optional scope, optional "!".
_CONVENTIONAL = re.compile(r"^([a-z]+)(?:\(([^)]*)\))?(!)?:\s*(.*)$", re.IGNORECASE)
#: The suffix a squash merge on GitHub appends to a subject.
_PULL_REQUEST = re.compile(r"\s*\(#(\d+)\)\s*$")
#: Between the commits of one ``git log`` answer, and between a commit's fields.
_RECORD = "\x1e"
_FIELD = "\x1f"
#: How many catalogs' histories one instance keeps.
_KEPT_HISTORIES = 8


class CatalogHistoryError(Exception):
    """A catalog's history could not be read; the message is the complete reason."""


class ParsedSubject(BaseModel):
    """One commit subject, as written and as its parts."""

    model_config = ConfigDict(extra="forbid", strict=True, frozen=True)

    subject: str
    change_type: str | None
    scope: str | None
    breaking: bool
    text: str
    pull_request_number: int | None


def parse_commit_subject(subject: str, profile_name: str) -> ParsedSubject:
    """The parts of a commit subject that follows Conventional Commits, and the subject
    itself for one that does not. ``profile_name`` is the profile directory's name: a
    scope or a leading ``<name>: `` that only repeats it says nothing on the profile's
    own page and is left out, as is the scope ``catalog``."""
    text = subject
    pull_request_number: int | None = None
    pull_request = _PULL_REQUEST.search(text)
    if pull_request is not None:
        pull_request_number = int(pull_request.group(1))
        text = text[: pull_request.start()]
    change_type: str | None = None
    scope: str | None = None
    breaking = False
    conventional = _CONVENTIONAL.match(text)
    if conventional is not None:
        change_type = conventional.group(1).lower()
        scope = conventional.group(2) or None
        if scope in ("catalog", profile_name):
            scope = None
        breaking = conventional.group(3) is not None
        text = conventional.group(4)
        if text.startswith(f"{profile_name}: "):
            text = text[len(profile_name) + 2 :]
        first_word = text.split(" ", 1)[0]
        # Only a plain lower-case word starts a sentence here; "vLLM" or "shm_size"
        # in the first place keeps its spelling.
        if first_word.isalpha() and first_word.islower():
            text = text[0].upper() + text[1:]
    return ParsedSubject(
        subject=subject,
        change_type=change_type,
        scope=scope,
        breaking=breaking,
        text=text.strip(),
        pull_request_number=pull_request_number,
    )


class ProfileCommit(BaseModel):
    """One commit that changed a profile's directory."""

    model_config = ConfigDict(extra="forbid", strict=True, frozen=True)

    model_catalog_revision_id: str
    committed_at: datetime
    subject: str
    applied: bool


class _Commit(BaseModel):
    model_config = ConfigDict(extra="forbid", strict=True, frozen=True)

    commit: str
    committed_at: datetime
    subject: str
    paths: tuple[str, ...]


class CatalogHistory:
    """One catalog's commits, read once: which changed which directory, and which
    descends from which."""

    def __init__(
        self,
        *,
        branch_head: str,
        current_revision_id: str,
        commits: list[_Commit],
        parents: dict[str, tuple[str, ...]],
    ) -> None:
        self.branch_head = branch_head
        self.current_revision_id = current_revision_id
        self._commits = commits
        self._parents = parents
        self._ancestors: dict[str, frozenset[str]] = {}

    def _ancestors_of(self, commit: str) -> frozenset[str]:
        """``commit`` and every commit it descends from; empty for a commit the
        repository's read history does not hold."""
        known = self._ancestors.get(commit)
        if known is not None:
            return known
        if commit not in self._parents:
            return frozenset()
        seen: set[str] = set()
        pending = [commit]
        while pending:
            visiting = pending.pop()
            if visiting in seen:
                continue
            seen.add(visiting)
            pending.extend(self._parents.get(visiting, ()))
        answer = frozenset(seen)
        self._ancestors[commit] = answer
        return answer

    def is_applied(self, commit: str) -> bool:
        """Whether ``commit`` is the catalog's current revision or an ancestor of it."""
        return commit in self._ancestors_of(self.current_revision_id)

    def commits_of(self, profile_directory: str) -> list[ProfileCommit]:
        """The commits that changed a file under ``profile_directory`` (a path from the
        repository's root), newest first, merge commits left out."""
        prefix = f"{profile_directory}/"
        applied = self._ancestors_of(self.current_revision_id)
        return [
            ProfileCommit(
                model_catalog_revision_id=commit.commit,
                committed_at=commit.committed_at,
                subject=commit.subject,
                applied=commit.commit in applied,
            )
            for commit in self._commits
            if any(path.startswith(prefix) for path in commit.paths)
        ]

    def shown_on(self, profile_directory: str, commit: str) -> str | None:
        """The newest commit that changed ``profile_directory`` and is ``commit`` or an
        ancestor of it: the revision of the profile a service deployed at ``commit``
        runs. None when the repository does not hold ``commit``, or the profile did not
        exist at it."""
        ancestors = self._ancestors_of(commit)
        return next(
            (
                row.model_catalog_revision_id
                for row in self.commits_of(profile_directory)
                if row.model_catalog_revision_id in ancestors
            ),
            None,
        )


def _parse_log(output: str) -> list[_Commit]:
    commits: list[_Commit] = []
    for record in output.split(_RECORD)[1:]:
        header, _, names = record.partition("\n")
        commit, committed_at, subject = header.split(_FIELD, 2)
        commits.append(
            _Commit(
                commit=commit,
                committed_at=datetime.fromisoformat(committed_at),
                subject=subject,
                paths=tuple(name for name in names.split("\n") if name),
            )
        )
    return commits


def _parse_parents(output: str) -> dict[str, tuple[str, ...]]:
    parents: dict[str, tuple[str, ...]] = {}
    for line in output.splitlines():
        commit, *its_parents = line.split()
        parents[commit] = tuple(its_parents)
    return parents


async def _read_catalog_history(
    registry_row: ModelCatalogRow, branch_head: str, current_revision_id: str
) -> CatalogHistory:
    async with _Scratch(registry_row) as scratch:
        await scratch.fetch_history(branch_head)
        parents = _parse_parents(
            (await scratch.git(["rev-list", "--parents", branch_head], "reading the history")).decode()
        )
        read_from = branch_head
        if current_revision_id not in parents:
            # The branch was rewritten since the import: the catalog runs content the
            # branch no longer leads to. Its own history is what the catalog shows.
            await scratch.fetch_history(current_revision_id)
            read_from = current_revision_id
            parents = _parse_parents(
                (await scratch.git(["rev-list", "--parents", read_from], "reading the history")).decode()
            )
        log = await scratch.git(
            [
                "-c",
                "core.quotePath=false",
                "log",
                "--no-merges",
                # A child before its parents, whatever the commits' clocks say: "the
                # newest commit that changed the profile" is read off this order.
                "--topo-order",
                # No rename detection: it compares file contents, and the history is
                # fetched without them. A moved file is a removed and an added path,
                # which is all "did this commit change the profile" needs.
                "--no-renames",
                "--name-only",
                f"--format={_RECORD}%H{_FIELD}%cI{_FIELD}%s",
                read_from,
            ],
            "reading the history",
        )
    return CatalogHistory(
        branch_head=branch_head,
        current_revision_id=current_revision_id,
        commits=_parse_log(log.decode("utf-8", errors="replace")),
        parents=parents,
    )


_histories: dict[tuple[str, str, str], "asyncio.Task[CatalogHistory]"] = {}


def forget_catalog_histories() -> None:
    """Drop every kept history (a test's clean start)."""
    _histories.clear()


def _not_answered(model_catalog_id: str, error: Exception) -> CatalogHistoryError:
    return CatalogHistoryError(
        f"The catalog git server did not answer for model catalog {model_catalog_id!r}, "
        f"so its revisions cannot be listed now: {error}"
    )


async def catalog_history(registry_row: ModelCatalogRow) -> CatalogHistory:
    """The history of one catalog's repository, up to the head of its branch on the
    catalog git server. Raises ``CatalogHistoryError`` with the complete reason."""
    model_catalog_id = registry_row.model_catalog_id
    current_revision_id = registry_row.current_model_catalog_revision_id
    if current_revision_id is None:
        raise CatalogHistoryError(
            f"Model catalog {model_catalog_id!r} has not been imported yet, so it has no "
            "revisions to list; check it for updates under Configuration → Catalogs, then retry."
        )
    try:
        branch_head = await current_branch_commit(registry_row) or current_revision_id
    except GitCatalogError as error:
        raise _not_answered(model_catalog_id, error) from error
    key = (repository_catalog_id(registry_row), branch_head, current_revision_id)
    reading = _histories.get(key)
    if reading is None:
        reading = asyncio.ensure_future(_read_catalog_history(registry_row, branch_head, current_revision_id))
        _histories[key] = reading
        while len(_histories) > _KEPT_HISTORIES:
            del _histories[next(iter(_histories))]
    try:
        # Shielded: one caller going away must not cancel the read others wait for.
        return await asyncio.shield(reading)
    except GitCatalogError as error:
        _forget_failed_reading(key, reading)
        raise _not_answered(model_catalog_id, error) from error
    except Exception:
        # Whatever failed (a full temporary directory, a log this cannot parse): the
        # next caller reads again, never the kept failure.
        _forget_failed_reading(key, reading)
        raise


def _forget_failed_reading(key: tuple[str, str, str], reading: "asyncio.Task[CatalogHistory]") -> None:
    if _histories.get(key) is reading:
        del _histories[key]
