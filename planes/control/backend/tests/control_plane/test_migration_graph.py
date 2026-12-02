"""The migration graph itself: one revision id each, one head, ids that fit.

The service API keys migration once shipped with a revision id the console log
streams migration had already taken. Alembic only warned, ``alembic heads``
listed two heads, and ``alembic upgrade head`` -- the one-shot init step's
command -- failed on every fresh database. These tests fail the suite the next
time a duplicate id or a second head is introduced, instead of leaving it to
whoever next runs a fresh install.
"""

import re
from pathlib import Path

from alembic.config import Config
from alembic.script import ScriptDirectory

BACKEND = Path(__file__).resolve().parents[2]
MIGRATIONS = BACKEND / "migrations/versions"


def _revision_ids() -> list[str]:
    ids: list[str] = []
    for path in sorted(MIGRATIONS.glob("*.py")):
        match = re.search(r'^revision = "(.+)"$', path.read_text(), re.MULTILINE)
        assert match is not None, f"{path.name} declares no revision id"
        ids.append(match.group(1))
    return ids


def test_every_revision_id_is_unique() -> None:
    ids = _revision_ids()

    assert len(ids) == len(set(ids)), "Two migration files declare the same revision id"


def test_every_revision_id_fits_the_version_table() -> None:
    # alembic_version.version_num is VARCHAR(32). A longer id passes every
    # offline render and fails only when `alembic upgrade head` records it.
    too_long = [revision_id for revision_id in _revision_ids() if len(revision_id) > 32]

    assert not too_long, f"Revision ids longer than 32 characters: {too_long}"


def _script_directory() -> ScriptDirectory:
    # The script location is set absolutely: alembic.ini carries a relative
    # "migrations" that resolves against the working directory, and the gate
    # must hold whatever directory the suite runs from.
    config = Config(str(BACKEND / "alembic.ini"))
    config.set_main_option("script_location", str(BACKEND / "migrations"))
    return ScriptDirectory.from_config(config)


def test_the_graph_has_exactly_one_head() -> None:
    # Alembic's loader is lenient -- two files may claim the same revision id
    # and the ScriptDirectory still constructs -- so the head count is the pin
    # a boot actually trips on: a duplicate id shows up as a second head, and
    # `alembic upgrade head` refuses a multi-headed chain.
    script = _script_directory()

    heads = script.get_heads()

    assert len(heads) == 1, f"The migration graph has {len(heads)} heads: {heads}"


def test_every_version_file_is_reachable_from_the_head() -> None:
    script = _script_directory()

    walked = {revision.revision for revision in script.walk_revisions()}
    files = {
        path.name
        for path in MIGRATIONS.glob("*.py")
        if path.name != "__init__.py"
    }

    assert len(files) == len(walked), (
        f"{len(files)} version files but only {len(walked)} revisions reachable from "
        f"the head; a file in migrations/versions is orphaned from the chain a "
        "boot applies"
    )
