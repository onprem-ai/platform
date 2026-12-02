"""Rendering an exception the way an operator should read it (docs/architecture/error-reports.md, "Retrieving a package").

Shared by the coordinator and the unpacker: both catch an `OSError` whose message repeats
a path in this backend instance's temporary directory, which is this host's scratch, not
the operator's, and not theirs to quote in a ticket.
"""


def in_operator_words(exc: BaseException) -> str:
    """One exception as an operator reads it: complete, and without this host's paths.

    `str(OSError)` repeats the filename the kernel refused, which is a path in this
    backend instance's temporary directory -- nothing an operator can act on, and not
    theirs to quote in a ticket. The errno and its text are the whole actionable part, and
    every caller logs the path beside the reason, where an engineer with a shell on this
    host is the one reading. Anything that is not an `OSError` keeps its message verbatim.
    """
    if isinstance(exc, OSError):
        detail = exc.strerror or str(exc)
        if exc.errno is not None:
            return f"{type(exc).__name__} {exc.errno}: {detail}"
        return f"{type(exc).__name__}: {detail}"
    return f"{type(exc).__name__}: {exc}"
