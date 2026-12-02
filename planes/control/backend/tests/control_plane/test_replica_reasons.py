"""The one list of short replica reasons stays complete and short.

Operators scan the bold headline, not the message: every code the inference node can
fail a replica with, and every placement warning, has a headline of a few words.
"""

import re
from pathlib import Path

from control_plane.deploy_profile_checks.registry import RuleScope, registered_rules
from control_plane.known_errors import known_errors
from control_plane.replica_reasons import (
    PLACEMENT_WARNING_HEADLINES,
    PROFILE_CHECK_HEADLINES,
    REPLICA_FAILURE_FALLBACK_HEADLINE,
    replica_failure_headline,
)

BACKEND_DIRECTORY = Path(__file__).resolve().parents[2]
REPOSITORY_ROOT = BACKEND_DIRECTORY.parents[2]
LIFECYCLE_MANAGER = REPOSITORY_ROOT / "planes" / "inference" / "lifecycle-manager"

# Literals of the replica-code shape that are not failure codes: an event resource
# kind, never a replica's error.
_NOT_FAILURE_CODES = {"inference-service-replica-event"}

# A headline is a bold line beside an icon, not a sentence.
_HEADLINE_MAX_CHARACTERS = 28


def _node_replica_failure_codes() -> set[str]:
    codes: set[str] = set()
    pattern = re.compile(r'"(inference-service-replica-[a-z0-9-]+|gpu-vram-drain-timeout)"')
    for source in LIFECYCLE_MANAGER.rglob("*.go"):
        if source.name.endswith("_test.go"):
            continue
        codes.update(pattern.findall(source.read_text(encoding="utf-8")))
    return codes - _NOT_FAILURE_CODES


def test_every_replica_failure_code_the_node_sends_has_a_headline() -> None:
    codes = _node_replica_failure_codes()
    assert "inference-service-replica-gpu-out-of-memory" in codes
    missing = sorted(codes - {entry.code for entry in known_errors()})
    assert missing == [], f"add these codes to contracts/error-codes/known-errors.yaml: {missing}"


def test_a_gpu_out_of_memory_failure_reads_not_enough_vram() -> None:
    assert (
        replica_failure_headline("inference-service-replica-gpu-out-of-memory")
        == "Not enough VRAM"
    )
    # The placement warning and the failure say the same words.
    assert PLACEMENT_WARNING_HEADLINES["gpu-vram-insufficient"] == "Not enough VRAM"


def test_an_unknown_failure_code_still_has_a_headline() -> None:
    assert replica_failure_headline("a-code-of-a-newer-node") == REPLICA_FAILURE_FALLBACK_HEADLINE
    assert replica_failure_headline(None) is None


def test_every_profile_check_headline_names_a_registered_rule() -> None:
    rule_ids = {rule.rule_id for rule in registered_rules()}
    unknown = sorted(PROFILE_CHECK_HEADLINES.keys() - rule_ids)
    assert unknown == [], f"replica_reasons names rules the checker does not have: {unknown}"


def test_every_replica_scope_rule_has_a_headline() -> None:
    replica_rules = {
        rule.rule_id for rule in registered_rules() if rule.scope is RuleScope.REPLICA
    }
    missing = sorted(replica_rules - PROFILE_CHECK_HEADLINES.keys())
    assert missing == [], f"add a headline to replica_reasons for: {missing}"


def test_headlines_are_a_few_words() -> None:
    for headline in [
        *PLACEMENT_WARNING_HEADLINES.values(),
        *PROFILE_CHECK_HEADLINES.values(),
        *(entry.headline for entry in known_errors()),
    ]:
        assert len(headline) <= _HEADLINE_MAX_CHARACTERS, headline
        assert not headline.endswith("."), headline
