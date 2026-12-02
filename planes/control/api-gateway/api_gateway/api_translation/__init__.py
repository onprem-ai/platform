"""Translation between the OpenAI and Anthropic inference API vocabularies.

The passthrough paths forward bytes unchanged and never import this package: a request
whose engine already speaks the client's protocol needs no translation, and keeping these
code paths apart is what keeps the passthrough's "the body travels unchanged" guarantee
true. This package exists for the requests where the client speaks Anthropic's Messages
API and the engine speaks OpenAI's Chat Completions: this package translates between
the two, request, response and stream.
"""

from api_gateway.api_translation.sse import (
    OPENAI_DONE_SENTINEL,
    SseEvent,
    SseParser,
    data_frame,
    keep_alive_frame,
    named_frame,
    openai_done_frame,
)

__all__ = [
    "OPENAI_DONE_SENTINEL",
    "SseEvent",
    "SseParser",
    "data_frame",
    "keep_alive_frame",
    "named_frame",
    "openai_done_frame",
]
