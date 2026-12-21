"""A fake engine behind an OpenAI-compatible endpoint, for the capability tests' own tests.

``FakeEngine`` answers ``POST /v1/chat/completions`` and ``POST /v1/embeddings`` the
way a sound engine answers the capability test cases, streamed or whole. Each defect a
case exists to catch is one switch of ``FakeEngine``: a test turns one on and names the
case that must then fail. The fake reads the request the way an engine does (the last
user message, the tools, ``tool_choice``), never the case's name, so a case that sends
a different request than it means to is caught too.
"""

from __future__ import annotations

import json
from typing import Any

import httpx

#: The DeepSeek DSML markup an engine leaks when its tool-call parser misses a call:
#: FULLWIDTH VERTICAL LINE around "DSML", as the model writes it.
DSML_INVOKE = '<\uff5cDSML\uff5c invoke name="list_files">[]</\uff5cDSML\uff5c invoke>'


def _call(name: str, arguments: dict[str, Any]) -> dict[str, Any]:
    return {"name": name, "arguments": json.dumps(arguments)}


class FakeEngine:
    """One engine. Every switch is off for a sound engine."""

    def __init__(self) -> None:
        #: ``tool_choice: "required"`` answers the call as markup in ``content`` with
        #: no ``tool_calls`` and ``finish_reason: "stop"``.
        self.required_leaks_markup = False
        #: A streamed call's ``index`` is the tool's position in the request's
        #: ``tools`` list, not the call's position in the answer.
        self.streamed_index_is_tool_position = False
        #: ``tool_choice: "none"`` is ignored: the engine calls a tool anyway.
        self.ignores_tool_choice_none = False
        #: A named ``tool_choice`` is ignored: the engine picks the tool itself.
        self.ignores_named_tool_choice = False
        #: Text before a tool call carries the raw call syntax.
        self.narration_leaks_call_syntax = False
        #: The engine never answers a tool loop in text: it calls a tool every turn.
        self.never_finalizes = False
        #: The engine answers every image the same way, as if it saw nothing.
        self.blind = False
        #: Plain answers carry think tags in ``content``.
        self.leaks_think_tags = False
        #: Answers stop at the token limit instead of on their own.
        self.runs_to_the_token_limit = False
        #: Every reasoning effort level renders the same prompt but one.
        self.effort_levels_collide = False
        #: The engine refuses the reasoning effort setting.
        self.refuses_reasoning_effort = False
        #: Embeddings of a batch come back as one vector.
        self.batch_answers_one_vector = False
        #: Every chat request is refused with this status and body.
        self.refusal: tuple[int, str] | None = None
        self.requests: list[dict[str, Any]] = []

    # -- the transport ------------------------------------------------------

    def transport(self) -> httpx.MockTransport:
        return httpx.MockTransport(self._handle)

    def _handle(self, request: httpx.Request) -> httpx.Response:
        body = json.loads(request.content)
        self.requests.append({"path": request.url.path, "headers": dict(request.headers), **body})
        if request.url.path == "/v1/embeddings":
            return self._embeddings(body)
        if self.refusal is not None:
            return httpx.Response(self.refusal[0], text=self.refusal[1])
        if self.refuses_reasoning_effort and "reasoning_effort" in (
            body.get("chat_template_kwargs") or {}
        ):
            return httpx.Response(400, json={"error": {"message": "reasoning_effort is not known"}})
        message, finish_reason = self._answer(body)
        usage = {"prompt_tokens": self._prompt_tokens(body), "completion_tokens": 7}
        if body.get("stream"):
            return httpx.Response(
                200,
                headers={"content-type": "text/event-stream"},
                text=self._stream(body, message, finish_reason),
            )
        return httpx.Response(
            200,
            json={
                "choices": [{"index": 0, "message": message, "finish_reason": finish_reason}],
                "usage": usage,
            },
        )

    # -- embeddings ---------------------------------------------------------

    def _embeddings(self, body: dict[str, Any]) -> httpx.Response:
        inputs = body["input"] if isinstance(body["input"], list) else [body["input"]]
        if self.batch_answers_one_vector:
            inputs = inputs[:1]
        data = [
            {"index": index, "embedding": [float(len(text)), 0.5] + [0.25] * 30}
            for index, text in enumerate(inputs)
        ]
        return httpx.Response(200, json={"data": data})

    # -- chat ---------------------------------------------------------------

    def _prompt_tokens(self, body: dict[str, Any]) -> int:
        effort = (body.get("chat_template_kwargs") or {}).get("reasoning_effort")
        by_effort = {None: 10, "low": 14, "high": 18, "max": 22}
        if self.effort_levels_collide and effort == "max":
            effort = "high"
        return by_effort[effort]

    def _answer(self, body: dict[str, Any]) -> tuple[dict[str, Any], str]:
        messages = body["messages"]
        tools = [tool["function"]["name"] for tool in body.get("tools") or []]
        tool_choice = body.get("tool_choice", "auto")
        user_text, has_image = _last_user(messages)
        tool_results = [m for m in messages if m["role"] == "tool"]

        if tools and tool_choice == "none" and not self.ignores_tool_choice_none:
            return self._text("It is sunny in Berlin, I assume."), "stop"

        if isinstance(tool_choice, dict) and not self.ignores_named_tool_choice:
            name = tool_choice["function"]["name"]
            return self._calls(tools, [_call(name, _arguments_for(name, user_text))])

        if tools and tool_choice == "required" and self.required_leaks_markup:
            return {"role": "assistant", "content": DSML_INVOKE}, "stop"

        calls = self._wanted_calls(tools, user_text, has_image, tool_results)
        if calls:
            content = ""
            if "Before you check the weather" in user_text:
                content = "I will check the weather in Paris."
                if self.narration_leaks_call_syntax:
                    content += ' <|tool_call|>{"name": "get_weather"}'
            return self._calls(tools, calls, content)
        if tools and tool_choice == "required":
            # Forced to call: a tool the request offers, with arguments it accepts.
            return self._calls(tools, [_call(tools[0], _arguments_for(tools[0], user_text))])
        return self._text(self._plain_text(user_text, has_image, tool_results)), (
            "length" if self.runs_to_the_token_limit else "stop"
        )

    def _wanted_calls(
        self,
        tools: list[str],
        user_text: str,
        has_image: bool,
        tool_results: list[dict[str, Any]],
    ) -> list[dict[str, Any]]:
        if not tools:
            return []
        if "read_file" in tools and "kiwi" in user_text:
            if self.never_finalizes:
                return [_call("list_files", {})]
            if not tool_results:
                return [_call("list_files", {})]
            read = len(tool_results) - 1
            names = ["notes.txt", "fruit.txt", "todo.txt"]
            if any("kiwi" in result["content"] for result in tool_results):
                return []
            if read < len(names):
                return [_call("read_file", {"path": names[read]})]
            return []
        if tool_results:
            return []
        if "Do not use any tools" in user_text or "2 + 2" in user_text:
            return []
        if "describe_image" in tools and has_image:
            colors = [] if self.blind else ["red", "green", "blue", "yellow"]
            return [_call("describe_image", {"colors": colors, "layout": "quadrants"})]
        if "Send an email" in user_text:
            return [_call("send_email", _arguments_for("send_email", user_text))]
        if "Berlin and London" in user_text:
            return [
                _call("get_weather", {"location": "Berlin"}),
                _call("get_weather", {"location": "London"}),
            ]
        if "Berlin" in user_text and "Tokyo" in user_text:
            return [
                _call("get_weather", {"location": "Berlin"}),
                _call("get_time", {"timezone": "Asia/Tokyo"}),
            ]
        if "weather" in user_text:
            city = "Paris" if "Paris" in user_text else "Berlin"
            return [_call("get_weather", {"location": city})]
        if "list the files" in user_text.lower() and "list_files" in tools:
            return [_call("list_files", {})]
        return []

    def _plain_text(
        self, user_text: str, has_image: bool, tool_results: list[dict[str, Any]]
    ) -> str:
        if tool_results and any("kiwi" in result["content"] for result in tool_results):
            return "fruit.txt"
        if tool_results:
            return "It is 22 degrees celsius and sunny in Berlin."
        if has_image:
            if self.blind:
                return "I cannot tell."
            if "text is written" in user_text:
                return "HELLO 42"
            if "colors" in user_text:
                return "Four quadrants: red, green, blue and yellow."
            if "animal" in user_text:
                return "A brown dog standing on grass."
            return "A mountain under a blue sky with a sun over green grass."
        if "plain ASCII" in user_text:
            return "if (a > b) { return -1; }"
        if "capital of Australia" in user_text:
            return "Canberra"
        if "2 + 2" in user_text:
            return "4"
        if "unit testing" in user_text:
            return "It finds defects early. It documents behaviour. It makes changes safe."
        return "hello"

    def _text(self, text: str) -> dict[str, Any]:
        if self.leaks_think_tags:
            text = f"<think>thinking</think>{text}"
        return {"role": "assistant", "content": text}

    def _calls(
        self, tools: list[str], calls: list[dict[str, Any]], content: str = ""
    ) -> tuple[dict[str, Any], str]:
        tool_calls = [
            {
                "id": f"call_{position}",
                "type": "function",
                "function": call,
                # Read only by the streamed answer: the index this engine sends.
                "_stream_index": (
                    tools.index(call["name"])
                    if self.streamed_index_is_tool_position
                    else position
                ),
            }
            for position, call in enumerate(calls)
        ]
        return {"role": "assistant", "content": content, "tool_calls": tool_calls}, "tool_calls"

    # -- the stream ---------------------------------------------------------

    def _stream(self, body: dict[str, Any], message: dict[str, Any], finish_reason: str) -> str:
        chunks: list[dict[str, Any]] = [{"role": "assistant"}]
        content = message.get("content") or ""
        if content:
            middle = len(content) // 2
            chunks += [{"content": content[:middle]}, {"content": content[middle:]}]
        for tool_call in message.get("tool_calls") or []:
            arguments = tool_call["function"]["arguments"]
            middle = len(arguments) // 2
            index = tool_call["_stream_index"]
            chunks.append(
                {
                    "tool_calls": [
                        {
                            "index": index,
                            "id": tool_call["id"],
                            "type": "function",
                            "function": {"name": tool_call["function"]["name"], "arguments": ""},
                        }
                    ]
                }
            )
            for part in (arguments[:middle], arguments[middle:]):
                chunks.append({"tool_calls": [{"index": index, "function": {"arguments": part}}]})
        lines = [
            "data: " + json.dumps({"choices": [{"index": 0, "delta": delta}]}) for delta in chunks
        ]
        lines.append(
            "data: "
            + json.dumps({"choices": [{"index": 0, "delta": {}, "finish_reason": finish_reason}]})
        )
        if (body.get("stream_options") or {}).get("include_usage"):
            usage = {"prompt_tokens": self._prompt_tokens(body), "completion_tokens": 7}
            lines.append("data: " + json.dumps({"choices": [], "usage": usage}))
        lines.append("data: [DONE]")
        return "\n\n".join(lines) + "\n\n"


def _last_user(messages: list[dict[str, Any]]) -> tuple[str, bool]:
    """The last user message's text, and whether it carries an image."""
    for message in reversed(messages):
        if message["role"] != "user":
            continue
        content = message["content"]
        if isinstance(content, str):
            return content, False
        text = " ".join(part["text"] for part in content if part["type"] == "text")
        return text, any(part["type"] == "image_url" for part in content)
    return "", False


def _arguments_for(name: str, user_text: str) -> dict[str, Any]:
    """Arguments a sound engine writes for a tool it is made to call."""
    if name == "get_weather":
        return {"location": "Paris" if "Paris" in user_text else "Berlin"}
    if name == "send_email":
        return {"to": "john@example.com", "subject": "Hello", "body": "Meeting at 3pm tomorrow."}
    if name == "search_web":
        return {"query": "weather Berlin"}
    if name == "get_time":
        return {"timezone": "Asia/Tokyo"}
    if name == "read_file":
        return {"path": "notes.txt"}
    return {}
