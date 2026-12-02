"""Reading an env file's variable names the way compose-go's dotenv parser reads them.

A file the control plane accepts on save must be a file the inference node can read,
and every refusal names a line without quoting it: the line may be a secret value.
"""

import pytest

from control_plane.env_file_syntax import (
    ENV_FILE_VARIABLE_NAME_MAXIMUM_CHARACTERS,
    EnvFileSyntaxError,
    env_file_variable_names,
)

_SECRET_VALUE = "___probe___syntax-secret-value"


@pytest.mark.parametrize(
    ("env_file_text", "variable_names"),
    [
        ("", []),
        ("# only a comment\n\n", []),
        ("A=1\nB=2", ["A", "B"]),
        ("export A=1\n", ["A"]),
        ("A: 1\n", ["A"]),
        ("  A = spaced  \n", ["A"]),
        ("A=\n", ["A"]),
        ("A=1 # inline comment\n", ["A"]),
        ("A='single # not a comment'\n", ["A"]),
        ('A="multi\nline"\nB=2\n', ["A", "B"]),
        ('A="escaped \\" quote"\nB=2\n', ["A", "B"]),
        ("A=1\nA=2\n", ["A"]),
        ("dotted.name-x[0]=1\n", ["dotted.name-x[0]"]),
        ("﻿A=1\n", ["A"]),
        ("A=1\r\nB=2\r\n", ["A", "B"]),
    ],
)
def test_variable_names_in_first_defined_order(
    env_file_text: str, variable_names: list[str]
) -> None:
    assert env_file_variable_names(env_file_text) == variable_names


@pytest.mark.parametrize(
    ("env_file_text", "line_number", "reason"),
    [
        (f"A=1\nTOKEN\nB={_SECRET_VALUE}\n", 2, "write NAME= for an empty value"),
        (f"A=1\nB={_SECRET_VALUE}\nC", 3, "the last line has no '='"),
        (f"A=1\n\nB='{_SECRET_VALUE}\n", 3, "opened with ' and never closed"),
        (f'X="{_SECRET_VALUE}\n', 1, 'opened with " and never closed'),
        (f"A=1\nB$={_SECRET_VALUE}\n", 2, "contains the character '$'"),
        (f"A=1\n={_SECRET_VALUE}\n", 2, "a variable name is missing"),
        (f"MY KEY={_SECRET_VALUE}\n", 1, "cannot contain a space"),
        (f"A=1\nB={_SECRET_VALUE}\x00\n", 2, "NUL character"),
        (
            "A" * (ENV_FILE_VARIABLE_NAME_MAXIMUM_CHARACTERS + 1) + "=1\n",
            1,
            "longer than",
        ),
    ],
)
def test_refusals_name_the_line_and_never_quote_it(
    env_file_text: str, line_number: int, reason: str
) -> None:
    with pytest.raises(EnvFileSyntaxError) as refusal:
        env_file_variable_names(env_file_text)

    assert refusal.value.line_number == line_number
    assert str(refusal.value).startswith(f"line {line_number}: ")
    assert reason in str(refusal.value)
    assert _SECRET_VALUE not in str(refusal.value)
