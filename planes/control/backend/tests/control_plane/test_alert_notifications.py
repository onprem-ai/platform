"""Alert notifications: the configuration, templates and secrets that reach Alertmanager.

The properties these tests pin (docs/architecture/metrics-and-observability.md):

- A ``${NAME}`` reference is filled with its secret as one quoted YAML string, so no
  character in a secret changes the configuration's structure; ``$$`` writes ``$``.
- A reference with no secret, a templates key, a configuration that is not YAML, and a
  configuration amtool refuses are refused before anything is stored, naming the reason
  and never a secret value.
- Every update names the SHA-256 it started from (409 when stale) and has a dry run that
  stores nothing and writes no audit record.
- The secrets are ciphertext at rest; revealing and replacing them needs the privileged
  permission, and the audit log names the variables, never a value.
- No secret value reaches an answer, an audit record or an error report's captured body.
"""

import json
import stat
import uuid
from collections.abc import AsyncIterator
from datetime import UTC, datetime
from pathlib import Path

import pytest
import yaml
from fastapi import FastAPI, status
from httpx import ASGITransport, AsyncClient
from sqlalchemy import select

import control_plane.alert_notifications as alert_notifications
from control_plane.alert_notifications import (
    AlertNotificationsInputError,
    check_alertmanager_config_shape,
    fill_in_alertmanager_config,
    read_default_alertmanager_config,
    redact_secret_values,
    render_final_alertmanager_config,
    send_notifications_through_the_outbound_proxy,
    sha256_of_text,
)
from control_plane.auth import require_user
from control_plane.config import settings
from control_plane.database import get_session
from control_plane.error_reports.http import _body_as_captured
from control_plane.models import ControlPlaneAuditLogRow, ControlPlaneSecretRow
from control_plane.permissions import Role

from tests.control_plane.accounts import account, store_account
from tests.control_plane.sqlite_test_engine import create_sqlite_sessions

# Values no legitimate output ever contains: if one shows up, a secret leaked.
_WEBHOOK_URL = "https://___probe___.example.test/webhook/5f1c?sig=___probe___signature"
_SMTP_PASSWORD = "___probe___smtp-password-9a2e: # not a comment"

_DOTENV = f"TEAMS_WEBHOOK_URL={_WEBHOOK_URL}\nSMTP_PASSWORD='{_SMTP_PASSWORD}'\n"

_CONFIG = """route:
  receiver: teams
receivers:
  - name: blackhole
  - name: teams
    msteamsv2_configs:
      - webhook_url: ${TEAMS_WEBHOOK_URL}
"""

# A stand-in for amtool with its interface: ``check-config <file>``, "FAILED: <reason>"
# and exit 1 on a refusal. It refuses a file containing the marker below, and quotes
# the file's lines back, as amtool may quote a line of the configuration.
_REFUSE_MARKER = "___probe___refuse"
_FAKE_AMTOOL = f"""#!/bin/sh
if [ "$1" = "config" ] && [ "$3" = "test" ]; then
  # The receivers of the root route: enough to show the answer is read.
  grep -m1 '^  receiver:' "${{4#--config.file=}}" | sed 's/.*receiver: *//'
  exit 0
fi
[ "$1" = "check-config" ] || exit 2
if grep -q '{_REFUSE_MARKER}' "$2" "$(dirname "$2")/templates.tmpl" 2>/dev/null; then
  echo "Checking '$2'  FAILED: yaml: unmarshal errors: line 7: $(cat "$2" | tr '\\n' ' ')"
  exit 1
fi
echo "Checking '$2'  SUCCESS"
"""


# -- The fill-in --------------------------------------------------------------------


def test_a_reference_is_filled_as_one_quoted_yaml_string() -> None:
    secret = 'a"b\\c\nd: e # f'
    filled = fill_in_alertmanager_config("x: ${S}\ny: $$5\n", {"S": secret, "UNUSED": "1"})

    parsed = yaml.safe_load(filled.final_alertmanager_config)
    assert parsed == {"x": secret, "y": "$5"}
    assert filled.referenced_variable_names == ["S"]
    assert filled.unused_variable_names == ["UNUSED"]


def test_an_undefined_reference_is_refused_by_name_and_never_shows_a_value() -> None:
    with pytest.raises(AlertNotificationsInputError) as refusal:
        fill_in_alertmanager_config(_CONFIG + "x: ${OTHER}\n", {"SMTP_PASSWORD": _SMTP_PASSWORD})
    message = str(refusal.value)
    assert "${TEAMS_WEBHOOK_URL}" in message and "${OTHER}" in message
    assert "Edit secrets" in message
    assert _SMTP_PASSWORD not in message


def test_a_templates_key_and_a_non_mapping_are_refused() -> None:
    with pytest.raises(AlertNotificationsInputError, match="Edit templates"):
        check_alertmanager_config_shape("route: {receiver: a}\ntemplates: ['/x/*.tmpl']\n")
    with pytest.raises(AlertNotificationsInputError, match="YAML mapping"):
        check_alertmanager_config_shape("- a\n- b\n")
    with pytest.raises(AlertNotificationsInputError, match="not valid YAML"):
        check_alertmanager_config_shape("route: [\n")
    check_alertmanager_config_shape(_CONFIG)


def test_the_templates_line_is_appended_only_when_templates_are_stored() -> None:
    assert render_final_alertmanager_config("a: 1\n", None, "/t/templates.tmpl") == "a: 1\n"
    rendered = render_final_alertmanager_config("a: 1", "{{ define \"x\" }}{{ end }}", "/t/t.tmpl")

    assert yaml.safe_load(rendered) == {"a": 1, "templates": ["/t/t.tmpl"]}


_FROM_ENVIRONMENT = {"proxy_from_environment": True}


@pytest.mark.parametrize(
    ("alertmanager_config", "expected_global", "expected_receiver"),
    [
        # No global section: one is added.
        (
            "# an operator's comment\nroute: {receiver: team}\nreceivers:\n  - name: team\n    webhook_configs:\n      - url: https://a.test\n",
            {"http_config": _FROM_ENVIRONMENT},
            {"url": "https://a.test"},
        ),
        # A global section without http_config, and an empty one.
        (
            "global:\n  smtp_from: a@b.test\nroute: {receiver: team}\nreceivers:\n  - name: team\n    webhook_configs:\n      - url: https://a.test\n",
            {"http_config": _FROM_ENVIRONMENT, "smtp_from": "a@b.test"},
            {"url": "https://a.test"},
        ),
        (
            "global:\nroute: {receiver: team}\nreceivers:\n  - name: team\n    webhook_configs: [{url: https://a.test}]\n",
            {"http_config": _FROM_ENVIRONMENT},
            {"url": "https://a.test"},
        ),
        # Every http_config of the operator's own, in both YAML styles, also empty.
        (
            "global:\n  http_config:\n    follow_redirects: false\nroute: {receiver: team}\nreceivers:\n  - name: team\n    webhook_configs:\n"
            "      - url: https://a.test\n        http_config:\n          basic_auth:\n            username: u\n",
            {"http_config": {"proxy_from_environment": True, "follow_redirects": False}},
            {"url": "https://a.test", "http_config": {"proxy_from_environment": True, "basic_auth": {"username": "u"}}},
        ),
        (
            '{"global": {"http_config": {}}, "route": {"receiver": "team"}, "receivers": [{"name": "team", "webhook_configs": '
            '[{"http_config": {"follow_redirects": true}, "url": "https://a.test"}]}]}',
            {"http_config": _FROM_ENVIRONMENT},
            {"url": "https://a.test", "http_config": {"proxy_from_environment": True, "follow_redirects": True}},
        ),
        # A proxy the operator chose stays the only one, also when a YAML merge brings it.
        (
            "global:\n  http_config: {proxy_url: 'http://other.test:3128'}\nroute: {receiver: team}\nreceivers:\n  - name: team\n    webhook_configs:\n"
            "      - url: https://a.test\n        http_config: {no_proxy: a.test, proxy_url: 'http://other.test:3128'}\n",
            {"http_config": {"proxy_url": "http://other.test:3128"}},
            {"url": "https://a.test", "http_config": {"no_proxy": "a.test", "proxy_url": "http://other.test:3128"}},
        ),
        (
            "global:\n  http_config: &shared\n    proxy_url: http://other.test:3128\nroute: {receiver: team}\nreceivers:\n  - name: team\n    webhook_configs:\n"
            "      - url: https://a.test\n        http_config:\n          <<: *shared\n          follow_redirects: true\n",
            {"http_config": {"proxy_url": "http://other.test:3128"}},
            {"url": "https://a.test", "http_config": {"proxy_url": "http://other.test:3128", "follow_redirects": True}},
        ),
    ],
)
def test_notifications_go_through_the_outbound_proxy(
    alertmanager_config: str, expected_global: dict, expected_receiver: dict
) -> None:
    """Alertmanager reads HTTPS_PROXY only where its configuration says so."""
    changed = send_notifications_through_the_outbound_proxy(alertmanager_config)
    parsed = yaml.safe_load(changed)
    assert parsed["global"] == expected_global
    assert parsed["receivers"] == [{"name": "team", "webhook_configs": [expected_receiver]}]
    assert parsed["route"] == {"receiver": "team"}
    # The operator's text stays as written, comments included.
    for line in alertmanager_config.splitlines():
        if line.lstrip().startswith("#"):
            assert line in changed


def test_the_shipped_default_and_an_unreadable_configuration_stay_usable() -> None:
    default = yaml.safe_load(read_default_alertmanager_config())
    changed = yaml.safe_load(send_notifications_through_the_outbound_proxy(read_default_alertmanager_config()))
    assert changed.pop("global") == {"http_config": _FROM_ENVIRONMENT}
    assert changed == default
    for text in ("route: [", "- a list\n", ""):
        assert send_notifications_through_the_outbound_proxy(text) == text


def test_secret_values_are_redacted_longest_first() -> None:
    text = f"line: {_WEBHOOK_URL} and {_WEBHOOK_URL[:20]}"
    redacted = redact_secret_values(text, {"LONG": _WEBHOOK_URL, "SHORT": _WEBHOOK_URL[:20], "E": ""})
    assert _WEBHOOK_URL not in redacted
    assert "${LONG}" in redacted and "${SHORT}" in redacted


def test_the_default_sends_nothing() -> None:

    default = yaml.safe_load(read_default_alertmanager_config())
    assert default["route"]["receiver"] == "blackhole"
    assert [receiver["name"] for receiver in default["receivers"]] == ["blackhole"]


def test_an_error_report_never_captures_the_texts() -> None:
    body = json.dumps(
        {
            "alertmanager_dotenv": _DOTENV,
            "alertmanager_config": f"x: {_WEBHOOK_URL}",
            "expected_alertmanager_dotenv_sha256": "0" * 64,
        }
    )
    captured = _body_as_captured("/api/v1/alert-notifications/secrets/update", body)
    assert captured is not None
    assert _WEBHOOK_URL not in captured and _SMTP_PASSWORD not in captured
    assert "expected_alertmanager_dotenv_sha256" in captured


# -- The routes ---------------------------------------------------------------------


@pytest.fixture
async def notifications_api(
    tmp_path: Path, monkeypatch: pytest.MonkeyPatch
) -> AsyncIterator[tuple[AsyncClient, object, dict]]:
    database_engine, session_factory = await create_sqlite_sessions(tmp_path / "alerts.sqlite")
    administrator_id = uuid.uuid4()
    async with session_factory() as session:
        await store_account(
            session, "admin", Role.ADMINISTRATOR, user_id=administrator_id, created_at=datetime.now(UTC)
        )
        await session.commit()
    encryption_secret_path = tmp_path / "config-encryption-key"
    encryption_secret_path.write_text("test-only-encryption-secret", encoding="utf-8")
    monkeypatch.setattr(settings, "config_encryption_key_file", str(encryption_secret_path))
    fake_amtool = tmp_path / "amtool"
    fake_amtool.write_text(_FAKE_AMTOOL, encoding="utf-8")
    fake_amtool.chmod(fake_amtool.stat().st_mode | stat.S_IEXEC)
    monkeypatch.setattr(alert_notifications, "AMTOOL_PROGRAM", str(fake_amtool))

    application = FastAPI()
    from control_plane.alert_notifications_api import router

    application.include_router(router)
    caller = {"user": account("admin", Role.ADMINISTRATOR, user_id=administrator_id)}
    application.dependency_overrides[require_user] = lambda: caller["user"]

    async def override_session() -> AsyncIterator[object]:
        async with session_factory() as session:
            yield session

    application.dependency_overrides[get_session] = override_session
    async with AsyncClient(transport=ASGITransport(app=application), base_url="http://test") as client:
        yield client, session_factory, caller
    await database_engine.dispose()


async def _audit_rows(session_factory) -> list[ControlPlaneAuditLogRow]:
    async with session_factory() as session:
        return list(
            (
                await session.scalars(
                    select(ControlPlaneAuditLogRow).order_by(ControlPlaneAuditLogRow.occurred_at)
                )
            ).all()
        )


async def _store_secrets(client: AsyncClient, dotenv: str = _DOTENV) -> dict:
    revealed = (await client.post("/api/v1/alert-notifications/secrets/reveal", json={})).json()
    response = await client.post(
        "/api/v1/alert-notifications/secrets/update",
        json={
            "alertmanager_dotenv": dotenv,
            "expected_alertmanager_dotenv_sha256": revealed["alertmanager_dotenv_sha256"],
        },
    )
    assert response.status_code == status.HTTP_200_OK, response.text
    return response.json()


async def test_nothing_stored_answers_the_default_and_no_service(notifications_api) -> None:
    client, _, _ = notifications_api
    view = (await client.post("/api/v1/alert-notifications/config/get", json={})).json()
    assert view["alertmanager_config"] is None
    assert view["alertmanager_config_sha256"] is None
    assert view["default_alertmanager_config"] == read_default_alertmanager_config()
    assert view["applied"] is False
    assert view["notification_configured"] is False
    assert "no notification service" in view["not_applied_reason"]
    assert "${NAME}" in view["secrets_note"]


async def test_the_secrets_are_ciphertext_at_rest_and_the_audit_names_no_value(
    notifications_api,
) -> None:
    client, session_factory, _ = notifications_api
    answer = await _store_secrets(client)
    assert answer["defined_variable_names"] == ["TEAMS_WEBHOOK_URL", "SMTP_PASSWORD"]
    assert answer["alertmanager_dotenv_sha256"] == sha256_of_text(_DOTENV)
    assert _WEBHOOK_URL not in json.dumps(answer)
    async with session_factory() as session:
        row = await session.get(ControlPlaneSecretRow, "alertmanager_dotenv")
    assert row is not None and row.encrypted_value.startswith("v1:")
    assert _WEBHOOK_URL not in row.encrypted_value
    revealed = (await client.post("/api/v1/alert-notifications/secrets/reveal", json={})).json()
    assert revealed["alertmanager_dotenv"] == _DOTENV
    rows = await _audit_rows(session_factory)
    actions = [audit_row.action for audit_row in rows]
    assert actions == [
        "alert-notifications.secrets.reveal",
        "alert-notifications.secrets.update",
        "alert-notifications.secrets.reveal",
    ]
    everything_audited = json.dumps([audit_row.parameters for audit_row in rows])
    assert _WEBHOOK_URL not in everything_audited and _SMTP_PASSWORD not in everything_audited
    update_parameters = rows[1].parameters
    assert update_parameters["added_variable_names"] == ["TEAMS_WEBHOOK_URL", "SMTP_PASSWORD"]


async def test_a_configuration_is_checked_stored_and_audited(notifications_api) -> None:
    client, session_factory, _ = notifications_api
    await _store_secrets(client)
    response = await client.post(
        "/api/v1/alert-notifications/config/update",
        json={"alertmanager_config": _CONFIG, "expected_alertmanager_config_sha256": None},
    )
    assert response.status_code == status.HTTP_200_OK, response.text
    view = response.json()
    assert view["alertmanager_config"] == _CONFIG
    assert view["alertmanager_config_sha256"] == sha256_of_text(_CONFIG)
    assert view["referenced_variable_names"] == ["TEAMS_WEBHOOK_URL"]
    assert view["unused_variable_names"] == ["SMTP_PASSWORD"]
    assert view["notification_configured"] is True
    assert _WEBHOOK_URL not in response.text
    (config_audit,) = [
        row for row in await _audit_rows(session_factory)
        if row.action == "alert-notifications.config.update"
    ]
    assert config_audit.parameters["alertmanager_config_sha256"] == sha256_of_text(_CONFIG)


async def test_a_stale_sha256_is_refused_with_409(notifications_api) -> None:
    client, _, _ = notifications_api
    await _store_secrets(client)
    first = await client.post(
        "/api/v1/alert-notifications/config/update",
        json={"alertmanager_config": _CONFIG, "expected_alertmanager_config_sha256": None},
    )
    assert first.status_code == status.HTTP_200_OK, first.text
    stale = await client.post(
        "/api/v1/alert-notifications/config/update",
        json={"alertmanager_config": None, "expected_alertmanager_config_sha256": None},
    )
    assert stale.status_code == status.HTTP_409_CONFLICT
    assert "Reload the Notifications page" in stale.json()["detail"]


async def test_a_dry_run_stores_nothing_and_writes_no_audit_record(notifications_api) -> None:
    client, session_factory, _ = notifications_api
    await _store_secrets(client)
    before = len(await _audit_rows(session_factory))
    response = await client.post(
        "/api/v1/alert-notifications/config/update",
        json={
            "alertmanager_config": _CONFIG,
            "expected_alertmanager_config_sha256": None,
            "dry_run": True,
        },
    )
    assert response.status_code == status.HTTP_200_OK, response.text
    assert "dry run" in response.json()["not_applied_reason"]
    stored = (await client.post("/api/v1/alert-notifications/config/get", json={})).json()
    assert stored["alertmanager_config"] is None
    assert len(await _audit_rows(session_factory)) == before


async def test_an_amtool_refusal_names_its_reason_with_the_secrets_redacted(
    notifications_api,
) -> None:
    client, _, _ = notifications_api
    await _store_secrets(client)
    refused_config = _CONFIG + f"# {_REFUSE_MARKER}\n"
    response = await client.post(
        "/api/v1/alert-notifications/config/update",
        json={"alertmanager_config": refused_config, "expected_alertmanager_config_sha256": None},
    )
    assert response.status_code == status.HTTP_422_UNPROCESSABLE_CONTENT
    detail = response.json()["detail"]
    assert "Alertmanager would not load this configuration" in detail
    assert "unmarshal errors" in detail
    assert _WEBHOOK_URL not in detail
    assert "${TEAMS_WEBHOOK_URL}" in detail


async def test_removing_a_referenced_secret_is_refused(notifications_api) -> None:
    client, _, _ = notifications_api
    await _store_secrets(client)
    await client.post(
        "/api/v1/alert-notifications/config/update",
        json={"alertmanager_config": _CONFIG, "expected_alertmanager_config_sha256": None},
    )
    response = await client.post(
        "/api/v1/alert-notifications/secrets/update",
        json={
            "alertmanager_dotenv": "SMTP_PASSWORD=x\n",
            "expected_alertmanager_dotenv_sha256": sha256_of_text(_DOTENV),
        },
    )
    assert response.status_code == status.HTTP_422_UNPROCESSABLE_CONTENT
    assert "${TEAMS_WEBHOOK_URL}" in response.json()["detail"]


async def test_an_unreadable_secrets_line_is_refused_by_line_without_its_text(
    notifications_api,
) -> None:
    client, _, _ = notifications_api
    response = await client.post(
        "/api/v1/alert-notifications/secrets/update",
        json={
            "alertmanager_dotenv": f"A=1\nB='{_SMTP_PASSWORD}\n",
            "expected_alertmanager_dotenv_sha256": sha256_of_text(""),
        },
    )
    assert response.status_code == status.HTTP_422_UNPROCESSABLE_CONTENT
    detail = response.json()["detail"]
    assert "line 2" in detail
    assert _SMTP_PASSWORD not in detail


async def test_templates_are_checked_and_listed_by_name(notifications_api) -> None:
    client, _, _ = notifications_api
    templates = '{{ define "teams.title" }}[{{ .Status }}] {{ .CommonLabels.alertname }}{{ end }}\n'
    response = await client.post(
        "/api/v1/alert-notifications/templates/update",
        json={"alertmanager_templates": templates, "expected_alertmanager_templates_sha256": None},
    )
    assert response.status_code == status.HTTP_200_OK, response.text
    view = response.json()
    assert view["defined_template_names"] == ["teams.title"]
    assert view["alertmanager_templates_sha256"] == sha256_of_text(templates)
    refused = await client.post(
        "/api/v1/alert-notifications/templates/update",
        json={
            "alertmanager_templates": templates + _REFUSE_MARKER,
            "expected_alertmanager_templates_sha256": sha256_of_text(templates),
        },
    )
    assert refused.status_code == status.HTTP_422_UNPROCESSABLE_CONTENT


async def test_an_operator_reads_the_configuration_and_cannot_reveal_the_secrets(
    notifications_api,
) -> None:
    client, _, caller = notifications_api
    caller["user"] = account("operator", Role.OPERATOR)
    assert (
        await client.post("/api/v1/alert-notifications/config/get", json={})
    ).status_code == status.HTTP_200_OK
    for path, body in (
        ("/api/v1/alert-notifications/secrets/reveal", {}),
        (
            "/api/v1/alert-notifications/secrets/update",
            {"alertmanager_dotenv": "", "expected_alertmanager_dotenv_sha256": "0" * 64},
        ),
        (
            "/api/v1/alert-notifications/config/update",
            {"alertmanager_config": None, "expected_alertmanager_config_sha256": None},
        ),
    ):
        response = await client.post(path, json=body)
        assert response.status_code == status.HTTP_403_FORBIDDEN, path


async def test_a_key_with_all_of_account_cannot_reveal_the_secrets() -> None:
    from control_plane.permissions import (
        Permission,
        narrowed_by_key_scopes,
        permissions_of_roles,
    )

    held = permissions_of_roles({Role.ADMINISTRATOR})
    assert Permission.ALERT_NOTIFICATION_SECRETS_REVEAL not in narrowed_by_key_scopes(
        held, ["all-of-account"]
    )
    assert Permission.ALERT_NOTIFICATION_SECRETS_REVEAL in narrowed_by_key_scopes(
        held, ["all-of-account", "alert-notification-secrets:reveal"]
    )


# -- The real amtool ----------------------------------------------------------------
#
# The image carries the pinned release's amtool (Dockerfile). Where it is installed
# (AMTOOL_PROGRAM, or amtool on PATH), these pin the answer this module reads from it;
# where it is not, the fake above stands in and these are skipped.


def _real_amtool() -> str | None:
    import os
    import shutil

    configured = os.environ.get("AMTOOL_PROGRAM")
    return configured if configured and Path(configured).exists() else shutil.which("amtool")


_AMTOOL_ANSWERS = [
    pytest.param(
        "route:\n  receiver: teams\nreceivers:\n  - name: teams\n    msteamsv2_configs:\n"
        "      - webhook_url: ${URL}\n        title: '{{ template \"t.title\" . }}'\n",
        '{{ define "t.title" }}x{{ end }}',
        None,
        id="accepted",
    ),
    pytest.param(
        "route:\n  receiver: b\nreceivers:\n  - name: b\n",
        '{{ define "t.title" }}{{ .X }',
        'template: templates.tmpl:1: unexpected "}" in operand',
        id="template does not parse",
    ),
    pytest.param(
        "route:\n  receiver: teams\nreceivers:\n  - name: teams\n    msteamsv2_configs:\n"
        "      - webhook_url: ${URL}\n        bogus: 1\n",
        None,
        "yaml: unmarshal errors: line 7: field bogus not found in type msteamsv2.plain",
        id="unknown field",
    ),
    pytest.param(
        "route:\n  receiver: missing\nreceivers:\n  - name: teams\n    msteamsv2_configs:\n"
        "      - webhook_url: ${URL}\n",
        None,
        'undefined receiver "missing" used in route',
        id="undefined receiver",
    ),
]


async def test_the_real_amtool_accepts_the_delivered_configuration(monkeypatch: pytest.MonkeyPatch) -> None:
    program = _real_amtool()
    if program is None:
        pytest.skip("amtool is not installed here; the image carries it")
    monkeypatch.setattr(alert_notifications, "AMTOOL_PROGRAM", program)
    for config in (
        read_default_alertmanager_config(),
        "global:\n  http_config:\n    follow_redirects: false\nroute: {receiver: team}\nreceivers:\n"
        "  - name: team\n    webhook_configs:\n      - url: https://a.test\n        http_config: {}\n",
    ):
        delivered = send_notifications_through_the_outbound_proxy(config)
        assert "proxy_from_environment: true" in delivered
        assert await alert_notifications.check_with_amtool(delivered, None, {}) is None


@pytest.mark.parametrize(("config", "templates", "reason"), _AMTOOL_ANSWERS)
async def test_the_real_amtool_answers_as_read(
    config: str, templates: str | None, reason: str | None, monkeypatch: pytest.MonkeyPatch
) -> None:
    program = _real_amtool()
    if program is None:
        pytest.skip("amtool is not installed here; the image carries it")
    monkeypatch.setattr(alert_notifications, "AMTOOL_PROGRAM", program)
    secrets = {"URL": _WEBHOOK_URL}
    filled = fill_in_alertmanager_config(config, secrets)
    refusal = await alert_notifications.check_with_amtool(
        filled.final_alertmanager_config, templates, secrets
    )
    assert (refusal.reason if refusal else None) == reason


def test_the_image_checks_with_the_alertmanager_release_the_deployment_runs() -> None:
    """amtool in the backend images is the Alertmanager release the stacks run, so a
    configuration that passes the check is one that release loads: the release image
    builds it from that release's source, the development image copies it from the
    release's image."""
    import re

    repository_root = Path(__file__).resolve().parents[5]
    control = repository_root / "planes" / "control"
    deployed = re.search(
        r'image: "(prom/alertmanager:[^"]+)"', (control / "deploy" / "compose.template.yaml").read_text()
    )
    developed = re.search(r"image: (prom/alertmanager:\S+)", (control / "compose.yaml").read_text())
    assert deployed is not None and developed is not None
    deployed_version = deployed.group(1).split("@")[0].split(":v")[1]
    assert f"ARG ALERTMANAGER_VERSION={deployed_version}\n" in (control / "backend" / "Dockerfile").read_text()
    assert f"FROM {developed.group(1)} AS alertmanager" in (
        control / "backend" / "Dockerfile.dev"
    ).read_text()
    assert deployed.group(1).split("@")[0] == developed.group(1)



# -- Test notification and delivery -------------------------------------------------


class _FakeAlertmanager:
    """Alertmanager's HTTP API as the delivery uses it: reload, status, alerts."""

    def __init__(self, config_directory: Path) -> None:
        self.config_directory = config_directory
        self.loaded: str | None = None
        self.posted_alerts: list[list[dict]] = []
        self.reload_status = 200

    def handler(self, request):
        import httpx

        if request.url.path == "/-/reload":
            if self.reload_status != 200:
                return httpx.Response(self.reload_status, text="___probe___ reload refused")
            self.loaded = (self.config_directory / "alertmanager.yaml").read_text()
            return httpx.Response(200)
        if request.url.path == "/metrics":
            # As Alertmanager answers: the hash of the bytes it loaded, never the text.
            from control_plane.alertmanager_delivery import alertmanager_config_hash_of

            loaded_hash = alertmanager_config_hash_of(self.loaded) if self.loaded else 0.0
            return httpx.Response(
                200,
                text=(
                    f"alertmanager_config_hash {loaded_hash!r}\n"
                    f"alertmanager_config_last_reload_successful {1 if self.loaded else 0}\n"
                ),
            )
        if request.url.path == "/api/v2/alerts":
            self.posted_alerts.append(json.loads(request.content))
            return httpx.Response(200)
        return httpx.Response(404)


@pytest.fixture
async def delivering_api(notifications_api, tmp_path: Path, monkeypatch: pytest.MonkeyPatch):
    import httpx

    from control_plane import alertmanager_delivery as delivery_module

    client, session_factory, caller = notifications_api
    directory = tmp_path / "generated"
    directory.mkdir()
    monkeypatch.setattr(settings, "alertmanager_config_directory", str(directory))
    alertmanager = _FakeAlertmanager(directory)
    published: list[str] = []

    class _Bus:
        async def publish_alert_notifications_config_changed(self) -> None:
            published.append("config_changed")

    delivery = delivery_module.AlertmanagerDelivery(
        alertmanager_url="http://alertmanager:9093",
        client=httpx.AsyncClient(transport=httpx.MockTransport(alertmanager.handler)),
        control_plane_notification_bus=_Bus(),  # type: ignore[arg-type]
    )
    delivery_module.configure_alertmanager_delivery(delivery)
    yield client, session_factory, caller, alertmanager, directory, published
    delivery_module.configure_alertmanager_delivery(None)
    await delivery.aclose()


async def test_a_stored_change_is_written_0600_reloaded_announced_and_applied(
    delivering_api,
) -> None:
    client, _, _, alertmanager, directory, published = delivering_api
    await _store_secrets(client)
    response = await client.post(
        "/api/v1/alert-notifications/config/update",
        json={"alertmanager_config": _CONFIG, "expected_alertmanager_config_sha256": None},
    )
    view = response.json()
    assert view["applied"] is True, view
    written = directory / "alertmanager.yaml"
    assert stat.S_IMODE(written.stat().st_mode) == 0o600
    assert _WEBHOOK_URL in written.read_text()
    assert published == ["config_changed", "config_changed"]
    assert not list(directory.glob(".*.tmp"))
    state = (await client.post("/api/v1/alert-notifications/config/get", json={})).json()
    assert state["applied"] is True


async def test_templates_are_written_beside_the_configuration_and_listed(delivering_api) -> None:
    client, _, _, _, directory, _ = delivering_api
    templates = '{{ define "t" }}x{{ end }}'
    await client.post(
        "/api/v1/alert-notifications/templates/update",
        json={"alertmanager_templates": templates, "expected_alertmanager_templates_sha256": None},
    )
    assert (directory / "templates.tmpl").read_text() == templates
    assert "/etc/alertmanager/generated/templates.tmpl" in (directory / "alertmanager.yaml").read_text()
    await client.post(
        "/api/v1/alert-notifications/templates/update",
        json={
            "alertmanager_templates": None,
            "expected_alertmanager_templates_sha256": sha256_of_text(templates),
        },
    )
    assert not (directory / "templates.tmpl").exists()
    assert "templates" not in (directory / "alertmanager.yaml").read_text()


async def test_a_refused_reload_is_a_defect_with_an_error_report(
    delivering_api, monkeypatch: pytest.MonkeyPatch
) -> None:
    from control_plane import alertmanager_delivery as delivery_module

    client, _, _, alertmanager, _, _ = delivering_api
    reported: list[dict] = []

    async def record(**kwargs) -> str:
        reported.append(kwargs)
        return "___probe___error-report"

    monkeypatch.setattr(delivery_module, "record_error_report", record)
    alertmanager.reload_status = 500
    response = await client.post(
        "/api/v1/alert-notifications/config/update",
        json={"alertmanager_config": None, "expected_alertmanager_config_sha256": None},
    )
    view = response.json()
    assert view["applied"] is False
    assert view["error_report_id"] == "___probe___error-report"
    assert "defect" in view["not_applied_reason"]
    assert "___probe___error-report" in view["not_applied_reason"]
    (report,) = reported
    assert report["error"].code == "alertmanager-config-delivery-failed"
    assert "reload refused" in report["error"].message


async def test_a_test_notification_routes_sends_and_is_audited(delivering_api) -> None:
    client, session_factory, _, alertmanager, _, _ = delivering_api
    dry = await client.post(
        "/api/v1/alert-notifications/send-test-notification",
        json={"labels": {"severity": "critical"}, "dry_run": True},
    )
    assert dry.status_code == status.HTTP_200_OK, dry.text
    assert dry.json() == {
        "labels": {"severity": "critical", "alertname": "NotificationTest"},
        "routed_receiver_names": ["blackhole"],
        "resolves_at": None,
    }
    assert alertmanager.posted_alerts == []
    sent = await client.post("/api/v1/alert-notifications/send-test-notification", json={})
    assert sent.status_code == status.HTTP_200_OK, sent.text
    assert sent.json()["resolves_at"] is not None
    ((alert,),) = alertmanager.posted_alerts
    assert alert["labels"] == {"alertname": "NotificationTest", "severity": "warning"}
    assert "by admin" in alert["annotations"]["summary"]
    actions = [row.action for row in await _audit_rows(session_factory)]
    assert actions == ["alert-notifications.send-test-notification"]


async def test_a_test_notification_refuses_a_bad_label_name(delivering_api) -> None:
    client, _, _, _, _, _ = delivering_api
    response = await client.post(
        "/api/v1/alert-notifications/send-test-notification",
        json={"labels": {"not a name": "x"}},
    )
    assert response.status_code == status.HTTP_422_UNPROCESSABLE_CONTENT
    assert "'not a name'" in response.json()["detail"]


async def test_an_instance_without_the_directory_writes_nothing_and_says_it_is_applying(
    delivering_api, monkeypatch: pytest.MonkeyPatch
) -> None:
    client, _, _, alertmanager, directory, published = delivering_api
    monkeypatch.setattr(settings, "alertmanager_config_directory", None)
    response = await client.post(
        "/api/v1/alert-notifications/config/update",
        json={"alertmanager_config": None, "expected_alertmanager_config_sha256": None},
    )
    view = response.json()
    assert view["applied"] is False
    assert "being applied" in view["not_applied_reason"]
    assert published == ["config_changed"]
    assert not (directory / "alertmanager.yaml").exists()
    assert alertmanager.loaded is None


async def test_an_alertmanager_that_is_not_running_is_a_wait_not_a_defect(
    delivering_api, monkeypatch: pytest.MonkeyPatch
) -> None:
    import httpx

    from control_plane import alertmanager_delivery as delivery_module

    client, _, _, alertmanager, directory, _ = delivering_api
    reported: list[dict] = []

    async def record(**kwargs) -> str:
        reported.append(kwargs)
        return "___probe___error-report"

    monkeypatch.setattr(delivery_module, "record_error_report", record)

    def refuse_connection(request):
        raise httpx.ConnectError("___probe___ connection refused", request=request)

    monkeypatch.setattr(alertmanager, "handler", refuse_connection)
    delivery = delivery_module.alertmanager_delivery()
    assert delivery is not None
    monkeypatch.setattr(
        delivery, "_client", httpx.AsyncClient(transport=httpx.MockTransport(refuse_connection))
    )
    response = await client.post(
        "/api/v1/alert-notifications/config/update",
        json={"alertmanager_config": None, "expected_alertmanager_config_sha256": None},
    )
    view = response.json()
    assert view["applied"] is False
    assert view["error_report_id"] is None
    assert "not running" in view["not_applied_reason"]
    assert reported == []
    # The file is written all the same: Alertmanager reads it when it starts.
    assert (directory / "alertmanager.yaml").exists()


def test_the_config_hash_is_alertmanagers_own() -> None:
    """Pinned against Alertmanager 0.34.2: the file below, the
    shipped default with its comments, showed alertmanager_config_hash 2.46852495045e+14."""
    from control_plane.alertmanager_delivery import alertmanager_config_hash_of

    assert alertmanager_config_hash_of(read_default_alertmanager_config()) == 246852495045000.0
