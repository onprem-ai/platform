"""The edge's per-port minimum TLS version: what nginx is given, and which value wins.

The edge once accepted TLS 1.3 only, which a reverse proxy offering at most TLS 1.2
could not reach: its clients saw `502 Bad Gateway` and nothing said why. The minimum is
now a per-port setting, TLS 1.2 by default; these tests pin the rendered nginx
directives (TLS 1.2 only with forward-secret AEAD suites) and the precedence
(deployment, then the Configuration page, then the default).
"""

import pytest

from control_plane.config import settings
from control_plane.edge_tls_policy import (
    POLICY_FILE,
    TLS_1_2_CIPHERS,
    edge_tls_policy_conf,
    effective_minimum_tls_version,
)
from control_plane.models import ControlPlaneSettingsRow


def test_tls_1_3_only_renders_one_protocol() -> None:
    conf = edge_tls_policy_conf("1.3")
    assert "ssl_protocols TLSv1.3;" in conf
    assert "TLSv1.2" not in conf
    assert "ssl_ciphers" not in conf


def test_tls_1_2_renders_both_protocols_and_forward_secret_aead_suites_only() -> None:
    conf = edge_tls_policy_conf("1.2")
    assert "ssl_protocols TLSv1.2 TLSv1.3;" in conf
    assert f"ssl_ciphers {TLS_1_2_CIPHERS};" in conf
    for suite in TLS_1_2_CIPHERS.split(":"):
        assert suite.startswith("ECDHE-"), suite
        assert "GCM" in suite or "CHACHA20-POLY1305" in suite, suite
    assert "CBC" not in TLS_1_2_CIPHERS and "SHA1" not in TLS_1_2_CIPHERS


def test_each_port_has_its_own_policy_file() -> None:
    assert POLICY_FILE == {
        "inference_port": "edge-tls-policy-inference-port.conf",
        "control_plane_port": "edge-tls-policy-control-plane-port.conf",
    }


def _row(inference: str | None, control_plane: str | None) -> ControlPlaneSettingsRow:
    return ControlPlaneSettingsRow(
        singleton_key=1,
        timezone="UTC",
        api_gateway_lan_base_url_mode="automatic",
        inference_port_minimum_tls_version=inference,
        control_plane_port_minimum_tls_version=control_plane,
    )


def test_the_default_then_the_page_then_the_deployment(monkeypatch: pytest.MonkeyPatch) -> None:
    monkeypatch.setattr(settings, "minimum_tls_version_inference_port", None)
    monkeypatch.setattr(settings, "minimum_tls_version_control_plane_port", None)
    assert effective_minimum_tls_version(None, "inference_port").source == "default"
    assert effective_minimum_tls_version(None, "inference_port").minimum_tls_version == "1.2"

    stored = effective_minimum_tls_version(_row("1.3", None), "inference_port")
    assert (stored.minimum_tls_version, stored.source) == ("1.3", "stored")
    # Ports are independent.
    other = effective_minimum_tls_version(_row("1.3", None), "control_plane_port")
    assert (other.minimum_tls_version, other.source) == ("1.2", "default")

    monkeypatch.setattr(settings, "minimum_tls_version_inference_port", "1.2")
    deployed = effective_minimum_tls_version(_row("1.3", None), "inference_port")
    assert (deployed.minimum_tls_version, deployed.source) == ("1.2", "deployment")
    # The page's value is still reported, so the page can show what it would be.
    assert deployed.stored_minimum_tls_version == "1.3"


def test_a_value_the_database_should_have_refused_is_a_defect_not_a_choice() -> None:
    with pytest.raises(RuntimeError, match="neither 1.2 nor 1.3"):
        effective_minimum_tls_version(_row("1.1", None), "inference_port")


def test_the_deployment_variables_accept_only_1_2_or_1_3_and_blank_is_unset() -> None:
    from control_plane.config import Settings

    assert Settings.model_validate({"MINIMUM_TLS_VERSION_INFERENCE_PORT": " "}).minimum_tls_version_inference_port is None
    assert (
        Settings.model_validate({"MINIMUM_TLS_VERSION_CONTROL_PLANE_PORT": "1.3"}).minimum_tls_version_control_plane_port
        == "1.3"
    )
    with pytest.raises(ValueError, match="MINIMUM_TLS_VERSION_INFERENCE_PORT"):
        Settings.model_validate({"MINIMUM_TLS_VERSION_INFERENCE_PORT": "1.1"})
