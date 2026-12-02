"""The one assertion every operator-message test makes: the message follows the
layout (DEVELOPMENT.md, "Error messages: layout, length and cropping").

One home, so the per-message tests cannot drift apart: the first line says what
failed, ``Cause:`` follows with the reason, ``Fix:`` holds numbered steps aligned
under the keyword's text, and the message fits the 1000 characters an operator
message is designed for.
"""

from control_plane.smoke_test_failures import OPERATOR_MESSAGE_TEXT_COLUMN

#: The first line, the Cause keyword line, and the Fix keyword line with its first
#: numbered step, as ``operator_message`` renders them.
_CAUSE_LINE = "Cause:" + " " * (OPERATOR_MESSAGE_TEXT_COLUMN - len("Cause:"))
_FIX_LINE = "Fix:" + " " * (OPERATOR_MESSAGE_TEXT_COLUMN - len("Fix:"))


def assert_is_operator_layout(message: str) -> None:
    """Assert that ``message`` is laid out as one operator message.

    The first line says what failed and is never empty; the second line is the
    Cause keyword line; exactly one Fix keyword line holds the first numbered
    step; every line under a keyword is indented to the keyword's text column;
    every further Fix step is numbered in order; and the whole message stays
    within the 1000 characters the layout is designed for."""
    lines = message.split("\n")
    assert lines[0], "the first line says what failed, in one short sentence"
    assert lines[1].startswith(_CAUSE_LINE), "the second line is the Cause keyword line"
    fix_lines = [line for line in lines if line.startswith("Fix:")]
    assert len(fix_lines) == 1, "the message holds exactly one Fix keyword line"
    fix_index = lines.index(fix_lines[0])
    assert fix_lines[0].startswith(
        _FIX_LINE + "1. "
    ), "the Fix keyword line holds the first numbered step"
    for line in lines[2:fix_index]:
        assert line.startswith(" " * OPERATOR_MESSAGE_TEXT_COLUMN), (
            "the Cause continuation lines align to the keyword's text column"
        )
    expected_number = 2
    for line in lines[fix_index + 1 :]:
        if line.startswith("Report:"):
            continue
        assert line.startswith(" " * OPERATOR_MESSAGE_TEXT_COLUMN), (
            "the lines under a keyword align to its text column"
        )
        assert line.startswith(
            " " * OPERATOR_MESSAGE_TEXT_COLUMN + f"{expected_number}. "
        ), f"the Fix steps are numbered in order; step {expected_number} is missing"
        expected_number += 1
    assert len(message) <= 1000, "an operator message fits its 1000-character limit"
