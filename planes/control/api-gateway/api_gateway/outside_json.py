"""Parsing JSON that a client, an engine or a model wrote."""

import json
from typing import Any


class InvalidJson(ValueError):
    """The text is no JSON this gateway can read; the message says why."""


def parse_outside_json(text: str | bytes) -> Any:
    """The parsed value. ``json.loads`` raises ``RecursionError``, which is no
    ``ValueError``, for brackets nested deeper than the interpreter allows."""
    try:
        return json.loads(text)
    except ValueError as error:
        raise InvalidJson(str(error)) from error
    except RecursionError as error:
        raise InvalidJson("its brackets are nested too deeply") from error
