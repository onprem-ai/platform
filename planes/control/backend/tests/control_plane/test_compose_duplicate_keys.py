"""A deploy profile's compose file is refused when one mapping names a key twice.

YAML forbids it and docker compose refuses such a file; PyYAML would keep the last of
the two silently, so the plan would run something other than what a reviewer read.
Every reader of the compose file uses the same loader as the marker's: the profile
validation, the listing reader, and the deployment plan renderer.
"""

import pytest

from control_plane.ai_deploy_compose import AiDeployComposeError, parse_compose_profile
from control_plane.ai_deploy_profiles import AiDeployProfileError, parse_compose_file

DUPLICATED_COMMAND = b"""services:
  inference:
    image: ___probe___/engine@sha256:0000000000000000000000000000000000000000000000000000000000000000
    command: ["serve", "--tuned"]
    command: ["serve"]
"""


def test_the_compose_validation_refuses_a_duplicated_key_naming_it() -> None:
    with pytest.raises(AiDeployComposeError) as refused:
        parse_compose_profile(DUPLICATED_COMMAND, "compose.yaml of ___probe___")
    assert "command" in str(refused.value)


def test_the_listing_reader_refuses_a_duplicated_key_naming_it() -> None:
    with pytest.raises(AiDeployProfileError) as refused:
        parse_compose_file(DUPLICATED_COMMAND, "compose.yaml of ___probe___")
    assert "command" in str(refused.value)


def test_the_plan_renderer_reads_the_compose_file_by_the_same_rule() -> None:
    from control_plane.ai_deploy_compose import compose_document_mapping

    with pytest.raises(AiDeployComposeError) as refused:
        compose_document_mapping(DUPLICATED_COMMAND, "the deploy profile's compose file")
    assert "command" in str(refused.value)
