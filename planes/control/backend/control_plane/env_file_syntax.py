"""Reading dotenv text the way Compose reads an env file: its names, and its values.

An env file is dotenv text, and the inference node hands it to the container the way
``docker compose`` does, through compose-go's dotenv parser. This module follows that
parser's grammar so a file the control plane accepts on save is a file the node can
read: ``KEY=value`` or ``KEY: value`` statements, an optional ``export`` prefix,
``#`` comments, unquoted values to the end of the line, and single- or double-quoted
values that may span lines. ``env_file_variable_names`` returns the names only;
``env_file_variables`` also returns the values, for the one caller that fills them into
a file it writes (the alert notification secrets, ``control_plane.alert_notifications``).
The values are the secret and never leave the caller.

Two refusals are deliberately stricter than Compose:

- a bare ``KEY`` line, which Compose fills from the environment of the process running
  it. The inference node runs with no such environment of its own, so the line would
  silently define nothing; the operator is asked to write ``KEY=`` instead;
- a NUL character, which no process environment can carry.

Every refusal names the line and never quotes the line's text: the text may be a value.
Interpolation (``${OTHER}`` inside a value) is left to the node, which reads it with the
variables of the env files before it.

Bounded, in-memory string work, so these are synchronous helpers.
"""

import re

#: The longest variable name an env file version may define.
ENV_FILE_VARIABLE_NAME_MAXIMUM_CHARACTERS = 256

_UTF8_BYTE_ORDER_MARK = "﻿"
_EXPORT_PREFIX = re.compile(r"^export\s+")
#: The characters compose-go's parser treats as blanks inside a line (not line breaks).
_BLANK_CHARACTERS = "\t\v\f\r \x85\xa0"
_KEY_PUNCTUATION = frozenset("_.-[]")


class EnvFileSyntaxError(ValueError):
    """An env file text this control plane will not store, with the line it failed on.

    The message names the line and what is wrong with it, never the line's text.
    """

    def __init__(self, line_number: int, reason: str) -> None:
        super().__init__(f"line {line_number}: {reason}")
        self.line_number = line_number


class _EnvFileReader:
    """One pass over one env file text, counting lines as compose-go's parser does."""

    def __init__(self, env_file_text: str) -> None:
        self.remaining_text = env_file_text.removeprefix(_UTF8_BYTE_ORDER_MARK)
        self.line_number = 1

    def skip_to_statement(self) -> bool:
        """Skip blanks, line breaks and comments; False once the text is exhausted."""
        while True:
            stripped = self.remaining_text.lstrip()
            self.line_number += self.remaining_text[
                : len(self.remaining_text) - len(stripped)
            ].count("\n")
            self.remaining_text = stripped
            if not stripped:
                return False
            if not stripped.startswith("#"):
                return True
            line_break = stripped.find("\n")
            if line_break == -1:
                self.remaining_text = ""
                return False
            self.remaining_text = stripped[line_break:]

    def read_variable_name(self) -> str:
        """The name of the statement at the cursor; the cursor moves past its ``=``."""
        statement_line_number = self.line_number
        text = self.remaining_text
        if _EXPORT_PREFIX.match(text):
            text = text.removeprefix("export").lstrip(_BLANK_CHARACTERS)
        for index, character in enumerate(text):
            if character in _BLANK_CHARACTERS:
                continue
            if character in "=:":
                variable_name = text[:index].rstrip()
                self.remaining_text = text[index + 1 :].lstrip(_BLANK_CHARACTERS)
                return self._checked_variable_name(variable_name, statement_line_number)
            if character == "\n":
                raise EnvFileSyntaxError(
                    statement_line_number,
                    "a variable name without '=' takes its value from the environment "
                    "of whoever runs the file, and an inference node has none to give; "
                    "write NAME= for an empty value",
                )
            if character in _KEY_PUNCTUATION or character.isalnum():
                continue
            raise EnvFileSyntaxError(
                statement_line_number,
                f"the variable name contains the character {character!r}; a name may "
                "contain letters, digits, '_', '.', '-', '[' and ']'",
            )
        raise EnvFileSyntaxError(
            statement_line_number,
            "the last line has no '='; write NAME=value, or NAME= for an empty value",
        )

    @staticmethod
    def _checked_variable_name(variable_name: str, statement_line_number: int) -> str:
        if not variable_name:
            raise EnvFileSyntaxError(statement_line_number, "a variable name is missing")
        if " " in variable_name:
            raise EnvFileSyntaxError(
                statement_line_number, "a variable name cannot contain a space"
            )
        if len(variable_name) > ENV_FILE_VARIABLE_NAME_MAXIMUM_CHARACTERS:
            raise EnvFileSyntaxError(
                statement_line_number,
                f"the variable name is longer than {ENV_FILE_VARIABLE_NAME_MAXIMUM_CHARACTERS} "
                "characters",
            )
        return variable_name

    def read_value(self) -> str:
        """The value at the cursor, as compose-go reads it; the cursor moves past it.

        Unquoted: to the end of the line, cut at `` #``, trailing blanks removed.
        Single-quoted: the characters as written. Double-quoted: with the escapes
        ``\\n``, ``\\t``, ``\\r``, ``\\\\`` and ``\\"`` read. Neither expands ``${OTHER}``:
        the callers that interpolate do it themselves.
        """
        text = self.remaining_text
        quote = text[:1]
        if quote not in ("'", '"'):
            line_break = text.find("\n")
            value = text if line_break == -1 else text[:line_break]
            self.remaining_text = "" if line_break == -1 else text[line_break + 1 :]
            self.line_number += 1
            value = value.split(" #", 1)[0]
            return value.rstrip()
        value_line_number = self.line_number
        previous_character_is_escape = False
        characters: list[str] = []
        for index in range(1, len(text)):
            character = text[index]
            if character == "\n":
                self.line_number += 1
            if character != quote:
                if not previous_character_is_escape and character == "\\":
                    previous_character_is_escape = True
                    continue
                if previous_character_is_escape:
                    previous_character_is_escape = False
                    characters.append("\\")
                characters.append(character)
                continue
            if previous_character_is_escape:
                previous_character_is_escape = False
                characters.append(character)
                continue
            self.remaining_text = text[index + 1 :]
            value = "".join(characters)
            return _read_double_quote_escapes(value) if quote == '"' else value
        raise EnvFileSyntaxError(
            value_line_number,
            f"the value is opened with {quote} and never closed",
        )


_DOUBLE_QUOTE_ESCAPES = {"n": "\n", "t": "\t", "r": "\r", "\\": "\\", '"': '"'}


def _read_double_quote_escapes(value: str) -> str:
    """A double-quoted value's escapes read, as compose-go reads the common ones."""
    return re.sub(
        r"\\(.)",
        lambda match: _DOUBLE_QUOTE_ESCAPES.get(match.group(1), match.group(0)),
        value,
    )


def env_file_variable_names(env_file_text: str) -> list[str]:
    """Every variable name the text defines, once each, in the order first defined.

    Raises ``EnvFileSyntaxError`` naming the line of the first statement the node could
    not read. A name defined twice in one file is accepted, as Compose accepts it: the
    later definition wins.
    """
    return list(env_file_variables(env_file_text))


def env_file_variables(env_file_text: str) -> dict[str, str]:
    """Every variable the text defines with its value, in the order first defined.

    The same grammar and refusals as ``env_file_variable_names``; a name defined twice
    keeps its later value, as Compose does. The values are the secret: a caller never
    logs, returns or reports them.
    """
    if "\x00" in env_file_text:
        line_number = env_file_text[: env_file_text.index("\x00")].count("\n") + 1
        raise EnvFileSyntaxError(line_number, "the text contains a NUL character")
    reader = _EnvFileReader(env_file_text)
    variables: dict[str, str] = {}
    while reader.skip_to_statement():
        variable_name = reader.read_variable_name()
        variables[variable_name] = reader.read_value()
    return variables
