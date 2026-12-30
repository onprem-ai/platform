"""The join token never reaches an error report's trace or a log line.

A join token is a credential: shown once to the administrator who asked for it, kept
by the control plane only as its digest. Any exception raised while it is in a local
(the join-token handler, the commands built around it) must not write it into an
error report package, and a log line naming the command must not carry it.
"""

import logging
import uuid
from datetime import UTC, datetime

import pytest
from pydantic import SecretStr

from control_plane.error_reports.seed import render_stack_frames_with_locals
from control_plane.inference_node_membership import (
    CreatedJoinToken,
    connect_command,
    install_command,
)
from control_plane.inference_nodes import (
    InferenceNodeJoinTokenResponse,
    JoinTokenMachineAddress,
)
from control_plane.outbound_proxy import operator_proxy_settings, through_the_outbound_proxy
from control_plane.redaction import redact_text

JOIN_TOKEN = "___probe___SeCrEtJoInToKeN0123456789abcdefghijk"
PROXY_PASSWORD = "___probe___PrOxYpAsSwOrD"


def _fail_while_holding_the_token() -> BaseException:
    created = CreatedJoinToken(
        join_token=SecretStr(JOIN_TOKEN), expires_at=datetime.now(UTC), ca_sha256="ab" * 32
    )
    command = install_command(
        "https://downloads.example", "10.0.0.1", created.ca_sha256, created.join_token
    )
    proxy = operator_proxy_settings()
    command_with_proxy = through_the_outbound_proxy(command, proxy)
    reconnect = connect_command("10.0.0.1", created.ca_sha256, created.join_token)
    # What the join-token handler holds when its answer fails to serialize.
    response = InferenceNodeJoinTokenResponse(
        join_token=created.join_token.get_secret_value(),
        expires_at=created.expires_at,
        ca_sha256=created.ca_sha256,
        management_addresses=[
            JoinTokenMachineAddress(
                control_plane_node_id=uuid.UUID("00000000-0000-4000-8000-000000000001"),
                hostname="___probe___-cp-1",
                management_address="10.0.0.1",
                address_source="machine-lan-address",
            )
        ],
        install_command=command,
        install_command_with_outbound_proxy=command_with_proxy,
        connect_command=reconnect,
    )
    try:
        raise RuntimeError(
            "answering the join token failed "
            f"({response.management_addresses[0].address_source})"
        )
    except RuntimeError as error:
        return error


def test_the_join_token_never_reaches_an_error_reports_trace(monkeypatch: pytest.MonkeyPatch) -> None:
    monkeypatch.setenv("https_proxy", f"http://operator:{PROXY_PASSWORD}@proxy.example.test:3128")
    trace = render_stack_frames_with_locals(_fail_while_holding_the_token())

    assert JOIN_TOKEN not in trace
    assert PROXY_PASSWORD not in trace and "proxy = " in trace
    # The rest of the frame survives: the operator sees what failed and where.
    assert "answering the join token failed (machine-lan-address)" in trace
    assert "10.0.0.1" in trace
    assert "created = " in trace and "command = " in trace and "response = " in trace


def test_the_join_token_never_reaches_a_redacted_log_line(
    caplog: pytest.LogCaptureFixture,
) -> None:
    command = install_command(
        "https://downloads.example", "10.0.0.1", "ab" * 32, SecretStr(JOIN_TOKEN)
    )
    logger = logging.getLogger("tests.join_token")
    with caplog.at_level(logging.INFO, logger="tests.join_token"):
        logger.info("Prepared the install command: %s", redact_text(command))

    assert JOIN_TOKEN not in caplog.text
    assert "--join-token [REDACTED]" in caplog.text
    assert "--control-plane-addresses 10.0.0.1 " in caplog.text
    assert "--control-plane-root-certificate-sha256 " + "ab" * 32 in caplog.text


def test_the_install_command_names_the_control_planes_own_release_once(monkeypatch) -> None:
    """An inference node is installed at its control plane's release: the installer's
    address names it, and no option names it again."""
    import control_plane.build_version as build_version

    monkeypatch.setattr(build_version, "installed_build_version", lambda: "5.7.1")
    command = install_command(
        "https://get.onprem.ai", "192.0.2.10:8443", "a" * 64, SecretStr("___probe___-token")
    )
    assert command.startswith("curl -fsSL https://get.onprem.ai/node/v5.7.1 | sh -s -- ")
    assert "--release" not in command


@pytest.mark.parametrize("release", ["5.10.9", "5.10.9-rc.2"])
def test_the_install_command_starts_the_script_of_the_release_it_installs(
    monkeypatch, release: str
) -> None:
    """The newest stable release's script can be older than this control plane, and then
    refuses the options of the command."""
    import control_plane.build_version as build_version

    monkeypatch.setattr(build_version, "installed_build_version", lambda: release)
    command = install_command(
        "https://get.onprem.ai", "192.0.2.10:8443", "a" * 64, SecretStr("___probe___-token")
    )
    assert command.startswith(f"curl -fsSL https://get.onprem.ai/node/v{release} | sh -s -- ")


def test_a_development_build_names_no_release(monkeypatch) -> None:
    import control_plane.build_version as build_version

    monkeypatch.setattr(build_version, "installed_build_version", lambda: "___probe___-build")
    command = install_command(
        "https://get.onprem.ai", "192.0.2.10:8443", "a" * 64, SecretStr("___probe___-token")
    )
    assert "--release" not in command
    assert command.startswith("curl -fsSL https://get.onprem.ai/node | sh -s -- ")
