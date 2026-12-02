"""The one place expected exceptions are logged.

Every except block that logs an expected failure (a refused connection, a
timed-out read, a store that did not answer) goes through
``log_expected_exception`` instead of calling ``logger.error`` directly.
The pattern it names: the message with its context arguments, then the
exception's type and message in the structured, parseable format this
control plane's log lines follow. The full traceback lives in the error
report package when it matters; log lines carry type and message, never
a traceback.
"""

import logging
from typing import Any

_logger = logging.getLogger("uvicorn.error")


def log_expected_exception(message: str, *args: Any) -> None:
    """Log an expected exception in the structured format.

    The message and args are exactly what ``logger.error`` would receive:
    the caller embeds ``(%s): %s`` for the exception's type and message,
    with its own context arguments around them. Routing the call through
    this one function names the pattern, gives it one home, and lets the
    SonarQube S8572 rule (which wants ``logging.exception`` and its full
    traceback on every except-block log) stay active everywhere else: a
    new ``logger.error`` inside an except block is flagged, and the fix
    is to come here.
    """
    _logger.error(message, *args)
