"""Where a compose service tells its engine a share of GPU memory: found and replaced
by one scanner.

The deploy profile checker reads the share a profile writes, and the deploy replaces it
with the share computed from the engine booking (``gpu_memory_allocation``). Both use
``memory_settings``: what the checker reads is exactly what the deploy replaces, and the
deploy replaces only the value, never anything around it.

A setting is found wherever an engine would read it:

- **A command-line flag** (vLLM ``--gpu-memory-utilization``, SGLang
  ``--mem-fraction-static``, each with ``-`` or ``_`` between its words, as the engines'
  parsers accept): a list item of its own followed by the value item; ``--flag=value``;
  or inside a script's text, with a space, ``=``, or a line continuation (``\\`` and a
  line break) before the value. Inside a script the value is one shell word, whatever
  it holds: ``0.88``, ``'0.88'``, ``$UTIL``, ``${UTIL:-0.88}``, ``"$UTIL"``,
  ``$(compute)``. The deploy replaces the whole word with a number, so where a variable
  would have come from does not matter.
- **A config file's key** a script writes for the engine (``gpu-memory-utilization:
  0.88`` on its own line, as vLLM's ``--config`` takes it), or a key in a JSON or Python
  mapping (``{"gpu_memory_utilization": 0.88}``).
- **A Python keyword argument** (``LLM(..., gpu_memory_utilization=0.88)``): replaced
  when its value is a number or a name followed by ``,`` or ``)``; any other expression
  is found but cannot be replaced.
- **The environment:** ``GPU_MEMORY_UTILIZATION`` (read by images that pass it on to
  vLLM), PyTorch's ``per_process_memory_fraction`` in its allocator configuration, and a
  flag inside any other variable's value (``ENGINE_ARGS: "--gpu-memory-utilization 0.9"``).

Comments are not settings: a ``#`` comment in a script, a config file or Python code is
skipped, so an option written in a comment is neither read nor replaced.
"""

import re
from collections.abc import Mapping
from typing import Any, Literal

from pydantic import BaseModel, ConfigDict

_STRICT = ConfigDict(extra="forbid", strict=True)

Engine = Literal["vllm", "sglang", "pytorch"]

#: The setting's name per engine, with ``-`` or ``_`` between the words.
_VLLM_NAME = r"gpu[-_]memory[-_]utilization"
_SGLANG_NAME = r"mem[-_]fraction[-_]static"
_ANY_NAME = f"(?:{_VLLM_NAME}|{_SGLANG_NAME})"

GPU_MEMORY_UTILIZATION_VARIABLE = "GPU_MEMORY_UTILIZATION"
PYTORCH_ALLOCATOR_VARIABLES = ("PYTORCH_ALLOC_CONF", "PYTORCH_CUDA_ALLOC_CONF")

_NUMBER = r"[+]?(?:\d+(?:\.\d*)?|\.\d+)(?:[eE][+-]?\d+)?"
_QUOTED_NUMBER = re.compile(rf"""\s*(["']?)({_NUMBER})\1\s*""")
_IDENTIFIER = re.compile(r"[A-Za-z_][\w.]*")

#: A flag inside text; the value starts where the match ends.
_FLAG = re.compile(rf"(?<![\w-])--(?P<name>{_ANY_NAME})(?P<sep>=|(?:[ \t]|\\\r?\n)+)")
#: A flag that is a whole list item, its value the next item.
_WHOLE_FLAG = re.compile(rf"--{_ANY_NAME}")
#: A flag joined to its value in one list item.
_JOINED_FLAG = re.compile(rf"--(?P<name>{_ANY_NAME})=")
#: A config file's key on its own line (YAML): the value runs to the line's end.
_CONFIG_KEY = re.compile(
    rf"^[ \t]*(?:-[ \t]+)?(?P<name>{_ANY_NAME})[ \t]*:[ \t]*(?P<value>[^\n]*?)[ \t]*$",
    re.MULTILINE,
)
#: A key in a JSON, YAML flow or Python mapping: after ``{`` or ``,``, quoted or not.
_MAPPING_KEY = re.compile(
    rf"""(?<=[{{,])\s*(?P<q>["']?)(?P<name>{_ANY_NAME})(?P=q)\s*:\s*"""
)
#: A Python keyword argument.
_KEYWORD = re.compile(r"(?<![\w-])(?P<name>gpu_memory_utilization|mem_fraction_static)\s*=(?!=)\s*")
#: PyTorch's option inside its allocator configuration.
_PYTORCH_OPTION = re.compile(r"(?:^|,)\s*per_process_memory_fraction\s*:\s*")

#: Characters after which a ``#`` starts a shell or Python comment.
_WORD_STARTS = " \t\n;&|("


class EngineMemorySetting(BaseModel):
    """One place a service tells its engine a share of GPU memory."""

    model_config = _STRICT

    engine: Engine
    #: The name as the profile's author would search for it: ``--gpu-memory-utilization``,
    #: ``gpu-memory-utilization:``, ``gpu_memory_utilization=``,
    #: ``GPU_MEMORY_UTILIZATION``, ``per_process_memory_fraction``.
    spelling: str
    #: Where the value is: a list item ("entrypoint" or "command" with its index) or an
    #: environment variable.
    list_name: str | None = None
    index: int | None = None
    variable: str | None = None
    #: The value's span inside that item's or variable's text.
    start: int
    end: int
    value_text: str
    #: The number the value spells; None when it is computed (a variable, an
    #: expression).
    share: float | None
    #: False when the value is an expression the deploy cannot replace safely.
    writable: bool


def _number_of(value_text: str) -> float | None:
    match = _QUOTED_NUMBER.fullmatch(value_text)
    return None if match is None else float(match.group(2))


def _engine_of(name: str) -> Engine:
    return "vllm" if name.lower().startswith("gpu") else "sglang"


def _masked(text: str) -> tuple[str, list[str]]:
    """The text with every comment blanked out (lengths kept, line breaks kept), and
    the quote character in effect at each position ('' outside quotes).

    Shell rules, which also cover a Python script and a YAML config file closely enough:
    a ``#`` at the start of a word, outside quotes, starts a comment to the line's end.
    A here-document's body (``<<EOF``) is read line by line with no quotes carried over,
    since a config file's apostrophe is not a quote.
    """
    characters = list(text)
    quotes = [""] * len(text)
    quote = ""
    heredoc_delimiters: list[tuple[str, bool]] = []
    index = 0
    length = len(text)
    while index < length:
        character = text[index]
        if quote:
            quotes[index] = quote
            if character == "\\" and quote == '"' and index + 1 < length:
                quotes[index + 1] = quote
                index += 2
                continue
            if character == quote:
                quote = ""
            index += 1
            continue
        if character == "\n" and heredoc_delimiters:
            index = _skip_heredoc_bodies(text, characters, index + 1, heredoc_delimiters)
            heredoc_delimiters = []
            continue
        if character == "#" and (index == 0 or text[index - 1] in _WORD_STARTS):
            while index < length and text[index] != "\n":
                characters[index] = " "
                index += 1
            continue
        if character == "\\" and index + 1 < length:
            index += 2
            continue
        if character in "'\"`":
            quote = character
            quotes[index] = quote
            index += 1
            continue
        if text.startswith("<<", index) and not text.startswith("<<<", index):
            match = re.compile(r"<<(-?)[ \t]*(['\"]?)(\w+)\2").match(text, index)
            if match is not None:
                heredoc_delimiters.append((match.group(3), match.group(1) == "-"))
                index = match.end()
                continue
        index += 1
    return "".join(characters), quotes


def _skip_heredoc_bodies(
    text: str, characters: list[str], index: int, delimiters: list[tuple[str, bool]]
) -> int:
    """Blank the comments of each here-document body starting at ``index``; return the
    index after the last body's closing line."""
    for delimiter, strip_tabs in delimiters:
        while index < len(text):
            line_end = text.find("\n", index)
            line_end = len(text) if line_end < 0 else line_end
            line = text[index:line_end]
            if (line.lstrip("\t") if strip_tabs else line) == delimiter:
                index = line_end + 1
                break
            for position in range(index, line_end):
                if text[position] == "#" and (
                    position == index or text[position - 1] in " \t"
                ):
                    for blank in range(position, line_end):
                        characters[blank] = " "
                    break
            index = line_end + 1
    return index


def _shell_word_end(text: str, start: int, quote: str) -> int:
    """The end of the shell word that starts at ``start``.

    Outside quotes, the word runs to unquoted white space or an operator, taking quoted
    parts, ``${...}``, ``$(...)`` and backticks whole. Inside a quoted string (a flag in
    ``su -c '...'``), it runs to white space or the closing quote.
    """
    length = len(text)
    index = start
    if quote:
        while index < length and text[index] not in " \t\n" and text[index] != quote:
            if quote == '"' and text.startswith(("${", "$("), index):
                index = _balanced_end(text, index + 1)
                continue
            index += 1
        return index
    while index < length:
        character = text[index]
        if character in " \t\n;&|<>)":
            break
        if character == "\\":
            index += 2
            continue
        if character == "'":
            closing = text.find("'", index + 1)
            index = length if closing < 0 else closing + 1
            continue
        if character in '"`':
            index += 1
            while index < length and text[index] != character:
                index += 2 if text[index] == "\\" else 1
            index += 1
            continue
        if text.startswith(("${", "$("), index):
            index = _balanced_end(text, index + 1)
            continue
        index += 1
    return min(index, length)


def _balanced_end(text: str, opening: int) -> int:
    """The index after the bracket that closes the one at ``opening``."""
    pairs = {"{": "}", "(": ")"}
    stack = [pairs[text[opening]]]
    index = opening + 1
    while index < len(text) and stack:
        character = text[index]
        if character in pairs:
            stack.append(pairs[character])
        elif character == stack[-1]:
            stack.pop()
        elif character == "'":
            closing = text.find("'", index + 1)
            index = len(text) if closing < 0 else closing
        index += 1
    return index


def _python_value_end(text: str, start: int) -> tuple[int, bool]:
    """The end of a keyword argument's or mapping key's value, and whether it is a
    plain value the deploy can replace: a number, a quoted number or a name, followed
    by ``,``, ``)``, ``}``, a line's end or the text's end."""
    match = re.compile(rf"""(["']?){_NUMBER}\1|{_IDENTIFIER.pattern}""").match(text, start)
    if match is None:
        return start, False
    after = re.compile(r"\s*(?:[,)}\]]|$)", re.MULTILINE).match(text, match.end())
    return match.end(), after is not None


def _text_settings(text: str, **where: Any) -> list[EngineMemorySetting]:
    """Every setting inside one text (a script, a config file, Python code, a variable's
    value), in the order they appear."""
    masked, quotes = _masked(text)
    found: list[EngineMemorySetting] = []
    for match in _FLAG.finditer(masked):
        start = match.end()
        end = _shell_word_end(text, start, quotes[match.start()])
        value = text[start:end]
        if not value or value.startswith("--"):
            continue
        found.append(
            EngineMemorySetting(
                engine=_engine_of(match.group("name")),
                spelling="--" + match.group("name"),
                start=start,
                end=end,
                value_text=value,
                share=_number_of(value),
                writable=True,
                **where,
            )
        )
    for match in _CONFIG_KEY.finditer(masked):
        value = match.group("value")
        if not value:
            continue
        start, end = match.span("value")
        found.append(
            EngineMemorySetting(
                engine=_engine_of(match.group("name")),
                spelling=match.group("name") + ":",
                start=start,
                end=end,
                value_text=value,
                share=_number_of(value),
                writable=_number_of(value) is not None
                or re.fullmatch(r"\$\{?\w+(?::-[^}]*)?\}?", value.strip()) is not None,
                **where,
            )
        )
    for pattern, suffix in ((_MAPPING_KEY, ":"), (_KEYWORD, "=")):
        for match in pattern.finditer(masked):
            start = match.end()
            end, plain = _python_value_end(text, start)
            value = text[start:end]
            found.append(
                EngineMemorySetting(
                    engine=_engine_of(match.group("name")),
                    spelling=match.group("name") + suffix,
                    start=start,
                    end=end,
                    value_text=value,
                    share=_number_of(value) if plain else None,
                    writable=plain,
                    **where,
                )
            )
    return sorted(found, key=lambda setting: setting.start)


def memory_settings(service: Mapping[str, Any]) -> list[EngineMemorySetting]:
    """Every memory setting of one compose service (as plain data), in the order the
    last one holds: flags inside other variables' values (expanded wherever the script
    uses them), the command line in order (an engine's parser takes the last of a
    repeated flag), ``GPU_MEMORY_UTILIZATION``, then PyTorch's option."""
    environment: Mapping[str, Any] = service.get("environment") or {}
    found: list[EngineMemorySetting] = []
    for variable, value in environment.items():
        if variable == GPU_MEMORY_UTILIZATION_VARIABLE or variable in PYTORCH_ALLOCATOR_VARIABLES:
            continue
        found.extend(_text_settings(str(value), variable=variable))
    arguments = [
        (list_name, index, str(item))
        for list_name in ("entrypoint", "command")
        for index, item in enumerate(service.get(list_name) or [])
    ]
    value_of_previous_flag = False
    for position, (list_name, index, item) in enumerate(arguments):
        if value_of_previous_flag:
            value_of_previous_flag = False
            previous = arguments[position - 1][2]
            found.append(
                EngineMemorySetting(
                    engine=_engine_of(previous.removeprefix("--")),
                    spelling=previous,
                    list_name=list_name,
                    index=index,
                    start=0,
                    end=len(item),
                    value_text=item,
                    share=_number_of(item),
                    writable=True,
                )
            )
            continue
        if _WHOLE_FLAG.fullmatch(item):
            value_of_previous_flag = position + 1 < len(arguments) and not arguments[
                position + 1
            ][2].startswith("--")
            continue
        joined = _JOINED_FLAG.match(item)
        if joined is not None and re.search(r"\s", item) is None:
            found.append(
                EngineMemorySetting(
                    engine=_engine_of(joined.group("name")),
                    spelling="--" + joined.group("name"),
                    list_name=list_name,
                    index=index,
                    start=joined.end(),
                    end=len(item),
                    value_text=item[joined.end() :],
                    share=_number_of(item[joined.end() :]),
                    writable=True,
                )
            )
            continue
        found.extend(_text_settings(item, list_name=list_name, index=index))
    variable_value = environment.get(GPU_MEMORY_UTILIZATION_VARIABLE)
    if variable_value is not None:
        text = str(variable_value)
        found.append(
            EngineMemorySetting(
                engine="vllm",
                spelling=GPU_MEMORY_UTILIZATION_VARIABLE,
                variable=GPU_MEMORY_UTILIZATION_VARIABLE,
                start=0,
                end=len(text),
                value_text=text,
                share=_number_of(text),
                writable=True,
            )
        )
    for variable in PYTORCH_ALLOCATOR_VARIABLES:
        value = environment.get(variable)
        if value is None:
            continue
        text = str(value)
        option = _PYTORCH_OPTION.search(text)
        if option is None:
            continue
        end = text.find(",", option.end())
        end = len(text) if end < 0 else end
        option_value = text[option.end() : end].strip()
        found.append(
            EngineMemorySetting(
                engine="pytorch",
                spelling="per_process_memory_fraction",
                variable=variable,
                start=option.end(),
                end=option.end() + len(option_value),
                value_text=option_value,
                share=_number_of(option_value),
                writable=True,
            )
        )
    return found


def replace_memory_settings(
    service: dict[str, Any], settings: list[EngineMemorySetting], written: str
) -> None:
    """Replace each setting's value with ``written``, in place, from the end of each
    text backwards so earlier spans stay where they are."""
    for setting in sorted(settings, key=lambda each: each.start, reverse=True):
        if setting.variable is not None:
            text = str(service["environment"][setting.variable])
            service["environment"][setting.variable] = (
                text[: setting.start] + written + text[setting.end :]
            )
        else:
            assert setting.list_name is not None and setting.index is not None
            items = service[setting.list_name]
            text = str(items[setting.index])
            items[setting.index] = text[: setting.start] + written + text[setting.end :]


__all__ = [
    "GPU_MEMORY_UTILIZATION_VARIABLE",
    "PYTORCH_ALLOCATOR_VARIABLES",
    "EngineMemorySetting",
    "memory_settings",
    "replace_memory_settings",
]
