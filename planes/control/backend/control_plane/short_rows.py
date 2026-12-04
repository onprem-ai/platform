"""The declaration that a list route answers short rows (CLAUDE.md, "a list answers
short rows, one record is its own read").

A list that answers one short row per record carries ``short_rows()`` in its route
metadata, combined with ``admin_ui``: ``@router.get("/list", **admin_ui(short_rows()))``.
The MCP endpoint reads it to mark the operation as where an agent starts, the way it
marks an ``overview`` beside a list that still answers full records.

A module of its own, importing nothing from the control plane, like ``admin_ui``.
"""

from typing import Any

#: The route metadata key the declaration is stored under.
SHORT_ROWS_KEY = "x-short-rows"


def short_rows() -> dict[str, Any]:
    """The route metadata that declares a list answers short rows."""
    return {"openapi_extra": {SHORT_ROWS_KEY: True}}


__all__ = ["SHORT_ROWS_KEY", "short_rows"]
