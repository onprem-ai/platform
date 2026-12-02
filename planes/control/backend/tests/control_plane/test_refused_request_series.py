"""The refused-request series, the policy cache, and migration 0080.

- the counter counts per label set and writes the labels the alert rules select on,
  with this instance's id, in the push the liveness cycle makes;
- the cache reads the stored rules again once they are stale, and keeps the last ones
  when a read fails;
- migration 0080 creates ``error_trace_rules`` as the model declares it and drops it.
"""

import importlib.util
import io
import uuid
from datetime import UTC, datetime
from pathlib import Path

import pytest
from alembic.operations import Operations
from alembic.runtime.migration import MigrationContext

from control_plane.config import settings
from control_plane.error_trace_policy import ErrorTraceRule
from control_plane.error_trace_policy_store import (
    ErrorTracePolicyCache,
    replace_stored_rules,
)
from control_plane.models import Base
from control_plane.node_liveness_series import liveness_payload
from control_plane.refused_request_series import SERIES, RefusedRequestCounter
from tests.control_plane.sqlite_test_engine import create_sqlite_sessions

MIGRATION_PATH = (
    Path(__file__).resolve().parents[2] / "migrations/versions/0080_error_trace_rules.py"
)


def _rule(**fields) -> ErrorTraceRule:
    values = {
        "caller": "ui",
        "authentication": "authenticated",
        "status": "404",
        "path": "*",
        "error_report": False,
        "audit": True,
        "metric": True,
        "log_level": "info",
    }
    values.update(fields)
    return ErrorTraceRule.model_validate(values)


class TestCounter:
    def test_it_counts_per_label_set_and_ignores_a_success(self) -> None:
        counter = RefusedRequestCounter()
        counter.count(caller="api", authentication="authenticated", status_code=404, route="/a")
        counter.count(caller="api", authentication="authenticated", status_code=422, route="/a")
        counter.count(caller="api", authentication="authenticated", status_code=500, route="/a")
        counter.count(caller="mcp", authentication="rejected", status_code=401, route="unrouted")
        counter.count(caller="api", authentication="authenticated", status_code=200, route="/a")
        assert counter.counts() == {
            ("api", "authenticated", "4xx", "/a"): 2,
            ("api", "authenticated", "5xx", "/a"): 1,
            ("mcp", "rejected", "4xx", "unrouted"): 1,
        }

    def test_the_lines_carry_every_label_and_this_instance(
        self, monkeypatch: pytest.MonkeyPatch
    ) -> None:
        instance = uuid.UUID("00000000-0000-4000-8000-0000000000aa")
        monkeypatch.setattr(settings, "cp_backend_instance_id", instance)
        counter = RefusedRequestCounter()
        counter.count(
            caller="ui", authentication="authenticated", status_code=404,
            route='/api/v1/x/{id}"',
        )
        assert counter.lines() == [
            f'{SERIES}{{caller="ui",authentication="authenticated",status_class="4xx",'
            f'route="/api/v1/x/{{id}}\\"",cp_backend_instance_id="{instance}"}} 1'
        ]

    def test_the_liveness_push_carries_the_cumulative_counts_timestamped(self) -> None:
        counter = RefusedRequestCounter()
        for _ in range(3):
            counter.count(caller="api", authentication="rejected", status_code=401, route="/a")
        at = datetime(2026, 10, 8, tzinfo=UTC)
        payload = liveness_payload([], at, [], [], counter.lines()).decode()
        (line,) = [each for each in payload.splitlines() if each.startswith(SERIES)]
        assert line.endswith(f" 3 {int(at.timestamp())}")
        assert 'authentication="rejected"' in line


class TestCache:
    async def test_it_reads_again_once_stale_and_keeps_the_last_rules_on_failure(
        self, tmp_path: Path, monkeypatch: pytest.MonkeyPatch, caplog
    ) -> None:
        from control_plane import error_trace_policy_store

        engine, sessions = await create_sqlite_sessions(tmp_path / "cache.sqlite")
        try:
            cache = ErrorTracePolicyCache(refresh_seconds=3600)
            assert await cache.stored_rules(sessions) == []
            async with sessions() as session:
                await replace_stored_rules(session, [_rule()])
                await session.commit()
            # Fresh: the change is not read yet.
            assert await cache.stored_rules(sessions) == []
            cache.invalidate()
            assert await cache.stored_rules(sessions) == [_rule()]

            # Stale, and the read fails: the last rules stay, and the log says why.
            async def _unreachable(_session):
                raise OSError("___probe___ the database is unreachable")

            monkeypatch.setattr(error_trace_policy_store, "read_stored_rules", _unreachable)
            cache.invalidate()
            assert await cache.stored_rules(sessions) == [_rule()]
            assert "___probe___ the database is unreachable" in caplog.text
            assert "the rules it last read" in caplog.text
        finally:
            await engine.dispose()

    async def test_without_a_database_the_defaults_alone_decide(self) -> None:
        assert await ErrorTracePolicyCache().stored_rules(None) == []

    async def test_a_replacement_keeps_the_order(self, tmp_path: Path) -> None:
        engine, sessions = await create_sqlite_sessions(tmp_path / "order.sqlite")
        try:
            first, second = _rule(status="404"), _rule(status="403")
            async with sessions() as session:
                await replace_stored_rules(session, [first, second])
                await session.commit()
            async with sessions() as session:
                await replace_stored_rules(session, [second, first])
                await session.commit()
            cache = ErrorTracePolicyCache()
            assert await cache.stored_rules(sessions) == [second, first]
        finally:
            await engine.dispose()


def _load_migration():
    spec = importlib.util.spec_from_file_location("migration_0080", MIGRATION_PATH)
    assert spec is not None and spec.loader is not None
    module = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(module)
    return module


def _render(direction: str) -> str:
    migration = _load_migration()
    buffer = io.StringIO()
    context = MigrationContext.configure(
        dialect_name="postgresql", opts={"as_sql": True, "output_buffer": buffer}
    )
    with Operations.context(context):
        getattr(migration, direction)()
    return buffer.getvalue()


class TestMigration:
    def test_it_follows_0079(self) -> None:
        migration = _load_migration()
        assert migration.revision == "0080_error_trace_rules"
        assert migration.down_revision == "0079_node_update_unavailable"

    def test_the_upgrade_creates_the_table_as_the_model_declares(self) -> None:
        sql = _render("upgrade")
        assert "CREATE TABLE error_trace_rules" in sql
        table = Base.metadata.tables["error_trace_rules"]
        for column in table.columns:
            assert column.name in sql
            assert not column.nullable
        for constraint in table.constraints:
            if isinstance(constraint.name, str):
                assert constraint.name in sql, constraint.name
        assert "CONSTRAINT uq_error_trace_rules_position UNIQUE (position)" in sql
        assert "caller IN ('ui', 'api', 'mcp', '*')" in sql
        assert "log_level IN ('off', 'info', 'warning', 'error')" in sql
        # Typed columns only: no JSON for the rules.
        assert "JSON" not in sql

    def test_the_downgrade_drops_the_table(self) -> None:
        assert "DROP TABLE error_trace_rules" in _render("downgrade")

    async def test_the_check_constraints_refuse_a_value_outside_the_vocabulary(
        self, tmp_path: Path
    ) -> None:
        from sqlalchemy.exc import IntegrityError

        from control_plane.models import ErrorTraceRuleRow

        engine, sessions = await create_sqlite_sessions(tmp_path / "constraints.sqlite")
        try:
            async with sessions() as session:
                session.add(
                    ErrorTraceRuleRow(
                        position=1, caller="___probe___", authentication="*", status="*",
                        path="*", error_report=True, audit=True, metric=True, log_level="info",
                    )
                )
                with pytest.raises(IntegrityError):
                    await session.commit()
        finally:
            await engine.dispose()
