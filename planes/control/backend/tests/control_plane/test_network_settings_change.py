"""A change of a control-plane machine's addresses and ports through the UI, the API or MCP.

The app writes the change for onprem-ai-ctl into one folder of the machine and reads what
became of it from another; here a test stands in for onprem-ai-ctl
(planes/control/ctl/internal/controlplane/settings_request.go).

control_plane/network_settings_change.py, control_plane/network_settings_api.py,
control_plane/web_ui_port.py.
"""

import json
import uuid
from collections.abc import AsyncIterator, Awaitable, Callable
from datetime import UTC, datetime, timedelta
from pathlib import Path

import pytest
from fastapi import FastAPI
from httpx import ASGITransport, AsyncClient, Response
from sqlalchemy import select
from sqlalchemy.ext.asyncio import AsyncSession, async_sessionmaker
from starlette.requests import Request

from control_plane import network_settings_api
from control_plane.auth import require_user
from control_plane.config import settings
from control_plane.database import get_session
from control_plane.models import (
    ControlPlaneAuditLogRow,
    ControlPlaneBackendInstanceRow,
    ControlPlaneNodeRow,
)
from control_plane.network_settings_change import NetworkSettingsFollower, wait_until_taken
from control_plane.permissions import Role
from control_plane.web_ui_port import SignedInBrowser, signed_in_browser
from tests.control_plane.accounts import account
from tests.control_plane.machine_address_support import this_machine_row
from tests.control_plane.sqlite_test_engine import create_sqlite_sessions

READ = "/api/config/network-settings"
CHANGE = "/api/config/network-settings/change"
THIS_MACHINE = "cp-b"


class OnpremAiCtl:
    """onprem-ai-ctl's side of the two folders."""

    def __init__(self, folder: Path) -> None:
        self.requests = folder / "settings-request"
        self.answers = folder / "settings-answer"
        self.requests.mkdir()
        self.answers.mkdir()

    def request(self) -> dict | None:
        path = self.requests / "request.json"
        return json.loads(path.read_text()) if path.exists() else None

    def web_ui_reached(self) -> dict | None:
        path = self.requests / "web-ui-reached.json"
        return json.loads(path.read_text()) if path.exists() else None

    def report(self, change: dict | None = None, **facts) -> None:
        """Write answer.json, by default as for a config file with one of the settings."""
        answer = {
            "reported_at": datetime.now(UTC).isoformat(),
            "config_file": "/etc/onprem-ai/control-plane/config.env",
            "config_file_exists": True,
            "settings": {"API_HTTPS_PORT": "443"},
            "mistakes": None,
            "lines_without_effect": None,
            "edits_not_applied": None,
            "previous_admin_https_port": None,
            "previous_node_connect_https_port": None,
            "change": change,
        }
        (self.answers / "answer.json").write_text(json.dumps(answer | facts))

    def end(self, state: str, message: str, error_report_id: str = "", **facts) -> None:
        """Take the request and end it."""
        request = self.request()
        assert request is not None
        (self.requests / "request.json").unlink()
        now = datetime.now(UTC).isoformat()
        self.report(
            {
                "change_id": request["change_id"],
                "state": state,
                "message": message,
                "error_report_id": error_report_id,
                "started_at": now,
                "ended_at": None if state == "applying" else now,
                "before": {},
            },
            **facts,
        )


@pytest.fixture
def ctl(tmp_path: Path, monkeypatch: pytest.MonkeyPatch) -> OnpremAiCtl:
    folders = OnpremAiCtl(tmp_path)
    monkeypatch.setenv("SETTINGS_REQUEST_DIRECTORY", str(folders.requests))
    monkeypatch.setenv("SETTINGS_ANSWER_DIRECTORY", str(folders.answers))
    monkeypatch.setattr(signed_in_browser, "seen_at", None)
    folders.report()
    return folders


@pytest.fixture
async def sessions(tmp_path: Path) -> AsyncIterator[async_sessionmaker[AsyncSession]]:
    engine, session_factory = await create_sqlite_sessions(tmp_path / "settings.sqlite")
    async with session_factory() as database_session:
        database_session.add(
            this_machine_row(lan_address_detected="192.0.2.20", hostname=THIS_MACHINE)
        )
        await database_session.commit()
    yield session_factory
    await engine.dispose()


@pytest.fixture
def follower(sessions) -> NetworkSettingsFollower:
    return NetworkSettingsFollower(sessions)


@pytest.fixture
async def api(
    sessions, follower, monkeypatch: pytest.MonkeyPatch
) -> AsyncIterator[AsyncClient]:
    async def nobody_answers_yet(*_arguments: object) -> None:
        return None

    monkeypatch.setattr(network_settings_api, "wait_until_taken", nobody_answers_yet)
    application = FastAPI()
    application.include_router(network_settings_api.network_settings_router)
    application.state.network_settings_follower = follower

    async def override_session() -> AsyncIterator[AsyncSession]:
        async with sessions() as database_session:
            yield database_session

    admin = account("admin", Role.ADMINISTRATOR, user_id=uuid.uuid4())
    application.dependency_overrides[get_session] = override_session
    application.dependency_overrides[require_user] = lambda: admin
    async with AsyncClient(
        transport=ASGITransport(app=application), base_url="https://192.0.2.20:3443"
    ) as client:
        yield client


def _now() -> datetime:
    return datetime.now(UTC)


async def _change(api: AsyncClient, machines: list[uuid.UUID] | None = None, **body) -> Response:
    return await api.post(
        CHANGE,
        json={
            "control_plane_node_ids": [
                str(machine) for machine in machines or [settings.control_plane_node_id]
            ],
            **body,
        },
    )


async def _machine(api: AsyncClient, hostname: str = THIS_MACHINE) -> dict:
    answer = await api.get(READ)
    assert answer.status_code == 200, answer.text
    [machine] = [
        entry
        for entry in answer.json()["control_plane_machines"]
        if entry["hostname"] == hostname
    ]
    return machine


async def _audit(sessions) -> list[ControlPlaneAuditLogRow]:
    async with sessions() as database_session:
        return list(
            (
                await database_session.scalars(
                    select(ControlPlaneAuditLogRow)
                    .where(ControlPlaneAuditLogRow.action == "settings.network-settings.change")
                    .order_by(ControlPlaneAuditLogRow.occurred_at)
                )
            ).all()
        )


async def _add_machine(sessions, hostname: str, **columns) -> uuid.UUID:
    node_id = uuid.uuid4()
    async with sessions() as database_session:
        row = this_machine_row(lan_address_detected="192.0.2.10", hostname=hostname)
        row.control_plane_node_id = node_id
        row.config_file_reported_at = _now()
        row.config_file_lines = []
        for name, value in columns.items():
            setattr(row, name, value)
        database_session.add(row)
        await database_session.commit()
    return node_id


async def _runs(sessions, node_id: uuid.UUID, for_seconds: int = 60) -> None:
    """The control plane runs on that machine, or ran until ``-for_seconds`` ago."""
    async with sessions() as database_session:
        database_session.add(
            ControlPlaneBackendInstanceRow(
                cp_backend_instance_id=uuid.uuid4(),
                control_plane_node_id=node_id,
                process_started_at=_now() - timedelta(hours=1),
                lease_renewed_at=_now(),
                lease_expires_at=_now() + timedelta(seconds=for_seconds),
            )
        )
        await database_session.commit()


async def _set(sessions, node_id: uuid.UUID, **columns) -> None:
    async with sessions() as database_session:
        row = await database_session.get(ControlPlaneNodeRow, node_id)
        for name, value in columns.items():
            setattr(row, name, value)
        await database_session.commit()


@pytest.mark.asyncio
async def test_a_change_reaches_the_machine_and_its_end_is_recorded(
    api, sessions, follower, ctl
) -> None:
    await follower.follow_once(_now())

    answer = await _change(api, settings={"api_https_port": 8443, "api_address": None})

    assert answer.status_code == 200, answer.text
    [requested] = answer.json()["control_plane_machines"]
    assert requested["hostname"] == THIS_MACHINE
    assert requested["change"]["state"] == "requested"
    assert requested["change"]["settings"] == ["API_ADDRESS=", "API_HTTPS_PORT=8443"]

    assert await follower.follow_once(_now()) is True
    request = ctl.request()
    assert request is not None
    assert request["change_id"] == requested["change"]["change_id"]
    assert request["settings"] == {"API_ADDRESS": "", "API_HTTPS_PORT": "8443"}
    assert datetime.fromisoformat(request["take_before"]) > _now()

    ctl.end("applying", "")
    assert await follower.follow_once(_now()) is True
    assert (await _machine(api))["last_change"]["state"] == "applying"

    ctl.report(
        json.loads((ctl.answers / "answer.json").read_text())["change"]
        | {"state": "applied", "message": "The API moved.", "ended_at": _now().isoformat()},
        settings={"API_HTTPS_PORT": "8443"},
    )
    assert await follower.follow_once(_now()) is False
    machine = await _machine(api)
    assert machine["last_change"]["state"] == "applied"
    assert machine["last_change"]["message"] == "The API moved."
    assert machine["last_change"]["error_report_id"] is None
    assert machine["last_change"]["ended_at"] is not None
    assert machine["in_config_file"]["api_https_port"] == 8443

    # Asked for by a person, ended by the control plane: one record each, however often
    # the answer is read again.
    await follower.follow_once(_now())
    asked, ended = await _audit(sessions)
    assert (asked.client_ip, ended.client_ip) == ("127.0.0.1", None)
    assert (asked.actor_username, asked.outcome) == ("admin", "succeeded")
    assert asked.parameters["settings"] == {"API_ADDRESS": "", "API_HTTPS_PORT": "8443"}
    assert (ended.actor_username, ended.outcome) == (None, "succeeded")
    assert ended.parameters["change_id"] == asked.parameters["change_id"]


@pytest.mark.asyncio
@pytest.mark.parametrize(
    ("state", "outcome"), [("refused", "refused"), ("taken-back", "failed")]
)
async def test_a_change_that_did_not_work_keeps_its_reason_and_has_an_error_report(
    api, sessions, follower, ctl, state: str, outcome: str
) -> None:
    await follower.follow_once(_now())
    await _change(api, settings={"admin_https_port": 9443})
    await follower.follow_once(_now())

    ctl.end(state, "The settings were not changed.\nCause:   port 9443 is used by nginx", "r-1")
    assert await follower.follow_once(_now()) is False

    last_change = (await _machine(api))["last_change"]
    assert last_change["state"] == state
    assert "port 9443 is used by nginx" in last_change["message"]
    assert last_change["error_report_id"]
    ended = (await _audit(sessions))[-1]
    assert (ended.outcome, ended.error_report_id) == (outcome, last_change["error_report_id"])
    assert "port 9443" in ended.outcome_reason


@pytest.mark.asyncio
async def test_an_applied_change_with_a_problem_on_the_machine_has_an_error_report(
    api, follower, ctl
) -> None:
    await follower.follow_once(_now())
    await _change(api, settings={"api_https_port": 8443})
    await follower.follow_once(_now())

    ctl.end("applied", "The control plane runs with the settings.\nThe firewall is closed", "r-1")
    await follower.follow_once(_now())

    last_change = (await _machine(api))["last_change"]
    assert last_change["state"] == "applied"
    assert last_change["error_report_id"]


@pytest.mark.asyncio
async def test_a_change_the_machine_does_not_take_is_withdrawn_and_said(
    api, follower, ctl
) -> None:
    await follower.follow_once(_now())
    await _change(api, settings={"api_https_port": 8443})
    await follower.follow_once(_now())

    # onprem-ai-ctl may still take it until take_before, on its own clock.
    assert await follower.follow_once(_now() + timedelta(seconds=25)) is True
    assert ctl.request() is not None

    assert await follower.follow_once(_now() + timedelta(seconds=35)) is False
    assert ctl.request() is None
    last_change = (await _machine(api))["last_change"]
    assert last_change["state"] == "not-taken"
    assert "Nothing was restarted" in last_change["message"]
    assert "sudo onprem-ai-ctl status" in last_change["message"]


@pytest.mark.asyncio
async def test_a_machine_that_was_off_does_not_make_the_change_later(api, follower, ctl) -> None:
    await follower.follow_once(_now())
    await _change(api, settings={"api_https_port": 8443})

    assert await follower.follow_once(_now() + timedelta(minutes=6)) is False

    assert ctl.request() is None
    last_change = (await _machine(api))["last_change"]
    assert last_change["state"] == "not-taken"
    assert "did not run when the change was asked for" in last_change["message"]


@pytest.mark.asyncio
async def test_several_machines_change_one_after_the_other(api, sessions, follower, ctl) -> None:
    first = await _add_machine(sessions, "cp-a")
    await follower.follow_once(_now())

    answer = await _change(
        api, [settings.control_plane_node_id, first], settings={"api_https_port": 8443}
    )
    assert [m["hostname"] for m in answer.json()["control_plane_machines"]] == ["cp-a", "cp-b"]

    await follower.follow_once(_now())
    assert ctl.request() is None

    # The five minutes count from the end of the machine before.
    ended = _now() + timedelta(minutes=8)
    await _set(
        sessions, first, settings_change_state="applied", settings_change_ended_at=ended
    )
    await follower.follow_once(ended + timedelta(seconds=1))
    assert ctl.request() is not None


@pytest.mark.asyncio
async def test_an_address_for_inference_nodes_belongs_to_one_machine(
    api, sessions, follower, ctl
) -> None:
    both = [settings.control_plane_node_id, await _add_machine(sessions, "cp-a")]
    await follower.follow_once(_now())

    refused = await _change(api, both, settings={"node_connect_address": "192.0.2.30"})
    assert refused.status_code == 409
    assert "one machine" in refused.json()["detail"]

    # The default is every machine's own LAN address.
    assert (await _change(api, both, settings={"node_connect_address": None})).status_code == 200


@pytest.mark.asyncio
async def test_a_change_gives_no_two_machines_the_same_address_and_port(
    api, sessions, follower, ctl
) -> None:
    """Inference nodes refuse to be told an address twice."""
    second = await _add_machine(
        sessions, "cp-a", control_plane_address_mode="manual", control_plane_address="192.0.2.30",
        api_https_port=443, node_connect_https_port=443,
    )
    await follower.follow_once(_now())
    await _runs(sessions, second)

    refused = await _change(api, settings={"node_connect_address": "192.0.2.30"})
    assert refused.status_code == 409
    detail = refused.json()["detail"]
    assert "cp-a" in detail and "192.0.2.30, port 443" in detail and "Nothing was changed" in detail
    assert ctl.request() is None

    # One address with a port for each machine, as behind a port forward.
    apart = {"node_connect_address": "192.0.2.30", "node_connect_https_port": 8444}
    assert (await _change(api, settings=apart)).status_code == 200

    # Two machines that share one already can still change something else.
    await _set(sessions, second, lan_address_detected=None, config_file_lines=["NODE_CONNECT_ADDRESS=192.0.2.31"],
               control_plane_address="192.0.2.31")
    third = await _add_machine(
        sessions, "cp-b", control_plane_address_mode="manual", control_plane_address="192.0.2.31",
        api_https_port=443, node_connect_https_port=443,
        config_file_lines=["NODE_CONNECT_ADDRESS=192.0.2.31"],
    )
    await _runs(sessions, third)
    assert (await _change(api, [second, third], settings={"api_https_port": 9443})).status_code == 200


@pytest.mark.asyncio
async def test_a_machine_that_was_replaced_holds_no_address(api, sessions, follower, ctl) -> None:
    replaced = await _add_machine(
        sessions, "cp-a", control_plane_address_mode="manual", control_plane_address="192.0.2.30",
        api_https_port=443, node_connect_https_port=443,
    )
    await _runs(sessions, replaced, for_seconds=-60)
    await follower.follow_once(_now())

    assert (await _change(api, settings={"node_connect_address": "192.0.2.30"})).status_code == 200


@pytest.mark.asyncio
async def test_an_address_that_another_change_is_giving_out_is_taken(
    api, sessions, follower, ctl
) -> None:
    other = await _add_machine(
        sessions, "cp-a", lan_address_detected="192.0.2.31", api_https_port=443,
        node_connect_https_port=443, settings_change_state="requested",
        settings_change_requested_at=_now(),
        settings_change_lines=["NODE_CONNECT_ADDRESS=192.0.2.30"],
    )
    await _runs(sessions, other)
    await follower.follow_once(_now())

    refused = await _change(api, settings={"node_connect_address": "192.0.2.30"})

    assert refused.status_code == 409 and "cp-a" in refused.json()["detail"]


@pytest.mark.asyncio
async def test_an_edit_that_a_change_applies_too_is_checked(api, sessions, follower, ctl) -> None:
    other = await _add_machine(
        sessions, "cp-a", control_plane_address_mode="manual", control_plane_address="192.0.2.30",
        api_https_port=443, node_connect_https_port=443,
    )
    await _runs(sessions, other)
    await follower.follow_once(_now())
    await _set(
        sessions, settings.control_plane_node_id,
        config_file_lines=["NODE_CONNECT_ADDRESS=192.0.2.30"],
        config_file_edits_not_applied=["NODE_CONNECT_ADDRESS"],
    )

    refused = await _change(
        api, settings={"api_address": "ai.example.test"}, also_apply_edits=["NODE_CONNECT_ADDRESS"]
    )

    assert refused.status_code == 409 and "cp-a" in refused.json()["detail"]


@pytest.mark.asyncio
async def test_the_first_machine_it_does_not_work_on_ends_the_change_for_the_rest(
    api, sessions, follower, ctl
) -> None:
    first = await _add_machine(sessions, "cp-a")
    await follower.follow_once(_now())
    await _change(api, [settings.control_plane_node_id, first], settings={"api_https_port": 8443})
    await _set(
        sessions, first, settings_change_state="taken-back", settings_change_ended_at=_now()
    )

    assert await follower.follow_once(_now()) is False

    assert ctl.request() is None
    last_change = (await _machine(api))["last_change"]
    assert last_change["state"] == "refused"
    assert "cp-a" in last_change["message"]


@pytest.mark.asyncio
async def test_a_change_of_another_machine_is_left_to_that_machine(
    api, sessions, follower, ctl
) -> None:
    other = await _add_machine(sessions, "cp-a")
    await follower.follow_once(_now())

    answer = await _change(api, [other], settings={"api_https_port": 8443})

    assert answer.status_code == 200, answer.text
    assert await follower.follow_once(_now()) is False
    assert ctl.request() is None
    assert (await _machine(api, "cp-a"))["last_change"]["state"] == "requested"
    assert (await _machine(api))["last_change"] is None


@pytest.mark.asyncio
async def test_edits_on_the_machine_are_shown_and_a_change_asks_first(
    api, follower, ctl
) -> None:
    ctl.report(settings={"API_HTTPS_PORT": "9443"}, edits_not_applied=["API_HTTPS_PORT", "LOGIN_METHODS"])
    await follower.follow_once(_now())
    machine = await _machine(api)
    assert machine["edits_not_applied"] == ["API_HTTPS_PORT", "LOGIN_METHODS"]
    assert machine["in_config_file"]["api_https_port"] == 9443
    assert machine["in_effect"]["api_https_port"] == settings.api_https_port

    refused = await _change(
        api, settings={"api_address": "ai.example.com"}, also_apply_edits=["API_HTTPS_PORT"]
    )
    assert refused.status_code == 409
    assert "LOGIN_METHODS" in refused.json()["detail"]
    assert "API_HTTPS_PORT" not in refused.json()["detail"]
    assert "Nothing was changed" in refused.json()["detail"]
    assert (await _machine(api))["last_change"] is None

    agreed = await _change(
        api,
        settings={"api_address": "ai.example.com"},
        also_apply_edits=["API_HTTPS_PORT", "LOGIN_METHODS"],
    )
    assert agreed.status_code == 200, agreed.text
    await follower.follow_once(_now())
    request = ctl.request()
    assert request is not None
    assert request["also_apply_edits"] == ["API_HTTPS_PORT", "LOGIN_METHODS"]


async def _no_config_file(ctl: OnpremAiCtl) -> None:
    ctl.report(config_file_exists=False, settings={})


async def _a_mistake(ctl: OnpremAiCtl) -> None:
    ctl.report(mistakes=["line 3: API_HTTPS_PORT=x is not a port"])


async def _stopped(ctl: OnpremAiCtl) -> None:
    ctl.report(reported_at=(_now() - timedelta(minutes=10)).isoformat())


async def _never_reported(ctl: OnpremAiCtl) -> None:
    (ctl.answers / "answer.json").unlink()


@pytest.mark.asyncio
@pytest.mark.parametrize(
    ("happens", "reason"),
    [
        (_no_config_file, "has no config file"),
        (_a_mistake, "line 3: API_HTTPS_PORT=x is not a port"),
        (_stopped, "sudo onprem-ai-ctl status"),
        (_never_reported, "has not reported yet"),
    ],
)
async def test_a_machine_that_cannot_make_a_change_says_why(
    api, follower, ctl, happens: Callable[[OnpremAiCtl], Awaitable[None]], reason: str
) -> None:
    await happens(ctl)
    await follower.follow_once(_now())

    assert reason in (await _machine(api))["changes_unavailable_reason"]
    refused = await _change(api, settings={"api_https_port": 8443})
    assert refused.status_code == 409
    assert reason in refused.json()["detail"]


@pytest.mark.asyncio
async def test_a_mistake_that_quotes_a_password_is_shown_without_it(api, follower, ctl) -> None:
    ctl.report(mistakes=["line 7: HTTPS_PROXY=http://proxy:___probe___-word@192.0.2.9 has no port"])
    await follower.follow_once(_now())

    reason = (await _machine(api))["changes_unavailable_reason"]
    assert "line 7: HTTPS_PROXY" in reason
    assert "___probe___-word" not in reason


@pytest.mark.asyncio
async def test_a_second_change_waits_for_the_first(api, follower, ctl) -> None:
    await follower.follow_once(_now())
    assert (await _change(api, settings={"api_https_port": 8443})).status_code == 200

    second = await _change(api, settings={"api_https_port": 9443})

    assert second.status_code == 409
    assert "in progress" in second.json()["detail"]


@pytest.mark.asyncio
async def test_what_cannot_be_a_change_is_refused_before_the_machine_is_asked(
    api, follower, ctl
) -> None:
    await follower.follow_once(_now())

    assert (await _change(api, settings={})).status_code == 422
    assert (await _change(api, settings={"api_address": "https://a.example.com"})).status_code == 422
    assert (await _change(api, settings={"api_https_port": 0})).status_code == 422
    assert (await _change(api, settings={"api_tls_mode": "off"})).status_code == 422
    unknown = await _change(api, [uuid.uuid4()], settings={"api_https_port": 8443})
    assert unknown.status_code == 404
    port_alone = await _change(api, settings={"api_http_port": 8080})
    assert port_alone.status_code == 409
    assert "api_tls_mode" in port_alone.json()["detail"]
    both = await _change(api, settings={"api_http_port": 8080, "api_tls_mode": "allow-http"})
    assert both.status_code == 200, both.text


@pytest.mark.asyncio
async def test_a_new_web_ui_port_answers_where_to_go_on(
    api, sessions, follower, ctl, monkeypatch: pytest.MonkeyPatch
) -> None:
    monkeypatch.setattr(settings, "admin_https_port", 3443)
    await follower.follow_once(_now())

    answer = (await _change(api, settings={"admin_https_port": 9443})).json()

    assert answer["control_plane_url_after_change"] == "https://192.0.2.20:9443"
    assert any("port before closes" in note for note in answer["notes"])
    assert not any("identity provider" in note for note in answer["notes"])


@pytest.mark.asyncio
async def test_behind_a_port_forward_the_dialled_address_stays(
    api, follower, ctl, monkeypatch: pytest.MonkeyPatch
) -> None:
    monkeypatch.setattr(settings, "admin_https_port", 5443)
    await follower.follow_once(_now())

    answer = (await _change(api, settings={"admin_https_port": 9443})).json()

    assert answer["control_plane_url_after_change"] == "https://192.0.2.20:3443"


@pytest.mark.asyncio
async def test_the_port_before_closes_only_after_a_sign_in_on_the_new_one(
    api, follower, ctl, monkeypatch: pytest.MonkeyPatch
) -> None:
    monkeypatch.setattr(settings, "admin_https_port", 9443)
    await follower.follow_once(_now())
    await _change(api, settings={"admin_https_port": 9443})
    await follower.follow_once(_now())
    signed_in_browser.seen_at = _now()
    ctl.end("applied", "The web UI moved.", previous_admin_https_port=3443)

    # Seen before the change ended: that was the port before.
    await follower.follow_once(_now())
    assert ctl.web_ui_reached() is None
    assert (await _machine(api))["previous_admin_https_port"] == 3443

    signed_in_browser.seen_at = _now()
    await follower.follow_once(_now())
    assert ctl.web_ui_reached() == {"admin_https_port": 9443}


def test_only_a_request_through_the_current_port_counts_as_reached() -> None:
    browser = SignedInBrowser()

    def request(port: str | None) -> Request:
        headers = [(b"x-edge-listener-port", port.encode())] if port is not None else []
        return Request({"type": "http", "headers": headers})

    browser.note(request(None))
    browser.note(request("3444"))
    assert browser.seen_at is None
    browser.note(request("3443"))
    assert browser.seen_at is not None


@pytest.mark.asyncio
async def test_the_answer_waits_until_the_machine_began(api, sessions, follower, ctl) -> None:
    await follower.follow_once(_now())
    change_id = uuid.UUID(
        (await _change(api, settings={"api_https_port": 8443})).json()["control_plane_machines"][
            0
        ]["change"]["change_id"]
    )
    # Nothing began, and there is no time to wait.
    await wait_until_taken(sessions, change_id, 0)

    await follower.follow_once(_now())
    ctl.end("applying", "")
    await follower.follow_once(_now())
    # Would run into the test's own time limit if it waited for the end.
    await wait_until_taken(sessions, change_id, 3600)


@pytest.mark.asyncio
async def test_without_onprem_ai_ctl_there_is_nothing_to_change(
    api, sessions, follower, ctl, monkeypatch: pytest.MonkeyPatch
) -> None:
    """The development stack: no config file and nobody who could write it."""
    monkeypatch.delenv("SETTINGS_REQUEST_DIRECTORY")
    monkeypatch.delenv("SETTINGS_ANSWER_DIRECTORY")

    assert await follower.follow_once(_now()) is False

    assert "has not reported yet" in (await _machine(api))["changes_unavailable_reason"]
