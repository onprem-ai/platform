"""The control plane's copy of the known errors is the contract, and it parses."""

from pathlib import Path

import pytest

from control_plane.known_errors import (
    EVIDENCE_KEYS,
    KNOWN_ERRORS_PATH,
    known_error,
    known_errors,
    parse_known_errors,
)

REPOSITORY_ROOT = Path(__file__).resolve().parents[5]
CONTRACT = REPOSITORY_ROOT / "contracts" / "error-codes" / "known-errors.yaml"


def test_the_copy_is_the_contract_byte_for_byte() -> None:
    assert KNOWN_ERRORS_PATH.read_bytes() == CONTRACT.read_bytes(), (
        "control_plane/known_errors.yaml differs from contracts/error-codes/known-errors.yaml; "
        "run contracts/gen/generate.sh known-errors"
    )


def test_the_list_parses_with_a_class_and_known_evidence_for_every_code() -> None:
    entries = known_errors()
    assert len(entries) >= 31
    for entry in entries:
        assert entry.error_class in {"expected", "unexpected"}
        assert set(entry.evidence) <= set(EVIDENCE_KEYS)
    out_of_memory = known_error("inference-service-replica-gpu-out-of-memory")
    assert out_of_memory is not None
    assert out_of_memory.headline == "Not enough VRAM"
    assert out_of_memory.error_class == "expected"
    assert "gpu_memory_at_failure" in out_of_memory.evidence


def test_an_unknown_code_has_no_entry() -> None:
    assert known_error("___probe___-a-code-of-a-newer-node") is None
    assert known_error(None) is None


@pytest.mark.parametrize(
    "document",
    [
        "errors:\n- {code: a, headline: A, class: expected}\n- {code: a, headline: A, class: expected}\n",
        "errors:\n- {code: a, headline: A, class: sometimes}\n",
        "errors:\n- {code: a, headline: A, class: expected, evidence: [the_weather]}\n",
        "errors:\n- {code: a, class: expected}\n",
    ],
)
def test_a_broken_list_is_refused(document: str) -> None:
    with pytest.raises(ValueError):
        parse_known_errors(document)
