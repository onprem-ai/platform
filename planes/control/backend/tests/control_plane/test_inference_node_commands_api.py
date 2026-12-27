"""Command-oriented HTTP contract for inference-node operations."""

import hashlib
import uuid
from collections.abc import AsyncIterator
from datetime import UTC, datetime, timedelta
from pathlib import Path
from unittest.mock import AsyncMock

import pytest
from httpx import ASGITransport, AsyncClient
from sqlalchemy import select

from control_plane.auth import require_user
from control_plane.certificate_authority import ensure_root, issue_inference_node_certificate
from control_plane.config import settings
from control_plane.database import get_session
from control_plane.control_plane_address import (
    detect_lan_address,
    record_lan_address_detection,
)
from control_plane.models import (
    ControlPlaneAuditLogRow,
    ControlPlaneEndpointRow,
    ControlPlaneNodeRow,
    ControlPlaneSettingsRow,
    InferenceNodeJoinTokenRow,
    InferenceNodeRow,
    IssuedCertificateRow,
)
from tests.control_plane.inference_node_tls_support import certificate_signing_request
from tests.control_plane.machine_address_support import this_machine_row
from tests.control_plane.sqlite_test_engine import create_sqlite_sessions
from tests.control_plane.accounts import account
from control_plane.permissions import Role



def _release_option() -> str:
    """The install command names the control plane's own release (D10)."""
    from control_plane.build_version import installed_build_version
    from control_plane.software_updates.compatibility import release_of_build

    release = release_of_build(installed_build_version())
    return f"--release {release.exact} " if release is not None else ""


_RELEASE_OPTION = _release_option()

@pytest.fixture
async def join_token_sessions(tmp_path: Path, monkeypatch: pytest.MonkeyPatch):
    """The database the ``client`` fixture serves, holding the control plane's root."""
    engine, sessions = await create_sqlite_sessions(tmp_path / "inference-node-commands.sqlite")
    encryption_key = tmp_path / "config-encryption-key"
    encryption_key.write_text("___probe___-config-encryption-secret", encoding="utf-8")
    monkeypatch.setattr(settings, "config_encryption_key_file", str(encryption_key))
    await ensure_root(sessions)
    yield sessions
    await engine.dispose()


@pytest.fixture
async def client(
    tmp_path: Path, monkeypatch: pytest.MonkeyPatch, join_token_sessions
) -> AsyncIterator[tuple[AsyncClient, uuid.UUID, AsyncMock]]:
    session_secret_path = tmp_path / "session-key"
    session_secret_path.write_text("test-session-secret", encoding="utf-8")
    monkeypatch.setattr(settings, "session_secret_file", str(session_secret_path))

    from control_plane.main import fastapi_app

    sessions = join_token_sessions
    inference_node_id = uuid.uuid4()
    now = datetime.now(UTC)
    async with sessions() as database_session:
        database_session.add(
            InferenceNodeRow(
                inference_node_id=inference_node_id,
                hostname="gpu-1",
                latest_boot_id="boot-1",
                lifecycle_manager_version="1.0.0",
                execution_class="EXECUTION_CLASS_CONTAINER",
                container_runtime="docker",
                container_runtime_version="27",
                supports_dynamic_mig=False,
                administrative_state="active",
                administrative_state_changed_at=now,
                first_seen_at=now,
                observed_state_revision=0,
                applied_desired_state_revision=0,
            )
        )
        await database_session.commit()

    async def override_get_session():
        async with sessions() as database_session:
            yield database_session

    administrator = account("admin", Role.ADMINISTRATOR, user_id=uuid.uuid4())
    fastapi_app.dependency_overrides[require_user] = lambda: administrator
    notification_bus = AsyncMock()
    fastapi_app.state.control_plane_notification_bus = notification_bus
    fastapi_app.dependency_overrides[get_session] = override_get_session
    async with AsyncClient(
        transport=ASGITransport(app=fastapi_app), base_url="http://test"
    ) as http_client:
        yield http_client, inference_node_id, notification_bus
    fastapi_app.dependency_overrides.clear()
    del fastapi_app.state.control_plane_notification_bus


@pytest.mark.asyncio
async def test_list_and_set_administrative_state_use_command_paths(client) -> None:
    http_client, inference_node_id, notification_bus = client

    listed = await http_client.get("/api/v1/inference-nodes/list")
    assert listed.status_code == 200, listed.text
    assert listed.json()["inference_nodes"][0]["inference_node_id"] == str(
        inference_node_id
    )

    changed = await http_client.post(
        "/api/v1/inference-nodes/set-administrative-state",
        json={
            "inference_node_id": str(inference_node_id),
            "administrative_state": "active",
        },
    )
    assert changed.status_code == 200, changed.text
    assert changed.json()["administrative_state"] == "active"
    notification_bus.publish_inference_node_state_changed.assert_awaited_once_with(
        event_type="inference_node.administrative_state_changed",
        inference_node_id=inference_node_id,
    )


@pytest.mark.asyncio
async def test_old_routes_are_not_aliased_and_request_is_strict(client) -> None:
    http_client, inference_node_id, _notification_bus = client

    assert (await http_client.get("/api/inference-nodes")).status_code == 404
    assert (
        await http_client.patch(
            f"/api/inference-nodes/{inference_node_id}/administrative-state",
            json={"administrative_state": "maintenance"},
        )
    ).status_code == 404
    invalid = await http_client.post(
        "/api/v1/inference-nodes/set-administrative-state",
        json={
            "inference_node_id": str(inference_node_id),
            "administrative_state": "active",
            "unexpected": True,
        },
    )
    assert invalid.status_code == 422
    assert invalid.json()["detail"][0]["loc"] == ["body", "unexpected"]


@pytest.mark.asyncio
async def test_unknown_inference_node_error_names_the_id(client) -> None:
    http_client, _inference_node_id, _notification_bus = client
    unknown_id = uuid.uuid4()
    response = await http_client.post(
        "/api/v1/inference-nodes/set-administrative-state",
        json={"inference_node_id": str(unknown_id), "administrative_state": "active"},
    )
    assert response.status_code == 404
    assert str(unknown_id) in response.json()["detail"]


#: The name a browser may open the admin UI under: a public name the inference nodes
#: must never be told to dial. Every join-token request below carries it, and no answer
#: may name it.
BROWSER_HOST = "platform-admin-demo.example.test"


async def _create_join_token(http_client: AsyncClient):
    return await http_client.post(
        "/api/v1/inference-nodes/join-tokens/create",
        headers={"Host": f"{BROWSER_HOST}:3443"},
    )


def _set_proxy(monkeypatch: pytest.MonkeyPatch, **variables: str) -> None:
    """Exactly these proxy variables in this process's environment, in either case."""
    for name in ("HTTPS_PROXY", "HTTP_PROXY", "ALL_PROXY", "NO_PROXY"):
        monkeypatch.delenv(name, raising=False)
        monkeypatch.delenv(name.lower(), raising=False)
    for name, value in variables.items():
        monkeypatch.setenv(name, value)


async def _register_this_machine(join_token_sessions) -> None:
    """This machine registers as a control-plane backend instance does at start: it
    reports what its detector's file names into its own row."""
    async with join_token_sessions() as database_session:
        row = this_machine_row(hostname="cp-1")
        record_lan_address_detection(row, await detect_lan_address(), datetime.now(UTC))
        database_session.add(row)
        await database_session.commit()


async def _add_machine(
    join_token_sessions, hostname: str, lan_address: str, inference_port: int
) -> None:
    """Another control-plane machine, automatic, with the endpoint row it announced."""
    control_plane_node_id = uuid.uuid4()
    now = datetime.now(UTC)
    async with join_token_sessions() as database_session:
        database_session.add(
            ControlPlaneNodeRow(
                control_plane_node_id=control_plane_node_id,
                hostname=hostname,
                first_registered_at=now,
                last_registered_at=now,
                control_plane_address_mode="automatic",
                lan_address_detected=lan_address,
                lan_address_reported_at=now,
            )
        )
        await database_session.flush()
        database_session.add(
            ControlPlaneEndpointRow(
                control_plane_node_id=control_plane_node_id,
                management_address=lan_address,
                management_port=inference_port,
                enabled=True,
                updated_at=now,
            )
        )
        await database_session.commit()


def _this_machine_body(**fields) -> dict:
    return {"control_plane_node_id": str(settings.control_plane_node_id), **fields}


@pytest.mark.asyncio
class TestJoinTokens:
    """A join token and the commands that use it, assembled by the control plane: the
    install command for a new machine and the connect command for an installed one.
    The addresses in them are every control-plane machine's address for inference
    nodes in effect, this machine first, never the address the administrator's
    browser opened the page on."""

    async def test_this_machines_lan_address_names_the_address_when_nothing_is_configured(
        self,
        client: tuple[AsyncClient, uuid.UUID, AsyncMock],
        join_token_sessions,
        machine_addresses_file,
    ) -> None:
        http_client, _node_id, _service = client
        machine_addresses_file.write("192.0.2.240", ["192.0.2.240", "172.17.0.1"])
        await _register_this_machine(join_token_sessions)

        response = await _create_join_token(http_client)

        assert response.status_code == 200, response.text
        payload = response.json()
        # The inference port is 443 and so is omitted.
        address = "192.0.2.240"
        assert payload["management_addresses"] == [
            {
                "control_plane_node_id": str(settings.control_plane_node_id),
                "hostname": "cp-1",
                "management_address": address,
                "address_source": "machine-lan-address",
            }
        ]
        assert "enrollment_port" not in payload
        assert BROWSER_HOST not in response.text
        token, fingerprint = payload["join_token"], payload["ca_sha256"]
        assert payload["install_command"] == (
            "curl -fsSL https://get.onprem.ai/node | sh -s -- "
            f"{_RELEASE_OPTION}--control-plane-gateway-address {address} "
            f"--control-plane-root-certificate-sha256 {fingerprint} --join-token {token}"
        )
        assert payload["connect_command"] == (
            f"sudo onprem-ai-node connect --control-plane-gateway-address {address} "
            f"--control-plane-root-certificate-sha256 {fingerprint} --join-token {token}"
        )

    async def test_the_install_command_names_the_control_planes_outbound_proxy(
        self,
        client: tuple[AsyncClient, uuid.UUID, AsyncMock],
        join_token_sessions,
        machine_addresses_file,
        monkeypatch: pytest.MonkeyPatch,
    ) -> None:
        """The proxy and its exceptions are exported in a line before the command, so
        curl and the installer both use them; the sign-in is a placeholder. The names the
        stack adds to the exceptions stay out, and the plain command stays as it is."""
        http_client, _node_id, _service = client
        machine_addresses_file.write("192.0.2.240", ["192.0.2.240"])
        await _register_this_machine(join_token_sessions)
        _set_proxy(monkeypatch)

        without_proxy = (await _create_join_token(http_client)).json()
        assert without_proxy["install_command_with_outbound_proxy"] is None

        _set_proxy(
            monkeypatch,
            HTTPS_PROXY="http://___probe___user:___probe___p@ss@proxy.example.test:3128",
            NO_PROXY="192.0.2.0/24, .example.test,localhost,postgres",
        )
        response = await _create_join_token(http_client)
        payload = response.json()
        assert payload["install_command_with_outbound_proxy"] == (
            "export HTTPS_PROXY='http://<user>:<password>@proxy.example.test:3128' "
            "NO_PROXY=192.0.2.0/24,.example.test\n" + payload["install_command"]
        )
        assert "PROXY" not in payload["install_command"]
        assert "PROXY" not in payload["connect_command"]
        assert "___probe___" not in response.text

        _set_proxy(monkeypatch, ALL_PROXY="http://proxy.example.test:3128")
        payload = (await _create_join_token(http_client)).json()
        assert payload["install_command_with_outbound_proxy"] == (
            "export HTTPS_PROXY=http://proxy.example.test:3128 "
            "HTTP_PROXY=http://proxy.example.test:3128\n" + payload["install_command"]
        )

    async def test_every_machines_address_is_named_this_machine_first(
        self,
        client: tuple[AsyncClient, uuid.UUID, AsyncMock],
        join_token_sessions,
        machine_addresses_file,
    ) -> None:
        """The install command names every machine, so a node joins while one is down
        and checks each address against the pinned root before it joins."""
        http_client, _node_id, _service = client
        machine_addresses_file.write("192.0.2.240", ["192.0.2.240"])
        await _register_this_machine(join_token_sessions)
        await _add_machine(join_token_sessions, "a-cp-0", "192.0.2.239", 443)
        await _add_machine(join_token_sessions, "cp-2", "fd00::241", 8443)

        response = await _create_join_token(http_client)

        assert response.status_code == 200, response.text
        payload = response.json()
        assert [
            (address["hostname"], address["management_address"])
            for address in payload["management_addresses"]
        ] == [("cp-1", "192.0.2.240"), ("a-cp-0", "192.0.2.239"), ("cp-2", "[fd00::241]:8443")]
        dialled = "'192.0.2.240,192.0.2.239,[fd00::241]:8443'"
        assert f"--control-plane-gateway-address {dialled} " in payload["install_command"]
        assert f"--control-plane-gateway-address {dialled} " in payload["connect_command"]

    async def test_a_public_url_is_never_an_address_in_the_commands(
        self,
        client: tuple[AsyncClient, uuid.UUID, AsyncMock],
        join_token_sessions,
        machine_addresses_file,
    ) -> None:
        http_client, _node_id, _service = client
        machine_addresses_file.write("192.0.2.240", ["192.0.2.240"])
        await _register_this_machine(join_token_sessions)
        async with join_token_sessions() as database_session:
            database_session.add(
                ControlPlaneSettingsRow(
                    singleton_key=1,
                    timezone="UTC",
                    api_gateway_lan_base_url_mode="automatic",
                    api_gateway_public_base_url="https://api.example.test/gateway",
                )
            )
            await database_session.commit()

        response = await _create_join_token(http_client)

        assert response.status_code == 200, response.text
        assert "api.example.test" not in response.text
        assert response.json()["management_addresses"][0]["management_address"] == "192.0.2.240"

    async def test_a_manual_address_wins_over_the_detected_one(
        self,
        client: tuple[AsyncClient, uuid.UUID, AsyncMock],
        join_token_sessions,
        machine_addresses_file,
    ) -> None:
        http_client, _node_id, _service = client
        machine_addresses_file.write("192.0.2.240", ["192.0.2.240"])
        await _register_this_machine(join_token_sessions)

        stored = await http_client.put(
            "/api/config/inference-node-endpoints",
            json=_this_machine_body(
                control_plane_address_mode="manual", control_plane_address="cp.example.com"
            ),
        )
        assert stored.status_code == 200, stored.text

        response = await _create_join_token(http_client)

        assert response.status_code == 200, response.text
        [address] = response.json()["management_addresses"]
        assert address["management_address"] == "cp.example.com"
        assert address["address_source"] == "manual"
        assert BROWSER_HOST not in response.text

    async def test_the_token_is_stored_only_as_its_digest_and_expires_in_15_minutes(
        self,
        client: tuple[AsyncClient, uuid.UUID, AsyncMock],
        join_token_sessions,
        machine_addresses_file,
    ) -> None:
        http_client, _node_id, _service = client
        machine_addresses_file.write("192.0.2.240", ["192.0.2.240"])
        await _register_this_machine(join_token_sessions)
        before = datetime.now(UTC)

        payload = (await _create_join_token(http_client)).json()

        async with join_token_sessions() as database_session:
            rows = (await database_session.scalars(select(InferenceNodeJoinTokenRow))).all()
            audit = (
                await database_session.scalars(
                    select(ControlPlaneAuditLogRow).where(
                        ControlPlaneAuditLogRow.action == "inference-node.create-join-token"
                    )
                )
            ).all()
        assert [row.join_token_sha256 for row in rows] == [
            hashlib.sha256(payload["join_token"].encode()).hexdigest()
        ]
        expires_at = datetime.fromisoformat(payload["expires_at"])
        assert timedelta(minutes=15) <= expires_at - before < timedelta(minutes=16)
        assert len(audit) == 1
        # The audit record names the expiry, never the token.
        assert payload["join_token"] not in str(audit[0].parameters)

    async def test_two_open_dialogs_get_two_valid_tokens(
        self,
        client: tuple[AsyncClient, uuid.UUID, AsyncMock],
        join_token_sessions,
        machine_addresses_file,
    ) -> None:
        http_client, _node_id, _service = client
        machine_addresses_file.write("192.0.2.240", ["192.0.2.240"])
        await _register_this_machine(join_token_sessions)
        first = await _create_join_token(http_client)
        second = await _create_join_token(http_client)
        assert first.json()["join_token"] != second.json()["join_token"]

    async def test_without_the_machine_address_file_it_refuses_with_the_reason(
        self,
        client: tuple[AsyncClient, uuid.UUID, AsyncMock],
        join_token_sessions,
        machine_addresses_file,
    ) -> None:
        """The browser's address is never the fallback: with no address in effect the
        command is refused with why, and nothing names the browser's host."""
        http_client, _node_id, _service = client
        machine_addresses_file.remove()
        await _register_this_machine(join_token_sessions)

        response = await _create_join_token(http_client)

        assert response.status_code == 409, response.text
        detail = response.json()["detail"]
        assert "machine-address-detector" in detail
        assert BROWSER_HOST not in detail

    async def test_a_machine_without_a_lan_address_refuses_with_the_way_out(
        self,
        client: tuple[AsyncClient, uuid.UUID, AsyncMock],
        join_token_sessions,
        machine_addresses_file,
    ) -> None:
        http_client, _node_id, _service = client
        machine_addresses_file.write(None, ["172.17.0.1"])
        await _register_this_machine(join_token_sessions)

        response = await _create_join_token(http_client)

        assert response.status_code == 409, response.text
        detail = response.json()["detail"]
        assert "Configuration → Network → Inference node endpoints" in detail
        assert BROWSER_HOST not in detail

    async def test_manual_mode_without_an_address_refuses_with_the_way_out(
        self,
        client: tuple[AsyncClient, uuid.UUID, AsyncMock],
        join_token_sessions,
        machine_addresses_file,
    ) -> None:
        http_client, _node_id, _service = client
        machine_addresses_file.write("192.0.2.240", ["192.0.2.240"])
        await _register_this_machine(join_token_sessions)
        switched = await http_client.put(
            "/api/config/inference-node-endpoints",
            json=_this_machine_body(control_plane_address_mode="manual"),
        )
        assert switched.status_code == 200, switched.text

        response = await _create_join_token(http_client)

        assert response.status_code == 409, response.text
        detail = response.json()["detail"]
        assert "Configuration → Network → Inference node endpoints" in detail
        assert "address for inference nodes" in detail
        assert "192.0.2.240" not in detail

    async def test_an_inference_port_other_than_443_is_named_in_the_commands(
        self,
        client: tuple[AsyncClient, uuid.UUID, AsyncMock],
        join_token_sessions,
        monkeypatch: pytest.MonkeyPatch,
        machine_addresses_file,
    ) -> None:
        http_client, _node_id, _service = client
        monkeypatch.setattr(settings, "inference_port", 8444)
        machine_addresses_file.write("fd00::10", ["fd00::10"])
        await _register_this_machine(join_token_sessions)

        response = await _create_join_token(http_client)

        assert response.status_code == 200, response.text
        payload = response.json()
        assert payload["management_addresses"][0]["management_address"] == "[fd00::10]:8444"
        assert "--control-plane-gateway-address '[fd00::10]:8444'" in payload["install_command"]
        assert "--control-plane-gateway-address '[fd00::10]:8444'" in payload["connect_command"]

    async def test_the_commands_quote_every_value(
        self,
        client: tuple[AsyncClient, uuid.UUID, AsyncMock],
        join_token_sessions,
        monkeypatch: pytest.MonkeyPatch,
        machine_addresses_file,
    ) -> None:
        http_client, _node_id, _service = client
        machine_addresses_file.write("192.0.2.240", ["192.0.2.240"])
        await _register_this_machine(join_token_sessions)
        monkeypatch.setattr(settings, "distribution_base_url", "https://mirror.example/a b")

        payload = (await _create_join_token(http_client)).json()

        # The installer always comes from get.onprem.ai; a mirror this control
        # plane downloads from is named for every download after the start.
        assert payload["install_command"].startswith(
            "curl -fsSL https://get.onprem.ai/node | sh -s -- "
            f"{_RELEASE_OPTION}--software-release-url 'https://mirror.example/a b' --control-plane-gateway-address "
        )


async def _set_nickname(http_client, inference_node_id, nickname):
    return await http_client.post(
        "/api/v1/inference-nodes/set-nickname",
        json={"inference_node_id": str(inference_node_id), "nickname": nickname},
    )


@pytest.mark.asyncio
async def test_a_nickname_names_the_node_and_removing_it_brings_the_hostname_back(client) -> None:
    http_client, inference_node_id, notification_bus = client

    named = await _set_nickname(http_client, inference_node_id, "  lab-host  ")
    assert named.status_code == 200, named.text
    assert named.json()["nickname"] == "lab-host"
    assert named.json()["display_name"] == "lab-host"
    # The hostname is the node's own report; a nickname never changes it.
    assert named.json()["hostname"] == "gpu-1"
    notification_bus.publish_inference_node_state_changed.assert_awaited_with(
        event_type="inference_node.nickname_changed",
        inference_node_id=inference_node_id,
    )

    for removal in (None, "", "   "):
        cleared = await _set_nickname(http_client, inference_node_id, removal)
        assert cleared.status_code == 200, cleared.text
        assert cleared.json()["nickname"] is None
        assert cleared.json()["display_name"] == "gpu-1"


@pytest.mark.asyncio
async def test_a_nickname_change_is_audited_with_the_old_and_new_name(client) -> None:
    http_client, inference_node_id, _notification_bus = client
    from control_plane.database import get_session as _get_session
    from control_plane.main import fastapi_app
    from control_plane.models import ControlPlaneAuditLogRow
    from sqlalchemy import select

    await _set_nickname(http_client, inference_node_id, "first")
    await _set_nickname(http_client, inference_node_id, None)

    session_generator = fastapi_app.dependency_overrides[_get_session]()
    database_session = await session_generator.__anext__()
    try:
        records = (
            await database_session.scalars(
                select(ControlPlaneAuditLogRow)
                .where(ControlPlaneAuditLogRow.action == "inference-node.set-nickname")
                .order_by(ControlPlaneAuditLogRow.occurred_at)
            )
        ).all()
    finally:
        await session_generator.aclose()
    assert [record.parameters for record in records] == [
        {"previous_nickname": None, "nickname": "first"},
        {"previous_nickname": "first", "nickname": None},
    ]
    assert all(record.inference_node_id == inference_node_id for record in records)


@pytest.mark.asyncio
async def test_a_nickname_that_does_not_fit_says_how_long_it_may_be(client) -> None:
    http_client, inference_node_id, _notification_bus = client
    response = await _set_nickname(http_client, inference_node_id, "n" * 256)
    assert response.status_code == 422, response.text
    assert "a nickname has at most 255" in response.json()["detail"]


@pytest.mark.asyncio
async def test_an_unknown_node_cannot_be_given_a_nickname(client) -> None:
    http_client, _inference_node_id, _notification_bus = client
    response = await _set_nickname(http_client, uuid.uuid4(), "ghost")
    assert response.status_code == 404, response.text
    assert "was not found" in response.json()["detail"]


@pytest.mark.asyncio
async def test_removing_a_node_revokes_its_certificates_and_ends_its_stream_here(
    client, join_token_sessions
) -> None:
    """The Remove action runs the one administrative-state transition: sessions end,
    every certificate of the node is revoked, and a stream this instance holds ends."""
    http_client, inference_node_id, _notification_bus = client
    csr_pem, _key_pem = certificate_signing_request()
    async with join_token_sessions() as database_session:
        await issue_inference_node_certificate(database_session, inference_node_id, csr_pem, 30)
        await database_session.commit()
    closed: list[uuid.UUID] = []

    class _StreamHolder:
        def close_inference_node_stream(self, closing_id: uuid.UUID) -> bool:
            closed.append(closing_id)
            return True

    from control_plane.main import fastapi_app

    fastapi_app.state.inference_management_service = _StreamHolder()
    try:
        removed = await http_client.post(
            "/api/v1/inference-nodes/set-administrative-state",
            json={"inference_node_id": str(inference_node_id), "administrative_state": "removed"},
        )
    finally:
        del fastapi_app.state.inference_management_service
    assert removed.status_code == 200, removed.text
    assert closed == [inference_node_id]
    async with join_token_sessions() as database_session:
        certificates = (
            await database_session.scalars(
                select(IssuedCertificateRow).where(
                    IssuedCertificateRow.inference_node_id == inference_node_id
                )
            )
        ).all()
    assert certificates and all(row.revoked_at is not None for row in certificates)

    again = await http_client.post(
        "/api/v1/inference-nodes/set-administrative-state",
        json={"inference_node_id": str(inference_node_id), "administrative_state": "active"},
    )
    assert again.status_code == 409, again.text


@pytest.mark.asyncio
async def test_removing_a_node_deletes_what_is_desired_on_it(client, join_token_sessions) -> None:
    """A removed node runs nothing the operator can see: its desired replicas (and the
    pinned env files they would send it) go with the removal, in the same transaction,
    so a record that comes back starts with nothing desired on it. The inference
    service and a replica on another node stay."""
    from control_plane.desired_state import DesiredStateBuilder
    from control_plane.models import (
        DesiredInferenceServiceReplicaGpuAssignmentRow,
        DesiredInferenceServiceReplicaRow,
        DesiredInferenceServiceRow,
    )
    from tests.control_plane.model_weight_test_support import (
        add_desired_inference_service,
        inference_node_row,
    )

    http_client, inference_node_id, _bus = client
    other_node_id = uuid.uuid4()
    async with join_token_sessions() as database_session:
        database_session.add(inference_node_row(other_node_id))
        await database_session.flush()
        service, replica = await add_desired_inference_service(database_session, inference_node_id)
        _, kept = await add_desired_inference_service(database_session, other_node_id)
        await database_session.commit()

    removed = await http_client.post(
        "/api/v1/inference-nodes/set-administrative-state",
        json={"inference_node_id": str(inference_node_id), "administrative_state": "removed"},
    )

    assert removed.status_code == 200, removed.text
    async with join_token_sessions() as database_session:
        replicas = (await database_session.scalars(select(DesiredInferenceServiceReplicaRow))).all()
        assignments = (
            await database_session.scalars(select(DesiredInferenceServiceReplicaGpuAssignmentRow))
        ).all()
        audit = (
            await database_session.scalars(
                select(ControlPlaneAuditLogRow).where(
                    ControlPlaneAuditLogRow.action == "inference-node.set-administrative-state"
                )
            )
        ).all()
        assert await database_session.get(DesiredInferenceServiceRow, service.inference_service_id)
    assert [row.inference_service_replica_id for row in replicas] == [
        kept.inference_service_replica_id
    ]
    assert {row.inference_node_id for row in assignments} == {other_node_id}
    assert audit[-1].parameters["deleted_inference_service_replica_ids"] == [
        replica.inference_service_replica_id
    ]
    desired = await DesiredStateBuilder(join_token_sessions).build(inference_node_id)
    assert list(desired.inference_service_replicas) == []


@pytest.mark.asyncio
async def test_maintenance_is_not_an_administrative_state(client) -> None:
    """A node's maintenance is the node's own state, started with start-maintenance."""
    http_client, inference_node_id, _notification_bus = client
    refused = await http_client.post(
        "/api/v1/inference-nodes/set-administrative-state",
        json={"inference_node_id": str(inference_node_id), "administrative_state": "maintenance"},
    )
    assert refused.status_code == 422
