"""Control plane API keys with no person signing in: the two paths a deployment
switches on itself.

- On the machine: ``onprem-ai-ctl api-key create --bypass-sign-in``, which runs
  ``python -m control_plane.recovery api-key create --bypass-sign-in``, mints a key for an
  account, prints it once, and records it as the control plane acting for the machine.
- As a secret: ``PROVISIONED_CONTROL_PLANE_API_KEY_DIGEST_FILE`` and its three
  companions give the deployment a key's digest, applied at every start, once.

Both keys are presented exactly as an agent presents one, through the real
authentication of ``test_control_plane_api_keys``'s harness, and the API rule stands
beside them: no route mints a key for a caller holding one.
"""

import asyncio
from pathlib import Path

import pytest
from fastapi import status
from fastapi.routing import APIRoute
from sqlalchemy import func, select

from control_plane.auth import hash_control_plane_api_key, roles_of_account
from control_plane.config import Settings
from control_plane.control_plane_api_keys import router as control_plane_api_keys_router
from control_plane.models import ControlPlaneApiKeyRow, ControlPlaneAuditLogRow, UserRow
from control_plane.permissions import PRIVILEGED_PERMISSIONS, Permission, Role
from control_plane.provisioned_control_plane_api_key import (
    ProvisionedControlPlaneApiKeyError,
    apply_provisioned_control_plane_api_key,
)
from control_plane.recovery import RecoveryRefused, _argument_parser, main, run
from tests.control_plane.test_control_plane_api_keys import (  # noqa: F401 -- the fixture
    ADMIN_USERNAME,
    _bearer,
    _create_control_plane_api_key,
    harness,
)

#: A key the provisioning system made, as it would: the scheme and random characters.
PROVISIONED_KEY = "onprem-cp-___probe___-provisioned-key-material-0123456789"
PROVISIONED_DIGEST = hash_control_plane_api_key(PROVISIONED_KEY)


async def _audit(sessions, action: str) -> list[ControlPlaneAuditLogRow]:
    async with sessions() as database_session:
        return list(
            (
                await database_session.scalars(
                    select(ControlPlaneAuditLogRow)
                    .where(ControlPlaneAuditLogRow.action == action)
                    .order_by(ControlPlaneAuditLogRow.occurred_at)
                )
            ).all()
        )


async def _machine_api_key(sessions, *arguments: str) -> str:
    return await run(
        _argument_parser().parse_args(["api-key", "create", "--bypass-sign-in", *arguments]),
        sessions,
    )


# On the machine


async def test_the_machine_command_mints_a_working_key_for_an_account_and_audits_it(
    harness,
) -> None:
    _browser, agent, sessions, _application = harness

    printed = await _machine_api_key(sessions, "--username", ADMIN_USERNAME, "--name", "provisioner")

    # The key alone: a script captures it with $(...).
    assert printed.startswith("onprem-cp-")
    assert "\n" not in printed and " " not in printed
    response = await agent.get("/probe/admin", headers=_bearer(printed))
    assert response.status_code == status.HTTP_200_OK, response.text
    assert response.json() == {"username": ADMIN_USERNAME}

    async with sessions() as database_session:
        row = await database_session.scalar(
            select(ControlPlaneApiKeyRow).where(ControlPlaneApiKeyRow.name == "provisioner")
        )
    assert row is not None
    # The same record the create route writes: digest, prefix, no copy, 30 days.
    assert row.key_digest == hash_control_plane_api_key(printed)
    assert row.key_prefix is not None and printed.startswith(row.key_prefix)
    assert row.encrypted_secret_value is None
    assert row.expires_at is not None

    created = await _audit(sessions, "control-plane-api-key.create")
    assert len(created) == 1
    record = created[0]
    # The control plane acting for the machine, never a person.
    assert record.actor_kind == "system"
    assert record.actor_user_id is None and record.actor_username is None
    assert record.trigger_kind == "internal"
    assert record.trigger == {"function": "control_plane.recovery api-key create --bypass-sign-in"}
    assert record.parameters is not None
    assert record.parameters["username"] == ADMIN_USERNAME
    assert record.parameters["name"] == "provisioner"
    assert record.parameters["created_administrator"] is False
    assert printed not in str(record.parameters)
    assert printed not in str(record.targets)


async def test_the_machine_command_creates_an_administrator_and_takes_a_lifetime(
    harness,
) -> None:
    _browser, agent, sessions, _application = harness

    printed = await _machine_api_key(
        sessions, "--create-administrator", "___probe___-automation", "--name", "agent",
        "--never-expires",
    )

    response = await agent.get("/probe/admin", headers=_bearer(printed))
    assert response.status_code == status.HTTP_200_OK, response.text
    assert response.json() == {"username": "___probe___-automation"}
    async with sessions() as database_session:
        user_row = await database_session.scalar(
            select(UserRow).where(UserRow.username == "___probe___-automation")
        )
        row = await database_session.scalar(
            select(ControlPlaneApiKeyRow).where(ControlPlaneApiKeyRow.name == "agent")
        )
    assert user_row is not None and user_row.password_hash is None
    async with sessions() as database_session:
        assert await roles_of_account(database_session, user_row.user_id) == {Role.ADMINISTRATOR}
    assert row is not None and row.expires_at is None
    record = (await _audit(sessions, "control-plane-api-key.create"))[-1]
    assert record.parameters is not None
    assert record.parameters["created_administrator"] is True
    assert record.parameters["lifetime_days"] is None


async def test_the_machine_command_names_a_privileged_scope_only_when_asked(harness) -> None:
    """The default scope leaves out the privileged permissions, changing model catalogs
    among them; --scope names them, the way the dev stack's catalog sync needs."""
    _browser, agent, sessions, _application = harness

    default = await _machine_api_key(sessions, "--username", ADMIN_USERNAME, "--name", "reader")
    pusher = await _machine_api_key(
        sessions, "--username", ADMIN_USERNAME, "--name", "catalog-pusher",
        "--scope", "all-of-account", "--scope", "model-catalog:write",
    )

    default_permissions = (await agent.get("/api/auth/me", headers=_bearer(default))).json()[
        "permissions"
    ]
    pusher_permissions = (await agent.get("/api/auth/me", headers=_bearer(pusher))).json()[
        "permissions"
    ]
    assert "model-catalog:read" in default_permissions
    assert "model-catalog:write" not in default_permissions
    assert "model-catalog:write" in pusher_permissions
    # Naming one privileged permission opens that one, not the others.
    assert "users:write" not in pusher_permissions
    async with sessions() as database_session:
        row = await database_session.scalar(
            select(ControlPlaneApiKeyRow).where(ControlPlaneApiKeyRow.name == "catalog-pusher")
        )
    assert row is not None
    assert sorted(row.scopes) == ["all-of-account", "model-catalog:write"]

    with pytest.raises(RecoveryRefused, match="name no permission: ___probe___:write"):
        await _machine_api_key(
            sessions, "--username", ADMIN_USERNAME, "--name", "x", "--scope", "___probe___:write"
        )


async def test_the_machine_command_refuses_with_the_next_step(harness) -> None:
    browser, _agent, sessions, _application = harness
    await _create_control_plane_api_key(browser, "taken")

    with pytest.raises(
        RecoveryRefused,
        match="No account is named '___probe___-nobody'.*show-sign-in.*"
        "api-key create --bypass-sign-in --create-administrator",
    ):
        await _machine_api_key(sessions, "--username", "___probe___-nobody", "--name", "x")
    with pytest.raises(
        RecoveryRefused, match="already exists.*api-key create --bypass-sign-in --username"
    ):
        await _machine_api_key(sessions, "--create-administrator", ADMIN_USERNAME, "--name", "x")
    with pytest.raises(RecoveryRefused, match="cannot name a control plane API key"):
        await _machine_api_key(sessions, "--username", ADMIN_USERNAME, "--name", "Bad Name")
    with pytest.raises(RecoveryRefused, match="already belongs to an active control plane API key of 'admin'"):
        await _machine_api_key(sessions, "--username", ADMIN_USERNAME, "--name", "taken")
    with pytest.raises(RecoveryRefused, match="out of range"):
        await _machine_api_key(
            sessions, "--username", ADMIN_USERNAME, "--name", "x", "--lifetime-days", "0"
        )
    # A refusal made nothing: one key, the browser's, and one audit record.
    async with sessions() as database_session:
        assert await database_session.scalar(
            select(func.count()).select_from(ControlPlaneApiKeyRow)
        ) == 1
    assert len(await _audit(sessions, "control-plane-api-key.create")) == 1


async def test_the_machine_command_revokes_a_key_by_name_or_id_and_creation_names_it(
    harness, capsys
) -> None:
    """Issue #44: what the machine makes, the machine removes."""
    _browser, agent, sessions, _application = harness
    key = await _machine_api_key(sessions, "--username", ADMIN_USERNAME, "--name", "ci")
    captured = capsys.readouterr()
    assert "api-key revoke --username admin --name ci" in captured.err
    assert captured.out == ""

    async def revoke(*arguments: str) -> str:
        return await run(_argument_parser().parse_args(["api-key", "revoke", *arguments]), sessions)

    assert "'ci' of 'admin' is revoked" in await revoke("--username", ADMIN_USERNAME, "--name", "ci")
    refused = await agent.get("/probe/admin", headers=_bearer(key))
    assert refused.status_code == status.HTTP_401_UNAUTHORIZED
    assert "already revoked" in await revoke("--username", ADMIN_USERNAME, "--name", "ci")

    other = await _machine_api_key(sessions, "--username", ADMIN_USERNAME, "--name", "other")
    own = (await agent.get("/api/v1/control-plane/api-keys/get-own", headers=_bearer(other))).json()
    assert "'other' of 'admin' is revoked" in await revoke("--id", own["control_plane_api_key_id"])

    records = await _audit(sessions, "control-plane-api-key.revoke")
    assert [record.trigger for record in records] == [
        {"function": "control_plane.recovery api-key revoke"}
    ] * 2

    for arguments in ((), ("--username", "x"), ("--username", "x", "--name", "y", "--id", "z")):
        with pytest.raises(RecoveryRefused, match="Name the key one way"):
            await revoke(*arguments)
    with pytest.raises(RecoveryRefused, match="No control plane API key has the name 'nothing'"):
        await revoke("--username", ADMIN_USERNAME, "--name", "nothing")
    with pytest.raises(RecoveryRefused, match="is not a control plane API key id"):
        await revoke("--id", "ci")


def test_the_machine_command_prints_a_refusal_on_standard_error_only(
    monkeypatch, capsys
) -> None:
    import control_plane.recovery as recovery_module

    async def refusing_run(_arguments, _sessions) -> str:
        raise RecoveryRefused("___probe___ reason and next step")

    monkeypatch.setattr(recovery_module, "run", refusing_run)
    assert main(["api-key", "create", "--bypass-sign-in", "--username", "x", "--name", "y"]) == 1
    captured = capsys.readouterr()
    assert captured.out == ""
    assert "Refused: ___probe___ reason and next step" in captured.err


def test_the_machine_command_needs_bypass_sign_in(capsys) -> None:
    """--bypass-sign-in is required: the words say that the key is made without signing
    in, so a command line without them is a usage error and makes nothing."""
    with pytest.raises(SystemExit) as exited:
        _argument_parser().parse_args(["api-key", "create", "--username", "x", "--name", "y"])
    assert exited.value.code == 2
    assert "--bypass-sign-in" in capsys.readouterr().err


@pytest.mark.parametrize(
    ("argv", "replacement"),
    [
        (["api-key", "--username", "x", "--name", "y"], "'api-key create --bypass-sign-in'"),
        (["status"], "'show-sign-in'"),
        (["sign-in-link", "--username", "x", "--base-url", "https://a"], "--admin-address HOST"),
        (
            ["sign-in-link", "--username", "x", "--control-plane-admin-address=10.0.4.10:3443"],
            "--admin-address HOST",
        ),
    ],
)
def test_a_former_command_line_is_refused_with_the_one_that_replaced_it(
    argv, replacement, capsys
) -> None:
    """No aliases: a renamed command or option is refused, never accepted as a second
    spelling, and the refusal names what replaced it."""
    assert main(argv) == 2
    captured = capsys.readouterr()
    assert captured.out == ""
    assert replacement in captured.err
    assert "Nothing was changed" in captured.err


def test_the_api_key_help_says_what_the_key_is_and_what_creating_an_administrator_means(
    capsys,
) -> None:
    with pytest.raises(SystemExit):
        _argument_parser().parse_args(["api-key", "create", "--help"])
    help_text = " ".join(capsys.readouterr().out.split())
    assert "ordinary control plane API key" in help_text
    assert "any machine that reaches the control plane's admin address" in help_text
    assert "A name an account already has is refused: use --username" in help_text
    assert "no password until one is set" in help_text


# As a secret


def _settings(tmp_path: Path, digest: str | None = PROVISIONED_DIGEST, **values: str) -> Settings:
    environment: dict[str, str] = {}
    if digest is not None:
        digest_file = tmp_path / "control_plane_api_key_digest"
        digest_file.write_text(digest + "\n", encoding="utf-8")
        environment["PROVISIONED_CONTROL_PLANE_API_KEY_DIGEST_FILE"] = str(digest_file)
    environment.setdefault("PROVISIONED_CONTROL_PLANE_API_KEY_USERNAME", ADMIN_USERNAME)
    environment.setdefault("PROVISIONED_CONTROL_PLANE_API_KEY_NAME", "provisioner")
    environment.update(values)
    return Settings.model_validate(environment)


async def test_the_provided_key_is_applied_once_and_works(harness, tmp_path) -> None:
    _browser, agent, sessions, _application = harness
    deployment = _settings(tmp_path)

    first = await apply_provisioned_control_plane_api_key(deployment, sessions)
    again = await apply_provisioned_control_plane_api_key(deployment, sessions)

    assert first is not None and first.created is True
    assert again is not None and again.created is False
    assert again.control_plane_api_key_id == first.control_plane_api_key_id
    response = await agent.get("/probe/admin", headers=_bearer(PROVISIONED_KEY))
    assert response.status_code == status.HTTP_200_OK, response.text
    assert response.json() == {"username": ADMIN_USERNAME}

    async with sessions() as database_session:
        rows = (await database_session.scalars(select(ControlPlaneApiKeyRow))).all()
    assert len(rows) == 1
    row = rows[0]
    # The digest and nothing else derived from the key: no prefix, no copy.
    assert row.key_digest == PROVISIONED_DIGEST
    assert row.key_prefix is None
    assert row.encrypted_secret_value is None
    assert row.expires_at is None

    created = await _audit(sessions, "control-plane-api-key.create")
    assert len(created) == 1
    assert created[0].actor_kind == "system"
    assert created[0].actor_user_id is None
    assert created[0].trigger == {"function": "control_plane.provisioned_control_plane_api_key"}
    assert PROVISIONED_KEY not in str(created[0].parameters)


async def test_the_list_shows_the_provided_key_without_a_prefix(harness, tmp_path) -> None:
    browser, _agent, sessions, _application = harness
    await apply_provisioned_control_plane_api_key(_settings(tmp_path), sessions)

    listed = await browser.get("/api/v1/control-plane/api-keys/list")

    assert listed.status_code == status.HTTP_200_OK, listed.text
    (view,) = listed.json()["control_plane_api_keys"]
    assert view["name"] == "provisioner"
    assert view["key_prefix"] is None
    assert view["expires_at"] is None


async def test_instances_starting_together_create_one_row(harness, tmp_path) -> None:
    _browser, _agent, sessions, _application = harness
    deployment = _settings(tmp_path)

    outcomes = await asyncio.gather(
        *(apply_provisioned_control_plane_api_key(deployment, sessions) for _ in range(4))
    )

    assert all(outcome is not None for outcome in outcomes)
    assert len({outcome.control_plane_api_key_id for outcome in outcomes if outcome}) == 1
    assert sum(1 for outcome in outcomes if outcome and outcome.created) == 1
    assert len(await _audit(sessions, "control-plane-api-key.create")) == 1


async def test_the_provided_key_creates_its_administrator_when_asked(harness, tmp_path) -> None:
    _browser, agent, sessions, _application = harness
    deployment = _settings(
        tmp_path,
        PROVISIONED_CONTROL_PLANE_API_KEY_USERNAME="___probe___-provisioner",
        PROVISIONED_CONTROL_PLANE_API_KEY_CREATE_ADMINISTRATOR="true",
    )

    outcome = await apply_provisioned_control_plane_api_key(deployment, sessions)

    assert outcome is not None and outcome.created_administrator is True
    response = await agent.get("/probe/admin", headers=_bearer(PROVISIONED_KEY))
    assert response.status_code == status.HTTP_200_OK, response.text
    assert response.json() == {"username": "___probe___-provisioner"}
    record = (await _audit(sessions, "control-plane-api-key.create"))[-1]
    assert record.parameters is not None
    assert record.parameters["created_administrator"] is True


async def test_nothing_is_applied_when_the_deployment_provides_no_key(harness, tmp_path) -> None:
    _browser, _agent, sessions, _application = harness

    outcome = await apply_provisioned_control_plane_api_key(Settings.model_validate({}), sessions)
    blank = await apply_provisioned_control_plane_api_key(
        Settings.model_validate({"PROVISIONED_CONTROL_PLANE_API_KEY_DIGEST_FILE": ""}), sessions
    )

    assert outcome is None and blank is None
    async with sessions() as database_session:
        assert await database_session.scalar(
            select(func.count()).select_from(ControlPlaneApiKeyRow)
        ) == 0
    assert await _audit(sessions, "control-plane-api-key.create") == []


@pytest.mark.parametrize(
    ("digest", "values", "reason"),
    [
        # The key itself, by mistake: refused, and never echoed.
        (PROVISIONED_KEY, {}, "does not hold a control plane API key's digest"),
        (PROVISIONED_DIGEST.upper(), {}, "64 lowercase hexadecimal characters"),
        # The file the installer creates empty, named before it was written.
        ("", {}, "is empty"),
        (PROVISIONED_DIGEST, {"PROVISIONED_CONTROL_PLANE_API_KEY_NAME": "Bad Name"}, "cannot name a control plane API key"),
        (PROVISIONED_DIGEST, {"PROVISIONED_CONTROL_PLANE_API_KEY_USERNAME": "___probe___-nobody"}, "no account is named '___probe___-nobody'"),
        (None, {}, "PROVISIONED_CONTROL_PLANE_API_KEY_DIGEST_FILE is not"),
    ],
)
async def test_settings_that_cannot_be_applied_stop_the_start_with_the_next_step(
    harness, tmp_path, digest, values, reason
) -> None:
    _browser, _agent, sessions, _application = harness

    with pytest.raises(ProvisionedControlPlaneApiKeyError) as raised:
        await apply_provisioned_control_plane_api_key(_settings(tmp_path, digest, **values), sessions)

    message = str(raised.value)
    assert reason in message
    assert PROVISIONED_KEY not in message
    assert PROVISIONED_DIGEST not in message
    assert PROVISIONED_DIGEST.upper() not in message
    async with sessions() as database_session:
        assert await database_session.scalar(
            select(func.count()).select_from(ControlPlaneApiKeyRow)
        ) == 0


async def test_an_unreadable_digest_file_names_the_path_and_the_reason(harness, tmp_path) -> None:
    _browser, _agent, sessions, _application = harness
    missing = tmp_path / "___probe___-missing"

    with pytest.raises(ProvisionedControlPlaneApiKeyError) as raised:
        await apply_provisioned_control_plane_api_key(
            _settings(
                tmp_path, None, PROVISIONED_CONTROL_PLANE_API_KEY_DIGEST_FILE=str(missing)
            ),
            sessions,
        )

    assert str(missing) in str(raised.value)
    assert "FileNotFoundError" in str(raised.value)


async def test_a_new_digest_under_a_name_in_use_is_refused_and_the_old_key_kept(
    harness, tmp_path
) -> None:
    _browser, agent, sessions, _application = harness
    await apply_provisioned_control_plane_api_key(_settings(tmp_path), sessions)
    rotated_key = "onprem-cp-___probe___-rotated-key-material-9876543210"

    with pytest.raises(ProvisionedControlPlaneApiKeyError, match="Give the new key a new name"):
        await apply_provisioned_control_plane_api_key(
            _settings(tmp_path, hash_control_plane_api_key(rotated_key)), sessions
        )
    # Under a new name the new key is applied; the old one keeps working until revoked.
    renamed = await apply_provisioned_control_plane_api_key(
        _settings(
            tmp_path,
            hash_control_plane_api_key(rotated_key),
            PROVISIONED_CONTROL_PLANE_API_KEY_NAME="provisioner-2",
        ),
        sessions,
    )
    assert renamed is not None and renamed.created is True
    for key in (PROVISIONED_KEY, rotated_key):
        assert (await agent.get("/probe/user", headers=_bearer(key))).status_code == 200


async def test_a_removed_setting_keeps_the_row_and_a_revoked_key_stays_revoked(
    harness, tmp_path
) -> None:
    browser, agent, sessions, _application = harness
    outcome = await apply_provisioned_control_plane_api_key(_settings(tmp_path), sessions)
    assert outcome is not None

    # The setting removed: the key keeps working.
    assert await apply_provisioned_control_plane_api_key(Settings.model_validate({}), sessions) is None
    assert (await agent.get("/probe/user", headers=_bearer(PROVISIONED_KEY))).status_code == 200

    revoked = await browser.post(
        "/api/v1/control-plane/api-keys/revoke",
        json={"control_plane_api_key_id": str(outcome.control_plane_api_key_id)},
    )
    assert revoked.status_code == status.HTTP_200_OK, revoked.text
    again = await apply_provisioned_control_plane_api_key(_settings(tmp_path), sessions)

    assert again is not None and again.created is False and again.revoked is True
    refused = await agent.get("/probe/user", headers=_bearer(PROVISIONED_KEY))
    assert refused.status_code == status.HTTP_401_UNAUTHORIZED


async def test_a_digest_already_used_by_another_key_is_refused(harness, tmp_path) -> None:
    browser, _agent, sessions, _application = harness
    created = await _create_control_plane_api_key(browser, "from-the-browser")

    with pytest.raises(ProvisionedControlPlaneApiKeyError, match="already the key 'from-the-browser'"):
        await apply_provisioned_control_plane_api_key(
            _settings(tmp_path, hash_control_plane_api_key(created["key"])), sessions
        )


async def test_the_provided_key_takes_its_scopes_from_the_deployment(harness, tmp_path) -> None:
    _browser, agent, sessions, _application = harness
    await apply_provisioned_control_plane_api_key(
        _settings(tmp_path, PROVISIONED_CONTROL_PLANE_API_KEY_SCOPES="metrics:read, alerts:read"),
        sessions,
    )
    async with sessions() as database_session:
        row = await database_session.scalar(select(ControlPlaneApiKeyRow))
    assert row is not None and row.scopes == ["metrics:read", "alerts:read"]
    # The administrator's provided key, scoped to reads, cannot change settings.
    refused = await agent.get("/probe/admin", headers=_bearer(PROVISIONED_KEY))
    assert refused.status_code == status.HTTP_403_FORBIDDEN


async def test_a_provided_key_without_scopes_set_may_do_everything_its_account_may(
    harness, tmp_path
) -> None:
    _browser, _agent, sessions, _application = harness
    await apply_provisioned_control_plane_api_key(_settings(tmp_path), sessions)
    async with sessions() as database_session:
        row = await database_session.scalar(select(ControlPlaneApiKeyRow))
    assert row is not None and row.scopes == ["all-of-account"]


async def test_changed_scopes_stop_the_start_instead_of_being_ignored(harness, tmp_path) -> None:
    _browser, _agent, sessions, _application = harness
    await apply_provisioned_control_plane_api_key(_settings(tmp_path), sessions)
    with pytest.raises(ProvisionedControlPlaneApiKeyError, match="never changed"):
        await apply_provisioned_control_plane_api_key(
            _settings(tmp_path, PROVISIONED_CONTROL_PLANE_API_KEY_SCOPES="metrics:read"),
            sessions,
        )


async def test_an_unknown_provided_scope_stops_the_start_naming_it(harness, tmp_path) -> None:
    _browser, _agent, sessions, _application = harness
    with pytest.raises(ProvisionedControlPlaneApiKeyError, match="metrics:raed"):
        await apply_provisioned_control_plane_api_key(
            _settings(tmp_path, PROVISIONED_CONTROL_PLANE_API_KEY_SCOPES="metrics:raed"),
            sessions,
        )


# A key reaches key management only when it is named on the key


def test_every_control_plane_api_key_command_needs_a_privileged_permission() -> None:
    """Every route that manages other control plane API keys needs control-plane-api-keys:write,
    a privileged permission: a key reaches it only when an administrator named it on the
    key, in the browser or in the deployment's configuration, never by all-of-account."""
    every_route = [route for route in control_plane_api_keys_router.routes if isinstance(route, APIRoute)]
    # The two a key uses on itself alone: reading what it may do, and giving up its access.
    on_itself = {"get-own", "revoke-own"}
    routes = [route for route in every_route if route.path.rsplit("/", 1)[-1] not in on_itself]
    assert len(every_route) == len(routes) + len(on_itself)
    assert {route.path.rsplit("/", 1)[-1] for route in routes} == {
        "list", "create", "revoke", "reveal-key", "get",
    }
    for route in routes:
        required = [
            dependency.call.required_permission  # type: ignore[attr-defined]
            for dependency in route.dependant.dependencies
            if hasattr(dependency.call, "required_permission")
        ]
        assert required == [Permission.CONTROL_PLANE_API_KEYS_WRITE], route.path
        assert Permission.CONTROL_PLANE_API_KEYS_WRITE in PRIVILEGED_PERMISSIONS


def test_the_provided_key_settings_are_off_by_default() -> None:
    defaults = Settings.model_validate({})

    assert defaults.provisioned_control_plane_api_key_digest_file is None
    assert defaults.provisioned_control_plane_api_key_username is None
    assert defaults.provisioned_control_plane_api_key_name is None
    assert defaults.provisioned_control_plane_api_key_create_administrator is False
    assert defaults.provisioned_control_plane_api_key_scopes is None

