"""The model of a removed replica, however the replica was created."""

from pathlib import Path

from control_plane.replica_deploy_records import deployed_models_of_replicas
from tests.control_plane.sqlite_test_engine import create_sqlite_sessions
from tests.control_plane.replica_deploy_record_test_support import deploy_record


async def test_a_replica_is_named_however_it_was_created(tmp_path: Path) -> None:
    engine, sessions = await create_sqlite_sessions(tmp_path / "records.sqlite")
    async with sessions() as session:
        session.add_all(
            [
                deploy_record("first", model="___probe___-a"),
                # set-replicas writes no model on its record: the service's deploy names it.
                deploy_record("added", model=None, action="inference-service.set-replicas", hours=1),
                deploy_record(
                    "again", "first", model="___probe___-a", action="inference-service.redeploy", hours=2
                ),
                deploy_record(
                    "upgraded",
                    model="___probe___-a",
                    action="inference-service.redeploy-renamed-model-weights",
                    hours=3,
                ),
                deploy_record("other", model="___probe___-b", service_id="___probe___-service-b"),
            ]
        )
        await session.commit()
        models = await deployed_models_of_replicas(session, ["first", "added", "again", "upgraded", "other", "unknown", ""])
        assert await deployed_models_of_replicas(session, []) == {}
    await engine.dispose()
    assert {replica: model.routing_model_id for replica, model in models.items()} == {
        "first": "___probe___-a",
        "added": "___probe___-a",
        "again": "___probe___-a",
        "upgraded": "___probe___-a",
        "other": "___probe___-b",
    }
    assert models["first"].deploy_profile_path == "___probe___-hardware/___probe___-a"
