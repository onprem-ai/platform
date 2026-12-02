"""Issue #3: a deploy wrote the replica row before its inference service row.

Neither table declares a SQLAlchemy relationship, so the unit of work inserts the two rows
in the order they were added rather than in dependency order. PostgreSQL rejects that with
a foreign key violation and the operator sees "Request failed with status code 500". The
handler flushes the parent row before adding the child; this test drives the real HTTP
handler against an engine that enforces foreign keys, and asserts both rows exist.
"""

import pytest
import sqlalchemy as sa

from control_plane.models import DesiredInferenceServiceReplicaRow, DesiredInferenceServiceRow

from tests.control_plane.test_inference_services_api import ServicesHarness, api  # noqa: F401


@pytest.mark.asyncio
async def test_deploy_writes_the_service_before_its_replica(
    api: ServicesHarness,  # noqa: F811
) -> None:
    response = await api.deploy()
    assert response.status_code == 202, response.text

    async with api.sessions() as session:
        services = (
            await session.execute(
                sa.select(DesiredInferenceServiceRow.inference_service_id)
            )
        ).scalars().all()
        replicas = (
            await session.execute(
                sa.select(DesiredInferenceServiceReplicaRow.inference_service_id)
            )
        ).scalars().all()
    assert len(services) == 1
    assert replicas == services
