"""Every column whose name says it holds text is ``Text``, or is listed as vocabulary.

``DEVELOPMENT.md`` ("Error messages: layout, length and cropping"): a column holding operator or
error text (a message, a reason, a detail, a cause) is ``Text``, cropped by the code
before it is written, never refused for its length. A ``String(n)`` column is for
identities and vocabulary only, so a text-named ``String(n)`` column is either a closed
vocabulary listed below with its reason, or a defect: the database would refuse the
write, or the code would cut the text without a marker to fit it.

A new text-named ``String(n)`` column fails this test until it becomes ``Text`` or is
listed here as vocabulary, and a listed column that is gone fails it until its entry
goes, so the list is always the schema's.
"""

import re

from sqlalchemy import String, Text

from control_plane.models import Base

#: A column name that says it holds a message, a reason, a detail, a cause or an error.
TEXT_NAMED_COLUMN = re.compile(r"(^|_)(message|reason|detail|cause|error)$")

#: Text-named ``String(n)`` columns that hold a closed vocabulary, not text, with why.
VOCABULARY_COLUMNS: dict[tuple[str, str], str] = {
    ("observed_inference_node_maintenance", "reason"): (
        "the maintenance reason vocabulary (operator-requested, software-update, machine-shutdown), checked by a constraint"
    ),
    ("inference_node_sessions", "end_reason"): (
        "why a session ended, one of the code's constants (stream_closed, "
        "connection_lost, inference_node_removed, ...); the failure's text is in the "
        "error report end_error_report_id names"
    ),
    ("smoke_test_failures", "reason"): (
        "the series' reason label: the API gateway's rejection reason or the smoke "
        "test's own word, the same value as the metric label"
    ),
}


def _text_named_string_columns() -> set[tuple[str, str]]:
    return {
        (table.name, column.name)
        for table in Base.metadata.tables.values()
        for column in table.columns
        if TEXT_NAMED_COLUMN.search(column.name)
        and isinstance(column.type, String)
        and not isinstance(column.type, Text)
    }


def test_every_text_named_column_is_text_or_listed_vocabulary() -> None:
    unlisted = _text_named_string_columns() - VOCABULARY_COLUMNS.keys()
    assert not unlisted, (
        f"These columns are named for text but are bounded String(n) columns: "
        f"{sorted(unlisted)}. Make each one Text and crop what is written with "
        "bounded_error_message (control_plane/smoke_test_failures.py), or, when it holds "
        "a closed vocabulary and no text, list it in VOCABULARY_COLUMNS with its reason."
    )


def test_every_listed_vocabulary_column_still_exists_as_string() -> None:
    gone = VOCABULARY_COLUMNS.keys() - _text_named_string_columns()
    assert not gone, (
        f"VOCABULARY_COLUMNS lists {sorted(gone)}, which are no longer text-named "
        "String(n) columns; remove their entries."
    )


def test_the_name_pattern_catches_the_kinds_of_text_columns() -> None:
    for name in ("message", "outcome_reason", "error", "status_message", "failure_cause"):
        assert TEXT_NAMED_COLUMN.search(name), name
    for name in ("error_report_id", "end_error_code", "reason_code", "messages_count"):
        assert not TEXT_NAMED_COLUMN.search(name), name
