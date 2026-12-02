"""The certificate authority the signing policy dialog names is the one every
inference node checks model weight signatures against."""

from datetime import UTC, datetime
from pathlib import Path

import pytest

from control_plane.model_signing_trust import TRUSTED_ROOT_RESOURCE, model_signing_trust

BACKEND_DIRECTORY = Path(__file__).resolve().parents[2]
REPOSITORY_ROOT = BACKEND_DIRECTORY.parents[2]
NODE_TRUSTED_ROOT = (
    REPOSITORY_ROOT
    / "planes/inference/lifecycle-manager/internal/modelweights/opaimodels/trust"
    / "onprem-ai-trusted-root.json"
)


def test_the_control_plane_carries_the_inference_nodes_trusted_root_byte_for_byte() -> None:
    """The dialog must name what the node trusts, so the two copies never differ."""
    control_plane_copy = BACKEND_DIRECTORY / "control_plane" / TRUSTED_ROOT_RESOURCE
    assert control_plane_copy.read_bytes() == NODE_TRUSTED_ROOT.read_bytes(), (
        f"{control_plane_copy} differs from {NODE_TRUSTED_ROOT}: copy the node's file over"
    )


def test_the_trusted_root_names_the_onprem_ai_signing_root_ca() -> None:
    (authority,) = model_signing_trust().certificate_authorities
    assert authority.common_name == "OnPrem AI Signing Root CA"
    assert authority.organization == "OnPrem AI"
    assert authority.valid_from == datetime(2026, 11, 1, 20, 24, 16, tzinfo=UTC)
    assert authority.valid_until == datetime(2046, 11, 1, 20, 24, 16, tzinfo=UTC)
    # openssl x509 -fingerprint -sha256 of the license server's
    # trust/onprem-ai-signing-root-ca.pem.
    assert authority.sha256_fingerprint == (
        "36:52:E4:BA:02:E6:37:EF:91:74:17:25:B0:CF:0F:39:4E:B8:AC:64:5F:E6:FA:45:CB:AA:2A:01:FC:88:F9:EF"
    )


def test_a_trusted_root_that_does_not_parse_says_which_file(monkeypatch: pytest.MonkeyPatch) -> None:
    import control_plane.model_signing_trust as module

    monkeypatch.setattr(module, "TRUSTED_ROOT_RESOURCE", "trust/___probe___-missing.json")
    with pytest.raises(ValueError, match="___probe___-missing.json. does not parse .FileNotFoundError"):
        module.model_signing_trust()
