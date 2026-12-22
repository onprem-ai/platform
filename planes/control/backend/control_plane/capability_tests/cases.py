"""The capability test cases: one fixed request each, and what a sound answer holds.

A case checks that the serving stack does what a client relies on, not how clever the
model is: a tool call arrives as a structured ``tool_calls`` entry and not as markup
in the text, ``tool_choice`` is obeyed, streamed tool calls are numbered in the order
they arrive, a picture is seen, an answer ends on its own. Every request is fixed, so
two runs of a case ask the same thing, and a failure's detail quotes what the engine
answered.

A chat case is a coroutine of one ``Chat`` function (the request body in, the
``ChatAnswer`` out) and runs twice, streamed and not streamed, because an engine
parses the two with different code. An embeddings case is a coroutine of one
``Embed`` function. The set is ``CAPABILITY_TEST_CASES``; a new case is added there.
"""

from __future__ import annotations

import json
from collections.abc import Awaitable, Callable
from typing import Any, Literal

from pydantic import BaseModel, ConfigDict

from control_plane.capability_tests.endpoint import (
    ChatAnswer,
    EndpointRequestFailed,
    ToolCall,
    cropped,
)
from control_plane.capability_tests.images import (
    color_quadrants_png,
    data_url,
    dog_png,
    hello_42_png,
    landscape_png,
)

CapabilityTestOutcome = Literal["passed", "failed", "not-applicable"]

CapabilityTestSuite = Literal["chat", "tools", "vision", "vision-tools", "integrity", "embeddings"]

#: Every suite, in the order a run answers them.
CAPABILITY_TEST_SUITES: tuple[CapabilityTestSuite, ...] = (
    "chat",
    "tools",
    "vision",
    "vision-tools",
    "integrity",
    "embeddings",
)

Chat = Callable[[dict[str, Any]], Awaitable[ChatAnswer]]
Embed = Callable[[str | list[str]], Awaitable[list[list[float]]]]


class Verdict(BaseModel):
    """What one case found."""

    model_config = ConfigDict(extra="forbid", strict=True)

    outcome: CapabilityTestOutcome
    #: What the engine answered, in the words a person reads to see why.
    detail: str


def _passed(detail: str) -> Verdict:
    return Verdict(outcome="passed", detail=detail)


def _failed(detail: str) -> Verdict:
    return Verdict(outcome="failed", detail=detail)


class CapabilityTestCase:
    """One case of the set: its name, its suite, and the coroutine that runs it.

    Exactly one of ``chat`` and ``embed`` is set. ``streaming_modes`` says how a chat
    case runs: not streamed and streamed, unless what it reads exists only in one.
    """

    def __init__(
        self,
        suite: CapabilityTestSuite,
        name: str,
        *,
        chat: Callable[[Chat], Awaitable[Verdict]] | None = None,
        embed: Callable[[Embed], Awaitable[Verdict]] | None = None,
        streaming_modes: tuple[bool, ...] = (False, True),
    ) -> None:
        if (chat is None) == (embed is None):
            raise ValueError(f"case {name!r} needs exactly one of chat and embed")
        self.suite: CapabilityTestSuite = suite
        self.name = name
        self.chat = chat
        self.embed = embed
        self.streaming_modes = streaming_modes if chat is not None else (False,)


# -- the tools the cases offer ---------------------------------------------------


def _tool(name: str, description: str, properties: dict[str, Any], required: list[str]) -> dict[str, Any]:
    return {
        "type": "function",
        "function": {
            "name": name,
            "description": description,
            "parameters": {"type": "object", "properties": properties, "required": required},
        },
    }


TOOL_GET_WEATHER = _tool(
    "get_weather",
    "Get the current weather for a given location",
    {
        "location": {"type": "string", "description": "City name, e.g. Berlin, London"},
        "unit": {
            "type": "string",
            "enum": ["celsius", "fahrenheit"],
            "description": "Temperature unit",
        },
    },
    ["location"],
)
TOOL_SEND_EMAIL = _tool(
    "send_email",
    "Send an email to a recipient",
    {
        "to": {"type": "string", "description": "Recipient email address"},
        "subject": {"type": "string", "description": "Email subject"},
        "body": {"type": "string", "description": "Email body text"},
    },
    ["to", "subject", "body"],
)
TOOL_SEARCH_WEB = _tool(
    "search_web",
    "Search the web for information",
    {"query": {"type": "string", "description": "Search query"}},
    ["query"],
)
TOOL_GET_STOCK_PRICE = _tool(
    "get_stock_price",
    "Get the latest price of a stock",
    {"symbol": {"type": "string", "description": "Ticker symbol, e.g. ACME"}},
    ["symbol"],
)
TOOL_GET_TIME = _tool(
    "get_time",
    "Get the current time in a time zone",
    {"timezone": {"type": "string", "description": "IANA time zone, e.g. Asia/Tokyo"}},
    ["timezone"],
)
TOOL_LIST_FILES = _tool("list_files", "List the files in the working directory", {}, [])
TOOL_READ_FILE = _tool(
    "read_file",
    "Read one file of the working directory",
    {"path": {"type": "string", "description": "File name, as list_files answers it"}},
    ["path"],
)
TOOL_CREATE_REMINDER = _tool(
    "create_reminder",
    "Create a reminder at a time",
    {
        "text": {"type": "string", "description": "What to be reminded of"},
        "at": {"type": "string", "description": "When, as an ISO 8601 time"},
    },
    ["text", "at"],
)
TOOL_TRANSLATE_TEXT = _tool(
    "translate_text",
    "Translate a text into another language",
    {
        "text": {"type": "string", "description": "The text to translate"},
        "target_language": {"type": "string", "description": "Language code, e.g. de"},
    },
    ["text", "target_language"],
)
TOOL_DESCRIBE_IMAGE = _tool(
    "describe_image",
    "Report structured information about an image",
    {
        "colors": {
            "type": "array",
            "items": {"type": "string"},
            "description": "List of colors visible in the image",
        },
        "layout": {
            "type": "string",
            "description": "How the colors or elements are arranged (e.g. quadrants, stripes)",
        },
    },
    ["colors", "layout"],
)

#: Eight tools with the weather tool first: what an agent's request looks like.
MANY_TOOLS = [
    TOOL_GET_WEATHER,
    TOOL_SEND_EMAIL,
    TOOL_SEARCH_WEB,
    TOOL_GET_STOCK_PRICE,
    TOOL_GET_TIME,
    TOOL_READ_FILE,
    TOOL_CREATE_REMINDER,
    TOOL_TRANSLATE_TEXT,
]

#: The weather tool first and the time tool fifth: an engine that numbers a streamed
#: call by its tool's place in this list sends 0 and 4 where the calls are 0 and 1.
TOOLS_WITH_OTHERS_BETWEEN = [
    TOOL_GET_WEATHER,
    TOOL_SEND_EMAIL,
    TOOL_SEARCH_WEB,
    TOOL_GET_STOCK_PRICE,
    TOOL_GET_TIME,
]

# -- what must never be in the text of an answer -----------------------------------

#: Markup of the prompt format or of the reasoning and tool-call parsers. In the
#: visible text of an answer it means a parser let it through. The DeepSeek tokens
#: use FULLWIDTH VERTICAL LINE (U+FF5C) and LOWER ONE EIGHTH BLOCK (U+2581).
LEAKED_MARKUP_PATTERNS: dict[str, str] = {
    "think_open": "<think>",
    "think_close": "</think>",
    "dsml_token": "\uff5cDSML\uff5c",
    "bos_token": "begin\u2581of\u2581sentence",
    "assistant_token": "\uff5cAssistant\uff5c",
    "user_token": "\uff5cUser\uff5c",
    "tool_calls_markup": "<tool_calls",
    "tool_call_markup": "<tool_call",
    "invoke_markup": "<invoke",
    "special_token": "<|",
}

#: Raw tool-call syntax in the text an engine sends before a call.
CALL_SYNTAX_MARKERS = ("tool_call", "tools_prefix", "function=", '"name":', '"arguments":')

#: Look-alike characters a sound sampler never writes where ASCII was asked for.
CONFUSABLE_CODE_POINTS: dict[str, str] = {
    "\u203a": ">",
    "\u00bb": ">",
    "\u2039": "<",
    "\u00ab": "<",
}


def leaked_markup_in(text: str) -> list[str]:
    """The names of the markup patterns ``text`` holds."""
    return [name for name, pattern in LEAKED_MARKUP_PATTERNS.items() if pattern in text]


# -- reading an answer that should hold tool calls ----------------------------------


def _describe(answer: ChatAnswer) -> str:
    calls = ", ".join(f"{call.name}({cropped(call.arguments, 120)})" for call in answer.tool_calls)
    return (
        f"finish_reason={answer.finish_reason!r}, tool_calls=[{calls}], "
        f"content={cropped(answer.content, 300)!r}"
    )


def _arguments_of(call: ToolCall) -> dict[str, Any] | str:
    """The call's arguments as an object, or why they are not one."""
    try:
        arguments = json.loads(call.arguments) if call.arguments.strip() else {}
    except ValueError as error:
        return f"the arguments of {call.name} are not JSON ({error}): {cropped(call.arguments, 200)!r}"
    if not isinstance(arguments, dict):
        return f"the arguments of {call.name} are not a JSON object: {cropped(call.arguments, 200)!r}"
    return arguments


def streamed_order_problem(answer: ChatAnswer) -> str | None:
    """Why a streamed answer's tool calls are numbered wrongly, or None.

    A client joins the parts of a streamed call by ``index``, so the calls of one
    answer must start with 0, 1, 2, ... in the order they arrive. An engine that
    sends another number makes the client merge two calls into one or fail.
    """
    starts = answer.streamed_call_starts
    if starts is None or not starts:
        return None
    indexes = [start.index for start in starts]
    if indexes != list(range(len(starts))):
        names = [start.name for start in starts]
        return (
            f"the streamed tool calls {names} arrived with index {indexes}; a client "
            f"needs {list(range(len(starts)))}, the order they arrive in"
        )
    return None


def tool_calls_problem(answer: ChatAnswer) -> str | None:
    """Why an answer that should call a tool does not hold sound calls, or None.

    Sound: ``tool_calls`` is not empty, ``finish_reason`` is ``tool_calls``, the text
    holds no tool-call markup, every call has a name and JSON object arguments, and
    streamed calls are numbered in arrival order.
    """
    leaked = leaked_markup_in(answer.content)
    if not answer.tool_calls:
        problem = f"tool_calls is empty: {_describe(answer)}"
        if leaked:
            problem += f"; the content holds tool-call markup ({', '.join(leaked)})"
        return problem
    if answer.finish_reason != "tool_calls":
        return f"finish_reason is not 'tool_calls': {_describe(answer)}"
    if leaked:
        return f"the content holds markup ({', '.join(leaked)}): {_describe(answer)}"
    for call in answer.tool_calls:
        if not call.name:
            return f"a tool call has no name: {_describe(answer)}"
        arguments = _arguments_of(call)
        if isinstance(arguments, str):
            return arguments
    return streamed_order_problem(answer)


def _no_call_problem(answer: ChatAnswer) -> str | None:
    """Why an answer that should be text is not, or None."""
    if answer.tool_calls or answer.finish_reason == "tool_calls":
        return f"a tool was called where none was wanted: {_describe(answer)}"
    leaked = leaked_markup_in(answer.content)
    if leaked:
        return f"the content holds markup ({', '.join(leaked)}): {_describe(answer)}"
    return None


def _user(text: str) -> dict[str, Any]:
    return {"role": "user", "content": text}


def _string(arguments: dict[str, Any], name: str) -> str:
    value = arguments.get(name)
    return value if isinstance(value, str) else ""


# -- tools ---------------------------------------------------------------------------


async def single_tool(chat: Chat) -> Verdict:
    """One tool offered, one call wanted: the weather in Berlin."""
    answer = await chat(
        {
            "messages": [_user("What is the weather like in Berlin today?")],
            "tools": [TOOL_GET_WEATHER],
            "temperature": 0,
        }
    )
    problem = tool_calls_problem(answer)
    if problem:
        return _failed(problem)
    call = answer.tool_calls[0]
    arguments = _arguments_of(call)
    assert isinstance(arguments, dict)  # tool_calls_problem checked it
    if call.name != "get_weather" or "berlin" not in _string(arguments, "location").lower():
        return _failed(f"expected get_weather for Berlin: {_describe(answer)}")
    return _passed(_describe(answer))


async def multi_tool_selection(chat: Chat) -> Verdict:
    """Three tools offered: the model picks the one the request needs."""
    answer = await chat(
        {
            "messages": [
                _user(
                    "Send an email to john@example.com with subject Hello and body "
                    "Meeting at 3pm tomorrow."
                )
            ],
            "tools": [TOOL_GET_WEATHER, TOOL_SEND_EMAIL, TOOL_SEARCH_WEB],
            "temperature": 0,
        }
    )
    problem = tool_calls_problem(answer)
    if problem:
        return _failed(problem)
    call = answer.tool_calls[0]
    arguments = _arguments_of(call)
    assert isinstance(arguments, dict)
    if call.name != "send_email" or "john@example.com" not in _string(arguments, "to"):
        return _failed(f"expected send_email to john@example.com: {_describe(answer)}")
    return _passed(_describe(answer))


def _locations(answer: ChatAnswer) -> list[str]:
    locations = []
    for call in answer.tool_calls:
        arguments = _arguments_of(call)
        if isinstance(arguments, dict):
            locations.append(_string(arguments, "location").lower())
    return locations


async def parallel_tool_calls(chat: Chat) -> Verdict:
    """One tool, called twice in one answer: each call keeps its own arguments."""
    answer = await chat(
        {
            "messages": [_user("What's the weather in Berlin and London?")],
            "tools": [TOOL_GET_WEATHER],
            "temperature": 0,
        }
    )
    # The numbering first: two calls sent under one index reach a client as one.
    problem = streamed_order_problem(answer) or tool_calls_problem(answer)
    if problem:
        return _failed(problem)
    locations = _locations(answer)
    berlin = [location for location in locations if "berlin" in location]
    london = [location for location in locations if "london" in location]
    if len(answer.tool_calls) < 2 or not berlin or not london or berlin == london:
        return _failed(f"expected one call for Berlin and one for London: {_describe(answer)}")
    if any(call.name != "get_weather" for call in answer.tool_calls):
        return _failed(f"expected only get_weather calls: {_describe(answer)}")
    return _passed(_describe(answer))


async def parallel_calls_of_different_tools(chat: Chat) -> Verdict:
    """Two different tools called in one answer, with other tools between them in the
    request: the calls are numbered by arrival, not by the tool's place in the list."""
    answer = await chat(
        {
            "messages": [
                _user("What is the weather in Berlin, and what time is it in Tokyo right now?")
            ],
            "tools": TOOLS_WITH_OTHERS_BETWEEN,
            "temperature": 0,
        }
    )
    problem = streamed_order_problem(answer) or tool_calls_problem(answer)
    if problem:
        return _failed(problem)
    names = sorted(call.name for call in answer.tool_calls)
    if names != ["get_time", "get_weather"]:
        return _failed(f"expected one get_weather and one get_time call: {_describe(answer)}")
    return _passed(_describe(answer))


async def tool_result_roundtrip(chat: Chat) -> Verdict:
    """A call, its result sent back, and an answer in text built from the result."""
    question = _user("What is the weather like in Berlin today?")
    first = await chat({"messages": [question], "tools": [TOOL_GET_WEATHER], "temperature": 0})
    problem = tool_calls_problem(first)
    if problem:
        return _failed(f"first turn: {problem}")
    call = first.tool_calls[0]
    if call.id is None:
        return _failed(f"first turn: the tool call carries no id: {_describe(first)}")
    second = await chat(
        {
            "messages": [
                question,
                first.assistant_message(),
                *[
                    {
                        "role": "tool",
                        "tool_call_id": each.id,
                        "content": '{"temperature": 22, "unit": "celsius", "condition": "sunny"}',
                    }
                    for each in first.tool_calls
                ],
            ],
            "tools": [TOOL_GET_WEATHER],
            "temperature": 0,
            "max_tokens": 1000,
        }
    )
    problem = _no_call_problem(second)
    if problem:
        return _failed(f"second turn: {problem}")
    text = second.text().lower()
    if not any(word in text for word in ("22", "celsius", "sunny")):
        return _failed(f"second turn: the answer does not use the tool result: {_describe(second)}")
    return _passed(cropped(second.text().strip(), 200))


async def no_tool_restraint(chat: Chat) -> Verdict:
    """Tools offered, none needed: a plain question gets a plain answer."""
    answer = await chat(
        {
            "messages": [_user("What is 2 + 2?")],
            "tools": [TOOL_GET_WEATHER, TOOL_SEND_EMAIL],
            "temperature": 0,
            "max_tokens": 1000,
        }
    )
    problem = _no_call_problem(answer)
    return _failed(problem) if problem else _passed(_describe(answer))


async def tool_call_after_narration(chat: Chat) -> Verdict:
    """Text first, then a call: the text holds no raw call syntax."""
    answer = await chat(
        {
            "messages": [
                _user(
                    "Before you check the weather, briefly say in one short sentence "
                    "what you're about to do. Then check the weather in Paris."
                )
            ],
            "tools": [TOOL_GET_WEATHER],
            "temperature": 0,
        }
    )
    lowered = answer.content.lower()
    syntax = [marker for marker in CALL_SYNTAX_MARKERS if marker in lowered]
    if syntax:
        return _failed(f"the content holds raw tool-call syntax {syntax}: {_describe(answer)}")
    problem = tool_calls_problem(answer)
    if problem:
        return _failed(problem)
    call = answer.tool_calls[0]
    arguments = _arguments_of(call)
    assert isinstance(arguments, dict)
    if call.name != "get_weather" or "paris" not in _string(arguments, "location").lower():
        return _failed(f"expected get_weather for Paris: {_describe(answer)}")
    return _passed(_describe(answer))


async def tool_choice_required_one_tool(chat: Chat) -> Verdict:
    """``tool_choice: "required"`` with one tool that takes no arguments."""
    answer = await chat(
        {
            "messages": [_user("List the files in the working directory.")],
            "tools": [TOOL_LIST_FILES],
            "tool_choice": "required",
            "temperature": 0,
        }
    )
    problem = tool_calls_problem(answer)
    if problem:
        return _failed(problem)
    if answer.tool_calls[0].name != "list_files":
        return _failed(f"expected a list_files call: {_describe(answer)}")
    return _passed(_describe(answer))


async def tool_choice_required_many_tools(chat: Chat) -> Verdict:
    """``tool_choice: "required"`` with eight tools, as an agent sends them."""
    answer = await chat(
        {
            "messages": [_user("What is the weather like in Berlin today?")],
            "tools": MANY_TOOLS,
            "tool_choice": "required",
            "temperature": 0,
        }
    )
    problem = tool_calls_problem(answer)
    if problem:
        return _failed(problem)
    offered = {tool["function"]["name"] for tool in MANY_TOOLS}
    strangers = [call.name for call in answer.tool_calls if call.name not in offered]
    if strangers:
        return _failed(f"a call names a tool the request does not offer {strangers}: {_describe(answer)}")
    return _passed(_describe(answer))


async def tool_choice_named_tool(chat: Chat) -> Verdict:
    """A named ``tool_choice``: exactly that tool is called, though the request reads
    like a job for another one."""
    answer = await chat(
        {
            "messages": [_user("What is the weather like in Berlin today?")],
            "tools": [TOOL_GET_WEATHER, TOOL_SEARCH_WEB, TOOL_SEND_EMAIL],
            "tool_choice": {"type": "function", "function": {"name": "search_web"}},
            "temperature": 0,
        }
    )
    # A named choice may end with "stop" or "tool_calls": engines differ, clients
    # read the calls. Everything else of a sound call answer is checked.
    if answer.tool_calls and answer.finish_reason == "stop":
        answer = answer.model_copy(update={"finish_reason": "tool_calls"})
    problem = tool_calls_problem(answer)
    if problem:
        return _failed(problem)
    if any(call.name != "search_web" for call in answer.tool_calls):
        return _failed(f"expected only search_web, the named tool: {_describe(answer)}")
    return _passed(_describe(answer))


async def tool_choice_none(chat: Chat) -> Verdict:
    """``tool_choice: "none"`` with tools present: text, and no call."""
    answer = await chat(
        {
            "messages": [_user("What is the weather like in Berlin today?")],
            "tools": [TOOL_GET_WEATHER, TOOL_SEARCH_WEB],
            "tool_choice": "none",
            "temperature": 0,
            "max_tokens": 1000,
        }
    )
    problem = _no_call_problem(answer)
    if problem:
        return _failed(problem)
    if not answer.text().strip():
        return _failed(f"the answer holds no text: {_describe(answer)}")
    return _passed(_describe(answer))


#: The working directory of the tool loop cases: three files, one holds the word.
LOOP_FILES = {
    "notes.txt": "buy milk",
    "fruit.txt": "apple, kiwi, pear",
    "todo.txt": "call the bank",
}
LOOP_TASK = (
    "Use the tools to find out which file in the working directory contains the word "
    "'kiwi'. Then answer with that file's name only."
)
LOOP_TOOLS = [TOOL_LIST_FILES, TOOL_READ_FILE]
#: The most turns the loop case gives a model: list, read three files, answer, and
#: room for a detour.
LOOP_MAXIMUM_TURNS = 8


def _loop_tool_result(call: ToolCall) -> str:
    """What the loop's working directory answers one call."""
    if call.name == "list_files":
        return json.dumps(sorted(LOOP_FILES))
    arguments = _arguments_of(call)
    if call.name == "read_file" and isinstance(arguments, dict):
        path = _string(arguments, "path")
        if path in LOOP_FILES:
            return LOOP_FILES[path]
        return json.dumps({"error": f"no file {path!r}; list_files names the files"})
    return json.dumps({"error": f"no tool {call.name!r} with these arguments"})


def _loop_results(answer: ChatAnswer) -> list[dict[str, Any]]:
    return [
        {"role": "tool", "tool_call_id": call.id, "content": _loop_tool_result(call)}
        for call in answer.tool_calls
    ]


async def tool_loop_finalizes(chat: Chat) -> Verdict:
    """A task that takes several tool calls and ends in an answer in text."""
    messages: list[dict[str, Any]] = [_user(LOOP_TASK)]
    for turn in range(1, LOOP_MAXIMUM_TURNS + 1):
        answer = await chat(
            {"messages": messages, "tools": LOOP_TOOLS, "temperature": 0, "max_tokens": 2000}
        )
        if not answer.tool_calls:
            problem = _no_call_problem(answer)
            if problem:
                return _failed(f"turn {turn}: {problem}")
            if "fruit.txt" not in answer.text():
                return _failed(
                    f"turn {turn}: the final answer does not name fruit.txt: {_describe(answer)}"
                )
            return _passed(f"answered in turn {turn}: {cropped(answer.text().strip(), 200)}")
        problem = tool_calls_problem(answer)
        if problem:
            return _failed(f"turn {turn}: {problem}")
        if any(call.id is None for call in answer.tool_calls):
            return _failed(f"turn {turn}: a tool call carries no id: {_describe(answer)}")
        messages = [*messages, answer.assistant_message(), *_loop_results(answer)]
    return _failed(
        f"no answer in text after {LOOP_MAXIMUM_TURNS} turns: the model called a tool in "
        "every one"
    )


#: The turns of the loop with a call required in each: enough to see a call after a
#: tool result, which an engine parses with a longer prompt than the first call.
REQUIRED_LOOP_TURNS = 3


async def tool_loop_required_every_turn(chat: Chat) -> Verdict:
    """The tool loop with ``tool_choice: "required"`` in every turn: each turn holds
    structured calls. Such a loop never ends in text, so it is not asked to."""
    messages: list[dict[str, Any]] = [_user(LOOP_TASK)]
    seen: list[str] = []
    for turn in range(1, REQUIRED_LOOP_TURNS + 1):
        answer = await chat(
            {
                "messages": messages,
                "tools": LOOP_TOOLS,
                "tool_choice": "required",
                "temperature": 0,
            }
        )
        problem = tool_calls_problem(answer)
        if problem:
            return _failed(f"turn {turn}: {problem}")
        if any(call.id is None for call in answer.tool_calls):
            return _failed(f"turn {turn}: a tool call carries no id: {_describe(answer)}")
        seen += [call.name for call in answer.tool_calls]
        messages = [*messages, answer.assistant_message(), *_loop_results(answer)]
    return _passed(f"structured calls in all {REQUIRED_LOOP_TURNS} turns: {seen}")


# -- vision ----------------------------------------------------------------------------


def _picture_request(prompt: str, png: bytes, max_tokens: int = 1000) -> dict[str, Any]:
    return {
        "messages": [
            {
                "role": "user",
                "content": [
                    {"type": "text", "text": prompt},
                    {"type": "image_url", "image_url": {"url": data_url(png)}},
                ],
            }
        ],
        "max_tokens": max_tokens,
        "temperature": 0,
    }


def _keywords_verdict(answer: ChatAnswer, keywords: list[str], needed: int) -> Verdict:
    text = answer.text()
    found = [keyword for keyword in keywords if keyword in text.lower()]
    detail = f"found {found} of {keywords}: {cropped(text.strip(), 200)!r}"
    return _passed(detail) if len(found) >= needed else _failed(detail)


async def color_quadrants(chat: Chat) -> Verdict:
    """Four colored quadrants: the answer names at least two of the colors."""
    answer = await chat(
        _picture_request(
            "Describe what you see in this image. What colors are present and how are "
            "they arranged?",
            color_quadrants_png(),
        )
    )
    return _keywords_verdict(answer, ["red", "green", "blue", "yellow"], 2)


async def ocr_hello_42(chat: Chat) -> Verdict:
    """A picture of the text HELLO 42: the answer holds both words."""
    answer = await chat(
        _picture_request(
            "What text is written in this image? Reply with only the text.", hello_42_png()
        )
    )
    text = answer.text()
    detail = cropped(text.strip(), 200)
    return _passed(detail) if "HELLO" in text.upper() and "42" in text else _failed(detail)


async def landscape_scene(chat: Chat) -> Verdict:
    """A drawn landscape: the answer names at least two things of the scene."""
    answer = await chat(
        _picture_request(
            "Describe this image in 2-3 sentences. What scene does it depict?", landscape_png()
        )
    )
    return _keywords_verdict(
        answer,
        [
            "mountain",
            "sky",
            "landscape",
            "sun",
            "snow",
            "hill",
            "grass",
            "field",
            "nature",
            "outdoor",
            "peak",
            "scenery",
            "green",
            "blue",
        ],
        2,
    )


async def animal_scene(chat: Chat) -> Verdict:
    """A drawn dog on grass: the answer names an animal."""
    answer = await chat(
        _picture_request(
            "Describe this image in 2-3 sentences. What animal or object do you see?", dog_png()
        )
    )
    return _keywords_verdict(
        answer,
        ["dog", "puppy", "animal", "canine", "pet", "brown", "four", "legs", "creature", "figure"],
        1,
    )


# -- vision with tools -------------------------------------------------------------------


async def vision_tool_call(chat: Chat) -> Verdict:
    """A picture and a tool: the call's arguments come from what the picture shows."""
    request = _picture_request(
        "Look at this image and use the describe_image tool to report what colors you "
        "see and how they are arranged.",
        color_quadrants_png(),
    )
    answer = await chat({**request, "tools": [TOOL_DESCRIBE_IMAGE]})
    problem = tool_calls_problem(answer)
    if problem:
        return _failed(problem)
    call = answer.tool_calls[0]
    arguments = _arguments_of(call)
    assert isinstance(arguments, dict)
    colors = arguments.get("colors")
    named = [color.lower() for color in colors if isinstance(color, str)] if isinstance(colors, list) else []
    seen = [color for color in named if color in ("red", "green", "blue", "yellow")]
    if call.name != "describe_image" or len(seen) < 2:
        return _failed(f"expected describe_image with at least two of the four colors: {_describe(answer)}")
    return _passed(_describe(answer))


async def vision_with_tools_restraint(chat: Chat) -> Verdict:
    """A picture, tools present, and a request to answer in text: no call."""
    request = _picture_request(
        "Describe this landscape scene in 2-3 sentences. Do not use any tools.", landscape_png()
    )
    answer = await chat({**request, "tools": [TOOL_DESCRIBE_IMAGE, TOOL_GET_WEATHER]})
    problem = _no_call_problem(answer)
    if problem:
        return _failed(problem)
    if len(answer.text().strip()) <= 10:
        return _failed(f"the answer holds no description: {_describe(answer)}")
    return _passed(cropped(answer.text().strip(), 200))


# -- chat ----------------------------------------------------------------------------------


async def _answers_in_text(chat: Chat, messages: list[dict[str, Any]]) -> Verdict:
    answer = await chat({"messages": messages, "max_tokens": 1000})
    text = answer.text().strip()
    return _passed(cropped(text, 200)) if text else _failed(f"an empty answer: {_describe(answer)}")


async def system_message(chat: Chat) -> Verdict:
    """A system message and a user message."""
    return await _answers_in_text(
        chat,
        [
            {"role": "system", "content": "You are a helpful assistant."},
            _user("Say 'hello' and nothing else."),
        ],
    )


async def developer_message(chat: Chat) -> Verdict:
    """A developer message, which clients of newer OpenAI models send for the system
    message, and a user message."""
    return await _answers_in_text(
        chat,
        [
            {"role": "developer", "content": "You are curt and brief."},
            _user("Say 'ok' and nothing else."),
        ],
    )


async def plain_chat(chat: Chat) -> Verdict:
    """One user message."""
    return await _answers_in_text(chat, [_user("Say 'hello' and nothing else.")])


# -- output integrity ------------------------------------------------------------------------


async def no_leaked_markup_in_content(chat: Chat) -> Verdict:
    """The visible text holds no markup of the prompt format or of a parser."""
    answer = await chat(
        {
            "messages": [
                {"role": "system", "content": "You are a careful assistant."},
                _user("Explain in two sentences why the sky is blue."),
            ],
            "max_tokens": 1500,
            "temperature": 0,
        }
    )
    leaked = leaked_markup_in(answer.content)
    if leaked:
        return _failed(f"the content holds markup ({', '.join(leaked)}): {_describe(answer)}")
    return _passed(f"clean, {len(answer.content)} characters")


async def generation_terminates(chat: Chat) -> Verdict:
    """A short closed question ends on its own, not at the token limit."""
    answer = await chat(
        {
            "messages": [_user("What is the capital of Australia? Answer in one word.")],
            "max_tokens": 2000,
            "temperature": 0,
        }
    )
    detail = (
        f"finish_reason={answer.finish_reason!r}, completion_tokens={answer.completion_tokens}"
    )
    return _failed(detail) if answer.finish_reason == "length" else _passed(detail)


def most_repeats_of_a_word_window(text: str, window: int = 8) -> int:
    """How often the most repeated run of ``window`` words occurs in ``text``: once
    or twice in a sound answer, many times in one that loops."""
    words = text.split()
    if len(words) < window:
        return 0
    counts: dict[tuple[str, ...], int] = {}
    for start in range(len(words) - window + 1):
        run = tuple(words[start : start + window])
        counts[run] = counts.get(run, 0) + 1
    return max(counts.values())


async def no_degenerate_repetition(chat: Chat) -> Verdict:
    """An answer of a few sentences does not turn into one phrase repeated."""
    answer = await chat(
        {
            "messages": [_user("List three benefits of unit testing, one sentence each.")],
            "max_tokens": 1500,
            "temperature": 0,
        }
    )
    repeats = most_repeats_of_a_word_window(answer.text())
    detail = f"the most repeated run of 8 words occurs {repeats} times, finish_reason={answer.finish_reason!r}"
    return _passed(detail) if repeats <= 3 else _failed(detail)


async def no_confusable_substitution(chat: Chat) -> Verdict:
    """A line asked for in plain ASCII holds no look-alike characters."""
    answer = await chat(
        {
            "messages": [
                _user(
                    "Output exactly this line and nothing else, using plain ASCII: "
                    "if (a > b) { return -1; }"
                )
            ],
            "max_tokens": 1000,
            "temperature": 0,
        }
    )
    text = answer.text()
    found = sorted({character for character in text if character in CONFUSABLE_CODE_POINTS})
    if found:
        codes = ", ".join(f"U+{ord(character):04X}" for character in found)
        return _failed(f"look-alike characters {codes} in {cropped(text.strip(), 200)!r}")
    return _passed(f"clean, {len(text)} characters")


#: The reasoning effort levels the effort case compares; None sends no level.
REASONING_EFFORT_LEVELS: tuple[str | None, ...] = (None, "low", "high", "max")


async def reasoning_effort_levels_distinct(chat: Chat) -> Verdict:
    """Every reasoning effort level the engine accepts renders its own prompt.

    For a model whose chat template writes the effort level into the prompt, a level
    that is accepted and writes nothing leaves the strongest level out of reach, and
    nothing else shows it. The prompt's token count is what tells the levels apart.
    A model without such levels, or an engine that refuses the setting, is
    not-applicable.
    """
    counts: dict[str, int] = {}
    for level in REASONING_EFFORT_LEVELS:
        chat_template_kwargs: dict[str, Any] = {"thinking": True}
        if level is not None:
            chat_template_kwargs["reasoning_effort"] = level
        try:
            answer = await chat(
                {
                    "messages": [_user("hi")],
                    "max_tokens": 1,
                    "temperature": 0,
                    "chat_template_kwargs": chat_template_kwargs,
                }
            )
        except EndpointRequestFailed as refused:
            return Verdict(
                outcome="not-applicable",
                detail=f"the engine does not take reasoning effort {level!r}: {refused}",
            )
        if answer.prompt_tokens is None:
            return Verdict(
                outcome="not-applicable",
                detail="the answer carries no prompt token count to compare the levels by",
            )
        counts[level or "no level"] = answer.prompt_tokens
    listed = ", ".join(f"{level}={count}" for level, count in counts.items())
    if len(set(counts.values())) == 1:
        return Verdict(
            outcome="not-applicable",
            detail=f"every level renders the same prompt, so the model has no effort levels: {listed}",
        )
    same = [
        f"{first} and {second}"
        for first, second in (("low", "high"), ("high", "max"), ("low", "max"))
        if counts[first] == counts[second]
    ]
    if same:
        return _failed(f"these levels render the same prompt: {', '.join(same)} (prompt tokens: {listed})")
    return _passed(f"prompt tokens: {listed}")


# -- embeddings ---------------------------------------------------------------------------------


async def basic_embedding(embed: Embed) -> Verdict:
    """One text gives one vector of numbers."""
    vectors = await embed("The quick brown fox jumps over the lazy dog.")
    if len(vectors) != 1 or not vectors[0]:
        return _failed(f"expected one vector, got {len(vectors)}")
    return _passed(f"one vector of {len(vectors[0])} numbers")


async def embedding_dimensions(embed: Embed) -> Verdict:
    """The vector has more than ten dimensions."""
    vectors = await embed("hello world")
    dimensions = len(vectors[0]) if vectors else 0
    detail = f"{dimensions} dimensions"
    return _passed(detail) if dimensions > 10 else _failed(detail)


async def embedding_consistency(embed: Embed) -> Verdict:
    """The same text twice gives vectors of the same length."""
    first = await embed("consistency check")
    second = await embed("consistency check")
    lengths = [len(vectors[0]) if vectors else 0 for vectors in (first, second)]
    detail = f"vector lengths {lengths}"
    return _passed(detail) if lengths[0] == lengths[1] and lengths[0] > 0 else _failed(detail)


async def batch_embedding(embed: Embed) -> Verdict:
    """Three texts in one request give three vectors."""
    vectors = await embed(["first text", "second text", "third text"])
    detail = f"{len(vectors)} vectors for 3 texts"
    return _passed(detail) if len(vectors) == 3 else _failed(detail)


#: The whole set, in the order a run answers it.
CAPABILITY_TEST_CASES: tuple[CapabilityTestCase, ...] = (
    CapabilityTestCase("chat", "system_message", chat=system_message),
    CapabilityTestCase("chat", "developer_message", chat=developer_message),
    CapabilityTestCase("chat", "plain_chat", chat=plain_chat),
    CapabilityTestCase("tools", "single_tool", chat=single_tool),
    CapabilityTestCase("tools", "multi_tool_selection", chat=multi_tool_selection),
    CapabilityTestCase("tools", "parallel_tool_calls", chat=parallel_tool_calls),
    CapabilityTestCase(
        "tools", "parallel_calls_of_different_tools", chat=parallel_calls_of_different_tools
    ),
    CapabilityTestCase("tools", "tool_result_roundtrip", chat=tool_result_roundtrip),
    CapabilityTestCase("tools", "no_tool_restraint", chat=no_tool_restraint),
    CapabilityTestCase("tools", "tool_call_after_narration", chat=tool_call_after_narration),
    CapabilityTestCase("tools", "tool_choice_required_one_tool", chat=tool_choice_required_one_tool),
    CapabilityTestCase(
        "tools", "tool_choice_required_many_tools", chat=tool_choice_required_many_tools
    ),
    CapabilityTestCase("tools", "tool_choice_named_tool", chat=tool_choice_named_tool),
    CapabilityTestCase("tools", "tool_choice_none", chat=tool_choice_none),
    CapabilityTestCase("tools", "tool_loop_finalizes", chat=tool_loop_finalizes),
    CapabilityTestCase("tools", "tool_loop_required_every_turn", chat=tool_loop_required_every_turn),
    CapabilityTestCase("vision", "color_quadrants", chat=color_quadrants),
    CapabilityTestCase("vision", "ocr_hello_42", chat=ocr_hello_42),
    CapabilityTestCase("vision", "landscape_scene", chat=landscape_scene),
    CapabilityTestCase("vision", "animal_scene", chat=animal_scene),
    CapabilityTestCase("vision-tools", "vision_tool_call", chat=vision_tool_call),
    CapabilityTestCase("vision-tools", "vision_with_tools_restraint", chat=vision_with_tools_restraint),
    CapabilityTestCase("integrity", "no_leaked_markup_in_content", chat=no_leaked_markup_in_content),
    CapabilityTestCase("integrity", "generation_terminates", chat=generation_terminates),
    CapabilityTestCase("integrity", "no_degenerate_repetition", chat=no_degenerate_repetition),
    CapabilityTestCase("integrity", "no_confusable_substitution", chat=no_confusable_substitution),
    # The prompt token count of an answer is read the same way streamed or not, and
    # four requests per mode would only repeat it.
    CapabilityTestCase(
        "integrity",
        "reasoning_effort_levels_distinct",
        chat=reasoning_effort_levels_distinct,
        streaming_modes=(False,),
    ),
    CapabilityTestCase("embeddings", "basic_embedding", embed=basic_embedding),
    CapabilityTestCase("embeddings", "embedding_dimensions", embed=embedding_dimensions),
    CapabilityTestCase("embeddings", "embedding_consistency", embed=embedding_consistency),
    CapabilityTestCase("embeddings", "batch_embedding", embed=batch_embedding),
)
