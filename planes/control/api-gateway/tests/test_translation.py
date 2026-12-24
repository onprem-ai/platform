"""The pure translation functions.

Every test here pins a mapping the translation needs, and the docstrings say what breaks
when the mapping is wrong. Nothing in this file touches the
network, the app, or the tunnel: these are the mappings, pinned.
"""

import json

import pytest

from api_gateway.api_translation.anthropic_types import (
    AnthropicContent,
    AnthropicMessage,
    AnthropicMessagesRequest,
    AnthropicSystem,
    anthropic_event_wire,
)
from api_gateway.api_translation.openai_types import (
    OpenAiChatResponse,
    OpenAiStreamChunk,
)
from api_gateway.api_translation.sse import (
    OPENAI_DONE_SENTINEL,
    SseParser,
    data_frame,
    keep_alive_frame,
    named_frame,
    openai_done_frame,
)
from api_gateway.api_translation.translate import (
    OpenAiToAnthropicStreamState,
    anthropic_finish_events,
    anthropic_request_to_openai,
    inject_stream_usage,
    openai_chunk_to_anthropic_events,
    openai_response_to_anthropic,
    parse_openai_stream_chunk,
    translate_openai_finish_reason,
)


def messages_request(**overrides: object) -> AnthropicMessagesRequest:
    payload = {
        "model": "claude-3-opus",
        "messages": [{"role": "user", "content": "Hello"}],
        "max_tokens": 1024,
    }
    payload.update(overrides)
    return AnthropicMessagesRequest.model_validate(payload)


# --- Requests: Anthropic in, OpenAI out -----------------------------------------------


def test_a_simple_request_translates_field_for_field() -> None:
    request = messages_request(temperature=0.7)

    translated = anthropic_request_to_openai(request)

    assert translated.model == "claude-3-opus"
    assert [(message.role, message.content) for message in translated.messages] == [
        ("user", "Hello")
    ]
    assert translated.max_tokens == 1024
    assert translated.temperature == 0.7
    assert translated.stream is False


def test_the_model_name_is_the_clients_own_and_is_not_rewritten() -> None:
    """One rule, not two: the engine sees the name the client sent, exactly as the
    passthrough paths promise. A deploy profile whose engine was not served under its
    routing label gets the engine's own rejection, surfaced -- never a silent rewrite."""
    translated = anthropic_request_to_openai(messages_request())

    assert translated.model == "claude-3-opus"


def test_a_system_prompt_becomes_the_first_message() -> None:
    translated = anthropic_request_to_openai(messages_request(system="You are terse."))

    assert translated.messages[0].role == "system"
    assert translated.messages[0].content == "You are terse."
    assert translated.messages[1].role == "user"


def test_system_content_blocks_join_with_a_blank_line() -> None:
    """Anthropic renders block systems with a paragraph break; joining without one would
    run two prompts together and change what the model reads."""
    system = AnthropicSystem.model_validate(
        [
            {"type": "text", "text": "You are terse."},
            {"type": "text", "text": "No markdown.", "cache_control": {"type": "ephemeral"}},
        ]
    )

    translated = anthropic_request_to_openai(messages_request(system=system))

    assert translated.messages[0].content == "You are terse.\n\nNo markdown."


def test_text_and_image_blocks_become_multipart_content() -> None:
    request = messages_request(
        messages=[
            {
                "role": "user",
                "content": [
                    {"type": "text", "text": "What is in this image?"},
                    {
                        "type": "image",
                        "source": {"type": "base64", "media_type": "image/png", "data": "AAAA"},
                    },
                ],
            }
        ]
    )

    translated = anthropic_request_to_openai(request)

    content = translated.messages[0].content
    assert isinstance(content, list)
    assert content[0].model_dump() == {"type": "text", "text": "What is in this image?"}
    assert content[1].model_dump() == {
        "type": "image_url",
        "image_url": {"url": "data:image/png;base64,AAAA"},
    }


def test_a_single_text_part_is_unwrapped_to_a_plain_string() -> None:
    """A plain string is the one content shape every engine accepts without question."""
    request = messages_request(
        messages=[{"role": "user", "content": [{"type": "text", "text": "Hello"}]}]
    )

    translated = anthropic_request_to_openai(request)

    assert translated.messages[0].content == "Hello"


def test_a_tool_use_becomes_a_tool_call_on_the_assistant_message() -> None:
    request = messages_request(
        messages=[
            {
                "role": "assistant",
                "content": [
                    {"type": "text", "text": "Let me look."},
                    {"type": "tool_use", "id": "toolu_1", "name": "search", "input": {"q": "news"}},
                ],
            }
        ]
    )

    translated = anthropic_request_to_openai(request)

    message = translated.messages[0]
    assert message.role == "assistant"
    assert message.content == "Let me look."
    assert message.tool_calls is not None
    (tool_call,) = message.tool_calls
    assert tool_call.id == "toolu_1"
    assert tool_call.function.name == "search"
    assert json.loads(tool_call.function.arguments) == {"q": "news"}


def test_a_tool_result_becomes_its_own_tool_message_keyed_by_the_call_id() -> None:
    """OpenAI has no way to express a tool result inside an assistant turn; losing the
    tool_call_id link is how a model stops being able to answer about its own output."""
    request = messages_request(
        messages=[
            {
                "role": "user",
                "content": [
                    {
                        "type": "tool_result",
                        "tool_use_id": "toolu_1",
                        "content": [{"type": "text", "text": "three results"}],
                    }
                ],
            }
        ]
    )

    translated = anthropic_request_to_openai(request)

    (message,) = translated.messages
    assert message.role == "tool"
    assert message.content == "three results"
    assert message.tool_call_id == "toolu_1"


def test_tools_and_every_tool_choice_mode_translate() -> None:
    request = messages_request(
        tools=[
            {
                "name": "search",
                "description": "Search the web",
                "input_schema": {"type": "object", "properties": {"q": {"type": "string"}}},
            }
        ],
        tool_choice={"type": "any"},
    )

    translated = anthropic_request_to_openai(request)

    assert translated.tools is not None
    assert translated.tools[0].function.name == "search"
    assert translated.tools[0].function.parameters == {
        "type": "object",
        "properties": {"q": {"type": "string"}},
    }
    assert translated.tool_choice == "required"

    auto = anthropic_request_to_openai(messages_request(tool_choice={"type": "auto"}))
    assert auto.tool_choice == "auto"

    named = anthropic_request_to_openai(
        messages_request(tool_choice={"type": "tool", "name": "search"})
    )
    assert named.tool_choice is not None
    assert named.tool_choice.model_dump() == {
        "type": "function",
        "function": {"name": "search"},
    }


def test_sampling_and_stopping_fields_translate() -> None:
    translated = anthropic_request_to_openai(
        messages_request(temperature=0.3, top_p=0.9, stop_sequences=["STOP", "END"])
    )

    assert translated.temperature == 0.3
    assert translated.top_p == 0.9
    assert translated.stop == ["STOP", "END"]


def test_max_tokens_is_always_set_because_anthropic_requires_it() -> None:
    """The Messages API refuses a request without a cap, so the translated request always
    carries one -- the engine enforces it, which is the whole point of the field."""
    translated = anthropic_request_to_openai(messages_request(max_tokens=7))

    assert translated.max_tokens == 7


def test_fields_without_an_openai_equivalent_are_dropped_not_approximated() -> None:
    """``top_k`` has no Chat Completions spelling; inventing one (clamping to top_p,
    rounding, ignoring) would silently change what the model does."""
    translated = anthropic_request_to_openai(messages_request(top_k=40))

    assert translated.top_p is None
    assert "top_k" not in translated.model_dump()


# --- Responses: OpenAI in, Anthropic out ------------------------------------------------


def completion_response(**overrides: object) -> OpenAiChatResponse:
    payload = {
        "id": "chatcmpl-123",
        "object": "chat.completion",
        "created": 1234567890,
        "model": "llama-70b",
        "choices": [
            {
                "index": 0,
                "message": {"role": "assistant", "content": "Hello!"},
                "finish_reason": "stop",
            }
        ],
        "usage": {"prompt_tokens": 10, "completion_tokens": 5, "total_tokens": 15},
    }
    payload.update(overrides)
    return OpenAiChatResponse.model_validate(payload)


def test_a_text_response_translates_with_the_client_model_echoed_back() -> None:
    """The client sent ``claude-3-opus``; echoing the engine's internal name would make a
    client that validates the echo believe it was answered by something else."""
    translated = openai_response_to_anthropic(completion_response(), "claude-3-opus")

    assert translated.id == "chatcmpl-123"
    assert translated.model == "claude-3-opus"
    assert translated.stop_reason == "end_turn"
    assert translated.usage.input_tokens == 10
    assert translated.usage.output_tokens == 5
    assert translated.content[0].model_dump() == {"type": "text", "text": "Hello!"}


def test_tool_calls_become_tool_use_blocks_with_parsed_input() -> None:
    response = completion_response(
        choices=[
            {
                "index": 0,
                "message": {
                    "role": "assistant",
                    "content": None,
                    "tool_calls": [
                        {
                            "id": "call_123",
                            "type": "function",
                            "function": {"name": "web_search", "arguments": '{"query": "news"}'},
                        }
                    ],
                },
                "finish_reason": "tool_calls",
            }
        ]
    )

    translated = openai_response_to_anthropic(response, "claude-3-opus")

    assert translated.stop_reason == "tool_use"
    assert translated.content[0].model_dump() == {
        "type": "tool_use",
        "id": "call_123",
        "name": "web_search",
        "input": {"query": "news"},
    }


def test_malformed_tool_arguments_become_an_empty_input_not_a_failed_response() -> None:
    """A model that emitted slightly broken JSON in one tool call still produced a
    response the client should see; the failure is logged with a bounded excerpt."""
    response = completion_response(
        choices=[
            {
                "index": 0,
                "message": {
                    "role": "assistant",
                    "content": "text",
                    "tool_calls": [
                        {
                            "id": "call_x",
                            "type": "function",
                            "function": {"name": "f", "arguments": "not json at all"},
                        }
                    ],
                },
                "finish_reason": "tool_calls",
            }
        ]
    )

    translated = openai_response_to_anthropic(response, "claude-3-opus")

    assert translated.content[1].model_dump()["input"] == {}


def test_a_response_that_says_nothing_gets_one_empty_text_block() -> None:
    """Anthropic's schema requires at least one content block; an empty text block is the
    honest representation of a model that said nothing, and what Anthropic itself sends."""
    response = completion_response(
        choices=[
            {
                "index": 0,
                "message": {"role": "assistant", "content": ""},
                "finish_reason": "stop",
            }
        ],
        usage=None,
    )

    translated = openai_response_to_anthropic(response, "claude-3-opus")

    assert [block.model_dump() for block in translated.content] == [{"type": "text", "text": ""}]
    assert translated.usage.input_tokens == 0


@pytest.mark.parametrize(
    ("openai_reason", "anthropic_reason"),
    [
        ("stop", "end_turn"),
        ("length", "max_tokens"),
        ("tool_calls", "tool_use"),
        ("content_filter", "content_filter"),
    ],
)
def test_finish_reasons_map_and_unknown_ones_pass_through(openai_reason, anthropic_reason) -> None:
    """Inventing a mapping for an unknown reason would tell the client the model stopped
    for a reason it did not give."""
    assert translate_openai_finish_reason(openai_reason) == anthropic_reason


# --- Streaming: the chunk-to-events state machine ---------------------------------------


def stream_chunk(**overrides: object) -> OpenAiStreamChunk:
    payload: dict = {
        "id": "chatcmpl-1",
        "object": "chat.completion.chunk",
        "created": 1,
        "model": "m",
        "choices": [{"index": 0, "delta": {}, "finish_reason": None}],
    }
    payload.update(overrides)
    return OpenAiStreamChunk.model_validate(payload)


def event_types(events: list) -> list[str]:
    return [event.type for event in events]


def test_the_first_chunk_opens_the_message_and_the_first_text_block() -> None:
    state = OpenAiToAnthropicStreamState()
    chunk = stream_chunk(choices=[{"index": 0, "delta": {"content": "Hello"}, "finish_reason": None}])

    events = openai_chunk_to_anthropic_events(
        chunk, original_model="claude-3-opus", is_first=True, state=state
    )

    assert event_types(events) == ["message_start", "content_block_start", "content_block_delta"]
    name, payload = anthropic_event_wire(events[0])
    assert name == "message_start"
    # The explicit nulls are Anthropic's own stream shape; a client reading them as
    # "not yet known" breaks if they are simply omitted.
    assert payload["message"]["stop_reason"] is None
    assert payload["message"]["stop_sequence"] is None
    assert payload["message"]["content"] == []
    assert payload["message"]["model"] == "claude-3-opus"


def test_the_text_block_starts_lazily_and_only_for_actual_text() -> None:
    """A role-only first chunk opens the message but no block: Anthropic clients render
    blocks, and an empty block for a chunk that said nothing is a phantom block."""
    state = OpenAiToAnthropicStreamState()
    chunk = stream_chunk(choices=[{"index": 0, "delta": {"role": "assistant"}, "finish_reason": None}])

    events = openai_chunk_to_anthropic_events(
        chunk, original_model="claude-3-opus", is_first=True, state=state
    )

    assert event_types(events) == ["message_start"]


def test_a_new_tool_call_closes_the_text_block_first() -> None:
    """Anthropic's blocks are strictly ordered; a text block left open across a tool block
    is a protocol violation a client is entitled to reject."""
    state = OpenAiToAnthropicStreamState()
    text = stream_chunk(choices=[{"index": 0, "delta": {"content": "Looking"}, "finish_reason": None}])
    openai_chunk_to_anthropic_events(text, original_model="m", is_first=True, state=state)
    tool_start = stream_chunk(
        choices=[
            {
                "index": 0,
                "delta": {
                    "tool_calls": [
                        {
                            "index": 0,
                            "id": "call_1",
                            "type": "function",
                            "function": {"name": "search", "arguments": '{"q":'},
                        }
                    ]
                },
                "finish_reason": None,
            }
        ]
    )

    events = openai_chunk_to_anthropic_events(
        tool_start, original_model="m", is_first=False, state=state
    )

    assert event_types(events) == ["content_block_stop", "content_block_start", "content_block_delta"]
    assert events[0].index == 0  # the text block
    assert events[1].index == 1  # the tool block, densely numbered after it
    assert events[1].content_block.model_dump() == {
        "type": "tool_use",
        "id": "call_1",
        "name": "search",
        "input": {},
    }


def test_argument_fragments_continue_their_own_tool_block_by_index() -> None:
    """OpenAI identifies a streaming tool call only by fragment index; mapping it wrong
    splices one tool's arguments into another's."""
    state = OpenAiToAnthropicStreamState()
    first = stream_chunk(
        choices=[
            {
                "index": 0,
                "delta": {
                    "tool_calls": [
                        {
                            "index": 0,
                            "id": "a",
                            "type": "function",
                            "function": {"name": "one", "arguments": '{"x":'},
                        },
                        {
                            "index": 1,
                            "id": "b",
                            "type": "function",
                            "function": {"name": "two", "arguments": '{"y":'},
                        },
                    ]
                },
                "finish_reason": None,
            }
        ]
    )
    openai_chunk_to_anthropic_events(first, original_model="m", is_first=True, state=state)
    continuation = stream_chunk(
        choices=[
            {
                "index": 0,
                "delta": {
                    "tool_calls": [
                        {"index": 1, "function": {"arguments": '1}'}},
                        {"index": 0, "function": {"arguments": '2}'}},
                    ]
                },
                "finish_reason": None,
            }
        ]
    )

    events = openai_chunk_to_anthropic_events(
        continuation, original_model="m", is_first=False, state=state
    )

    deltas = [(event.index, event.delta.partial_json) for event in events]
    # No text block ever opened, so the tool blocks are numbered 0 and 1: dense, in the
    # order the fragments arrived, each fragment landing in its own call's block.
    assert deltas == [(1, "1}"), (0, "2}")]


def test_the_finish_closes_open_blocks_and_defers_the_message_close() -> None:
    """``message_delta`` and ``message_stop`` wait for the stream's end so the usage chunk
    -- which OpenAI engines send *after* the finish -- can populate them (the reason is
    documented in the module). ``content_block_stop`` still goes
    out immediately, so an incrementally rendering client sees blocks close on time."""
    state = OpenAiToAnthropicStreamState()
    text = stream_chunk(choices=[{"index": 0, "delta": {"content": "Hi"}, "finish_reason": None}])
    openai_chunk_to_anthropic_events(text, original_model="m", is_first=True, state=state)
    finish = stream_chunk(
        choices=[{"index": 0, "delta": {}, "finish_reason": "length"}],
        usage=None,
    )

    events = openai_chunk_to_anthropic_events(finish, original_model="m", is_first=False, state=state)

    assert event_types(events) == ["content_block_stop"]
    assert state.pending_stop_reason == "max_tokens"

    usage_chunk = stream_chunk(
        choices=[],
        usage={"prompt_tokens": 8, "completion_tokens": 4, "total_tokens": 12},
    )
    openai_chunk_to_anthropic_events(usage_chunk, original_model="m", is_first=False, state=state)

    close = anthropic_finish_events(state)
    assert event_types(close) == ["message_delta", "message_stop"]
    _name, payload = anthropic_event_wire(close[0])
    assert payload["delta"] == {"stop_reason": "max_tokens", "stop_sequence": None}
    assert payload["usage"] == {"input_tokens": 8, "output_tokens": 4}


def test_the_message_close_carries_the_cached_prompt_tokens_apart() -> None:
    """Anthropic's input_tokens excludes what the cache answered."""
    state = OpenAiToAnthropicStreamState(finish_seen=True)
    usage_chunk = stream_chunk(
        choices=[],
        usage={
            "prompt_tokens": 8,
            "completion_tokens": 4,
            "prompt_tokens_details": {"cached_tokens": 6},
        },
    )
    openai_chunk_to_anthropic_events(usage_chunk, original_model="m", is_first=False, state=state)

    _name, payload = anthropic_event_wire(anthropic_finish_events(state)[0])
    assert payload["usage"] == {
        "input_tokens": 2,
        "output_tokens": 4,
        "cache_read_input_tokens": 6,
    }


def test_a_stream_whose_engine_stated_no_usage_claims_no_prompt_tokens() -> None:
    _name, payload = anthropic_event_wire(
        anthropic_finish_events(OpenAiToAnthropicStreamState(finish_seen=True))[0]
    )
    assert payload["usage"] == {"output_tokens": 0}


def test_the_close_happens_exactly_once() -> None:
    state = OpenAiToAnthropicStreamState()
    state.finish_seen = True
    first = anthropic_finish_events(state)
    again = anthropic_finish_events(state)

    assert event_types(first) == ["message_delta", "message_stop"]
    assert again == []


def test_usage_injection_asks_for_exact_counts() -> None:
    body = inject_stream_usage({"model": "m", "stream": True})

    assert body["stream_options"] == {"include_usage": True}


# --- SSE framing and parsing ------------------------------------------------------------


def test_frames_carry_the_event_name_openai_and_anthropic_shapes() -> None:
    assert data_frame('{"a":1}') == b'data: {"a":1}\n\n'
    assert named_frame("message_stop", '{"type":"message_stop"}') == (
        b'event: message_stop\ndata: {"type":"message_stop"}\n\n'
    )
    assert openai_done_frame() == b"data: [DONE]\n\n"
    assert keep_alive_frame() == b": keep-alive\n\n"


def test_multi_line_payloads_split_across_data_lines_and_rejoin() -> None:
    frame = data_frame('{"text": "line1\nline2"}')

    assert frame == b'data: {"text": "line1\ndata: line2"}\n\n'
    parser = SseParser()
    (event,) = parser.feed(frame)
    assert event.data == '{"text": "line1\nline2"}'


def test_the_parser_survives_chunks_split_anywhere() -> None:
    """The engine's bytes arrive over the tunnel in arbitrary boundaries; a parser that
    assumed one chunk per event would corrupt every translation the first time a
    payload was split."""
    stream = (
        b'event: content_block_delta\r\n'
        b'data: {"type":"content_block_delta","inde'
        b'x":0,"delta":{"type":"text_delta","text":"Hello world"}}\r\n\r\n'
        b'data: [DONE]\r\n\r\n'
    )
    parser = SseParser()
    events: list = []
    for start in range(0, len(stream), 7):
        events.extend(parser.feed(stream[start : start + 7]))
    events.extend(parser.finish())

    assert [(event.event, event.data) for event in events] == [
        ("content_block_delta", '{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"Hello world"}}'),
        ("", OPENAI_DONE_SENTINEL),
    ]


def test_comments_and_keep_alives_are_ignored_and_incomplete_events_are_dropped() -> None:
    parser = SseParser()
    assert parser.feed(b": keep-alive\n\n") == []
    assert parser.feed(b"event: ping\ndata: {\"type\":\"ping\"}\n\n")[0].event == "ping"
    # An event still waiting for its blank line at end-of-stream is discarded per the
    # SSE specification; the caller treats a stream without its terminal event as a
    # failure, which is the honest report.
    assert parser.feed(b"data: {\"half\"") == []
    assert parser.finish() == []


def test_a_payload_that_is_not_a_chunk_parses_as_none_rather_than_raising() -> None:
    assert parse_openai_stream_chunk('{"type":"ping"}') is None
    assert parse_openai_stream_chunk("not json") is None
    assert parse_openai_stream_chunk('{"id":"c","created":1,"model":"m","choices":[]}') is not None


def test_anthropic_content_helpers_expose_what_classification_needs() -> None:
    content = AnthropicContent.model_validate(
        [
            {"type": "text", "text": "see "},
            {
                "type": "tool_result",
                "tool_use_id": "t1",
                "content": [{"type": "text", "text": "this"}],
            },
        ]
    )
    message = AnthropicMessage.model_validate({"role": "user", "content": content})

    assert message.content.to_text() == "see this"
    assert len(message.content.tool_results()) == 1
    assert message.content.tool_uses() == []


def test_anthropic_system_accepts_both_shapes() -> None:
    assert AnthropicSystem.model_validate("plain").to_text() == "plain"
    blocks = AnthropicSystem.model_validate(
        [{"type": "text", "text": "a"}, {"type": "text", "text": "b"}]
    )
    assert blocks.to_text() == "a\n\nb"
