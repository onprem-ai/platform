"""The typed-query-results gate flags a SQL result read as bare Rows and passes
every typed read, so a by-name read of an unselected column cannot type-check."""

import importlib.util
from pathlib import Path

import pytest

_GATE_PATH = Path(__file__).resolve().parents[2] / "dev" / "typed_query_results.py"
_spec = importlib.util.spec_from_file_location("typed_query_results", _GATE_PATH)
assert _spec is not None and _spec.loader is not None
gate = importlib.util.module_from_spec(_spec)
_spec.loader.exec_module(gate)


def _violations(tmp_path: Path, body: str) -> list[str]:
    source = tmp_path / "module.py"
    source.write_text(
        "async def read(session, sa, select, update, insert, A):\n"
        + "".join(f"    {line}\n" for line in body.strip().splitlines())
    )
    return gate.check_file(source)


@pytest.mark.parametrize(
    "body",
    [
        "rows = (await session.execute(select(A.x, A.y))).all()",
        "row = (await session.execute(select(A.x, A.y))).first()",
        "row = (await session.execute(select(A.x))).one_or_none()",
        "rows = (await session.execute(select(A.x, A.y))).unique().all()",
        "rows = (await session.execute(select(A.x))).mappings().all()",
        "result = await session.execute(select(A.x, A.y))\nfor row in result:\n    print(row.z)",
        "rows = (await session.execute(update(A).values(x=1).returning(A.x))).all()",
    ],
    ids=["all", "first", "one_or_none", "unique_all", "mappings", "iterated", "returning"],
)
def test_a_result_read_as_bare_rows_is_a_violation(tmp_path: Path, body: str) -> None:
    (violation,) = _violations(tmp_path, body)
    assert "bare Rows" in violation


@pytest.mark.parametrize(
    "body",
    [
        "rows = (await session.execute(select(A.x, A.y))).tuples().all()",
        "rows = (await session.execute(select(A.x, A.y))).unique().tuples().all()",
        "models = (await session.execute(select(A))).scalars().all()",
        "value = (await session.execute(select(A.x))).scalar_one()",
        "result = await session.execute(select(A.x, A.y))\nfor x, y in result.tuples():\n    print(x, y)",
        "await session.execute(update(A).values(x=1))",
        "result = await session.execute(sa.update(A).values(x=1))\nprint(result.rowcount)",
        "statement = insert(A).values(x=1)\nstatement = statement.on_conflict_do_nothing()\n"
        "result = await session.execute(statement)\nprint(len(result))",
        "results = await pipeline.execute()",
    ],
    ids=[
        "tuples",
        "unique_tuples",
        "scalars",
        "scalar_one",
        "assigned_then_tuples",
        "write_unread",
        "write_rowcount",
        "write_built_in_steps",
        "redis_pipeline",
    ],
)
def test_a_typed_read_or_a_write_passes(tmp_path: Path, body: str) -> None:
    assert _violations(tmp_path, body) == []
