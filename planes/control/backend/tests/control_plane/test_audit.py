"""The audit recorder's disciplines, tested per the spec's §11 inventory."""

import json
import uuid
from datetime import UTC, datetime

import pytest
from pydantic import ValidationError
import sqlalchemy as sa

from control_plane.audit import (
    SystemActor,
    UserActor,
    AUDIT_ACTIONS,
    AuditTarget,
    AuditTrigger,
    audit_record_of_row,
    record_audit,
)
from control_plane.audit_routes import list_audit_actions
from control_plane.models import ControlPlaneAuditLogRow

from tests.control_plane.sqlite_test_engine import create_sqlite_sessions
from tests.control_plane.accounts import account
from control_plane.permissions import Role


def _api_trigger() -> AuditTrigger:
    return AuditTrigger(
        kind="api",
        context={
            "method": "POST",
            "route": "/api/v1/inference-services/deploy",
            "request_id": str(uuid.uuid4()),
        },
    )


def _targets() -> list[AuditTarget]:
    return [
        AuditTarget(kind="inference-service", id="svc-1"),
        AuditTarget(kind="inference-node", id=str(uuid.uuid4())),
    ]


async def _one_record(sessions, **overrides) -> ControlPlaneAuditLogRow:
    """Write one record with the defaults a test overrides."""
    kwargs = dict(
        action="inference-service.deploy",
        trigger=_api_trigger(),
        actor=UserActor(
            actor_user_id=uuid.uuid4(),
            actor_username="admin",
        ),
        client_ip="10.0.0.1",
        inference_node_id=uuid.uuid4(),
        targets=_targets(),
        parameters={"deploy_profile_path": "qwen3-27b", "model_name": "test"},
        outcome="succeeded",
    )
    kwargs.update(overrides)
    async with sessions() as session:
        await record_audit(session, **kwargs)
        await session.commit()
        row = (
            (
                await session.execute(
                    sa.select(ControlPlaneAuditLogRow).order_by(
                        ControlPlaneAuditLogRow.occurred_at.desc()
                    ).limit(1)
                )
            )
            .scalars()
            .one()
        )
    return row


class TestTheClosedVocabulary:
    async def test_an_unknown_action_fails_the_write_loudly(self, tmp_path) -> None:
        engine, sessions = await create_sqlite_sessions(tmp_path / "audit-vocab.sqlite")
        try:
            with pytest.raises(ValueError, match="closed vocabulary"):
                await _one_record(sessions, action="not-a-real-action")
        finally:
            await engine.dispose()

    async def test_every_action_in_the_vocabulary_is_a_valid_write(
        self, tmp_path
    ) -> None:
        """The vocabulary's members all write: no dead entries."""
        engine, sessions = await create_sqlite_sessions(tmp_path / "audit-members.sqlite")
        try:
            for action in sorted(AUDIT_ACTIONS):
                await _one_record(sessions, action=action)
        finally:
            await engine.dispose()

    async def test_the_action_filter_offers_exactly_the_vocabulary(self) -> None:
        """The audit page's action filter is the backend's list, never a copy."""
        administrator = account("admin", Role.ADMINISTRATOR, user_id=uuid.uuid4())

        listed = await list_audit_actions(_administrator=administrator)

        assert listed.actions == sorted(AUDIT_ACTIONS)


class TestWrittenOnce:
    async def test_records_are_kept_in_order_with_nothing_chained(self, tmp_path) -> None:
        """Each record stands alone: no field depends on the record before it,
        so concurrent writers cannot fork anything and a record never has to
        be read back before the next one is written."""
        engine, sessions = await create_sqlite_sessions(tmp_path / "audit-order.sqlite")
        try:
            first = await _one_record(sessions, parameters={"step": 1})
            second = await _one_record(sessions, parameters={"step": 2})
            assert first.audit_log_id != second.audit_log_id
            assert first.parameters == {"step": 1}
            assert second.parameters == {"step": 2}
            columns = {column.name for column in ControlPlaneAuditLogRow.__table__.columns}
            assert not {"record_hash", "previous_record_hash"} & columns
        finally:
            await engine.dispose()

    async def test_concurrent_writers_each_leave_their_record(self, tmp_path) -> None:
        """The race the removed chain had: many writers at once. Every record
        lands, and none depends on another."""
        import asyncio

        engine, sessions = await create_sqlite_sessions(tmp_path / "audit-concurrent.sqlite")
        try:
            await asyncio.gather(
                *(_one_record(sessions, parameters={"step": step}) for step in range(10))
            )
            async with sessions() as session:
                rows = (await session.execute(sa.select(ControlPlaneAuditLogRow))).scalars().all()
            assert sorted(row.parameters["step"] for row in rows) == list(range(10))
        finally:
            await engine.dispose()


class TestParameterRedaction:
    async def test_credential_named_fields_are_dropped_not_redacted(
        self, tmp_path
    ) -> None:
        engine, sessions = await create_sqlite_sessions(tmp_path / "audit-redact.sqlite")
        try:
            row = await _one_record(
                sessions,
                parameters={
                    "model_name": "test",
                    "password": "should-not-appear",
                    "api_key": "should-not-appear",
                    "nested": {"secret": "should-not-appear", "value": "kept"},
                },
            )
            # The credential-named fields are absent, not redacted.
            assert "password" not in (row.parameters or {})
            assert "api_key" not in (row.parameters or {})
            assert "secret" not in (row.parameters or {}).get("nested", {})
            # The non-credential fields survive.
            assert row.parameters["model_name"] == "test"
            assert row.parameters["nested"]["value"] == "kept"
        finally:
            await engine.dispose()

    async def test_a_huge_parameter_snapshot_is_bounded(self, tmp_path) -> None:
        engine, sessions = await create_sqlite_sessions(tmp_path / "audit-bound.sqlite")
        try:
            row = await _one_record(
                sessions,
                parameters={"blob": "x" * (16 * 1024 + 100)},
            )
            assert "_truncated" in (row.parameters or {})
            assert len(row.parameters["_truncated"]) <= 16 * 1024 + 30
        finally:
            await engine.dispose()


class TestTheActorModel:
    async def test_a_system_actor_has_no_user_no_ip(self, tmp_path) -> None:
        engine, sessions = await create_sqlite_sessions(tmp_path / "audit-system.sqlite")
        try:
            row = await _one_record(
                sessions,
                actor=SystemActor(),
                client_ip=None,
            )
            assert row.actor_kind == "system"
            assert row.actor_user_id is None
            assert row.actor_username is None
            assert row.client_ip is None
        finally:
            await engine.dispose()

    async def test_the_actor_shape_is_validated(self, tmp_path) -> None:
        """The union rejects a mixed actor: a system actor with a username
        but no user id (or the reverse) is a design defect, not data."""
        with pytest.raises(ValidationError, match="exactly when"):
            SystemActor(actor_username="admin")
        with pytest.raises(ValidationError):
            SystemActor(actor_user_id=uuid.uuid4())


class TestTheRecordShape:
    async def test_the_row_answers_the_full_record(self, tmp_path) -> None:
        engine, sessions = await create_sqlite_sessions(tmp_path / "audit-shape.sqlite")
        try:
            row = await _one_record(sessions)
            record = audit_record_of_row(row)
            assert record.action == "inference-service.deploy"
            assert record.actor_kind == "user"
            assert record.outcome == "succeeded"
            assert len(record.targets) == 2
            assert record.trigger_kind == "api"
            assert "request_id" in record.trigger
        finally:
            await engine.dispose()


class TestTheRoutingModel:
    async def test_a_record_carries_its_routing_model_and_the_list_finds_it_by_id(
        self, tmp_path
    ) -> None:
        """The Status page's timeline names an action's record by id and links to it;
        the list answers exactly that record, with the model it touched."""
        from control_plane.audit_routes import AuditLogListRequest, list_audit_log

        engine, sessions = await create_sqlite_sessions(tmp_path / "audit-model.sqlite")
        try:
            wanted = await _one_record(sessions, routing_model_id="qwen3.8-27b")
            await _one_record(sessions)
            administrator = account("admin", Role.ADMINISTRATOR, user_id=uuid.uuid4())
            async with sessions() as session:
                listed = await list_audit_log(
                    AuditLogListRequest(audit_log_id=wanted.audit_log_id),
                    request=None,  # type: ignore[arg-type]
                    _administrator=administrator,
                    database_session=session,
                )
            [record] = listed.records
            assert record.audit_log_id == wanted.audit_log_id
            assert record.routing_model_id == "qwen3.8-27b"
            assert wanted.routing_model_id == "qwen3.8-27b"
        finally:
            await engine.dispose()

    async def test_the_list_takes_its_filters_in_the_form_json_carries_them(
        self, tmp_path
    ) -> None:
        """A date-time and an id reach the route as JSON strings, validated after the
        body is parsed; the list answered 422 for every one of them."""
        from pydantic import TypeAdapter

        from control_plane.audit_routes import AuditLogListRequest, list_audit_log

        engine, sessions = await create_sqlite_sessions(tmp_path / "audit-json.sqlite")
        try:
            wanted = await _one_record(sessions)
            await _one_record(sessions)
            # What FastAPI does with a request body: parse the JSON, then validate.
            list_request = TypeAdapter(AuditLogListRequest).validate_python(
                json.loads(
                    json.dumps(
                        {
                            "audit_log_id": str(wanted.audit_log_id),
                            "actor_user_id": str(wanted.actor_user_id),
                            "inference_node_id": str(wanted.inference_node_id),
                            "occurred_from": "2000-01-01T00:00:00Z",
                            "occurred_until": "2999-01-01T00:00:00+01:00",
                        }
                    )
                )
            )
            administrator = account("admin", Role.ADMINISTRATOR, user_id=uuid.uuid4())
            async with sessions() as session:
                listed = await list_audit_log(
                    list_request,
                    request=None,  # type: ignore[arg-type]
                    _administrator=administrator,
                    database_session=session,
                )
            assert [record.audit_log_id for record in listed.records] == [wanted.audit_log_id]

            paged = TypeAdapter(AuditLogListRequest).validate_python(
                {"cursor": str(wanted.audit_log_id)}
            )
            assert paged.cursor == wanted.audit_log_id
        finally:
            await engine.dispose()

    async def test_a_record_without_a_model_says_so_with_null(self, tmp_path) -> None:
        engine, sessions = await create_sqlite_sessions(tmp_path / "audit-no-model.sqlite")
        try:
            row = await _one_record(sessions, action="api-gateway-key.create")
            assert row.routing_model_id is None
            assert audit_record_of_row(row).routing_model_id is None
        finally:
            await engine.dispose()
